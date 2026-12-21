package license

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
)

var (
	ErrDeliveryChallengeUnknown  = errors.New("license: unknown or expired $LCH delivery challenge")
	ErrDeliveryChallengeReplayed = errors.New("license: $LCH/$LPF delivery challenge or module-entitlement.v1 already consumed (replay rejected)")
	ErrDeliveryProofInvalid      = errors.New("license: invalid $LPF proof signature")
	ErrDeliveryNotEntitled       = errors.New("license: requester not entitled to module")
	ErrDeliveryBundleNotFound    = errors.New("license: encrypted module bundle not published")
)

// EncryptedModuleBundle represents one versioned shared encrypted WASM bundle
// (`bundle.wasm.enc` served over IPFS/CDN) whose AES-256-GCM content key
// rotates whenever the module version/epoch advances V -> V+1 (#3359).
type EncryptedModuleBundle struct {
	ModuleID       string
	Version        string
	Epoch          uint64
	ContentKey     []byte // 32-byte AES-256-GCM bundle key
	Nonce          []byte // 12-byte GCM nonce
	Ciphertext     []byte // AES-256-GCM sealed WASM bundle bytes
	PlaintextSHA   [32]byte
	BundleCID      string
}

// DeliveryChallenge ($LCH) is the fresh single-use server challenge sent to
// either a browser client (sdn-js) or a peer server node (sdn-server).
type DeliveryChallenge struct {
	ChallengeID string
	ModuleID    string
	Version     string
	Nonce       []byte // 32 random bytes
	IssuedAt    time.Time
	ExpiresAt   time.Time
}

// DeliveryProof ($LPF) is the requester's signed response proving control of
// its signing identity and binding the recipient X25519+ML-KEM-768 encryption
// public key that should receive the wrapped content key.
type DeliveryProof struct {
	ChallengeID        string
	ModuleID           string
	Version            string
	RequesterID        string            // peerID / xpub / EPM CID
	RequesterGroups    []string          // verified active $OGR group IDs (resolved server-side when GroupResolver is configured)
	RequesterSignPub   ed25519.PublicKey // 32-byte Ed25519 verification key
	RecipientPQPub     []byte            // 1216-byte X25519+ML-KEM-768 encryption public key
	EntitlementRequest string            // optional "module-entitlement.v1" token ID for anti-replay
	Signature          []byte            // Ed25519 signature over canonical $LPF preimage
}

// DeliveryGrant ($LGR) carries the buyer-specific PQ-wrapped bundle content key
// (or optional per-buyer re-encrypted bundle) that ONLY the requester's
// X25519+ML-KEM-768 private key can decapsulate.
type DeliveryGrant struct {
	GrantID            string
	ModuleID           string
	Version            string
	Epoch              uint64
	LevelID            string
	BundleCID          string
	Nonce              []byte
	PQWrappedKey       []byte // pqcrypto.EciesPQEncrypt(recipientPQPub, aad, contentKey)
	GrantSignature     []byte // provider grant-signing Ed25519 signature
	PerBuyerCiphertext []byte // populated only when PerBuyerReencrypt is requested
}

// PQModuleDeliveryServer implements authenticated, zero-touch post-quantum
// $LCH/$LPF/$LGR module delivery for both browsers and server-to-server nodes
// (#3359, T-07).
type PQModuleDeliveryServer struct {
	mu               sync.Mutex
	providerID       string
	grantSignPriv    ed25519.PrivateKey
	levels           *PaymentLevelCatalog
	groupResolver    func(subjectID string) []string
	bundles          map[string]*EncryptedModuleBundle // "moduleID@version" -> bundle
	latestVersion    map[string]string                 // moduleID -> latest version
	challenges       map[string]*DeliveryChallenge
	consumedReqs     map[string]time.Time // consumed challenge IDs & module-entitlement.v1 tokens
	challengeTTL     time.Duration
}

func NewPQModuleDeliveryServer(
	providerID string,
	grantSignPriv ed25519.PrivateKey,
	levels *PaymentLevelCatalog,
	groupResolver func(subjectID string) []string,
) *PQModuleDeliveryServer {
	return &PQModuleDeliveryServer{
		providerID:    strings.TrimSpace(providerID),
		grantSignPriv: grantSignPriv,
		levels:        levels,
		groupResolver: groupResolver,
		bundles:       make(map[string]*EncryptedModuleBundle),
		latestVersion: make(map[string]string),
		challenges:    make(map[string]*DeliveryChallenge),
		consumedReqs:  make(map[string]time.Time),
		challengeTTL:  60 * time.Second,
	}
}

