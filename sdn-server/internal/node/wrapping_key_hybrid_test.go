package node

import (
	"bytes"
	"encoding/hex"
	"path/filepath"
	"testing"

	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/spacedatanetwork/sdn-server/internal/config"
	"github.com/spacedatanetwork/sdn-server/internal/keys"
	"github.com/spacedatanetwork/sdn-server/internal/modulert"
	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
	"github.com/spacedatanetwork/sdn-server/internal/wasm"
)

// The provider-wrapping slot is the node's 96-byte X25519+ML-KEM-768 seed
// (sdn-pq-hd-purpose-v2 purpose 1), and nodeCtx.PublicKeyHex (node.publicKey)
// is the 1,216-byte hybrid public key OF THAT SEED. The property that matters
// is that a party holding only the published key and the slot holder derive
// THE SAME shared secret: seal to the published key, open with the slot.
func TestProviderWrappingPublicKeyEncapsulatesToTheSlotSeed(t *testing.T) {
	t.Parallel()

	grantPriv, grantPub, err := crypto.GenerateEd25519Key(bytes.NewReader(bytes.Repeat([]byte{0x31}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	n := withPQIdentity(t, &Node{
		identity: &wasm.DerivedIdentity{GrantSigningPrivKey: grantPriv, GrantSigningPubKey: grantPub},
		config: &config.Config{
			Storage: config.StorageConfig{Path: filepath.Join(t.TempDir(), "data")},
		},
	}, bytes.Repeat([]byte{0x77}, pqcrypto.MLDSASeedSize))
	nodeCtx, err := n.buildModuleNodeContext()
	if err != nil {
		t.Fatalf("buildModuleNodeContext() failed: %v", err)
	}

	published, err := hex.DecodeString(nodeCtx.PublicKeyHex)
	if err != nil || len(published) != pqcrypto.HybridPublicKeySize {
		t.Fatalf("published wrapping key is %d bytes (%v), want the %d-byte X25519+ML-KEM-768 key", len(published), err, pqcrypto.HybridPublicKeySize)
	}
	slotSeed := nodeCtx.KeySlots[providerWrappingSlotID]
	if len(slotSeed) != pqcrypto.HybridSeedSize {
		t.Fatalf("provider wrapping slot holds %d bytes, want the %d-byte hybrid seed", len(slotSeed), pqcrypto.HybridSeedSize)
	}
	if got := nodeCtx.KeySlotAlgorithms[providerWrappingSlotID]; got != modulert.KeySlotAlgorithmX25519MLKEM768 {
		t.Fatalf("provider wrapping slot algorithm = %q, want %q", got, modulert.KeySlotAlgorithmX25519MLKEM768)
	}

	eseed := bytes.Repeat([]byte{0x42}, pqcrypto.HybridEncapsSeedSize)
	ciphertext, senderShared, err := pqcrypto.Encapsulate(published, eseed)
	if err != nil {
		t.Fatalf("encapsulate to the published key: %v", err)
	}
	slotShared, err := pqcrypto.Decapsulate(slotSeed, ciphertext)
	if err != nil {
		t.Fatalf("decapsulate with the slot seed: %v", err)
	}
	if !bytes.Equal(senderShared, slotShared) {
		t.Fatal("SEALED PAYLOADS CANNOT BE OPENED: the published key does not belong to the slot seed")
	}
}

// A node with only a legacy on-disk identity (classical X25519) publishes no
// wrapping key at all rather than a classical one.
func TestLegacyIdentityPublishesNoClassicalWrappingKey(t *testing.T) {
	t.Parallel()

	n := newLegacyIdentityTestNode(t)
	nodeCtx, err := n.buildModuleNodeContext()
	if err != nil {
		t.Fatalf("buildModuleNodeContext() failed: %v", err)
	}
	if nodeCtx.PublicKeyHex != "" {
		t.Fatalf("legacy identity published a %d-hex-char wrapping key; a classical X25519 key must not be offered", len(nodeCtx.PublicKeyHex))
	}
	if _, ok := nodeCtx.KeySlots[providerWrappingSlotID]; ok {
		t.Fatal("legacy identity provisioned a wrapping slot")
	}
}

func newLegacyIdentityTestNode(t *testing.T) *Node {
	t.Helper()
	basePath := t.TempDir()
	keyMgr, err := keys.NewManager(basePath)
	if err != nil {
		t.Fatalf("NewManager() failed: %v", err)
	}
	if _, err := keyMgr.GenerateIdentity(); err != nil {
		t.Fatalf("GenerateIdentity() failed: %v", err)
	}
	return &Node{
		config: &config.Config{
			Storage: config.StorageConfig{Path: filepath.Join(basePath, "data")},
		},
	}
}
