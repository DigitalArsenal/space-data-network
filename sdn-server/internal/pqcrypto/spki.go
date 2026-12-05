package pqcrypto

import (
	"encoding/asn1"
	"errors"
	"fmt"
)

// SubjectPublicKeyInfo for ML-DSA (RFC 9881 / FIPS 204 OIDs, no parameters):
//
//	ML-DSA-65  2.16.840.1.101.3.4.3.18
//	ML-DSA-87  2.16.840.1.101.3.4.3.19
//
// The update trust store holds keys in SPKI DER (base64), the form OpenSSL
// 3.5 and Node's crypto export; crypto/x509 does not parse ML-DSA, so the
// DER is built and read here.
var (
	oidMLDSA65 = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 3, 18}
	oidMLDSA87 = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 3, 19}
	oidEd25519 = asn1.ObjectIdentifier{1, 3, 101, 112}
)

type algorithmIdentifier struct {
	Algorithm asn1.ObjectIdentifier
}

type subjectPublicKeyInfo struct {
	Algorithm algorithmIdentifier
	PublicKey asn1.BitString
}

// MarshalMLDSASPKI encodes an ML-DSA-65 or ML-DSA-87 public key as SPKI DER.
func MarshalMLDSASPKI(pub []byte) ([]byte, error) {
	var oid asn1.ObjectIdentifier
	switch len(pub) {
	case MLDSA65PublicKeySize:
		oid = oidMLDSA65
	case MLDSA87PublicKeySize:
		oid = oidMLDSA87
	default:
		return nil, fmt.Errorf("pqcrypto: %d bytes is not an ML-DSA-65/87 public key", len(pub))
	}
	return asn1.Marshal(subjectPublicKeyInfo{
		Algorithm: algorithmIdentifier{Algorithm: oid},
		PublicKey: asn1.BitString{Bytes: pub, BitLength: 8 * len(pub)},
	})
}

// ParseMLDSASPKI decodes SPKI DER into an ML-DSA-65/87 public key. An Ed25519
// SPKI is refused as classical.
func ParseMLDSASPKI(der []byte) ([]byte, string, error) {
	var spki subjectPublicKeyInfo
	rest, err := asn1.Unmarshal(der, &spki)
	if err != nil {
		return nil, "", fmt.Errorf("pqcrypto: parse SPKI: %w", err)
	}
	if len(rest) != 0 {
		return nil, "", errors.New("pqcrypto: trailing bytes after SPKI")
	}
	pub := spki.PublicKey.RightAlign()
	switch {
	case spki.Algorithm.Algorithm.Equal(oidMLDSA65) && len(pub) == MLDSA65PublicKeySize:
		return pub, AlgMLDSA65, nil
	case spki.Algorithm.Algorithm.Equal(oidMLDSA87) && len(pub) == MLDSA87PublicKeySize:
		return pub, AlgMLDSA87, nil
	case spki.Algorithm.Algorithm.Equal(oidEd25519):
		return nil, "", fmt.Errorf("pqcrypto: an Ed25519 SPKI key: %w", ErrClassicalRefused)
	}
	return nil, "", fmt.Errorf("pqcrypto: SPKI algorithm %v is not ML-DSA-65/87", spki.Algorithm.Algorithm)
}

// MarshalMLDSA65PKCS8Seed encodes a 32-byte ML-DSA-65 seed as the RFC 9881
// seed-only PKCS #8 form (OneAsymmetricKey with privateKey = [0] seed), which
// OpenSSL 3.5+ and Node's crypto import. Used to hand a runtime-built key to
// the JS release signer; nothing here ever writes one to disk.
func MarshalMLDSA65PKCS8Seed(seed []byte) ([]byte, error) {
	if len(seed) != MLDSASeedSize {
		return nil, fmt.Errorf("pqcrypto: ML-DSA seed must be %d bytes", MLDSASeedSize)
	}
	inner, err := asn1.Marshal(asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 0, Bytes: seed})
	if err != nil {
		return nil, err
	}
	return asn1.Marshal(struct {
		Version    int
		Algorithm  algorithmIdentifier
		PrivateKey []byte
	}{0, algorithmIdentifier{Algorithm: oidMLDSA65}, inner})
}

// ParseMLDSA65PKCS8Seed reads an ML-DSA-65 PKCS #8 private key (RFC 9881) and
// returns its 32-byte seed. It takes the seed-only form ([0] seed) and the
// "both" form (SEQUENCE { seed, expandedKey }, OpenSSL 3.5's default output;
// the expanded key must be the one the seed expands to). The expanded-only
// form carries no seed and is refused, as is an Ed25519 key (classical).
func ParseMLDSA65PKCS8Seed(der []byte) ([]byte, error) {
	var info struct {
		Version    int
		Algorithm  algorithmIdentifier
		PrivateKey []byte
	}
	rest, err := asn1.Unmarshal(der, &info)
	if err != nil {
		return nil, fmt.Errorf("pqcrypto: parse PKCS #8: %w", err)
	}
	if len(rest) != 0 {
		return nil, errors.New("pqcrypto: trailing bytes after PKCS #8")
	}
	if info.Algorithm.Algorithm.Equal(oidEd25519) {
		return nil, fmt.Errorf("pqcrypto: an Ed25519 PKCS #8 key: %w", ErrClassicalRefused)
	}
	if !info.Algorithm.Algorithm.Equal(oidMLDSA65) {
		return nil, fmt.Errorf("pqcrypto: PKCS #8 algorithm %v is not ML-DSA-65", info.Algorithm.Algorithm)
	}
	var inner asn1.RawValue
	if rest, err := asn1.Unmarshal(info.PrivateKey, &inner); err != nil || len(rest) != 0 {
		return nil, errors.New("pqcrypto: malformed ML-DSA-65 private key")
	}
	switch {
	case inner.Class == asn1.ClassContextSpecific && inner.Tag == 0 && len(inner.Bytes) == MLDSASeedSize:
		return append([]byte(nil), inner.Bytes...), nil
	case inner.Class == asn1.ClassUniversal && inner.Tag == asn1.TagSequence:
		var both struct {
			Seed     []byte
			Expanded []byte
		}
		if rest, err := asn1.Unmarshal(inner.FullBytes, &both); err != nil || len(rest) != 0 || len(both.Seed) != MLDSASeedSize {
			return nil, errors.New("pqcrypto: malformed ML-DSA-65 seed+expanded private key")
		}
		if err := checkExpandedMLDSA65(both.Seed, both.Expanded); err != nil {
			return nil, err
		}
		return append([]byte(nil), both.Seed...), nil
	}
	return nil, errors.New("pqcrypto: an ML-DSA-65 private key without its seed is not supported")
}
