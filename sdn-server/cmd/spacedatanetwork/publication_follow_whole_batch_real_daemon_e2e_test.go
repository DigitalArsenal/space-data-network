package main

import (
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

// TestPublicationFollowWholeBatchRealDaemons: a replace-current follower
// makes a new batch current only once it holds the whole batch, and serves
// the complete batch it holds until then (stack #2888).
//
// The catalog publisher sends a catalog index of 33,119 records to its node
// 4,000 records at a time, over minutes, and the records it carries over
// from the batch before are tagged to the new batch in place, so the
// followed stream is quiet and states the new batch at each step. host-01
// made the first 4,000 records current and removed the 29,119 records of the
// complete batch it held, then filled the new batch over 20 to 30 minutes;
// a newer batch could arrive before that one filled.
//
// Here the producer holds w1, 33,119 records, and states it complete (it
// published it). w2 then arrives in pages of 4,000, the first with 300 new
// records; before it fills, w3 arrives the same way and fills. The receiver
// keeps w1 whole and current throughout, removes what only w2 held once the
// producer moves on to w3, waits while w3 is stored whole but not yet stated
// complete, and makes w3 current once the producer states it complete with
// 33,119 records (it published it), removing the 300 records only w1 held.
//
// The publisher's pages go through its node's local publish lane, which
// closed a page's connection at a five-minute write deadline while the page
// waited on the store under load ("socket hang up"), leaving part of a
// batch: the lane sets no read or write deadline.
func TestPublicationFollowWholeBatchRealDaemons(t *testing.T) {
	if os.Getenv("SDN_E2E_PUBLICATION") != "1" {
		t.Skip("set SDN_E2E_PUBLICATION=1 for real daemons")
	}
	if lane := newLocalPublishServer(http.NewServeMux()); lane.WriteTimeout != 0 || lane.ReadTimeout != 0 || lane.ReadHeaderTimeout == 0 {
		t.Fatalf("the local publish lane's deadlines: write %s, read %s, header %s; want no write or read deadline, a header bound",
			lane.WriteTimeout, lane.ReadTimeout, lane.ReadHeaderTimeout)
	}
	exe := publicationBinary(t)
	a := newPublicationDaemon(t, exe, "whole-producer", "", "", "keep-all")
	a.start(t)
	b := newPublicationDaemon(t, exe, "whole-receiver", a.address, a.id, "replace-current")
	b.start(t)
	time.Sleep(3 * time.Second)

	const source, total, page = "wb-index", 33_119, 4_000
	held := ommFrames(500_000, total) // w1
	carried := held[300:]             // what w2 and w3 carry over of w1
	sendPages := func(batch string, frames [][]byte, check func()) {
		for from := 0; from < len(frames); from += page {
			a.ingestOMMFrames(t, source, batch, from, frames[from:min(from+page, len(frames))])
			check()
		}
	}
	nothing := func() {}
	sendPages("w1", held, nothing)
	a.publish(t, "OMM.fbs", source, "w1")
	want1 := a.scanBatch(t, "OMM.fbs", source, "w1")
	if len(want1) != total {
		t.Fatalf("the producer holds %d records of w1, want %d", len(want1), total)
	}
	b.follow(t, a, "OMM", source, "")
	b.awaitRecords(t, "OMM.fbs", source, want1, 5*time.Minute)
	awaitCurrentBatch(t, b, source, "w1")

	// w1 stays whole and current on the receiver.
	keepsW1 := func() {
		t.Helper()
		if got := b.scanBatch(t, "OMM.fbs", source, "w1"); !reflect.DeepEqual(got, want1) {
			t.Fatalf("the receiver holds %d of the %d records of w1 while a new batch fills", len(got), total)
		}
		if sub := b.subscription(t, source); sub.CurrentBatch != "w1" {
			t.Fatalf("the receiver holds batch %q as current while a new batch fills; want w1", sub.CurrentBatch)
		}
	}

	// w2's first page: 300 new records and 3,700 of w1's. The receiver
	// holds what the producer has of w2 and keeps w1.
	mark := len(readFileString(b.logPath))
	w2 := append(ommFrames(600_000, 300), carried...)
	sendPages("w2", w2[:page], nothing)
	awaitLogText(t, b, mark, "batch w2 is ", 3*time.Minute)
	keepsW1()
	awaitLogText(t, b, mark, "batch w2 is not current yet: this node holds the 4000 records of it the producer lists and the producer states no complete revision of it yet; batch w1 stays current", time.Minute)
	sendPages("w2", w2[page:2*page], keepsW1)

	// w3 arrives before w2 filled: what only w2 held goes, w1 stays.
	w3 := append(ommFrames(700_000, 300), carried...)
	sendPages("w3", w3[:page], nothing)
	awaitLogText(t, b, mark, "batch w2, never current and no longer stated, removed (300 records it alone held)", 3*time.Minute)
	keepsW1()
	sendPages("w3", w3[page:], keepsW1)
	want3 := a.scanBatch(t, "OMM.fbs", source, "w3")
	if len(want3) != total {
		t.Fatalf("the producer holds %d records of w3, want %d", len(want3), total)
	}
	// Stored whole, not stated complete yet: the receiver still waits.
	awaitLogText(t, b, mark, "batch w3 is not current yet: this node holds the 33119 records of it the producer lists and the producer states no complete revision of it yet; batch w1 stays current", 3*time.Minute)
	keepsW1()
	if text := readFileString(b.logPath)[mark:]; strings.Contains(text, "batch w2 is current") || strings.Contains(text, "batch w3 is current") {
		t.Fatal("the receiver made a batch current before the producer stated it complete")
	}

	// The producer states w3 complete: w3 is current, and the records only
	// w1 held go.
	a.publish(t, "OMM.fbs", source, "w3")
	b.awaitRecords(t, "OMM.fbs", source, want3, 3*time.Minute)
	awaitCurrentBatch(t, b, source, "w3")
	awaitLogText(t, b, mark, "batch w3 is current (33119 records listed", time.Minute)
	if text := readFileString(b.logPath)[mark:]; !strings.Contains(text, "300 removed with the superseded batches; rule replace-current") {
		t.Error("making w3 current did not remove the 300 records only w1 held")
	}
}

// awaitCurrentBatch waits until d holds batch as the lane's current one.
func awaitCurrentBatch(t *testing.T, d *publicationDaemon, source, batch string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Minute)
	for sub := d.subscription(t, source); sub.CurrentBatch != batch; sub = d.subscription(t, source) {
		if time.Now().After(deadline) {
			t.Fatalf("subscription of %s: current batch %q, want %q", source, sub.CurrentBatch, batch)
		}
		time.Sleep(time.Second)
	}
}

// awaitLogText waits until d's log after mark holds text.
func awaitLogText(t *testing.T, d *publicationDaemon, mark int, text string, budget time.Duration) {
	t.Helper()
	deadline := time.Now().Add(budget)
	for !strings.Contains(readFileString(d.logPath)[mark:], text) {
		if time.Now().After(deadline) {
			t.Fatalf("the log of %s shows no %q", d.logPath, text)
		}
		time.Sleep(time.Second)
	}
}
