package datasync

import (
	"errors"
	"fmt"
	"testing"

	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
)

// supersedeWalkSet is n OMM records for one set: the same objects in every
// set, with content (and so CIDs) that differ by set.
func supersedeWalkSet(n int, noradBase uint32, set string) [][]byte {
	records := make([][]byte, 0, n)
	for i := 0; i < n; i++ {
		norad := noradBase + uint32(i)
		records = append(records, sds.NewOMMBuilder().
			WithNoradCatID(norad).
			WithObjectID(fmt.Sprintf("2026-%05d", norad)).
			WithObjectName(fmt.Sprintf("SET-%s-%d", set, norad)).
			WithEpoch("2026-12-02T00:00:00Z").
			WithCreationDate("2026-12-02T00:00:00Z").
			Build())
	}
	return records
}

// walkFrom continues a cursor walk the way the node's raw-lane page does
// (api.runRawLanePage): the cursor names the snapshot it pinned.
func walkFrom(req QueryRequest, cursor string) QueryRequest {
	req.Cursor = cursor
	req.SnapshotID, req.Head, req.TotalCount = "", "", 0
	if snapshotID, total, ok := CursorSnapshot(cursor); ok {
		req.SnapshotID, req.Head, req.TotalCount = snapshotID, snapshotID, total
	}
	return req
}

// walk reads a lane to its last page and returns the records served.
func walk(t *testing.T, store *storage.FlatSQLStore, req QueryRequest) (int, error) {
	t.Helper()
	page, records, err := ScanPage(store, req, MaxSyncChunkLimit)
	if err != nil {
		return 0, err
	}
	served := len(records)
	for page.NextCursor != "" {
		if page, records, err = ScanPage(store, walkFrom(req, page.NextCursor), MaxSyncChunkLimit); err != nil {
			return served, err
		}
		served += len(records)
	}
	return served, nil
}

// A reader that pages through a set while the set is superseded must get a
// whole set: every record of the snapshot it pinned (set A), or, after a
// restart, the new set B; never part of one (stack #1569). The catalog
// builder's flows page their inputs this way while the input loader
// supersedes each set (store/supersede: every batch but the kept one loses
// its source tags). Before the fix the walk below ended after its first page
// with 100 of the 600 records and no NEXT_CURSOR, as if it were complete; the
// same on v1.1.21 with bounded or unlimited visibility.
func TestCursorWalkAcrossSupersedeReturnsAWholeSet(t *testing.T) {
	store := newDataSyncTestStore(t)
	const n, limit = 600, 100
	tags := func(batch string) storage.SourceTags {
		return storage.SourceTags{ProviderID: "loader", SourceName: "set", BatchID: batch}
	}
	if _, err := store.StoreBatchWithSourceTags("OMM.fbs", supersedeWalkSet(n, 81000, "A"), "peer-a", nil, tags("A")); err != nil {
		t.Fatal(err)
	}
	req := QueryRequest{Schema: "OMM.fbs", ProviderID: "loader", SourceName: "set", Limit: limit, IncludeData: true}

	// The first page pins the snapshot at the lane's head: set A.
	page, records, err := ScanPage(store, req, MaxSyncChunkLimit)
	if err != nil {
		t.Fatal(err)
	}
	if page.TotalCount != n || len(records) != limit || page.NextCursor == "" {
		t.Fatalf("first page: total %d, %d records, next cursor %q", page.TotalCount, len(records), page.NextCursor)
	}
	served := len(records)

	// The loader's next run lands between two pages: set B, then the
	// supersede that keeps B.
	if _, err := store.StoreBatchWithSourceTags("OMM.fbs", supersedeWalkSet(n, 81000, "B"), "peer-a", nil, tags("B")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SupersedeSourceBatches("OMM.fbs", "loader", "set", "B"); err != nil {
		t.Fatal(err)
	}

	for page.NextCursor != "" {
		page, records, err = ScanPage(store, walkFrom(req, page.NextCursor), MaxSyncChunkLimit)
		if err != nil {
			break
		}
		served += len(records)
	}
	if !errors.Is(err, ErrSnapshotChanged) {
		t.Fatalf("a cursor walk across a supersede ended with %d of the %d records of its snapshot and error %v; want ErrSnapshotChanged",
			served, n, err)
	}
	t.Logf("continued walk: %v", err)

	// The restarted walk pins the lane's current head and reads set B whole.
	got, err := walk(t, store, req)
	if err != nil || got != n {
		t.Fatalf("restarted walk: %d records, %v; want the %d of set B", got, err, n)
	}
}

// A walk nothing changes under ends on its last page with every record of
// its snapshot, whether the last page is full or short, and records stored
// after the snapshot was pinned do not join it.
func TestCursorWalkWholeSnapshotEndsCleanly(t *testing.T) {
	store := newDataSyncTestStore(t)
	tags := storage.SourceTags{ProviderID: "loader", SourceName: "set", BatchID: "A"}
	if _, err := store.StoreBatchWithSourceTags("OMM.fbs", supersedeWalkSet(250, 82000, "A"), "peer-a", nil, tags); err != nil {
		t.Fatal(err)
	}
	for _, limit := range []int{50, 100, 250, 1000} {
		req := QueryRequest{Schema: "OMM.fbs", ProviderID: "loader", SourceName: "set", Limit: limit}
		if got, err := walk(t, store, req); err != nil || got != 250 {
			t.Fatalf("limit %d: %d records, %v; want 250", limit, got, err)
		}
	}
	// Ingest between pages: the walk keeps its snapshot of 250.
	req := QueryRequest{Schema: "OMM.fbs", ProviderID: "loader", SourceName: "set", Limit: 100}
	page, records, err := ScanPage(store, req, MaxSyncChunkLimit)
	if err != nil {
		t.Fatal(err)
	}
	served := len(records)
	more := storage.SourceTags{ProviderID: "loader", SourceName: "set", BatchID: "A2"}
	if _, err := store.StoreBatchWithSourceTags("OMM.fbs", supersedeWalkSet(40, 83000, "A2"), "peer-a", nil, more); err != nil {
		t.Fatal(err)
	}
	for page.NextCursor != "" {
		if page, records, err = ScanPage(store, walkFrom(req, page.NextCursor), MaxSyncChunkLimit); err != nil {
			t.Fatalf("walk with ingest between pages: %v", err)
		}
		served += len(records)
	}
	if served != 250 {
		t.Fatalf("walk with ingest between pages served %d; want its snapshot's 250", served)
	}
}
