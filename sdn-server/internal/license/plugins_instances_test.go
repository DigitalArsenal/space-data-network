package license

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestCatalogInstancesRoundTrip(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "module.wasm"), []byte("not-a-real-module"), 0o600); err != nil {
		t.Fatal(err)
	}
	catalog := []byte(`{"plugins":[{"id":"com.digitalarsenal.data-source.ephemeris-source-host","version":"0.2.0","plain_path":"module.wasm","instances":["spacex-starlink","iss"]}]}`)
	if err := os.WriteFile(filepath.Join(root, "catalog.json"), catalog, 0o600); err != nil {
		t.Fatal(err)
	}
	reg, err := LoadPluginRegistry(root)
	if err != nil {
		t.Fatal(err)
	}
	got := reg.Instances("com.digitalarsenal.data-source.ephemeris-source-host")
	want := []string{"spacex-starlink", "iss"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("instances = %v", got)
	}
	reg.mu.Lock()
	err = reg.saveCatalogLocked()
	reg.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	again, err := LoadPluginRegistry(root)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(again.Instances("com.digitalarsenal.data-source.ephemeris-source-host"), want) {
		t.Fatalf("instances after save = %v", again.Instances("com.digitalarsenal.data-source.ephemeris-source-host"))
	}
}

func TestCatalogInstancesRejectsABadName(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "module.wasm"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	catalog := []byte(`{"plugins":[{"id":"com.example.mod","version":"1","plain_path":"module.wasm","instances":["Has Space"]}]}`)
	if err := os.WriteFile(filepath.Join(root, "catalog.json"), catalog, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadPluginRegistry(root); err == nil {
		t.Fatal("bad instance name was accepted")
	}
}
