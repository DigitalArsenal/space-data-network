package flatsqlrt

// hostio_tier.go: Go handles for the C host I/O module's remote tier
// (hostio_native.c, stack #3224). The C side keeps, per routed file, which
// chunks are local and parks a caller that reaches one that is not; the Go
// side (internal/remotepages) moves the bytes. Nothing here knows a record.

/*
#include <stdlib.h>
#include "hostio_native.h"
*/
import "C"

import (
	"errors"
	"fmt"
	"time"
	"unsafe"
)

// Chunk states (hostio_native.h SDN_HIO_TC_*).
const (
	TierResident = C.SDN_HIO_TC_RESIDENT
	TierEvicted  = C.SDN_HIO_TC_EVICTED
	TierFetching = C.SDN_HIO_TC_FETCHING
	TierEvicting = C.SDN_HIO_TC_EVICTING
)

// TierRoutes is what a store routes to the remote tier.
type TierRoutes struct {
	ChunkBytes  uint64        // a multiple of 64 KiB
	MarginBytes uint64        // a chunk must end this far below the synced end to be evicted
	Wait        time.Duration // how long a caller waits for a fetch before it is refused
	Hold        time.Duration // a chunk written this recently is not evicted
	Suffix      string        // only files whose name ends so (".fsdata")
	Prefixes    []string      // store-relative path prefixes
}

// TierFileInfo is one routed file's state.
type TierFileInfo struct {
	Rel      string
	Synced   uint64 // [0, Synced) synced at the latest good sync, cut by later truncates
	Gen      uint64 // bumps on every truncate, truncating open and unlink
	CutFloor uint64 // lowest truncate since the last take (^0: none)
	FailSeq  uint64
	Unlinked bool
	Chunks   uint32
}

// TierStats are the tier's counters.
type TierStats struct {
	Misses, Refused, Fetched, FetchFailed, Evicted, Punched, PunchFailed uint64
	RefusedCuts                                                          uint64 // truncates refused (they would discard bytes not local)
	Waits                                                                time.Duration
}

// ErrTierNotAttached: the store has no remote tier.
var ErrTierNotAttached = errors.New("flatsqlrt: no remote tier is attached to this store")

// AttachTier routes files to the remote tier. It must run before any
// instance opens a file on the store.
func (s *NativeStore) AttachTier(r TierRoutes) error {
	if s == nil || len(r.Prefixes) == 0 || r.Suffix == "" {
		return errors.New("flatsqlrt: a tier needs a suffix and at least one prefix")
	}
	cs := make([]*C.char, len(r.Prefixes))
	for i, p := range r.Prefixes {
		cs[i] = C.CString(p)
	}
	suffix := C.CString(r.Suffix)
	defer func() {
		for _, c := range cs {
			C.free(unsafe.Pointer(c))
		}
		C.free(unsafe.Pointer(suffix))
	}()
	arr := C.malloc(C.size_t(len(cs)) * C.size_t(unsafe.Sizeof(uintptr(0))))
	defer C.free(arr)
	view := unsafe.Slice((**C.char)(arr), len(cs))
	copy(view, cs)
	waitMs := r.Wait.Milliseconds()
	if waitMs < 1 {
		waitMs = 1
	}
	if C.sdn_hio_tier_attach(s.st, C.uint64_t(r.ChunkBytes), C.uint64_t(r.MarginBytes), C.uint32_t(waitMs), C.uint32_t(r.Hold/time.Second), suffix,
		(**C.char)(arr), C.int(len(cs))) != 0 {
		return fmt.Errorf("flatsqlrt: attach the remote tier (chunk %d bytes, %d prefixes)", r.ChunkBytes, len(r.Prefixes))
	}
	return nil
}

// TierAttached reports whether a tier is attached.
func (s *NativeStore) TierAttached() bool { return s != nil && C.sdn_hio_tier_attached(s.st) != 0 }

// TierRouted reports whether rel (store-relative) is routed.
func (s *NativeStore) TierRouted(rel string) bool {
	c := C.CString(rel)
	defer C.free(unsafe.Pointer(c))
	return C.sdn_hio_tier_routed(s.st, c) != 0
}

