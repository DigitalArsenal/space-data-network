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

	// Test retraction and zero-live-row stream removal on real lanes ingested
	// through the local publish lane (ProducerPeerID == d.id), verifying:
	//   1) retracting a >1 MiB lane removes ALL .fsdata and .db files cleanly
	//      (0 bytes remaining, no leftover empty gen-1 .fsdata stub);
	//   2) retracting a <1 MiB lane (below FlatSQL's 1 MiB compactDue threshold)
	//      ALSO removes ALL .fsdata and .db files cleanly;
	//   3) a sibling live lane remains completely intact;
	//   4) a non-retracted feed emptied to 0 live rows (via supersede/delete) is
	//      pruned cleanly on store reopen, and writing to a pruned feed later
	//      recreates it cleanly (stack #3250).
	const (
		retractSource      = "retract-fsdata"
		retractSmallSource = "retract-small-fsdata"
		liveSiblingSource  = "live-sibling-fsdata"
		emptiedSource      = "emptied-on-disk-fsdata"
	)
	{
		origBase := d.base
		d.base = "http://" + localPublishAddr
		d.ingestOMM(t, retractSource, "r1", 920_000, 3000)
		d.ingestOMM(t, retractSmallSource, "s1", 930_000, 25)
		d.ingestOMM(t, liveSiblingSource, "l1", 935_000, 20)
		d.ingestOMM(t, emptiedSource, "e1", 940_000, 30)
		d.base = origBase
	}
	d.publish(t, "OMM.fbs", retractSource, "r1")
	d.publish(t, "OMM.fbs", retractSmallSource, "s1")

	listFeedFiles := func(source string) (streams map[string]int64, dbs map[string]int64, streamBytes int64) {
		streams = map[string]int64{}
		dbs = map[string]int64{}
		dir := filepath.Join(d.store, "fsql5", "P", "OMM")
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read %s: %v", dir, err)
		}
		for _, e := range entries {
			if !strings.Contains(e.Name(), source) {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			if strings.HasSuffix(e.Name(), ".fsdata") {
				streams[e.Name()] = info.Size()
				streamBytes += info.Size()
			} else if strings.HasSuffix(e.Name(), ".db") {
				dbs[e.Name()] = info.Size()
			}
		}
		return streams, dbs, streamBytes
	}
	beforeStreams, _, beforeBytes := listFeedFiles(retractSource)
	t.Logf("large feed streams before retract (%d bytes): %v", beforeBytes, beforeStreams)
	if beforeBytes < 1<<20 {
		t.Fatalf("expected >= 1 MiB .fsdata stream before retract, got %d bytes (%v)", beforeBytes, beforeStreams)
	}
	smallBeforeStreams, _, smallBeforeBytes := listFeedFiles(retractSmallSource)
	t.Logf("small feed streams before retract (%d bytes): %v", smallBeforeBytes, smallBeforeStreams)
	if smallBeforeBytes == 0 || smallBeforeBytes >= 1<<20 {
		t.Fatalf("expected 0 < size < 1 MiB .fsdata stream for small lane, got %d bytes (%v)", smallBeforeBytes, smallBeforeStreams)
	}

	d.request(t, "POST", "/api/v1/admin/dataset-updates/retract?schema=OMM.fbs&providerId=publication-e2e&sourceName="+retractSource+"&apply=true", "", nil, http.StatusOK)
	if got := d.scan(t, "OMM.fbs", retractSource); len(got) != 0 {
		t.Fatalf("retracted large lane still serves %d records, want 0", len(got))
	}
	afterStreams, afterDBs, afterBytes := listFeedFiles(retractSource)
	if len(afterStreams) != 0 || len(afterDBs) != 0 || afterBytes != 0 {
		t.Fatalf("retracted large lane still leaves feed files on disk: streams=%v dbs=%v bytes=%d", afterStreams, afterDBs, afterBytes)
	}
	t.Logf("retracted large lane removed cleanly: %d -> 0 bytes (0 .fsdata, 0 .db)", beforeBytes)

	d.request(t, "POST", "/api/v1/admin/dataset-updates/retract?schema=OMM.fbs&providerId=publication-e2e&sourceName="+retractSmallSource+"&apply=true", "", nil, http.StatusOK)
	if got := d.scan(t, "OMM.fbs", retractSmallSource); len(got) != 0 {
		t.Fatalf("retracted small lane still serves %d records, want 0", len(got))
	}
	smallAfterStreams, smallAfterDBs, smallAfterBytes := listFeedFiles(retractSmallSource)
	if len(smallAfterStreams) != 0 || len(smallAfterDBs) != 0 || smallAfterBytes != 0 {
		t.Fatalf("retracted small (<1 MiB) lane still leaves feed files on disk: streams=%v dbs=%v bytes=%d", smallAfterStreams, smallAfterDBs, smallAfterBytes)
	}
	t.Logf("retracted small lane removed cleanly: %d -> 0 bytes (0 .fsdata, 0 .db)", smallBeforeBytes)

	if got := d.scan(t, "OMM.fbs", liveSiblingSource); len(got) != 20 {
		t.Fatalf("live sibling lane has %d records after peer retractions, want 20", len(got))
	}
	// Verify emptiedSource has a non-empty .fsdata on disk before we empty it
	// directly via SupersedeSourceBatches below and verify startup pruning
	// removes zero-live-row streams cleanly on reopen.
	emptiedBeforeStreams, _, emptiedBeforeBytes := listFeedFiles(emptiedSource)
	if emptiedBeforeBytes == 0 {
		t.Fatalf("expected non-empty .fsdata for %s before emptying, got %v", emptiedSource, emptiedBeforeStreams)
	}

	// Stop the daemon so we can seed unservable ledger rows directly (mirroring
	// a follower whose batches/snapshots never finished materializing) and
	// configure Kubo GC for 3s / 64KB.
	d.stop(t)

	store, err := storage.NewFlatSQLStore(d.store, nil)
	if err != nil {
		t.Fatalf("open daemon store: %v", err)
	}
	// Empty emptiedSource via SupersedeSourceBatches so it has 0 live rows on
	// close, then verify the next daemon start prunes its stale .fsdata + .db!
	if _, err := store.SupersedeSourceBatches("OMM.fbs", "publication-e2e", emptiedSource, "nonexistent-keep-batch"); err != nil {
		store.Close()
		t.Fatalf("empty %s via SupersedeSourceBatches: %v", emptiedSource, err)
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
			// Full window (RecordCount == Limit) with no terminating short window:
			// genuinely incomplete / unservable even when Kubo holds the block (#3251).
			Limit:        10,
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
	// Verify startup pruning removed the zero-live-row feed (emptiedSource) on
	// reopen while preserving liveSiblingSource and allowing future writes to
	// recreate the pruned feed cleanly.
	emptiedAfterStreams, emptiedAfterDBs, emptiedAfterBytes := listFeedFiles(emptiedSource)
	if len(emptiedAfterStreams) != 0 || len(emptiedAfterDBs) != 0 || emptiedAfterBytes != 0 {
		t.Fatalf("startup pruning did not remove zero-live-row feed %s: streams=%v dbs=%v bytes=%d",
			emptiedSource, emptiedAfterStreams, emptiedAfterDBs, emptiedAfterBytes)
	}
	if got := d.scan(t, "OMM.fbs", liveSiblingSource); len(got) != 20 {
		t.Fatalf("live sibling lane has %d records after restart pruning, want 20", len(got))
	}
	{
		origBase := d.base
		d.base = "http://" + localPublishAddr
		d.ingestOMM(t, emptiedSource, "e2", 941_000, 5)
		d.base = origBase
	}
	if got := d.scan(t, "OMM.fbs", emptiedSource); len(got) != 5 {
		t.Fatalf("re-ingesting pruned feed %s returned %d records, want 5", emptiedSource, len(got))
	}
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
