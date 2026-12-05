package update

// The one-way Ed25519 -> ML-DSA update-root ratchet (legacy_bridge.go). Every
// key here is generated at test time; nothing is committed.

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
	"github.com/spacedatanetwork/sdn-server/internal/sigdomain"
)

type legacyTestKey struct {
	priv ed25519.PrivateKey
	pub  ed25519.PublicKey
	id   string
}

func newLegacyTestKey(t *testing.T) legacyTestKey {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return legacyTestKey{priv: priv, pub: pub, id: RootKeyID(pub)}
}

func (k legacyTestKey) spki(t *testing.T) string {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(k.pub)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(der)
}

func (k legacyTestKey) roots(t *testing.T) TrustedRoots { return TrustedRoots{k.id: k.spki(t)} }

func pqRoot(t *testing.T, k mldsaTestKey) (string, string) {
	t.Helper()
	return RootKeyID(k.pub), k.spkiBase64(t)
}

// bridgeManifest is a manifest Ed25519-signed by legacy. cosign (optional)
// co-signs as pq_key_id; coSigner (optional) is the key that actually makes
// pq_signature, to forge a co-signature under another key.
func bridgeManifest(t *testing.T, legacy legacyTestKey, bundleBytes, wasmBytes []byte, mutate func(map[string]any), cosign *mldsaTestKey, coSigner *mldsaTestKey) []byte {
	t.Helper()
	doc := map[string]any{
		"schema":     ManifestSchema,
		"update_id":  "bridge-0001",
		"version":    "9.9.9",
		"sequence":   int64(42),
		"channel":    "beta",
		"created_at": "2026-06-01T00:00:00Z",
		"expires_at": "2030-01-01T00:00:00Z",
		"target":     map[string]any{"platform": runtime.GOOS, "arch": runtime.GOARCH, "kind": "cli-bundle"},
		"bundle":     map[string]any{"hash": sha256Hex(bundleBytes), "size": int64(len(bundleBytes)), "format": "tar.gz"},
		"wasm":       map[string]any{"hash": sha256Hex(wasmBytes)},
		"signing": map[string]any{
			"key_id":           legacy.id,
			"algorithm":        LegacyBridgeAlgorithm,
			"public_key":       legacy.spki(t),
			"statement_domain": sigdomain.DomainUpdateManifestV1,
		},
	}
	if cosign != nil {
		doc["signing"].(map[string]any)["pq_key_id"] = RootKeyID(cosign.pub)
		doc["signing"].(map[string]any)["pq_algorithm"] = pqcrypto.AlgMLDSA65
	}
	if mutate != nil {
		mutate(doc)
	}
	canonical, err := CanonicalManifestBytes(sortedJSON(t, doc))
	if err != nil {
		t.Fatal(err)
	}
	statement := manifestTestStatement(t, canonical)
	doc["signing"].(map[string]any)["signature"] = base64.StdEncoding.EncodeToString(ed25519.Sign(legacy.priv, statement))
	if coSigner == nil {
		coSigner = cosign
	}
	if coSigner != nil {
		doc["signing"].(map[string]any)["pq_signature"] = base64.StdEncoding.EncodeToString(coSigner.sign(t, statement))
	}
	return sortedJSON(t, doc)
}

func legacySignal(t *testing.T, legacy legacyTestKey, algorithm string) []byte {
	t.Helper()
	signal := &Signal{
		Schema:      SignalSchema,
		UpdateID:    "sdn-cli-bundle-1.2.3",
		Version:     "1.2.3",
		Sequence:    100,
		Channel:     "beta",
		Target:      ManifestTarget{Platform: "linux", Arch: "amd64", Kind: "cli-bundle"},
		FeedBaseURL: "https://feed.example/updates",
		ManifestURL: "https://feed.example/updates/cli-bundle/beta/linux/amd64/1.2.3/manifest.json",
		CarrierURL:  "https://feed.example/updates/cli-bundle/beta/linux/amd64/1.2.3/update.wasm",
		PublishedAt: time.Now().UTC().Format(time.RFC3339),
		Signing: SignalSigning{
			KeyID:           legacy.id,
			PublicKey:       legacy.spki(t),
			Algorithm:       algorithm,
			StatementDomain: sigdomain.DomainUpdateSignalV1,
		},
	}
	unsigned, err := json.Marshal(signal)
	if err != nil {
		t.Fatal(err)
	}
	statement, err := SignalStatement(unsigned)
	if err != nil {
		t.Fatal(err)
	}
	signal.Signing.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(legacy.priv, statement))
	signed, err := json.Marshal(signal)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func requireClassicalRefused(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, pqcrypto.ErrClassicalRefused) {
		t.Fatalf("%s: %v, want pqcrypto.ErrClassicalRefused", what, err)
	}
}

