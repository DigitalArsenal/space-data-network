package node

import (
	"bytes"
	"context"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/hkdf"

	lcf "github.com/DigitalArsenal/spacedatastandards.org/lib/go/LCF"
	plg "github.com/DigitalArsenal/spacedatastandards.org/lib/go/PLG"
	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/spacedatanetwork/sdn-server/internal/cct"
	"github.com/spacedatanetwork/sdn-server/internal/keys"
	"github.com/spacedatanetwork/sdn-server/internal/license"
	"github.com/spacedatanetwork/sdn-server/internal/modulert"
	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
	fil "github.com/spacedatanetwork/sdn-server/internal/typedfb/FIL"
)

const (
	providerSigningSlotID  = "provider-signing"
	providerSigningKeyID   = "licensing.provider.signing"
	providerWrappingSlotID = "provider-wrapping"
	providerWrappingKeyID  = "licensing.provider.wrapping"

	licensingConfigMessageTypeConfigure = 0
	licensingConfigRoleProvider         = 0

	keyReferenceRoleProviderSigning  = 1
	keyReferenceRoleProviderWrapping = 2
	// SDS $KRF keyReferenceAlgorithm (lib/go v1.320.0): the grant signer is an
	// ML-DSA-65 seed and the wrapping key an X25519+ML-KEM-768 seed. licensing/core
	// refuses Ed25519Seed (1) and X25519 (3).
	keyReferenceAlgorithmMlDsa65Seed              = 11
	keyReferenceAlgorithmHybridX25519MlKem768Seed = 15

	publicationTrailerFooterLength = 8
	publicationTrailerMagicText    = "$REC"

	// pluginCategoryUnspecified is the IDL symbol used when the deployed $PMM
	// module catalog declares no PLUGIN_TYPE for an ID.
	//
	// It is spelled out rather than left to the flatbuffers default because the
	// `pluginCategory` zero value is Sensor: an unset field does not read as
	// "unknown" on the wire, it reads as a confident, wrong answer. The whole
	// point of this constant is that silence stays legible as silence.
	pluginCategoryUnspecified = "Unspecified"
)

// The licensing challenge's two time bounds, and which one carries the
// security property.
//
// MAX_CLOCK_SKEW_MS is a CLOCK-DISAGREEMENT tolerance. The key server compares
// the client's REQUESTED_AT against the provider's own arrival clock
// (key_server.cpp:2372-2374). But a browser stamps REQUESTED_AT before it
// encodes the request and before it dials (sdn-js module-delivery.ts:217,235,256),
// and it re-sends the SAME stamped bytes to every candidate multiaddr in turn
// (module-delivery.ts:671-687). So every millisecond of dial, handshake and
// failed-candidate retry is charged against this window. At 5 s that made it an
// end-to-end TRANSPORT budget wearing the name of a clock check, and it refused
// live grants under ordinary concurrency: measured on host-01 over one boot,
// 160 challenge requests -> 132 granted, 24 refused reason=invalid_timestamp,
// every refusal on the requester's FIRST hop, the same module flipping
// granted -> refused -> granted inside 18 s, ten refusals inside 37 ms.
//
// 300 s restores the key server's own kDefaultMaxSkewMs (key_server.cpp:69),
// which the 5 s override was suppressing (key_server.cpp:1135-1137). This is
// not widening a security window, because REQUESTED_AT was never the freshness
// control:
//
//   - the provider mints a random 32-byte CHALLENGE_NONCE and computes
//     EXPIRES_AT on its OWN clock (key_server.cpp:2400-2406) under
//     CHALLENGE_TTL_MS below, and the proof leg must sign over that nonce;
//   - that leg does not fail — 132 of 132 in the measured boot;
//   - replaying a stale Request frame therefore buys an attacker a fresh
//     challenge and nothing else.
//
// CHALLENGE_TTL_MS is the bound that DOES carry freshness, it is anchored to
// server-issued state rather than to the client's clock, and it is deliberately
// unchanged.
const (
	licensingMaxClockSkewMS = 300_000
	licensingChallengeTTLMS = 30_000
)

// ModuleDeliveryListing is a canonical $PLG listing generated from a published
// module catalog asset.
//
// The $PLG payload carries the host's admit-point verdict (EvaluatePublication)
// in fields $PLG already has, so a release gate reading only SDS bytes can prove
// a module@version is grantable and to whom:
//
//	LISTING_STATUS Public  -> the content key is provisioned; grants are issued
//	LISTING_STATUS Retired -> publication REFUSED; no grant can be issued
//	ALLOWED_XPUBS empty    -> (with Public) open or link-key policy: any
//	                          identity that passes the challenge is granted
//	ALLOWED_XPUBS listed   -> (with Public) allowlist policy
//
// EvaluatePublication never publishes an allowlist with an empty list and
// narrows an open policy with a declared list to allowlist, so the pair is
// exact. ENCRYPTED_WASM_HASH and ENCRYPTED_WASM_SIZE name the protected bytes
// the key server publishes, the same hash it stamps into its own descriptor.
// GrantPolicy and Grantable restate the verdict for Go callers.
type ModuleDeliveryListing struct {
	PluginID    string
	Version     string
	Payload     []byte
	Timestamp   string
	GrantPolicy string
	Grantable   bool
}

func catalogPublicationAssets(reg *license.PluginRegistry) []*license.PluginAsset {
	if reg == nil {
		return nil
	}

	descriptors := reg.ListPublic()
	assets := make([]*license.PluginAsset, 0, len(descriptors))
	for _, descriptor := range descriptors {
		pluginID := strings.TrimSpace(descriptor.ID)
		if pluginID == "" {
			continue
		}
		asset, ok := reg.Get(pluginID)
		if !ok || asset == nil {
			continue
		}
		assets = append(assets, asset)
	}
	return assets
}

// BuildModuleDeliveryListings materializes canonical $PLG listings for the
// current plugin catalog so browser clients can browse signed module metadata
// without depending on the legacy storefront API.
func BuildModuleDeliveryListings(reg *license.PluginRegistry) ([]ModuleDeliveryListing, error) {
	assets := catalogPublicationAssets(reg)
	policyCfg := reg.GrantPolicyConfig()
	listings := make([]ModuleDeliveryListing, 0, len(assets))
	for _, asset := range assets {
		decision := license.EvaluatePublication(asset, policyCfg)
		verdict := &listingVerdict{grantable: decision.Publish}
		if encrypted, err := reg.IsEncrypted(asset.ID); err == nil && encrypted {
			if sum, err := hex.DecodeString(strings.TrimSpace(asset.BundleSHA256)); err == nil && len(sum) == 32 {
				verdict.encryptedHash = sum
				verdict.encryptedSize = uint64(asset.SizeBytes)
			}
		}
		payload, err := buildDescriptorFrame(asset, verdict)
		if err != nil {
			return nil, fmt.Errorf("build publication descriptor for %q: %w", asset.ID, err)
		}
		listings = append(listings, ModuleDeliveryListing{
			PluginID:    strings.TrimSpace(asset.ID),
			Version:     strings.TrimSpace(asset.Version),
			Payload:     payload,
			Timestamp:   strings.TrimSpace(asset.UploadedAt),
			GrantPolicy: decision.Policy,
			Grantable:   decision.Publish,
		})
	}
	return listings, nil
}

// listingVerdict is what a LISTING carries beyond the descriptor the key server
// is handed: the admit-point verdict and the protected bytes' hash.
type listingVerdict struct {
	grantable     bool
	encryptedHash []byte
	encryptedSize uint64
}

