package node

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
	"time"

	lcf "github.com/DigitalArsenal/spacedatastandards.org/lib/go/LCF"
	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/spacedatanetwork/sdn-server/internal/config"
	"github.com/spacedatanetwork/sdn-server/internal/keys"
	"github.com/spacedatanetwork/sdn-server/internal/license"
	"github.com/spacedatanetwork/sdn-server/internal/modulert"
	"github.com/spacedatanetwork/sdn-server/internal/modulert/caps"
	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
	"github.com/spacedatanetwork/sdn-server/internal/testsupport"
)

func TestCatalogPublicationAssetsIncludesLicensingRuntimeModule(t *testing.T) {
	t.Parallel()

	reg := writeTestPluginRegistry(
		t,
		license.PluginCatalogEntry{
			ID:            licensingModuleID,
			Version:       "0.1.0",
			RequiredScope: "orbpro:runtime",
			EncryptedPath: "licensing.wasm.enc",
			KeyPath:       "licensing.key",
			ContentType:   "application/wasm+encrypted",
		},
		license.PluginCatalogEntry{
			ID:                "com.orbpro.sgp4",
			Version:           "1.0.0",
			RequiredScope:     "orbpro.default",
			EncryptedPath:     "sgp4.wasm.enc",
			KeyPath:           "sgp4.key",
			ContentType:       "application/wasm+encrypted",
			MaxGrantTimeoutMs: 30_000,
		},
	)

	assets := catalogPublicationAssets(reg)
	if len(assets) != 2 {
		t.Fatalf("catalogPublicationAssets() count = %d, want 2", len(assets))
	}
	if got := assets[0].ID; got != "com.orbpro.sgp4" {
		t.Fatalf("catalogPublicationAssets()[0].ID = %q, want com.orbpro.sgp4", got)
	}
	if got := assets[1].ID; got != licensingModuleID {
		t.Fatalf("catalogPublicationAssets()[1].ID = %q, want %q", got, licensingModuleID)
	}
}

func TestBootstrapLicensingModulePublishesCatalogModulesAndHandlesChallenge(t *testing.T) {
	t.Parallel()

	// The grant policy is load-bearing, not decoration. 23680234 made the admit
	// point fail closed, so with the default allowlist-over-an-empty-list this
	// module is never PUBLISHED and every challenge below answers
	// module_not_found — which reads as a challenge failure and is actually an
	// admit-point refusal. This test is about the challenge handshake, so the
	// module has to be grantable first.
	reg := writeTestPluginRegistryWithGrantPolicy(
		t,
		&license.GrantPolicyConfig{DefaultPolicy: license.GrantPolicyOpen},
		license.PluginCatalogEntry{
			ID:                "com.orbpro.sgp4",
			Version:           "1.0.0",
			RequiredScope:     "orbpro.default",
			EncryptedPath:     "sgp4.wasm.enc",
			KeyPath:           "sgp4.key",
			ContentType:       "application/wasm+encrypted",
			MaxGrantTimeoutMs: 30_000,
		},
	)

	mod := newLicensingTestModule(t)
	defer func() {
		if err := mod.Close(); err != nil {
			t.Fatalf("Close() failed: %v", err)
		}
	}()

	if err := bootstrapLicensingModule(mod, reg); err != nil {
		t.Fatalf("bootstrapLicensingModule() failed: %v", err)
	}

	challengeResponse, err := handleChallengeRequest(mod, buildChallengeRequestFrame(
		"req-sgp4-001",
		"com.orbpro.sgp4",
		"1.0.0",
		"requester.orbpro.test",
		"localhost",
		"provider.orbpro.test",
	),
	)
	if err != nil {
		t.Fatalf("InvokeMethod(server_handle_message) failed: %v", err)
	}
	if !flatbuffers.BufferHasIdentifier(challengeResponse, "$LCH") {
		t.Fatalf("expected LCH challenge response identifier, got %q", challengeResponse)
	}

	messageType, role := decodeChallengeHeader(t, challengeResponse)
	if messageType != 1 {
		t.Fatalf("challenge response MESSAGE_TYPE = %d, want 1 (Response)", messageType)
	}
	if role != 1 {
		t.Fatalf("challenge response ROLE = %d, want 1 (Provider)", role)
	}
}

