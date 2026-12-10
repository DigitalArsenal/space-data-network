package main

// Stack #1387 (the owner, 2026-11-14 order, #651: no SQL record window; his
// 2026-11-30 ruling: "we are supposed to be a fifo queue, so yes evict") and
// stack #1735 (#1366 / #1400):
// Through a real daemon's publish, scan and storage routes:
//   - every record published is returned, past the old 10,000-record window,
//     also after a restart, and stale <engine root>/dagcache scratch files do
//     not survive open;
//   - at storage.max_size every publish is accepted, the newest records stay,
//     the oldest are gone in arrival order (first in, first out), and
//     GET /api/v1/storage reports quota_evicted_records equal to the records
//     evicted (flatsql_stats index 43, kStQuotaRecords).

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/QRP"
	flatbuffers "github.com/google/flatbuffers/go"

	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/syncwire"
)

// sqlCount is SELECT COUNT(*) over a standard's table through the node's SQL
// route (/api/v1/query), the reads the old record window cut short.
func (d *publicationDaemon) sqlCount(t *testing.T, table string) int64 {
	t.Helper()
	b := flatbuffers.NewBuilder(128)
	stmt := b.CreateString("SELECT COUNT(*) AS n FROM " + table)
	QRP.QRPStart(b)
	QRP.QRPAddKIND(b, QRP.EnumValuesqrpKind["Request"])
	QRP.QRPAddSQL(b, stmt)
	QRP.FinishSizePrefixedQRPBuffer(b, QRP.QRPEnd(b))
	raw := d.request(t, "POST", "/api/v1/query", publicationStreamType, b.FinishedBytes(), http.StatusOK)
	frames, err := syncwire.SplitFrames(raw)
	if err != nil || len(frames) == 0 {
		t.Fatalf("SQL answer: %d frames, %v", len(frames), err)
	}
	q, err := syncwire.ParseQRP(frames[0])
	if err != nil {
		t.Fatal(err)
	}
	if q.ROWSLength() != 1 {
		t.Fatalf("SQL answer %s: %d rows (%s)", QRP.EnumNamesqrpKind[q.KIND()], q.ROWSLength(), q.MESSAGE())
	}
	var row QRP.QRPRow
	var v QRP.QRPValue
	q.ROWS(&row, 0)
	row.CELLS(&v, 0)
	return v.INT_VALUE()
}

// noLossRecords is n records of schema from offset, in publish order.
func noLossRecords(schema string, offset, n int) [][]byte {
	out := make([][]byte, n)
	for i := range out {
		id := uint32(3000000 + offset + i)
		name := fmt.Sprintf("NOLOSS-%08d", offset+i)
		if schema == "CAT.fbs" {
			out[i] = sds.NewCATBuilder().WithNoradCatID(id).WithObjectName(name).Build()
		} else {
			out[i] = sds.NewOMMBuilder().WithNoradCatID(id).WithObjectName(name).WithEpoch("2026-01-01T00:00:00Z").WithEpochTimestamp(1767225600).WithMeanMotion(15.5).Build()
		}
	}
	return out
}

