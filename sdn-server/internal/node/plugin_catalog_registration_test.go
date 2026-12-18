package node

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spacedatanetwork/sdn-server/internal/config"
	"github.com/spacedatanetwork/sdn-server/internal/license"
	"github.com/spacedatanetwork/sdn-server/internal/modulert"
	"github.com/spacedatanetwork/sdn-server/internal/testsupport"
	"github.com/spacedatanetwork/sdn-server/plugins"
)

// These tests pin the fix for the regression introduced by b2343a0e
// ("feat: route licensing bootstrap through wasm runtime"): that commit
// removed the only call to n.registerCatalogPlugins, so a node staged with
// on-disk plugin-catalog modules parsed the catalog (loadPluginRegistry) but
// never registered anything from it with the plugin manager — meaning the
// module scheduler (Manager.StartAll -> scheduleCronMethods) never saw them
// and their manifest `timers` blocks never ran.
//
// The fixture is the neutral licensing runtime module. It is staged as a PLAIN
// (plain_path) catalog bundle so DecryptBundle returns the bytes as-is and a
// nil/empty recipient key must work. Both tests skip when the artifact is not
// present in the checkout (public CI), which is the coverage limit.

// catalogModuleSensitiveCaps is the sensitive-capability set declared by the
// neutral fixture. NewModule fails closed unless each capability is approved.
var catalogModuleSensitiveCaps = []string{"ipfs", "protocol_dial", "wallet_sign"}