func TestBuildModuleNodeContextFallsBackToServerIdentity(t *testing.T) {
	t.Parallel()

	basePath := t.TempDir()
	keyMgr, err := keys.NewManager(basePath)
	if err != nil {
		t.Fatalf("NewManager() failed: %v", err)
	}
	identity, err := keyMgr.GenerateIdentity()
	if err != nil {
		t.Fatalf("GenerateIdentity() failed: %v", err)
	}

	n := &Node{
		config: &config.Config{
			Storage: config.StorageConfig{
				Path: filepath.Join(basePath, "data"),
			},
		},
	}

	nodeCtx, err := n.buildModuleNodeContext()
	if err != nil {
		t.Fatalf("buildModuleNodeContext() failed: %v", err)
	}

	// OWNER RULING 2026-08-07: the grant signer is a CHILD of the identity, never
	// the identity signing key itself.
	parentSeed := identity.SigningKey.PrivateKey[:32]
	got := nodeCtx.KeySlots[providerSigningSlotID]
	if len(got) != pqcrypto.MLDSASeedSize {
		t.Fatalf("provider signing slot must be a %d-byte ML-DSA-65 seed, got %d", pqcrypto.MLDSASeedSize, len(got))
	}
	if bytes.Equal(got, parentSeed) {
		t.Fatalf("provider signing slot is the IDENTITY SIGNING KEY (%x) — grants and fleet code authority must not share a key", got)
	}
	if want := legacyGrantSigningSeed(parentSeed); !bytes.Equal(got, want) {
		t.Fatalf("provider signing slot = %x, want the derived grant child %x", got, want)
	}
	// A legacy on-disk identity has only a classical X25519 key: it gets NO
	// wrapping slot (#1652), never the X25519 scalar.
	if got, ok := nodeCtx.KeySlots[providerWrappingSlotID]; ok {
		t.Fatalf("legacy identity provisioned a %d-byte wrapping slot; a classical X25519 key must not be offered", len(got))
	}
	// Loop B9.5: every provisioned slot must carry an algorithm declaration,
	// or the keyslot oracle fails closed and the slot is unusable.
	if got := nodeCtx.KeySlotAlgorithms[providerSigningSlotID]; got != modulert.KeySlotAlgorithmMLDSA65 {
		t.Fatalf("provider signing slot algorithm = %q, want %q", got, modulert.KeySlotAlgorithmMLDSA65)
	}
	// The config frame still builds: licensing/core takes the wrapping key as optional.
	nodeCtx.PeerID = "16Uiu2HAmTestPeerIDForLegacyIdentity" // no libp2p host in this unit
	frame, err := buildLicensingRuntimeConfigFrame(nodeCtx)
	if err != nil {
		t.Fatalf("buildLicensingRuntimeConfigFrame(legacy identity): %v", err)
	}
	if cfg := lcf.GetRootAsLCF(frame, 0); cfg.PROVIDER_WRAPPING_KEY(nil) != nil {
		t.Fatal("legacy identity config frame names a wrapping key")
	}
}

// Every content key is the 96-byte X25519+ML-KEM-768 seed, named by the secret
// "licensing/content/<KEY_ID>" with algorithm "x25519-ml-kem-768" — the one
// algorithm licensing/core accepts.
func TestPublicationContentKeyNamesTheSecretAndAlgorithm(t *testing.T) {
	t.Parallel()

	asset := &license.PluginAsset{
		ID:      "com.orbpro.rec-protected",
		Version: "2.0.0",
	}
	rec := publicationContentKey(asset)
	if rec["key_id"] != "com.orbpro.rec-protected:2.0.0" || rec["secret_id"] != "licensing/content/com.orbpro.rec-protected:2.0.0" || rec["algorithm"] != "x25519-ml-kem-768" {
		t.Fatalf("content key entry: %v", rec)
	}
}

