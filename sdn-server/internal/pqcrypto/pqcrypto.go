// Package pqcrypto holds the post-quantum primitives every SDN crypto surface
// shares (DigitalArsenal/spacedatanetwork-stack#1629). It does not invent any
// cryptography; it fixes byte orders and sizes so Go, hd-wallet-wasm 2.3.0
// (OpenSSL 3.5) and space-data-module-sdk 0.14.0 agree byte for byte.
//
// Hybrid KEM X25519 + ML-KEM-768 (X-Wing, the combiner of Go 1.26
// crypto/hpke.MLKEM768X25519()). SDS v1.318.0 wire order puts X25519 FIRST:
//
//	public key  1216 B = X25519 pk (32) || ML-KEM-768 ek (1184)
//	seed          96 B = X25519 sk (32) || ML-KEM-768 d || z (64)
//	ciphertext  1120 B = X25519 ephemeral pk (32) || ML-KEM-768 ct (1088)
//	secret        32 B = SHA3-256(ss_MLKEM || ss_X25519 || ct_X25519 || pk_X25519 || "\.//^\")
//
// Go's crypto/hpke orders the hybrid key and ciphertext ML-KEM first; the
// shared secret is identical. HPKEPublicKey/HPKEPrivateKey hand a key to
// crypto/hpke in Go order, and the tests prove the combiner here equals
// crypto/hpke's.
//
// Signatures are pure FIPS 204 ML-DSA (empty context string) from
// github.com/cloudflare/circl: ML-DSA-65 is the SDN signing algorithm,
// ML-DSA-87 is accepted by the verifier dispatch. Signing is deterministic
// (rnd = 0^32), so a signature is a pure function of seed and message, as in
// hd-wallet-wasm's deterministic mode.
//
// Identity: sdn-pq-hd-purpose-v2 derives each purpose seed with
// HKDF-SHA512(ikm = 64-byte master seed, salt = "sdn-pq-hd-v2",
// info = "account/{a}/purpose/{P}/alg/{alg}/index/0").
package pqcrypto

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/hpke"
	"crypto/mlkem"
	"crypto/mlkem/mlkemtest"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha3"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"github.com/cloudflare/circl/sign/mldsa/mldsa87"
)

// Sizes.
const (
	X25519Size           = 32
	MLKEM768PublicSize   = mlkem.EncapsulationKeySize768 // 1184
	MLKEM768CipherSize   = mlkem.CiphertextSize768       // 1088
	MLKEMSeedSize        = mlkem.SeedSize                // 64
	HybridPublicKeySize  = X25519Size + MLKEM768PublicSize
	HybridSeedSize       = X25519Size + MLKEMSeedSize
	HybridCiphertextSize = X25519Size + MLKEM768CipherSize
	HybridEncapsSeedSize = 64 // ML-KEM m (32) || X25519 ephemeral sk (32)
	SharedSecretSize     = 32

	MLDSASeedSize           = mldsa65.SeedSize // 32
	MLDSA65PublicKeySize    = mldsa65.PublicKeySize
	MLDSA65SignatureSize    = mldsa65.SignatureSize
	MLDSA87PublicKeySize    = mldsa87.PublicKeySize
	MLDSA87SignatureSize    = mldsa87.SignatureSize
	GCMNonceSize            = 12
	GCMTagSize              = 16
	MasterSeedSize          = 64
	IdentityScheme          = "sdn-pq-hd-purpose-v2"
	identityHKDFSalt        = "sdn-pq-hd-v2"
	eciesPQInfoHKDFSHA256   = "x25519-ml-kem-768/aes-256-gcm/hkdf-sha256"
	eciesPQEnvelopeOverhead = HybridCiphertextSize + GCMNonceSize + GCMTagSize
)

// Algorithm names, as SDN publishes them in key slots and signature records.
const (
	AlgMLDSA65        = "ML-DSA-65"
	AlgMLDSA87        = "ML-DSA-87"
	AlgX25519MLKEM768 = "X25519_MLKEM768"
)

