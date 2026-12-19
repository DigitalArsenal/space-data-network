package main

import (
	"encoding/json"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// TestPublicationBatchWindowCostRealDaemons (stack #3148): a one-batch
// publication of a guarded snapshot lane costs the batch's rows, not the rows
// of every batch the lane has held. host-02's celestrak-gp lane tags the same
// element sets again on every run (CelesTrak serves most of them unchanged),
// and its snapshot guard (min_records) counted the batch with one window over
// the lane's feed file: 17 million rows examined for 33,071 records, 6 minutes
// with the engine held. The lane here has that lane's retention (keep_series
// 2, snapshot_batches, and a min_records guard under the batch size); the producer
// tags the same perBatch element sets under 1, then 4, then 16 batches and
// publishes the newest batch each time. No engine read of the publication
// (SDN_FLATSQL_SLOW_QUERY_MS=1 logs each with its rows examined) examines
// more than twice the batch's rows. The guard still counts the batch: a last
// batch of a third of the records, under min_records, is refused.
func TestPublicationBatchWindowCostRealDaemons(t *testing.T) {
	if os.Getenv("SDN_E2E_PUBLICATION") != "1" {
		t.Skip("set SDN_E2E_PUBLICATION=1 for real daemons")
	}
	const perBatch = 3_000
	exe := publicationBinary(t)
	a := newPublicationDaemon(t, exe, "window-producer", "", "", "keep-all")
	a.env = append(a.env, "SDN_FLATSQL_SLOW_QUERY_MS=1")
	a.guardedSnapshotLane(t, "window", 2, 2*perBatch/3)
	a.start(t)
	held := 0
	for _, batches := range []int{1, 4, 16} {
		for ; held < batches; held++ {
			a.ingestOMM(t, "window", "w"+strconv.Itoa(held), 500_000, perBatch)
		}
		before := len(readFileString(a.logPath))
		a.publish(t, "OMM.fbs", "window", "w"+strconv.Itoa(held-1))
		var most int64
		ops := map[string]int64{}
		for _, m := range slowOperation.FindAllStringSubmatch(readFileString(a.logPath)[before:], -1) {
			rows, _ := strconv.ParseInt(m[2], 10, 64)
			if rows > ops[m[1]] {
				ops[m[1]] = rows
			}
			if rows > most {
				most = rows
			}
		}
		var seen []string
		for op, rows := range ops {
			seen = append(seen, op+"="+strconv.FormatInt(rows, 10))
		}
		sort.Strings(seen)
		t.Logf("batches %d: largest rows examined by engine op: %s", batches, strings.Join(seen, " "))
		if most > 2*perBatch {
			t.Errorf("batches %d: a publication of one %d-record batch examined %d rows in one engine read", batches, perBatch, most)
		}
	}
	a.ingestOMM(t, "window", "short", 500_000, perBatch/3)
	body, _ := json.Marshal(map[string]any{"schema": "OMM.fbs", "providerId": "publication-e2e", "sourceName": "window", "batchId": "short", "chunkSize": 50000})
	status, raw := a.answer(t, "POST", "/api/v1/admin/dataset-updates/publish", "application/json", body)
	if status == http.StatusAccepted || !strings.Contains(string(raw), "REFUSED") {
		t.Fatalf("a batch of %d records under min_records %d: status %d, %s", perBatch/3, 2*perBatch/3, status, tailString(string(raw), 3))
	}
	t.Logf("a batch of %d records under min_records %d: status %d, %.200s", perBatch/3, 2*perBatch/3, status, raw)
}

// guardedSnapshotLane declares d's OMM lane (publication-e2e, source) a
// snapshot lane that keeps keep series, with a min_records guard, as
// host-02's celestrak-gp lane is.
func (d *publicationDaemon) guardedSnapshotLane(t *testing.T, source string, keep, minRecords int) {
	t.Helper()
	raw, err := os.ReadFile(d.cfg)
	if err != nil {
		t.Fatal(err)
	}
	const publishing = "publishing:\n  enabled: true\n"
	if strings.Count(string(raw), publishing) != 1 {
		t.Fatalf("%s has no single %q block", d.cfg, publishing)
	}
	cfg := strings.Replace(string(raw), publishing, publishing+
		"  retention:\n    lanes:\n      - schema: OMM.fbs\n        provider_id: publication-e2e\n        source_name: "+source+
		"\n        keep_series: "+strconv.Itoa(keep)+"\n        snapshot_batches: true\n        min_records: "+strconv.Itoa(minRecords)+"\n", 1)
	if err := os.WriteFile(d.cfg, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	requireIsolatedConfig(t, d.cfg)
}