// stagePlainCatalogModule copies a generic runtime module into a fresh plugin
// root as a single plain_path catalog entry and returns the storage path (the
// node's config.Storage.Path), the catalog entry ID, and the module content
// hash used for capability approvals.
func stagePlainCatalogModule(t *testing.T) (storagePath, catalogID, moduleHash string) {
	t.Helper()

	wasmPath := testsupport.SkipIfNoLicensingModuleWasm(t)
	wasmBytes, err := os.ReadFile(wasmPath)
	if err != nil {
		t.Fatalf("ReadFile(%q) failed: %v", wasmPath, err)
	}

	storagePath = filepath.Join(t.TempDir(), "data", "dev")
	pluginRoot := license.DefaultPluginRoot(storagePath)
	if err := os.MkdirAll(pluginRoot, 0o700); err != nil {
		t.Fatalf("MkdirAll(pluginRoot) failed: %v", err)
	}

	const bundleName = "catalog-source.wasm"
	if err := os.WriteFile(filepath.Join(pluginRoot, bundleName), wasmBytes, 0o600); err != nil {
		t.Fatalf("WriteFile(plain bundle) failed: %v", err)
	}

	catalogID = "org.example.catalog-module"
	catalog := license.PluginCatalogFile{
		Plugins: []license.PluginCatalogEntry{
			{
				ID:            catalogID,
				Version:       "local-dev",
				RequiredScope: "orbpro:base",
				PlainPath:     bundleName,
				ContentType:   "application/wasm",
			},
		},
	}
	rawCatalog, err := json.Marshal(catalog)
	if err != nil {
		t.Fatalf("json.Marshal(catalog) failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pluginRoot, "catalog.json"), rawCatalog, 0o600); err != nil {
		t.Fatalf("WriteFile(catalog) failed: %v", err)
	}

	return storagePath, catalogID, modulert.ContentHashHex(modulert.StripPublicationTrailer(wasmBytes))
}

func newCatalogTestNode(t *testing.T, storagePath string, policy *modulert.CapabilityPolicyStore) *Node {
	t.Helper()
	return &Node{
		config: &config.Config{
			Storage: config.StorageConfig{Path: storagePath},
		},
		plugins:          plugins.New(),
		capabilityPolicy: policy,
	}
}

// TestRegisterCatalogPluginsRegistersPlainModuleWithPluginManager is the
// regression guard: a plain catalog entry whose sensitive capabilities are
// operator-approved must be registered with the plugin manager. A nil
// recipient key must work for the plain bundle.
func TestRegisterCatalogPluginsRegistersPlainModuleWithPluginManager(t *testing.T) {
	storagePath, catalogID, moduleHash := stagePlainCatalogModule(t)

	policy, err := modulert.NewCapabilityPolicyStore("")
	if err != nil {
		t.Fatalf("NewCapabilityPolicyStore failed: %v", err)
	}
	for _, capability := range catalogModuleSensitiveCaps {
		if _, err := policy.Approve(modulert.CapabilityApproval{
			ModuleHash: moduleHash,
			Capability: capability,
			PluginID:   catalogID,
			ApprovedBy: "test",
		}); err != nil {
			t.Fatalf("Approve(%s) failed: %v", capability, err)
		}
	}

	n := newCatalogTestNode(t, storagePath, policy)

	reg, err := n.loadPluginRegistry()
	if err != nil {
		t.Fatalf("loadPluginRegistry failed: %v", err)
	}
	if reg == nil {
		t.Fatal("expected a non-nil plugin registry")
	}
	n.pluginRegistry = reg

	// The plain_path path: DecryptBundle returns the bytes as-is.
	if err := n.registerCatalogPlugins(reg, plugins.RuntimeContext{}); err != nil {
		t.Fatalf("registerCatalogPlugins returned an unexpected error: %v", err)
	}

	entries := n.plugins.Manifest()
	if len(entries) != 1 {
		t.Fatalf("expected exactly 1 plugin registered with the manager, got %d: %+v", len(entries), entries)
	}

	// The catalog entry's runtime status must reflect successful registration.
	if status, _, ok := reg.RuntimeStatus(catalogID); !ok || status != "stopped" {
		t.Fatalf("expected registry runtime status %q for %q, got %q (ok=%v)", "stopped", catalogID, status, ok)
	}

	if entries[0].ID == "" {
		t.Fatal("registered module has an empty runtime id")
	}
}

// TestRegisterCatalogPluginsLeavesBrowserOnlyEntriesToBrowsers: the license
// catalog also delivers what only browsers run. Before stack #2808 the node
// loaded them at every start: shader bundles failed ("magic header not
// detected"), browser modules failed on their browser imports or were
// poisoned by the call for a manifest they lack. Now they are not loaded:
// no error, runtime status "stopped" with the reason.
func TestRegisterCatalogPluginsLeavesBrowserOnlyEntriesToBrowsers(t *testing.T) {
	// A browser module: imports env.webgl_draw, exports render, no manifest.
	browserModule := []byte{
		0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
		0x01, 0x04, 0x01, 0x60, 0x00, 0x00, // one type: () -> ()
		0x02, 0x12, 0x01, 0x03, 'e', 'n', 'v', 0x0a, 'w', 'e', 'b', 'g', 'l', '_', 'd', 'r', 'a', 'w', 0x00, 0x00,
		0x03, 0x02, 0x01, 0x00, // one function of type 0
		0x07, 0x0a, 0x01, 0x06, 'r', 'e', 'n', 'd', 'e', 'r', 0x00, 0x01, // export render = function 1
		0x0a, 0x06, 0x01, 0x04, 0x00, 0x10, 0x00, 0x0b, // render calls webgl_draw
	}
	want := map[string]string{
		"org.example.shader-bundle":  "browser-only: not a WASM module",
		"org.example.browser-module": "browser-only: exports no plugin manifest",
	}
	bundles := map[string][]byte{
		"org.example.shader-bundle":  []byte("#version 300 es\nprecision highp float;\nvoid main() {}\n"),
		"org.example.browser-module": browserModule,
	}

	storagePath := filepath.Join(t.TempDir(), "data", "dev")
	pluginRoot := license.DefaultPluginRoot(storagePath)
	if err := os.MkdirAll(pluginRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	var catalog license.PluginCatalogFile
	for id, bundle := range bundles {
		if err := os.WriteFile(filepath.Join(pluginRoot, id+".bin"), bundle, 0o600); err != nil {
			t.Fatal(err)
		}
		catalog.Plugins = append(catalog.Plugins, license.PluginCatalogEntry{
			ID: id, Version: "local-dev", RequiredScope: "orbpro:base", PlainPath: id + ".bin", ContentType: "application/octet-stream",
		})
	}
	rawCatalog, err := json.Marshal(catalog)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginRoot, "catalog.json"), rawCatalog, 0o600); err != nil {
		t.Fatal(err)
	}

	policy, err := modulert.NewCapabilityPolicyStore("")
	if err != nil {
		t.Fatal(err)
	}
	n := newCatalogTestNode(t, storagePath, policy)
	reg, err := n.loadPluginRegistry()
	if err != nil || reg == nil {
		t.Fatalf("loadPluginRegistry = %v, %v", reg, err)
	}
	n.pluginRegistry = reg

	if err := n.registerCatalogPlugins(reg, plugins.RuntimeContext{}); err != nil {
		t.Fatalf("browser-only entries were reported as load errors: %v", err)
	}
	if entries := n.plugins.Manifest(); len(entries) != 0 {
		t.Fatalf("browser-only entries were registered as plugins: %+v", entries)
	}
	for id, message := range want {
		status, got, ok := reg.RuntimeStatus(id)
		if !ok || status != "stopped" || !strings.HasPrefix(got, message) {
			t.Errorf("%s: runtime status %q %q (ok=%v), want %q starting %q", id, status, got, ok, "stopped", message)
		}
	}
}

