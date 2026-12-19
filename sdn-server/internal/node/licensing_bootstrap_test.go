package node

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"testing"
	"time"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/spacedatanetwork/sdn-server/internal/modulert"
	"github.com/spacedatanetwork/sdn-server/internal/modulert/caps"
	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
	"github.com/spacedatanetwork/sdn-server/internal/testsupport"
)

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
