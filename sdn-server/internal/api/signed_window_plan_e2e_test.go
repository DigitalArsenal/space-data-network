package api

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/DPM"
	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/OMM"
	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/spacedatanetwork/sdn-server/internal/pinpolicy"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
)

// TestSignedWindowPlanStagedPeersE2E verifies #2112 end to end across staged
// local publisher and follower peers using SDS v1.372.0 DPMRecordWindow and
// complete typed DPMQueryBinding (zero JSON query text):
//   - multi-window paginated publication with both short final window (55 rows,
//     chunk 20 -> 20+20+15) and exact-multiple final window (40 rows, chunk 20
//     -> 20+20);
//   - partial head publication preserves true pre-pagination total (55) without
//     overwriting the completed full-batch series;
//   - Go VerifySignedDatasetPublicationManifest, VerifyDatasetWindowPlan,
//     MaterializeDatasetPublication, VerifyDatasetPublicationReplay, and
//     RecordFollowedDatasetPublicationCompletion all verify the complete plan;
//   - fail-closed rejection of tampered RECORD_OFFSET, REQUESTED_LIMIT,
//     TOTAL_RECORD_COUNT, JSON CANONICAL_QUERY, swapped shard bytes, reordered
//     or omitted or overlapping or cross-batch windows, and mismatched follower
//     completion statements;
//   - complete 21-key typed DPMQueryBinding predicate signing and verification
//     (EPOCH_DAY, HAS_NORAD_CAT_ID/NORAD_CAT_ID, ENTITY_ID, OBJECT_TYPE,
//     OPS_STATUS_CODE, ACTIVE_PAYLOADS, CA_READY_RESIDENT_SET, WINDOW_START,
//     WINDOW_END, PUBLICATION_CUTOFF, PUBLICATION_SOURCE_CUTOFF,
//     PUBLICATION_SOURCE_SEQUENCES).
func TestSignedWindowPlanStagedPeersE2E(t *testing.T) {
	ctx := context.Background()
	validator, err := sds.NewValidator(nil)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	producerStore, err := storage.NewFlatSQLStore(filepath.Join(dir, "producer-store"), validator)
	if err != nil {
		t.Fatal(err)
	}
	defer producerStore.Close()

	followerStore, err := storage.NewFlatSQLStore(filepath.Join(dir, "follower-store"), validator)
	if err != nil {
		t.Fatal(err)
	}
	defer followerStore.Close()

	pinned := map[string][]byte{}
	kubo := newDatasetPublicationKuboTestServer(t, pinned)
	defer kubo.Close()

	publicKey, privateKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	wrappedPubKey := mustLibp2pEd25519(t, publicKey)

	const (
		providerPeer = "12D3KooWSignedWindowPlanProducer"
		providerID   = "window-plan-provider"
		sourceName   = "window-plan-lane"
		batchShort   = "batch-short-55"
		batchExact   = "batch-exact-40"
	)

	makeOMM := func(norad uint32, name string, epoch time.Time) []byte {
		b := flatbuffers.NewBuilder(256)
		objName := b.CreateString(name)
		objID := b.CreateString(fmt.Sprintf("2026-%03dA", norad%900+1))
		epochStr := b.CreateString(epoch.UTC().Format(time.RFC3339))
		OMM.OMMStart(b)
		OMM.OMMAddOBJECT_NAME(b, objName)
		OMM.OMMAddOBJECT_ID(b, objID)
		OMM.OMMAddNORAD_CAT_ID(b, norad)
		OMM.OMMAddEPOCH(b, epochStr)
		OMM.OMMAddMEAN_MOTION(b, 15.5)
		OMM.OMMAddECCENTRICITY(b, 0.001)
		OMM.OMMAddINCLINATION(b, 51.6)
		OMM.FinishOMMBuffer(b, OMM.OMMEnd(b))
		return b.FinishedBytes()
	}

	baseEpoch := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 55; i++ {
		rec := makeOMM(uint32(83000+i), fmt.Sprintf("WIN-SHORT-%03d", i), baseEpoch.Add(time.Duration(i)*time.Minute))
		tags := storage.SourceTags{
			ProviderID:     providerID,
			SourceName:     sourceName,
			BatchID:        batchShort,
			ProducerPeerID: providerPeer,
		}
		if _, err := producerStore.StoreWithSourceTags("OMM.fbs", rec, providerPeer, nil, tags); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 40; i++ {
		rec := makeOMM(uint32(84000+i), fmt.Sprintf("WIN-EXACT-%03d", i), baseEpoch.Add(time.Duration(i)*time.Minute))
		tags := storage.SourceTags{
			ProviderID:     providerID,
			SourceName:     sourceName,
			BatchID:        batchExact,
			ProducerPeerID: providerPeer,
		}
		if _, err := producerStore.StoreWithSourceTags("OMM.fbs", rec, providerPeer, nil, tags); err != nil {
			t.Fatal(err)
		}
	}

	announcer := &fakeDatasetUpdatePublisher{}
	service := NewConcreteDatasetPublicationService(
		producerStore, announcer, privateKey, providerPeer, "bafy-window-epm", kubo.URL, filepath.Join(dir, "publications"),
	)
	pins, err := pinpolicy.New(kubo.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	service.SetPinPolicy(pins)

	// 1. Publish short-final-window batch (55 records, chunk 20 -> 20 + 20 + 15).
	shortRes, err := service.PublishDatasetUpdate(ctx, DatasetPublicationRequest{
		Schema:     "OMM.fbs",
		ProviderID: providerID,
		SourceName: sourceName,
		BatchID:    batchShort,
		ChunkSize:  20,
	})
	if err != nil {
		t.Fatalf("publish short batch: %v", err)
	}
	if shortRes.RecordCount != 55 || len(shortRes.Publications) != 3 {
		t.Fatalf("short batch got %d records in %d windows, want 55 in 3", shortRes.RecordCount, len(shortRes.Publications))
	}
	shortAnnouncements := append([][]byte(nil), func() [][]byte {
		out := make([][]byte, 0, len(announcer.announcements))
		for _, a := range announcer.announcements {
			out = append(out, a.PNM)
		}
		return out
	}()...)
	announcer.announcements = nil

	// 2. Publish exact-multiple batch (40 records, chunk 20 -> 20 + 20).
	exactRes, err := service.PublishDatasetUpdate(ctx, DatasetPublicationRequest{
		Schema:     "OMM.fbs",
		ProviderID: providerID,
		SourceName: sourceName,
		BatchID:    batchExact,
		ChunkSize:  20,
	})
	if err != nil {
		t.Fatalf("publish exact batch: %v", err)
	}
	if exactRes.RecordCount != 40 || len(exactRes.Publications) != 2 {
		t.Fatalf("exact batch got %d records in %d windows, want 40 in 2", exactRes.RecordCount, len(exactRes.Publications))
	}
	exactAnnouncements := make([][]byte, 0, len(announcer.announcements))
	for _, a := range announcer.announcements {
		exactAnnouncements = append(exactAnnouncements, a.PNM)
	}
	announcer.announcements = nil

	// 3. Publish a partial head (limit 10 on batchShort) and confirm it signs
	// TOTAL_RECORD_COUNT = 55 without corrupting the full completed series.
	headRes, err := service.PublishDatasetUpdate(ctx, DatasetPublicationRequest{
		Schema:     "OMM.fbs",
		ProviderID: providerID,
		SourceName: sourceName,
		BatchID:    batchShort,
		Limit:      10,
	})
	if err != nil {
		t.Fatalf("publish partial head: %v", err)
	}
	headEv, err := storage.VerifySignedDatasetPublicationManifest(pinned[headRes.ManifestCID], wrappedPubKey)
	if err != nil {
		t.Fatalf("verify partial head DPM: %v", err)
	}
	if headEv.RecordWindow == nil || headEv.RecordWindow.RecordOffset != 0 || headEv.RecordWindow.RequestedLimit != 10 || headEv.RecordWindow.TotalRecordCount != 55 || headEv.RecordCount != 10 {
		t.Fatalf("partial head window = %+v count=%d, want offset=0 limit=10 total=55 count=10", headEv.RecordWindow, headEv.RecordCount)
	}

	// Verify every signed window of both batches with Go verifier + multi-window plan.
	verifyBatchWindows := func(name string, pubs []DatasetPublicationResult, wantOffsets, wantLimits, wantCounts []uint64, wantTotal uint64) []storage.DatasetPublicationManifestTrustEvidence {
		t.Helper()
		evidences := make([]storage.DatasetPublicationManifestTrustEvidence, len(pubs))
		for i, pub := range pubs {
			raw := pinned[pub.ManifestCID]
			ev, err := storage.VerifySignedDatasetPublicationManifest(raw, wrappedPubKey)
			if err != nil {
				t.Fatalf("%s window %d verify DPM: %v", name, i, err)
			}
			if strings.HasPrefix(strings.TrimSpace(ev.CanonicalQuery), "{") || strings.HasPrefix(strings.TrimSpace(ev.CanonicalQuery), "[") {
				t.Fatalf("%s window %d CANONICAL_QUERY must not be JSON: %s", name, i, ev.CanonicalQuery)
			}
			if ev.RecordWindow == nil {
				t.Fatalf("%s window %d missing signed DPMRecordWindow", name, i)
			}
			if ev.RecordWindow.RecordOffset != wantOffsets[i] || ev.RecordWindow.RequestedLimit != wantLimits[i] || ev.RecordWindow.TotalRecordCount != wantTotal || ev.RecordCount != wantCounts[i] {
				t.Fatalf("%s window %d got window=%+v count=%d, want offset=%d limit=%d total=%d count=%d",
					name, i, ev.RecordWindow, ev.RecordCount, wantOffsets[i], wantLimits[i], wantTotal, wantCounts[i])
			}
			rebuiltCanonical := string(storage.FormatCanonicalDPMQuery(ev.QuerySelection))
			if rebuiltCanonical != ev.CanonicalQuery {
				t.Fatalf("%s window %d reconstructed query %q != %q", name, i, rebuiltCanonical, ev.CanonicalQuery)
			}
			sum := sha256.Sum256([]byte(ev.CanonicalQuery))
			if hex.EncodeToString(sum[:]) != ev.QuerySHA256 {
				t.Fatalf("%s window %d QUERY_SHA256 mismatch", name, i)
			}
			shardSum := sha256.Sum256(pinned[ev.ShardCID])
			if hex.EncodeToString(shardSum[:]) != ev.ResultSHA256 || ev.ResultSHA256 != ev.ShardSHA256 {
				t.Fatalf("%s window %d RESULT_SHA256 / shard digest mismatch", name, i)
			}
			evidences[i] = ev
		}
		if err := storage.VerifyDatasetWindowPlan(evidences); err != nil {
			t.Fatalf("%s VerifyDatasetWindowPlan failed: %v", name, err)
		}
		return evidences
	}

	shortEvs := verifyBatchWindows("short-55", shortRes.Publications, []uint64{0, 20, 40}, []uint64{20, 20, 20}, []uint64{20, 20, 15}, 55)
	exactEvs := verifyBatchWindows("exact-40", exactRes.Publications, []uint64{0, 20}, []uint64{20, 20}, []uint64{20, 20}, 40)

	// 4. Fail-closed substitution & tamper checks in Go (use window 1 where
	// offset=20, limit=20, total=55 are all non-zero and present in the vtable).
	for _, tamper := range []struct {
		name   string
		mutate func(*DPM.DPM) bool
	}{
		{"tampered RECORD_OFFSET", func(m *DPM.DPM) bool { return m.QUERY(nil).RECORD_WINDOW(nil).MutateRECORD_OFFSET(21) }},
		{"tampered REQUESTED_LIMIT", func(m *DPM.DPM) bool { return m.QUERY(nil).RECORD_WINDOW(nil).MutateREQUESTED_LIMIT(19) }},
		{"tampered TOTAL_RECORD_COUNT", func(m *DPM.DPM) bool { return m.QUERY(nil).RECORD_WINDOW(nil).MutateTOTAL_RECORD_COUNT(99) }},
		{"tampered ORDER_BY_CID", func(m *DPM.DPM) bool { return m.QUERY(nil).MutateORDER_BY_CID(false) }},
	} {
		raw := append([]byte(nil), pinned[shortRes.Publications[1].ManifestCID]...)
		if !tamper.mutate(DPM.GetRootAsDPM(raw, 0)) {
			t.Fatalf("%s: expected FlatBuffer slot to be mutable", tamper.name)
		}
		if _, err := storage.VerifySignedDatasetPublicationManifest(raw, wrappedPubKey); err == nil {
			t.Fatalf("expected %s to be refused", tamper.name)
		}
	}

	// 4b. JSON CANONICAL_QUERY must be refused by ParseCanonicalExportQuery and DPM verifier.
	if _, err := storage.ParseCanonicalExportQuery([]byte(`{"schemaName":"OMM.fbs","offset":0,"limit":20}`)); err == nil {
		t.Fatal("expected JSON CANONICAL_QUERY to be refused")
	}

	// 4c. Multi-window plan substitution attacks: reordered, omitted trailing,
	// omitted middle, duplicated/overlapping, cross-batch substitution.
	for _, bad := range []struct {
		name string
		evs  []storage.DatasetPublicationManifestTrustEvidence
	}{
		{"reordered", []storage.DatasetPublicationManifestTrustEvidence{shortEvs[1], shortEvs[0], shortEvs[2]}},
		{"omitted trailing", []storage.DatasetPublicationManifestTrustEvidence{shortEvs[0], shortEvs[1]}},
		{"omitted middle", []storage.DatasetPublicationManifestTrustEvidence{shortEvs[0], shortEvs[2]}},
		{"duplicated window 0", []storage.DatasetPublicationManifestTrustEvidence{shortEvs[0], shortEvs[0], shortEvs[1], shortEvs[2]}},
		{"cross-batch substituted window 1", []storage.DatasetPublicationManifestTrustEvidence{shortEvs[0], exactEvs[1], shortEvs[2]}},
	} {
		if err := storage.VerifyDatasetWindowPlan(bad.evs); err == nil {
			t.Fatalf("expected VerifyDatasetWindowPlan to refuse %s", bad.name)
		}
	}

	// 5. Follower peer materialization, replay verification, and completion binding.
	fetcher := func(_ context.Context, cid string, _ int64) ([]byte, error) {
		if body, ok := pinned[cid]; ok {
			return body, nil
		}
		return nil, fmt.Errorf("missing CID %s", cid)
	}
	for i, pnm := range shortAnnouncements {
		opts := storage.DatasetPublicationReplayOptions{
			PNM:               pnm,
			ProviderPublicKey: wrappedPubKey,
			WorkDir:           filepath.Join(dir, fmt.Sprintf("replay-short-%d", i)),
			FetchByCID:        fetcher,
		}
		mat, err := storage.MaterializeDatasetPublication(ctx, followerStore, opts)
		if err != nil {
			t.Fatalf("follower materialize short window %d: %v", i, err)
		}
		if uint64(mat.RecordCount) != shortEvs[i].RecordCount {
			t.Fatalf("follower materialized %d records, want %d", mat.RecordCount, shortEvs[i].RecordCount)
		}
	}
	// Swapped shard attack on follower materialization must fail closed.
	swappedFetcher := func(_ context.Context, cid string, _ int64) ([]byte, error) {
		if cid == exactRes.Publications[0].ShardCID {
			return pinned[exactRes.Publications[1].ShardCID], nil
		}
		return fetcher(ctx, cid, -1)
	}
	if _, err := storage.MaterializeDatasetPublication(ctx, followerStore, storage.DatasetPublicationReplayOptions{
		PNM:               exactAnnouncements[0],
		ProviderPublicKey: wrappedPubKey,
		WorkDir:           filepath.Join(dir, "replay-swapped"),
		FetchByCID:        swappedFetcher,
	}); err == nil {
		t.Fatal("expected follower materialization with swapped shard bytes to fail closed")
	}

	// Materialize window 0 of exact-40 alone and prove VerifyDatasetPublicationReplay
	// refuses partial-batch replay (20 != signed total 40), then materialize window 1
	// and prove replay passes on BOTH windows once the complete 40-record batch lands.
	exactOpts0 := storage.DatasetPublicationReplayOptions{
		PNM:               exactAnnouncements[0],
		ProviderPublicKey: wrappedPubKey,
		WorkDir:           filepath.Join(dir, "replay-exact-0"),
		FetchByCID:        fetcher,
	}
	if _, err := storage.MaterializeDatasetPublication(ctx, followerStore, exactOpts0); err != nil {
		t.Fatalf("follower materialize exact window 0: %v", err)
	}
	if _, err := storage.VerifyDatasetPublicationReplay(ctx, followerStore, exactOpts0); err == nil {
		t.Fatal("expected partial-batch replay (20/40) to be refused before all windows land")
	}
	exactOpts1 := storage.DatasetPublicationReplayOptions{
		PNM:               exactAnnouncements[1],
		ProviderPublicKey: wrappedPubKey,
		WorkDir:           filepath.Join(dir, "replay-exact-1"),
		FetchByCID:        fetcher,
	}
	if _, err := storage.MaterializeDatasetPublication(ctx, followerStore, exactOpts1); err != nil {
		t.Fatalf("follower materialize exact window 1: %v", err)
	}
	for i, opts := range []storage.DatasetPublicationReplayOptions{exactOpts0, exactOpts1} {
		if rep, err := storage.VerifyDatasetPublicationReplay(ctx, followerStore, opts); err != nil || uint64(rep.RecordCount) != exactEvs[i].RecordCount {
			t.Fatalf("follower replay exact window %d: %+v err=%v", i, rep, err)
		}
	}
	for i, pnm := range shortAnnouncements {
		opts := storage.DatasetPublicationReplayOptions{
			PNM:               pnm,
			ProviderPublicKey: wrappedPubKey,
			WorkDir:           filepath.Join(dir, fmt.Sprintf("verify-short-%d", i)),
			FetchByCID:        fetcher,
		}
		if rep, err := storage.VerifyDatasetPublicationReplay(ctx, followerStore, opts); err != nil || uint64(rep.RecordCount) != shortEvs[i].RecordCount {
			t.Fatalf("follower replay short window %d: %+v err=%v", i, rep, err)
		}
	}

	// Verify follower completion accepts truthful multi-window revisions (both
	// short-final 55-record and exact-multiple 40-record batches) after reopening
	// every signed DPM manifest by CID, and refuses a forged truncated revision
	// whose total disagrees with the signed DPMRecordWindow.
	followerStore.SetPublicationContent(memPublicationContent(pinned))
	lane := storage.DatasetPublicationLane{SchemaName: "OMM.fbs", ProviderID: providerID, SourceName: sourceName}
	buildCompletion := func(batch string, pubs []DatasetPublicationResult) (string, []storage.DatasetPublicationStatedWindow) {
		parts := make([]storage.DatasetShardPublication, len(pubs))
		stated := make([]storage.DatasetPublicationStatedWindow, len(pubs))
		offset := 0
		for i, pub := range pubs {
			parts[i] = storage.DatasetShardPublication{Offset: i, Limit: pub.RecordCount, ShardCID: pub.ShardCID, IndexCID: pub.IndexCID, ManifestCID: pub.ManifestCID}
			stated[i] = storage.DatasetPublicationStatedWindow{Offset: offset, RecordCount: pub.RecordCount, ShardCID: pub.ShardCID, IndexCID: pub.IndexCID, ManifestCID: pub.ManifestCID}
			offset += pub.RecordCount
		}
		return storage.DatasetPublicationSeriesID(lane, batch, parts), stated
	}
	// Forged truncated completion claiming batchShort only has its first 2 windows (40 records instead of 55).
	forgedRev, forgedStated := buildCompletion(batchShort, shortRes.Publications[:2])
	if _, err := followerStore.RecordFollowedDatasetPublicationCompletion(lane, batchShort, forgedRev, 40, forgedStated); !errors.Is(err, storage.ErrDatasetPublicationCompletionMisstated) {
		t.Fatalf("expected forged 40/55 completion to fail with ErrDatasetPublicationCompletionMisstated, got: %v", err)
	}
	// Truthful 3-window 55-record short-final completion.
	shortRev, shortStated := buildCompletion(batchShort, shortRes.Publications)
	if already, err := followerStore.RecordFollowedDatasetPublicationCompletion(lane, batchShort, shortRev, 55, shortStated); err != nil || already {
		t.Fatalf("record truthful short-55 follower completion: already=%v err=%v", already, err)
	}
	// Truthful 2-window 40-record exact-multiple completion.
	exactRev, exactStated := buildCompletion(batchExact, exactRes.Publications)
	if already, err := followerStore.RecordFollowedDatasetPublicationCompletion(lane, batchExact, exactRev, 40, exactStated); err != nil || already {
		t.Fatalf("record truthful exact-40 follower completion: already=%v err=%v", already, err)
	}
	// Both batches must now materialize cleanly on the follower from local shards.
	for _, want := range []struct {
		batch string
		count int
	}{{batchShort, 55}, {batchExact, 40}} {
		content, ok, err := followerStore.MaterializedDatasetBatch("OMM.fbs", want.batch, storage.DatasetBatchOptions{
			IncludeBytes: true, ProviderID: providerID, SourceName: sourceName,
		})
		if err != nil || !ok || content.RecordCount != want.count {
			t.Fatalf("follower MaterializedDatasetBatch(%s): ok=%v count=%d err=%v", want.batch, ok, func() int {
				if content == nil {
					return 0
				}
				return content.RecordCount
			}(), err)
		}
	}

	// Test all 21 typed DPMQueryBinding predicate fields round-trip & verify.
	fromTime := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	toTime := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	noradZero := uint32(0)
	fullTotal := uint64(5)
	fullSel := storage.DPMQuerySelection{
		SchemaNames:                []string{"OMM.fbs"},
		ProviderIDs:                []string{providerID},
		SourceNames:                []string{sourceName},
		BatchIDs:                   []string{batchShort},
		WindowStart:                fromTime.Format(time.RFC3339Nano),
		WindowEnd:                  toTime.Format(time.RFC3339Nano),
		RecordWindow:               &storage.DatasetRecordWindow{RecordOffset: 2, RequestedLimit: 3, TotalRecordCount: fullTotal},
		PublicationCutoff:          101,
		PublicationSourceCutoff:    77,
		PublicationSourceSequences: []uint64{11, 42, 77},
		EpochDay:                   "2026-12-20",
		HasNoradCatID:              true,
		NoradCatID:                 noradZero,
		EntityID:                   "ENTITY-42",
		ObjectType:                 "PAYLOAD",
		OpsStatusCode:              "OPERATIONAL",
		ActivePayloads:             true,
		CAReadyResidentSet:         true,
		AllowLargeResultSet:        true,
		OrderByCID:                 true,
	}
	canonical21 := storage.FormatCanonicalDPMQuery(fullSel)
	want21 := "activePayloads=true&allowLargeResultSet=true&batchId=batch-short-55&caReadyResidentSet=true&day=2026-12-20&entityId=ENTITY-42&from=2026-12-20T00%3A00%3A00Z&limit=3&noradCatId=0&objectType=PAYLOAD&offset=2&opsStatusCode=OPERATIONAL&orderByCid=true&providerId=window-plan-provider&publicationCutoff=101&publicationSourceCutoff=77&publicationSourceSequences=11%2C42%2C77&schemaName=OMM.fbs&sourceName=window-plan-lane&to=2026-12-21T00%3A00%3A00Z&totalRecordCount=5"
	if string(canonical21) != want21 {
		t.Fatalf("21-key canonical query:\ngot:  %s\nwant: %s", string(canonical21), want21)
	}
	queryHash21 := sha256.Sum256(canonical21)
	fakeShard := []byte("signed-21-key-fixture-shard-bytes")
	fakeIndex := []byte("signed-21-key-fixture-index-bytes")
	shardHash21 := sha256.Sum256(fakeShard)
	indexHash21 := sha256.Sum256(fakeIndex)
	manifest21, err := storage.BuildSignedDatasetPublicationManifest(filepath.Join(dir, "m21"), storage.DatasetPublicationManifestOptions{
		Export: &storage.DatasetExport{
			SchemaName:     "OMM.fbs",
			RecordCount:    3,
			QuerySelection: fullSel,
			RecordWindow:   fullSel.RecordWindow.Clone(),
			CanonicalQuery: string(canonical21),
			QuerySHA256:    hex.EncodeToString(queryHash21[:]),
			ResultSHA256:   hex.EncodeToString(shardHash21[:]),
			ShardPath:      "s.fbshard",
			ShardSHA256:    hex.EncodeToString(shardHash21[:]),
			ShardCID:       cidV1RawSHA256ForTest(t, fakeShard),
			ShardBytes:     int64(len(fakeShard)),
			IndexPath:      "s.index.json",
			IndexSHA256:    hex.EncodeToString(indexHash21[:]),
			IndexCID:       cidV1RawSHA256ForTest(t, fakeIndex),
			IndexBytes:     int64(len(fakeIndex)),
			SourceBatches: []storage.DatasetExportSourceBatch{{
				ProviderID:   providerID,
				SourceName:   sourceName,
				SourceSHA256: batchShort,
				RecordCount:  3,
			}},
		},
		DatasetID:      "sdn-omm-21key",
		UpdateID:       "part-000001",
		ProviderPeerID: providerPeer,
		PublishedAt:    baseEpoch,
		SigningKey:     privateKey,
		SchemaHash:     "deadbeef",
	})
	if err != nil {
		t.Fatalf("build 21-key signed DPM: %v", err)
	}
	ev21, err := storage.VerifySignedDatasetPublicationManifest(manifest21.Bytes, wrappedPubKey)
	if err != nil {
		t.Fatalf("verify 21-key signed DPM: %v", err)
	}
	if !storage.SameSelectionScope(ev21.QuerySelection, fullSel) || ev21.RecordWindow == nil || *ev21.RecordWindow != *fullSel.RecordWindow {
		t.Fatalf("21-key verified selection mismatch:\ngot:  %+v window=%+v\nwant: %+v window=%+v", ev21.QuerySelection, ev21.RecordWindow, fullSel, fullSel.RecordWindow)
	}
	if outPath := os.Getenv("SDN_2112_DPM21_FIXTURE"); outPath != "" {
		if err := os.WriteFile(outPath, manifest21.Bytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(outPath+".pub", publicKey, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

type memPublicationContent map[string][]byte

func (m memPublicationContent) Held(cid string) (int64, bool) {
	b, ok := m[cid]
	return int64(len(b)), ok
}

func (m memPublicationContent) Open(cid string) (io.ReadSeekCloser, int64, error) {
	b, ok := m[cid]
	if !ok {
		return nil, 0, fmt.Errorf("missing CID %s", cid)
	}
	return nopReadSeekCloser{bytes.NewReader(b)}, int64(len(b)), nil
}

type nopReadSeekCloser struct{ *bytes.Reader }

func (nopReadSeekCloser) Close() error { return nil }
