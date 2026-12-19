package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/storage"
	"github.com/spacedatanetwork/sdn-server/internal/syncwire"
)

// laneRows is what target lists (list-published) of the lane's batch, asked
// through caller's relay, in window order. batch "" is the lane's
// publications of the whole lane.
func laneRows(t *testing.T, caller *publicationDaemon, targetPeerID, source, batch string) []syncwire.Segment {
	t.Helper()
	var rows []syncwire.Segment
	for _, seg := range caller.listPublishedFrom(t, targetPeerID, "OMM.fbs", source) {
		if seg.BatchID == batch {
			rows = append(rows, seg)
		}
	}
	for i := range rows {
		for j := i + 1; j < len(rows); j++ {
			if rows[j].Offset < rows[i].Offset {
				rows[i], rows[j] = rows[j], rows[i]
			}
		}
	}
	return rows
}

func describeRows(rows []syncwire.Segment) string {
	var out []string
	for _, row := range rows {
		out = append(out, fmt.Sprintf("{offset=%d records=%d manifest=%s availability=%s completion=%q revision=%q total=%d}",
			row.Offset, row.RecordCount, row.ManifestCID, row.Availability, row.BatchCompletion, row.BatchRevision, row.BatchTotalRecords))
	}
	return "[" + strings.Join(out, " ") + "]"
}

// awaitRows waits until target lists exactly want available rows of the
// lane's batch and accept holds of them.
func awaitRows(t *testing.T, caller *publicationDaemon, targetPeerID, source, batch string, want int, budget time.Duration, what string, accept func([]syncwire.Segment) bool) []syncwire.Segment {
	t.Helper()
	deadline := time.Now().Add(budget)
	for {
		rows := laneRows(t, caller, targetPeerID, source, batch)
		available := 0
		for _, row := range rows {
			if row.Availability == "available" {
				available++
			}
		}
		if len(rows) == want && available == want && accept(rows) {
			return rows
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: within %s the node listed %d row(s) of %s batch %q, want %d: %s", what, budget, len(rows), source, batch, want, describeRows(rows))
		}
		time.Sleep(time.Second)
	}
}

func rowsWithoutCompletion(rows []syncwire.Segment) bool {
	for _, row := range rows {
		if row.BatchCompletion != "" || row.BatchRevision != "" || row.BatchTotalRecords != 0 {
			return false
		}
	}
	return true
}

// requireProducersCompletion checks that the follower's rows of a batch
// carry the completion the producer's rows carry: every row complete, one
// revision, the same total, the same windows.
func requireProducersCompletion(t *testing.T, what string, producer, follower []syncwire.Segment, records int64) {
	t.Helper()
	if len(producer) == 0 || len(producer) != len(follower) {
		t.Fatalf("%s: the producer lists %d row(s) and the follower %d: %s / %s", what, len(producer), len(follower), describeRows(producer), describeRows(follower))
	}
	revision := producer[0].BatchRevision
	for i := range producer {
		p, f := producer[i], follower[i]
		if p.BatchCompletion != "complete" || p.BatchRevision == "" || p.BatchRevision != revision || p.BatchTotalRecords != records {
			t.Fatalf("%s: the producer's row %d is not of one complete revision of %d records: %s", what, i, records, describeRows(producer))
		}
		if f.ManifestCID != p.ManifestCID || f.ShardCID != p.ShardCID || f.IndexCID != p.IndexCID || f.Offset != p.Offset || f.RecordCount != p.RecordCount {
			t.Fatalf("%s: row %d differs: producer %s, follower %s", what, i, describeRows(producer[i:i+1]), describeRows(follower[i:i+1]))
		}
		if f.BatchCompletion != p.BatchCompletion || f.BatchRevision != p.BatchRevision || f.BatchTotalRecords != p.BatchTotalRecords {
			t.Fatalf("%s: the follower's row %d does not carry the producer's completion: producer %s, follower %s", what, i, describeRows(producer[i:i+1]), describeRows(follower[i:i+1]))
		}
	}
}

func rowsComplete(rows []syncwire.Segment) bool {
	for _, row := range rows {
		if row.BatchCompletion != "complete" {
			return false
		}
	}
	return true
}