// TierAdopt registers a routed file that exists on disk (its holes are
// evicted chunks) and returns its id.
func (s *NativeStore) TierAdopt(rel string) (uint32, error) {
	c := C.CString(rel)
	defer C.free(unsafe.Pointer(c))
	id := C.sdn_hio_tier_adopt(s.st, c)
	if id < 0 {
		return 0, fmt.Errorf("flatsqlrt: adopt %s into the tier: status %d", rel, int32(id))
	}
	return uint32(id), nil
}

// TierCount is the number of file ids (ids are 0..n-1 and never reused).
func (s *NativeStore) TierCount() uint32 { return uint32(C.sdn_hio_tier_count(s.st)) }

// TierInfo reads file id's state; takeCut resets its cut floor.
func (s *NativeStore) TierInfo(id uint32, takeCut bool) (TierFileInfo, error) {
	var o C.sdn_hio_tier_info
	var rel [4097]C.char
	take := C.int(0)
	if takeCut {
		take = 1
	}
	if C.sdn_hio_tier_info_get(s.st, C.uint32_t(id), &o, &rel[0], C.int(len(rel)), take) != 0 {
		return TierFileInfo{}, fmt.Errorf("flatsqlrt: no tier file %d", id)
	}
	return TierFileInfo{
		Rel: C.GoString(&rel[0]), Synced: uint64(o.synced), Gen: uint64(o.gen), CutFloor: uint64(o.cut_floor),
		FailSeq: uint64(o.fail_seq), Unlinked: o.unlinked != 0, Chunks: uint32(o.cap),
	}, nil
}

// TierChunks copies file id's chunk states, sticky bits and last-use seconds.
func (s *NativeStore) TierChunks(id uint32) (state, sticky []uint8, atime []uint32) {
	for n := uint32(64); ; {
		state, sticky, atime = make([]uint8, n), make([]uint8, n), make([]uint32, n)
		got := uint32(C.sdn_hio_tier_chunks(s.st, C.uint32_t(id), (*C.uint8_t)(unsafe.Pointer(&state[0])),
			(*C.uint8_t)(unsafe.Pointer(&sticky[0])), (*C.uint32_t)(unsafe.Pointer(&atime[0])), C.uint32_t(n)))
		if got <= n {
			return state[:got], sticky[:got], atime[:got]
		}
		n = got
	}
}

// TierEvictBegin claims chunk c of file id for eviction while the file is
// still at gen. A nil error means the chunk is EVICTING and must be settled
// with TierEvictEnd.
func (s *NativeStore) TierEvictBegin(id, c uint32, gen uint64) error {
	if rc := C.sdn_hio_tier_evict_begin(s.st, C.uint32_t(id), C.uint32_t(c), C.uint64_t(gen)); rc != 0 {
		return fmt.Errorf("flatsqlrt: chunk %d of tier file %d is not evictable now (%d)", c, id, int(rc))
	}
	return nil
}

// TierEvictEnd settles an eviction: ok makes the chunk EVICTED.
func (s *NativeStore) TierEvictEnd(id, c uint32, ok bool) {
	C.sdn_hio_tier_evict_end(s.st, C.uint32_t(id), C.uint32_t(c), boolInt(ok))
}

// TierNextMiss blocks up to timeout for a chunk a caller is waiting on.
// closed reports that the tier was closed.
func (s *NativeStore) TierNextMiss(timeout time.Duration) (id, c uint32, got, closed bool) {
	var cid, cc C.uint32_t
	switch C.sdn_hio_tier_next_miss(s.st, C.uint32_t(timeout.Milliseconds()), &cid, &cc) {
	case 1:
		return uint32(cid), uint32(cc), true, false
	case 0:
		return 0, 0, false, false
	default:
		return 0, 0, false, true
	}
}

// TierMissDone settles a fetch: ok makes the chunk RESIDENT, else the
// callers waiting on it are refused.
func (s *NativeStore) TierMissDone(id, c uint32, ok bool) {
	C.sdn_hio_tier_miss_done(s.st, C.uint32_t(id), C.uint32_t(c), boolInt(ok))
}

// TierSetSticky keeps chunk c of file id local for the rest of this run.
func (s *NativeStore) TierSetSticky(id, c uint32) {
	C.sdn_hio_tier_set_sticky(s.st, C.uint32_t(id), C.uint32_t(c))
}