func (n *Node) buildModuleNodeContext() (*modulert.NodeContext, error) {
	nodeCtx := &modulert.NodeContext{HostSecrets: modulert.NewHostSecrets()}
	if n != nil && n.host != nil {
		nodeCtx.PeerID = n.host.ID().String()
	}
	if n != nil && n.config != nil {
		// Operator override for the SCHEDULED (cron / run-now) module invoke
		// budget on slow hosts. Zero (unset) leaves the modulert built-in
		// default (10m) in force; interactive invokes are never affected.
		nodeCtx.ScheduledInvokeTimeout = n.config.Modules.ScheduledInvokeTimeout
	}
	signingSeed, wrappingKey, err := n.moduleRuntimeKeySlots()
	if err != nil {
		return nil, err
	}

	// DOMAIN SEPARATION GUARD (owner ruling 2026-08-07). The seed above signs
	// licensing grants; n.updateRootSigningSeed() signs SDN-UPDATE-MANIFEST-V1 and
	// module publication statements — fleet code authority. They must be DIFFERENT
	// keys. If they are not, the grant slot is not provisioned at all: the node
	// keeps serving everything else, and the licensing lane fails closed with the
	// recorded reason (see buildLicensingRuntimeConfigFrame).
	//
	// This is checked at every context build rather than once at boot because a
	// dev seed override (SDN_DEV_PROVIDER_SIGNING_SEED_HEX) can reintroduce the
	// collision after boot, and because a guard that runs where the key is
	// provisioned cannot be bypassed by a caller that skips boot.
	if len(signingSeed) == pqcrypto.MLDSASeedSize {
		if reason := grantSigningKeyDomainConflict(signingSeed, n.updateRootSigningSeed()); reason != "" {
			log.Errorf(
				"REFUSING to provision licensing key slot %q: %s. The licensing grant signer and the fleet update/publisher root MUST be different keys (owner ruling 2026-08-07, graph/tasks/sdn-grant-verifier-key-domain-separation.md). Module-delivery grants are DISABLED on this node until the grant key is derived at %s. Nothing else is affected.",
				providerSigningSlotID, reason, licensingGrantKeyPathLabel,
			)
			if nodeCtx.KeySlotRefusals == nil {
				nodeCtx.KeySlotRefusals = make(map[string]string, 1)
			}
			nodeCtx.KeySlotRefusals[providerSigningSlotID] = reason
			signingSeed = nil
		}
	}

	if len(wrappingKey) == pqcrypto.HybridSeedSize {
		nodeCtx.EncryptionKey = append([]byte(nil), wrappingKey...)
		// The published half is the 1,216-byte X25519+ML-KEM-768 public key OF
		// THIS SEED (node.publicKey). Fail closed: on a derivation error
		// PublicKeyHex stays empty rather than advertising a key nothing holds.
		if pub, err := pqcrypto.HybridPublicKey(wrappingKey); err != nil {
			log.Errorf("provider wrapping key: X25519+ML-KEM-768 public half unavailable: %v", err)
		} else {
			nodeCtx.PublicKeyHex = hex.EncodeToString(pub)
		}
	}
	if len(signingSeed) == pqcrypto.MLDSASeedSize || len(wrappingKey) == pqcrypto.HybridSeedSize {
		nodeCtx.KeySlots = make(map[string][]byte, 2)
		// Loop B9.5: each slot is declared for exactly one algorithm so the
		// keyslot oracle rejects cross-protocol use.
		nodeCtx.KeySlotAlgorithms = make(map[string]string, 2)
	}
	if len(signingSeed) == pqcrypto.MLDSASeedSize {
		nodeCtx.KeySlots[providerSigningSlotID] = append([]byte(nil), signingSeed...)
		nodeCtx.KeySlotAlgorithms[providerSigningSlotID] = modulert.KeySlotAlgorithmMLDSA65
	}
	if len(wrappingKey) == pqcrypto.HybridSeedSize {
		nodeCtx.KeySlots[providerWrappingSlotID] = append([]byte(nil), wrappingKey...)
		nodeCtx.KeySlotAlgorithms[providerWrappingSlotID] = modulert.KeySlotAlgorithmX25519MLKEM768
	}

	return nodeCtx, nil
}

// moduleRuntimeKeySlots resolves the two secrets the licensing runtime is given:
// the GRANT signing seed (32-byte ML-DSA-65 seed, "provider-signing" slot) and
// the wrapping key (96-byte X25519+ML-KEM-768 seed, "provider-wrapping" slot).
//
// The grant signing seed is the HD child at LicensingGrantKeyPath —
// m/44'/0'/<account>'/2'/0' — used as the ML-DSA-65 seed, NOT the node's update
// / publisher root. Owner ruling 2026-08-07, verbatim: "derive a grant-signing
// child from the node identity, keep the update root isolated".
//
// The wrapping key is the node's sdn-pq-hd-purpose-v2 encryption seed
// (purpose 1), the key the node advertises for X25519+ML-KEM-768. A legacy
// on-disk identity has no mnemonic and so no hybrid key: it gets no wrapping
// slot (licensing/core treats the wrapping key as optional).
func (n *Node) moduleRuntimeKeySlots() ([]byte, []byte, error) {
	envSigningSeed := readDevRuntimeKeySlotEnv("SDN_DEV_PROVIDER_SIGNING_SEED_HEX", pqcrypto.MLDSASeedSize)
	envWrappingKey := readDevRuntimeKeySlotEnv("SDN_DEV_NODE_ENCRYPTION_KEY_HEX", pqcrypto.HybridSeedSize)

	if n != nil && n.identity != nil {
		rawSigningKey, err := n.identity.RawGrantSigningKey()
		if err != nil {
			return nil, nil, fmt.Errorf("derive licensing grant signing seed: %w", err)
		}
		if len(rawSigningKey) != pqcrypto.MLDSASeedSize && len(envSigningSeed) == pqcrypto.MLDSASeedSize {
			rawSigningKey = append([]byte(nil), envSigningSeed...)
		}
		var wrappingKey []byte
		if id, err := n.PQIdentity(); err == nil {
			wrappingKey = append([]byte(nil), id.EncryptionSeed...)
			id.Zero()
		}
		if len(wrappingKey) != pqcrypto.HybridSeedSize && len(envWrappingKey) == pqcrypto.HybridSeedSize {
			wrappingKey = append([]byte(nil), envWrappingKey...)
		}
		return append([]byte(nil), rawSigningKey...), wrappingKey, nil
	}

	identity, err := n.loadLegacyServerIdentity()
	if err != nil {
		return nil, nil, err
	}
	if identity == nil {
		return envSigningSeed, envWrappingKey, nil
	}

	// LEGACY on-disk identity (no HD seed, so no BIP-32 path to derive at). The
	// ruling still binds: this lane gets a CHILD, produced by a domain-separated
	// KDF over the identity signing key rather than the identity signing key
	// itself. Deterministic (same identity → same child), one-way, and never
	// written to disk. See legacyGrantSigningSeed.
	var signingSeed []byte
	if identity.SigningKey != nil && len(identity.SigningKey.PrivateKey) >= 32 {
		signingSeed = legacyGrantSigningSeed(identity.SigningKey.PrivateKey[:32])
	}
	if len(signingSeed) != pqcrypto.MLDSASeedSize && len(envSigningSeed) == pqcrypto.MLDSASeedSize {
		signingSeed = append([]byte(nil), envSigningSeed...)
	}
	return signingSeed, envWrappingKey, nil
}

// licensingGrantKeyPathLabel is the account-independent shape of the grant key's
// derivation path, for log lines and errors. The concrete path an identity used
// is on DerivedIdentity.GrantSigningKeyPath.
const licensingGrantKeyPathLabel = "m/44'/0'/<account>'/2'/0'"

// Which derivation produced the grant key. TWO schemes exist in the fleet — the
// HD path for mnemonic identities and an HKDF child for legacy on-disk identities
// — and a host that does not say which one it used is undiagnosable from a log
// (HEPHAESTUS, SEAL COUNCIL condition on Q1, 2026-08-07).
const (
	grantKeySchemeHD     = "SLIP-0010 HD child at " + licensingGrantKeyPathLabel
	grantKeySchemeLegacy = "HKDF-SHA512 child under " + legacyGrantSigningDomain + " (legacy on-disk identity, no HD seed)"
	grantKeySchemeEnv    = "SDN_DEV_PROVIDER_SIGNING_SEED_HEX override (development only)"
	grantKeySchemeNone   = "none"
)

// legacyGrantSigningDomain is the KDF label for the legacy (non-HD) identity path.
// It is versioned so the derivation can never be silently changed under a fleet
// that has already published the corresponding verifier key.
const legacyGrantSigningDomain = "SDN-LICENSING-GRANT-SIGNING-V1"

// legacyGrantSigningSeed derives the licensing grant signing seed for a LEGACY
// on-disk identity, which has no HD seed and therefore no BIP-32 path to derive
// at. HKDF-SHA512 with a versioned info label gives the same three properties the
// HD path gives — deterministic, one-way, and distinct from the parent — without
// inventing a second HD scheme.
//
// The HD identity path does NOT use this: it uses LicensingGrantKeyPath, which is
// the contract of record. This exists so a legacy node is domain-separated too
// rather than tripping the guard and losing grants entirely.
func legacyGrantSigningSeed(parent []byte) []byte {
	if len(parent) < 32 {
		return nil
	}
	reader := hkdf.New(sha512.New, parent[:32], nil, []byte(legacyGrantSigningDomain))
	seed := make([]byte, pqcrypto.MLDSASeedSize)
	if _, err := io.ReadFull(reader, seed); err != nil {
		return nil
	}
	return seed
}