// publishWindows publishes the lane's batch (the whole lane when batch is
// "") in windows of chunk records and answers the HTTP status and result.
func publishWindows(t *testing.T, d *publicationDaemon, source, batch string, chunk int, existing bool) (int, publicationResult, string) {
	t.Helper()
	request := map[string]any{"schema": "OMM.fbs", "providerId": "publication-e2e", "sourceName": source, "chunkSize": chunk}
	if batch != "" {
		request["batchId"] = batch
	} else {
		request["fullCatalog"] = true
	}
	if existing {
		request["announceExisting"] = true
	}
	body, _ := json.Marshal(request)
	status, answer := postStatus(t, d, "POST", "/api/v1/admin/dataset-updates/publish", body)
	var result publicationResult
	if status == http.StatusAccepted {
		if err := json.Unmarshal([]byte(answer), &result); err != nil {
			t.Fatalf("publication answer: %v: %s", err, answer)
		}
	}
	return status, result, answer
}

// TestPublicationFollowerCompletionRealDaemons: a node that follows a
// producer lists the publications it imported with the completion the
// producer states for them (stack issue 1534).
//
// A reader that takes a snapshot only from rows whose BATCH_COMPLETION is
// "complete" and that carry a BATCH_REVISION and a BATCH_TOTAL_RECORDS (the
// console's SDN-AP catalog reader) found none on a follower: only the
// producer's publish path wrote the completion. Three cases, between a
// producer A and a follower B that trusts it:
//
//  1. The completion is the producer's statement, not a guess. A publishes
//     one window and is held before it records its completion
//     (SDN_E2E_PUBLICATION_COMPLETION_HOLD). B has imported the window and
//     lists it, and neither node lists a completion. When A records it, B's
//     row carries A's three columns.
//  2. A snapshot of several windows is complete on B only when B holds
//     every window. (The real SDN-AP products snapshot is about 875 MB, in
//     windows of 64 MiB; here a window is two records.) A's first
//     publication of the whole lane, three windows, fails at the
//     announcement of the third (SDN_E2E_PUBLICATION_FAULT): B holds two,
//     and A states no completion. B is stopped, and A publishes the snapshot
//     whole: A lists three rows of one complete revision. B, started again,
//     holds two of the three and lists them without a completion, saying
//     which revision it waits for. A announces its publications again, B
//     imports the third window, and its three rows carry A's revision and
//     total.
//  3. The stored-$PNM catch-up takes a lane's snapshot as well as its batch.
//     A publishes the whole lane (a publication with no batch, in three
//     windows) and then one batch of it, before B subscribes. B, subscribing
//     afterwards, lists the three snapshot rows and the batch row, each with
//     A's completion. (The catch-up kept one "newest batch" for a lane: of
//     these it imported the batch alone.)
func TestPublicationFollowerCompletionRealDaemons(t *testing.T) {
	if os.Getenv("SDN_E2E_PUBLICATION") != "1" {
		t.Skip("set SDN_E2E_PUBLICATION=1 for real daemons")
	}
	exe := publicationBinary(t)
	const hold = 40 * time.Second
	a := newPublicationDaemon(t, exe, "completion-producer", "", "", "keep-all")
	a.env = append(a.env, "SDN_E2E_PUBLICATION_COMPLETION_HOLD="+hold.String(), "SDN_E2E_PUBLICATION_FAULT=announce@3")
	a.start(t)
	b := newPublicationDaemon(t, exe, "completion-follower", a.address, a.id, "keep-all")
	b.start(t)
	time.Sleep(3 * time.Second)
	subscribe := func(t *testing.T, source string) {
		t.Helper()
		if out, err := b.cli(t, "sync", "subscribe", "--schema", "OMM", "--provider-id", "publication-e2e",
			"--source-name", source, "--from", a.id, "--publications", "only"); err != nil {
			t.Fatalf("subscribe %s: %v\n%s", source, err, out)
		}
	}

	// Each case runs whatever the one before it found, so a node without the
	// change fails every case it should and not only the first.

	// 1. One window; the producer's completion is held.
	t.Run("the completion is the producer's statement", func(t *testing.T) {
		subscribe(t, "stated")
		a.ingestOMMCIDs(t, "stated", "s1", 910_000, 64)
		answer := publishInBackground(a, "stated", "s1")
		publicationAwaitLog(t, a, `SDN_E2E_PUBLICATION_COMPLETION_HOLD: the publication of OMM.fbs publication-e2e/stated batch "s1" is held`, time.Minute)
		held := awaitRows(t, a, b.id, "stated", "s1", 1, hold-5*time.Second, "while the producer's completion is held, the follower", rowsWithoutCompletion)
		if producer := laneRows(t, b, a.id, "stated", "s1"); len(producer) != 1 || !rowsWithoutCompletion(producer) {
			t.Fatalf("the producer already lists a completion while its publication is held (the hold is too short for this host): %s", describeRows(producer))
		}
		select {
		case early := <-answer:
			t.Fatalf("the held publication answered before the follower's row was read: HTTP %d %s %v", early.status, early.body, early.err)
		default:
		}
		t.Logf("held: the follower lists the window it imported without a completion, as the producer does: %s", describeRows(held))
		if done := <-answer; done.err != nil || done.status != http.StatusAccepted {
			t.Fatalf("the publication of s1: HTTP %d %s %v", done.status, done.body, done.err)
		}
		followerRows := awaitRows(t, a, b.id, "stated", "s1", 1, 2*time.Minute, "after the producer recorded its completion, the follower", rowsComplete)
		requireProducersCompletion(t, "one window", laneRows(t, b, a.id, "stated", "s1"), followerRows, 64)
		t.Logf("one window: the follower's row carries the producer's completion: %s", describeRows(followerRows))
	})

	// 2. A snapshot of three windows; the follower holds two of them for a
	// while.
	t.Run("a snapshot is complete only when every window is held", func(t *testing.T) {
		subscribe(t, "windows")
		a.ingestOMMCIDs(t, "windows", "w1", 920_000, 6)
		if status, _, body := publishWindows(t, a, "windows", "", 2, false); status == http.StatusAccepted {
			t.Fatalf("the first publication of the snapshot completed; the fault at the announcement of its third window did not fire: %s", body)
		}
		if failed := publicationAwaitLog(t, a, `Dataset publication FAILED: OMM.fbs publication-e2e/windows batch "", step "`, time.Minute); !strings.HasPrefix(failed, `announce"`) {
			t.Fatalf("the first publication of the snapshot did not fail at its announcement: %s", failed)
		}
		two := awaitRows(t, a, b.id, "windows", "", 2, 2*time.Minute, "after the producer announced two of three windows, the follower", rowsWithoutCompletion)
		t.Logf("two of three windows announced: the follower lists %s", describeRows(two))
		b.stop(t)
		status, whole, body := publishWindows(t, a, "windows", "", 2, false)
		if status != http.StatusAccepted || whole.RecordCount != 6 || len(whole.Publications) != 3 {
			t.Fatalf("the publication of the whole snapshot: HTTP %d, %d records in %d window(s): %s", status, whole.RecordCount, len(whole.Publications), body)
		}
		mark := len(readFileString(b.logPath))
		b.start(t)
		producerRows := awaitRows(t, b, a.id, "windows", "", 3, time.Minute, "the producer", rowsComplete)
		waits := publicationAwaitLogFrom(t, b, mark, `states for OMM.fbs publication-e2e/windows batch "" is not recorded yet: `, 3*time.Minute)
		if !strings.Contains(waits, "1 of the 3 window(s) of revision "+producerRows[0].BatchRevision) {
			t.Fatalf("the follower waits for something else than the third window of the producer's revision %s: %s", producerRows[0].BatchRevision, waits)
		}
		partial := awaitRows(t, a, b.id, "windows", "", 2, time.Minute, "holding two of the three windows of a snapshot the producer states complete, the follower", rowsWithoutCompletion)
		t.Logf("two of three windows held: the follower lists no completion (%s): %s", waits, describeRows(partial))
		if status, announced, body := publishWindows(t, a, "windows", "", 2, true); status != http.StatusAccepted || announced.RecordCount != 6 {
			t.Fatalf("the announcement of the lane's existing publications: HTTP %d: %s", status, body)
		}
		followerRows := awaitRows(t, a, b.id, "windows", "", 3, 3*time.Minute, "holding every window, the follower", rowsComplete)
		requireProducersCompletion(t, "a snapshot of three windows", laneRows(t, b, a.id, "windows", ""), followerRows, 6)
		t.Logf("three windows: the follower's rows carry the producer's completion: %s", describeRows(followerRows))
	})

	// 3. A lane subscribed after its snapshot and its batch were announced.
	t.Run("the catch-up takes the snapshot and the batch", func(t *testing.T) {
		a.ingestOMMCIDs(t, "late", "d0", 930_000, 3)
		a.ingestOMMCIDs(t, "late", "d1", 940_000, 3)
		status, snapshot, body := publishWindows(t, a, "late", "", 2, false)
		if status != http.StatusAccepted || snapshot.RecordCount != 6 || len(snapshot.Publications) != 3 {
			t.Fatalf("the publication of the whole lane: HTTP %d, %d records in %d window(s): %s", status, snapshot.RecordCount, len(snapshot.Publications), body)
		}
		daily := a.publish(t, "OMM.fbs", "late", "d1")
		if daily.RecordCount != 3 {
			t.Fatalf("the publication of d1 answered %d records", daily.RecordCount)
		}
		// B holds the announcements (it is connected and trusts A) and imports
		// neither publication: it does not subscribe to the lane.
		time.Sleep(5 * time.Second)
		if rows := a.listPublishedFrom(t, b.id, "OMM.fbs", "late"); len(rows) != 0 {
			t.Fatalf("the follower lists a lane it does not subscribe to: %s", describeRows(rows))
		}
		subscribe(t, "late")
		// Listed first, whatever their completion: the catch-up imported both.
		listed := func([]syncwire.Segment) bool { return true }
		awaitRows(t, a, b.id, "late", "d1", 1, 3*time.Minute, "subscribed after the announcements, the follower's batch", listed)
		awaitRows(t, a, b.id, "late", "", 3, 3*time.Minute, "subscribed after the announcements, the follower's snapshot", listed)
		batchRows := awaitRows(t, a, b.id, "late", "d1", 1, 2*time.Minute, "subscribed after the announcements, the follower's batch", rowsComplete)
		requireProducersCompletion(t, "catch-up, batch", laneRows(t, b, a.id, "late", "d1"), batchRows, 3)
		snapshotRows := awaitRows(t, a, b.id, "late", "", 3, 2*time.Minute, "subscribed after the announcements, the follower's snapshot", rowsComplete)
		requireProducersCompletion(t, "catch-up, snapshot", laneRows(t, b, a.id, "late", ""), snapshotRows, 6)
		t.Logf("catch-up: the follower lists the snapshot %s and the batch %s", describeRows(snapshotRows), describeRows(batchRows))
	})
	a.requireAlive(t)
	b.requireAlive(t)
}

