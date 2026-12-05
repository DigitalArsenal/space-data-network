package license

import (
	"encoding/json"
	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
	"os"
	"path/filepath"
	"testing"
)

func TestAddEncryptedPluginReplacesCatalogEntry(t *testing.T) {
	root := t.TempDir()
	reg, err := LoadPluginRegistry(root)
	if err != nil {
		t.Fatalf("LoadPluginRegistry failed: %v", err)
	}

	first, err := reg.AddEncryptedPlugin(EncryptedPluginUpload{
		ID:                 "orbpro-core",
		Version:            "1.0.0",
		RequiredScope:      "orbpro:premium",
		EncryptedBundle:    []byte{0x01, 0x02, 0x03},
		KeyMaterial:        []byte("000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f202122232425262728292a2b2c2d2e2f303132333435363738393a3b3c3d3e3f404142434445464748494a4b4c4d4e4f505152535455565758595a5b5c5d5e5f"),
		ContentType:        "application/wasm",
		CacheControl:       "public, max-age=60",
		MaxGrantTimeoutMs:  120000,
		SignatureHex:       "first-signature",
		SignerPubKeyHex:    "first-signer",
		UploadedAtOverride: "2026-04-28T12:00:00Z",
	})
	if err != nil {
		t.Fatalf("AddEncryptedPlugin first failed: %v", err)
	}
	if first.ID != "orbpro-core" || first.Version != "1.0.0" {
		t.Fatalf("first asset = %#v", first)
	}

	second, err := reg.AddEncryptedPlugin(EncryptedPluginUpload{
		ID:                 "orbpro-core",
		Version:            "2.0.0",
		RequiredScope:      "orbpro:premium",
		EncryptedBundle:    []byte{0x04, 0x05, 0x06, 0x07},
		KeyMaterial:        []byte("5f5e5d5c5b5a595857565554535251504f4e4d4c4b4a494847464544434241403f3e3d3c3b3a393837363534333231302f2e2d2c2b2a292827262524232221201f1e1d1c1b1a191817161514131211100f0e0d0c0b0a09080706050403020100"),
		ContentType:        "application/wasm",
		CacheControl:       "public, max-age=60",
		MaxGrantTimeoutMs:  180000,
		SignatureHex:       "second-signature",
		SignerPubKeyHex:    "second-signer",
		UploadedAtOverride: "2026-04-28T12:01:00Z",
	})
	if err != nil {
		t.Fatalf("AddEncryptedPlugin second failed: %v", err)
	}
	if second.Version != "2.0.0" {
		t.Fatalf("second asset version = %q, want 2.0.0", second.Version)
	}
	if second.SizeBytes != 4 {
		t.Fatalf("second asset size = %d, want 4", second.SizeBytes)
	}

	catalogBytes, err := os.ReadFile(filepath.Join(root, "catalog.json"))
	if err != nil {
		t.Fatalf("read catalog failed: %v", err)
	}
	var catalog PluginCatalogFile
	if err := json.Unmarshal(catalogBytes, &catalog); err != nil {
		t.Fatalf("decode catalog failed: %v", err)
	}
	if len(catalog.Plugins) != 1 {
		t.Fatalf("catalog entry count = %d, want 1: %s", len(catalog.Plugins), string(catalogBytes))
	}
	entry := catalog.Plugins[0]
	if entry.ID != "orbpro-core" || entry.Version != "2.0.0" {
		t.Fatalf("catalog entry = %#v", entry)
	}
	if entry.PlainPath != "" {
		t.Fatalf("plain_path = %q, want empty", entry.PlainPath)
	}
	if entry.EncryptedPath == "" || entry.KeyPath == "" {
		t.Fatalf("encrypted_path/key_path must be present: %#v", entry)
	}

	reloaded, err := LoadPluginRegistry(root)
	if err != nil {
		t.Fatalf("reload registry failed: %v", err)
	}
	reloadedAsset, ok := reloaded.Get("orbpro-core")
	if !ok {
		t.Fatal("reloaded asset missing")
	}
	if reloadedAsset.Version != "2.0.0" || reloadedAsset.SizeBytes != 4 {
		t.Fatalf("reloaded asset = %#v", reloadedAsset)
	}
	key, err := reloaded.ReadBundleKey("orbpro-core")
	if err != nil {
		t.Fatalf("ReadBundleKey failed: %v", err)
	}
	if len(key) != pqcrypto.HybridSeedSize || key[0] != 0x5f || key[95] != 0x00 {
		t.Fatalf("decoded key = %x", key)
	}
}