// A legacy on-disk identity has no hybrid key, so there is no plugin decrypt key:
// its classical X25519 scalar is never offered (#1652).
func TestFindPluginDecryptPrivateKeyRefusesLegacyX25519(t *testing.T) {
	t.Parallel()

	basePath := t.TempDir()
	keyMgr, err := keys.NewManager(basePath)
	if err != nil {
		t.Fatalf("NewManager() failed: %v", err)
	}
	if _, err := keyMgr.GenerateIdentity(); err != nil {
		t.Fatalf("GenerateIdentity() failed: %v", err)
	}

	n := &Node{
		config: &config.Config{
			Storage: config.StorageConfig{
				Path: filepath.Join(basePath, "data"),
			},
		},
	}

	key, err := n.findPluginDecryptPrivateKey()
	if err != nil {
		t.Fatalf("findPluginDecryptPrivateKey() failed: %v", err)
	}
	if key != nil {
		t.Fatalf("findPluginDecryptPrivateKey() = %d bytes, want none for a legacy identity", len(key))
	}
}

func newLicensingTestModule(t *testing.T) *modulert.Module {
	t.Helper()
	return newLicensingTestModuleWithIPFS(t, func(_ *modulert.Module) modulert.CapHandler {
		return func(operation string, payload []byte) ([]byte, error) {
			return fakeIPFSCapResponse(t, operation, payload), nil
		}
	})
}

// newLicensingTestModuleWithIPFS is newLicensingTestModule with the module's
// ipfs capability served by ipfs.
func newLicensingTestModuleWithIPFS(t *testing.T, ipfs modulert.CapFactory) *modulert.Module {
	t.Helper()

	wasmPath := testsupport.SkipIfNoLicensingModuleWasm(t)
	wasmBytes, err := os.ReadFile(wasmPath)
	if err != nil {
		t.Fatalf("ReadFile(%q) failed: %v", wasmPath, err)
	}

	// loop B1: the real licensing manifest declares sensitive capabilities
	// (ipfs, protocol_dial, wallet_sign) that now require an explicit
	// operator approval before NewModule will load it (default-deny). This
	// helper backs every test in this file with a permissive in-memory
	// policy pre-approving exactly what the artifact declares, so bootstrap
	// behavior is still exercised end-to-end; approval enforcement itself
	// is covered by capability_policy_test.go / module tests in
	// internal/modulert.
	policy, err := modulert.NewCapabilityPolicyStore("")
	if err != nil {
		t.Fatalf("NewCapabilityPolicyStore failed: %v", err)
	}
	// The policy is keyed on the portable (signature-trailer-stripped) bytes,
	// the hash NewModule computes for a signed artifact.
	moduleHash := modulert.ContentHashHex(modulert.StripPublicationTrailer(wasmBytes))
	for _, capability := range []string{"ipfs", "protocol_dial", "wallet_sign"} {
		if _, err := policy.Approve(modulert.CapabilityApproval{
			ModuleHash: moduleHash,
			Capability: capability,
			PluginID:   "licensing",
			ApprovedBy: "test",
		}); err != nil {
			t.Fatalf("Approve(%s) failed: %v", capability, err)
		}
	}

	nodeCtx := &modulert.NodeContext{
		PeerID:           "provider.orbpro.test",
		CapabilityPolicy: policy,
		HostSecrets:      modulert.NewHostSecrets(),
		KeySlots: map[string][]byte{
			providerSigningSlotID:  testGrantSeed(),
			providerWrappingSlotID: testWrappingSeed(),
		},
		KeySlotAlgorithms: map[string]string{
			providerSigningSlotID:  modulert.KeySlotAlgorithmMLDSA65,
			providerWrappingSlotID: modulert.KeySlotAlgorithmX25519MLKEM768,
		},
	}

	capReg := modulert.NewCapabilityRegistry()
	cryptoFactory := caps.NewCryptoCapFactory()
	capReg.Register("crypto_hash", cryptoFactory)
	capReg.Register("crypto_sign", cryptoFactory)
	capReg.Register("crypto_verify", cryptoFactory)
	capReg.Register("crypto_encrypt", cryptoFactory)
	capReg.Register("crypto_decrypt", cryptoFactory)
	capReg.Register("crypto_key_agreement", cryptoFactory)
	capReg.Register("crypto_kdf", cryptoFactory)
	capReg.RegisterBridgeAware("wallet_sign", caps.NewKeyslotCapFactory())
	capReg.Register("ipfs", ipfs)

	mod, err := modulert.NewModule(wasmBytes, capReg, nodeCtx)
	if err != nil {
		t.Fatalf("NewModule() failed: %v", err)
	}
	return mod
}

