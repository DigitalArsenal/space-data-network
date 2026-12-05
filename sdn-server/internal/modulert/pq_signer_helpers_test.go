package modulert

import (
	"crypto/rand"

	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
)

// testSeed is a 32-byte ML-DSA-65 seed: the post-quantum test signer that
// replaced the Ed25519 test keys (#1629). Keys are made at test time.
type testSeed []byte

// Public returns the ML-DSA-65 public key as a PublisherKey.
func (s testSeed) Public() any {
	pub, err := pqcrypto.MLDSA65PublicKey(s)
	if err != nil {
		panic(err)
	}
	return PublisherKey(pub)
}

func generateTestPQKey() (PublisherKey, testSeed, error) {
	seed := make([]byte, pqcrypto.MLDSASeedSize)
	if _, err := rand.Read(seed); err != nil {
		return nil, nil, err
	}
	return testSeed(seed).Public().(PublisherKey), testSeed(seed), nil
}

func testSign(seed testSeed, message []byte) []byte {
	sig, err := pqcrypto.MLDSA65Sign(seed, message)
	if err != nil {
		panic(err)
	}
	return sig
}