// xwingLabel is the X-Wing combiner label `\.//^\`.
var xwingLabel = []byte{0x5c, 0x2e, 0x2f, 0x2f, 0x5e, 0x5c}

// ErrClassicalRefused is returned wherever a classical-only key, envelope or
// signature reaches a post-quantum contract. There is no fallback.
var ErrClassicalRefused = errors.New("pqcrypto: classical-only cryptography refused; SDN requires X25519_MLKEM768 and ML-DSA-65")

// ---------------------------------------------------------------------------
// Hybrid KEM
// ---------------------------------------------------------------------------

// HybridPublicKey derives the 1216-byte public key from a 96-byte seed.
func HybridPublicKey(seed []byte) ([]byte, error) {
	x, dk, err := splitSeed(seed)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, HybridPublicKeySize)
	out = append(out, x.PublicKey().Bytes()...)
	out = append(out, dk.EncapsulationKey().Bytes()...)
	return out, nil
}

// GenerateHybrid returns a fresh (seed, public key) pair.
func GenerateHybrid() (seed, pub []byte, err error) {
	seed = make([]byte, HybridSeedSize)
	if _, err = rand.Read(seed); err != nil {
		return nil, nil, err
	}
	pub, err = HybridPublicKey(seed)
	return seed, pub, err
}

func splitSeed(seed []byte) (*ecdh.PrivateKey, *mlkem.DecapsulationKey768, error) {
	if len(seed) == X25519Size {
		return nil, nil, fmt.Errorf("%w: a 32-byte X25519 private key is not a hybrid seed", ErrClassicalRefused)
	}
	if len(seed) != HybridSeedSize {
		return nil, nil, fmt.Errorf("pqcrypto: hybrid seed must be %d bytes, got %d", HybridSeedSize, len(seed))
	}
	x, err := ecdh.X25519().NewPrivateKey(seed[:X25519Size])
	if err != nil {
		return nil, nil, err
	}
	dk, err := mlkem.NewDecapsulationKey768(seed[X25519Size:])
	if err != nil {
		return nil, nil, err
	}
	return x, dk, nil
}

func splitPublic(pub []byte) (*ecdh.PublicKey, *mlkem.EncapsulationKey768, error) {
	if len(pub) == X25519Size || len(pub) == 33 {
		return nil, nil, fmt.Errorf("%w: a %d-byte classical public key is not a hybrid X25519+ML-KEM-768 key", ErrClassicalRefused, len(pub))
	}
	if len(pub) != HybridPublicKeySize {
		return nil, nil, fmt.Errorf("pqcrypto: hybrid public key must be %d bytes, got %d", HybridPublicKeySize, len(pub))
	}
	x, err := ecdh.X25519().NewPublicKey(pub[:X25519Size])
	if err != nil {
		return nil, nil, err
	}
	ek, err := mlkem.NewEncapsulationKey768(pub[X25519Size:])
	if err != nil {
		return nil, nil, err
	}
	return x, ek, nil
}

// ValidateHybridPublicKey checks a 1216-byte key and that crypto/hpke accepts
// it as an MLKEM768X25519 key.
func ValidateHybridPublicKey(pub []byte) error {
	_, err := HPKEPublicKey(pub)
	return err
}

// HPKEPublicKey hands an SDS-order hybrid public key to Go's crypto/hpke.
func HPKEPublicKey(pub []byte) (hpke.PublicKey, error) {
	x, ek, err := splitPublic(pub)
	if err != nil {
		return nil, err
	}
	pk, err := hpke.NewHybridPublicKey(ek, x)
	if err != nil {
		return nil, err
	}
	if pk.KEM().ID() != hpke.MLKEM768X25519().ID() {
		return nil, errors.New("pqcrypto: key is not MLKEM768X25519")
	}
	return pk, nil
}

// HPKEPrivateKey hands an SDS-order hybrid seed to Go's crypto/hpke.
func HPKEPrivateKey(seed []byte) (hpke.PrivateKey, error) {
	x, dk, err := splitSeed(seed)
	if err != nil {
		return nil, err
	}
	return hpke.NewHybridPrivateKey(dk, x)
}