// TestRegisterCatalogPluginsSkipsCapabilityDeniedModuleWithoutBlockingBoot
// proves the fail-closed capability gate is honored per-module and stays
// non-fatal to boot: with no operator approval the module is denied by
// NewModule, is NOT registered, is marked "error" in the registry, and the
// node's subsequent StartAll (the very next boot step) still proceeds.
func TestRegisterCatalogPluginsSkipsCapabilityDeniedModuleWithoutBlockingBoot(t *testing.T) {
	storagePath, catalogID, _ := stagePlainCatalogModule(t)

	// Empty policy: every sensitive capability the module declares is denied.
	policy, err := modulert.NewCapabilityPolicyStore("")
	if err != nil {
		t.Fatalf("NewCapabilityPolicyStore failed: %v", err)
	}

	n := newCatalogTestNode(t, storagePath, policy)

	reg, err := n.loadPluginRegistry()
	if err != nil {
		t.Fatalf("loadPluginRegistry failed: %v", err)
	}
	if reg == nil {
		t.Fatal("expected a non-nil plugin registry")
	}
	n.pluginRegistry = reg

	// registerCatalogPlugins surfaces the per-module denial as a joined error
	// (which the node init call site logs and continues past — non-fatal).
	err = n.registerCatalogPlugins(reg, plugins.RuntimeContext{})
	if err == nil {
		t.Fatal("expected a non-nil joined error for the capability-denied module")
	}
	if !strings.Contains(err.Error(), "capabilit") {
		t.Fatalf("expected the error to describe a capability denial, got: %v", err)
	}

	// The denied module must NOT be registered with the plugin manager.
	if entries := n.plugins.Manifest(); len(entries) != 0 {
		t.Fatalf("expected no plugins registered after a capability denial, got %d: %+v", len(entries), entries)
	}

	// The registry runtime status for the denied module must be "error".
	if status, _, ok := reg.RuntimeStatus(catalogID); !ok || status != "error" {
		t.Fatalf("expected registry runtime status %q for denied %q, got %q (ok=%v)", "error", catalogID, status, ok)
	}

	// Boot must proceed: the next init step (Manager.StartAll) runs cleanly
	// with the denied module simply absent from the manager.
	if err := n.plugins.StartAll(context.Background(), plugins.RuntimeContext{}); err != nil {
		t.Fatalf("StartAll after a capability denial should proceed cleanly, got: %v", err)
	}
}