// logGrantKeyDomainSeparation states, once at boot, which key signs grants, which
// key is the fleet update/publisher root, and how the grant key was derived.
//
// It asserts the separation POSITIVELY, not only on failure. The whole reason the
// two duties shared a key for as long as they did is that nothing ever stated
// which key was which — the collision was finally found by decoding a
// fleet-trust-roots key_id by hand. Everything logged here is public: the update
// root's public key is already printed by the update-signing endpoint
// registration, and the grant verifier's is published to every client in
// KRF.PUBLIC_KEY and in the node EPM.
//
// It reports the seed that is ACTUALLY provisioned (via moduleRuntimeKeySlots),
// not the one the HD identity would imply, so a dev override cannot make the log
// disagree with the running node.
func (n *Node) logGrantKeyDomainSeparation(updateRootPath string) {
	if n == nil {
		return
	}
	grantSeed, _, err := n.moduleRuntimeKeySlots()
	if err != nil {
		log.Warnf("Licensing grant signing key unavailable: %v. This node will issue NO module-delivery grants.", err)
		return
	}
	if len(grantSeed) != pqcrypto.MLDSASeedSize {
		// No error, just no key material — a node with neither an HD identity nor
		// a legacy on-disk one. Say that plainly rather than reporting a nil error.
		log.Warnf("No licensing grant signing key is provisioned (this node has no HD identity and no legacy signing identity). It will issue NO module-delivery grants.")
		return
	}
	scheme := n.grantSigningKeyScheme(grantSeed)

	if reason := grantSigningKeyDomainConflict(grantSeed, n.updateRootSigningSeed()); reason != "" {
		log.Errorf(
			"KEY DOMAIN COLLISION: %s. Grant key derivation: %s. Module-delivery grants will be REFUSED on this node. See graph/tasks/sdn-grant-verifier-key-domain-separation.md.",
			reason, scheme,
		)
		return
	}

	grantPub, err := grantVerifierFromSeed(grantSeed)
	if err != nil {
		log.Warnf("Licensing grant signing key does not yield a usable verifier key: %v", err)
		return
	}
	grantPath := licensingGrantKeyPathLabel
	if n.identity != nil && strings.TrimSpace(n.identity.GrantSigningKeyPath) != "" {
		grantPath = n.identity.GrantSigningKeyPath
	}

	updateRoot := n.updateRootSigningSeed()
	if len(updateRoot) != pqcrypto.MLDSASeedSize {
		log.Infof(
			"Key domain separation OK: licensing grant verifier %x (%s, %s). This node holds no fleet update/publisher root, so it signs no update manifests.",
			grantPub, grantPath, scheme,
		)
		return
	}
	updateRootPub, err := grantVerifierFromSeed(updateRoot)
	if err != nil {
		return
	}
	log.Infof(
		"Key domain separation OK: licensing grant verifier %x (%s, %s) is distinct from the fleet update/publisher root %x (%s). Grants and fleet code authority do not share a key.",
		grantPub, grantPath, scheme, updateRootPub, updateRootPath,
	)
}

// grantSigningKeyScheme names WHICH derivation produced the grant seed that was
// actually provisioned. It identifies the source by comparing the resolved seed
// against each possible origin rather than by re-walking moduleRuntimeKeySlots'
// branches, so it cannot drift out of agreement with the resolution it describes.
//
// Two schemes coexist in the fleet by design (HD for mnemonic identities, HKDF for
// legacy on-disk ones). A host that does not say which one it used is
// undiagnosable from a log — SEAL COUNCIL condition, HEPHAESTUS 2026-08-07.
func (n *Node) grantSigningKeyScheme(seed []byte) string {
	if len(seed) != pqcrypto.MLDSASeedSize {
		return grantKeySchemeNone
	}
	if n != nil && n.identity != nil {
		if raw, err := n.identity.RawGrantSigningKey(); err == nil && bytes.Equal(raw, seed) {
			return grantKeySchemeHD
		}
	}
	if bytes.Equal(readDevRuntimeKeySlotEnv("SDN_DEV_PROVIDER_SIGNING_SEED_HEX", pqcrypto.MLDSASeedSize), seed) {
		return grantKeySchemeEnv
	}
	return grantKeySchemeLegacy
}

// grantSigningKeyDomainConflict is the structural guard the owner ruling requires:
// the key that signs licensing grants and the key that is the fleet update /
// publisher-of-record root must not be the same key. It returns "" when they are
// properly separated, and an operator-readable reason when they are not.
//
// It compares the SEEDS and, independently, the derived PUBLIC keys. Seed equality
// is the direct question; public-key equality is the one that actually matters to a
// verifier and is what would still catch a future path where the two lanes reach the
// same key by different routes. Constant-time comparison throughout — these are
// secrets, and a guard that leaks timing about them is a worse trade than the guard
// is worth.
//
// An ABSENT update root (no HD identity loaded, so no update signing endpoint is
// registered — see api.registerUpdateSigningRoutes) is not a conflict: there is no
// second authority to collide with.
func grantSigningKeyDomainConflict(grantSeed, updateRootSeed []byte) string {
	if len(grantSeed) != pqcrypto.MLDSASeedSize {
		return ""
	}
	if len(updateRootSeed) != pqcrypto.MLDSASeedSize {
		return ""
	}

	if subtle.ConstantTimeCompare(grantSeed, updateRootSeed) == 1 {
		return "the licensing grant signing seed is BYTE-IDENTICAL to the fleet update/publisher root seed (the node's sdn-pq-hd-purpose-v2 publication key); one key would hold both fleet code authority and every anonymous browser grant"
	}

	grantPub, err := grantVerifierFromSeed(grantSeed)
	if err != nil {
		return fmt.Sprintf("the licensing grant signing seed does not yield a usable ML-DSA-65 verification key: %v", err)
	}
	updateRootPub, err := grantVerifierFromSeed(updateRootSeed)
	if err != nil {
		// The update root is not this lane's to validate. If it is unusable the
		// update lane refuses itself; there is no grant-side conflict.
		return ""
	}
	if subtle.ConstantTimeCompare(grantPub, updateRootPub) == 1 {
		return fmt.Sprintf(
			"the licensing grant verifier key %x is the SAME ML-DSA-65 public key as the fleet update/publisher root; publishing it on the grant surface would publish the cluster's code-authority key",
			grantPub,
		)
	}
	return ""
}

// updateRootSigningSeed returns the 32-byte ML-DSA-65 seed of the key that signs
// update manifests and module publication statements — i.e. the OTHER side of the
// domain-separation guard: the node's sdn-pq-hd-purpose-v2 publication seed. nil
// when this node has no such key, which is also the condition under which the
// update signing endpoint is not registered.
//
// Deliberately reads through the same accessor the update lane uses
// (Node.PublicationSeed, via api.nodeSigningKeyProvider) so the guard can never be
// comparing against a key the update lane does not actually use.
func (n *Node) updateRootSigningSeed() []byte {
	if n == nil {
		return nil
	}
	raw := n.PublicationSeed()
	if len(raw) != pqcrypto.MLDSASeedSize {
		return nil
	}
	return raw
}

func readDevRuntimeKeySlotEnv(name string, size int) []byte {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return nil
	}
	raw = strings.TrimPrefix(strings.ToLower(raw), "0x")
	decoded, err := hex.DecodeString(raw)
	if err != nil || len(decoded) != size {
		return nil
	}
	return decoded
}

func (n *Node) loadLegacyServerIdentity() (*keys.Identity, error) {
	basePath := n.serverKeyBasePath()
	if basePath == "" {
		return nil, nil
	}

	keyMgr, err := keys.NewManager(basePath)
	if err != nil {
		return nil, fmt.Errorf("create server key manager: %w", err)
	}
	if !keyMgr.HasIdentity() {
		return nil, nil
	}

	identity, err := keyMgr.LoadIdentity()
	if errors.Is(err, keys.ErrKeyNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load server identity: %w", err)
	}
	return identity, nil
}

func (n *Node) serverKeyBasePath() string {
	if n == nil || n.config == nil {
		return ""
	}

	if basePath := strings.TrimSpace(n.config.Setup.DataPath); basePath != "" {
		return basePath
	}

	storagePath := strings.TrimSpace(n.config.Storage.Path)
	if storagePath == "" {
		return ""
	}
	return filepath.Dir(storagePath)
}

func (n *Node) resolveRuntimeIPFSAPIURL() string {
	if n == nil {
		return ""
	}
	if configured := strings.TrimSpace(n.config.Admin.IPFSAPIURL); configured != "" {
		return configured
	}
	const localKuboAPIURL = "http://127.0.0.1:5001"
	if isRuntimeIPFSAPIReachable(localKuboAPIURL) {
		return localKuboAPIURL
	}
	return ""
}

func isRuntimeIPFSAPIReachable(rawURL string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 750*time.Millisecond)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(rawURL, "/")+"/api/v0/version", nil)
	if err != nil {
		return false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode > 0 && resp.StatusCode < 500
}

// bootstrapLicensingModule configures the licensing runtime from scratch and
// then provisions the WHOLE catalog. It is a BOOT path, and only a boot path.
//
// `server_configure_runtime` is a session reset, not a refresh: the key server
// answers it by dropping every pending challenge, every issued grant and every
// module publication, and by discarding its ephemeral keypair
// (key_server.cpp key_server_configure_runtime -> clear_pending_challenges /
// clear_pending_grants / clear_publications). That is correct for "configure".
// It is catastrophic as a reaction to "a module was published", which is what
// this function used to be wired to — see publishCatalogAssets and
// graph/tasks/sdn-delivery-first-attempt-bar-remaining-modes.md.
func bootstrapLicensingModule(mod *modulert.Module, reg *license.PluginRegistry) error {
	if mod == nil {
		return fmt.Errorf("licensing module is required")
	}
	if reg == nil {
		return nil
	}

	if err := configureLicensingRuntime(mod.InvokeMethodFrames, mod.NodeContext()); err != nil {
		return err
	}
	configureLicensingDeliveryAdmission(reg)
	return publishCatalogAssets(mod, reg, nil)
}

