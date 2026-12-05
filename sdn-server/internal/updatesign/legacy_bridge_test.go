package updatesign

// The explicit legacy Ed25519 bridge (SignerOptions): never the default, Hop 1
// for unmodified v1.1.x nodes, Hop 2 for the one-way rotation to ML-DSA roots.
// Keys are generated at test time.

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
	"github.com/spacedatanetwork/sdn-server/internal/update"
)

func newLegacyKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return priv
}

func bridgeSigner(t *testing.T, legacy ed25519.PrivateKey, cosign []byte) *Signer {
	t.Helper()
	signer, err := NewSignerWithOptions(legacy, NewAuditLog(filepath.Join(t.TempDir(), "audit.jsonl")),
		SignerOptions{AllowLegacyEd25519Bridge: true, CoSignMLDSA: cosign})
	if err != nil {
		t.Fatalf("NewSignerWithOptions: %v", err)
	}
	return signer
}

func validateWith(t *testing.T, signed []byte, roots update.TrustedRoots) error {
	t.Helper()
	m, err := update.ParseManifest(signed)
	if err != nil {
		t.Fatal(err)
	}
	bundleSum := sha256.Sum256([]byte("bundle payload"))
	_, err = m.Validate(hex.EncodeToString(bundleSum[:]), update.VerifyOptions{
		Platform: "linux", Arch: "amd64", CurrentSequence: 1, TrustedRoots: roots,
		Now: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC),
	})
	return err
}

func TestDefaultSignerRefusesEd25519AndBridgeFields(t *testing.T) {
	if _, err := NewSigner(newLegacyKey(t), NewAuditLog(filepath.Join(t.TempDir(), "a.jsonl"))); !errors.Is(err, pqcrypto.ErrClassicalRefused) {
		t.Fatalf("default signer with an Ed25519 key: %v, want ErrClassicalRefused", err)
	}
	_, seed, _ := testMLDSAKey()
	if _, err := NewSignerWithOptions(seed, NewAuditLog(filepath.Join(t.TempDir(), "a.jsonl")), SignerOptions{CoSignMLDSA: seed}); err == nil {
		t.Fatal("a co-signing key without the bridge was accepted")
	}
	signer, _, _ := newTestSigner(t)
	if _, err := signer.Sign(Request{Manifest: manifestDoc(t, signer.KeyID(), func(doc map[string]any) {
		doc["signing"].(map[string]any)["algorithm"] = update.LegacyBridgeAlgorithm
	})}); err == nil {
		t.Fatal("the default signer signed an Ed25519-labelled manifest")
	}
	if _, err := signer.Sign(Request{Manifest: manifestDoc(t, signer.KeyID(), func(doc map[string]any) {
		doc["signing"].(map[string]any)["pq_key_id"] = signer.KeyID()
	})}); err == nil {
		t.Fatal("the default signer signed a manifest carrying pq_* fields")
	}
}

func TestBridgeHop1SignsWhatV11xVerifiesAndNoPQNodeAccepts(t *testing.T) {
	legacy := newLegacyKey(t)
	signer := bridgeSigner(t, legacy, nil)
	ed := func(doc map[string]any) {
		doc["signing"].(map[string]any)["algorithm"] = update.LegacyBridgeAlgorithm
		doc["signing"].(map[string]any)["public_key"] = signer.PublicKeyB64()
	}
	raw := manifestDoc(t, signer.KeyID(), ed)
	result, err := signer.Sign(Request{Manifest: raw})
	if err != nil {
		t.Fatalf("Hop 1 sign: %v", err)
	}
	if result.Algorithm != update.LegacyBridgeAlgorithm || result.PQSignatureB64 != "" {
		t.Fatalf("Hop 1 result algorithm=%s pq=%q", result.Algorithm, result.PQSignatureB64)
	}
	signed := withSignature(t, raw, result.SignatureB64)
	legacyRoots := update.TrustedRoots{signer.KeyID(): signer.PublicKeyB64()}
	if err := update.VerifyLegacyHop1Manifest(signed, legacyRoots); err != nil {
		t.Fatalf("Hop 1 does not verify as v1.1.x verifies it: %v", err)
	}
	if err := validateWith(t, signed, legacyRoots); !errors.Is(err, pqcrypto.ErrClassicalRefused) {
		t.Fatalf("a PQ node on legacy roots accepted Hop 1: %v", err)
	}
	// Hop 1 never carries trust_roots or pq_* fields.
	pub, _, _ := testMLDSAKey()
	spki, _ := pqcrypto.MarshalMLDSASPKI(pub)
	if _, err := signer.Sign(Request{Manifest: manifestDoc(t, signer.KeyID(), func(doc map[string]any) {
		ed(doc)
		doc["trust_roots"] = map[string]any{update.RootKeyID(pub): stdBase64(spki)}
	})}); err == nil {
		t.Fatal("Hop 1 signed trust_roots without a co-signing key")
	}
}

