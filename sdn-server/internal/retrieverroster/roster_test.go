package retrieverroster

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestRuntimeIDs(t *testing.T) {
	const module = "com.digitalarsenal.data-source.ephemeris-source-host"
	if got := RuntimeIDs(module, nil); !reflect.DeepEqual(got, []string{module}) {
		t.Fatalf("no instances: %v", got)
	}
	got := RuntimeIDs(module, []string{"spacex-starlink", "iss"})
	want := []string{module + "@spacex-starlink", module + "@iss"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("instances: got %v want %v", got, want)
	}
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	store := filepath.Join(dir, "data")
	if err := os.Mkdir(store, 0o700); err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"module":"com.digitalarsenal.data-source.ephemeris-source-host","pull_interval":"60s","instances":["planet","iss"]}`)
	if err := os.WriteFile(filepath.Join(dir, "retriever-roster.json"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SDN_RETRIEVER_ROSTER", "")
	roster, err := Load(store)
	if err != nil {
		t.Fatal(err)
	}
	if roster.Module != "com.digitalarsenal.data-source.ephemeris-source-host" || roster.PullInterval != "60s" {
		t.Fatalf("roster = %+v", roster)
	}
	if !reflect.DeepEqual(roster.Instances, []string{"planet", "iss"}) {
		t.Fatalf("instances = %v", roster.Instances)
	}
	missing, err := Load(filepath.Join(t.TempDir(), "absent"))
	if err != nil || len(missing.Instances) != 0 {
		t.Fatalf("missing roster = %+v %v", missing, err)
	}
}

func TestLoadRejectsABadInstance(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "retriever-roster.json")
	if err := os.WriteFile(path, []byte(`{"module":"m","instances":["Not A Source"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SDN_RETRIEVER_ROSTER", path)
	if _, err := Load(""); err == nil {
		t.Fatal("invalid instance was accepted")
	}
}