func bridgeFixture(t *testing.T) ([]byte, []byte) {
	t.Helper()
	bundle := makeBundleTarGz(t, "9.9.9", map[string]string{"bin/spacedatanetwork": "binary-9.9.9"})
	return bundle, BuildCarrier(bundle)
}

func verifyBridge(raw []byte, roots TrustedRoots, bundle []byte) error {
	m, err := ParseManifest(raw)
	if err != nil {
		return err
	}
	_, err = m.Validate(sha256Hex(bundle), HostVerifyOptions(roots, 0, time.Now()))
	return err
}

func TestRatchetRootsState(t *testing.T) {
	legacy := newLegacyTestKey(t)
	pq := newMLDSATestKey(t)
	id, spki := pqRoot(t, pq)
	cases := []struct {
		name  string
		roots TrustedRoots
		want  bool
	}{
		{"legacy Ed25519 only", legacy.roots(t), true},
		{"legacy raw hex", TrustedRoots{legacy.id: strings.ToLower(hexEncode(legacy.pub))}, true},
		{"ML-DSA only", TrustedRoots{id: spki}, false},
		{"mixed Ed25519 + ML-DSA", TrustedRoots{legacy.id: legacy.spki(t), id: spki}, false},
		{"Ed25519 under the wrong key id", TrustedRoots{"000000000000": legacy.spki(t)}, false},
		{"undecodable", TrustedRoots{"abc": "not-a-key"}, false},
		{"empty", TrustedRoots{}, false},
	}
	for _, c := range cases {
		if got := c.roots.LegacyEd25519Only(); got != c.want {
			t.Errorf("%s: LegacyEd25519Only = %v, want %v", c.name, got, c.want)
		}
	}
}

func hexEncode(b []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, 0, len(b)*2)
	for _, v := range b {
		out = append(out, digits[v>>4], digits[v&15])
	}
	return string(out)
}

// A PQ-rooted node is pure ML-DSA: an Ed25519 signal and an Ed25519 manifest
// are refused as classical, even a complete, valid Hop 2 rotation.
func TestRatchetPQRootedNodeRefusesEveryEd25519Signal(t *testing.T) {
	legacy := newLegacyTestKey(t)
	pq := newMLDSATestKey(t)
	next := newMLDSATestKey(t)
	pqID, pqSPKI := pqRoot(t, pq)
	nextID, nextSPKI := pqRoot(t, next)
	bundle, wasm := bridgeFixture(t)
	for name, roots := range map[string]TrustedRoots{
		"ML-DSA only":            {pqID: pqSPKI},
		"mixed Ed25519 + ML-DSA": {pqID: pqSPKI, legacy.id: legacy.spki(t)},
	} {
		signal, err := ParseSignal(legacySignal(t, legacy, LegacyBridgeAlgorithm))
		if err != nil {
			t.Fatal(err)
		}
		requireClassicalRefused(t, name+": Ed25519 signal", signal.Verify(hostOpts(roots)))
		omitted, err := ParseSignal(legacySignal(t, legacy, ""))
		if err != nil {
			t.Fatal(err)
		}
		requireClassicalRefused(t, name+": signal with no algorithm", omitted.Verify(hostOpts(roots)))

		plain := bridgeManifest(t, legacy, bundle, wasm, nil, nil, nil)
		requireClassicalRefused(t, name+": Ed25519 manifest", verifyBridge(plain, roots, bundle))

		rotation := bridgeManifest(t, legacy, bundle, wasm, func(doc map[string]any) {
			doc["trust_roots"] = map[string]any{nextID: nextSPKI}
		}, &next, nil)
		requireClassicalRefused(t, name+": Ed25519 manifest with ML-DSA trust_roots + pq_signature", verifyBridge(rotation, roots, bundle))
		m, err := ParseManifest(rotation)
		if err != nil {
			t.Fatal(err)
		}
		requireClassicalRefused(t, name+": VerifySignature", m.VerifySignature(roots))
	}
}