func combine(ssM, ssX, ctX, pkX []byte) []byte {
	h := sha3.New256()
	h.Write(ssM)
	h.Write(ssX)
	h.Write(ctX)
	h.Write(pkX)
	h.Write(xwingLabel)
	return h.Sum(nil)
}

// Encapsulate returns (ciphertext SDS order, shared secret) for pub. eseed,
// when not nil, is ML-KEM m (32) || X25519 ephemeral sk (32) and makes the
// result deterministic (known-answer tests only).
func Encapsulate(pub, eseed []byte) (ciphertext, shared []byte, err error) {
	x, ek, err := splitPublic(pub)
	if err != nil {
		return nil, nil, err
	}
	var ssM, ctM []byte
	var eph *ecdh.PrivateKey
	if eseed != nil {
		if len(eseed) != HybridEncapsSeedSize {
			return nil, nil, fmt.Errorf("pqcrypto: encapsulation seed must be %d bytes", HybridEncapsSeedSize)
		}
		ssM, ctM, err = mlkemtest.Encapsulate768(ek, eseed[:32])
		if err != nil {
			return nil, nil, err
		}
		eph, err = ecdh.X25519().NewPrivateKey(eseed[32:])
	} else {
		ssM, ctM = ek.Encapsulate()
		eph, err = ecdh.X25519().GenerateKey(rand.Reader)
	}
	if err != nil {
		return nil, nil, err
	}
	ssX, err := eph.ECDH(x)
	if err != nil {
		return nil, nil, err
	}
	ctX := eph.PublicKey().Bytes()
	ciphertext = append(append(make([]byte, 0, HybridCiphertextSize), ctX...), ctM...)
	return ciphertext, combine(ssM, ssX, ctX, x.Bytes()), nil
}

// Decapsulate recovers the shared secret from an SDS-order ciphertext.
func Decapsulate(seed, ciphertext []byte) ([]byte, error) {
	x, dk, err := splitSeed(seed)
	if err != nil {
		return nil, err
	}
	if len(ciphertext) != HybridCiphertextSize {
		return nil, fmt.Errorf("pqcrypto: hybrid ciphertext must be %d bytes, got %d", HybridCiphertextSize, len(ciphertext))
	}
	ctX, ctM := ciphertext[:X25519Size], ciphertext[X25519Size:]
	ssM, err := dk.Decapsulate(ctM)
	if err != nil {
		return nil, err
	}
	eph, err := ecdh.X25519().NewPublicKey(ctX)
	if err != nil {
		return nil, err
	}
	ssX, err := x.ECDH(eph)
	if err != nil {
		return nil, err
	}
	return combine(ssM, ssX, ctX, x.PublicKey().Bytes()), nil
}

// DeriveAESKey is the SDS $ENC key schedule: HKDF-SHA256(ss, salt = "",
// info = context), 32 bytes.
func DeriveAESKey(shared []byte, context string) ([]byte, error) {
	return hkdf.Key(sha256.New, shared, nil, context, 32)
}

// GCMSeal / GCMOpen are AES-256-GCM with a detached 16-byte tag.
func GCMSeal(key, nonce, aad, plaintext []byte) (ciphertext, tag []byte, err error) {
	g, err := newGCM(key, nonce)
	if err != nil {
		return nil, nil, err
	}
	out := g.Seal(nil, nonce, plaintext, aad)
	n := len(out) - GCMTagSize
	return out[:n], out[n:], nil
}

func GCMOpen(key, nonce, aad, ciphertext, tag []byte) ([]byte, error) {
	if len(tag) != GCMTagSize {
		return nil, fmt.Errorf("pqcrypto: AES-256-GCM tag must be %d bytes", GCMTagSize)
	}
	g, err := newGCM(key, nonce)
	if err != nil {
		return nil, err
	}
	in := append(append(make([]byte, 0, len(ciphertext)+GCMTagSize), ciphertext...), tag...)
	out, err := g.Open(nil, nonce, in, aad)
	if err != nil {
		return nil, errors.New("pqcrypto: AES-256-GCM authentication failed")
	}
	return out, nil
}