// TierFault makes chunk c of file id local, fetching it when evicted.
func (s *NativeStore) TierFault(id, c uint32, wait time.Duration) error {
	if rc := C.sdn_hio_tier_fault(s.st, C.uint32_t(id), C.uint32_t(c), C.uint32_t(wait.Milliseconds())); rc != 0 {
		return fmt.Errorf("flatsqlrt: fault in chunk %d of tier file %d: status %d", c, id, int(rc))
	}
	return nil
}

// TierSetBooting marks chunks read from now on sticky (on) or stops (off).
func (s *NativeStore) TierSetBooting(on bool) { C.sdn_hio_tier_set_booting(s.st, boolInt(on)) }

// TierClose refuses every later miss and wakes TierNextMiss.
func (s *NativeStore) TierClose() { C.sdn_hio_tier_close(s.st) }

// TierStats snapshots the tier's counters.
func (s *NativeStore) TierStats() TierStats {
	var o C.sdn_hio_tier_stats
	C.sdn_hio_tier_get_stats(s.st, &o)
	return TierStats{Misses: uint64(o.misses), Refused: uint64(o.refused), Fetched: uint64(o.fetched),
		FetchFailed: uint64(o.fetch_failed), Evicted: uint64(o.evicted), Punched: uint64(o.punched),
		PunchFailed: uint64(o.punch_failed), RefusedCuts: uint64(o.refused_cuts), Waits: time.Duration(o.waits_ns)}
}

// TierPread reads [off, off+len(dst)) of rel straight from the local file.
func (s *NativeStore) TierPread(rel string, dst []byte, off int64) (int, error) {
	if len(dst) == 0 {
		return 0, nil
	}
	c := C.CString(rel)
	defer C.free(unsafe.Pointer(c))
	n := C.sdn_hio_tier_pread(s.st, c, unsafe.Pointer(&dst[0]), C.int64_t(len(dst)), C.int64_t(off))
	if n < 0 {
		return 0, fmt.Errorf("flatsqlrt: read %s at %d: status %d", rel, off, int64(n))
	}
	return int(n), nil
}

// TierFill writes a fetched chunk into rel at off and syncs it.
func (s *NativeStore) TierFill(rel string, src []byte, off int64) error {
	if len(src) == 0 {
		return nil
	}
	c := C.CString(rel)
	defer C.free(unsafe.Pointer(c))
	if rc := C.sdn_hio_tier_fill(s.st, c, unsafe.Pointer(&src[0]), C.int64_t(len(src)), C.int64_t(off)); rc != 0 {
		return fmt.Errorf("flatsqlrt: fill %s at %d: status %d", rel, off, int(rc))
	}
	return nil
}

// TierPunch deallocates [off, off+n) of rel; the file keeps its size.
func (s *NativeStore) TierPunch(rel string, off, n int64) error {
	c := C.CString(rel)
	defer C.free(unsafe.Pointer(c))
	if rc := C.sdn_hio_tier_punch(s.st, c, C.int64_t(off), C.int64_t(n)); rc != 0 {
		return fmt.Errorf("flatsqlrt: punch %s at %d: status %d", rel, off, int(rc))
	}
	return nil
}

// TierScan reports, per chunk of rel, whether it is a hole or part hole,
// and the file's size.
func (s *NativeStore) TierScan(rel string, chunk uint64, size int64) ([]bool, int64, error) {
	n := (uint64(size) + chunk - 1) / chunk
	buf := make([]uint8, n+1)
	c := C.CString(rel)
	defer C.free(unsafe.Pointer(c))
	got := C.sdn_hio_tier_scan(s.st, c, C.uint64_t(chunk), (*C.uint8_t)(unsafe.Pointer(&buf[0])), C.uint32_t(len(buf)))
	if got < 0 {
		return nil, 0, fmt.Errorf("flatsqlrt: scan %s: status %d", rel, int64(got))
	}
	chunks := (uint64(got) + chunk - 1) / chunk
	if chunks > uint64(len(buf)) {
		chunks = uint64(len(buf))
	}
	out := make([]bool, chunks)
	for i := range out {
		out[i] = buf[i] != 0
	}
	return out, int64(got), nil
}

func boolInt(b bool) C.int {
	if b {
		return 1
	}
	return 0
}
