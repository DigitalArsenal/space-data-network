package node

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/spacedatanetwork/sdn-server/internal/channels"
	"github.com/spacedatanetwork/sdn-server/internal/config"
	"github.com/spacedatanetwork/sdn-server/internal/ops"
	"github.com/spacedatanetwork/sdn-server/internal/peers"
	"github.com/spacedatanetwork/sdn-server/internal/protocol"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
	"github.com/spacedatanetwork/sdn-server/internal/syncwire"
)

// TestFollowRereadOnCompletionE2E reproduces stack #3365 with real format-5
// FlatSQL stores, real libp2p hosts over loopback TCP, a real FlatSQLSyncHandler,
// and a real replace-current followManager:
//
//   - A waiting partial batch held before BATCH_COMPLETION (total == 0) where
//     e.waiting == stmt && e.waitingHeld == own must re-read producerBatchList
//     and fetch the remaining records once BATCH_COMPLETION arrives with
//     total > own, even when no new records arrive on the followed stream
//     afterward, then make the complete batch current and supersede older ones.
//   - When the producer genuinely lists fewer records than its stated complete
//     total, the follower still waits without making the partial batch current,
//     keeps the prior batch current, and promotes the batch once the missing
//     records become available.
func TestFollowRereadOnCompletionE2E(t *testing.T) {
	t.Setenv("SDN_STORE_FORMAT", "5")

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)

	validator, err := sds.NewValidator(nil)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	producerStore, err := storage.NewFlatSQLStore(filepath.Join(root, "producer", "data"), validator)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = producerStore.Close() })

	followerDir := filepath.Join(root, "follower")
	followerStore, err := storage.NewFlatSQLStore(filepath.Join(followerDir, "data"), validator)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = followerStore.Close() })

	producerHost, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"), libp2p.DisableRelay())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = producerHost.Close() })

	followerHost, err := libp2p.New(libp2p.NoListenAddrs, libp2p.DisableRelay())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = followerHost.Close() })

	if err := followerHost.Connect(ctx, peer.AddrInfo{ID: producerHost.ID(), Addrs: producerHost.Addrs()}); err != nil {
		t.Fatal(err)
	}

	syncHandler := protocol.NewFlatSQLSyncHandler(producerStore)
	syncHandler.SetFollowTrust(func(id peer.ID) bool { return id == followerHost.ID() })
	syncHandler.Register(producerHost)

	registry := peers.NewRegistry(false, nil)
	if err := registry.AddPeer(&peers.TrustedPeer{ID: producerHost.ID(), TrustLevel: peers.Trusted}); err != nil {
		t.Fatal(err)
	}

	nodeCtx, stopNode := context.WithCancel(ctx)
	follower := &Node{
		host:                    followerHost,
		store:                   followerStore,
		validator:               validator,
		peerRegistry:            registry,
		alerts:                  ops.NewRegistry(),
		ctx:                     nodeCtx,
		cancel:                  stopNode,
		config:                  &config.Config{Storage: config.StorageConfig{Path: followerDir}},
		datasetMaterializedPNMs: make(map[string]time.Time),
		laneRetention:           func(_, _, _ string) string { return channels.RetentionReplaceCurrent },
	}
	follower.follows = newFollowManager(follower, followerDir)
	t.Cleanup(func() {
		stopNode()
		follower.wg.Wait()
	})

	type laneFixture struct {
		producerHost host.Host
		key          FollowKey
		tags         func(batch string) storage.SourceTags
	}
	newLane := func(source string) laneFixture {
		const providerID = "reread-e2e"
		return laneFixture{
			producerHost: producerHost,
			key: normalizeFollowKey(FollowKey{
				Schema:     "OMM.fbs",
				ProviderID: providerID,
				SourceName: source,
				Producer:   producerHost.ID().String(),
			}),
			tags: func(batch string) storage.SourceTags {
				return storage.SourceTags{
					ProviderID:     providerID,
					SourceName:     source,
					BatchID:        batch,
					ContentKeyID:   "public",
					ProducerPeerID: producerHost.ID().String(),
				}
			},
		}
	}

	makeOMMs := func(base uint32, n int, prefix string) ([][]byte, []string) {
		records := make([][]byte, n)
		cids := make([]string, n)
		for i := 0; i < n; i++ {
			rec := sds.NewOMMBuilder().
				WithNoradCatID(base + uint32(i)).
				WithObjectName(fmt.Sprintf("%s-%04d", prefix, i)).
				Build()
			records[i] = rec
			cids[i] = storage.ComputeCID(rec)
		}
		return records, cids
	}

	publishCompletion := func(t *testing.T, l laneFixture, batch string, statedTotal int) {
		t.Helper()
		export, err := producerStore.ExportDatasetWindow(
			filepath.Join(producerStore.DatasetPublicationOutputDir(), "OMM"),
			storage.IndexedRecordQuery{
				SchemaName:          "OMM.fbs",
				ProviderID:          l.key.ProviderID,
				SourceName:          l.key.SourceName,
				BatchID:             batch,
				Limit:               1000,
				AllowLargeResultSet: true,
			},
		)
		if err != nil {
			t.Fatalf("export %s: %v", batch, err)
		}
		pub := storage.DatasetShardPublication{
			SchemaName:   "OMM.fbs",
			ProviderID:   l.key.ProviderID,
			SourceName:   l.key.SourceName,
			BatchID:      batch,
			QueryProfile: storage.DatasetPublicationQueryProfile,
			Offset:       0,
			Limit:        export.RecordCount,
			RecordCount:  export.RecordCount,
			ByteCount:    export.ShardBytes,
			ShardCID:     export.ShardCID,
			IndexCID:     export.IndexCID,
			ShardSHA256:  export.ShardSHA256,
			IndexSHA256:  export.IndexSHA256,
			QuerySHA256:  export.QuerySHA256,
			ResultSHA256: export.ResultSHA256,
			PublishedAt:  time.Now().UTC(),
		}
		if err := producerStore.UpsertDatasetShardPublication(pub); err != nil {
			t.Fatalf("upsert publication %s: %v", batch, err)
		}
		lane := storage.DatasetPublicationLane{
			SchemaName: "OMM.fbs",
			ProviderID: l.key.ProviderID,
			SourceName: l.key.SourceName,
		}
		series := storage.DatasetPublicationSeries{
			SchemaName:  lane.SchemaName,
			ProviderID:  lane.ProviderID,
			SourceName:  lane.SourceName,
			BatchID:     batch,
			RecordCount: statedTotal,
			PublishedAt: time.Now().UTC(),
			Members: []storage.DatasetPublicationSeriesMember{
				{CID: pub.ShardCID, Role: storage.PinLedgerRoleShard},
				{CID: pub.IndexCID, Role: storage.PinLedgerRoleIndex},
			},
		}
		series.SeriesID = storage.DatasetPublicationSeriesID(lane, batch, []storage.DatasetShardPublication{pub})
		if err := producerStore.RecordDatasetPublicationSeries(series, l.producerHost.ID().String()); err != nil {
			t.Fatalf("record completion series %s: %v", batch, err)
		}
	}

	awaitBatchCurrent := func(t *testing.T, l laneFixture, wantBatch string, budget time.Duration) FollowStatus {
		t.Helper()
		deadline := time.Now().Add(budget)
		for {
			for _, st := range follower.FollowStatuses() {
				if st.FollowKey == l.key && st.CurrentBatch == wantBatch {
					return st
				}
			}
			if time.Now().After(deadline) {
				var cur string
				for _, st := range follower.FollowStatuses() {
					if st.FollowKey == l.key {
						cur = fmt.Sprintf("current=%q stated=%+v lag=%d err=%q", st.CurrentBatch, st.Stated, st.Lag, st.LastError)
					}
				}
				t.Fatalf("within %s follower did not make batch %q current (%s)", budget, wantBatch, cur)
			}
			time.Sleep(250 * time.Millisecond)
		}
	}

	t.Run("reread_when_completion_arrives_for_waiting_partial_batch", func(t *testing.T) {
		l := newLane("reread-partial")

		// w0 holds 5 older records that the follower never receives when starting
		// at w1; tagging them into w2 later tests fetchByCID over libp2p without
		// sending any record on the followed stream.
		w0Recs, w0CIDs := makeOMMs(910_000, 5, "w0")
		if _, err := producerStore.StoreBatchWithSourceTags("OMM.fbs", w0Recs, producerHost.ID().String(), nil, l.tags("w0")); err != nil {
			t.Fatal(err)
		}

		// w1 holds 10 records (r0..r4 will be superseded; r5..r9 will carry over
		// into w2) and is stated complete.
		w1Recs, w1CIDs := makeOMMs(911_000, 10, "w1")
		if _, err := producerStore.StoreBatchWithSourceTags("OMM.fbs", w1Recs, producerHost.ID().String(), nil, l.tags("w1")); err != nil {
			t.Fatal(err)
		}
		publishCompletion(t, l, "w1", 10)

		// Subscribe starting at current batch (w1) under RetentionReplaceCurrent.
		plan, err := follower.Subscribe(ctx, l.key, FollowOptions{
			Start: FollowStartCurrent,
			Rule:  channels.RetentionReplaceCurrent,
		})
		if err != nil {
			t.Fatalf("Subscribe: %v (plan=%+v)", err, plan)
		}
		awaitBatchCurrent(t, l, "w1", 30*time.Second)

		// Confirm follower holds w1 (10 records) and none of w0.
		heldW0, err := followerStore.HeldRecordBytes("OMM.fbs", w0CIDs)
		if err != nil {
			t.Fatal(err)
		}
		if len(heldW0) != 0 {
			t.Fatalf("follower unexpectedly holds %d records of w0 before w2", len(heldW0))
		}

		// Producer starts filling w2 with 10 brand-new records (no completion yet).
		w2NewRecs, w2NewCIDs := makeOMMs(912_000, 10, "w2-new")
		if _, err := producerStore.StoreBatchWithSourceTags("OMM.fbs", w2NewRecs, producerHost.ID().String(), nil, l.tags("w2")); err != nil {
			t.Fatal(err)
		}

		// Wait until the followed stream delivers the 10 new records of w2.
		deadline := time.Now().Add(20 * time.Second)
		for {
			counts, err := followerStore.FollowLaneBatchCounts("OMM.fbs", l.key.ProviderID, l.key.SourceName, producerHost.ID().String())
			if err != nil {
				t.Fatal(err)
			}
			if counts["w2"] == 10 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("follower received %d records of w2 on stream, want 10", counts["w2"])
			}
			time.Sleep(100 * time.Millisecond)
		}

		// Record the waiting partial state BEFORE BATCH_COMPLETION (total == 0)
		// with stmt matching the final 20-record count while only 10 records are
		// listed/held so far (the exact host-01 state where waiting == stmt &&
		// waitingHeld == own once the producer finishes w2).
		follower.follows.mu.Lock()
		entry := follower.follows.subs[l.key]
		st := entry.status
		follower.follows.mu.Unlock()
		if err := follower.follows.holdBatch(ctx, st, entry, producerHost.ID(), syncwire.FollowStatement{BatchID: "w2", Records: 20}, 10); err != nil {
			t.Fatalf("partial holdBatch: %v", err)
		}
		follower.follows.mu.Lock()
		gotWaiting, gotWaitingHeld, gotWaitingTotal, gotCurrent := entry.waiting, entry.waitingHeld, entry.waitingTotal, entry.current.BatchID
		follower.follows.mu.Unlock()
		if gotCurrent != "w1" {
			t.Fatalf("current batch = %q before completion, want w1", gotCurrent)
		}
		if gotWaiting != (syncwire.FollowStatement{BatchID: "w2", Records: 20}) || gotWaitingHeld != 10 || gotWaitingTotal != 0 {
			t.Fatalf("waiting state = (%+v, held=%d, total=%d), want ({BatchID:w2 Records:20}, held=10, total=0)", gotWaiting, gotWaitingHeld, gotWaitingTotal)
		}

		// Producer adds the remaining 10 records of w2 in place: 5 carried over
		// from w1 (already held by follower, old Seq) and 5 from w0 (not held by
		// follower, old Seq). Neither group is sent on the followed stream, so
		// own stays 10 while LaneCurrentBatch becomes {w2, 20}.
		carry := append(append([][]byte(nil), w1Recs[5:]...), w0Recs...)
		if _, err := producerStore.StoreBatchWithSourceTags("OMM.fbs", carry, producerHost.ID().String(), nil, l.tags("w2")); err != nil {
			t.Fatal(err)
		}
		publishCompletion(t, l, "w2", 20)

		// No new records arrive on the stream after BATCH_COMPLETION: the
		// followed stream's quiet page must wake holdCurrent -> holdBatch,
		// detect the new completion total (20 != waitingTotal 0), re-read
		// producerBatchList, tag the 5 w1 carry-overs, fetch the 5 w0 records by
		// CID, make w2 current, and remove the 5 superseded w1-only records.
		awaitBatchCurrent(t, l, "w2", 60*time.Second)

		follower.follows.mu.Lock()
		clearedWaiting, clearedHeld, clearedTotal, clearedSaid := entry.waiting, entry.waitingHeld, entry.waitingTotal, entry.waitingSaid
		follower.follows.mu.Unlock()
		if clearedWaiting != (syncwire.FollowStatement{}) || clearedHeld != 0 || clearedTotal != 0 || clearedSaid != "" {
			t.Fatalf("waiting state not cleared after w2 became current: waiting=%+v held=%d total=%d said=%q",
				clearedWaiting, clearedHeld, clearedTotal, clearedSaid)
		}

		counts, err := followerStore.FollowLaneBatchCounts("OMM.fbs", l.key.ProviderID, l.key.SourceName, producerHost.ID().String())
		if err != nil {
			t.Fatal(err)
		}
		if counts["w2"] != 20 || counts["w1"] != 0 {
			t.Fatalf("follower batch counts after w2 current = %v, want w2=20 and w1=0", counts)
		}
		gotW2CIDs, err := followerStore.FollowLaneBatchCIDs("OMM.fbs", l.key.ProviderID, l.key.SourceName, "w2", producerHost.ID().String())
		if err != nil {
			t.Fatal(err)
		}
		wantW2CIDs := append(append(append([]string(nil), w2NewCIDs...), w1CIDs[5:]...), w0CIDs...)
		slices.Sort(gotW2CIDs)
		slices.Sort(wantW2CIDs)
		if !slices.Equal(gotW2CIDs, wantW2CIDs) {
			t.Fatalf("follower w2 CIDs mismatch: got %d, want %d", len(gotW2CIDs), len(wantW2CIDs))
		}
		supersededBytes, err := followerStore.HeldRecordBytes("OMM.fbs", w1CIDs[:5])
		if err != nil {
			t.Fatal(err)
		}
		if len(supersededBytes) != 0 {
			t.Fatalf("follower still holds %d of the 5 superseded w1-only records", len(supersededBytes))
		}
	})

	t.Run("stays_waiting_when_producer_still_lists_fewer_than_total_then_recovers", func(t *testing.T) {
		l := newLane("reread-incomplete")

		w1Recs, w1CIDs := makeOMMs(921_000, 10, "w1")
		if _, err := producerStore.StoreBatchWithSourceTags("OMM.fbs", w1Recs, producerHost.ID().String(), nil, l.tags("w1")); err != nil {
			t.Fatal(err)
		}
		publishCompletion(t, l, "w1", 10)

		subscribeForTest(t, follower, "OMM.fbs", l.key.ProviderID, l.key.SourceName, producerHost.ID())
		follower.follows.mu.Lock()
		entry := follower.follows.subs[l.key]
		st := entry.status
		follower.follows.mu.Unlock()

		if err := follower.follows.holdBatch(ctx, st, entry, producerHost.ID(), syncwire.FollowStatement{BatchID: "w1", Records: 10}, 0); err != nil {
			t.Fatalf("holdBatch w1: %v", err)
		}
		if entry.current.BatchID != "w1" {
			t.Fatalf("current batch = %q, want w1", entry.current.BatchID)
		}

		// Producer holds only 10 records of w2 (no completion yet).
		w2Part1, w2Part1CIDs := makeOMMs(922_000, 10, "w2-p1")
		if _, err := producerStore.StoreBatchWithSourceTags("OMM.fbs", w2Part1, producerHost.ID().String(), nil, l.tags("w2")); err != nil {
			t.Fatal(err)
		}
		if err := follower.follows.holdBatch(ctx, st, entry, producerHost.ID(), syncwire.FollowStatement{BatchID: "w2", Records: 10}, 0); err != nil {
			t.Fatalf("holdBatch w2 partial: %v", err)
		}
		if entry.current.BatchID != "w1" || entry.waitingTotal != 0 {
			t.Fatalf("before completion: current=%q waitingTotal=%d, want w1 and 0", entry.current.BatchID, entry.waitingTotal)
		}

		// Producer states w2 complete with 20 records while its store still lists only 10.
		publishCompletion(t, l, "w2", 20)
		if err := follower.follows.holdBatch(ctx, st, entry, producerHost.ID(), syncwire.FollowStatement{BatchID: "w2", Records: 10}, 10); err != nil {
			t.Fatalf("holdBatch w2 after completion with only 10 listed: %v", err)
		}
		if entry.current.BatchID != "w1" || entry.waitingTotal != 20 {
			t.Fatalf("after real re-list of 10 vs total 20: current=%q waitingTotal=%d, want w1 and 20", entry.current.BatchID, entry.waitingTotal)
		}
		if !strings.Contains(entry.waitingSaid, "holds the 10 records of it the producer lists and the producer states it complete with 20") {
			t.Fatalf("unexpected waitingSaid after real re-list: %q", entry.waitingSaid)
		}

		// A subsequent unchanged call (same stmt, own, and total=20) after a
		// transient failure cleared batchHeld restores batchHeld=true and keeps waiting.
		entry.batchHeld = false
		if err := follower.follows.holdBatch(ctx, st, entry, producerHost.ID(), syncwire.FollowStatement{BatchID: "w2", Records: 10}, 10); err != nil {
			t.Fatalf("second holdBatch w2 unchanged: %v", err)
		}
		if entry.current.BatchID != "w1" || !entry.batchHeld || entry.waitingTotal != 20 {
			t.Fatalf("after unchanged wait: current=%q batchHeld=%v waitingTotal=%d, want w1, true, 20", entry.current.BatchID, entry.batchHeld, entry.waitingTotal)
		}

		// Producer adds the remaining 10 records of w2; stmt advances to {w2, 20}.
		w2Part2, w2Part2CIDs := makeOMMs(923_000, 10, "w2-p2")
		if _, err := producerStore.StoreBatchWithSourceTags("OMM.fbs", w2Part2, producerHost.ID().String(), nil, l.tags("w2")); err != nil {
			t.Fatal(err)
		}
		if err := follower.follows.holdBatch(ctx, st, entry, producerHost.ID(), syncwire.FollowStatement{BatchID: "w2", Records: 20}, 10); err != nil {
			t.Fatalf("holdBatch w2 complete: %v", err)
		}
		if entry.current.BatchID != "w2" || entry.waitingTotal != 0 {
			t.Fatalf("after w2 complete: current=%q waitingTotal=%d, want w2 and 0", entry.current.BatchID, entry.waitingTotal)
		}
		gotW2CIDs, err := followerStore.FollowLaneBatchCIDs("OMM.fbs", l.key.ProviderID, l.key.SourceName, "w2", producerHost.ID().String())
		if err != nil {
			t.Fatal(err)
		}
		wantW2CIDs := append(append([]string(nil), w2Part1CIDs...), w2Part2CIDs...)
		slices.Sort(gotW2CIDs)
		slices.Sort(wantW2CIDs)
		if !slices.Equal(gotW2CIDs, wantW2CIDs) {
			t.Fatalf("follower w2 CIDs mismatch: got %d, want %d", len(gotW2CIDs), len(wantW2CIDs))
		}
		supersededBytes, err := followerStore.HeldRecordBytes("OMM.fbs", w1CIDs)
		if err != nil {
			t.Fatal(err)
		}
		if len(supersededBytes) != 0 {
			t.Fatalf("follower still holds %d superseded w1 records", len(supersededBytes))
		}
	})
}