// configureLicensingRuntime gives a licensing instance its settings
// (server_configure_runtime), invoking it through invoke.
func configureLicensingRuntime(invoke modulert.FrameInvoker, nodeCtx *modulert.NodeContext) error {
	configFrame, err := buildLicensingRuntimeConfigFrame(nodeCtx)
	if err != nil {
		return err
	}
	configResponse, err := invoke(licensingInvokeContext(), "server_configure_runtime", []modulert.InvokeInputFrame{
		{
			PortID:         "config",
			SchemaName:     "LCF.fbs",
			FileIdentifier: "$LCF",
			RootTypeName:   "LCF",
			Payload:        configFrame,
		},
	})
	if err != nil {
		return fmt.Errorf("configure licensing runtime: %w", err)
	}
	if !flatbuffers.BufferHasIdentifier(configResponse, "$LCF") {
		return fmt.Errorf("configure licensing runtime returned %d bytes without $LCF identifier", len(configResponse))
	}
	return nil
}

// licensingDeliveryAdmission is the node's module-delivery admission gate
// (internal/license/delivery_admission.go). The plugin manager wraps every
// module-delivery stream handler with it; the licensing bootstrap gives it the
// operator's limits and the catalog's verdicts.
var licensingDeliveryAdmission = license.DefaultDeliveryAdmission()

// configureLicensingDeliveryAdmission applies grant-policy.json delivery_limits
// and tells the gate which modules are allowlisted (paid): those the admit point
// published under an allowlist that names someone. A list holding "*" admits any
// signed-in account, so it is open traffic, not a reserved lane.
func configureLicensingDeliveryAdmission(reg *license.PluginRegistry) {
	if reg == nil {
		return
	}
	licensingDeliveryAdmission.Configure(reg.GrantPolicyConfig().EffectiveDeliveryLimits(), func(moduleID string) bool {
		return reservedDeliveryModule(reg, moduleID)
	})
}

func reservedDeliveryModule(reg *license.PluginRegistry, moduleID string) bool {
	asset, ok := reg.Get(moduleID)
	if !ok {
		return false
	}
	decision := license.EvaluatePublication(asset, reg.GrantPolicyConfig())
	if !decision.Publish || decision.Policy != license.GrantPolicyAllowlist {
		return false
	}
	for _, xpub := range asset.AllowedXpubs {
		if strings.TrimSpace(xpub) == license.AnyAccountXpub {
			return false
		}
	}
	return true
}

// publishCatalogAssets provisions content keys into the ALREADY-CONFIGURED
// licensing runtime for the named assets, or for the whole catalog when ids is
// empty. It never reconfigures the runtime, so publishing a module does not
// interrupt a delivery already in flight for a different one.
//
// This is the incremental publish path. It exists because re-running the boot
// bootstrap on every publish is what made three unrelated-looking errors appear
// in fresh gallery loads: a browser mid-handshake would meet
// "invalid licensing grant identifier" (its challenge/grant was cleared), or
// "requested module publication was not found" (its module had been cleared and
// not yet re-added), or a dial that never answered (42 serial guest invocations
// holding the module mutex). One publish, one module.
func publishCatalogAssets(mod *modulert.Module, reg *license.PluginRegistry, ids []string) error {
	if mod == nil {
		return fmt.Errorf("licensing module is required")
	}
	if reg == nil {
		return nil
	}

	var scope map[string]struct{}
	if len(ids) > 0 {
		scope = make(map[string]struct{}, len(ids))
		for _, id := range ids {
			if trimmed := strings.TrimSpace(id); trimmed != "" {
				scope[trimmed] = struct{}{}
			}
		}
		if len(scope) == 0 {
			return nil
		}
	}

	// ADMIT POINT (graph/tasks/sdn-allowed-xpubs-not-enforced.md, P1).
	//
	// Everything below this line hands the licensing runtime a module's
	// CONTENT KEY. Once a key is inside the guest the key server decides who
	// gets a grant for it, and its rule for an empty ALLOWED_XPUBS is
	// "unrestricted" — which is how a throwaway identity was granted
	// com.orbpro.ffm. The host cannot and should not make grant decisions,
	// but it does decide which keys it provisions at all, and provisioning a
	// key for a module that declares a restriction it cannot express is the
	// thing that fails open. So the gate is here: refuse the key, and no
	// grant for that module is reachable by any path. The admit point is the
	// SAME ruling on the incremental path as on the boot path — scoping which
	// assets are considered never widens what may be published.
	plan := planCatalogPublication(reg, scope)

	nodeCtx := mod.NodeContext()
	if nodeCtx == nil || nodeCtx.HostSecrets == nil {
		return fmt.Errorf("licensing module has no host secrets to provision content keys into")
	}
	licensingContentKeysMu.Lock()
	defer licensingContentKeysMu.Unlock()
	contentKeys := licensingContentKeyEntries(nodeCtx.Config)

	var publishErrs []error
	for _, asset := range plan.Admitted {
		fail := func(err error) {
			publishErrs = append(publishErrs, err)
			_ = reg.SetRuntimeStatus(asset.ID, "error", err.Error())
		}
		protectedContent, _, err := reg.ReadEncryptedBundle(asset.ID)
		if err != nil {
			fail(fmt.Errorf("read encrypted bundle for %q: %w", asset.ID, err))
			continue
		}
		contentKey, err := reg.ReadBundleKey(asset.ID)
		if err != nil {
			fail(fmt.Errorf("read bundle key for %q: %w", asset.ID, err))
			continue
		}
		if err := provisionPublicationAsset(mod, nodeCtx, asset, protectedContent, contentKey, &contentKeys); err != nil {
			fail(err)
			continue
		}

		// Provision policy-retained previous versions alongside the current
		// version so older clients and previews stay grantable across ships
		// and daemon restarts (stack #2678).
		for _, prev := range reg.RetainedVersions(asset.ID) {
			prevBytes, _, err := reg.ReadEncryptedBundleVersion(asset.ID, prev.Version)
			if err != nil {
				log.Warnf("grant-audit dir=publish module=%s version=%s retained=true outcome=error cause=%q",
					asset.ID, prev.Version, err.Error())
				continue
			}
			prevKey, err := reg.ReadBundleKeyVersion(asset.ID, prev.Version)
			if err != nil {
				log.Warnf("grant-audit dir=publish module=%s version=%s retained=true outcome=error cause=%q",
					asset.ID, prev.Version, err.Error())
				continue
			}
			if err := provisionPublicationAsset(mod, nodeCtx, prev, prevBytes, prevKey, &contentKeys); err != nil {
				log.Warnf("grant-audit dir=publish module=%s version=%s retained=true outcome=error cause=%q",
					asset.ID, prev.Version, err.Error())
				continue
			}
			log.Infof("grant-audit dir=publish module=%s version=%s retained=true outcome=provisioned",
				asset.ID, prev.Version)
		}

		if err := reg.SetRuntimeStatus(asset.ID, "stopped", "published via licensing runtime"); err != nil {
			log.Warnf("Unable to update runtime status for plugin %q: %v", asset.ID, err)
		}

		scheduleSupersededRetirement(mod, reg, asset, contentKeys)
	}

	return errors.Join(publishErrs...)
}