// On legacy roots an Ed25519 manifest passes ONLY as the complete rotation.
func TestRatchetLegacyNodeRefusesEverythingButTheRotation(t *testing.T) {
	legacy := newLegacyTestKey(t)
	other := newLegacyTestKey(t)
	next := newMLDSATestKey(t)
	forger := newMLDSATestKey(t)
	nextID, nextSPKI := pqRoot(t, next)
	bundle, wasm := bridgeFixture(t)
	roots := legacy.roots(t)
	withRoots := func(r map[string]any) func(map[string]any) {
		return func(doc map[string]any) { doc["trust_roots"] = r }
	}

	requireClassicalRefused(t, "Ed25519 manifest without trust_roots (an ordinary release)",
		verifyBridge(bridgeManifest(t, legacy, bundle, wasm, nil, nil, nil), roots, bundle))
	requireClassicalRefused(t, "Ed25519 manifest with Ed25519 trust_roots",
		verifyBridge(bridgeManifest(t, legacy, bundle, wasm, withRoots(map[string]any{other.id: other.spki(t)}), nil, nil), roots, bundle))
	requireClassicalRefused(t, "Ed25519 manifest with Ed25519 trust_roots and a co-signature",
		verifyBridge(bridgeManifest(t, legacy, bundle, wasm, withRoots(map[string]any{other.id: other.spki(t), nextID: nextSPKI}), &next, nil), roots, bundle))
	requireClassicalRefused(t, "ML-DSA trust_roots, no pq_signature",
		verifyBridge(bridgeManifest(t, legacy, bundle, wasm, withRoots(map[string]any{nextID: nextSPKI}), nil, nil), roots, bundle))
	requireClassicalRefused(t, "ML-DSA trust_roots, pq_signature forged by another ML-DSA key",
		verifyBridge(bridgeManifest(t, legacy, bundle, wasm, withRoots(map[string]any{nextID: nextSPKI}), &next, &forger), roots, bundle))
	requireClassicalRefused(t, "ML-DSA trust_roots, pq_key_id outside them",
		verifyBridge(bridgeManifest(t, legacy, bundle, wasm, withRoots(map[string]any{nextID: nextSPKI}), &forger, nil), roots, bundle))
	requireClassicalRefused(t, "pq_algorithm not ML-DSA",
		verifyBridge(bridgeManifest(t, legacy, bundle, wasm, func(doc map[string]any) {
			doc["trust_roots"] = map[string]any{nextID: nextSPKI}
			doc["signing"].(map[string]any)["pq_algorithm"] = "Ed25519"
		}, &next, nil), roots, bundle))

	requireClassicalRefused(t, "a complete rotation shaped as a module update",
		verifyBridge(bridgeManifest(t, legacy, bundle, wasm, func(doc map[string]any) {
			doc["trust_roots"] = map[string]any{nextID: nextSPKI}
			doc["target"].(map[string]any)["kind"] = TargetKindModuleUpdate
			doc["modules"] = []any{map[string]any{"id": "flatsql", "hash": sha256Hex([]byte("m")), "path": "runtime/modules/flatsql/flatsql.wasm"}}
		}, &next, nil), roots, bundle))

	// Valid rotation, but the Ed25519 signature is not from a current root.
	if err := verifyBridge(bridgeManifest(t, other, bundle, wasm, withRoots(map[string]any{nextID: nextSPKI}), &next, nil), roots, bundle); err == nil || !strings.Contains(err.Error(), "untrusted") {
		t.Fatalf("rotation signed by a stranger's Ed25519 key: %v, want untrusted", err)
	}
	// A rotation whose trust_roots were changed after signing.
	valid := bridgeManifest(t, legacy, bundle, wasm, withRoots(map[string]any{nextID: nextSPKI}), &next, nil)
	var doc map[string]any
	if err := json.Unmarshal(valid, &doc); err != nil {
		t.Fatal(err)
	}
	forgerID, forgerSPKI := pqRoot(t, forger)
	doc["trust_roots"].(map[string]any)[forgerID] = forgerSPKI
	tampered, _ := json.Marshal(doc)
	if err := verifyBridge(tampered, roots, bundle); err == nil || !strings.Contains(err.Error(), "invalid update signature") {
		t.Fatalf("rotation with a root added after signing: %v, want invalid signature", err)
	}
	// A stripped co-signature over a valid Ed25519 signature.
	if err := json.Unmarshal(valid, &doc); err != nil {
		t.Fatal(err)
	}
	delete(doc["signing"].(map[string]any), "pq_signature")
	stripped, _ := json.Marshal(doc)
	requireClassicalRefused(t, "rotation with its pq_signature stripped", verifyBridge(stripped, roots, bundle))

	if err := verifyBridge(valid, roots, bundle); err != nil {
		t.Fatalf("the complete Hop 2 rotation on legacy roots: %v", err)
	}
}