// handleChallengeRequest hands the licensing runtime one $LCH challenge request on its typed "request" port, as the
// module-delivery stream handler does.
func handleChallengeRequest(mod *modulert.Module, frame []byte) ([]byte, error) {
	return mod.InvokeMethodFrames(context.Background(), "server_handle_message", []modulert.InvokeInputFrame{{
		PortID: "request", SchemaName: "LCH.fbs", FileIdentifier: "$LCH", RootTypeName: "LCH", Payload: frame,
	}})
}

func fakeIPFSCapResponse(t *testing.T, operation string, payload []byte) []byte {
	t.Helper()

	if operation != "ipfs.add" {
		t.Fatalf("unexpected IPFS operation %q", operation)
	}
	return []byte(`{"ok":true,"result":{"Hash":"bafytestcid000000000000000000000000","Size":16}}`)
}

func buildChallengeRequestFrame(
	requestID string,
	moduleID string,
	moduleVersion string,
	requesterPeerID string,
	requestedDomain string,
	providerPeerID string,
) []byte {
	builder := flatbuffers.NewBuilder(4096)

	requestIDOffset := builder.CreateString(requestID)
	moduleIDOffset := builder.CreateString(moduleID)
	moduleVersionOffset := builder.CreateString(moduleVersion)
	requesterPeerIDOffset := builder.CreateString(requesterPeerID)
	requesterXPubOffset := builder.CreateString("xpub-test-requester")
	requesterSigning, requesterSession := testRequesterKeys()
	requesterSigningPubKeyOffset := builder.CreateByteVector(requesterSigning)
	requesterEphemeralPubKeyOffset := builder.CreateByteVector(requesterSession)
	requestedDomainOffset := builder.CreateString(requestedDomain)
	providerPeerIDOffset := builder.CreateString(providerPeerID)

	builder.StartObject(17)
	builder.PrependByteSlot(0, 0, 0)
	builder.PrependByteSlot(1, 0, 0)
	builder.PrependUOffsetTSlot(2, requestIDOffset, 0)
	builder.PrependUOffsetTSlot(3, moduleIDOffset, 0)
	builder.PrependUOffsetTSlot(4, moduleVersionOffset, 0)
	builder.PrependUOffsetTSlot(5, requesterPeerIDOffset, 0)
	builder.PrependUOffsetTSlot(6, requesterXPubOffset, 0)
	builder.PrependUOffsetTSlot(7, requesterSigningPubKeyOffset, 0)
	builder.PrependUOffsetTSlot(8, requesterEphemeralPubKeyOffset, 0)
	builder.PrependUOffsetTSlot(9, requestedDomainOffset, 0)
	builder.PrependUint64Slot(10, 30_000, 0)
	builder.PrependUint64Slot(11, uint64(time.Now().UnixMilli()), 0)
	builder.PrependUOffsetTSlot(14, providerPeerIDOffset, 0)
	root := builder.EndObject()
	builder.FinishWithFileIdentifier(root, []byte("$LCH"))
	return builder.FinishedBytes()
}

