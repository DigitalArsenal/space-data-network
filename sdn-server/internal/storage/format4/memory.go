package format4

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	sysmem "github.com/pbnjay/memory"
)

// The engine's SQLite heap and reader pool, sized from the memory limit
// (stack #1554).
//
// The engine closes idle reader connections while its SQLite heap (every
// SQLite allocation, stat 29) is above three quarters of Tuning.SoftHeap, up
// to an eighth of the pool per release, and refuses an allocation past
// HardHeap. Its defaults, 576 MiB and 640 MiB, predate the pool sized from the
// fd budget (readerConnsFor): 2,048 readers of 512 KiB is a 1 GiB cache
// budget, more than twice the 432 MiB line. A long-running catalog builder
// sat above the line with no idle reader left, so the pool closed every
// connection it got back and every read reopened its feed file (half the
// busy samples were opens; its flows stalled at their budgets).
//
// So SoftHeap is the pools' need: the reader and writer caches take five
// eighths of it, leaving an eighth below the line for statements and the rest
// of SQLite. It never goes below the engine default, and never above an
// eighth of the memory limit, the lower of the cgroup v2 memory.max and
// physical RAM. An eighth keeps the engine a minor tenant where memory is
// tight: on a 7 GiB server it is 896 MiB, 256 MiB over the default, while the
// Go heap, libp2p and the page cache keep the rest; on the 256 GiB builder the
// pools' 2 GiB need applies. When the limit caps SoftHeap, the readers' page
// caches shrink first, to no less than a quarter of the default, because a
// pool smaller than a type's feed count reopens connections on every
// type-wide read (readerConnsFor); only then does the pool shrink, never below
// the engine's own 256. So the heap rule is relief under pressure, not the
// steady state. HardHeap keeps the default's ratio, ten ninths of SoftHeap.
// Nonzero Tuning fields are kept as configured.
const (
	mib                  = uint64(1) << 20
	engineSoftHeap       = 576 * mib // flatsql p4 Config.softHeap
	engineHardHeap       = 640 * mib // flatsql p4 Config.hardHeap
	engineReaderCacheKiB = 512       // flatsql p4 Config.readerCacheKiB
	engineWriterCacheKiB = 4096      // flatsql p4 Config.writerCacheKiB
	minReaderCacheKiB    = 128       // the smallest page cache a sized reader gets
	heapLimitShare       = 8         // SoftHeap is at most the limit / heapLimitShare
)

// engineMemory is how Open sized the engine's heap and reader pool.
type engineMemory struct {
	Limit            uint64 // bytes this process may use (0: unknown)
	LimitSource      string // where Limit came from
	SoftHeap         uint64
	HardHeap         uint64
	ReaderConns      uint32
	ReaderCacheKiB   uint32 // each reader's page cache
	ReaderCacheBytes uint64 // ReaderConns x ReaderCacheKiB: the pool's cache budget
	WriterCacheBytes uint64 // WriterConns x WriterCacheKiB
}

// pressureLine is the heap above which the engine closes idle readers.
func (m engineMemory) pressureLine() uint64 { return m.SoftHeap / 4 * 3 }

// sizeEngineMemory fills t's zero SoftHeap, HardHeap, ReaderCacheKiB and
// ReaderConns. fdReaders is the pool the fd budget allows (readerConnsFor);
// limit is the memory limit in bytes (0: unknown, the pools' need applies).
func sizeEngineMemory(t Tuning, fdReaders uint32, limit uint64, source string) (Tuning, engineMemory) {
	readerKiB := uint64(t.ReaderCacheKiB)
	if readerKiB == 0 {
		readerKiB = engineReaderCacheKiB
	}
	writerConns := uint64(t.WriterConns)
	if writerConns == 0 {
		writerConns = engineWriterConns
	}
	writerKiB := uint64(t.WriterCacheKiB)
	if writerKiB == 0 {
		writerKiB = engineWriterCacheKiB
	}
	writers := writerConns * writerKiB << 10
	conns := t.ReaderConns
	if conns == 0 {
		conns = fdReaders
	}
	if t.SoftHeap == 0 {
		soft := (uint64(conns)*readerKiB<<10 + writers) / 5 * 8
		if limit > 0 && soft > limit/heapLimitShare {
			soft = limit / heapLimitShare
		}
		t.SoftHeap = max(soft&^(mib-1), engineSoftHeap)
	}
	// Readers take what five eighths of SoftHeap leaves after the writers:
	// first a smaller page cache each, then fewer of them.
	var room uint64
	if pools := t.SoftHeap / 8 * 5; pools > writers {
		room = pools - writers
	}
	if t.ReaderCacheKiB == 0 {
		readerKiB = min(max(room>>10/uint64(conns), minReaderCacheKiB), engineReaderCacheKiB)
		t.ReaderCacheKiB = uint32(readerKiB)
	}
	if t.ReaderConns == 0 {
		conns = uint32(min(uint64(conns), max(room/(readerKiB<<10), engineReaderConns)))
		t.ReaderConns = conns
	}
	if t.HardHeap == 0 {
		t.HardHeap = max((t.SoftHeap/9*10)&^(mib-1), engineHardHeap)
	}
	return t, engineMemory{
		Limit: limit, LimitSource: source,
		SoftHeap: t.SoftHeap, HardHeap: t.HardHeap,
		ReaderConns:      t.ReaderConns,
		ReaderCacheKiB:   t.ReaderCacheKiB,
		ReaderCacheBytes: uint64(t.ReaderConns) * readerKiB << 10,
		WriterCacheBytes: writers,
	}
}