// Hop 2 through Stage + Apply: the ML-DSA roots are installed atomically, and
// from then on Ed25519 is refused permanently while ML-DSA releases apply.
func TestRatchetHop2InstallsMLDSARootsAndEd25519IsDeadForever(t *testing.T) {
	legacy := newLegacyTestKey(t)
	next := newMLDSATestKey(t)
	nextID, nextSPKI := pqRoot(t, next)
	paths, _ := setupBundleRoot(t, newTestSigner(t))
	rootsJSON, _ := json.Marshal(legacy.roots(t))
	if err := os.WriteFile(paths.Trust, rootsJSON, 0o644); err != nil {
		t.Fatal(err)
	}
	stage := func(updateID, version string, sequence int64, build func(bundle, wasm []byte, mutate func(map[string]any)) []byte, extra func(map[string]any)) error {
		t.Helper()
		bundle := makeBundleTarGz(t, version, map[string]string{"bin/spacedatanetwork": "binary-" + version})
		wasm := BuildCarrier(bundle)
		raw := build(bundle, wasm, func(doc map[string]any) {
			doc["update_id"], doc["version"], doc["sequence"] = updateID, version, sequence
			if extra != nil {
				extra(doc)
			}
		})
		roots, err := LoadTrustRoots(paths)
		if err != nil {
			t.Fatal(err)
		}
		_, err = Stage(paths, raw, wasm, HostVerifyOptions(roots, 0, time.Now()), nil)
		return err
	}
	ed := func(cosign *mldsaTestKey) func(bundle, wasm []byte, mutate func(map[string]any)) []byte {
		return func(bundle, wasm []byte, mutate func(map[string]any)) []byte {
			return bridgeManifest(t, legacy, bundle, wasm, mutate, cosign, nil)
		}
	}
	pure := func(bundle, wasm []byte, mutate func(map[string]any)) []byte {
		signer := &testSigner{keyID: nextID, publicKey: next.pub, privateKey: next.seed}
		return signer.signedManifest(t, mutate, bundle, wasm)
	}
	rotate := func(doc map[string]any) { doc["trust_roots"] = map[string]any{nextID: nextSPKI} }

	requireClassicalRefused(t, "legacy node: ordinary Ed25519 release (the ratchet negative control)", stage("plain", "3.0.0", 100, ed(nil), nil))
	if err := stage("rotate", "3.0.1", 101, ed(&next), rotate); err != nil {
		t.Fatalf("stage the Hop 2 rotation on legacy roots: %v", err)
	}
	if _, err := Apply(paths, ApplyOptions{UpdateID: "rotate"}); err != nil {
		t.Fatalf("apply the Hop 2 rotation: %v", err)
	}
	installed, err := LoadTrustRoots(paths)
	if err != nil {
		t.Fatal(err)
	}
	if len(installed) != 1 || installed[nextID] != nextSPKI || installed.LegacyEd25519Only() {
		t.Fatalf("installed roots = %v, want only the ML-DSA-65 root %s", installed, nextID)
	}
	if entries, _ := filepath.Glob(paths.Trust + ".tmp"); len(entries) != 0 {
		t.Fatalf("root install left a temporary file: %v", entries)
	}

	requireClassicalRefused(t, "PQ-rooted node: Ed25519 release", stage("after-plain", "3.0.2", 102, ed(nil), nil))
	requireClassicalRefused(t, "PQ-rooted node: Ed25519 rotation with ML-DSA trust_roots + pq_signature", stage("after-rotate", "3.0.3", 103, ed(&next), rotate))
	if err := stage("pure", "3.0.4", 104, pure, nil); err != nil {
		t.Fatalf("stage a pure ML-DSA-65 release on the new root: %v", err)
	}
	if _, err := Apply(paths, ApplyOptions{UpdateID: "pure"}); err != nil {
		t.Fatalf("apply a pure ML-DSA-65 release on the new root: %v", err)
	}
}

func TestRatchetLegacyNodeTakesAnEd25519SignalOnlyFromItsRoot(t *testing.T) {
	legacy := newLegacyTestKey(t)
	stranger := newLegacyTestKey(t)
	for _, algorithm := range []string{LegacyBridgeAlgorithm, ""} {
		signal, err := ParseSignal(legacySignal(t, legacy, algorithm))
		if err != nil {
			t.Fatal(err)
		}
		if err := signal.Verify(hostOpts(legacy.roots(t))); err != nil {
			t.Fatalf("legacy root's Ed25519 signal (algorithm %q) on legacy roots: %v", algorithm, err)
		}
		if err := signal.Verify(hostOpts(stranger.roots(t))); err == nil {
			t.Fatal("a signal from a key that is not a root verified")
		}
	}
	tampered, err := ParseSignal(legacySignal(t, legacy, LegacyBridgeAlgorithm))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	_ = json.Unmarshal(tampered.Raw(), &doc)
	doc["sequence"] = 101
	raw, _ := json.Marshal(doc)
	if signal, err := ParseSignal(raw); err != nil || signal.Verify(hostOpts(legacy.roots(t))) == nil {
		t.Fatal("a tampered Ed25519 signal verified on legacy roots")
	}
}

