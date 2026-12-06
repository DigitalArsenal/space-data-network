package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestStorageLimitKeepsJSONConfigJSON (stack #1707): on a node whose config
// file is JSON, PUT /api/v1/storage with a new max_size leaves config.json
// valid JSON, with storage.max_size the new string and every other key as it
// was, and the node reads the saved limit back at its next start.
func TestStorageLimitKeepsJSONConfigJSON(t *testing.T) {
	exe := publicationBinary(t)
	d := newPublicationDaemon(t, exe, "storage-json-config", "", "", "keep-all")
	raw, err := os.ReadFile(d.cfg)
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	asJSON, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	d.cfg = filepath.Join(d.root, "config.json")
	if err := os.WriteFile(d.cfg, append(asJSON, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	var want map[string]any
	if err := json.Unmarshal(asJSON, &want); err != nil {
		t.Fatal(err)
	}
	want["storage"].(map[string]any)["max_size"] = "2GiB"

	d.start(t)
	var put struct {
		MaxSize  string `json:"max_size"`
		MaxBytes int64  `json:"max_bytes"`
	}
	body := d.request(t, "PUT", "/api/v1/storage", "application/json", []byte(`{"max_size":"2GiB"}`), http.StatusOK)
	if err := json.Unmarshal(body, &put); err != nil || put.MaxSize != "2GiB" || put.MaxBytes != 2<<30 {
		t.Fatalf("PUT /api/v1/storage answered %s (err %v)", body, err)
	}
	d.stop(t)

	saved, err := os.ReadFile(d.cfg)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(saved, &got); err != nil {
		t.Fatalf("config.json is not valid JSON after the storage edit: %v\n%s", err, saved)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("config.json after the edit is not the old file with storage.max_size 2GiB:\n%s", saved)
	}

	d.start(t)
	var state struct {
		MaxSize  string `json:"max_size"`
		MaxBytes int64  `json:"max_bytes"`
	}
	body = d.request(t, "GET", "/api/v1/storage", "", nil, http.StatusOK)
	if err := json.Unmarshal(body, &state); err != nil || state.MaxSize != "2GiB" || state.MaxBytes != 2<<30 {
		t.Fatalf("after a restart GET /api/v1/storage answered %s (err %v), want max_size 2GiB", body, err)
	}
	t.Logf("config.json after the edit (storage):\n%v", got["storage"])
}
