package update

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/spacedatanetwork/sdn-server/internal/sigdomain"
)

type testSigner struct {
	keyID      string
	publicKey  []byte
	privateKey []byte // ML-DSA-65 seed
}

func newTestSigner(t *testing.T) *testSigner {
	t.Helper()
	k := newMLDSATestKey(t)
	return &testSigner{keyID: "release-test", publicKey: k.pub, privateKey: k.seed}
}

func (s *testSigner) publicKeyBase64SPKI(t *testing.T) string {
	t.Helper()
	return mldsaTestKey{seed: s.privateKey, pub: s.publicKey}.spkiBase64(t)
}

func (s *testSigner) roots(t *testing.T) TrustedRoots {
	return TrustedRoots{s.keyID: s.publicKeyBase64SPKI(t)}
}

func sortedJSON(t *testing.T, doc map[string]any) []byte {
	t.Helper()
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(doc); err != nil {
		t.Fatal(err)
	}
	return bytes.TrimRight(out.Bytes(), "\n")
}

func (s *testSigner) signedManifest(t *testing.T, mutate func(map[string]any), bundleBytes, wasmBytes []byte) []byte {
	t.Helper()
	doc := map[string]any{
		"schema":     ManifestSchema,
		"update_id":  "cli-beta-0001",
		"version":    "9.9.9",
		"sequence":   int64(42),
		"channel":    "beta",
		"created_at": "2026-06-01T00:00:00Z",
		"expires_at": "2030-01-01T00:00:00Z",
		"target": map[string]any{
			"platform": runtime.GOOS,
			"arch":     runtime.GOARCH,
			"kind":     "cli-bundle",
		},
		"bundle": map[string]any{
			"hash":   sha256Hex(bundleBytes),
			"size":   int64(len(bundleBytes)),
			"format": "tar.gz",
		},
		"wasm": map[string]any{
			"hash": sha256Hex(wasmBytes),
		},
		"signing": map[string]any{
			"key_id":           s.keyID,
			"algorithm":        UpdateSignatureAlgorithm,
			"statement_domain": sigdomain.DomainUpdateManifestV1,
		},
	}
	if mutate != nil {
		mutate(doc)
	}
	canonical, err := CanonicalManifestBytes(sortedJSON(t, doc))
	if err != nil {
		t.Fatal(err)
	}
	signature := mldsaTestKey{seed: s.privateKey, pub: s.publicKey}.sign(t, manifestTestStatement(t, canonical))
	doc["signing"].(map[string]any)["signature"] = base64.StdEncoding.EncodeToString(signature)
	return sortedJSON(t, doc)
}

// makeBundleTarGz builds a tar.gz of a new bundle payload wrapped in a
// versioned directory, mirroring deployment/release/build-self-contained-cli.mjs.
func makeBundleTarGz(t *testing.T, version string, files map[string]string) []byte {
	t.Helper()
	wrapper := fmt.Sprintf("spacedatanetwork-%s-%s-%s", version, runtime.GOOS, runtime.GOARCH)

	type artifact struct {
		Path   string `json:"path"`
		SHA256 string `json:"sha256"`
		Size   int    `json:"size"`
	}
	var artifacts []artifact
	for path, contents := range files {
		artifacts = append(artifacts, artifact{Path: path, SHA256: sha256Hex([]byte(contents)), Size: len(contents)})
	}
	manifest := map[string]any{
		"schema":    "org.spacedatanetwork.bundle.v1",
		"version":   version,
		"channel":   "beta",
		"signature": "test-signature",
		"artifacts": artifacts,
	}
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	write := func(name, contents string) {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(contents)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(contents)); err != nil {
			t.Fatal(err)
		}
	}
	for path, contents := range files {
		write(wrapper+"/"+path, contents)
	}
	write(wrapper+"/manifest.json", string(manifestBytes))
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func setupBundleRoot(t *testing.T, signer *testSigner) (Paths, string) {
	t.Helper()
	root := t.TempDir()
	paths := PathsFor(root)
	for _, dir := range []string{"bin", "runtime"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "bin", "spacedatanetwork"), []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "manifest.json"), []byte(`{"schema":"org.spacedatanetwork.bundle.v1","version":"1.0.0","channel":"beta","signature":"x"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(paths.Trust), 0o755); err != nil {
		t.Fatal(err)
	}
	rootsJSON, err := json.Marshal(signer.roots(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.Trust, rootsJSON, 0o644); err != nil {
		t.Fatal(err)
	}
	return paths, root
}