func decodeChallengeHeader(t *testing.T, data []byte) (byte, byte) {
	t.Helper()

	root := &flatbuffers.Table{
		Bytes: data,
		Pos:   flatbuffers.GetUOffsetT(data),
	}

	var messageType byte
	if offset := root.Offset(4); offset != 0 {
		messageType = root.GetByte(flatbuffers.UOffsetT(offset) + root.Pos)
	}

	var role byte
	if offset := root.Offset(6); offset != 0 {
		role = root.GetByte(flatbuffers.UOffsetT(offset) + root.Pos)
	}

	return messageType, role
}

func buildRecProtectedContentFixture(t *testing.T) []byte {
	t.Helper()

	recordBuilder := flatbuffers.NewBuilder(128)
	versionOffset := recordBuilder.CreateString("1.0.0")
	standardOffset := recordBuilder.CreateString("ENC")

	recordBuilder.StartObject(3)
	recordBuilder.PrependByteSlot(0, 0, 0)
	recordBuilder.PrependUOffsetTSlot(2, standardOffset, 0)
	recordOffset := recordBuilder.EndObject()

	recordsOffset := recordBuilder.CreateVectorOfTables([]flatbuffers.UOffsetT{recordOffset})

	recordBuilder.StartObject(2)
	recordBuilder.PrependUOffsetTSlot(0, versionOffset, 0)
	recordBuilder.PrependUOffsetTSlot(1, recordsOffset, 0)
	recOffset := recordBuilder.EndObject()
	recordBuilder.FinishWithFileIdentifier(recOffset, []byte(publicationTrailerMagicText))

	recordCollectionBytes := recordBuilder.FinishedBytes()
	payloadBytes := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	footer := make([]byte, publicationTrailerFooterLength)
	binary.LittleEndian.PutUint32(footer[:4], uint32(len(recordCollectionBytes)))
	copy(footer[4:], []byte(publicationTrailerMagicText))

	protectedContent := append([]byte{}, payloadBytes...)
	protectedContent = append(protectedContent, recordCollectionBytes...)
	protectedContent = append(protectedContent, footer...)
	return protectedContent
}

// testRequesterKeys is a requester's 1,952-byte ML-DSA-65 signing key and
// 1,216-byte X25519+ML-KEM-768 session key (fixed test seeds): licensing/core
// refuses any other size.
func testRequesterKeys() (signing, session []byte) {
	signing, err := pqcrypto.MLDSA65PublicKey(bytes.Repeat([]byte{0x5a}, pqcrypto.MLDSASeedSize))
	if err != nil {
		panic(err)
	}
	session, err = pqcrypto.HybridPublicKey(bytes.Repeat([]byte{0x3c}, pqcrypto.HybridSeedSize))
	if err != nil {
		panic(err)
	}
	return signing, session
}

// testGrantSeed / testWrappingSeed are fixed, non-secret test keys: a 32-byte
// ML-DSA-65 seed and a 96-byte X25519+ML-KEM-768 seed.
func testGrantSeed() []byte {
	seed := make([]byte, pqcrypto.MLDSASeedSize)
	for i := range seed {
		seed[i] = byte(i + 1)
	}
	return seed
}

func testWrappingSeed() []byte {
	seed := make([]byte, pqcrypto.HybridSeedSize)
	for i := range seed {
		seed[i] = byte(0xA0 + i%16)
	}
	return seed
}

