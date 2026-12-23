package main

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// TestPublicationKeepAllWindowOrderRealDaemons: a keep-all lane's current
// batch is its newest one, however many windows an older batch has (stack
// #3796).
//
// A window's FEED_SEQUENCE counts the windows of its own batch. host-01's
// 1.2.31 ordered a lane's batches by it before their publication time, so the
// one batch of 2026-12-19 that had a second window stayed current for days:
// every newer one-window batch counted as older, the retention pass released
// its pins as it landed, and Kubo's garbage collection removed its files. The
// console was left with the catalog of 2026-12-19.
//
// Two real daemons, a producer and a keep-all follower whose Kubo collects
// every three seconds, on a lane followed with --publications keep and one
// with --publications only:
//
//   - the first batch is published in one window, then again with more records
//     in two; four one-window batches follow;
//   - the newest batch's files stay whole in the follower's repository through
//     collections that remove the first batch's, and the follower lists it as
//     available;
//   - the follower still holds the records of every batch.
func TestPublicationKeepAllWindowOrderRealDaemons(t *testing.T) {
	if os.Getenv("SDN_E2E_PUBLICATION") != "1" {
		t.Skip("set SDN_E2E_PUBLICATION=1 for real daemons")
	}
	exe := publicationBinary(t)
	a := newPublicationDaemon(t, exe, "window-order-producer", "", "", "keep-all")
	a.start(t)
	b := newPublicationDaemon(t, exe, "window-order-follower", a.address, a.id, "keep-all")
	b.startWithKuboGC(t)
	time.Sleep(3 * time.Second)

	const chunk, records = 1000, 600
	publications := []string{"keep", "only"}
	source := func(mode string) string { return "window-order-" + mode }
	offset := 3_200_000
	publish := func(mode, batch string, windows int) publicationResult {
		t.Helper()
		a.ingestOMM(t, source(mode), batch, offset, records)
		offset += records
		status, pub, answer := publishWindows(t, a, source(mode), batch, chunk, false)
		if status != 202 {
			t.Fatalf("publish %s %s: HTTP %d: %.512s", source(mode), batch, status, answer)
		}
		awaitRows(t, a, b.id, source(mode), batch, windows, 2*time.Minute,
			fmt.Sprintf("%s in %d window(s)", batch, windows), rowsComplete)
		return pub
	}

	first, newest := map[string]publicationResult{}, map[string]publicationResult{}
	for _, mode := range publications {
		a.ingestOMM(t, source(mode), "w1", offset, records)
		offset += records
		if out, err := b.cli(t, "sync", "subscribe", "--schema", "OMM", "--provider-id", "publication-e2e",
			"--source-name", source(mode), "--from", a.id, "--publications", mode); err != nil {
			t.Fatalf("subscribe %s: %v\n%s", source(mode), err, out)
		}
		status, pub, answer := publishWindows(t, a, source(mode), "w1", chunk, false)
		if status != 202 {
			t.Fatalf("publish %s w1: HTTP %d: %.512s", source(mode), status, answer)
		}
		awaitListedAvailable(t, a, b.id, "OMM.fbs", source(mode), pub, 2*time.Minute)
		first[mode] = publish(mode, "w1", 2)
	}
	for _, batch := range []string{"w2", "w3", "w4", "w5"} {
		// published_at is kept in whole seconds.
		time.Sleep(1100 * time.Millisecond)
		for _, mode := range publications {
			newest[mode] = publish(mode, batch, 1)
		}
	}

	// Collections run until the first batch's files are gone; the newest
	// batch's files are whole after each look and after two more collections.
	whole := func(when string) {
		t.Helper()
		for _, mode := range publications {
			for role, cid := range map[string]string{"shard": newest[mode].ShardCID, "index": newest[mode].IndexCID, "manifest": newest[mode].ManifestCID} {
				if !b.kuboHolds(cid) {
					t.Fatalf("%s: the newest batch's %s %s of lane %s left the follower's repository", when, role, cid, source(mode))
				}
				b.kuboBlocks(t, cid)
			}
			awaitListedAvailable(t, a, b.id, "OMM.fbs", source(mode), newest[mode], 10*time.Second)
		}
	}
	collected := func() bool {
		for _, mode := range publications {
			if b.kuboHolds(first[mode].ShardCID) {
				return false
			}
		}
		return true
	}
	// Garbage for a collection to find: without any the next one waits.
	garbage := b.kuboAdd(t, []byte(strings.Repeat("window order ", 20_000)), false)
	for deadline := time.Now().Add(2 * time.Minute); !collected() || b.kuboHolds(garbage); time.Sleep(time.Second) {
		whole("while the older batches are collected")
		if time.Now().After(deadline) {
			t.Fatalf("after %d collections the first batch's files are still in the follower's repository: an older batch is taken for the lane's current one", b.kuboGCRuns())
		}
	}
	whole("after the older batches were collected")

	for _, mode := range publications {
		b.requireRecords(t, "OMM.fbs", source(mode), a.scan(t, "OMM.fbs", source(mode)))
		if line := "OMM.fbs publication-e2e/" + source(mode) + ": keeping every pull; batch w5 is current"; !strings.Contains(readFileString(b.logPath), line) {
			t.Fatalf("the follower's log has no line %q", line)
		}
	}
}
