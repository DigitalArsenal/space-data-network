package modulert

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
)

// Post-quantum module signatures (DigitalArsenal/spacedatanetwork-stack#1629,
// matching space-data-module-sdk 0.14.0, zero backward compatibility).
//
// A "signature"-role entry declares its algorithm. ML-DSA-65 is the one the
// SDK and the node SIGN with; ML-DSA-87 is also verified. Pure FIPS 204, empty
// context: the signature covers the same statement the Ed25519 one did. An
// entry naming a classical algorithm (ed25519, secp256k1, ...) is refused by
// name with the reason "classical_signature_refused", whoever signed it.

// PublisherKey is a trusted publisher public key: ML-DSA-65 (1952 B) or
// ML-DSA-87 (2592 B).
type PublisherKey = []byte

const (
	moduleSignatureAlgorithmMLDSA65 = "ml-dsa-65"
	moduleSignatureAlgorithmMLDSA87 = "ml-dsa-87"
	reasonClassicalSignature        = "classical_signature_refused"
)

var classicalModuleSignatureAlgorithms = map[string]bool{
	"ed25519": true, "secp256k1": true, "ecdsa": true, "p256": true, "rsa": true,
}

// pqModuleSignatureKeySize is the public key size of a supported algorithm.
func pqModuleSignatureKeySize(algorithm string) (int, int, bool) {
	switch algorithm {
	case moduleSignatureAlgorithmMLDSA65:
		return pqcrypto.MLDSA65PublicKeySize, pqcrypto.MLDSA65SignatureSize, true
	case moduleSignatureAlgorithmMLDSA87:
		return pqcrypto.MLDSA87PublicKeySize, pqcrypto.MLDSA87SignatureSize, true
	}
	return 0, 0, false
}

// checkModuleSignatureAlgorithm returns the normalized algorithm, or the
// refusal reason and error.
func checkModuleSignatureAlgorithm(declared string) (string, string, error) {
	algorithm := strings.ToLower(strings.TrimSpace(declared))
	if classicalModuleSignatureAlgorithms[algorithm] {
		return "", reasonClassicalSignature, fmt.Errorf("module signature algorithm %q is classical; nodes admit only ML-DSA-65 / ML-DSA-87 (FIPS 204): %w", declared, pqcrypto.ErrClassicalRefused)
	}
	if _, _, ok := pqModuleSignatureKeySize(algorithm); !ok {
		return "", "unsupported_algorithm", fmt.Errorf("unsupported module signature algorithm %q", declared)
	}
	return algorithm, "", nil
}

// decodePQPublisherKey decodes and size-checks a signer key for algorithm.
func decodePQPublisherKey(algorithm, pubKeyHex string) ([]byte, error) {
	keySize, _, _ := pqModuleSignatureKeySize(algorithm)
	pub, err := hex.DecodeString(pubKeyHex)
	if err != nil || len(pub) != keySize {
		return nil, fmt.Errorf("module signer public key must be %d-byte hex for %s", keySize, algorithm)
	}
	return pub, nil
}

// decodePQSignature decodes and size-checks a signature for algorithm.
func decodePQSignature(algorithm, sigHex string) ([]byte, error) {
	_, sigSize, _ := pqModuleSignatureKeySize(algorithm)
	sig, err := hex.DecodeString(strings.TrimSpace(sigHex))
	if err != nil || len(sig) != sigSize {
		return nil, fmt.Errorf("module signature must be a %d-byte hex %s signature", sigSize, algorithm)
	}
	if isAllZeroBytes(sig) {
		return nil, errors.New("module signature must not be all zeroes")
	}
	return sig, nil
}

func trustedPublisher(trustedKeys []PublisherKey, pubKeyHex string) bool {
	for _, key := range trustedKeys {
		if len(key) > 0 && hex.EncodeToString(key) == pubKeyHex {
			return true
		}
	}
	return false
}

// verifyPQ verifies a pure ML-DSA signature of the declared algorithm.
func verifyPQ(algorithm string, pub, message, sig []byte) bool {
	got, err := pqcrypto.MLDSAVerify(pub, message, sig)
	return err == nil && strings.EqualFold(got, algorithm)
}