// TestLicensingRuntimeConfigFramePublishesProviderSigningPublicKey is the regression
// guard for upstream-sdn-3. The node used to emit PROVIDER_SIGNING_KEY with no
// PUBLIC_KEY at all; the licensing key server then "left it zeroed when absent" and
// stamped zero bytes into every issued grant as GRANT_VERIFIER_PUBKEY, so grant
// verification failed for EVERY browser client. Assert all three properties:
// present, correct length (1,952-byte ML-DSA-65), and NOT all zero; and the $KRF
// algorithms licensing/core requires (MlDsa65Seed 11, HybridX25519MlKem768Seed 15).
func TestLicensingRuntimeConfigFramePublishesProviderSigningPublicKey(t *testing.T) {
	t.Parallel()

	seed := testGrantSeed()
	frame, err := buildLicensingRuntimeConfigFrame(&modulert.NodeContext{
		PeerID: "16Uiu2HAmTestPeerIDForLicensingConfigFrame",
		KeySlots: map[string][]byte{
			providerSigningSlotID:  seed,
			providerWrappingSlotID: testWrappingSeed(),
		},
	})
	if err != nil {
		t.Fatalf("buildLicensingRuntimeConfigFrame: %v", err)
	}

	cfg := lcf.GetRootAsLCF(frame, 0)
	signingKey := cfg.PROVIDER_SIGNING_KEY(nil)
	if signingKey == nil {
		t.Fatal("PROVIDER_SIGNING_KEY is absent from the licensing config frame")
	}
	if got := signingKey.ALGORITHM(); int(got) != keyReferenceAlgorithmMlDsa65Seed {
		t.Fatalf("PROVIDER_SIGNING_KEY.ALGORITHM = %d, want %d (MlDsa65Seed)", got, keyReferenceAlgorithmMlDsa65Seed)
	}
	wrappingKey := cfg.PROVIDER_WRAPPING_KEY(nil)
	if wrappingKey == nil {
		t.Fatal("PROVIDER_WRAPPING_KEY is absent")
	}
	if got := wrappingKey.ALGORITHM(); int(got) != keyReferenceAlgorithmHybridX25519MlKem768Seed {
		t.Fatalf("PROVIDER_WRAPPING_KEY.ALGORITHM = %d, want %d (HybridX25519MlKem768Seed)", got, keyReferenceAlgorithmHybridX25519MlKem768Seed)
	}

	got := signingKey.PUBLIC_KEYBytes()
	if len(got) == 0 {
		t.Fatal("PROVIDER_SIGNING_KEY.PUBLIC_KEY is absent — the key server will zero it and every grant will fail verification (upstream-sdn-3)")
	}
	if len(got) != pqcrypto.MLDSA65PublicKeySize {
		t.Fatalf("PROVIDER_SIGNING_KEY.PUBLIC_KEY must be %d bytes, got %d", pqcrypto.MLDSA65PublicKeySize, len(got))
	}
	if isAllZero(got) {
		t.Fatal("PROVIDER_SIGNING_KEY.PUBLIC_KEY is all zero bytes — this is the exact upstream-sdn-3 defect")
	}

	// It must be the key the SIGNER will actually use (caps/keyslot.go signs with
	// pqcrypto.MLDSA65Sign over the slot), and a grant signed by the slot must
	// verify against it. This is the end-to-end property the browser depends on.
	want, err := pqcrypto.MLDSA65PublicKey(seed)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("PUBLIC_KEY does not match MLDSA65PublicKey(seed) (%v)", err)
	}
	msg := []byte("upstream-sdn-3 grant verification round trip")
	sig, err := pqcrypto.MLDSA65Sign(seed, msg)
	if err != nil {
		t.Fatal(err)
	}
	if err := pqcrypto.MLDSA65Verify(got, msg, sig); err != nil {
		t.Fatalf("signature made with the provider signing slot does not verify against the published PUBLIC_KEY: %v", err)
	}
}

func TestBuildLicensingRuntimeConfigFrameRejectsClassicalKeys(t *testing.T) {
	t.Parallel()

	for name, slots := range map[string]map[string][]byte{
		"short signing seed":          {providerSigningSlotID: make([]byte, 16), providerWrappingSlotID: testWrappingSeed()},
		"64-byte Ed25519 private key": {providerSigningSlotID: make([]byte, 64), providerWrappingSlotID: testWrappingSeed()},
		"32-byte X25519 wrapping key": {providerSigningSlotID: testGrantSeed(), providerWrappingSlotID: make([]byte, 32)},
	} {
		if _, err := buildLicensingRuntimeConfigFrame(&modulert.NodeContext{
			PeerID:   "16Uiu2HAmTestPeerIDForLicensingConfigFrame",
			KeySlots: slots,
		}); err == nil {
			t.Errorf("%s: buildLicensingRuntimeConfigFrame accepted it", name)
		}
	}
}
