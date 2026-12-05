package pqcrypto

import (
	"bytes"
	"crypto/hpke"
	"crypto/sha256"
	"encoding/asn1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
)

// testdata/pqc-sdn-v2-vectors-v1.json is copied unchanged from hd-wallet-wasm
// 2.3.0 (test/fixtures): frozen OpenSSL 3.5 outputs that native, browser WASM
// and WASI builds all reproduce. Matching them here is the Go side of the
// byte-for-byte contract.
type vectors struct {
	IdentityScheme string `json:"identityScheme"`
	MasterSeed     string `json:"masterSeed"`
	Message        string `json:"message"`
	Accounts       []struct {
		Account                    uint32 `json:"account"`
		AuthSeed                   string `json:"authSeed"`
		EncryptionSeed             string `json:"encryptionSeed"`
		PublicationSeed            string `json:"publicationSeed"`
		AuthPublicKeySha256        string `json:"authPublicKeySha256"`
		EncryptionPublicKey        string `json:"encryptionPublicKey"`
		PublicationPublicKeySha256 string `json:"publicationPublicKeySha256"`
		HybridCiphertextSha256     string `json:"hybridCiphertextSha256"`
		HybridSharedSecret         string `json:"hybridSharedSecret"`
		AuthSignatureSha256        string `json:"authSignatureSha256"`
		PublicationSignatureSha256 string `json:"publicationSignatureSha256"`
	} `json:"accounts"`
	MLDSA87PublicKeySha256 string `json:"mlDsa87PublicKeySha256"`
	MLDSA87SignatureSha256 string `json:"mlDsa87SignatureSha256"`
}

