package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/spacedatanetwork/sdn-server/internal/api"
	"github.com/spacedatanetwork/sdn-server/internal/ops"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
)

// TestDiskHealthAndPublishFloorRealDaemon verifies stack #3252 end-to-end
// against a real isolated daemon whose store lives on a bounded 256 MiB sparse
// filesystem:
//   - /api/v1/health reports free disk bytes, total bytes, free percent, and
//     Kubo repository size;
//   - dropping free disk below 15% (above the publish floor) degrades /health
//     with a disk_low warning while still admitting publishes and reads;
//   - dropping free disk below publishing.min_free_disk_bytes escalates
//     disk_low to error, marks storage.publish_blocked=true, and refuses new
//     single-record publishes, batch publishes, and dataset publications with
//     507 Insufficient Storage while reads (/api/v1/data/scan, /health, /ready)
//     continue to return 200;
//   - freeing disk clears disk_low back to status=ok and admits publishes again.
func TestDiskHealthAndPublishFloorRealDaemon(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("sparse filesystem mount E2E uses hdiutil on darwin")
	}

	const floorBytes int64 = 16 << 20 // 16 MiB (~6.25% of 256 MiB image, below 15% warn)
	const schema = "OMM.fbs"
	const provider = "publication-e2e"
	const source = "disk-floor"

	exe := publicationBinary(t)
	d := newPublicationDaemon(t, exe, "disk-health-floor", "", "", "keep-all")

	image := filepath.Join(publicationTemp(t, "disk-health-image"), "store.sparseimage")
	mount := filepath.Join(publicationTemp(t, "disk-health-mount"), "vol")
	if err := os.MkdirAll(mount, 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("hdiutil", "create", "-size", "256m", "-type", "SPARSE", "-fs", "HFS+", "-volname", "sdndiskhealth", image).CombinedOutput(); err != nil {
		t.Fatalf("hdiutil create: %v %s", err, out)
	}
	if out, err := exec.Command("hdiutil", "attach", "-nobrowse", "-noautoopen", "-mountpoint", mount, image).CombinedOutput(); err != nil {
		t.Fatalf("hdiutil attach: %v %s", err, out)
	}
	t.Cleanup(func() {
		d.stop(t)
		if out, err := exec.Command("hdiutil", "detach", mount).CombinedOutput(); err != nil {
			t.Errorf("hdiutil detach %s: %v %s", mount, err, out)
		}
	})

	storeOnImage := filepath.Join(mount, "store")
	if err := os.MkdirAll(storeOnImage, 0o700); err != nil {
		t.Fatal(err)
	}
	rawCfg, err := os.ReadFile(d.cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfgText := strings.ReplaceAll(string(rawCfg), d.store, storeOnImage)
	cfgText = strings.Replace(cfgText, "publishing:\n  enabled: true\n", fmt.Sprintf("publishing:\n  enabled: true\n  min_free_disk_bytes: %d\n", floorBytes), 1)
	if err := os.WriteFile(d.cfg, []byte(cfgText), 0o600); err != nil {
		t.Fatal(err)
	}
	d.store = storeOnImage
	d.start(t)

	getHealth := func() daemonHealthBody {
		t.Helper()
		raw := d.request(t, "GET", "/api/v1/health", "", nil, http.StatusOK)
		var body daemonHealthBody
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("decode /api/v1/health: %v (%s)", err, raw)
		}
		if body.Storage == nil {
			t.Fatalf("/api/v1/health missing storage block: %s", raw)
		}
		return body
	}
	getAlerts := func() []ops.Alert {
		t.Helper()
		raw := d.request(t, "GET", "/api/v1/status/alerts", "", nil, http.StatusOK)
		var body struct {
			Alerts []ops.Alert `json:"alerts"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("decode /api/v1/status/alerts: %v (%s)", err, raw)
		}
		return body.Alerts
	}
	findDiskAlert := func(alerts []ops.Alert) *ops.Alert {
		for i := range alerts {
			if alerts[i].Kind == ops.KindDiskLow {
				return &alerts[i]
			}
		}
		return nil
	}
	makeOMM := func(norad uint32, label string) []byte {
		return sds.NewOMMBuilder().
			WithNoradCatID(norad).
			WithObjectName(label).
			WithEpoch("2026-01-01T00:00:00Z").
			WithEpochTimestamp(1767225600).
			WithMeanMotion(15.5).
			Build()
	}
	writeFiller := func(name string, targetFreeBytes int64) string {
		t.Helper()
		free, err := storage.FreeDiskBytes(mount)
		if err != nil {
			t.Fatal(err)
		}
		toWrite := int64(free) - targetFreeBytes
		if toWrite <= 0 {
			t.Fatalf("volume already has %d bytes free, want > %d", free, targetFreeBytes)
		}
		path := filepath.Join(mount, name)
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		chunk := bytes.Repeat([]byte{0x42}, 4<<20)
		for left := toWrite; left > 0; left -= int64(len(chunk)) {
			n := int64(len(chunk))
			if left < n {
				n = left
			}
			if _, err := f.Write(chunk[:n]); err != nil {
				f.Close()
				t.Fatal(err)
			}
		}
		if err := f.Sync(); err != nil {
			f.Close()
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		return path
	}

	// 1. Healthy state: free disk > 15%, Kubo repo size reported, publishes & reads succeed.
	h1 := getHealth()
	if h1.Status != ops.StatusOK || h1.Alerts.Error != 0 || h1.Alerts.Warning != 0 {
		t.Fatalf("healthy /api/v1/health = %+v, want ok with 0 alerts", h1)
	}
	if h1.Storage.FreeDiskBytes == 0 || h1.Storage.TotalDiskBytes == 0 || h1.Storage.FreeDiskPercent <= api.DefaultDiskWarnFreePercent {
		t.Fatalf("healthy storage = %+v, want free_disk_percent > 15", h1.Storage)
	}
	if h1.Storage.PublishBlocked || h1.Storage.PublishMinFreeDiskBytes != uint64(floorBytes) {
		t.Fatalf("healthy storage floor = %+v, want publish_blocked=false floor=%d", h1.Storage, floorBytes)
	}
	if h1.Storage.KuboRepoBytes == nil || *h1.Storage.KuboRepoBytes == 0 {
		t.Fatalf("healthy storage missing non-zero kubo_repo_bytes: %+v", h1.Storage)
	}

	var batchBuf bytes.Buffer
	for i := 0; i < 5; i++ {
		batchBuf.Write(makeOMM(uint32(910000+i), fmt.Sprintf("HEALTHY-B-%02d", i)))
	}
	q := url.Values{"provider_id": {provider}, "source_name": {source}, "batch_id": {"b1"}}
	d.request(t, "POST", "/api/v1/data/publish/batch/"+schema+"?"+q.Encode(), publicationStreamType, batchBuf.Bytes(), http.StatusCreated)
	d.request(t, "POST", "/api/v1/data/publish/"+schema+"?"+q.Encode(), "application/octet-stream", makeOMM(910010, "HEALTHY-SINGLE"), http.StatusCreated)
	pubBody, _ := json.Marshal(map[string]any{"schema": schema, "providerId": provider, "sourceName": source, "batchId": "b1", "fullCatalog": true})
	d.request(t, "POST", "/api/v1/admin/dataset-updates/publish", "application/json", pubBody, http.StatusAccepted)
	if got := d.scan(t, schema, source); len(got) != 6 {
		t.Fatalf("healthy scan count=%d, want 6", len(got))
	}

	// 2. Below 15% free (~26 MiB free of 256 MiB ≈ 10%), still above 16 MiB floor:
	//    /health returns 200 degraded with disk_low warning; publishes still admitted.
	warnFiller := writeFiller(".disk-filler-warn", 26<<20)
	h2 := getHealth()
	if h2.Status != ops.StatusDegraded || h2.Alerts.Warning < 1 || h2.Alerts.Error != 0 {
		t.Fatalf("warning /api/v1/health = %+v, want degraded with warning>=1 error=0", h2)
	}
	if h2.Storage.FreeDiskPercent >= api.DefaultDiskWarnFreePercent || h2.Storage.PublishBlocked {
		t.Fatalf("warning storage = %+v, want free_disk_percent<15 and publish_blocked=false", h2.Storage)
	}
	if alert := findDiskAlert(getAlerts()); alert == nil || alert.Severity != ops.SeverityWarning {
		t.Fatalf("expected disk_low warning alert, got %+v", alert)
	}
	d.request(t, "POST", "/api/v1/data/publish/"+schema+"?"+q.Encode(), "application/octet-stream", makeOMM(910011, "WARN-ALLOWED"), http.StatusCreated)
	if got := d.scan(t, schema, source); len(got) != 7 {
		t.Fatalf("warning-band scan count=%d, want 7", len(got))
	}

	// 3. Below 16 MiB floor (~8 MiB free): /health returns 200 degraded with
	//    disk_low error and publish_blocked=true; ALL new publishes are refused
	//    with 507 Insufficient Storage, while reads stay 200.
	floorFiller := writeFiller(".disk-filler-floor", 8<<20)
	h3 := getHealth()
	if h3.Status != ops.StatusDegraded || h3.Alerts.Error < 1 {
		t.Fatalf("floor /api/v1/health = %+v, want degraded with error>=1", h3)
	}
	if !h3.Storage.PublishBlocked || h3.Storage.FreeDiskBytes >= uint64(floorBytes) {
		t.Fatalf("floor storage = %+v, want publish_blocked=true and free_disk_bytes<%d", h3.Storage, floorBytes)
	}
	if alert := findDiskAlert(getAlerts()); alert == nil || alert.Severity != ops.SeverityError {
		t.Fatalf("expected disk_low error alert, got %+v", alert)
	}

	// All publish lanes must refuse with 507 Insufficient Storage.
	d.request(t, "POST", "/api/v1/data/publish/"+schema+"?"+q.Encode(), "application/octet-stream", makeOMM(910099, "BLOCKED-SINGLE"), http.StatusInsufficientStorage)
	d.request(t, "POST", "/api/v1/data/publish/batch/"+schema+"?"+q.Encode(), publicationStreamType, makeOMM(910098, "BLOCKED-BATCH"), http.StatusInsufficientStorage)
	d.request(t, "POST", "/api/v1/admin/dataset-updates/publish", "application/json", pubBody, http.StatusInsufficientStorage)

	// Reads must remain completely unaffected.
	if got := d.scan(t, schema, source); len(got) != 7 {
		t.Fatalf("reads under low-disk floor returned %d records, want 7 (blocked writes must not land)", len(got))
	}
	d.request(t, "GET", "/ready", "", nil, http.StatusOK)

	// 4. Free disk recovery: remove fillers -> health returns ok, alerts clear,
	//    publishes succeed again.
	if err := os.Remove(floorFiller); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(warnFiller); err != nil {
		t.Fatal(err)
	}
	h4 := getHealth()
	if h4.Status != ops.StatusOK || h4.Alerts.Error != 0 || h4.Alerts.Warning != 0 || h4.Storage.PublishBlocked {
		t.Fatalf("recovered /api/v1/health = %+v, want ok with 0 alerts and publish_blocked=false", h4)
	}
	if alert := findDiskAlert(getAlerts()); alert != nil {
		t.Fatalf("disk_low alert did not clear after recovery: %+v", alert)
	}
	d.request(t, "POST", "/api/v1/data/publish/"+schema+"?"+q.Encode(), "application/octet-stream", makeOMM(910012, "RECOVERED-OK"), http.StatusCreated)
	if got := d.scan(t, schema, source); len(got) != 8 {
		t.Fatalf("recovered scan count=%d, want 8", len(got))
	}
}
