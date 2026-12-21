package main

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
)

// TestPublication1240NoBackwardWalkAndUnifiedCountsRealDaemons proves items 2
// and 3 of DigitalArsenal/spacedatanetwork-stack#1240 between two real daemons:
//
//   - Item 2: On a replace-current lane subscribed with --publications keep,
//     stored-$PNM catch-up after restart does not walk backwards through older
//     un-held historical $PNM announcements (b1..b3 published before b4), and
//     a re-announced older batch (b1) is rejected before fetching or importing
//     its shard.
//   - Item 3: Records imported from a producer's signed publication whose index
//     carries ContentKeyID:"public" / ProducerPublicKey:"public" unify onto the
//     same tag instance (pkey="", ckey="") as the followed stream;
//     FollowLaneBatchCounts and LaneCurrentBatch report exact distinct record
//     counts without double-counting, including when legacy split pkey="public"
//     tag instances already exist in the store.
func TestPublication1240NoBackwardWalkAndUnifiedCountsRealDaemons(t *testing.T) {
	if os.Getenv("SDN_E2E_PUBLICATION") != "1" {
		t.Skip("set SDN_E2E_PUBLICATION=1 for real daemons")
	}
	exe := publicationBinary(t)
	a := newPublicationDaemon(t, exe, "p1240-producer", "", "", "keep-all")
	a.start(t)
	b := newPublicationDaemon(t, exe, "p1240-follower", a.address, a.id, "replace-current")
	b.start(t)
	time.Sleep(2 * time.Second)

	const (
		provider = "publication-e2e"
		source   = "no-backwalk-1240"
		records  = 16
	)

	// Publish two historical batches while b is connected and trusts a, but
	// does NOT yet subscribe to the lane: b stores their $PNMs in PNM.fbs
	// without holding their manifests in Kubo or sdn_dataset_shard_publications.
	var olderPubs []publicationResult
	for i, batch := range []string{"b1", "b2"} {
		a.ingestOMM(t, source, batch, 3_400_000+i*100, records)
		olderPubs = append(olderPubs, a.publish(t, "OMM.fbs", source, batch))
		time.Sleep(1100 * time.Millisecond)
	}
	// Wait until b has observed at least one unsubscribed refusal for the lane
	// (confirming gossip delivery of the historical $PNMs).
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(500 * time.Millisecond) {
		logText := readFileString(b.logPath)
		if strings.Contains(logText, "does not subscribe to that lane") && strings.Contains(logText, "/"+source) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("follower did not record unsubscribed PNM delivery for %s:\n%s", source, tailString(logText, 25))
		}
	}

	// Store batch b4 on the producer with ContentKeyID:"public" (the exact tag
	// shape ingest/runner.go writes on host-02, which normalizeSourceTags
	// copies into ProducerPublicKey:"public" inside the exported shard index).
	a.stop(t)
	validator, err := sds.NewValidator(nil)
	if err != nil {
		t.Fatalf("NewValidator: %v", err)
	}
	aStore, err := storage.NewFlatSQLStore(a.store, validator, storage.WithDeferredBootRebuilds())
	if err != nil {
		t.Fatalf("open producer store: %v", err)
	}
	b4Records := make([][]byte, 0, records)
	for i := 0; i < records; i++ {
		frame := sds.NewOMMBuilder().
			WithNoradCatID(uint32(1000000 + 3_400_400 + i)).
			WithObjectName(fmt.Sprintf("SYNTHETIC-1240-%04d", i)).
			WithEpoch("2026-01-01T00:00:00Z").
			WithEpochTimestamp(1767225600).
			WithMeanMotion(15.5).
			Build()
		b4Records = append(b4Records, frame[4:])
	}
	if _, err := aStore.StoreBatchWithSourceTags("OMM.fbs", b4Records, a.id, nil, storage.SourceTags{
		ProviderID:     provider,
		SourceName:     source,
		BatchID:        "b4",
		ContentKeyID:   "public",
		ProducerPeerID: a.id,
	}); err != nil {
		_ = aStore.Close()
		t.Fatalf("store b4 with ContentKeyID=public on producer: %v", err)
	}
	if err := aStore.Close(); err != nil {
		t.Fatalf("close producer store: %v", err)
	}
	a.start(t)
	time.Sleep(time.Second)

	// Subscribe with --publications keep: this reconnects b to a immediately
	// and starts the followed stream on b4 (which a already holds) while
	// b1..b3 sit un-held in b's PNM.fbs. Then publish b4 so b receives b4's
	// signed PNM live (whose index carries ContentKeyID:"public" /
	// ProducerPublicKey:"public") while followedBatchSuperseded prevents
	// catch-up from walking back into b3.
	if out, err := b.cli(t, "sync", "subscribe", "--schema", "OMM", "--provider-id", provider,
		"--source-name", source, "--from", a.id, "--start", "current", "--publications", "keep"); err != nil {
		t.Fatalf("subscribe: %v\n%s", err, out)
	}
	wantB4 := a.scanBatch(t, "OMM.fbs", source, "b4")
	if len(wantB4) != records {
		t.Fatalf("producer b4 has %d records, want %d", len(wantB4), records)
	}
	for deadline := time.Now().Add(time.Minute); !reflect.DeepEqual(b.scanBatch(t, "OMM.fbs", source, "b4"), wantB4); time.Sleep(500 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("follower stream did not hold b4's %d records", records)
		}
	}
	pub4 := a.publish(t, "OMM.fbs", source, "b4")
	awaitListedAvailable(t, a, b.id, "OMM.fbs", source, pub4, 2*time.Minute)
	if got := b.scan(t, "OMM.fbs", source); !reflect.DeepEqual(got, wantB4) {
		t.Fatalf("follower holds %d total records on %s after b4 materialized, want only b4's %d", len(got), source, len(wantB4))
	}

	// Verify Item 3 directly against the follower's real format-5 store:
	// 1. PNM import unified onto pkey="" / ckey="" (matching follow.go).
	// 2. FollowLaneBatchCounts and LaneCurrentBatch return exact 16 (not 32).
	// 3. Even if legacy split pkey="public" tags already exist on the store
	//    (host-01 pre-upgrade state), FollowLaneBatchCounts and LaneCurrentBatch
	//    still report exact distinct record count 16.
	b.stop(t)
	bStore, err := storage.NewFlatSQLStore(b.store, validator, storage.WithDeferredBootRebuilds())
	if err != nil {
		t.Fatalf("open follower store: %v", err)
	}
	counts, err := bStore.FollowLaneBatchCounts("OMM.fbs", provider, source, a.id)
	if err != nil {
		_ = bStore.Close()
		t.Fatalf("FollowLaneBatchCounts: %v", err)
	}
	if counts["b4"] != records {
		_ = bStore.Close()
		t.Fatalf("FollowLaneBatchCounts[b4] = %d, want %d (full map: %v)", counts["b4"], records, counts)
	}
	curBatch, curRecords, err := bStore.LaneCurrentBatch(context.Background(), "OMM.fbs", provider, source)
	if err != nil {
		_ = bStore.Close()
		t.Fatalf("LaneCurrentBatch: %v", err)
	}
	if curBatch != "b4" || curRecords != records {
		_ = bStore.Close()
		t.Fatalf("LaneCurrentBatch = (%q, %d), want (\"b4\", %d)", curBatch, curRecords, records)
	}
	cids, err := bStore.FollowLaneBatchCIDs("OMM.fbs", provider, source, "b4", a.id)
	if err != nil {
		_ = bStore.Close()
		t.Fatalf("FollowLaneBatchCIDs: %v", err)
	}
	if len(cids) != records {
		_ = bStore.Close()
		t.Fatalf("FollowLaneBatchCIDs returned %d CIDs, want %d", len(cids), records)
	}
	summary, err := bStore.DataSummary()
	if err != nil {
		_ = bStore.Close()
		t.Fatalf("DataSummary: %v", err)
	}
	b4SummaryRows := 0
	for _, src := range summary.Sources {
		if src.SchemaName == "OMM.fbs" && src.ProviderID == provider && src.SourceName == source && src.BatchID == "b4" {
			b4SummaryRows++
			if src.ProducerPublicKey != "" {
				_ = bStore.Close()
				t.Fatalf("DataSummary split row for b4: ProducerPublicKey=%q (records=%d), want empty", src.ProducerPublicKey, src.Count)
			}
			if src.Count != records {
				_ = bStore.Close()
				t.Fatalf("DataSummary b4 Count=%d, want %d", src.Count, records)
			}
		}
	}
	if b4SummaryRows != 1 {
		_ = bStore.Close()
		t.Fatalf("DataSummary had %d rows for b4, want 1 unified row", b4SummaryRows)
	}
	for _, cid := range cids {
		tag, err := bStore.GetSourceTags("OMM.fbs", cid)
		if err != nil {
			_ = bStore.Close()
			t.Fatalf("GetSourceTags(%s): %v", cid, err)
		}
		if tag.ProducerPublicKey != "" || tag.ContentKeyID != "" {
			_ = bStore.Close()
			t.Fatalf("record %s split with ProducerPublicKey=%q ContentKeyID=%q, want empty", cid, tag.ProducerPublicKey, tag.ContentKeyID)
		}
	}
	// Inject legacy split pkey="public" tags on 4 existing CIDs and confirm
	// FollowLaneBatchCounts and LaneCurrentBatch still return exact 16.
	for _, cid := range cids[:4] {
		if err := bStore.UpsertSourceTags("OMM.fbs", cid, storage.SourceTags{
			ProviderID:        provider,
			SourceName:        source,
			BatchID:           "b4",
			ContentKeyID:      "public",
			ProducerPeerID:    a.id,
			ProducerPublicKey: "public",
		}); err != nil {
			_ = bStore.Close()
			t.Fatalf("UpsertSourceTags legacy split row: %v", err)
		}
	}
	splitCounts, err := bStore.FollowLaneBatchCounts("OMM.fbs", provider, source, a.id)
	if err != nil {
		_ = bStore.Close()
		t.Fatalf("FollowLaneBatchCounts (legacy split): %v", err)
	}
	if splitCounts["b4"] != records {
		_ = bStore.Close()
		t.Fatalf("FollowLaneBatchCounts with legacy split rows = %d, want %d", splitCounts["b4"], records)
	}
	_, splitCurrentRecords, err := bStore.LaneCurrentBatch(context.Background(), "OMM.fbs", provider, source)
	if err != nil {
		_ = bStore.Close()
		t.Fatalf("LaneCurrentBatch (legacy split): %v", err)
	}
	if splitCurrentRecords != records {
		_ = bStore.Close()
		t.Fatalf("LaneCurrentBatch with legacy split rows = %d, want %d", splitCurrentRecords, records)
	}
	if err := bStore.Close(); err != nil {
		t.Fatalf("close follower store: %v", err)
	}

	// Verify Item 2 across restart + live re-announcement of older batch b1:
	// startup stored-$PNM catch-up sees b1..b4 in PNM.fbs, must NOT walk
	// backwards to import b1..b3, and live re-announcement of b1 must be
	// refused by BatchSuperseded before importing its shard.
	mark := len(readFileString(b.logPath))
	b.start(t)
	time.Sleep(5 * time.Second)
	a.publishMode(t, "OMM.fbs", source, "b1", true)
	time.Sleep(4 * time.Second)

	afterLog := readFileString(b.logPath)[mark:]
	for i, older := range olderPubs {
		if strings.Contains(afterLog, "Materialized trusted dataset update") && strings.Contains(afterLog, "manifest="+older.ManifestCID) {
			t.Fatalf("follower walked backwards and materialized older batch b%d (manifest %s):\n%s", i+1, older.ManifestCID, afterLog)
		}
		if got := b.scanBatch(t, "OMM.fbs", source, fmt.Sprintf("b%d", i+1)); len(got) != 0 {
			t.Fatalf("follower holds %d records of superseded older batch b%d, want 0", len(got), i+1)
		}
	}
	if got := b.scan(t, "OMM.fbs", source); !reflect.DeepEqual(got, wantB4) {
		t.Fatalf("follower holds %d total records on %s, want only b4's %d", len(got), source, len(wantB4))
	}
	awaitListedAvailable(t, a, b.id, "OMM.fbs", source, pub4, time.Minute)
	t.Logf("PASS #1240 real-daemon E2E: zero backward walk across restart + live b1 replay, unified pkey=\"\"/ckey=\"\", exact distinct counts (%d) with and without legacy split rows", records)
}
