package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/datasync"
	"github.com/spacedatanetwork/sdn-server/internal/syncwire"
)

// TestPublicationPublicationsOnlyRetentionRealDaemons verifies stack #2595
// end to end on two real format-5 daemons: a lane subscribed with
// `sync subscribe --publications only` under `replace-current` holds only one
// batch after each complete publication — for a rule switch from keep-all, a
// one-window batch (including a single-record batch with a lexicographically
// smaller batch id), a multi-window batch with a short final window, and a
// multi-window batch whose final window fills its chunk limit — and never
// evicts the previous batch or holds zero records while a multi-window batch
// is still landing.
func TestPublicationPublicationsOnlyRetentionRealDaemons(t *testing.T) {
	exe := publicationBinary(t)
	const source = "pubonly-replace"

	a := newPublicationDaemon(t, exe, "pubonly-ret-producer", "", "", "keep-all")
	// Inject a one-shot fault on window 3 so the first 3-window batch pauses
	// deterministically after windows 1 and 2 have landed on the receiver.
	a.env = append(a.env, "SDN_E2E_PUBLICATION_FAULT=announce@3")
	a.start(t)

	b := newPublicationDaemon(t, exe, "pubonly-ret-receiver", a.address, a.id, "keep-all")
	b.start(t)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("receiver log:\n%s", readFileString(b.logPath))
		}
	})
	time.Sleep(3 * time.Second)

	out, err := b.cli(t, "sync", "subscribe",
		"--schema", "OMM",
		"--provider-id", "publication-e2e",
		"--source-name", source,
		"--from", a.id,
		"--publications", "only",
	)
	if err != nil || !strings.Contains(out, "publications only, no stream") {
		t.Fatalf("sync subscribe --publications only: %v\n%s", err, out)
	}

	publishChunked := func(batch string, chunkSize int, wantStatus int) (int, []byte) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{
			"schema":      "OMM.fbs",
			"providerId":  "publication-e2e",
			"sourceName":  source,
			"batchId":     batch,
			"chunkSize":   chunkSize,
			"fullCatalog": true,
		})
		status, raw := a.answer(t, "POST", "/api/v1/admin/dataset-updates/publish", "application/json", body)
		if wantStatus > 0 && status != wantStatus {
			t.Fatalf("publish batch=%s chunkSize=%d: HTTP %d, want %d; %.512q", batch, chunkSize, status, wantStatus, raw)
		}
		return status, raw
	}

	// 1. Under keep-all, publish two one-window batches so the receiver holds both.
	a.ingestOMM(t, source, "z-b1", 10_000, 6)
	publishChunked("z-b1", 50_000, http.StatusAccepted)
	wantB1 := a.scanBatch(t, "OMM.fbs", source, "z-b1")
	b.awaitRecordsFast(t, "OMM.fbs", source, wantB1, 45*time.Second)

	// Start a continuous background reader to prove the receiver NEVER observes
	// zero records across any rule switch or batch replacement.
	var stopWatch atomic.Bool
	var observedZero atomic.Bool
	var polls atomic.Int64
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		client := http.Client{Timeout: 10 * time.Second}
		for !stopWatch.Load() {
			n, ok := countLaneRecords(client, b.base, "OMM.fbs", source)
			if ok {
				polls.Add(1)
				if n == 0 {
					observedZero.Store(true)
				}
			}
			time.Sleep(40 * time.Millisecond)
		}
	}()
	defer func() {
		stopWatch.Store(true)
		<-watchDone
	}()

	a.ingestOMM(t, source, "z-b2", 20_000, 6)
	publishChunked("z-b2", 50_000, http.StatusAccepted)
	wantB2 := a.scanBatch(t, "OMM.fbs", source, "z-b2")
	b.awaitRecordsFast(t, "OMM.fbs", source, unionCounts(wantB1, wantB2), 45*time.Second)

	// 2. Switch OMM retention to replace-current: existing batches must compact
	// immediately to the newest complete batch (z-b2), without waiting for the
	// next publication or a restart.
	if out, err = b.cli(t, "channels", "retention", "OMM", "replace-current"); err != nil {
		t.Fatalf("channels retention OMM replace-current: %v\n%s", err, out)
	}
	b.awaitRecordsFast(t, "OMM.fbs", source, wantB2, 30*time.Second)
	t.Log("channels retention OMM replace-current compacted existing batches to z-b2")

	// 3. One-window batch (1 record, like $DSR, and lexicographically smaller
	// batch id than z-b2 to also verify same-second/arrival-order tie breaking).
	a.ingestOMM(t, source, "a-one-rec", 30_000, 1)
	publishChunked("a-one-rec", 50_000, http.StatusAccepted)
	wantB3 := a.scanBatch(t, "OMM.fbs", source, "a-one-rec")
	b.awaitRecordsFast(t, "OMM.fbs", source, wantB3, 45*time.Second)
	t.Log("one-window single-record batch a-one-rec replaced z-b2")

	// 4. Multi-window batch (10 records, chunkSize=4 -> 3 windows: 4, 4, 2).
	// The injected fault stops announcement at window 3 so windows 1 and 2 land
	// on the receiver while window 3 has not yet been announced.
	a.ingestOMM(t, source, "multi-short", 40_000, 10)
	status, raw := publishChunked("multi-short", 4, 0)
	if status == http.StatusAccepted {
		t.Fatalf("expected announce@3 fault to fail the first publish of multi-short, got HTTP 202: %.256q", raw)
	}
	// Wait until windows 1 and 2 (8 records) have landed alongside a-one-rec (1 record).
	deadline := time.Now().Add(45 * time.Second)
	for {
		got := b.scan(t, "OMM.fbs", source)
		hasPrev := true
		for k := range wantB3 {
			if got[k] == 0 {
				hasPrev = false
				break
			}
		}
		if len(got) == len(wantB3)+8 && hasPrev {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("partial multi-window batch did not converge to prev+8 records: got %d records (prev present=%t)", len(got), hasPrev)
		}
		time.Sleep(250 * time.Millisecond)
	}
	// Hold briefly to confirm retention does not evict a-one-rec mid-import.
	time.Sleep(3 * time.Second)
	mid := b.scan(t, "OMM.fbs", source)
	for k := range wantB3 {
		if mid[k] == 0 {
			t.Fatalf("previous batch a-one-rec was evicted before multi-short finished landing (got %d records)", len(mid))
		}
	}
	if len(mid) != len(wantB3)+8 {
		t.Fatalf("mid-import receiver holds %d records, want %d (a-one-rec + first 2 windows)", len(mid), len(wantB3)+8)
	}
	t.Log("mid-import check passed: windows 1-2 landed without evicting a-one-rec")

	// Now finish publishing multi-short (fault already fired, so window 3 announces).
	publishChunked("multi-short", 4, http.StatusAccepted)
	wantB4 := a.scanBatch(t, "OMM.fbs", source, "multi-short")
	b.awaitRecordsFast(t, "OMM.fbs", source, wantB4, 45*time.Second)
	t.Log("multi-window batch multi-short (4+4+2) replaced a-one-rec once window 3 landed")

	// 5. Multi-window batch whose final window fills its chunk limit exactly
	// (9 records, chunkSize=3 -> 3 windows: 3, 3, 3; last.RecordCount == last.Limit),
	// landing right after 3-window multi-short (same-second and lower initial
	// per-batch FeedSequence).
	a.ingestOMM(t, source, "multi-exact", 50_000, 9)
	publishChunked("multi-exact", 3, http.StatusAccepted)
	wantB5 := a.scanBatch(t, "OMM.fbs", source, "multi-exact")
	b.awaitRecordsFast(t, "OMM.fbs", source, wantB5, 45*time.Second)
	t.Log("multi-window exact-chunk-multiple batch multi-exact (3+3+3) replaced multi-short")

	// 6. Smaller-window-count batch (1 window, FeedSequence=1) following a
	// 3-window batch (FeedSequence=3) must still replace it.
	a.ingestOMM(t, source, "after-multi", 60_000, 2)
	publishChunked("after-multi", 50_000, http.StatusAccepted)
	wantB6 := a.scanBatch(t, "OMM.fbs", source, "after-multi")
	b.awaitRecordsFast(t, "OMM.fbs", source, wantB6, 45*time.Second)
	t.Log("one-window batch after-multi replaced 3-window multi-exact")

	stopWatch.Store(true)
	<-watchDone
	if observedZero.Load() {
		t.Fatalf("receiver observed 0 records on lane %s during batch replacement (%d polls)", source, polls.Load())
	}
	if polls.Load() == 0 {
		t.Fatal("background scanner recorded 0 successful polls")
	}
	requireNoFollowerReads(t, a, 0, source, "across all publications-only replacements")
	t.Logf("verified %d continuous background scans (0 empty observations) and 0 follower stream reads", polls.Load())
}