// awaitEitherLog waits for the first line after offset in d's log that
// holds want or bad, and answers whether it held want, and the line.
func awaitEitherLog(t *testing.T, d *publicationDaemon, offset int, want, bad string, budget time.Duration) (bool, string) {
	t.Helper()
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) {
		text := readFileString(d.logPath)
		if offset < len(text) {
			for _, line := range strings.Split(text[offset:], "\n") {
				if strings.Contains(line, want) {
					return true, line
				}
				if strings.Contains(line, bad) {
					return false, line
				}
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("neither %q nor %q in %s within %s", want, bad, d.logPath, budget)
	return false, ""
}

// TestPublicationFollowerRevisionRealDaemons: a follower lists, of a batch
// its producer published again as a larger revision in more windows, the
// producer's newest publication of every window (stack issue 3101).
//
// host-01 listed, of a batch host-02 published again when it grew from
// 33,058 to 66,114 records (windows of 50,000), the first publication of
// window 0 beside the second publication of window 50,000. The stored-$PNM
// catch-up replays a batch's windows newest first, and the first
// publication of window 0, read last, was written over the second. No
// reader could assemble either revision whole. Here a window is four
// records. A producer A publishes batch g1 of a lane with three records in
// one window, then with six in two, on two lanes. One follower B, restarted
// once, lists exactly A's two rows of each lane, with A's completion:
//
//  1. lane regrown: B imported both publications as they were announced,
//     then restarted. The catch-up reads the first publication of window 0
//     again, and no row names it (host-01's 11:14Z and 11:49Z).
//  2. lane late-grown: B subscribes only after both were announced (and
//     after the restart). The catch-up imports them, the first publication
//     of window 0 last.
//
// One catch-up run, the one the second subscription starts, reads both.
func TestPublicationFollowerRevisionRealDaemons(t *testing.T) {
	if os.Getenv("SDN_E2E_PUBLICATION") != "1" {
		t.Skip("set SDN_E2E_PUBLICATION=1 for real daemons")
	}
	exe := publicationBinary(t)
	a := newPublicationDaemon(t, exe, "revision-producer", "", "", "keep-all")
	a.start(t)
	b := newPublicationDaemon(t, exe, "revision-follower", a.address, a.id, "keep-all")
	b.start(t)
	time.Sleep(3 * time.Second)
	subscribe := func(t *testing.T, source string) {
		t.Helper()
		if out, err := b.cli(t, "sync", "subscribe", "--schema", "OMM", "--provider-id", "publication-e2e",
			"--source-name", source, "--from", a.id, "--publications", "only"); err != nil {
			t.Fatalf("subscribe %s: %v\n%s", source, err, out)
		}
	}
	// grow publishes batch g1 of the lane with three records in one window,
	// runs between, and publishes it with three more in two windows, a
	// second later (a row keeps its publication's second). It answers the
	// manifest of the first publication.
	grow := func(t *testing.T, source string, base int, between func()) string {
		t.Helper()
		a.ingestOMMCIDs(t, source, "g1", base, 3)
		status, first, body := publishWindows(t, a, source, "g1", 4, false)
		if status != http.StatusAccepted || first.RecordCount != 3 || len(first.Publications) != 1 {
			t.Fatalf("the first publication of g1: HTTP %d, %d records in %d window(s): %s", status, first.RecordCount, len(first.Publications), body)
		}
		between()
		time.Sleep(1100 * time.Millisecond)
		a.ingestOMMCIDs(t, source, "g1", base+3, 3)
		status, second, body := publishWindows(t, a, source, "g1", 4, false)
		if status != http.StatusAccepted || second.RecordCount != 6 || len(second.Publications) != 2 {
			t.Fatalf("the second publication of g1: HTTP %d, %d records in %d window(s): %s", status, second.RecordCount, len(second.Publications), body)
		}
		return first.Publications[0].ManifestCID
	}
	// requireNewest waits for B's outcome for the first publication of
	// window 0 after mark, then checks B lists exactly A's rows.
	requireNewest := func(t *testing.T, source, first string, mark int, what string) {
		t.Helper()
		skipped, line := awaitEitherLog(t, b, mark, storage.ErrDatasetPublicationSuperseded.Error()+": manifest "+first, "manifest="+first, 2*time.Minute)
		if !skipped {
			t.Fatalf("%s: the follower wrote the first publication of window 0 over the second: %s", what, line)
		}
		producer := awaitRows(t, b, a.id, source, "g1", 2, time.Minute, "the producer", rowsComplete)
		follower := awaitRows(t, a, b.id, source, "g1", 2, 2*time.Minute, what+", the follower", rowsComplete)
		requireProducersCompletion(t, what, producer, follower, 6)
		t.Logf("%s: the follower lists the producer's rows: %s", what, describeRows(follower))
	}

	subscribe(t, "regrown")
	regrown := grow(t, "regrown", 960_000, func() {
		awaitRows(t, a, b.id, "regrown", "g1", 1, 2*time.Minute, "after the first publication, the follower", rowsComplete)
	})
	live := awaitRows(t, a, b.id, "regrown", "g1", 2, 2*time.Minute, "after the second publication, the follower", rowsComplete)
	requireProducersCompletion(t, "before the restart", laneRows(t, b, a.id, "regrown", "g1"), live, 6)
	// B, connected and trusting A, holds the announcements of late-grown and
	// imports neither publication: it does not subscribe to the lane.
	lateGrown := grow(t, "late-grown", 970_000, func() {})
	b.stop(t)
	mark := len(readFileString(b.logPath))
	b.start(t)
	subscribe(t, "late-grown")
	t.Run("after a restart", func(t *testing.T) {
		requireNewest(t, "regrown", regrown, mark, "after a restart")
	})
	t.Run("subscribed after both publications", func(t *testing.T) {
		requireNewest(t, "late-grown", lateGrown, mark, "subscribed late")
	})
	a.requireAlive(t)
	b.requireAlive(t)
}
