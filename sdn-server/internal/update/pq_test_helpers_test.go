package update

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"testing"

	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
	"github.com/spacedatanetwork/sdn-server/internal/sigdomain"
)

// mldsaTestKey is a throwaway ML-DSA-65 key built at test time (#1629): no
// key material is committed.
type mldsaTestKey struct {
	seed []byte
	pub  []byte
}

func newMLDSATestKey(t *testing.T) mldsaTestKey {
	t.Helper()
	seed := make([]byte, pqcrypto.MLDSASeedSize)
	if _, err := rand.Read(seed); err != nil {
		t.Fatal(err)
	}
	pub, err := pqcrypto.MLDSA65PublicKey(seed)
	if err != nil {
		t.Fatal(err)
	}
	return mldsaTestKey{seed: seed, pub: pub}
}

func (k mldsaTestKey) sign(t *testing.T, msg []byte) []byte {
	t.Helper()
	sig, err := pqcrypto.MLDSA65Sign(k.seed, msg)
	if err != nil {
		t.Fatal(err)
	}
	return sig
}

func (k mldsaTestKey) spkiBase64(t *testing.T) string {
	t.Helper()
	der, err := pqcrypto.MarshalMLDSASPKI(k.pub)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(der)
}

// manifestTestStatement is the one preimage an update manifest signature
// covers: SDN-UPDATE-MANIFEST-V1 || 0x00 || sha256(canonical).
func manifestTestStatement(t *testing.T, canonical []byte) []byte {
	t.Helper()
	sum := sha256.Sum256(canonical)
	st, err := sigdomain.Statement(sigdomain.DomainUpdateManifestV1, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return st
}
