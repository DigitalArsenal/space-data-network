package caps

import (
	"strings"
	"testing"

	"github.com/spacedatanetwork/sdn-server/internal/datasync"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
	"github.com/spacedatanetwork/sdn-server/internal/syncwire"
)

// A module that walks a set through storage.index_page while the set is
// superseded gets a whole set or a restart, never part of one (stack #1569).
// The catalog builder's flows read their inputs this way, page by page, while
// the input loader supersedes each set; before the fix the walk's next page
// came back empty without NEXT_CURSOR and the flow published from 100 of 600
// records as if that were all of them.
func TestStorageIndexPageWalkAcrossSupersede(t *testing.T) {
	t.Setenv("SDN_STORE_FORMAT", "4")
	validator, err := sds.NewValidator(nil)
	if err != nil {
		t.Fatal(err)
	}
	store, err := storage.NewFlatSQLStore(t.TempDir(), validator)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const n, limit = 600, 100
	set := func(base int) [][]byte {
		records := make([][]byte, n)
		for i := range records {
			records[i] = indexSynthetic("CAT.fbs", base+i)
		}
		return records
	}
	tags := func(batch string) storage.SourceTags {
		return storage.SourceTags{ProviderID: "loader", SourceName: "set", BatchID: batch}
	}
	if _, err := store.StoreBatchWithSourceTags("CAT.fbs", set(0), "synthetic", nil, tags("A")); err != nil {
		t.Fatal(err)
	}
	bridge := indexBridge(store, "storage_query")
	request := syncwire.QRPFields{Kind: syncwire.QRPKindRequest, SchemaName: "CAT.fbs", ProviderID: "loader", SourceName: "set", Limit: limit}

	// The first page pins set A.
	_, h, rows := indexRead(t, bridge, request)
	if len(rows) != limit || h.TOTAL_COUNT() != n || len(h.NEXT_CURSOR()) == 0 {
		t.Fatalf("first page: %d records, total %d, next cursor %q", len(rows), h.TOTAL_COUNT(), h.NEXT_CURSOR())
	}
	served := len(rows)
	request.Cursor = string(h.NEXT_CURSOR())

	// The loader's next run lands between two pages: set B, then the
	// supersede that keeps B.
	if _, err := store.StoreBatchWithSourceTags("CAT.fbs", set(100000), "synthetic", nil, tags("B")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SupersedeSourceBatches("CAT.fbs", "loader", "set", "B"); err != nil {
		t.Fatal(err)
	}

	failure := ""
	for request.Cursor != "" {
		if resp := indexTypedCall(bridge, syncwire.BuildQRP(request)); resp.StatusCode() != 0 {
			failure = string(resp.ErrorMessage())
			break
		}
		_, h, rows = indexRead(t, bridge, request)
		served += len(rows)
		request.Cursor = string(h.NEXT_CURSOR())
	}
	if !strings.HasPrefix(failure, datasync.SnapshotChangedCode+":") {
		t.Fatalf("a walk across a supersede served %d of the %d records of its snapshot and ended with %q; want %s",
			served, n, failure, datasync.SnapshotChangedCode)
	}
	t.Logf("continued walk: %s", failure)

	// The restarted walk pins the lane's current head and reads set B whole.
	request.Cursor = ""
	total := 0
	for {
		_, h, rows := indexRead(t, bridge, request)
		total += len(rows)
		if len(h.NEXT_CURSOR()) == 0 {
			break
		}
		request.Cursor = string(h.NEXT_CURSOR())
	}
	if total != n {
		t.Fatalf("restarted walk: %d records; want the %d of set B", total, n)
	}
}
