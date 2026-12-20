package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// TestPublicationSnapshotMaxRecordRatioRealDaemons (stack #3272): a snapshot
// lane with max_record_ratio refuses a doubled batch — both when the already-
// published batch_id doubles in place (as happened on host-02 on 2026-12-19
// after a parser upgrade re-ingested the same CSV under new CIDs into batch
// 104a36d4, growing it from 33,058 to 66,114 records) and when a new batch_id
// exceeds the ceiling — even when keep_series is 1. The lane keeps advertising
// its baseline series, min_record_ratio does not ratchet up to the doubled
// count, a short batch is still refused under the floor, and the next healthy
// batch publishes cleanly.
func TestPublicationSnapshotMaxRecordRatioRealDaemons(t *testing.T) {
	if os.Getenv("SDN_E2E_PUBLICATION") != "1" {
		t.Skip("set SDN_E2E_PUBLICATION=1 for real daemons")
	}
	const (
		source   = "bounded-gp"
		baseline = 100
	)
	exe := publicationBinary(t)
	d := newPublicationDaemon(t, exe, "snapshot-bounds", "", "", "keep-all")
	d.boundedSnapshotLane(t, source, 1, 0.95, 1.5, 80)
	d.start(t)

	// 1. Baseline snapshot publishes cleanly (first series of the lane).
	d.ingestOMM(t, source, "b1", 600_000, baseline)
	pub1 := d.publish(t, "OMM.fbs", source, "b1")
	if pub1.RecordCount != baseline {
		t.Fatalf("baseline publication record count = %d, want %d", pub1.RecordCount, baseline)
	}
	pnm1 := advertisedPNM(t, d)
	kept1 := retentionKeptSeries(t, d, source)
	if len(kept1) != 1 {
		t.Fatalf("kept series after baseline = %v, want 1", kept1)
	}

	// 2. Same-batch doubling (exact 2026-12-19 host-02 failure mode): 100 more
	// distinct records land under the same batch_id "b1" (200 > 1.50 x 100 = 150).
	d.ingestOMM(t, source, "b1", 601_000, baseline)
	status, raw := d.tryPublish(t, "OMM.fbs", source, "b1")
	if status != http.StatusBadRequest || !strings.Contains(string(raw), "over 150") || !strings.Contains(string(raw), "1.50 x 100") || !strings.Contains(string(raw), "REFUSED") {
		t.Fatalf("same-batch doubled b1 (200 > 150): status %d, body %s", status, tailString(string(raw), 5))
	}
	t.Logf("same-batch doubled b1 refused: %.240s", raw)
	if got := advertisedPNM(t, d); got != pnm1 {
		t.Fatalf("channel PNM changed after same-batch refusal: got %q, want %q", got, pnm1)
	}
	if got := retentionKeptSeries(t, d, source); len(got) != 1 || got[0] != kept1[0] {
		t.Fatalf("kept series changed after same-batch refusal: got %v, want %v", got, kept1)
	}

	// Alert reflects snapshot guard refusal with updated bounds wording.
	lane := "OMM.fbs publication-e2e/" + source
	alert := awaitPublicationAlert(t, d, lane, `outside the guard's bounds`, 30*time.Second)
	if !strings.Contains(alert, "max_record_ratio") {
		t.Fatalf("snapshot guard alert does not mention max_record_ratio: %s", alert)
	}

	// 3. New-batch doubling is also refused.
	d.ingestOMM(t, source, "b2-doubled", 602_000, 2*baseline)
	status, raw = d.tryPublish(t, "OMM.fbs", source, "b2-doubled")
	if status != http.StatusBadRequest || !strings.Contains(string(raw), "over 150") || !strings.Contains(string(raw), "REFUSED") {
		t.Fatalf("new-batch doubled b2-doubled (200 > 150): status %d, body %s", status, tailString(string(raw), 5))
	}
	t.Logf("new-batch doubled b2-doubled refused: %.240s", raw)
	if got := advertisedPNM(t, d); got != pnm1 {
		t.Fatalf("channel PNM changed after new-batch refusal: got %q, want %q", got, pnm1)
	}
	if got := retentionKeptSeries(t, d, source); len(got) != 1 || got[0] != kept1[0] {
		t.Fatalf("kept series changed after new-batch refusal: got %v, want %v", got, kept1)
	}

	// 4. Short batch under min_record_ratio (90 < 0.95 x 100 = 95, above min_records 80) is still refused.
	d.ingestOMM(t, source, "b3-short", 603_000, 90)
	status, raw = d.tryPublish(t, "OMM.fbs", source, "b3-short")
	if status != http.StatusBadRequest || !strings.Contains(string(raw), "under 95") || !strings.Contains(string(raw), "REFUSED") {
		t.Fatalf("short batch b3-short (90 < 95): status %d, body %s", status, tailString(string(raw), 5))
	}
	t.Logf("short batch b3-short refused: %.240s", raw)
	if got := advertisedPNM(t, d); got != pnm1 {
		t.Fatalf("channel PNM changed after short-batch refusal: got %q, want %q", got, pnm1)
	}
	if got := retentionKeptSeries(t, d, source); len(got) != 1 || got[0] != kept1[0] {
		t.Fatalf("kept series changed after short-batch refusal: got %v, want %v", got, kept1)
	}

	// 5. Next healthy batch (102 records, within [95, 150]) publishes cleanly:
	// proves the refused 200-record batches did not ratchet min_record_ratio up to 190.
	d.ingestOMM(t, source, "b4-healthy", 604_000, 102)
	pub4 := d.publish(t, "OMM.fbs", source, "b4-healthy")
	if pub4.RecordCount != 102 {
		t.Fatalf("healthy batch b4-healthy record count = %d, want 102", pub4.RecordCount)
	}
	if pub4.ManifestCID == pub1.ManifestCID || pub4.PNMCID == pub1.PNMCID {
		t.Fatalf("healthy batch b4-healthy reused baseline manifest=%s pnm=%s", pub1.ManifestCID, pub1.PNMCID)
	}
	pnm4 := advertisedPNM(t, d)
	if pnm4 == pnm1 {
		t.Fatalf("channel PNM did not advance after healthy batch b4-healthy: still %q", pnm1)
	}
	if got := retentionKeptSeries(t, d, source); len(got) != 1 || got[0] == kept1[0] {
		t.Fatalf("kept series did not advance to b4-healthy: got %v, prior %v", got, kept1)
	}
	t.Logf("healthy batch b4-healthy published: manifest=%s channelPNM=%s records=%d", pub4.ManifestCID, pnm4, pub4.RecordCount)
}