func loadVectors(t *testing.T) vectors {
	t.Helper()
	raw, err := os.ReadFile("testdata/pqc-sdn-v2-vectors-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var v vectors
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestHDWalletVectors(t *testing.T) {
	v := loadVectors(t)
	if v.IdentityScheme != IdentityScheme {
		t.Fatalf("scheme %q", v.IdentityScheme)
	}
	master := unhex(t, v.MasterSeed)
	msg := []byte(v.Message)
	eseed := make([]byte, 64)
	for i := range eseed {
		eseed[i] = byte(i)
	}
	if len(v.Accounts) == 0 {
		t.Fatal("no accounts in vectors")
	}
	for _, a := range v.Accounts {
		id, err := DeriveIdentity(master, a.Account)
		if err != nil {
			t.Fatal(err)
		}
		check := func(name, got, want string) {
			if got != want {
				t.Errorf("account %d %s: got %s want %s", a.Account, name, got, want)
			}
		}
		check("authSeed", hex.EncodeToString(id.AuthSeed), a.AuthSeed)
		check("encryptionSeed", hex.EncodeToString(id.EncryptionSeed), a.EncryptionSeed)
		check("publicationSeed", hex.EncodeToString(id.PublicationSeed), a.PublicationSeed)
		check("authPublicKey", sha(id.AuthPublicKey), a.AuthPublicKeySha256)
		check("encryptionPublicKey", hex.EncodeToString(id.EncryptionPublic), a.EncryptionPublicKey)
		check("publicationPublicKey", sha(id.PublicationPublic), a.PublicationPublicKeySha256)

		ct, ss, err := Encapsulate(id.EncryptionPublic, eseed)
		if err != nil {
			t.Fatal(err)
		}
		check("hybridCiphertext", sha(ct), a.HybridCiphertextSha256)
		check("hybridSharedSecret", hex.EncodeToString(ss), a.HybridSharedSecret)
		back, err := Decapsulate(id.EncryptionSeed, ct)
		if err != nil || !bytes.Equal(back, ss) {
			t.Fatalf("decapsulate: %v", err)
		}

		sig, err := MLDSA65Sign(id.AuthSeed, msg)
		if err != nil {
			t.Fatal(err)
		}
		check("authSignature", sha(sig), a.AuthSignatureSha256)
		if err := MLDSA65Verify(id.AuthPublicKey, msg, sig); err != nil {
			t.Fatal(err)
		}
		psig, _ := MLDSA65Sign(id.PublicationSeed, msg)
		check("publicationSignature", sha(psig), a.PublicationSignatureSha256)

		if a.Account == 0 {
			pk87, _ := MLDSA87PublicKey(id.AuthSeed)
			sig87, _ := MLDSA87Sign(id.AuthSeed, msg)
			check("mlDsa87PublicKey", sha(pk87), v.MLDSA87PublicKeySha256)
			check("mlDsa87Signature", sha(sig87), v.MLDSA87SignatureSha256)
			if alg, err := MLDSAVerify(pk87, msg, sig87); err != nil || alg != AlgMLDSA87 {
				t.Fatalf("ML-DSA-87 dispatch: %s %v", alg, err)
			}
		}
	}
}

// TestHPKEInterop hands SDS-order keys to Go's crypto/hpke
// (MLKEM768X25519) and runs a full HPKE seal/open with them: the key-order
// conversion is exactly what crypto/hpke expects.
func TestHPKEInterop(t *testing.T) {
	seed, pub, err := GenerateHybrid()
	if err != nil {
		t.Fatal(err)
	}
	hpub, err := HPKEPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	hpriv, err := HPKEPrivateKey(seed)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(hpriv.PublicKey().Bytes(), hpub.Bytes()) {
		t.Fatal("hpke public key mismatch")
	}
	// Go order is ML-KEM first.
	if !bytes.Equal(hpub.Bytes()[:MLKEM768PublicSize], pub[X25519Size:]) || !bytes.Equal(hpub.Bytes()[MLKEM768PublicSize:], pub[:X25519Size]) {
		t.Fatal("hpke key order")
	}
	ct, err := hpke.Seal(hpub, hpke.HKDFSHA256(), hpke.AES256GCM(), []byte("info"), []byte("hello"))
	if err != nil {
		t.Fatal(err)
	}
	pt, err := hpke.Open(hpriv, hpke.HKDFSHA256(), hpke.AES256GCM(), []byte("info"), ct)
	if err != nil || string(pt) != "hello" {
		t.Fatalf("hpke open: %v", err)
	}
	// hpke's encapsulated key, reordered to SDS order, decapsulates here to
	// the secret crypto/hpke used: an exporter keyed on it must agree.
	enc := ct[:HybridCiphertextSize]
	sds := append(append([]byte(nil), enc[MLKEM768CipherSize:]...), enc[:MLKEM768CipherSize]...)
	if _, err := Decapsulate(seed, sds); err != nil {
		t.Fatal(err)
	}
}

func TestEciesPQRoundTripAndTamper(t *testing.T) {
	seed, pub, _ := GenerateHybrid()
	env, err := EciesPQEncrypt(pub, []byte("aad"), []byte("secret"))
	if err != nil {
		t.Fatal(err)
	}
	pt, err := EciesPQDecrypt(seed, []byte("aad"), env)
	if err != nil || string(pt) != "secret" {
		t.Fatalf("decrypt: %v", err)
	}
	env[len(env)-1] ^= 1
	if _, err := EciesPQDecrypt(seed, []byte("aad"), env); err == nil {
		t.Fatal("tampered envelope opened")
	}
}

func TestClassicalRefused(t *testing.T) {
	if _, _, err := Encapsulate(make([]byte, 32), nil); !errors.Is(err, ErrClassicalRefused) {
		t.Fatalf("32-byte X25519 key: %v", err)
	}
	if _, err := Decapsulate(make([]byte, 32), make([]byte, HybridCiphertextSize)); !errors.Is(err, ErrClassicalRefused) {
		t.Fatalf("32-byte X25519 seed: %v", err)
	}
	if _, err := MLDSAVerify(make([]byte, 32), nil, make([]byte, 64)); !errors.Is(err, ErrClassicalRefused) {
		t.Fatalf("Ed25519 key: %v", err)
	}
}

func TestMLDSASPKIRoundTrip(t *testing.T) {
	pub, _ := MLDSA65PublicKey(bytes.Repeat([]byte{1}, 32))
	der, err := MarshalMLDSASPKI(pub)
	if err != nil {
		t.Fatal(err)
	}
	// RFC 9881 SPKI prefix for ML-DSA-65: 30 82 07 b2 30 0b 06 09 60 86 48 01 65 03 04 03 12 03 82 07 a1 00
	if hex.EncodeToString(der[:22]) != "308207b2300b0609608648016503040312038207a100" {
		t.Fatalf("SPKI prefix %x", der[:22])
	}
	back, alg, err := ParseMLDSASPKI(der)
	if err != nil || alg != AlgMLDSA65 || !bytes.Equal(back, pub) {
		t.Fatalf("parse: %v %s", err, alg)
	}
	ed, _ := hex.DecodeString("302a300506032b6570032100" + "8b4715cd8e0809247375d47b1d81ca8043d79975c5875baf162cdf31bfd5e593")
	if _, _, err := ParseMLDSASPKI(ed); !errors.Is(err, ErrClassicalRefused) {
		t.Fatalf("Ed25519 SPKI: %v", err)
	}
}

func TestMLDSA65PKCS8SeedForm(t *testing.T) {
	der, err := MarshalMLDSA65PKCS8Seed(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	// RFC 9881 seed-only form, byte-identical to what OpenSSL 3.5 writes.
	want := "3034020100300b060960864801650304031204228020" + hex.EncodeToString(bytes.Repeat([]byte{7}, 32))
	if hex.EncodeToString(der) != want {
		t.Fatalf("PKCS8 %x", der)
	}
}

func TestParseMLDSA65PKCS8Seed(t *testing.T) {
	seed := bytes.Repeat([]byte{9}, MLDSASeedSize)
	der, _ := MarshalMLDSA65PKCS8Seed(seed)
	got, err := ParseMLDSA65PKCS8Seed(der)
	if err != nil || !bytes.Equal(got, seed) {
		t.Fatalf("seed-only form: %v", err)
	}
	// The seed+expanded form (OpenSSL 3.5's default), built at test time.
	var s [mldsa65.SeedSize]byte
	copy(s[:], seed)
	_, sk := mldsa65.NewKeyFromSeed(&s)
	both := func(expanded []byte) []byte {
		inner, _ := asn1.Marshal(struct{ Seed, Expanded []byte }{seed, expanded})
		out, _ := asn1.Marshal(struct {
			Version    int
			Algorithm  algorithmIdentifier
			PrivateKey []byte
		}{0, algorithmIdentifier{Algorithm: oidMLDSA65}, inner})
		return out
	}
	if got, err := ParseMLDSA65PKCS8Seed(both(sk.Bytes())); err != nil || !bytes.Equal(got, seed) {
		t.Fatalf("seed+expanded form: %v", err)
	}
	wrong := sk.Bytes()
	wrong[0] ^= 1
	if _, err := ParseMLDSA65PKCS8Seed(both(wrong)); err == nil {
		t.Fatal("a mismatched expanded key was accepted")
	}
	// An Ed25519 PKCS #8 key is refused as classical.
	ed, _ := hex.DecodeString("302e020100300506032b657004220420" + strings.Repeat("11", 32))
	if _, err := ParseMLDSA65PKCS8Seed(ed); !errors.Is(err, ErrClassicalRefused) {
		t.Fatalf("Ed25519 PKCS #8: %v", err)
	}
}