// countLaneRecords scans one lane over /api/v1/data/scan and returns its
// record count; returns (_, false) on a transient snapshot conflict or error.
func countLaneRecords(client http.Client, base, schema, source string) (int, bool) {
	total := 0
	cursor := ""
	for {
		reqBody := syncwire.BuildQRP(syncwire.QRPFields{
			Kind:       syncwire.QRPKindRequest,
			SchemaName: schema,
			ProviderID: "publication-e2e",
			SourceName: source,
			Limit:      1000,
			Cursor:     cursor,
		})
		req, err := http.NewRequest(http.MethodPost, base+"/api/v1/data/scan", bytes.NewReader(reqBody))
		if err != nil {
			return 0, false
		}
		req.Header.Set("Content-Type", publicationStreamType)
		res, err := client.Do(req)
		if err != nil {
			return 0, false
		}
		var buf bytes.Buffer
		_, readErr := buf.ReadFrom(res.Body)
		res.Body.Close()
		if readErr != nil || res.StatusCode != http.StatusOK {
			if res.StatusCode == http.StatusConflict && bytes.Contains(buf.Bytes(), []byte(datasync.SnapshotChangedCode)) {
				return 0, false
			}
			return 0, false
		}
		frames, err := syncwire.SplitFrames(buf.Bytes())
		if err != nil {
			return 0, false
		}
		next := ""
		for i := 0; i < len(frames); {
			q, err := syncwire.ParseQRP(frames[i])
			if err != nil {
				return 0, false
			}
			i++
			count := int(q.RECORD_COUNT())
			if i+count > len(frames) {
				return 0, false
			}
			total += count
			i += count
			next = string(q.NEXT_CURSOR())
		}
		if next == "" {
			return total, true
		}
		if next == cursor {
			return 0, false
		}
		cursor = next
	}
}