func TestStoreNoSilentLossRealDaemons(t *testing.T) {
	if os.Getenv("SDN_E2E_PUBLICATION") != "1" {
		t.Skip("set SDN_E2E_PUBLICATION=1 for the no-silent-loss checks on a real daemon")
	}
	exe := publicationBinary(t)

	t.Run("every record visible", func(t *testing.T) {
		a := newPublicationDaemon(t, exe, "noloss-all", "", "", "keep-all")
		// SDN_E2E_NOLOSS_BOUNDED_BINARY, a build from before #1387, writes the
		// records into a store it keeps bounded; this build then opens that
		// store. Unset, this build writes them.
		bounded := os.Getenv("SDN_E2E_NOLOSS_BOUNDED_BINARY")
		if bounded != "" {
			raw, err := os.ReadFile(a.cfg)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(a.cfg, bytes.Replace(raw, []byte("storage:\n"), []byte("storage:\n  unlimited_sql_visibility: false\n"), 1), 0o600); err != nil {
				t.Fatal(err)
			}
			a.exe = bounded
		}
		a.start(t)
		// Past the old 10,000-record window ($CAT had 10,000; $OMM 400,000).
		a.ingest(t, "CAT.fbs", "noloss", "first", bytes.Join(noLossRecords("CAT.fbs", 0, 150), nil), 150)
		a.ingest(t, "CAT.fbs", "noloss", "second", bytes.Join(noLossRecords("CAT.fbs", 150, 10_050), nil), 10_050)
		if bounded != "" {
			if got := a.sqlCount(t, "CAT"); got >= 10_200 {
				t.Fatalf("the earlier build's bounded store counts all %d records in SQL: no window to remove", got)
			} else {
				t.Logf("the earlier build's bounded store counts %d of its 10,200 records in SQL", got)
			}
			a.stop(t)
			raw, err := os.ReadFile(a.cfg)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(a.cfg, bytes.Replace(raw, []byte("  unlimited_sql_visibility: false\n"), nil, 1), 0o600); err != nil {
				t.Fatal(err)
			}
			a.exe = exe
			a.start(t)
		}
		if got := len(a.scan(t, "CAT.fbs", "noloss")); got != 10_200 {
			t.Fatalf("the store shows %d of its 10,200 records", got)
		}
		if got := a.sqlCount(t, "CAT"); got != 10_200 {
			t.Fatalf("SQL counts %d of the store's 10,200 records", got)
		}
		a.stop(t)
		// Stack #1366 / #1735: a fenced or killed engine leaves DAG cache
		// scratch files under <engine root>/dagcache; format4.Open must clear
		// them before the engine starts.
		staleScratch := filepath.Join(a.store, "fsql5", "dagcache", "P", "CAT", "local.fsdata.999.frames")
		if err := os.MkdirAll(filepath.Dir(staleScratch), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(staleScratch, []byte("stale"), 0o600); err != nil {
			t.Fatal(err)
		}
		a.start(t)
		if _, err := os.Stat(staleScratch); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stale dagcache scratch file %s survived daemon open (stat err: %v)", staleScratch, err)
		}
		if got := len(a.scan(t, "CAT.fbs", "noloss")); got != 10_200 {
			t.Fatalf("after a restart the store shows %d of its 10,200 records", got)
		}
		if got := a.sqlCount(t, "CAT"); got != 10_200 {
			t.Fatalf("after a restart SQL counts %d of the store's 10,200 records", got)
		}
	})

	t.Run("max_size evicts the oldest first and refuses nothing", func(t *testing.T) {
		b := newPublicationDaemon(t, exe, "noloss-fifo", "", "", "keep-all")
		b.start(t)
		var order []string // record digests, in publish order
		at := map[string]int{}
		publish := func(batch string, offset, n int) {
			records := noLossRecords("OMM.fbs", offset, n)
			for _, r := range records {
				sum := sha256.Sum256(r)
				at[hex.EncodeToString(sum[:])] = len(order)
				order = append(order, hex.EncodeToString(sum[:]))
			}
			b.ingest(t, "OMM.fbs", "fifo", batch, bytes.Join(records, nil), n) // fails on anything but HTTP 201
		}
		publish("seed", 20_000, 100)
		readStorage := func() (maxBytes, usedBytes, quotaEvicted int64) {
			var s struct {
				MaxBytes            int64 `json:"max_bytes"`
				UsedBytes           int64 `json:"used_bytes"`
				QuotaEvictedRecords int64 `json:"quota_evicted_records"`
			}
			if err := json.Unmarshal(b.request(t, "GET", "/api/v1/storage", "", nil, http.StatusOK), &s); err != nil {
				t.Fatal(err)
			}
			return s.MaxBytes, s.UsedBytes, s.QuotaEvictedRecords
		}
		_, usedBefore, evictedBefore := readStorage()
		if evictedBefore != 0 {
			t.Fatalf("before quota eviction, GET /api/v1/storage reported quota_evicted_records=%d, want 0", evictedBefore)
		}
		// Each OMM publish also appends one PLOG record (publish.go ->
		// logService.AppendEntryBatch). Record the pre-quota live SQL counts
		// across the store's tables so we can match kStQuotaRecords against
		// every single record evicted by the engine's global FIFO quota pass.
		epmBefore := b.sqlCount(t, "EPM")
		icnBefore := b.sqlCount(t, "ICN")
		plogAtSeed := b.sqlCount(t, "PLOG")
		if plogAtSeed < int64(len(order)) {
			t.Fatalf("expected at least %d PLOG records after seed, got %d", len(order), plogAtSeed)
		}
		plogBase := plogAtSeed - int64(len(order))
		limit := usedBefore + 4<<20
		body, _ := json.Marshal(map[string]string{"max_size": fmt.Sprint(limit)})
		b.request(t, "PUT", "/api/v1/storage", "application/json", body, http.StatusOK)
		// Publish until the store has evicted, then three rounds more.
		evictedAt := -1
		for round := 0; round < 200 && (evictedAt < 0 || round < evictedAt+3); round++ {
			publish(fmt.Sprint("b", round), 30_000+round*2_000, 2_000)
			time.Sleep(1100 * time.Millisecond) // the engine's quota pass runs once a second
			if evictedAt < 0 && round%5 == 4 && len(b.scan(t, "OMM.fbs", "fifo")) < len(order) {
				evictedAt = round
			}
		}
		if evictedAt < 0 {
			t.Fatalf("%d records under a %d-byte max_size and nothing was evicted", len(order), limit)
		}
		time.Sleep(3 * time.Second) // no writes: the last quota pass settles
		// Wait until a storage/count snapshot sees zero evictions in flight so
		// scan, SQL counts, and GET /api/v1/storage observe the same state.
		var (
			kept                                map[string]int
			ommKept, plogKept, epmKept, icnKept int64
			quotaEvicted                        int64
		)
		for attempt := 0; attempt < 5; attempt++ {
			_, _, c0 := readStorage()
			kept = b.scan(t, "OMM.fbs", "fifo")
			ommKept = b.sqlCount(t, "OMM")
			plogKept = b.sqlCount(t, "PLOG")
			epmKept = b.sqlCount(t, "EPM")
			icnKept = b.sqlCount(t, "ICN")
			_, _, c1 := readStorage()
			if c0 == c1 && ommKept == int64(len(kept)) {
				quotaEvicted = c1
				break
			}
			time.Sleep(1500 * time.Millisecond)
		}
		oldest := len(order)
		for digest, n := range kept {
			p, ok := at[digest]
			if !ok || n != 1 {
				t.Fatalf("the store returns a record it was not sent (or %d copies)", n)
			}
			oldest = min(oldest, p)
		}
		evicted := len(order) - len(kept)
		// Every record from the oldest kept one on is there: what is gone is
		// exactly the first `oldest` records published.
		if oldest != evicted || evicted == 0 || len(kept) == 0 {
			t.Fatalf("not first in, first out: %d published, %d kept, the oldest kept is #%d", len(order), len(kept), oldest)
		}
		// Stack #1400 / #1735: GET /api/v1/storage exposes flatsql_stats index
		// 43 (kStQuotaRecords), which must equal every record evicted across
		// the store's tables (OMM + PLOG + any evicted startup records).
		plogEvicted := (plogBase + int64(len(order))) - plogKept
		otherEvicted := max(epmBefore-epmKept, 0) + max(icnBefore-icnKept, 0)
		wantEvicted := int64(evicted) + plogEvicted + otherEvicted
		if quotaEvicted != wantEvicted {
			t.Fatalf("GET /api/v1/storage reported quota_evicted_records=%d, want %d (OMM evicted=%d, PLOG evicted=%d [kept=%d of %d], other evicted=%d [EPM %d->%d, ICN %d->%d])",
				quotaEvicted, wantEvicted, evicted, plogEvicted, plogKept, plogBase+int64(len(order)), otherEvicted, epmBefore, epmKept, icnBefore, icnKept)
		}
		t.Logf("max_size %d bytes: %d OMM published (all accepted), oldest %d OMM evicted in arrival order + %d PLOG + %d other = %d total; GET /api/v1/storage quota_evicted_records=%d, newest %d OMM kept",
			limit, len(order), evicted, plogEvicted, otherEvicted, wantEvicted, quotaEvicted, len(kept))
	})
}