func TestRatchetPureMLDSAManifestCarriesNoCoSignatureFields(t *testing.T) {
	signer := newTestSigner(t)
	bundle, wasm := bridgeFixture(t)
	raw := signer.signedManifest(t, func(doc map[string]any) {
		doc["signing"].(map[string]any)["pq_key_id"] = "abc"
	}, bundle, wasm)
	if err := verifyBridge(raw, signer.roots(t), bundle); err == nil || !strings.Contains(err.Error(), "pq_*") {
		t.Fatalf("ML-DSA manifest carrying pq_key_id: %v, want refused", err)
	}
	raw = signer.signedManifest(t, nil, bundle, wasm)
	var doc map[string]any
	_ = json.Unmarshal(raw, &doc)
	doc["signing"].(map[string]any)["pq_signature"] = "AAAA"
	withPQ, _ := json.Marshal(doc)
	if err := verifyBridge(withPQ, signer.roots(t), bundle); err == nil {
		t.Fatal("a pq_signature added to a pure ML-DSA manifest after signing was accepted")
	}
}

func TestCanonicalBytesOmitPQSignatureOnManifestsOnly(t *testing.T) {
	raw := []byte(`{"signing":{"signature":"s","pq_signature":"p","pq_key_id":"k"},"schema":"x"}`)
	manifest, err := CanonicalManifestBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	if string(manifest) != `{"schema":"x","signing":{"pq_key_id":"k"}}` {
		t.Fatalf("manifest canonical = %s", manifest)
	}
	signal, err := CanonicalSignedDocument(raw)
	if err != nil {
		t.Fatal(err)
	}
	if string(signal) != `{"schema":"x","signing":{"pq_key_id":"k","pq_signature":"p"}}` {
		t.Fatalf("signal canonical = %s", signal)
	}
}

func TestVerifyLegacyBridgeSignalSelf(t *testing.T) {
	legacy := newLegacyTestKey(t)
	signal, err := ParseSignal(legacySignal(t, legacy, LegacyBridgeAlgorithm))
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyLegacyBridgeSignalSelf(signal); err != nil {
		t.Fatalf("self-consistent bridge signal: %v", err)
	}
	other := newLegacyTestKey(t)
	var doc map[string]any
	_ = json.Unmarshal(signal.Raw(), &doc)
	doc["signing"].(map[string]any)["public_key"] = other.spki(t)
	raw, _ := json.Marshal(doc)
	swapped, err := ParseSignal(raw)
	if err != nil {
		t.Fatal(err)
	}
	if VerifyLegacyBridgeSignalSelf(swapped) == nil {
		t.Fatal("a bridge signal naming another key verified")
	}
}

func TestVerifyLegacyHop1Manifest(t *testing.T) {
	legacy := newLegacyTestKey(t)
	next := newMLDSATestKey(t)
	nextID, nextSPKI := pqRoot(t, next)
	bundle, wasm := bridgeFixture(t)
	if err := VerifyLegacyHop1Manifest(bridgeManifest(t, legacy, bundle, wasm, nil, nil, nil), legacy.roots(t)); err != nil {
		t.Fatalf("Hop 1 manifest: %v", err)
	}
	if VerifyLegacyHop1Manifest(bridgeManifest(t, legacy, bundle, wasm, func(doc map[string]any) {
		doc["trust_roots"] = map[string]any{nextID: nextSPKI}
	}, &next, nil), legacy.roots(t)) == nil {
		t.Fatal("a rotation passed as Hop 1")
	}
	// The v1.1.x canonical form (signing.signature omitted, nothing else) is
	// what a Hop 1 signature covers.
	raw := bridgeManifest(t, legacy, bundle, wasm, nil, nil, nil)
	var doc map[string]any
	_ = json.Unmarshal(raw, &doc)
	sig, _ := base64.StdEncoding.DecodeString(doc["signing"].(map[string]any)["signature"].(string))
	delete(doc["signing"].(map[string]any), "signature")
	canonical := sortedJSON(t, doc)
	sum := sha256.Sum256(canonical)
	statement, _ := sigdomain.Statement(sigdomain.DomainUpdateManifestV1, sum[:])
	if !ed25519.Verify(legacy.pub, statement, sig) {
		t.Fatal("Hop 1 signature does not cover the v1.1.x canonical bytes")
	}
}
