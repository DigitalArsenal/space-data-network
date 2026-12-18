package main

import (
	"crypto/rand"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/syncwire"
)

// Stack #1539: the collection of #1240 never removed a superseded snapshot.
// A snapshot's rows carry no batch id, and every row without one was kept.

// windowsOf is the windows of a publication answer.
func windowsOf(pub publicationResult) []publicationResult {
	if len(pub.Publications) > 0 {
		return pub.Publications
	}
	return []publicationResult{pub}
}

// requireWindowsWhole reads every block of each window's manifest, shard and
// index from the repository alone, and answers how many blocks that was.
func (d *publicationDaemon) requireWindowsWhole(t *testing.T, what string, windows []publicationResult) int {
	t.Helper()
	blocks := 0
	for i, window := range windows {
		for role, cid := range map[string]string{"manifest": window.ManifestCID, "shard": window.ShardCID, "index": window.IndexCID} {
			if cid == "" {
				t.Fatalf("%s: window %d names no %s", what, i+1, role)
			}
			for _, block := range d.kuboBlocks(t, cid) {
				if !d.kuboHolds(block) {
					t.Fatalf("%s: block %s of window %d's %s %s is not in the repository", what, block, i+1, role, cid)
				}
				blocks++
			}
		}
	}
	return blocks
}

// awaitSnapshotRows waits until follower lists, among its rows of the whole
// lane, every one of windows with the completion wanted, and answers them.
func awaitSnapshotRows(t *testing.T, producer, follower *publicationDaemon, source string, shards []string, complete bool, budget time.Duration, what string) []syncwire.Segment {
	t.Helper()
	deadline := time.Now().Add(budget)
	for {
		byShard := map[string]syncwire.Segment{}
		rows := laneRows(t, producer, follower.id, source, "")
		for _, row := range rows {
			byShard[row.ShardCID] = row
		}
		var found []syncwire.Segment
		for _, shard := range shards {
			if row, ok := byShard[shard]; ok && (row.BatchCompletion == "complete") == complete {
				found = append(found, row)
			}
		}
		if len(found) == len(shards) {
			return found
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: the follower lists %d of the %d window(s) with completion %t: %s", what, len(found), len(shards), complete, describeRows(rows))
		}
		time.Sleep(time.Second)
	}
}

func shardsOf(windows []publicationResult) []string {
	out := make([]string, len(windows))
	for i, window := range windows {
		out[i] = window.ShardCID
	}
	return out
}