func (d *publicationDaemon) boundedSnapshotLane(t *testing.T, source string, keep int, minRatio, maxRatio float64, minRecords int) {
	t.Helper()
	raw, err := os.ReadFile(d.cfg)
	if err != nil {
		t.Fatal(err)
	}
	const publishing = "publishing:\n  enabled: true\n"
	if strings.Count(string(raw), publishing) != 1 {
		t.Fatalf("%s has no single %q block", d.cfg, publishing)
	}
	block := fmt.Sprintf("%s  retention:\n    lanes:\n      - schema: OMM.fbs\n        provider_id: publication-e2e\n        source_name: %s\n        keep_series: %d\n        snapshot_batches: true\n        min_record_ratio: %.2f\n        max_record_ratio: %.2f\n        min_records: %d\n",
		publishing, source, keep, minRatio, maxRatio, minRecords)
	cfg := strings.Replace(string(raw), publishing, block, 1)
	if err := os.WriteFile(d.cfg, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	requireIsolatedConfig(t, d.cfg)
}

func (d *publicationDaemon) tryPublish(t *testing.T, schema, source, batch string) (int, []byte) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"schema":      schema,
		"providerId":  "publication-e2e",
		"sourceName":  source,
		"batchId":     batch,
		"chunkSize":   50000,
		"fullCatalog": true,
	})
	return d.answer(t, "POST", "/api/v1/admin/dataset-updates/publish", "application/json", body)
}

func advertisedPNM(t *testing.T, d *publicationDaemon) string {
	t.Helper()
	raw := d.request(t, "GET", "/api/v1/channels/publication-e2e-OMM", "", nil, http.StatusOK)
	var body struct {
		ChannelID string `json:"channelId"`
		PNMCID    string `json:"pnmCid"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode /api/v1/channels/publication-e2e-OMM: %v\n%.300s", err, raw)
	}
	if body.PNMCID == "" {
		t.Fatalf("channel %s has empty pnmCid: %.300s", body.ChannelID, raw)
	}
	return body.PNMCID
}

func retentionKeptSeries(t *testing.T, d *publicationDaemon, source string) []string {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"schema":     "OMM.fbs",
		"providerId": "publication-e2e",
		"sourceName": source,
		"apply":      false,
	})
	raw := d.request(t, "POST", "/api/v1/admin/dataset-updates/retention", "application/json", body, http.StatusOK)
	var report struct {
		KeptSeries []string `json:"keptSeries"`
	}
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatalf("decode retention report: %v\n%.300s", err, raw)
	}
	return report.KeptSeries
}