// PublishEncryptedBundle encrypts wasmBytes with a fresh 32-byte AES-256-GCM
// key for (moduleID, version, epoch) so the shared encrypted artifact can be
// cached on IPFS/CDN while decryption keys are wrapped strictly per entitled
// buyer via X25519+ML-KEM-768.
func (s *PQModuleDeliveryServer) PublishEncryptedBundle(moduleID, version string, epoch uint64, wasmBytes []byte) (*EncryptedModuleBundle, error) {
	mid := strings.TrimSpace(moduleID)
	ver := strings.TrimSpace(version)
	if mid == "" || ver == "" || len(wasmBytes) == 0 {
		return nil, fmt.Errorf("license: module_id, version, and non-empty wasm bytes are required")
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	nonce := make([]byte, 12)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	aad := bundleAAD(mid, ver, epoch)
	ct := gcm.Seal(nil, nonce, wasmBytes, aad)
	cidSum := sha256.Sum256(ct)
	bundle := &EncryptedModuleBundle{
		ModuleID:     mid,
		Version:      ver,
		Epoch:        epoch,
		ContentKey:   key,
		Nonce:        nonce,
		Ciphertext:   ct,
		PlaintextSHA: sha256.Sum256(wasmBytes),
		BundleCID:    "bafkrei-mod-" + hex.EncodeToString(cidSum[:16]),
	}
	s.mu.Lock()
	s.bundles[mid+"@"+ver] = bundle
	s.latestVersion[mid] = ver
	s.mu.Unlock()
	return bundle, nil
}

// IssueChallenge mints a fresh single-use $LCH challenge for (moduleID, version).
func (s *PQModuleDeliveryServer) IssueChallenge(moduleID, version string, now time.Time) (*DeliveryChallenge, error) {
	mid := strings.TrimSpace(moduleID)
	ver := strings.TrimSpace(version)
	s.mu.Lock()
	defer s.mu.Unlock()
	if ver == "" {
		ver = s.latestVersion[mid]
	}
	if _, ok := s.bundles[mid+"@"+ver]; !ok {
		return nil, fmt.Errorf("%w: %s@%s", ErrDeliveryBundleNotFound, mid, ver)
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nonce := make([]byte, 32)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	cid := "lch-" + hex.EncodeToString(nonce[:12])
	ch := &DeliveryChallenge{
		ChallengeID: cid,
		ModuleID:    mid,
		Version:     ver,
		Nonce:       nonce,
		IssuedAt:    now,
		ExpiresAt:   now.Add(s.challengeTTL),
	}
	s.challenges[cid] = ch
	return ch, nil
}

// FulfillProof verifies $LPF (signature, single-use challenge + anti-replay on
// module-entitlement.v1 tokens, live PaymentLevel + $OGR group entitlement) and
// returns a $LGR grant carrying the content key wrapped strictly for the
// requester's X25519+ML-KEM-768 public key.
func (s *PQModuleDeliveryServer) FulfillProof(proof DeliveryProof, perBuyerReencrypt bool, now time.Time) (*DeliveryGrant, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if len(proof.RequesterSignPub) != ed25519.PublicKeySize || len(proof.Signature) != ed25519.SignatureSize {
		return nil, ErrDeliveryProofInvalid
	}
	if len(proof.RecipientPQPub) != pqcrypto.HybridPublicKeySize {
		return nil, fmt.Errorf("license: recipient PQ encryption pubkey must be %d bytes", pqcrypto.HybridPublicKeySize)
	}

	s.mu.Lock()
	ch, ok := s.challenges[proof.ChallengeID]
	if !ok {
		if _, wasConsumed := s.consumedReqs[proof.ChallengeID]; wasConsumed {
			s.mu.Unlock()
			return nil, ErrDeliveryChallengeReplayed
		}
		s.mu.Unlock()
		return nil, ErrDeliveryChallengeUnknown
	}
	if now.After(ch.ExpiresAt) || ch.ModuleID != proof.ModuleID || ch.Version != proof.Version {
		delete(s.challenges, proof.ChallengeID)
		s.mu.Unlock()
		return nil, ErrDeliveryChallengeUnknown
	}
	if tok := strings.TrimSpace(proof.EntitlementRequest); tok != "" {
		if _, dup := s.consumedReqs["ent:"+tok]; dup {
			s.mu.Unlock()
			return nil, fmt.Errorf("%w: token %s", ErrDeliveryChallengeReplayed, tok)
		}
	}
	// Verify Ed25519 signature over canonical $LPF preimage binding challenge nonce + recipient PQ key.
	preimage := DeliveryProofPreimage(ch, proof.RequesterID, proof.RecipientPQPub, proof.EntitlementRequest)
	if !ed25519.Verify(proof.RequesterSignPub, preimage, proof.Signature) {
		s.mu.Unlock()
		return nil, ErrDeliveryProofInvalid
	}
	// Consume single-use challenge and optional module-entitlement.v1 token immediately!
	delete(s.challenges, proof.ChallengeID)
	s.consumedReqs[proof.ChallengeID] = now
	if tok := strings.TrimSpace(proof.EntitlementRequest); tok != "" {
		s.consumedReqs["ent:"+tok] = now
	}
	bundle := s.bundles[ch.ModuleID+"@"+ch.Version]
	s.mu.Unlock()

	if bundle == nil {
		return nil, ErrDeliveryBundleNotFound
	}

	// Authoritative server-side group resolution (never blindly trust client claims when resolver is wired).
	activeGroups := proof.RequesterGroups
	if s.groupResolver != nil {
		activeGroups = s.groupResolver(proof.RequesterID)
	}
	if s.levels == nil {
		return nil, ErrDeliveryNotEntitled
	}
	entitled, levelID := s.levels.IsEntitled(proof.RequesterID, activeGroups, bundle.ModuleID, now)
	if !entitled {
		return nil, fmt.Errorf("%w: subject %q for %s", ErrDeliveryNotEntitled, proof.RequesterID, bundle.ModuleID)
	}

	keyToWrap := bundle.ContentKey
	grantNonce := append([]byte(nil), bundle.Nonce...)
	var perBuyerCT []byte
	if perBuyerReencrypt {
		// Re-encrypt bundle plaintext with a unique per-buyer key so buyers have
		// cryptographically isolated artifacts when required.
		plain, err := decryptBundleBytes(bundle.ContentKey, bundle.Nonce, bundle.Ciphertext, bundle.ModuleID, bundle.Version, bundle.Epoch)
		if err != nil {
			return nil, err
		}
		buyerKey := make([]byte, 32)
		buyerNonce := make([]byte, 12)
		_, _ = rand.Read(buyerKey)
		_, _ = rand.Read(buyerNonce)
		blk, err := aes.NewCipher(buyerKey)
		if err != nil {
			return nil, err
		}
		gcm, err := cipher.NewGCM(blk)
		if err != nil {
			return nil, err
		}
		perBuyerCT = gcm.Seal(nil, buyerNonce, plain, bundleAAD(bundle.ModuleID, bundle.Version, bundle.Epoch))
		keyToWrap = buyerKey
		grantNonce = buyerNonce
	}

	wrapAAD := grantWrapAAD(bundle.ModuleID, bundle.Version, bundle.Epoch, proof.RequesterID)
	wrappedKey, err := pqcrypto.EciesPQEncrypt(proof.RecipientPQPub, wrapAAD, keyToWrap)
	if err != nil {
		return nil, fmt.Errorf("license: PQ key wrap: %w", err)
	}
	grantID := "lgr-" + hex.EncodeToString(sha256.New().Sum([]byte(ch.ChallengeID+proof.RequesterID))[:10])
	var grantSig []byte
	if len(s.grantSignPriv) == ed25519.PrivateKeySize {
		grantSig = ed25519.Sign(s.grantSignPriv, grantSignPreimage(grantID, bundle.ModuleID, bundle.Version, bundle.Epoch, wrappedKey))
	}
	return &DeliveryGrant{
		GrantID:            grantID,
		ModuleID:           bundle.ModuleID,
		Version:            bundle.Version,
		Epoch:              bundle.Epoch,
		LevelID:            levelID,
		BundleCID:          bundle.BundleCID,
		Nonce:              grantNonce,
		PQWrappedKey:       wrappedKey,
		GrantSignature:     grantSig,
		PerBuyerCiphertext: perBuyerCT,
	}, nil
}

// DecryptGrantedBundle decapsulates grant.PQWrappedKey with the buyer's
// X25519+ML-KEM-768 private seed and decrypts + verifies the WASM bundle.
// Works identically for browser clients (sdn-js) and server-to-server nodes.
func DecryptGrantedBundle(
	grant *DeliveryGrant,
	sharedBundleCiphertext []byte,
	requesterID string,
	recipientPQSeed []byte,
	providerGrantSignPub ed25519.PublicKey,
) ([]byte, error) {
	if grant == nil {
		return nil, fmt.Errorf("license: nil delivery grant")
	}
	if len(providerGrantSignPub) == ed25519.PublicKeySize {
		if !ed25519.Verify(providerGrantSignPub, grantSignPreimage(grant.GrantID, grant.ModuleID, grant.Version, grant.Epoch, grant.PQWrappedKey), grant.GrantSignature) {
			return nil, fmt.Errorf("license: invalid provider $LGR grant signature")
		}
	}
	wrapAAD := grantWrapAAD(grant.ModuleID, grant.Version, grant.Epoch, requesterID)
	key, err := pqcrypto.EciesPQDecrypt(recipientPQSeed, wrapAAD, grant.PQWrappedKey)
	if err != nil || len(key) != 32 {
		return nil, fmt.Errorf("license: PQ content key decapsulation failed: %w", err)
	}
	ct := sharedBundleCiphertext
	if len(grant.PerBuyerCiphertext) > 0 {
		ct = grant.PerBuyerCiphertext
	}
	return decryptBundleBytes(key, grant.Nonce, ct, grant.ModuleID, grant.Version, grant.Epoch)
}

// DeliveryProofPreimage builds the canonical binary bytes signed by the buyer
// in $LPF, binding the server challenge, requester identity, PQ encryption key,
// and optional module-entitlement.v1 token ID.
func DeliveryProofPreimage(ch *DeliveryChallenge, requesterID string, recipientPQPub []byte, entitlementReq string) []byte {
	h := sha256.New()
	h.Write([]byte("SDN-LPF-PQ-V1\x00"))
	for _, s := range []string{ch.ChallengeID, ch.ModuleID, ch.Version, strings.TrimSpace(requesterID), strings.TrimSpace(entitlementReq)} {
		var l [4]byte
		binary.BigEndian.PutUint32(l[:], uint32(len(s)))
		h.Write(l[:])
		h.Write([]byte(s))
	}
	h.Write(ch.Nonce)
	h.Write(recipientPQPub)
	return h.Sum(nil)
}

func decryptBundleBytes(key, nonce, ct []byte, moduleID, version string, epoch uint64) ([]byte, error) {
	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	return gcm.Open(nil, nonce, ct, bundleAAD(moduleID, version, epoch))
}

func bundleAAD(moduleID, version string, epoch uint64) []byte {
	return []byte(fmt.Sprintf("sdn-wasm-bundle-v1|%s|%s|%d", moduleID, version, epoch))
}

func grantWrapAAD(moduleID, version string, epoch uint64, requesterID string) []byte {
	return []byte(fmt.Sprintf("sdn-lgr-wrap-pq-v1|%s|%s|%d|%s", moduleID, version, epoch, strings.TrimSpace(requesterID)))
}

func grantSignPreimage(grantID, moduleID, version string, epoch uint64, wrappedKey []byte) []byte {
	var buf bytes.Buffer
	buf.WriteString("SDN-LGR-SIG-V1\x00")
	buf.WriteString(grantID)
	buf.WriteByte(0)
	buf.WriteString(moduleID)
	buf.WriteByte(0)
	buf.WriteString(version)
	buf.WriteByte(0)
	var ep [8]byte
	binary.BigEndian.PutUint64(ep[:], epoch)
	buf.Write(ep[:])
	sum := sha256.Sum256(wrappedKey)
	buf.Write(sum[:])
	return buf.Bytes()
}