func newGCM(key, nonce []byte) (cipher.AEAD, error) {
	if len(key) != 32 {
		return nil, errors.New("pqcrypto: AES-256 key must be 32 bytes")
	}
	if len(nonce) != GCMNonceSize {
		return nil, fmt.Errorf("pqcrypto: AES-256-GCM nonce must be %d bytes", GCMNonceSize)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// EciesPQEncrypt / EciesPQDecrypt are hd-wallet-wasm's raw ECIES-PQ envelope
// (wallet.pqc.eciesPq, HKDF-SHA256): ciphertext (1120) || nonce (12) ||
// AES-256-GCM ciphertext || tag (16), key = HKDF-SHA256(ss, "",
// "x25519-ml-kem-768/aes-256-gcm/hkdf-sha256").
func EciesPQEncrypt(pub, aad, plaintext []byte) ([]byte, error) {
	ct, ss, err := Encapsulate(pub, nil)
	if err != nil {
		return nil, err
	}
	key, err := DeriveAESKey(ss, eciesPQInfoHKDFSHA256)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, GCMNonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	body, tag, err := GCMSeal(key, nonce, aad, plaintext)
	if err != nil {
		return nil, err
	}
	out := append(ct, nonce...)
	out = append(out, body...)
	return append(out, tag...), nil
}

func EciesPQDecrypt(seed, aad, envelope []byte) ([]byte, error) {
	if len(envelope) < eciesPQEnvelopeOverhead {
		return nil, errors.New("pqcrypto: ECIES-PQ envelope too short")
	}
	ct := envelope[:HybridCiphertextSize]
	nonce := envelope[HybridCiphertextSize : HybridCiphertextSize+GCMNonceSize]
	body := envelope[HybridCiphertextSize+GCMNonceSize : len(envelope)-GCMTagSize]
	tag := envelope[len(envelope)-GCMTagSize:]
	ss, err := Decapsulate(seed, ct)
	if err != nil {
		return nil, err
	}
	key, err := DeriveAESKey(ss, eciesPQInfoHKDFSHA256)
	if err != nil {
		return nil, err
	}
	return GCMOpen(key, nonce, aad, body, tag)
}

// ---------------------------------------------------------------------------
// ML-DSA
// ---------------------------------------------------------------------------

// MLDSA65PublicKey derives the 1952-byte public key from a 32-byte xi seed.
func MLDSA65PublicKey(seed []byte) ([]byte, error) {
	if len(seed) != MLDSASeedSize {
		return nil, fmt.Errorf("pqcrypto: ML-DSA seed must be %d bytes, got %d", MLDSASeedSize, len(seed))
	}
	var s [mldsa65.SeedSize]byte
	copy(s[:], seed)
	pk, _ := mldsa65.NewKeyFromSeed(&s)
	return pk.Bytes(), nil
}

// MLDSA65Sign signs message with the pure, deterministic ML-DSA-65 of the
// seed (empty context).
func MLDSA65Sign(seed, message []byte) ([]byte, error) {
	if len(seed) != MLDSASeedSize {
		return nil, fmt.Errorf("pqcrypto: ML-DSA seed must be %d bytes, got %d", MLDSASeedSize, len(seed))
	}
	var s [mldsa65.SeedSize]byte
	copy(s[:], seed)
	_, sk := mldsa65.NewKeyFromSeed(&s)
	sig := make([]byte, mldsa65.SignatureSize)
	if err := mldsa65.SignTo(sk, message, nil, false, sig); err != nil {
		return nil, err
	}
	return sig, nil
}

// MLDSA87PublicKey / MLDSA87Sign mirror the ML-DSA-65 helpers for the
// verifier dispatch's second level.
func MLDSA87PublicKey(seed []byte) ([]byte, error) {
	if len(seed) != MLDSASeedSize {
		return nil, fmt.Errorf("pqcrypto: ML-DSA seed must be %d bytes, got %d", MLDSASeedSize, len(seed))
	}
	var s [mldsa87.SeedSize]byte
	copy(s[:], seed)
	pk, _ := mldsa87.NewKeyFromSeed(&s)
	return pk.Bytes(), nil
}

func MLDSA87Sign(seed, message []byte) ([]byte, error) {
	if len(seed) != MLDSASeedSize {
		return nil, fmt.Errorf("pqcrypto: ML-DSA seed must be %d bytes, got %d", MLDSASeedSize, len(seed))
	}
	var s [mldsa87.SeedSize]byte
	copy(s[:], seed)
	_, sk := mldsa87.NewKeyFromSeed(&s)
	sig := make([]byte, mldsa87.SignatureSize)
	if err := mldsa87.SignTo(sk, message, nil, false, sig); err != nil {
		return nil, err
	}
	return sig, nil
}

// MLDSA65Verify verifies a pure ML-DSA-65 signature (empty context). A 32-byte
// key or 64-byte signature (Ed25519 shapes) is refused as classical.
func MLDSA65Verify(pub, message, sig []byte) error {
	if len(pub) == 32 || len(pub) == 33 || len(sig) == 64 {
		return ErrClassicalRefused
	}
	if len(pub) != mldsa65.PublicKeySize {
		return fmt.Errorf("pqcrypto: ML-DSA-65 public key must be %d bytes, got %d", mldsa65.PublicKeySize, len(pub))
	}
	if len(sig) != mldsa65.SignatureSize {
		return fmt.Errorf("pqcrypto: ML-DSA-65 signature must be %d bytes, got %d", mldsa65.SignatureSize, len(sig))
	}
	var pk mldsa65.PublicKey
	if err := pk.UnmarshalBinary(pub); err != nil {
		return err
	}
	if !mldsa65.Verify(&pk, message, nil, sig) {
		return errors.New("pqcrypto: ML-DSA-65 signature does not verify")
	}
	return nil
}

// MLDSAVerify dispatches on the public-key size: ML-DSA-65 (1952 B) or
// ML-DSA-87 (2592 B). Anything classical is refused.
func MLDSAVerify(pub, message, sig []byte) (string, error) {
	switch len(pub) {
	case mldsa65.PublicKeySize:
		return AlgMLDSA65, MLDSA65Verify(pub, message, sig)
	case mldsa87.PublicKeySize:
		if len(sig) != mldsa87.SignatureSize {
			return AlgMLDSA87, fmt.Errorf("pqcrypto: ML-DSA-87 signature must be %d bytes, got %d", mldsa87.SignatureSize, len(sig))
		}
		var pk mldsa87.PublicKey
		if err := pk.UnmarshalBinary(pub); err != nil {
			return AlgMLDSA87, err
		}
		if !mldsa87.Verify(&pk, message, nil, sig) {
			return AlgMLDSA87, errors.New("pqcrypto: ML-DSA-87 signature does not verify")
		}
		return AlgMLDSA87, nil
	case 32, 33, 65:
		return "", ErrClassicalRefused
	default:
		return "", fmt.Errorf("pqcrypto: unsupported signature public key size %d", len(pub))
	}
}

// ---------------------------------------------------------------------------
// sdn-pq-hd-purpose-v2
// ---------------------------------------------------------------------------

// Purpose is a slot of sdn-pq-hd-purpose-v2.
type Purpose uint32

const (
	PurposeAuthentication Purpose = 0 // ML-DSA-65, 32 B
	PurposeEncryption     Purpose = 1 // X25519 + ML-KEM-768, 96 B
	PurposePublication    Purpose = 2 // ML-DSA-65, 32 B (publication / licensing)
)

func (p Purpose) algorithm() (string, int, error) {
	switch p {
	case PurposeAuthentication, PurposePublication:
		return "ml-dsa-65", MLDSASeedSize, nil
	case PurposeEncryption:
		return "x25519-ml-kem-768", HybridSeedSize, nil
	}
	return "", 0, fmt.Errorf("pqcrypto: unknown purpose %d", p)
}

// DeriveSeed derives one purpose seed of sdn-pq-hd-purpose-v2.
func DeriveSeed(masterSeed []byte, account uint32, purpose Purpose) ([]byte, error) {
	if len(masterSeed) != MasterSeedSize {
		return nil, fmt.Errorf("pqcrypto: master seed must be %d bytes, got %d", MasterSeedSize, len(masterSeed))
	}
	if account >= 0x80000000 {
		return nil, errors.New("pqcrypto: account must be below 2^31")
	}
	alg, size, err := purpose.algorithm()
	if err != nil {
		return nil, err
	}
	info := fmt.Sprintf("account/%d/purpose/%d/alg/%s/index/0", account, uint32(purpose), alg)
	return hkdf.Key(sha512.New, masterSeed, []byte(identityHKDFSalt), info, size)
}

// Identity is the derived sdn-pq-hd-purpose-v2 identity. Seeds are secret.
type Identity struct {
	Account           uint32
	AuthSeed          []byte // 32 B ML-DSA-65 xi
	EncryptionSeed    []byte // 96 B hybrid seed
	PublicationSeed   []byte // 32 B ML-DSA-65 xi
	AuthPublicKey     []byte // 1952 B
	EncryptionPublic  []byte // 1216 B
	PublicationPublic []byte // 1952 B
}

// DeriveIdentity derives all three slots for one account.
func DeriveIdentity(masterSeed []byte, account uint32) (*Identity, error) {
	id := &Identity{Account: account}
	var err error
	if id.AuthSeed, err = DeriveSeed(masterSeed, account, PurposeAuthentication); err != nil {
		return nil, err
	}
	if id.EncryptionSeed, err = DeriveSeed(masterSeed, account, PurposeEncryption); err != nil {
		return nil, err
	}
	if id.PublicationSeed, err = DeriveSeed(masterSeed, account, PurposePublication); err != nil {
		return nil, err
	}
	if id.AuthPublicKey, err = MLDSA65PublicKey(id.AuthSeed); err != nil {
		return nil, err
	}
	if id.EncryptionPublic, err = HybridPublicKey(id.EncryptionSeed); err != nil {
		return nil, err
	}
	if id.PublicationPublic, err = MLDSA65PublicKey(id.PublicationSeed); err != nil {
		return nil, err
	}
	return id, nil
}

// Clone returns a deep copy, so a cached identity can be handed out and the
// copy zeroed by its caller.
func (id *Identity) Clone() *Identity {
	if id == nil {
		return nil
	}
	cp := func(b []byte) []byte { return append([]byte(nil), b...) }
	return &Identity{
		Account:           id.Account,
		AuthSeed:          cp(id.AuthSeed),
		EncryptionSeed:    cp(id.EncryptionSeed),
		PublicationSeed:   cp(id.PublicationSeed),
		AuthPublicKey:     cp(id.AuthPublicKey),
		EncryptionPublic:  cp(id.EncryptionPublic),
		PublicationPublic: cp(id.PublicationPublic),
	}
}

// Zero wipes the identity's seeds.
func (id *Identity) Zero() {
	if id == nil {
		return
	}
	for _, b := range [][]byte{id.AuthSeed, id.EncryptionSeed, id.PublicationSeed} {
		for i := range b {
			b[i] = 0
		}
	}
}

// RandomReader is crypto/rand, exposed so packages can take an io.Reader.
var RandomReader io.Reader = rand.Reader

// checkExpandedMLDSA65 checks that an expanded ML-DSA-65 private key is the
// one seed expands to (FIPS 204 sk encoding).
func checkExpandedMLDSA65(seed, expanded []byte) error {
	var s [mldsa65.SeedSize]byte
	copy(s[:], seed)
	_, sk := mldsa65.NewKeyFromSeed(&s)
	if !bytes.Equal(sk.Bytes(), expanded) {
		return errors.New("pqcrypto: the ML-DSA-65 expanded key is not the one its seed expands to")
	}
	return nil
}