// hostMemoryLimit is the memory this process may use: the lower of physical
// RAM and the cgroup v2 memory.max of its cgroup and every ancestor.
func hostMemoryLimit() (uint64, string) {
	return memoryLimit(sysmem.TotalMemory(), "/proc/self/cgroup", "/sys/fs/cgroup")
}

func memoryLimit(physical uint64, procCgroup, cgroupRoot string) (uint64, string) {
	limit, source := physical, "physical RAM"
	if physical == 0 {
		source = "unknown"
	}
	if cg, at, ok := cgroupMemoryMax(procCgroup, cgroupRoot); ok && (limit == 0 || cg < limit) {
		limit, source = cg, "cgroup memory.max at "+at
	}
	return limit, source
}

// cgroupMemoryMax is the lowest memory.max on the process's cgroup v2 path
// and where it is set; false when no file on the path sets a number ("max",
// no cgroup v2, not Linux).
func cgroupMemoryMax(procCgroup, root string) (uint64, string, bool) {
	b, err := os.ReadFile(procCgroup)
	if err != nil {
		return 0, "", false
	}
	path := ""
	for _, line := range strings.Split(string(b), "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "0::"); ok {
			path = rest
			break
		}
	}
	if path == "" {
		return 0, "", false
	}
	var low uint64
	at, found := "", false
	for p := filepath.Clean("/" + path); ; p = filepath.Dir(p) {
		if v, err := os.ReadFile(filepath.Join(root, p, "memory.max")); err == nil {
			if n, err := strconv.ParseUint(strings.TrimSpace(string(v)), 10, 64); err == nil && (!found || n < low) {
				low, at, found = n, p, true
			}
		}
		if p == "/" {
			break
		}
	}
	return low, at, found
}

// sizeText prints a byte count in KiB under 1 MiB, in MiB under 10 GiB, and
// in GiB from there.
func sizeText(n uint64) string {
	switch {
	case n >= 10<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%d MiB", n>>20)
	}
	return fmt.Sprintf("%d KiB", n>>10)
}

// Engine stats entries read by the heap log (flatsql p4 kSt order, contract
// §3.10).
const (
	statWriterConns = 26 // writer connections open
	statReaderConns = 27 // reader connections open (the pool)
	statHeap        = 29 // SQLite heap in use
	statHeapPeak    = 30 // its high-water mark since start
)

// DefaultHeapLogEvery is how often Open's engine logs its heap and pools.
const DefaultHeapLogEvery = 30 * time.Minute

// startHeapLog logs the engine's heap and pools every interval (0: the
// default; negative: never). It reads the engine's stats and changes nothing.
func (e *Engine) startHeapLog(every time.Duration) {
	if every < 0 {
		return
	}
	if every == 0 {
		every = DefaultHeapLogEvery
	}
	e.heapStop = make(chan struct{})
	e.heapDone = make(chan struct{})
	go func() {
		defer close(e.heapDone)
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-e.heapStop:
				return
			case <-t.C:
				if line, ok := e.heapLine(); ok {
					log.Info(line)
				}
			}
		}
	}()
}

// heapLine is one heap log line, from the engine's stats.
func (e *Engine) heapLine() (string, bool) {
	st, err := e.Stats()
	if err != nil || len(st) <= statHeapPeak {
		return "", false
	}
	return fmt.Sprintf("format 5: engine heap %s in use, peak %s (idle readers close above %s, hard limit %s); "+
		"%d reader connections open (pool %d), %d writer connections",
		sizeText(st[statHeap]), sizeText(st[statHeapPeak]), sizeText(e.mem.pressureLine()), sizeText(e.mem.HardHeap),
		st[statReaderConns], e.mem.ReaderConns, st[statWriterConns]), true
}

// stopHeapLog ends the heap log and waits up to wait for a stats call in
// flight, so Close never stops the engine under one.
func (e *Engine) stopHeapLog(wait time.Duration) {
	if e.heapStop == nil {
		return
	}
	close(e.heapStop)
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-e.heapDone:
	case <-t.C:
	}
}
