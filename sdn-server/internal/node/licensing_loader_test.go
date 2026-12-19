package node

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/spacedatanetwork/sdn-server/internal/license"
	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
)

// writeTestPluginRegistryWithGrantPolicy writes the same fixture with an
// operator grant-policy.json beside the catalog. A nil policy writes no file,
// which is the fail-closed built-in default (allowlist over an empty list) and
// therefore publishes NOTHING to the key server (23680234). Tests that need the
// key server to actually answer a challenge for a module must pass a policy;
// tests about the admit point itself want the nil case.
func writeTestPluginRegistryWithGrantPolicy(
	t *testing.T,
	grantPolicy *license.GrantPolicyConfig,
	entries ...license.PluginCatalogEntry,
) *license.PluginRegistry {
	t.Helper()

	root := t.TempDir()
	for _, entry := range entries {
		if encryptedPath := filepath.Join(root, entry.EncryptedPath); entry.EncryptedPath != "" {
			// A protected publication ($REC trailer carrying an $ENC record): the
			// only artifact the licensing publish path hands to the key server.
			if err := os.WriteFile(encryptedPath, buildRecProtectedContentFixture(t), 0o600); err != nil {
				t.Fatalf("WriteFile(encrypted bundle) failed: %v", err)
			}
		}
		if keyPath := filepath.Join(root, entry.KeyPath); entry.KeyPath != "" {
			// The 96-byte X25519+ML-KEM-768 content seed ("x25519-ml-kem-768").
			key := make([]byte, pqcrypto.HybridSeedSize)
			if _, err := rand.Read(key); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(keyPath, []byte(base64.RawStdEncoding.EncodeToString(key)), 0o600); err != nil {
				t.Fatalf("WriteFile(bundle key) failed: %v", err)
			}
		}
	}

	catalog := license.PluginCatalogFile{Plugins: entries}
	rawCatalog, err := json.Marshal(catalog)
	if err != nil {
		t.Fatalf("json.Marshal(catalog) failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "catalog.json"), rawCatalog, 0o600); err != nil {
		t.Fatalf("WriteFile(catalog) failed: %v", err)
	}

	if grantPolicy != nil {
		rawPolicy, err := json.Marshal(grantPolicy)
		if err != nil {
			t.Fatalf("json.Marshal(grant policy) failed: %v", err)
		}
		if err := os.WriteFile(filepath.Join(root, license.GrantPolicyFileName), rawPolicy, 0o600); err != nil {
			t.Fatalf("WriteFile(grant policy) failed: %v", err)
		}
	}

	reg, err := license.LoadPluginRegistry(root)
	if err != nil {
		t.Fatalf("LoadPluginRegistry failed: %v", err)
	}
	return reg
}
