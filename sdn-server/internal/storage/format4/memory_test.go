package format4

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const gib = uint64(1) << 30

// fakeCgroup writes /proc/self/cgroup naming path and a memory.max file per
// entry of limits (cgroup path -> contents) under a fresh cgroup root.
func fakeCgroup(t *testing.T, path string, limits map[string]string) (procCgroup, root string) {
	t.Helper()
	dir := t.TempDir()
	procCgroup = filepath.Join(dir, "cgroup")
	if err := os.WriteFile(procCgroup, []byte("0::"+path+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	root = filepath.Join(dir, "sys-fs-cgroup")
	for p, v := range limits {
		d := filepath.Join(root, p)
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "memory.max"), []byte(v+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return procCgroup, root
}

// The fd budget's pool on the servers and the builder (readerConnsFor at a
// 16,384 budget).
const fdPool = 2048

func TestEngineMemorySizing(t *testing.T) {
	procCgroup, root := fakeCgroup(t, "/system.slice/sdn-retriever.service", map[string]string{
		"/":                                   "max",
		"/system.slice":                       "max",
		"/system.slice/sdn-retriever.service": "6710886400", // MemoryMax=6.25G
	})
	capped, cappedSource := memoryLimit(7*gib, procCgroup, root)
	if capped != 6710886400 || cappedSource != "cgroup memory.max at /system.slice/sdn-retriever.service" {
		t.Fatalf("cgroup limit %d (%s), want 6710886400 from the service's memory.max", capped, cappedSource)
	}
	for _, c := range []struct {
		name                 string
		limit                uint64
		softMiB, hardMiB     uint64
		readers, readerKiB   uint32
		readerMiB, writerMiB uint64
	}{
		// The catalog builder: the pools' need applies (an eighth of the limit is 32 GiB).
		{"256 GiB physical", 256 * gib, 2048, 2275, 2048, 512, 1024, 256},
		// host-01: an eighth of 7 GiB caps the heap; each reader's cache shrinks to fit.
		{"7 GiB physical", 7 * gib, 896, 995, 2048, 152, 304, 256},
		// host-02: the unit's 6.25 GiB MemoryMax is the limit; caches at their floor, then fewer readers.
		{"6.25 GiB cgroup cap", capped, 800, 888, 1952, 128, 244, 256},
		// Under 4.5 GiB the engine default holds.
		{"2 GiB physical", 2 * gib, 576, 640, 832, 128, 104, 256},
	} {
		t.Run(c.name, func(t *testing.T) {
			tu, m := sizeEngineMemory(Tuning{}, fdPool, c.limit, "test")
			if tu.SoftHeap != c.softMiB*mib || tu.HardHeap != c.hardMiB*mib || tu.ReaderConns != c.readers || tu.ReaderCacheKiB != c.readerKiB {
				t.Fatalf("SoftHeap %d MiB, HardHeap %d MiB, %d readers of %d KiB; want %d MiB, %d MiB, %d of %d KiB",
					tu.SoftHeap/mib, tu.HardHeap/mib, tu.ReaderConns, tu.ReaderCacheKiB, c.softMiB, c.hardMiB, c.readers, c.readerKiB)
			}
			if m.SoftHeap != tu.SoftHeap || m.HardHeap != tu.HardHeap || m.ReaderConns != tu.ReaderConns || m.ReaderCacheKiB != tu.ReaderCacheKiB ||
				m.ReaderCacheBytes != c.readerMiB*mib || m.WriterCacheBytes != c.writerMiB*mib || m.Limit != c.limit {
				t.Fatalf("reported sizing %+v does not match the tuning %+v", m, tu)
			}
			if pools, line := m.ReaderCacheBytes+m.WriterCacheBytes, m.pressureLine(); pools > line {
				t.Fatalf("reader and writer caches %d MiB pass the heap line %d MiB", pools/mib, line/mib)
			}
		})
	}
}

// Whatever the limit and the fd budget, the reader and writer caches fit
// under the line where the engine starts closing idle readers, and SoftHeap
// stays between the engine default and an eighth of the limit.
func TestEngineMemoryPoolsUnderHeapLine(t *testing.T) {
	limits := []uint64{0, 512 * mib, 1 * gib, 2 * gib, 4 * gib, 4*gib + 512*mib, 6710886400, 7 * gib, 8 * gib, 16 * gib, 64 * gib, 256 * gib, 1024 * gib}
	for _, limit := range limits {
		for _, budget := range []int{1024, 4096, 6400, 16384} {
			fdReaders := readerConnsFor(budget, 0)
			tu, m := sizeEngineMemory(Tuning{}, fdReaders, limit, "test")
			if pools, line := m.ReaderCacheBytes+m.WriterCacheBytes, m.pressureLine(); pools > line {
				t.Errorf("limit %d MiB, budget %d: caches %d MiB pass the heap line %d MiB", limit/mib, budget, pools/mib, line/mib)
			}
			if tu.SoftHeap < engineSoftHeap || tu.HardHeap < tu.SoftHeap || tu.HardHeap < engineHardHeap {
				t.Errorf("limit %d MiB, budget %d: SoftHeap %d MiB, HardHeap %d MiB under the engine default",
					limit/mib, budget, tu.SoftHeap/mib, tu.HardHeap/mib)
			}
			if limit > 0 && tu.SoftHeap > max(engineSoftHeap, limit/heapLimitShare) {
				t.Errorf("limit %d MiB, budget %d: SoftHeap %d MiB passes an eighth of the limit", limit/mib, budget, tu.SoftHeap/mib)
			}
			if tu.ReaderConns < engineReaderConns || tu.ReaderConns > fdReaders {
				t.Errorf("limit %d MiB, budget %d: %d readers outside %d..%d", limit/mib, budget, tu.ReaderConns, engineReaderConns, fdReaders)
			}
			if tu.ReaderCacheKiB < minReaderCacheKiB || tu.ReaderCacheKiB > engineReaderCacheKiB {
				t.Errorf("limit %d MiB, budget %d: %d KiB reader cache outside %d..%d", limit/mib, budget, tu.ReaderCacheKiB,
					minReaderCacheKiB, engineReaderCacheKiB)
			}
			// The pool only shrinks once every reader's cache is at its floor.
			if tu.ReaderConns < fdReaders && tu.ReaderCacheKiB != minReaderCacheKiB {
				t.Errorf("limit %d MiB, budget %d: %d of %d readers with %d KiB caches", limit/mib, budget, tu.ReaderConns, fdReaders, tu.ReaderCacheKiB)
			}
		}
	}
}

// Configured fields are kept; only the zero ones are sized.
func TestEngineMemoryKeepsConfiguredTuning(t *testing.T) {
	tu, _ := sizeEngineMemory(Tuning{SoftHeap: 1 * gib, HardHeap: 3 * gib / 2, ReaderConns: 1500}, fdPool, 7*gib, "test")
	if tu.SoftHeap != 1*gib || tu.HardHeap != 3*gib/2 || tu.ReaderConns != 1500 {
		t.Fatalf("configured tuning changed: %+v", tu)
	}
	// A configured SoftHeap still bounds a sized pool: 5/8 of 1 GiB less the
	// writers' 256 MiB is 384 MiB, 192 KiB for each of 2,048 readers.
	tu, m := sizeEngineMemory(Tuning{SoftHeap: 1 * gib}, fdPool, 256*gib, "test")
	if tu.ReaderConns != fdPool || tu.ReaderCacheKiB != 192 || tu.HardHeap != 1137*mib || m.ReaderCacheBytes+m.WriterCacheBytes > m.pressureLine() {
		t.Fatalf("pool under a configured 1 GiB SoftHeap: %+v %+v", tu, m)
	}
	// A configured cache size is kept: 128 KiB readers fit the fd budget's whole pool on 7 GiB.
	tu, _ = sizeEngineMemory(Tuning{ReaderCacheKiB: 128, WriterConns: 16}, fdPool, 7*gib, "test")
	if tu.ReaderConns != fdPool || tu.ReaderCacheKiB != 128 {
		t.Fatalf("128 KiB readers on 7 GiB: %d of %d KiB, want the fd budget's %d", tu.ReaderConns, tu.ReaderCacheKiB, fdPool)
	}
	// A configured pool is kept and its caches sized: 244 MiB over 600 readers on host-02.
	tu, _ = sizeEngineMemory(Tuning{ReaderConns: 600}, fdPool, 6710886400, "test")
	if tu.ReaderConns != 600 || tu.ReaderCacheKiB != 416 || tu.SoftHeap != 800*mib {
		t.Fatalf("600 configured readers under 6.25 GiB: %+v", tu)
	}
}

func TestMemoryLimitSources(t *testing.T) {
	// No cgroup file (macOS, or not Linux): physical RAM.
	if l, s := memoryLimit(256*gib, filepath.Join(t.TempDir(), "absent"), t.TempDir()); l != 256*gib || s != "physical RAM" {
		t.Fatalf("no cgroup: %d (%s)", l, s)
	}
	// "max" all the way up: physical RAM.
	p, r := fakeCgroup(t, "/system.slice/sdn.service", map[string]string{"/system.slice": "max", "/system.slice/sdn.service": "max"})
	if l, s := memoryLimit(7*gib, p, r); l != 7*gib || s != "physical RAM" {
		t.Fatalf("unlimited cgroup: %d (%s)", l, s)
	}
	// A parent's lower limit wins over the unit's own.
	p, r = fakeCgroup(t, "/system.slice/sdn.service", map[string]string{"/system.slice": "4294967296", "/system.slice/sdn.service": "6710886400"})
	if l, s := memoryLimit(7*gib, p, r); l != 4*gib || !strings.HasSuffix(s, "at /system.slice") {
		t.Fatalf("parent limit: %d (%s)", l, s)
	}
	// A cgroup limit above physical RAM does not count.
	p, r = fakeCgroup(t, "/", map[string]string{"/": "68719476736"})
	if l, s := memoryLimit(7*gib, p, r); l != 7*gib || s != "physical RAM" {
		t.Fatalf("cgroup above RAM: %d (%s)", l, s)
	}
	// Physical RAM unknown: the cgroup limit, else unknown (the pools' need applies).
	if l, s := memoryLimit(0, p, r); l != 64*gib || !strings.HasPrefix(s, "cgroup memory.max") {
		t.Fatalf("unknown RAM with a cgroup: %d (%s)", l, s)
	}
	if l, s := memoryLimit(0, filepath.Join(t.TempDir(), "absent"), t.TempDir()); l != 0 || s != "unknown" {
		t.Fatalf("unknown RAM, no cgroup: %d (%s)", l, s)
	}
}