func TestBridgeHop2RotationVerifiesOnLegacyRootsOnly(t *testing.T) {
	legacy := newLegacyKey(t)
	pub, seed, _ := testMLDSAKey()
	spki, _ := pqcrypto.MarshalMLDSASPKI(pub)
	newID := update.RootKeyID(pub)
	signer := bridgeSigner(t, legacy, seed)
	mutate := func(doc map[string]any) {
		doc["signing"].(map[string]any)["algorithm"] = update.LegacyBridgeAlgorithm
		doc["signing"].(map[string]any)["public_key"] = signer.PublicKeyB64()
		doc["signing"].(map[string]any)["pq_key_id"] = newID
		doc["signing"].(map[string]any)["pq_algorithm"] = pqcrypto.AlgMLDSA65
		doc["trust_roots"] = map[string]any{newID: stdBase64(spki)}
	}
	raw := manifestDoc(t, signer.KeyID(), mutate)
	result, err := signer.Sign(Request{Manifest: raw})
	if err != nil {
		t.Fatalf("Hop 2 sign: %v", err)
	}
	if result.PQKeyID != newID || result.PQAlgorithm != pqcrypto.AlgMLDSA65 || result.PQSignatureB64 == "" {
		t.Fatalf("Hop 2 result = %+v", result)
	}
	signed := withSignature(t, raw, result.SignatureB64)
	signed = withField(t, signed, "pq_signature", result.PQSignatureB64)
	legacyRoots := update.TrustedRoots{signer.KeyID(): signer.PublicKeyB64()}
	if err := validateWith(t, signed, legacyRoots); err != nil {
		t.Fatalf("Hop 2 on legacy roots: %v", err)
	}
	if err := validateWith(t, signed, update.TrustedRoots{newID: stdBase64(spki)}); !errors.Is(err, pqcrypto.ErrClassicalRefused) {
		t.Fatalf("Hop 2 on PQ roots: %v, want ErrClassicalRefused", err)
	}

	// Hop 2 refuses to sign Ed25519 trust_roots, a missing co-signing root
	// and unstated pq_* fields.
	for name, bad := range map[string]func(map[string]any){
		"Ed25519 trust root": func(doc map[string]any) {
			mutate(doc)
			doc["trust_roots"] = map[string]any{signer.KeyID(): signer.PublicKeyB64()}
		},
		"co-signing key not in trust_roots": func(doc map[string]any) {
			mutate(doc)
			other, _, _ := testMLDSAKey()
			otherSPKI, _ := pqcrypto.MarshalMLDSASPKI(other)
			doc["trust_roots"] = map[string]any{update.RootKeyID(other): stdBase64(otherSPKI)}
		},
		"no trust_roots": func(doc map[string]any) {
			mutate(doc)
			delete(doc, "trust_roots")
		},
		"pq_key_id unstated": func(doc map[string]any) {
			mutate(doc)
			delete(doc["signing"].(map[string]any), "pq_key_id")
		},
	} {
		if _, err := signer.Sign(Request{Manifest: manifestDoc(t, signer.KeyID(), bad)}); err == nil {
			t.Fatalf("Hop 2 signed with %s", name)
		}
	}
}

// withField sets signing.<field> as the producer does after signing.
func withField(t *testing.T, raw []byte, field, value string) []byte {
	t.Helper()
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	var doc map[string]any
	if err := decoder.Decode(&doc); err != nil {
		t.Fatal(err)
	}
	doc["signing"].(map[string]any)[field] = value
	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return out
}
