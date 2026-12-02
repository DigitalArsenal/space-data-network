package format4_test

// The engine's reader pool and heap on the REAL engine (stack #1554). Like
// real_test.go, these need the patched runtime and skip without it unless
// SDN_WASM_REQUIRE_PATCHED=1.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/storage/format4"
)

// openTuned opens a fresh store with the given tuning and heap log interval.
func openTuned(t *testing.T, tu format4.Tuning, heapLog time.Duration) *format4.Engine {
	t.Helper()
	wasm := realWasm(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	e, err := format4.Open(ctx, format4.Options{DataRoot: t.TempDir(), Create: format4.CreateFresh, Cores: 4, Wasm: wasm,
		AOTCacheDir: realAOT(t), CompileOnMiss: true, Tuning: tu, HeapLogEvery: heapLog})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = e.Close(ctx)
	})
	return e
}

// fillOMM registers OMM and writes n records; it returns their CIDs.
func fillOMM(t *testing.T, e *format4.Engine, n int) []string {
	t.Helper()
	spec, err := format4.TypeSpecFor("OMM.fbs")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.RegisterType(spec); err != nil {
		t.Fatal(err)
	}
	var ins []format4.In
	var cids []string
	for i := 0; i < n; i++ {
		in := putIn(ommRecord(uint32(40000+i), "2020-001A", "2026-08-01T00:00:00Z"), 1790000000)
		ins = append(ins, in)
		cids = append(cids, in.CID)
	}
	if _, err := e.Put(ctxT(t), format4.Batch{Type: "OMM", Peer: "p",
		Tags: []format4.Tag{{Provider: "x", Source: "y", Batch: "b"}}, Records: ins}); err != nil {
		t.Fatal(err)
	}
	return cids
}

func stat(t *testing.T, e *format4.Engine, i int) uint64 {
	t.Helper()
	st, err := e.Stats()
	if err != nil {
		t.Fatal(err)
	}
	return st[i]
}

// With the SQLite heap above three quarters of SoftHeap, every read closes
// the reader connection it releases (the pool is empty after each read), so
// the next read reopens the feed file: the churn that stalled the catalog
// builder. With the heap sized to the pools, the connection stays open.
func TestRealEngineReaderChurnUnderHeapPressure(t *testing.T) {
	realWasm(t)
	ctx := ctxT(t)
	for _, c := range []struct {
		name    string
		tuning  format4.Tuning
		churned bool
	}{
		// A 64 KiB SoftHeap puts the line at 48 KiB, under what any open store holds.
		{"heap over the line", format4.Tuning{SoftHeap: 64 << 10, HardHeap: 640 << 20}, true},
		{"heap sized to the pools", format4.Tuning{}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := openTuned(t, c.tuning, -1)
			cids := fillOMM(t, e, 20)
			reads0 := stat(t, e, 23) // kStReads
			kept := 0
			for i := 0; i < 40; i++ {
				rows, err := e.Get(ctx, "OMM", []string{cids[i%len(cids)]}, false, true)
				if err != nil || len(rows) != 1 || len(rows[0].Data) == 0 {
					t.Fatalf("read %d: %d rows, %v", i, len(rows), err)
				}
				if stat(t, e, format4.StatReaderConns) > 0 {
					kept++
				}
			}
			heap := stat(t, e, format4.StatHeap)
			t.Logf("%d reads; heap %d KiB; reads that left a reader connection open: %d of 40",
				stat(t, e, 23)-reads0, heap>>10, kept)
			if c.churned && kept != 0 {
				t.Fatalf("heap %d KiB over a 48 KiB line, yet %d of 40 reads kept their reader connection", heap>>10, kept)
			}
			if !c.churned && kept != 40 {
				t.Fatalf("sized heap (%d KiB in use): only %d of 40 reads kept their reader connection", heap>>10, kept)
			}
		})
	}
}

// The heap log reads the engine's own heap and pool counters, and Close stops
// it before the engine stops.
func TestRealEngineHeapLog(t *testing.T) {
	realWasm(t)
	e := openTuned(t, format4.Tuning{}, 20*time.Millisecond)
	cids := fillOMM(t, e, 20)
	if _, err := e.Get(ctxT(t), "OMM", cids[:1], false, true); err != nil {
		t.Fatal(err)
	}
	st, err := e.Stats()
	if err != nil {
		t.Fatal(err)
	}
	if st[format4.StatHeap] == 0 || st[format4.StatHeapPeak] < st[format4.StatHeap] || st[format4.StatReaderConns] == 0 {
		t.Fatalf("stats: heap %d, peak %d, readers %d", st[format4.StatHeap], st[format4.StatHeapPeak], st[format4.StatReaderConns])
	}
	line, ok := format4.HeapLineForTest(e)
	if !ok || !strings.Contains(line, "format 5: engine heap ") || !strings.Contains(line, " reader connections open (pool ") {
		t.Fatalf("heap line %q (%v)", line, ok)
	}
	t.Log(line)
	time.Sleep(100 * time.Millisecond) // a few log ticks
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := e.Close(ctx); err != nil {
		t.Fatalf("Close with the heap log running: %v", err)
	}
	if _, ok := format4.HeapLineForTest(e); ok {
		t.Fatal("heap line after Close")
	}
}
