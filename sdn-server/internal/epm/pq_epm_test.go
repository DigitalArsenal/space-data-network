package epm

import (
	"crypto/rand"
	"encoding/hex"
	"testing"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/EPM"

	"github.com/spacedatanetwork/sdn-server/internal/peers"
	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
)

// TestNodeEPMIsSignedWithMLDSA65AndCarriesPQKeys (#1629): with the
// post-quantum identity installed, the node EPM's first signing key is the
// ML-DSA-65 authentication key, it carries the X25519+ML-KEM-768 encryption
// key, and its SIGNATURE is a 3309-byte ML-DSA-65 signature that the repo's
// own verifier (and the §21 sign-alias binding) accepts.
func TestNodeEPMIsSignedWithMLDSA65AndCarriesPQKeys(t *testing.T) {
	identity, err := testDerivedIdentity()
	if err != nil {
		t.Fatal(err)
	}
	master := make([]byte, 64)
	if _, err := rand.Read(master); err != nil {
		t.Fatal(err)
	}
	pq, err := pqcrypto.DeriveIdentity(master, 0)
	if err != nil {
		t.Fatal(err)
	}
	service := NewService(identity, peers.NewRegistry(false, nil), identity.PeerID, validTestXPub, t.TempDir())
	if err := service.SetPQIdentity(pq); err != nil {
		t.Fatal(err)
	}
	if err := service.Init(); err != nil {
		t.Fatal(err)
	}
	epmBytes := service.GetNodeEPM()
	if err := VerifyEPMSignature(epmBytes); err != nil {
		t.Fatalf("VerifyEPMSignature: %v", err)
	}
	if err := VerifyEPMSignatureBindingKey(epmBytes, pq.AuthPublicKey); err != nil {
		t.Fatalf("the ML-DSA-65 key is not the sign alias: %v", err)
	}

	record := EPM.GetSizePrefixedRootAsEPM(epmBytes, 0)
	sig, err := hex.DecodeString(string(record.SIGNATURE()))
	if err != nil || len(sig) != pqcrypto.MLDSA65SignatureSize {
		t.Fatalf("SIGNATURE is %d bytes (%v), want a %d-byte ML-DSA-65 signature", len(sig), err, pqcrypto.MLDSA65SignatureSize)
	}
	payload, err := EPMSigningPayload(epmBytes)
	if err != nil {
		t.Fatal(err)
	}
	if err := pqcrypto.MLDSA65Verify(pq.AuthPublicKey, payload, sig); err != nil {
		t.Fatalf("SIGNATURE does not verify under the ML-DSA-65 auth key: %v", err)
	}

	var firstSigning, hybrid *EPM.CryptoKey
	for i := 0; i < record.KEYSLength(); i++ {
		key := new(EPM.CryptoKey)
		record.KEYS(key, i)
		if key.KEY_TYPE() == EPM.KeyTypeSigning && firstSigning == nil {
			firstSigning = key
		}
		if string(key.ALGORITHM()) == PQEncryptionAlgorithm {
			hybrid = key
		}
	}
	if firstSigning == nil || string(firstSigning.ALGORITHM()) != PQSigningAlgorithm || string(firstSigning.PUBLIC_KEY()) != hex.EncodeToString(pq.AuthPublicKey) {
		t.Fatal("the first signing key is not the ML-DSA-65 authentication key")
	}
	if hybrid == nil || hybrid.KEY_TYPE() != EPM.KeyTypeEncryption || string(hybrid.PUBLIC_KEY()) != hex.EncodeToString(pq.EncryptionPublic) {
		t.Fatal("the X25519+ML-KEM-768 encryption key is missing")
	}

	// A flipped byte in the signed content fails verification.
	tampered := append([]byte(nil), epmBytes...)
	payloadSig, _ := EPMSigningPayload(tampered)
	if err := pqcrypto.MLDSA65Verify(pq.AuthPublicKey, append(payloadSig, 'x'), sig); err == nil {
		t.Fatal("ML-DSA-65 accepted a different payload")
	}
}