// TestPublicationKuboGCSnapshotsRealDaemons proves the node's Kubo collects a
// superseded snapshot, and only once a newer one is complete on the node.
//
// A follower keeps the publications of a replace-current lane and collects
// every three seconds. The producer publishes, of the whole lane:
//
//  1. snapshot 1 (4 records, two windows of 2), then a batch, then snapshot 2
//     (6 records, windows of 4 and 2). The windows of snapshot 2 sit at other
//     positions than snapshot 1's, so the rows of snapshot 1 stay listed
//     beside them, as an older SDN-AP products snapshot stays beside the
//     current one. Once the follower holds snapshot 2 complete, the blocks of
//     snapshot 1 leave its repository; every window of snapshot 2 and the
//     batch read back whole with the network off. Before the change they
//     stayed for good.
//  2. snapshot 3 (8 records, three windows of 3, 3 and 2), whose third
//     window's announcement fails. The follower holds two of its three
//     windows and no completion for it. Through the collections that follow,
//     every window of snapshot 2 stays whole, and so do the two of snapshot 3.
//  3. snapshot 3 again, whole. Once the follower holds it complete, the
//     blocks of snapshot 2 leave and all three windows of snapshot 3 read
//     back whole.
func TestPublicationKuboGCSnapshotsRealDaemons(t *testing.T) {
	if os.Getenv("SDN_E2E_PUBLICATION") != "1" {
		t.Skip("set SDN_E2E_PUBLICATION=1 for real daemons")
	}
	exe := publicationBinary(t)
	a := newPublicationDaemon(t, exe, "kubogc-snap-producer", "", "", "keep-all")
	// The first publication that reaches a third window fails at that
	// window's announcement: snapshot 3's.
	a.env = append(a.env, "SDN_E2E_PUBLICATION_FAULT=announce@3")
	a.start(t)
	b := newPublicationDaemon(t, exe, "kubogc-snap-follower", a.address, a.id, "replace-current")
	b.startWithKuboGC(t)
	time.Sleep(3 * time.Second)
	// The windows here are a few records each. A pinned file keeps the
	// repository above the size it collects at. A collection that ends above
	// that size is not repeated until the repository has grown by the room
	// between it and StorageMax, 6.4 KB here, or for 24 periods (stack
	// #2706), so garbage hands the follower 16 KB, unpinned, to set off the
	// next collection.
	ballast := make([]byte, 300<<10)
	rand.Read(ballast)
	b.kuboAdd(t, ballast, true)
	collected := func() int { return len(kuboGCLine.FindAllString(readFileString(b.logPath), -1)) }
	garbage := func(t *testing.T) {
		t.Helper()
		loose := make([]byte, 16<<10)
		rand.Read(loose)
		b.kuboAdd(t, loose, false)
	}

	const source = "kubo-gc-snapshots"
	snapshot := func(t *testing.T, name string, chunk, records, windows int) []publicationResult {
		t.Helper()
		status, result, body := publishWindows(t, a, source, "", chunk, false)
		if status != http.StatusAccepted || result.RecordCount != records || len(windowsOf(result)) != windows {
			t.Fatalf("%s: HTTP %d, %d records in %d window(s), want %d in %d: %s", name, status, result.RecordCount, len(windowsOf(result)), records, windows, body)
		}
		return windowsOf(result)
	}
	// awaitGone waits until the repository holds none of the shards, with
	// garbage for each collection to come.
	awaitGone := func(t *testing.T, what string, shards []string, failure string) {
		t.Helper()
		runs := collected()
		garbage(t)
		for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(time.Second) {
			var held []string
			for _, shard := range shards {
				if b.kuboHolds(shard) {
					held = append(held, shard)
				}
			}
			if len(held) == 0 {
				return
			}
			if n := collected(); n > runs {
				runs = n
				garbage(t)
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: the follower's Kubo still holds %s of %s (%d collections so far)", failure, strings.Join(held, ", "), what, collected())
			}
		}
	}

	a.ingestOMM(t, source, "r1", 3_300_000, 4)
	if out, err := b.cli(t, "sync", "subscribe", "--schema", "OMM", "--provider-id", "publication-e2e",
		"--source-name", source, "--from", a.id, "--start", "current", "--publications", "keep"); err != nil {
		t.Fatalf("subscribe: %v\n%s", err, out)
	}

	// 1. Snapshot 1, a batch, snapshot 2.
	first := snapshot(t, "snapshot 1", 2, 4, 2)
	awaitSnapshotRows(t, a, b, source, shardsOf(first), true, 4*time.Minute, "snapshot 1")
	b.requireWindowsWhole(t, "snapshot 1, the lane's only snapshot", first)

	a.ingestOMM(t, source, "r2", 3_300_100, 2)
	status, batchResult, body := publishWindows(t, a, source, "r2", 50000, false)
	if status != http.StatusAccepted || len(windowsOf(batchResult)) != 1 {
		t.Fatalf("the batch: HTTP %d in %d window(s): %s", status, len(windowsOf(batchResult)), body)
	}
	batch := windowsOf(batchResult)
	awaitListedAvailable(t, a, b.id, "OMM.fbs", source, batch[0], 4*time.Minute)

	second := snapshot(t, "snapshot 2", 4, 6, 2)
	awaitSnapshotRows(t, a, b, source, shardsOf(second), true, 4*time.Minute, "snapshot 2")
	inUse := map[string]bool{batch[0].ShardCID: true}
	for _, window := range second {
		inUse[window.ShardCID] = true
	}
	var firstOnly []string
	for _, window := range first {
		if !inUse[window.ShardCID] {
			firstOnly = append(firstOnly, window.ShardCID)
		}
	}
	if len(firstOnly) == 0 {
		t.Fatal("every shard of snapshot 1 is also a shard of snapshot 2 or of the batch: nothing to collect")
	}
	listedFirst := 0
	for _, row := range laneRows(t, a, b.id, source, "") {
		for _, shard := range firstOnly {
			if row.ShardCID == shard {
				listedFirst++
			}
		}
	}
	if listedFirst == 0 {
		t.Fatal("the follower no longer lists a row of snapshot 1 beside snapshot 2: this test is about the rows a newer snapshot leaves")
	}
	awaitGone(t, "snapshot 1", firstOnly, fmt.Sprintf("a superseded snapshot is never collected: snapshot 2 is complete on the follower, which still lists %d row(s) of snapshot 1,", listedFirst))
	blocks := b.requireWindowsWhole(t, "snapshot 2, the newest complete snapshot, after snapshot 1 was collected", second)
	blocks += b.requireWindowsWhole(t, "the batch, after snapshot 1 was collected", batch)
	t.Logf("1. snapshot 1 collected (%d shard(s) gone); snapshot 2 (%d windows) and the batch whole: %d blocks read from the repository alone", len(firstOnly), len(second), blocks)

	// 2. Snapshot 3 arrives short of its third window.
	a.ingestOMM(t, source, "r3", 3_300_200, 2)
	if status, _, body := publishWindows(t, a, source, "", 3, false); status == http.StatusAccepted {
		t.Fatalf("snapshot 3 completed; the fault at the announcement of its third window did not fire: %s", body)
	}
	if failed := publicationAwaitLog(t, a, `Dataset publication FAILED: OMM.fbs publication-e2e/`+source+` batch "", step "`, time.Minute); !strings.HasPrefix(failed, `announce"`) {
		t.Fatalf("snapshot 3 did not fail at its announcement: %s", failed)
	}
	var landing []publicationResult
	for deadline := time.Now().Add(3 * time.Minute); ; time.Sleep(time.Second) {
		landing = landing[:0]
		rows := laneRows(t, a, b.id, source, "")
		for _, row := range rows {
			if row.Limit == 3 {
				if row.BatchCompletion == "complete" {
					t.Fatalf("the follower lists a window of the unfinished snapshot 3 as complete: %s", describeRows(rows))
				}
				landing = append(landing, publicationResult{ShardCID: row.ShardCID, IndexCID: row.IndexCID, ManifestCID: row.ManifestCID})
			}
		}
		if len(landing) == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the follower lists %d of the two announced windows of snapshot 3: %s", len(landing), describeRows(rows))
		}
	}
	// Four more collections run with snapshot 3 two thirds landed, each set
	// off by garbage.
	for i := 1; i <= 4; i++ {
		before := collected()
		garbage(t)
		for deadline := time.Now().Add(time.Minute); collected() <= before; time.Sleep(time.Second) {
			if time.Now().After(deadline) {
				t.Fatalf("collection %d of four did not run within a minute of 16 KB of garbage, with snapshot 3 two thirds landed (%d before)", i, before)
			}
		}
	}
	blocks = b.requireWindowsWhole(t, "snapshot 2, while the newer snapshot 3 lacks a window", second)
	blocks += b.requireWindowsWhole(t, "the two landed windows of snapshot 3", landing)
	awaitSnapshotRows(t, a, b, source, shardsOf(second), true, time.Minute, "snapshot 2, while snapshot 3 lacks a window")
	t.Logf("2. snapshot 3 holds 2 of 3 windows: after four more collections snapshot 2 and those two windows are whole: %d blocks read from the repository alone", blocks)

	// 3. Snapshot 3 whole.
	third := snapshot(t, "snapshot 3", 3, 8, 3)
	awaitSnapshotRows(t, a, b, source, shardsOf(third), true, 4*time.Minute, "snapshot 3")
	inUse = map[string]bool{batch[0].ShardCID: true}
	for _, window := range third {
		inUse[window.ShardCID] = true
	}
	var secondOnly []string
	for _, window := range second {
		if !inUse[window.ShardCID] {
			secondOnly = append(secondOnly, window.ShardCID)
		}
	}
	if len(secondOnly) == 0 {
		t.Fatal("every shard of snapshot 2 is also a shard of snapshot 3 or of the batch: nothing to collect")
	}
	awaitGone(t, "snapshot 2", secondOnly, "snapshot 3 is complete on the follower and snapshot 2 was not collected:")
	blocks = b.requireWindowsWhole(t, "snapshot 3, the newest complete snapshot, after snapshot 2 was collected", third)
	t.Logf("3. snapshot 2 collected (%d shard(s) gone); snapshot 3 (%d windows) whole: %d blocks read from the repository alone", len(secondOnly), len(third), blocks)
}
