package main

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/storage"
)

// TestPublicationKuboGCUnservableBoundsRealDaemon verifies stack #3250 end-to-end
// against a real isolated format-5 daemon with periodic Kubo GC:
//   - a batch lane with NO servable or held batch keeps only its newest
//     UnservableLaneGCKeepBatches (2) batches in PublicationContentInUse and
//     OlderLaneBatches, and Kubo GC reclaims the older batches' blocks while
//     leaving the newest 2 intact;
//   - a snapshot lane with NO complete snapshot revision keeps only rows within
//     UnservableSnapshotGCKeepWindow (24h) of its newest row, and Kubo GC
//     reclaims older stale snapshot blocks;
//   - retracting a lane removes all of its records and we inspect the feed's
//     .fsdata stream file on disk.
func TestPublicationKuboGCUnservableBoundsRealDaemon(t *testing.T) {
	exe := publicationBinary(t)
	d := newPublicationDaemon(t, exe, "kubo-gc-unservable-bounds", "", "", "keep-all")
	// Enable local_publish_addr so batch ingest carries ProducerPeerID = d.id
	// (matching production ingest pipelines and storage.ingest_with_source).
	localPublishPort := freeLoopbackPort(t)
	localPublishAddr := fmt.Sprintf("127.0.0.1:%d", localPublishPort)
	rawDaemonCfg, err := os.ReadFile(d.cfg)
	if err != nil {
		t.Fatal(err)
	}
	updatedDaemonCfg := strings.Replace(string(rawDaemonCfg),
		"publishing:\n  enabled: true\n",
		fmt.Sprintf("publishing:\n  enabled: true\n  local_publish_addr: %q\n", localPublishAddr), 1)
	if err := os.WriteFile(d.cfg, []byte(updatedDaemonCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	d.start(t)

	// Add 5 unpinned batch shard blocks + 2 unpinned snapshot blocks + pinned
	// ballast (keeps Kubo above its 64KB StorageMax so GC runs every 3s).
	ballast := make([]byte, 300<<10)
	rand.Read(ballast)
	d.kuboAdd(t, ballast, true)

	batchCIDs := make([]string, 5)
	for i := range batchCIDs {
		buf := make([]byte, 64<<10)
		rand.Read(buf)
		batchCIDs[i] = d.kuboAdd(t, buf, false)
	}
	snapOldBuf := make([]byte, 64<<10)
	snapNewBuf := make([]byte, 64<<10)
	rand.Read(snapOldBuf)
	rand.Read(snapNewBuf)
	snapOldCID := d.kuboAdd(t, snapOldBuf, false)
	snapNewCID := d.kuboAdd(t, snapNewBuf, false)

	// Also test retraction of a real lane with >1 MiB of stored records &
	// publication ingested through the local publish lane (ProducerPeerID == d.id),
	// verifying format-5 compaction rewrites and unlinks the old .fsdata stream
	// once the lane has zero live rows (stack #3250).
	const retractSource = "retract-fsdata"
	{
		origBase := d.base
		d.base = "http://" + localPublishAddr
		d.ingestOMM(t, retractSource, "r1", 920_000, 3000)
		d.base = origBase
	}
	d.publish(t, "OMM.fbs", retractSource, "r1")

	listFeedStreams := func(source string) (map[string]int64, int64) {
		out := map[string]int64{}
		var total int64
		dir := filepath.Join(d.store, "fsql5", "P", "OMM")
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read %s: %v", dir, err)
		}
		for _, e := range entries {
			if strings.Contains(e.Name(), source) && strings.HasSuffix(e.Name(), ".fsdata") {
				info, err := e.Info()
				if err == nil {
					out[e.Name()] = info.Size()
					total += info.Size()
				}
			}
		}
		return out, total
	}
	beforeStreams, beforeBytes := listFeedStreams(retractSource)
	t.Logf("feed streams before retract (%d bytes): %v", beforeBytes, beforeStreams)
	if beforeBytes < 1<<20 {
		t.Fatalf("expected >= 1 MiB .fsdata stream before retract to exercise compaction, got %d bytes (%v)", beforeBytes, beforeStreams)
	}
	d.request(t, "POST", "/api/v1/admin/dataset-updates/retract?schema=OMM.fbs&providerId=publication-e2e&sourceName="+retractSource+"&apply=true", "", nil, http.StatusOK)
	if got := d.scan(t, "OMM.fbs", retractSource); len(got) != 0 {
		t.Fatalf("retracted lane still serves %d records, want 0", len(got))
	}
	// Format-5 maintenance compacts streams with >= 1 MiB dead bytes into a
	// new generation (.1.fsdata) and unlinks the retired generation (.fsdata)
	// after its 30s reader grace window.
	var afterStreams map[string]int64
	var afterBytes int64
	startWait := time.Now()
	for compactDeadline := startWait.Add(90 * time.Second); ; time.Sleep(2 * time.Second) {
		afterStreams, afterBytes = listFeedStreams(retractSource)
		_, oldStillPresent := afterStreams["publication-e2e@"+retractSource+".fsdata"]
		if !oldStillPresent && afterBytes < beforeBytes/4 {
			t.Logf("retired gen-0 stream unlinked after %s: %d -> %d bytes (%v)",
				time.Since(startWait).Round(time.Millisecond), beforeBytes, afterBytes, afterStreams)
			break
		}
		if time.Now().After(compactDeadline) {
			t.Fatalf("empty retracted feed .fsdata did not unlink gen 0 within 90s: before=%d bytes (%v), after=%d bytes (%v)",
				beforeBytes, beforeStreams, afterBytes, afterStreams)
		}
	}

	// Stop the daemon so we can seed unservable ledger rows directly (mirroring
	// a follower whose batches/snapshots never finished materializing) and
	// configure Kubo GC for 3s / 64KB.
	d.stop(t)

	store, err := storage.NewFlatSQLStore(d.store, nil)
	if err != nil {
		t.Fatalf("open daemon store: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	const (
		schema      = "OMM.fbs"
		provider    = "publication-e2e"
		batchLane   = "unservable-batches"
		snapLane    = "uncompleted-snapshots"
	)
	for i, cid := range batchCIDs {
		pub := storage.DatasetShardPublication{
			SchemaName:   schema,
			ProviderID:   provider,
			SourceName:   batchLane,
			BatchID:      fmt.Sprintf("u%d", i+1),
			QueryProfile: storage.DatasetPublicationQueryProfile,
			Offset:       0,
			Limit:        50000,
			RecordCount:  10,
			ByteCount:    64 << 10,
			ShardCID:     cid,
			IndexCID:     cid,
			ManifestCID:  cid,
			FeedSequence: int64(i + 1),
			PublishedAt:  now.Add(-time.Duration(5-i) * time.Hour),
		}
		if err := store.UpsertDatasetShardPublication(pub); err != nil {
			store.Close()
			t.Fatalf("seed batch u%d: %v", i+1, err)
		}
	}
	for _, item := range []struct {
		offset int
		cid    string
		at     time.Time
		seq    int64
	}{
		{0, snapOldCID, now.Add(-72 * time.Hour), 1},
		{10, snapNewCID, now, 2},
	} {
		pub := storage.DatasetShardPublication{
			SchemaName:   schema,
			ProviderID:   provider,
			SourceName:   snapLane,
			BatchID:      "",
			QueryProfile: storage.DatasetPublicationQueryProfile,
			Offset:       item.offset,
			Limit:        10,
			RecordCount:  10,
			ByteCount:    64 << 10,
			ShardCID:     item.cid,
			IndexCID:     item.cid,
			ManifestCID:  item.cid,
			FeedSequence: item.seq,
			PublishedAt:  item.at,
		}
		if err := store.UpsertDatasetShardPublication(pub); err != nil {
			store.Close()
			t.Fatalf("seed snapshot offset=%d: %v", item.offset, err)
		}
	}

	// Verify PublicationContentInUse and OlderLaneBatches directly before GC.
	kept, err := store.PublicationContentInUse()
	if err != nil {
		store.Close()
		t.Fatalf("PublicationContentInUse: %v", err)
	}
	keptSet := map[string]bool{}
	for _, cid := range kept {
		keptSet[cid] = true
	}
	for i := 0; i < 3; i++ {
		if keptSet[batchCIDs[i]] {
			store.Close()
			t.Fatalf("PublicationContentInUse kept stale unservable batch u%d (%s); want only newest %d batches kept",
				i+1, batchCIDs[i], storage.UnservableLaneGCKeepBatches)
		}
	}
	for i := 3; i < 5; i++ {
		if !keptSet[batchCIDs[i]] {
			store.Close()
			t.Fatalf("PublicationContentInUse dropped newest unservable batch u%d (%s)", i+1, batchCIDs[i])
		}
	}
	if keptSet[snapOldCID] {
		store.Close()
		t.Fatalf("PublicationContentInUse kept 72h-old uncompleted snapshot row %s", snapOldCID)
	}
	if !keptSet[snapNewCID] {
		store.Close()
		t.Fatalf("PublicationContentInUse dropped fresh uncompleted snapshot row %s", snapNewCID)
	}
	cur, older, ok, err := store.OlderLaneBatches(schema, provider, batchLane)
	if err != nil {
		store.Close()
		t.Fatalf("OlderLaneBatches: %v", err)
	}
	wantOlder := []string{"u3", "u2", "u1"}
	if !ok || cur != "u5" || !reflect.DeepEqual(older, wantOlder) {
		store.Close()
		t.Fatalf("OlderLaneBatches = (cur=%q older=%v ok=%v), want (u5, %v, true)", cur, older, ok, wantOlder)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	// Configure Kubo GC for 3s / 64KB while stopped, then restart once.
	kuboCfgPath := filepath.Join(d.store, "kubo", "config")
	rawKubo, err := os.ReadFile(kuboCfgPath)
	if err != nil {
		t.Fatalf("read kubo config: %v", err)
	}
	var kuboCfg map[string]any
	if err := json.Unmarshal(rawKubo, &kuboCfg); err != nil {
		t.Fatal(err)
	}
	ds := kuboCfg["Datastore"].(map[string]any)
	ds["GCPeriod"], ds["StorageMax"], ds["StorageGCWatermark"] = "3s", "64KB", 90
	outKubo, err := json.MarshalIndent(kuboCfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(kuboCfgPath, outKubo, 0o600); err != nil {
		t.Fatal(err)
	}
	d.start(t)
	// Add a small unpinned block so GC triggers past any watermark floor.
	nudge := make([]byte, 16<<10)
	rand.Read(nudge)
	d.kuboAdd(t, nudge, false)

	dropExpected := append(slices.Clone(batchCIDs[:3]), snapOldCID)
	keepExpected := append(slices.Clone(batchCIDs[3:]), snapNewCID)
	deadline := time.Now().Add(90 * time.Second)
	for {
		stillHeld := []string{}
		for _, cid := range dropExpected {
			if d.kuboHolds(cid) {
				stillHeld = append(stillHeld, cid)
			}
		}
		if len(stillHeld) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Kubo GC did not collect bounded-out unservable blocks: still held %v", stillHeld)
		}
		time.Sleep(time.Second)
	}
	for _, cid := range keepExpected {
		if !d.kuboHolds(cid) {
			t.Fatalf("Kubo GC unexpectedly removed kept block %s", cid)
		}
	}
}