// provisionPublicationAsset validates, provisions the content key secret, and
// publishes one encrypted module version into the licensing runtime.
// Caller must hold licensingContentKeysMu.
func provisionPublicationAsset(
	mod *modulert.Module,
	nodeCtx *modulert.NodeContext,
	asset *license.PluginAsset,
	protectedContent []byte,
	contentKey []byte,
	contentKeys *[]any,
) error {
	// licensing/core seals grants for X25519+ML-KEM-768 protected publications
	// only; a classical bundle (no $ENC-bearing $REC trailer) is refused here,
	// by name, rather than handed to the key server.
	if !hasEncryptedPublicationRecordCollection(protectedContent) {
		return fmt.Errorf("publish module %q: the artifact is not a protected publication ($REC trailer with $ENC); re-encrypt it with encryptBytesForRecipient: %w", asset.ID, pqcrypto.ErrClassicalRefused)
	}

	descriptorFrame, err := buildPublicationDescriptorFrame(asset)
	if err != nil {
		return fmt.Errorf("build publication descriptor for %q: %w", asset.ID, err)
	}
	// The content key reaches the key server as a host-held secret: config content_keys names the secret
	// for the descriptor's KEY_ID, the policy approves its lane for this artifact, and secrets.get answers it.
	entry := publicationContentKey(asset)
	if err := approveLicensingSecretLane(nodeCtx.CapabilityPolicy, mod, entry["secret_id"].(string)); err != nil {
		return fmt.Errorf("approve content key lane for %q: %w", asset.ID, err)
	}
	nodeCtx.HostSecrets.Set(entry["secret_id"].(string), contentKey)
	*contentKeys = withContentKeyEntry(*contentKeys, entry)
	if err := mod.SetConfigValue("content_keys", *contentKeys); err != nil {
		return fmt.Errorf("configure content key for %q: %w", asset.ID, err)
	}

	publishResponse, err := mod.InvokeMethodFrames(licensingInvokeContext(), "server_publish_module", []modulert.InvokeInputFrame{
		{
			PortID:         "module_descriptor",
			SchemaName:     "PLG.fbs",
			FileIdentifier: "$PLG",
			RootTypeName:   "PLG",
			Payload:        descriptorFrame,
		},
		{
			PortID:         "protected_content",
			SchemaName:     "FIL.fbs",
			FileIdentifier: "$FIL",
			RootTypeName:   "FIL",
			Payload:        buildProtectedContentFrame(asset, protectedContent),
		},
	})
	if err != nil {
		return fmt.Errorf("publish module %q: %w", asset.ID, err)
	}
	if !flatbuffers.BufferHasIdentifier(publishResponse, "$PLG") {
		return fmt.Errorf("publish module %q returned %d bytes without $PLG identifier", asset.ID, len(publishResponse))
	}
	// The answer names the version's copy in Kubo, which the version holds
	// until it is retired.
	licensingCopies.record(publicationKeyID(asset), publishResponse)
	// This version is active again even if it was retired before.
	licensingDeliveryAdmission.ReinstateKeyID(publicationKeyID(asset))
	return nil
}

// Retiring superseded versions.
//
// A module's KEY_ID is <moduleId>:<version>, and each release of an OrbPro core
// module is its own version with its own content key (d_R). The plugin registry
// keeps ONE version per module, but the licensing runtime kept every version it
// was ever handed: the old KEY_ID's host secret, its content_keys entry and the
// key server's publication all stayed, and the old version stayed grantable
// until the node restarted. Now publishing a version schedules the module's
// other versions for retirement after a grace period (grant-policy.json
// retire_superseded_after_seconds; default 10 minutes, maximum 2 hours), so a
// console that loaded the old release a moment ago can still finish its
// handshake. Retiring a KEY_ID:
//
//   - refuses new handshakes for it at the host (the delivery admission gate
//     answers its $LCH with version_retired);
//   - asks the key server to zero its publication, when the licensing module
//     declares server_retire_module (input: the version's $PLG on
//     "module_descriptor", as server_publish_module takes it). Modules that do
//     not declare it keep the copy in guest memory, unreachable behind the
//     gate, until the next server_configure_runtime;
//   - drops its content_keys entry;
//   - zeroes and drops the host secret licensing/content/<KEY_ID>, and revokes
//     the secrets lane approved for it.
//
// A version published again before its retirement fires is current and is left
// alone.

// licensingRetireMethodID is the key server method that zeroes one publication.
const licensingRetireMethodID = "server_retire_module"

// scheduleLicensingRetirement runs f after d. Tests replace it.
var scheduleLicensingRetirement = func(d time.Duration, f func()) { time.AfterFunc(d, f) }

var (
	licensingRetirementsMu sync.Mutex
	licensingRetirements   = make(map[string]struct{})
)

// scheduleSupersededRetirement schedules every content_keys KEY_ID of asset's
// module other than asset's own. The caller holds licensingContentKeysMu.
func scheduleSupersededRetirement(mod *modulert.Module, reg *license.PluginRegistry, asset *license.PluginAsset, contentKeys []any) {
	moduleID := strings.TrimSpace(asset.ID)
	current := publicationKeyID(asset)
	grace := reg.GrantPolicyConfig().RetireSupersededAfter()
	for _, keyID := range moduleContentKeyIDs(contentKeys, moduleID) {
		if keyID == current || (reg != nil && reg.IsActiveVersionKeyID(moduleID, keyID)) {
			continue
		}
		licensingRetirementsMu.Lock()
		_, scheduled := licensingRetirements[keyID]
		licensingRetirements[keyID] = struct{}{}
		licensingRetirementsMu.Unlock()
		if scheduled {
			continue
		}
		log.Infof("grant-audit dir=retire module=%s version=%s outcome=scheduled after=%s superseded_by=%s",
			moduleID, strings.TrimPrefix(keyID, moduleID+":"), grace, strings.TrimSpace(asset.Version))
		keyID := keyID
		scheduleLicensingRetirement(grace, func() {
			licensingRetirementsMu.Lock()
			delete(licensingRetirements, keyID)
			licensingRetirementsMu.Unlock()
			retired, err := retireSupersededPublication(mod, reg, moduleID, keyID)
			if err != nil {
				log.Errorf("grant-audit dir=retire module=%s key_id=%s outcome=error cause=%q", moduleID, keyID, err.Error())
			}
			if retired {
				releaseRetiredCopy(moduleID, keyID)
			}
		})
	}
}

// moduleContentKeyIDs lists the content_keys KEY_IDs that belong to moduleID.
func moduleContentKeyIDs(contentKeys []any, moduleID string) []string {
	prefix := moduleID + ":"
	var ids []string
	for _, e := range contentKeys {
		entry, ok := e.(map[string]any)
		if !ok {
			continue
		}
		keyID, _ := entry["key_id"].(string)
		if strings.HasPrefix(keyID, prefix) && len(keyID) > len(prefix) {
			ids = append(ids, keyID)
		}
	}
	return ids
}

// retireSupersededPublication retires one superseded KEY_ID of moduleID. It
// reports false when the version is current again and was left alone.
func retireSupersededPublication(mod *modulert.Module, reg *license.PluginRegistry, moduleID, keyID string) (bool, error) {
	if mod == nil {
		return false, fmt.Errorf("licensing module is required")
	}
	licensingContentKeysMu.Lock()
	defer licensingContentKeysMu.Unlock()

	if reg != nil && reg.IsActiveVersionKeyID(moduleID, keyID) {
		return false, nil
	}
	nodeCtx := mod.NodeContext()
	if nodeCtx == nil {
		return false, fmt.Errorf("licensing module has no node context")
	}
	version := strings.TrimPrefix(keyID, moduleID+":")

	// The host refuses it first, so nothing new starts while the rest runs.
	licensingDeliveryAdmission.RetireKeyID(keyID)

	var errs []error
	keyServer := "kept-until-reconfigure"
	if licensingModuleDeclaresMethod(mod, licensingRetireMethodID) {
		frame, err := buildPublicationDescriptorFrame(&license.PluginAsset{ID: moduleID, Version: version})
		if err == nil {
			_, err = mod.InvokeMethodFrames(licensingInvokeContext(), licensingRetireMethodID, []modulert.InvokeInputFrame{{
				PortID:         "module_descriptor",
				SchemaName:     "PLG.fbs",
				FileIdentifier: "$PLG",
				RootTypeName:   "PLG",
				Payload:        frame,
			}})
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("key server retire %q: %w", keyID, err))
			keyServer = "error"
		} else {
			keyServer = "zeroed"
		}
	}

	secretID := licensingContentKeySecretPrefix + keyID
	contentKeys := licensingContentKeyEntries(nodeCtx.Config)
	kept := contentKeys[:0]
	for _, e := range contentKeys {
		if entry, ok := e.(map[string]any); ok && entry["key_id"] == keyID {
			if id, _ := entry["secret_id"].(string); id != "" {
				secretID = id
			}
			continue
		}
		kept = append(kept, e)
	}
	if err := mod.SetConfigValue("content_keys", kept); err != nil {
		errs = append(errs, fmt.Errorf("drop content key entry %q: %w", keyID, err))
	}
	if nodeCtx.HostSecrets != nil {
		nodeCtx.HostSecrets.Delete(secretID)
	}
	if policy := nodeCtx.CapabilityPolicy; policy != nil {
		capability := modulert.SecretsCapabilityPrefix + secretID
		if policy.IsApproved(mod.ContentHash(), capability) {
			if err := policy.Revoke(mod.ContentHash(), capability); err != nil {
				errs = append(errs, fmt.Errorf("revoke secrets lane %q: %w", secretID, err))
			}
		}
	}

	log.Infof("grant-audit dir=retire module=%s version=%s outcome=retired key_server=%s host_secret=dropped",
		moduleID, version, keyServer)
	return true, errors.Join(errs...)
}

// releaseRetiredCopy unpins the Kubo copy of a retired version. It runs after
// the retirement has let go of licensingContentKeysMu: while Kubo collects
// garbage an unpin waits, and a publish must not wait behind it.
func releaseRetiredCopy(moduleID, keyID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
	defer cancel()
	version := strings.TrimPrefix(keyID, moduleID+":")
	cid, err := licensingCopies.release(ctx, keyID)
	switch {
	case err != nil:
		log.Warnf("grant-audit dir=retire module=%s version=%s kubo_copy=%s outcome=still-pinned cause=%q", moduleID, version, cid, err.Error())
	case cid != "":
		log.Infof("grant-audit dir=retire module=%s version=%s kubo_copy=%s outcome=unpinned", moduleID, version, cid)
	}
}

func licensingModuleDeclaresMethod(mod *modulert.Module, methodID string) bool {
	manifest := mod.Manifest()
	if manifest == nil {
		return false
	}
	for _, method := range manifest.Methods {
		if method.MethodID == methodID {
			return true
		}
	}
	return false
}

// catalogPublicationPlan is the host's admit-point ruling over the whole
// catalog: which modules get a content key provisioned into the licensing
// runtime, and which are refused before any key leaves the host.
type catalogPublicationPlan struct {
	Admitted  []*license.PluginAsset
	Refused   []string
	Open      []string
	Decisions []license.PublicationDecision
}

// planCatalogPublication rules on every catalog asset and writes the boot
// ledger. It provisions nothing itself, so the ruling can be asserted in a test
// without a live WASM runtime — which is the whole reason the P1 went
// unnoticed: nothing tested the decision, only the plumbing around it.
// planCatalogPublication rules on the catalog. A nil scope means the whole
// catalog (a boot ruling, which also writes the standing open/refused ledger);
// a non-nil scope restricts the ruling to those asset IDs, which is what an
// incremental publish needs — the same decision per asset, without re-stating a
// 42-line ledger for a one-module change.
func planCatalogPublication(reg *license.PluginRegistry, scope map[string]struct{}) catalogPublicationPlan {
	plan := catalogPublicationPlan{}
	if reg == nil {
		return plan
	}
	policyCfg := reg.GrantPolicyConfig()

	for _, asset := range catalogPublicationAssets(reg) {
		if scope != nil {
			if _, wanted := scope[asset.ID]; !wanted {
				continue
			}
		}
		decision := license.EvaluatePublication(asset, policyCfg)
		plan.Decisions = append(plan.Decisions, decision)
		if !decision.Publish {
			plan.Refused = append(plan.Refused, asset.ID)
			log.Errorf("%s", license.FormatPublicationAudit(decision))
			_ = reg.SetRuntimeStatus(asset.ID, "refused", decision.Reason)
			continue
		}
		if license.IsOpenGrantPolicy(decision.Policy) {
			plan.Open = append(plan.Open, asset.ID)
		}
		log.Infof("%s", license.FormatPublicationAudit(decision))
		plan.Admitted = append(plan.Admitted, asset)
	}

	// The standing ledger. Every boot names the full open set, so an "open
	// for now" can never quietly become an open forever: the operator sees
	// the list, and closing it is one edit to grant-policy.json. A scoped
	// ruling is not a census, so it does not restate the census.
	if scope != nil {
		return plan
	}
	if len(plan.Open) > 0 {
		sort.Strings(plan.Open)
		log.Warnf(
			"grant-audit summary: %d module(s) grant to ANY identity that passes the licensing challenge — %s. "+
				"This is a declared policy, not a default. To close it, set enforce_allowlist_only or a per-module \"allowlist\" rule in <plugin-root>/%s.",
			len(plan.Open), strings.Join(plan.Open, ", "), license.GrantPolicyFileName,
		)
	}
	if len(plan.Refused) > 0 {
		sort.Strings(plan.Refused)
		log.Errorf(
			"grant-audit summary: %d module(s) REFUSED publication and can issue NO grants — %s. Entitle them (allowed_xpubs) or declare them open in <plugin-root>/%s.",
			len(plan.Refused), strings.Join(plan.Refused, ", "), license.GrantPolicyFileName,
		)
	}
	return plan
}

func buildLicensingRuntimeConfigFrame(nodeCtx *modulert.NodeContext) ([]byte, error) {
	if nodeCtx == nil {
		return nil, fmt.Errorf("licensing node context is required")
	}
	// A REFUSED slot is not a missing slot. The host has the key and declined to
	// provision it; say so, because "slot missing" would send an operator hunting
	// for a key that is present and fine. This is the fail-closed end of the
	// grant/update-root domain separation guard (owner ruling 2026-08-07): with the
	// slot refused, no grant can be signed at all — the licensing runtime never
	// gets configured.
	if reason := nodeCtx.KeySlotRefusals[providerSigningSlotID]; reason != "" {
		return nil, fmt.Errorf(
			"licensing runtime REFUSED: the host declined to provision key slot %q — %s. Module-delivery grants are disabled until the grant signing key is a distinct child of the node identity (%s)",
			providerSigningSlotID, reason, licensingGrantKeyPathLabel,
		)
	}

	providerPeerID := strings.TrimSpace(nodeCtx.PeerID)
	if providerPeerID == "" {
		return nil, fmt.Errorf("licensing node context peer id is required")
	}
	keySlots := nodeCtx.KeySlots
	if len(keySlots) == 0 {
		return nil, fmt.Errorf("licensing node context key slots are required")
	}
	if raw := keySlots[providerSigningSlotID]; len(raw) != pqcrypto.MLDSASeedSize {
		return nil, fmt.Errorf("provider signing slot %q must contain a %d-byte ML-DSA-65 seed", providerSigningSlotID, pqcrypto.MLDSASeedSize)
	}
	wrappingSlot, hasWrapping := keySlots[providerWrappingSlotID]
	if hasWrapping && len(wrappingSlot) != pqcrypto.HybridSeedSize {
		return nil, fmt.Errorf("provider wrapping slot %q must contain a %d-byte X25519+ML-KEM-768 seed", providerWrappingSlotID, pqcrypto.HybridSeedSize)
	}

	builder := flatbuffers.NewBuilder(256)

	// The guest cannot derive this itself any more (keyslot.get was removed; only
	// keyslot.sign / keyslot.unwrap remain), so the host must publish the 1,952-byte
	// ML-DSA-65 verification key of the seed held in the provider signing slot.
	// This is a PUBLIC key by construction — it is what every client verifies grants
	// against — and it never leaves the slot boundary as secret material.
	providerSigningPublic, err := grantVerifierFromSeed(keySlots[providerSigningSlotID])
	if err != nil {
		return nil, fmt.Errorf("derive provider signing public key: %w", err)
	}

	providerPeerIDOffset := builder.CreateString(providerPeerID)
	signingKeyRefOffset := buildKeyReferenceFrame(
		builder,
		providerSigningKeyID,
		providerSigningSlotID,
		keyReferenceRoleProviderSigning,
		keyReferenceAlgorithmMlDsa65Seed,
		1,
		providerSigningPublic,
	)
	// The X25519+ML-KEM-768 wrapping key deliberately carries no PUBLIC_KEY: the key
	// server reads PUBLIC_KEY only off PROVIDER_SIGNING_KEY and never off the
	// wrapping reference. Adding it here would publish a field nothing consumes.
	// licensing/core takes the wrapping reference as optional; a node without a
	// hybrid key (legacy on-disk identity) names none.
	wrappingKeyRefOffset := flatbuffers.UOffsetT(0)
	if hasWrapping {
		wrappingKeyRefOffset = buildKeyReferenceFrame(
			builder,
			providerWrappingKeyID,
			providerWrappingSlotID,
			keyReferenceRoleProviderWrapping,
			keyReferenceAlgorithmHybridX25519MlKem768Seed,
			1,
			nil,
		)
	}

	lcf.LCFStart(builder)
	lcf.LCFAddMESSAGE_TYPE(builder, licensingConfigMessageTypeConfigure)
	lcf.LCFAddROLE(builder, licensingConfigRoleProvider)
	lcf.LCFAddPROVIDER_PEER_ID(builder, providerPeerIDOffset)
	lcf.LCFAddPROVIDER_SIGNING_KEY(builder, signingKeyRefOffset)
	if wrappingKeyRefOffset != 0 {
		lcf.LCFAddPROVIDER_WRAPPING_KEY(builder, wrappingKeyRefOffset)
	}
	lcf.LCFAddACTIVE_KEY_VERSION(builder, 1)
	lcf.LCFAddEXPIRES_AT(builder, 0)
	lcf.LCFAddMAX_CLOCK_SKEW_MS(builder, licensingMaxClockSkewMS)
	lcf.LCFAddCHALLENGE_TTL_MS(builder, licensingChallengeTTLMS)
	root := lcf.LCFEnd(builder)
	lcf.FinishLCFBuffer(builder, root)
	return builder.FinishedBytes(), nil
}

// grantVerifierFromSeed derives the 1,952-byte ML-DSA-65 verification key for a
// provider signing seed. It MUST stay byte-identical to the derivation used by the
// signer, which is pqcrypto.MLDSA65Sign(slot) in internal/modulert/caps/keyslot.go —
// if these two ever diverge, every grant verifies against the wrong key and the
// failure is indistinguishable from a corrupt signature.
func grantVerifierFromSeed(seed []byte) ([]byte, error) {
	if len(seed) != pqcrypto.MLDSASeedSize {
		return nil, fmt.Errorf("provider signing seed must be %d bytes, got %d", pqcrypto.MLDSASeedSize, len(seed))
	}
	pub, err := pqcrypto.MLDSA65PublicKey(seed)
	if err != nil {
		return nil, err
	}
	if len(pub) != pqcrypto.MLDSA65PublicKeySize {
		return nil, fmt.Errorf("derived ML-DSA-65 public key must be %d bytes, got %d", pqcrypto.MLDSA65PublicKeySize, len(pub))
	}
	// Fail closed rather than publish a zero verifier key (upstream-sdn-3).
	if isAllZero(pub) {
		return nil, fmt.Errorf("derived ML-DSA-65 public key is all zero bytes")
	}
	return pub, nil
}

// GrantVerifierFromSeed is grantVerifierFromSeed for callers outside this
// package (the `show-identity --grant-verifier` CLI), so the CLI prints the
// key /api/module-delivery/provider advertises from the one derivation, never
// a copy of it. Returns public material only.
func GrantVerifierFromSeed(seed []byte) ([]byte, error) {
	return grantVerifierFromSeed(seed)
}

func isAllZero(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

// buildKeyReferenceFrame emits one KRF for the licensing runtime config frame.
//
// publicKey may be nil. When it is non-empty it is written to KRF.PUBLIC_KEY, which is
// the ONLY channel by which the licensing WASM key server can learn the provider's
// ML-DSA-65 verification key: it holds only the SEED in a host key slot and, since
// space-data-network-modules 54bd4be removed the in-guest derivation, it copies
// PUBLIC_KEY out of this frame and otherwise "leaves it zeroed when absent"
// (licensing/core/src/cpp/src/key_server.cpp:1107-1118). That zero array is then stamped
// into every issued grant as GRANT_VERIFIER_PUBKEY (:1158-1160), so omitting this field
// makes ML-DSA-65 verification fail for EVERY browser client. Do not drop it again.
//
// FlatBuffers requires vectors to be created BEFORE the table is started, hence the
// CreateByteVector call above KRFStart.
func buildKeyReferenceFrame(
	builder *flatbuffers.Builder,
	keyID string,
	slotID string,
	role byte,
	algorithm byte,
	version uint32,
	publicKey []byte,
) flatbuffers.UOffsetT {
	keyIDOffset := builder.CreateString(keyID)
	slotIDOffset := builder.CreateString(slotID)
	publicKeyOffset := flatbuffers.UOffsetT(0)
	if len(publicKey) > 0 {
		publicKeyOffset = builder.CreateByteVector(publicKey)
	}

	lcf.KRFStart(builder)
	lcf.KRFAddKEY_ID(builder, keyIDOffset)
	lcf.KRFAddSLOT_ID(builder, slotIDOffset)
	if publicKeyOffset != 0 {
		lcf.KRFAddPUBLIC_KEY(builder, publicKeyOffset)
	}
	switch role {
	case keyReferenceRoleProviderSigning:
		lcf.KRFAddROLE(builder, 1)
	case keyReferenceRoleProviderWrapping:
		lcf.KRFAddROLE(builder, 2)
	default:
		lcf.KRFAddROLE(builder, 0)
	}
	switch algorithm {
	case keyReferenceAlgorithmMlDsa65Seed:
		lcf.KRFAddALGORITHM(builder, keyReferenceAlgorithmMlDsa65Seed)
	case keyReferenceAlgorithmHybridX25519MlKem768Seed:
		lcf.KRFAddALGORITHM(builder, keyReferenceAlgorithmHybridX25519MlKem768Seed)
	default:
		lcf.KRFAddALGORITHM(builder, 0)
	}
	lcf.KRFAddVERSION(builder, version)
	lcf.KRFAddEXPIRES_AT(builder, 0)
	lcf.KRFAddHOST_MANAGED(builder, true)
	return lcf.KRFEnd(builder)
}

// licensingContentKeySecretPrefix names a content key's secret: "licensing/content/<KEY_ID>", the convention
// licensing/core's own suite uses.
const licensingContentKeySecretPrefix = "licensing/content/"

// licensingContentKeysMu serializes publications, which each extend the module's content_keys config.
var licensingContentKeysMu sync.Mutex

// publicationContentKeyAlgorithm is the one content_keys algorithm licensing/core
// accepts: the 96-byte X25519+ML-KEM-768 seed the module's protected publication
// (encryptBytesForRecipient) is sealed to. "aes-256-gcm" and "x25519" are refused.
const publicationContentKeyAlgorithm = "x25519-ml-kem-768"

// publicationContentKey is the content_keys config entry for an asset: its KEY_ID, the secret that holds its key,
// and the key's algorithm.
func publicationContentKey(asset *license.PluginAsset) map[string]any {
	keyID := publicationKeyID(asset)
	return map[string]any{"key_id": keyID, "secret_id": licensingContentKeySecretPrefix + keyID, "algorithm": publicationContentKeyAlgorithm}
}

// licensingContentKeyEntries is the content_keys list a module config already carries.
func licensingContentKeyEntries(config map[string]interface{}) []any {
	entries, _ := config["content_keys"].([]any)
	return append([]any(nil), entries...)
}

// withContentKeyEntry replaces the entry for the same KEY_ID, else appends.
func withContentKeyEntry(entries []any, entry map[string]any) []any {
	for i, e := range entries {
		if existing, ok := e.(map[string]any); ok && existing["key_id"] == entry["key_id"] {
			entries[i] = entry
			return entries
		}
	}
	return append(entries, entry)
}

// approveLicensingSecretLane records the operator-policy approval of the "secrets:<id>" lane for the licensing
// artifact: the host provisions this content key to this module only. An approval already present is not rewritten.
func approveLicensingSecretLane(policy *modulert.CapabilityPolicyStore, mod *modulert.Module, secretID string) error {
	capability := modulert.SecretsCapabilityPrefix + secretID
	if policy.IsApproved(mod.ContentHash(), capability) {
		return nil
	}
	_, err := policy.Approve(modulert.CapabilityApproval{
		ModuleHash: mod.ContentHash(),
		Capability: capability,
		PluginID:   mod.ID(),
		ApprovedBy: "licensing-bootstrap",
		Note:       "content key the node holds for a published module (plugin registry bundle key), served by secrets.get",
	})
	return err
}

// buildProtectedContentFrame wraps a module's encrypted delivery bytes as a $FIL (KIND File, SIZE, CONTENT).
func buildProtectedContentFrame(asset *license.PluginAsset, protectedContent []byte) []byte {
	builder := flatbuffers.NewBuilder(len(protectedContent) + 128)
	content := builder.CreateByteVector(protectedContent)
	name := builder.CreateString(publicationKeyID(asset))
	fil.FILStart(builder)
	fil.FILAddNAME(builder, name)
	fil.FILAddKIND(builder, fil.EnumValuesfilEntryKind["File"])
	fil.FILAddSIZE(builder, uint64(len(protectedContent)))
	fil.FILAddCONTENT(builder, content)
	fil.FinishFILBuffer(builder, fil.FILEnd(builder))
	return builder.FinishedBytes()
}

func hasEncryptedPublicationRecordCollection(protectedContent []byte) bool {
	recordCollectionBytes, ok := extractPublicationRecordCollectionBytes(protectedContent)
	if !ok {
		return false
	}
	if !flatbuffers.BufferHasIdentifier(recordCollectionBytes, publicationTrailerMagicText) {
		return false
	}

	recordCollectionRoot := flatbuffers.GetUOffsetT(recordCollectionBytes)
	recordCollectionTable := flatbuffers.Table{
		Bytes: recordCollectionBytes,
		Pos:   recordCollectionRoot,
	}
	recordsOffset := flatbuffers.UOffsetT(recordCollectionTable.Offset(6))
	if recordsOffset == 0 {
		return false
	}

	recordsVector := recordCollectionTable.Vector(recordsOffset)
	for recordIndex := 0; recordIndex < recordCollectionTable.VectorLen(recordsOffset); recordIndex++ {
		recordOffset := recordsVector + flatbuffers.UOffsetT(recordIndex*4)
		recordTable := flatbuffers.Table{
			Bytes: recordCollectionBytes,
			Pos:   recordCollectionTable.Indirect(recordOffset),
		}
		standardOffset := flatbuffers.UOffsetT(recordTable.Offset(8))
		if standardOffset == 0 {
			continue
		}
		if bytes.Equal(recordTable.ByteVector(standardOffset+recordTable.Pos), []byte("ENC")) {
			return true
		}
	}
	return false
}

func extractPublicationRecordCollectionBytes(protectedContent []byte) ([]byte, bool) {
	if len(protectedContent) < publicationTrailerFooterLength {
		return nil, false
	}

	footerOffset := len(protectedContent) - publicationTrailerFooterLength
	if string(protectedContent[footerOffset+4:]) != publicationTrailerMagicText {
		return nil, false
	}

	recordCollectionLength := int(binary.LittleEndian.Uint32(protectedContent[footerOffset : footerOffset+4]))
	recordCollectionOffset := footerOffset - recordCollectionLength
	if recordCollectionLength <= 0 || recordCollectionOffset < 0 {
		return nil, false
	}

	return protectedContent[recordCollectionOffset:footerOffset], true
}

func buildPublicationDescriptorFrame(asset *license.PluginAsset) ([]byte, error) {
	return buildDescriptorFrame(asset, nil)
}

// buildDescriptorFrame builds the $PLG for an asset; a non-nil verdict makes it
// a listing (LISTING_STATUS, ENCRYPTED_WASM_HASH, ENCRYPTED_WASM_SIZE).
func buildDescriptorFrame(asset *license.PluginAsset, verdict *listingVerdict) ([]byte, error) {
	if asset == nil {
		return nil, fmt.Errorf("publication asset is required")
	}
	pluginID := strings.TrimSpace(asset.ID)
	version := strings.TrimSpace(asset.Version)
	if pluginID == "" || version == "" {
		return nil, fmt.Errorf("publication asset id and version are required")
	}

	builder := flatbuffers.NewBuilder(512)
	pluginIDOffset := builder.CreateString(pluginID)
	nameOffset := builder.CreateString(pluginID)
	versionOffset := builder.CreateString(version)
	descriptionOffset := builder.CreateString("Protected module publication")

	requiredScopeOffset := flatbuffers.UOffsetT(0)
	if requiredScope := strings.TrimSpace(asset.RequiredScopeOrDefault()); requiredScope != "" {
		requiredScopeOffset = builder.CreateString(requiredScope)
	}

	keyIDOffset := builder.CreateString(publicationKeyID(asset))

	allowedXpubsOffset := flatbuffers.UOffsetT(0)
	if len(asset.AllowedXpubs) > 0 {
		xpubOffsets := make([]flatbuffers.UOffsetT, 0, len(asset.AllowedXpubs))
		for _, xpub := range asset.AllowedXpubs {
			normalized := strings.TrimSpace(xpub)
			if normalized == "" {
				continue
			}
			xpubOffsets = append(xpubOffsets, builder.CreateString(normalized))
		}
		allowedXpubsOffset = createOffsetVector(builder, xpubOffsets)
	}

	dependenciesOffset := buildDependenciesVector(builder, asset.Dependencies)

	encryptedHashOffset := flatbuffers.UOffsetT(0)
	if verdict != nil && len(verdict.encryptedHash) > 0 {
		encryptedHashOffset = builder.CreateByteVector(verdict.encryptedHash)
	}

	nowMs := uint64(time.Now().UnixMilli())

	// The listing's SHELF, written twice on purpose.
	//
	// PRIMARY_CATEGORY ($CCT capabilityClass, SDS v1.186.0) is the shelf every
	// storefront, library and search surface now groups by. PLUGIN_TYPE is the
	// retired `pluginCategory` vocabulary, kept on the wire because consumers
	// pinned before the taxonomy existed still read it — $PLG declares it a
	// FALLBACK, consulted only when PRIMARY_CATEGORY is UNSPECIFIED. The
	// migration is one-way: nothing here ever back-derives PLUGIN_TYPE from
	// PRIMARY_CATEGORY, and it could not, since several old families collapse
	// into one new class.
	//
	// Both come from the one declared source: the deployed $PMM module catalog
	// (pmm.CatalogPluginTypes), joined onto the asset by the registry. It was
	// a compile-time literal here until wave 1, which meant every module this
	// node published announced the same family regardless of what it was.
	//
	// Note the asymmetry in how the two defaults are handled, because it is the
	// defect this taxonomy fixes. PLUGIN_TYPE MUST be spelled Unspecified
	// explicitly: pluginCategory's zero value is Sensor, so an unset field
	// there reads as a confident wrong answer. PRIMARY_CATEGORY does not need
	// that care — UNSPECIFIED holds ordinal 0 — but is written explicitly
	// anyway so a reader of these bytes cannot mistake "the publisher stated
	// nothing" for "the encoder forgot the field".
	declaredType := strings.TrimSpace(asset.PluginType)
	pluginCategory, known := plg.EnumValuespluginCategory[declaredType]
	if !known {
		pluginCategory = plg.EnumValuespluginCategory[pluginCategoryUnspecified]
	}
	primaryCategory := plg.EnumValuescapabilityClass[cct.FromPluginType(declaredType)]

	// CATEGORIES is left EMPTY, and that is a statement rather than an
	// omission. It exists for modules that genuinely belong to several classes;
	// pluginCategory is single-valued, so a category derived from it is always
	// exactly one, and $PLG defines an empty list with a set PRIMARY_CATEGORY
	// to mean precisely "belongs to that one category". Writing a one-element
	// vector here would manufacture the appearance of a multi-category
	// declaration the publisher never made.

	plg.PLGStart(builder)
	plg.PLGAddPLUGIN_ID(builder, pluginIDOffset)
	plg.PLGAddNAME(builder, nameOffset)
	plg.PLGAddVERSION(builder, versionOffset)
	plg.PLGAddDESCRIPTION(builder, descriptionOffset)
	plg.PLGAddPLUGIN_TYPE(builder, pluginCategory)
	plg.PLGAddPRIMARY_CATEGORY(builder, primaryCategory)
	plg.PLGAddABI_VERSION(builder, 1)
	plg.PLGAddENCRYPTED(builder, true)
	if requiredScopeOffset != 0 {
		plg.PLGAddREQUIRED_SCOPE(builder, requiredScopeOffset)
	}
	plg.PLGAddKEY_ID(builder, keyIDOffset)
	if allowedXpubsOffset != 0 {
		plg.PLGAddALLOWED_XPUBS(builder, allowedXpubsOffset)
	}
	if dependenciesOffset != 0 {
		plg.PLGAddDEPENDENCIES(builder, dependenciesOffset)
	}
	plg.PLGAddMAX_GRANT_TIMEOUT_MS(builder, asset.GrantTimeoutLimitMs())
	if verdict != nil {
		status := plg.EnumValuespublicationState["Public"]
		if !verdict.grantable {
			status = plg.EnumValuespublicationState["Retired"]
		}
		// Public is the schema default, so on the wire a grantable listing
		// carries no LISTING_STATUS and a refused one carries Retired. A
		// listing from a node older than this verdict reads Public for
		// everything; its encrypted listings also lack ENCRYPTED_WASM_HASH,
		// which is how a gate tells the two apart.
		plg.PLGAddLISTING_STATUS(builder, status)
		if encryptedHashOffset != 0 {
			plg.PLGAddENCRYPTED_WASM_HASH(builder, encryptedHashOffset)
			plg.PLGAddENCRYPTED_WASM_SIZE(builder, verdict.encryptedSize)
		}
	}
	plg.PLGAddCREATED_AT(builder, nowMs)
	plg.PLGAddUPDATED_AT(builder, nowMs)
	root := plg.PLGEnd(builder)
	plg.FinishPLGBuffer(builder, root)
	return builder.FinishedBytes(), nil
}

// buildDependenciesVector encodes an asset's declared plugin dependencies as a
// PLG.PluginDependency vector. Every child string and table is created before
// the vector — and before the enclosing PLG table is opened by the caller — per
// flatbuffers' rule that nested objects must be finished before their parent.
func buildDependenciesVector(builder *flatbuffers.Builder, deps []license.PluginDependencyRef) flatbuffers.UOffsetT {
	if len(deps) == 0 {
		return 0
	}
	offsets := make([]flatbuffers.UOffsetT, 0, len(deps))
	for _, dep := range deps {
		pluginID := strings.TrimSpace(dep.PluginID)
		if pluginID == "" {
			continue
		}
		idOffset := builder.CreateString(pluginID)
		minOffset := flatbuffers.UOffsetT(0)
		if v := strings.TrimSpace(dep.MinVersion); v != "" {
			minOffset = builder.CreateString(v)
		}
		maxOffset := flatbuffers.UOffsetT(0)
		if v := strings.TrimSpace(dep.MaxVersion); v != "" {
			maxOffset = builder.CreateString(v)
		}
		plg.PluginDependencyStart(builder)
		plg.PluginDependencyAddPLUGIN_ID(builder, idOffset)
		if minOffset != 0 {
			plg.PluginDependencyAddMIN_VERSION(builder, minOffset)
		}
		if maxOffset != 0 {
			plg.PluginDependencyAddMAX_VERSION(builder, maxOffset)
		}
		offsets = append(offsets, plg.PluginDependencyEnd(builder))
	}
	return createOffsetVector(builder, offsets)
}

func createOffsetVector(builder *flatbuffers.Builder, offsets []flatbuffers.UOffsetT) flatbuffers.UOffsetT {
	if len(offsets) == 0 {
		return 0
	}
	builder.StartVector(4, len(offsets), 4)
	for index := len(offsets) - 1; index >= 0; index -= 1 {
		builder.PrependUOffsetT(offsets[index])
	}
	return builder.EndVector(len(offsets))
}

func publicationKeyID(asset *license.PluginAsset) string {
	return strings.TrimSpace(asset.ID) + ":" + strings.TrimSpace(asset.Version)
}
