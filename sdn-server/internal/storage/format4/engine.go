package format4

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	logging "github.com/ipfs/go-log/v2"

	"github.com/spacedatanetwork/sdn-server/internal/flatsqlrt"
	"github.com/spacedatanetwork/sdn-server/internal/storage/format2"
	"github.com/spacedatanetwork/sdn-server/internal/storage/format4/internal/cidv1"
	"github.com/spacedatanetwork/sdn-server/internal/storage/format4/marker"
)

var log = logging.Logger("format5")

// Format-4 operations execute their SQL inside the engine. Report the actual
// operation counters here; the control instance's statement logger cannot see
// a HEAD walking a partition through many individually short indexed reads.
var slowOperationThreshold = func() time.Duration {
	if v := strings.TrimSpace(os.Getenv("SDN_FLATSQL_SLOW_QUERY_MS")); v != "" {
		var ms int64
		if _, err := fmt.Sscanf(v, "%d", &ms); err == nil {
			if ms <= 0 {
				return 0
			}
			return time.Duration(ms) * time.Millisecond
		}
	}
	return 250 * time.Millisecond
}()

// Options opens the format-5 engine. ConvertFormat4 accepts a private format-4 copy.
type Options struct {
	UnlimitedVisibility bool
	DataRoot            string // <data>; the engine root is <data>/fsql5
	Create              CreateMode
	GseqFloor           uint64 // CreateFresh / CreateForMigration
	Cores               int    // 0 = runtime.NumCPU()
	Tuning              Tuning
	Wasm                []byte // nil = flatsqlrt.P4ThreadsWasm()
	AOTCacheDir         string
	CompileOnMiss       bool                   // tests and prewarm only
	ControlBudget       time.Duration          // offline conversion can exceed the normal recovery budget
	ConversionFeeds     uint64                 // host inventory of format-4 feed indexes, used only by ConvertFormat4
	Store               *flatsqlrt.NativeStore // the node's shared native I/O store, as format 2
	FDBudget            int                    // open-fd budget of the instance's host I/O (0: flatsqlrt.P4FDBudget); sizes Tuning.ReaderConns when that is 0, within the memory bound (memory.go)
	HeapLogEvery        time.Duration          // how often the engine logs its heap and pools (0: DefaultHeapLogEvery; negative: never)
	OnFailure           func(error)            // instance trapped or hung; the Engine is fenced
	Serialize           SerializeMode          // call gate (SerializeOff: none); a diagnostic control, see SerializeMode

	// RequestDeadline bounds every request whose caller set no earlier
	// deadline (0: DefaultRequestDeadline; negative: none). QUOTA_GC and
	// REBUILD are not bounded.
	RequestDeadline time.Duration
	// WriteHang fences the engine as hung when a write request stays
	// unanswered this long while no QUOTA_GC or REBUILD runs (0:
	// DefaultWriteHang; negative: never). OnFailure then runs as for a trap.
	WriteHang time.Duration
	// Tier routes files of the engine's own store to a remote tier (nil:
	// off; stack #3224). It cannot be combined with Store.
	Tier flatsqlrt.TierAttacher
}

// The request bounds. The node calls the engine with the store's lifetime
// context, so a request the engine never answers would wait for as long as
// the store is open: on 2026-11-14 (flatsql 3.12.1, engine head 70026dcb) a
// node's writes stopped being answered for good while reads went on, and the
// in-process reproducer showed a write unanswered for 4m33s with the
// engine's writer thread looping in checkpointAppend and nothing trapping, so
// nothing fenced the engine. With these bounds such a write fences the engine
// (the store reopens it, as after a trap) and no request waits forever.
//
// The engine compacts a feed on its type's writer and does not tell the node,
// so a write waits for the whole copy (3.2 GB of PRR on the production hosts,
// whose live records alone take about 70 s to read there; stack #2034).
// WriteHang must outlast that: a fence in the middle reopens the store and the
// copy starts over. RequestDeadline must stay above WriteHang, because a write
// that gives up first ends its own guard and nothing fences the engine.
const (
	DefaultRequestDeadline = 15 * time.Minute
	DefaultWriteHang       = 10 * time.Minute
)

// ErrUnanswered: the engine did not answer a request within its request
// deadline (the request was canceled; a write may still commit).
var ErrUnanswered = errors.New("format5: the engine did not answer within the request deadline")

// ErrWriteHang is the cause the engine is fenced with when a write stays
// unanswered past Options.WriteHang.
var ErrWriteHang = errors.New("format5: write path hung")

// SerializeMode selects the Engine's call gate: one request of the gated kind
// inside the engine at a time, the others wait on the Go side (bounded by
// their ctx). It is a DIAGNOSTIC control for the concurrent-load reproducer
// (TestFormat4ConcurrentFlowLoad), not a guard: on 2026-11-14 the engine
// (flatsql 3.12.1, head 70026dcb) trapped as often with every call
// serialized as without the gate, so it does not remove that defect. The
// daemon leaves it off.
type SerializeMode uint8

const (
	SerializeOff    SerializeMode = iota // no gate: the engine's own concurrency
	SerializeWrites                      // one write request at a time; reads are free
	SerializeAll                         // one request or control call at a time
)

// Control exports (contract §3.3), called on the instance's exec thread.
const (
	exportRegisterType = "flatsql_register_type"
	exportSetQuota     = "flatsql_set_quota"
	exportActivate     = "flatsql_activate"
	exportStats        = "flatsql_stats"
	statsEntries       = 40 // §3.10; the engine may append more
	statsCap           = 8 * 256
)

// control is the instance's control surface (*flatsqlrt.P4Instance).
type control interface {
	ControlBytes(export string, in []byte) (int32, error)
	ControlCall(export string, args ...interface{}) (int32, error)
	ControlOut(export string, capacity int) ([]byte, int32, error)
	StopWithin(deadline time.Duration) (int32, error)
}

// Engine is the format-4 store over the real engine.
type Engine struct {
	ctl     control
	mb      *mailbox
	reqCap  int // the write pool's request bytes
	readCap int // the read pool's request bytes (C-6: 64 KiB by default)
	fenced  atomic.Pointer[error]
	closing atomic.Bool
	once    sync.Once
	stopErr error
	memo    memo // counter answers kept between writes (memo.go)

	// gate is the call gate of Options.Serialize (nil: none). A buffered
	// channel, so a waiter leaves when its ctx ends.
	gate      chan struct{}
	serialize SerializeMode

	deadline  time.Duration // Options.RequestDeadline resolved (0: none)
	writeHang time.Duration // Options.WriteHang resolved (0: never)
	longOps   atomic.Int32  // QUOTA_GC and REBUILD requests in flight
	dropWrite atomic.Bool   // DropNextWriteForTest

	mem      engineMemory  // how Open sized the heap and reader pool (memory.go)
	heapStop chan struct{} // closed by Close: ends the heap log (nil: none)
	heapDone chan struct{} // closed when the heap log has returned
}

// DropNextWriteForTest makes the next PUT, SUPERSEDE or DELETE request
// unanswerable: it is written into a slot but never queued, so no engine
// thread sees it and its caller waits as for an engine that stopped
// answering writes. For the store's write-hang tests only.
func (e *Engine) DropNextWriteForTest() { e.dropWrite.Store(true) }

// configure applies the Options that shape the Go side of the Engine.
func (e *Engine) configure(opt Options) {
	e.serialize = opt.Serialize
	if opt.Serialize != SerializeOff {
		e.gate = make(chan struct{}, 1)
	}
	e.deadline = resolveBound(opt.RequestDeadline, DefaultRequestDeadline)
	e.writeHang = resolveBound(opt.WriteHang, DefaultWriteHang)
}

func resolveBound(d, def time.Duration) time.Duration {
	switch {
	case d < 0:
		return 0
	case d == 0:
		return def
	}
	return d
}

// longOp reports the maintenance requests that may run for minutes.
func longOp(op uint32) bool { return op == opQuotaGC || op == opRebuild }

// bound is a request's context: the caller's, ended after the request
// deadline unless the caller's own deadline comes first.
func (e *Engine) bound(ctx context.Context, op uint32) (context.Context, context.CancelFunc) {
	if e.deadline <= 0 || longOp(op) {
		return ctx, func() {}
	}
	if d, ok := ctx.Deadline(); ok && time.Until(d) <= e.deadline {
		return ctx, func() {}
	}
	return context.WithTimeoutCause(ctx, e.deadline, ErrUnanswered)
}

// failed maps a request's error: the request deadline's own expiry is
// ErrUnanswered (and still context.DeadlineExceeded), the rest as stopped.
func (e *Engine) failed(ctx context.Context, op string, err error) error {
	if errors.Is(err, context.DeadlineExceeded) && errors.Is(context.Cause(ctx), ErrUnanswered) {
		return fmt.Errorf("format5: %s: %w after %s: %w", op, ErrUnanswered, e.deadline, err)
	}
	return e.stopped(op, err)
}

// watch guards one write request from submit to answer: unanswered for
// writeHang while no long request is in flight, it fences the engine (hung).
// The returned stop ends the guard.
func (e *Engine) watch(op uint32, class Class) (stop func()) {
	if longOp(op) {
		e.longOps.Add(1)
		return func() { e.longOps.Add(-1) }
	}
	if class != ClassWrite || e.writeHang <= 0 {
		return func() {}
	}
	var (
		mu    sync.Mutex
		done  bool
		timer *time.Timer
		fire  func()
	)
	since := time.Now()
	fire = func() {
		mu.Lock()
		if done {
			mu.Unlock()
			return
		}
		if e.longOps.Load() > 0 { // a QUOTA_GC or REBUILD may hold the writer
			timer = time.AfterFunc(e.writeHang, fire)
			mu.Unlock()
			return
		}
		done = true
		mu.Unlock()
		e.hung(opNames[op], time.Since(since))
	}
	mu.Lock()
	timer = time.AfterFunc(e.writeHang, fire)
	mu.Unlock()
	return func() {
		mu.Lock()
		done = true
		timer.Stop()
		mu.Unlock()
	}
}

// fencer is the instance's fence (*flatsqlrt.P4Instance): host I/O revoked,
// the instance stopped, OnFailure run, as for a trap.
type fencer interface{ Fence(cause error) }

// hung fences the engine whose write op has been unanswered for waited.
func (e *Engine) hung(op string, waited time.Duration) {
	if e.live(op) != nil {
		return // fenced or closing already
	}
	cause := fmt.Errorf("%w: %s unanswered for %s", ErrWriteHang, op, waited.Round(time.Millisecond))
	log.Errorf("format 5: write %s unanswered for %s; fencing the engine as hung (the store reopens it)", op, waited.Round(time.Second))
	if f, ok := e.ctl.(fencer); ok {
		f.Fence(cause)
		return
	}
	e.fence(cause)
}

// enter takes the call gate for one request (write: a ClassWrite request)
// when the mode covers it; held says whether leave must be called.
func (e *Engine) enter(ctx context.Context, write bool) (held bool, err error) {
	if e.gate == nil || (e.serialize == SerializeWrites && !write) {
		return false, nil
	}
	select {
	case e.gate <- struct{}{}:
		return true, nil
	default:
	}
	select {
	case e.gate <- struct{}{}:
		return true, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

func (e *Engine) leave(held bool) {
	if held {
		<-e.gate
	}
}

// control runs a control call under the gate (SerializeAll only).
func (e *Engine) control(fn func() (int32, error)) (int32, error) {
	held, err := e.enter(context.Background(), false)
	if err != nil {
		return 0, err
	}
	defer e.leave(held)
	return fn()
}

var _ API = (*Engine)(nil)

var ErrUnlimitedRelationsUnsupported = flatsqlrt.ErrP4Capabilities

// Open initializes and starts the engine (init + start). *Engine implements
// API.
func Open(ctx context.Context, opt Options) (*Engine, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	root := strings.TrimSpace(opt.DataRoot)
	if root == "" || !filepath.IsAbs(root) {
		return nil, fmt.Errorf("format5: the data root %q is not an absolute path", opt.DataRoot)
	}
	if err := checkDataRoot(root, opt.Create); err != nil {
		return nil, err
	}
	wasm := opt.Wasm
	if wasm == nil {
		wasm = flatsqlrt.P4ThreadsWasm()
	}
	if len(wasm) == 0 {
		return nil, flatsqlrt.ErrNoP4Artifact
	}
	if opt.Create != OpenExisting && opt.Store == nil {
		// The host opens the data root before the capability probe. Engine
		// files remain absent until that probe succeeds and initialization runs.
		if err := os.MkdirAll(root, 0o700); err != nil {
			return nil, fmt.Errorf("format5: %w", err)
		}
	}
	engineRoot := filepath.Join(root, marker.Dir)
	if opt.Store == nil {
		// The engine's DAG caches keep scratch files under <engine root>/dagcache
		// (FlatSQL 3.12.18+, stack #1366, #1735). They hold nothing the streams do
		// not, and an engine that was fenced or killed never unlinks them, so every
		// open, a reopen after a fence included, starts with none.
		if err := os.RemoveAll(filepath.Join(engineRoot, "dagcache")); err != nil {
			log.Warnf("format 5: the DAG cache scratch files could not be removed: %v", err)
		}
	}
	if opt.Create == OpenExisting || opt.Create == CreateFresh {
		// A layout-2 init refuses the whole store at a registration of a
		// reserved identifier a format-4 conversion kept (catalog.go).
		retired, err := retireReservedRegistrations(engineRoot)
		if err != nil {
			return nil, err
		}
		for _, r := range retired {
			log.Warnf("format 5: %s registers %s, a file identifier format 5 reserves for its own frames, and holds no records "+
				"(a format-4 registration the store conversion kept); removed it from the type catalog, which a layout-2 store "+
				"cannot open with it listed (stack #1563)", r.Spec, r.Identifier)
		}
		if opt.Store == nil && opt.Tier == nil {
			if pruned, err := PruneEmptyAndRetiredFeeds(engineRoot); err != nil {
				log.Warnf("format 5: empty/retired feed stream sweep failed (continuing open): %v", err)
			} else if pruned.EmptyFeedsPruned > 0 || pruned.RetiredGensPruned > 0 {
				log.Infof("format 5: pruned %d empty feed(s) and %d retired stream generation(s) (%d stream file(s), %s freed)",
					pruned.EmptyFeedsPruned, pruned.RetiredGensPruned, pruned.StreamFilesRemoved, sizeText(uint64(pruned.BytesFreed)))
			}
		}
	}
	fdBudget, basis := flatsqlrt.P4FDBudget(opt.FDBudget)
	limit, source := hostMemoryLimit()
	var mem engineMemory
	opt.Tuning, mem = sizeEngineMemory(opt.Tuning, readerConnsFor(fdBudget, opt.Tuning.WriterConns), limit, source)
	log.Infof("format 5: host I/O fd budget %d (%s); memory limit %s (%s); engine heap soft %s, hard %s "+
		"(idle readers close above %s); %d reader connections of %d KiB cache, reader cache budget %s, writer cache budget %s",
		fdBudget, basis, sizeText(mem.Limit), mem.LimitSource, sizeText(mem.SoftHeap), sizeText(mem.HardHeap),
		sizeText(mem.pressureLine()), mem.ReaderConns, mem.ReaderCacheKiB, sizeText(mem.ReaderCacheBytes),
		sizeText(mem.WriterCacheBytes))
	e := &Engine{mem: mem}
	e.configure(opt)
	var required uint32
	if opt.UnlimitedVisibility {
		required = 1
	}
	inst, err := flatsqlrt.OpenP4Instance(flatsqlrt.P4Config{
		RequiredCapabilities: required,
		Wasm:                 wasm, AOTCacheDir: opt.AOTCacheDir, CompileOnMiss: opt.CompileOnMiss,
		Store: opt.Store, StoreRoot: root, FDBudget: fdBudget, InitConfig: encodeConfig(engineRoot, opt),
		ControlBudget: opt.ControlBudget, Tier: opt.Tier,
		OnFailure: func(_ *flatsqlrt.P4Instance, cause error) {
			e.fence(cause)
			if opt.OnFailure != nil {
				opt.OnFailure(cause)
			}
		},
	})
	if err != nil {
		var ce *flatsqlrt.P4CallError
		if errors.As(err, &ce) {
			msg := err.Error()
			if ce.Status == StatusCorrupt && ce.Export == "flatsql_init" {
				// The engine keeps its reason inside the instance; name the
				// file from what Go can read.
				if fault := registrationFault(engineRoot); fault != "" {
					msg += "; the first registration a layout-2 init cannot open: " + fault
				} else {
					msg += "; the engine does not name the file, and every registration the type catalog " +
						filepath.Join(engineRoot, catalogDir, catalogFile) + " lists reads"
				}
			}
			return nil, &StatusError{Op: "init", Status: ce.Status, Msg: msg}
		}
		return nil, err
	}
	if err := e.attach(inst.Memory(), inst, inst, inst.EngineLayout()); err != nil {
		_, _ = inst.StopWithin(10 * time.Second)
		return nil, err
	}
	e.startHeapLog(opt.HeapLogEvery)
	return e, nil
}

// The engine's reader-connection pool, sized from the host fd budget.
//
// The engine keeps idle reader connections, one per feed file read, and
// closes the least recently used past Tuning.ReaderConns (its default 256),
// past ReaderConns x ReaderCacheKiB of page cache, or when its heap passes
// three quarters of SoftHeap. A type-wide read opens every feed file of the
// type, so a pool smaller than the type's feed count reopens connections on
// every read: at 600 MPE feeds the R12 type window took 25-32 s with 256 and
// 0.34-0.43 s warm with 1,024 (SDN-FD-REPORT). Each reader connection holds
// two fds (<feed>.db, its WAL) and may need the feed's .fsdata; each writer
// connection holds two. The pool takes what the budget leaves after the
// writers, at three fds per connection, from the engine default to
// maxReaderConns (the heap rule still closes idle connections under memory
// pressure). sizeEngineMemory (memory.go) then fits it, with the heap, to the
// memory limit. A nonzero Tuning.ReaderConns overrides it.
const (
	engineReaderConns = 256 // flatsql p4 Config.readerConns
	engineWriterConns = 64  // flatsql p4 Config.writerConns
	maxReaderConns    = 2048
)

func readerConnsFor(fdBudget int, writerConns uint32) uint32 {
	if writerConns == 0 {
		writerConns = engineWriterConns
	}
	n := (int64(fdBudget) - 2*int64(writerConns)) / 3
	if n < engineReaderConns {
		return engineReaderConns
	}
	if n > maxReaderConns {
		return maxReaderConns
	}
	return uint32(n)
}

// checkDataRoot refuses, before any file is touched, a data root format 5
// must not open (contract §2.4): an activated format-2 or format-3 store
// (fsql2/MIGRATED, or control.flatsqldb turned into a directory without
// fsql5), and, for a fresh create, an unmigrated format-1 store (a store
// created beside it would hide its records).
func checkDataRoot(root string, mode CreateMode) error {
	m, err := marker.Read(root)
	if err != nil {
		return err
	}
	if m.Format4() {
		if m.Directory != marker.Dir || (mode != ConvertFormat4 && m.Format != marker.StoreFormat) {
			return fmt.Errorf("store format %d in %s requires conversion: run spacedatanetwork store-migrate --to 5 --store %s", m.Format, m.Directory, root)
		}
		return nil
	}
	if _, err := os.Stat(filepath.Join(root, format2.Dir, "MIGRATED")); err == nil || m.LegacyControlDir {
		return ErrWrongFormat
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("format5: %w", err)
	}
	if m.LegacyControlFile && mode == CreateFresh {
		return ErrNotMigrated
	}
	return nil
}

// attach builds the mailbox over the instance's layout.
func (e *Engine) attach(mem memory, h host, ctl control, raw []byte) error {
	lay, err := parseLayout(raw)
	if err != nil {
		return err
	}
	mb, err := newMailbox(mem, h, lay)
	if err != nil {
		return err
	}
	e.ctl, e.mb, e.reqCap, e.readCap = ctl, mb, int(lay.reqBytes[0]), int(lay.reqBytes[1])
	return nil
}

// encodeConfig is flatsql_init's TLV (§3.3): the root, the create mode,
// the floor and cores, then the tuning; zero is the engine default.
func encodeConfig(engineRoot string, opt Options) []byte {
	cores := opt.Cores
	if cores <= 0 {
		cores = runtime.NumCPU()
	}
	t := opt.Tuning
	c := tlvText(nil, 1, engineRoot)
	c = tlvU8(c, 2, uint8(opt.Create))
	c = tlv(c).u32(3, t.WriterThreads).u32(4, t.ReaderLanes).u32(5, t.BulkLanes).u32(6, t.SandboxLanes).
		u32(7, t.WriteSlots).u32(8, t.ReadSlots).u32(9, t.WriteRequestBytes).u32(10, t.ReadRequestBytes).
		u32(11, t.RingBytes).u64(12, opt.GseqFloor).u32(13, uint32(cores)).u64(20, t.EngineBytes).
		u32(21, t.WriterConns).u32(22, t.WriterCacheKiB).u32(23, t.ReaderConns).u32(24, t.ReaderCacheKiB).
		u64(25, t.PendingMapBytes).u64(26, t.SoftHeap).u64(27, t.HardHeap).u32(40, t.GroupCommitRecords).
		u32(41, t.GroupCommitMs).u64(52, t.RowCacheBytes)
	if opt.Create == ConvertFormat4 {
		c = tlvU64(c, 51, opt.ConversionFeeds)
	}
	return append(c, t.Extra...)
}

// fence makes every later call return ErrStopped (§5.2: a trap or hang).
func (e *Engine) fence(cause error) {
	err := fmt.Errorf("format5: engine fenced: %w", cause)
	e.fenced.CompareAndSwap(nil, &err)
}

// live refuses a call on a fenced or closed engine.
func (e *Engine) live(op string) error {
	if p := e.fenced.Load(); p != nil {
		return &StatusError{Op: op, Status: StatusStopped, Msg: (*p).Error()}
	}
	if e.closing.Load() {
		return &StatusError{Op: op, Status: StatusStopped, Msg: ErrClosed.Error()}
	}
	return nil
}

// stopped maps the mailbox's ErrStopped (the instance is stopping) onto the
// fence's cause when there is one.
func (e *Engine) stopped(op string, err error) error {
	if errors.Is(err, ErrStopped) {
		if lerr := e.live(op); lerr != nil {
			return lerr
		}
	}
	return err
}

func statusOf(op string, rc int32, err error) error {
	if err != nil {
		return fmt.Errorf("format5: %s: %w", op, err)
	}
	if rc < 0 {
		return &StatusError{Op: op, Status: rc}
	}
	return nil
}

// ---- control ----------------------------------------------------------------

// ValidateType checks registration compatibility without changing the store.
func (e *Engine) ValidateType(spec TypeSpec) error {
	if err := e.live("validate_type"); err != nil {
		return err
	}
	probe, ok := e.ctl.(interface{ HasFunction(string) bool })
	if !ok || !probe.HasFunction("flatsql_validate_type") {
		return fmt.Errorf("%w: registration validation export is absent", ErrUnlimitedRelationsUnsupported)
	}
	rc, err := e.control(func() (int32, error) { return e.ctl.ControlBytes("flatsql_validate_type", spec.Encode()) })
	return statusOf("validate_type "+spec.TypeName(), rc, err)
}

func (e *Engine) RegisterType(spec TypeSpec) error {
	if err := e.live("register_type"); err != nil {
		return err
	}
	if spec.UnlimitedVisibility {
		probe, ok := e.ctl.(interface{ HasFunction(string) bool })
		if !ok || !probe.HasFunction("flatsql_capabilities") {
			return fmt.Errorf("%w: required unlimited-relations engine; embedded release %s has no supporting export", ErrUnlimitedRelationsUnsupported, flatsqlrt.P4ThreadsPackage)
		}
		capabilities, err := e.control(func() (int32, error) { return e.ctl.ControlCall("flatsql_capabilities") })
		if err != nil {
			return fmt.Errorf("%w: %v", ErrUnlimitedRelationsUnsupported, err)
		}
		if capabilities < 0 || capabilities&1 == 0 {
			return fmt.Errorf("%w: unlimited-relations capability is absent (bits %d)", ErrUnlimitedRelationsUnsupported, capabilities)
		}
	}
	e.memo.begin()
	defer e.memo.end(false)
	rc, err := e.control(func() (int32, error) { return e.ctl.ControlBytes(exportRegisterType, spec.Encode()) })
	return statusOf("register_type "+spec.TypeName(), rc, err)
}

func (e *Engine) SetQuota(bytes int64) error {
	if err := e.live("set_quota"); err != nil {
		return err
	}
	if bytes < 0 {
		return &StatusError{Op: "set_quota", Status: StatusArg, Msg: "negative quota"}
	}
	rc, err := e.control(func() (int32, error) { return e.ctl.ControlCall(exportSetQuota, float64(bytes)) })
	if err := statusOf("set_quota", rc, err); err != nil {
		return err
	}
	e.memo.setQuota(bytes > 0)
	return nil
}

func (e *Engine) Activate(ctx context.Context) error {
	if err := e.live("activate"); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	e.memo.begin()
	defer e.memo.end(false)
	rc, err := e.control(func() (int32, error) { return e.ctl.ControlCall(exportActivate) })
	return statusOf("activate", rc, err)
}

func (e *Engine) Stats() ([]uint64, error) {
	if err := e.live("stats"); err != nil {
		return nil, err
	}
	var b []byte
	rc, err := e.control(func() (rc int32, err error) {
		b, rc, err = e.ctl.ControlOut(exportStats, statsCap)
		return rc, err
	})
	if err := statusOf("stats", rc, err); err != nil {
		return nil, err
	}
	if len(b)%8 != 0 || len(b) < 8*statsEntries {
		return nil, fmt.Errorf("format5: stats wrote %d bytes, want at least %d", len(b), 8*statsEntries)
	}
	out := make([]uint64, len(b)/8)
	for i := range out {
		out[i] = binary.LittleEndian.Uint64(b[8*i:])
	}
	return out, nil
}

// Close stops the engine within ctx's deadline (30 s without one). A second
// Close returns the first one's answer.
func (e *Engine) Close(ctx context.Context) error {
	e.once.Do(func() {
		e.closing.Store(true)
		// No stats call of the heap log may be inside the engine when it stops.
		wait := 5 * time.Second
		if d, ok := ctx.Deadline(); ok {
			wait = min(wait, max(time.Until(d), 0))
		}
		e.stopHeapLog(wait)
		deadline := 30 * time.Second
		if d, ok := ctx.Deadline(); ok {
			deadline = max(time.Until(d), 0)
		}
		rc, err := e.ctl.StopWithin(deadline)
		if err == nil && rc < 0 {
			err = &StatusError{Op: "stop", Status: rc, Msg: "the engine did not drain within the deadline"}
		}
		e.stopErr = err
	})
	return e.stopErr
}

// State is the stamp of the engine's counter state (memo.go).
func (e *Engine) State() (uint64, bool) { return e.memo.state() }

// ---- requests ---------------------------------------------------------------

// busyLimit bounds the BUSY retry of one request. An engine that refuses a
// request this long in a row is stuck, not busy: the request returns its
// BUSY error instead of retrying for as long as ctx lives (a caller without
// a deadline would otherwise hang without a word; GATES-r2 count-scaled
// growth).
const busyLimit = 2 * time.Minute

// busyRetry is one request's BUSY retry: 1 ms doubling to 100 ms (§5.2
// rules), until ctx ends or busyLimit has passed since the first refusal.
type busyRetry struct {
	n     int
	since time.Time
}

func (b *busyRetry) wait(ctx context.Context, op, msg string) error {
	if b.since.IsZero() {
		b.since = time.Now()
	} else if waited := time.Since(b.since); waited >= busyLimit {
		return &StatusError{Op: op, Status: StatusBusy,
			Msg: fmt.Sprintf("the engine refused the request for %s (%s)", waited.Round(time.Second), msg)}
	}
	d := min(time.Millisecond<<uint(min(b.n, 7)), 100*time.Millisecond)
	b.n++
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// do runs one request and decodes its SDS QRP response. P4_E_BUSY means nothing
// was done: it is retried (busyRetry), for writes and reads alike (reads
// never return ErrBusy). A write brackets the memo.
func (e *Engine) do(ctx context.Context, op uint32, class Class, req []byte, want []string) (*rows, error) {
	name := opNames[op]
	ctx, cancel := e.bound(ctx, op)
	defer cancel()
	abandoned := false
	if class == ClassWrite {
		e.memo.begin()
		defer func() { e.memo.end(abandoned) }()
	}
	var busy busyRetry
	for {
		if err := e.live(name); err != nil {
			return nil, err
		}
		var body []byte
		held, err := e.enter(ctx, class == ClassWrite)
		if err != nil {
			return nil, e.failed(ctx, name, err)
		}
		drop := class == ClassWrite && !longOp(op) && e.dropWrite.CompareAndSwap(true, false)
		stop := e.watch(op, class)
		o, err := e.mb.run(ctx, call{op: op, class: class, req: req, drop: drop}, true, func(b []byte) error {
			body = append(body, b...)
			return nil
		})
		stop()
		e.leave(held)
		if err != nil {
			// A write whose caller leaves may still commit (abandon).
			abandoned = class == ClassWrite && !errors.Is(err, ErrStopped)
			return nil, e.failed(ctx, name, err)
		}
		if o.status == StatusBusy {
			if err := busy.wait(ctx, name, o.err); err != nil {
				return nil, e.failed(ctx, name, err)
			}
			continue
		}
		if class != ClassWrite && slowOperationThreshold > 0 && (o.run >= slowOperationThreshold || o.queue >= slowOperationThreshold) {
			log.Warnf("FlatSQL slow operation: op=%s run=%s queue=%s rows=%d rows_examined=%d bytes_read=%d",
				name, o.run, o.queue, o.rows, o.rowsExamined, o.bytesRead)
		}
		rs, derr := decodeRows(name, body, want)
		if o.status != StatusOK {
			return rs, &StatusError{Op: name, Status: o.status, Msg: o.err}
		}
		return rs, derr
	}
}

func readClass(bulk bool) Class {
	if bulk {
		return ClassBulk
	}
	return ClassInteractive
}

// ---- writes -------------------------------------------------------------------

// maxRecordSlack is C-6: a record may use the write request area less 64 KiB.
const maxRecordSlack = 64 << 10

// Put stores a batch. Records go in chunks that fit a write slot, in input
// order; a record larger than C-6's bound is rejected here with
// RejectTooLarge, the rest are sent.
func (e *Engine) Put(ctx context.Context, b Batch) ([]Outcome, error) {
	if b.Type == "" {
		return nil, &StatusError{Op: "PUT", Status: StatusArg, Msg: "no type"}
	}
	out := make([]Outcome, len(b.Records))
	limit := e.reqCap - putOverhead(b)
	var (
		chunk []byte
		idx   []int
	)
	flush := func() error {
		if len(idx) == 0 {
			return nil
		}
		rs, err := e.do(ctx, opPut, ClassWrite, encodePut(b, len(idx), chunk), colsPut)
		if err != nil {
			return err
		}
		if len(rs.cells) != len(idx) {
			return fmt.Errorf("format5: PUT returned %d rows for %d records", len(rs.cells), len(idx))
		}
		for _, r := range rs.cells {
			i := int(cellInt(r[0]))
			if i < 0 || i >= len(idx) {
				return fmt.Errorf("format5: PUT row index %d of %d", i, len(idx))
			}
			out[idx[i]] = Outcome{Action: Action(cellInt(r[1])), Seq: cellInt(r[2]), Reject: int32(cellInt(r[3]))}
		}
		chunk, idx = chunk[:0], idx[:0]
		return nil
	}
	for i, in := range b.Records {
		entry, err := encodeRecord(nil, in, b.Peer)
		if err != nil {
			if errors.Is(err, cidv1.ErrForm) {
				out[i] = Outcome{Action: ActRejected, Reject: RejectCIDForm}
				continue
			}
			return nil, &StatusError{Op: "PUT", Status: StatusArg, Msg: fmt.Sprintf("record %d: %v", i, err)}
		}
		if len(entry) > e.reqCap-maxRecordSlack || len(entry) > limit {
			out[i] = Outcome{Action: ActRejected, Reject: RejectTooLarge}
			continue
		}
		if len(chunk)+len(entry) > limit {
			if err := flush(); err != nil {
				return nil, err
			}
		}
		chunk = append(chunk, entry...)
		idx = append(idx, i)
	}
	if err := flush(); err != nil {
		return nil, err
	}
	return out, nil
}

func (e *Engine) Supersede(ctx context.Context, typ, provider, source, keepBatch string, apply bool) (SupersedeResult, error) {
	req := tlv(nil).text(tagType, typ).text(tagLane, provider).text(tagLane+1, source).text(tagKeepBatch, keepBatch).
		flag(tagApply, apply)
	rs, err := e.do(ctx, opSupersede, ClassWrite, req, colsSupersede)
	if err != nil {
		return SupersedeResult{}, err
	}
	r, err := rs.one()
	if err != nil {
		return SupersedeResult{}, err
	}
	return SupersedeResult{TagsDeleted: cellInt(r[0]), RecordsDeleted: cellInt(r[1]), FilesDeleted: cellInt(r[2])}, nil
}

func (e *Engine) Delete(ctx context.Context, typ string, cids []string) (int64, error) {
	var n int64
	err := e.byCIDs(ctx, opDelete, ClassWrite, e.reqCap, tlv(nil).text(tagType, typ), nil, cids, colsDelete,
		func(rs *rows) error {
			r, err := rs.one()
			if err == nil {
				n += cellInt(r[0])
			}
			return err
		})
	return n, err
}

// byCIDs runs op over cids in as many requests as the slot's request area
// (capacity bytes) needs: each request is head, a share of the CID list
// (tag 40: u32 n, then 36 bytes a CID), then tail. A GET of thousands of
// CIDs does not fit a 64 KiB read slot in one request (C-6). Every CID is
// parsed before the first request is sent; each response goes to each, in
// request order.
func (e *Engine) byCIDs(ctx context.Context, op uint32, class Class, capacity int, head, tail tlv, cids []string,
	want []string, each func(*rows) error) error {
	per := max((capacity-len(head)-len(tail)-6-4)/cidv1.Len, 1)
	var reqs []tlv
	for len(cids) > 0 {
		chunk := cids[:min(per, len(cids))]
		cids = cids[len(chunk):]
		req, err := tlv(append([]byte(nil), head...)).cids(chunk)
		if err != nil {
			return &StatusError{Op: opNames[op], Status: StatusArg, Msg: err.Error()}
		}
		reqs = append(reqs, append(req, tail...))
	}
	for _, req := range reqs {
		rs, err := e.do(ctx, op, class, req, want)
		if err != nil {
			return err
		}
		if err := each(rs); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) QuotaGC(ctx context.Context, maxBytes int64) (QuotaResult, error) {
	if maxBytes < 0 {
		return QuotaResult{}, &StatusError{Op: "QUOTA_GC", Status: StatusArg, Msg: "negative max bytes"}
	}
	rs, err := e.do(ctx, opQuotaGC, ClassWrite, tlvU64(nil, tagMaxBytes, uint64(maxBytes)), colsQuota)
	if err != nil {
		return QuotaResult{}, err
	}
	r, err := rs.one()
	if err != nil {
		return QuotaResult{}, err
	}
	return QuotaResult{FilesDropped: cellInt(r[0]), RecordsDropped: cellInt(r[1]), BytesFreed: cellInt(r[2])}, nil
}

// Rebuild resets full-text indexes asynchronously when RebuildFTS is selected.
// Callers requiring completion must use WaitFTSReady before using or closing them.
func (e *Engine) Rebuild(ctx context.Context, typ string, what RebuildWhat) ([]RebuildRow, error) {
	if what == 0 {
		return nil, &StatusError{Op: "REBUILD", Status: StatusArg, Msg: "nothing to rebuild"}
	}
	rs, err := e.do(ctx, opRebuild, ClassWrite, tlv(nil).text(tagType, typ).u32(tagWhat, uint32(what)), colsRebuild)
	if err != nil {
		return nil, err
	}
	out := make([]RebuildRow, 0, len(rs.cells))
	for _, r := range rs.cells {
		out = append(out, RebuildRow{Type: cellStr(r[0]), Entries: cellInt(r[1]), Mismatches: cellInt(r[2])})
	}
	return out, nil
}

// ---- reads --------------------------------------------------------------------

func (e *Engine) Get(ctx context.Context, typ string, cids []string, allCopies, hydrate bool) ([]Rec, error) {
	if len(cids) == 0 {
		return nil, nil
	}
	out := []Rec{}
	err := e.byCIDs(ctx, opGet, ClassInteractive, e.readCap, tlv(nil).text(tagType, typ).flag(tagHydrate, hydrate),
		tlv(nil).flag(tagEveryCopy, allCopies), cids, colsRec, func(rs *rows) error {
			out = append(out, rs.recs()...)
			return nil
		})
	return out, err
}

func (e *Engine) Tags(ctx context.Context, typ string, cids []string) ([]TagRow, error) {
	if len(cids) == 0 {
		return nil, nil
	}
	out := []TagRow{}
	err := e.byCIDs(ctx, opTags, ClassInteractive, e.readCap, tlv(nil).text(tagType, typ), nil, cids, colsTags,
		func(rs *rows) error {
			for _, r := range rs.cells {
				out = append(out, TagRow{CID: cellStr(r[0]), Seq: cellInt(r[1]), Producer: cellStr(r[2]),
					TagInstance: TagInstance{Tag: Tag{Provider: cellStr(r[3]), Source: cellStr(r[4]), SourceURL: cellStr(r[5]),
						Batch: cellStr(r[6]), ContentKeyID: cellStr(r[7]), ProducerPeer: cellStr(r[8]), ProducerPubkey: cellStr(r[9])},
						At: cellInt(r[10])}})
			}
			return nil
		})
	return out, err
}

func (e *Engine) query(ctx context.Context, op uint32, q Query, want []string) (*rows, error) {
	req, err := encodeQuery(op, q)
	if err != nil {
		return nil, err
	}
	return e.do(ctx, op, readClass(q.Bulk), req, want)
}

func (e *Engine) Scan(ctx context.Context, q Query) ([]Rec, error) {
	rs, err := e.query(ctx, opScan, q, colsRec)
	if err != nil {
		return nil, err
	}
	return rs.recs(), nil
}

// Head is kept between writes (memo.go) unless it searches the full text.
func (e *Engine) Head(ctx context.Context, q Query) (Head, error) {
	req, err := encodeQuery(opHead, q)
	if err != nil {
		return Head{}, err
	}
	if q.Search != "" {
		return e.head(ctx, readClass(q.Bulk), req)
	}
	return kept(&e.memo, "H\x00"+string(req), true, 0, func() (Head, error) { return e.head(ctx, readClass(q.Bulk), req) })
}

func (e *Engine) head(ctx context.Context, class Class, req []byte) (Head, error) {
	rs, err := e.do(ctx, opHead, class, req, colsHead)
	if err != nil {
		return Head{}, err
	}
	r, err := rs.one()
	if err != nil {
		return Head{}, err
	}
	return Head{N: cellInt(r[0]), Bytes: cellInt(r[1]), MaxSeq: cellInt(r[2]), MaxTS: cellInt(r[3]), MaxAt: cellInt(r[4]),
		Through: cellInt(r[5]), More: cellInt(r[6]) != 0}, nil
}

func (e *Engine) Window(ctx context.Context, q Query) ([]Rec, error) {
	rs, err := e.query(ctx, opWindow, q, colsRec)
	if err != nil {
		return nil, err
	}
	return rs.recs(), nil
}

func (e *Engine) IndexPage(ctx context.Context, q Query) ([]IndexRow, error) {
	rs, err := e.query(ctx, opIndexPage, q, colsIndex)
	if err != nil {
		return nil, err
	}
	out := make([]IndexRow, 0, len(rs.cells))
	for _, r := range rs.cells {
		out = append(out, IndexRow{Col0: cellOptInt(r[0]), Epoch: cellOptInt(r[1]), CID: cellStr(r[2])})
	}
	return out, nil
}

func (e *Engine) epoch(ctx context.Context, q EpochQuery, count bool, want []string) (*rows, error) {
	req, err := encodeEpoch(q, count)
	if err != nil {
		return nil, err
	}
	return e.do(ctx, opEpoch, readClass(q.Bulk), req, want)
}

func (e *Engine) Epoch(ctx context.Context, q EpochQuery) ([]Rec, error) {
	if q.Profile == EpochCoverage {
		return nil, &StatusError{Op: "EPOCH", Status: StatusArg, Msg: "coverage is Coverage"}
	}
	rs, err := e.epoch(ctx, q, false, colsRec)
	if err != nil {
		return nil, err
	}
	return rs.recs(), nil
}

func (e *Engine) EpochCount(ctx context.Context, q EpochQuery) (int64, error) {
	if q.Profile == EpochCoverage {
		return 0, &StatusError{Op: "EPOCH", Status: StatusArg, Msg: "coverage has no count"}
	}
	rs, err := e.epoch(ctx, q, true, colsCount)
	if err != nil {
		return 0, err
	}
	r, err := rs.one()
	if err != nil {
		return 0, err
	}
	return cellInt(r[0]), nil
}

func (e *Engine) Coverage(ctx context.Context, q EpochQuery) ([]CoverageBucket, error) {
	q.Profile = EpochCoverage
	rs, err := e.epoch(ctx, q, false, colsCoverage)
	if err != nil {
		return nil, err
	}
	out := make([]CoverageBucket, 0, len(rs.cells))
	for _, r := range rs.cells {
		out = append(out, CoverageBucket{Day: cellStr(r[0]), N: cellInt(r[1]), MinEpoch: cellInt(r[2]), MaxEpoch: cellInt(r[3])})
	}
	return out, nil
}

// Summary kinds (request tag 45).
const (
	summaryTypes      = 1
	summaryPartitions = 2
	summaryLanes      = 3
	summaryDisk       = 4
	summaryFTS        = 5
)

func (e *Engine) summary(ctx context.Context, kind uint8, typ string, want []string) (*rows, error) {
	return e.do(ctx, opSummary, ClassInteractive, tlv(nil).text(tagType, typ).u8(tagKind, kind), want)
}

// Types, Partitions and Lanes are kept between writes, Disk for
// memoDiskAge (memo.go).
func (e *Engine) Types(ctx context.Context) ([]TypeSummary, error) {
	v, err := kept(&e.memo, "T", true, 0, func() ([]TypeSummary, error) { return e.types(ctx) })
	return slices.Clone(v), err
}

func (e *Engine) types(ctx context.Context) ([]TypeSummary, error) {
	rs, err := e.summary(ctx, summaryTypes, "", colsTypes)
	if err != nil {
		return nil, err
	}
	out := make([]TypeSummary, 0, len(rs.cells))
	for _, r := range rs.cells {
		out = append(out, TypeSummary{Type: cellStr(r[0]), Records: cellInt(r[1]), Copies: cellInt(r[2]), Bytes: cellInt(r[3]),
			CopyBytes: cellInt(r[4]), MinEpoch: cellOptInt(r[5]), MaxEpoch: cellOptInt(r[6]), MinTS: cellInt(r[7]),
			MaxTS: cellInt(r[8]), MaxSeq: cellInt(r[9]), Through: cellInt(r[10])})
	}
	return out, nil
}

func (e *Engine) Partitions(ctx context.Context) ([]PartitionSummary, error) {
	v, err := kept(&e.memo, "P", true, 0, func() ([]PartitionSummary, error) { return e.partitions(ctx) })
	return slices.Clone(v), err
}

func (e *Engine) partitions(ctx context.Context) ([]PartitionSummary, error) {
	rs, err := e.summary(ctx, summaryPartitions, "", colsParts)
	if err != nil {
		return nil, err
	}
	out := make([]PartitionSummary, 0, len(rs.cells))
	for _, r := range rs.cells {
		out = append(out, PartitionSummary{Type: cellStr(r[0]), Producer: cellStr(r[1]), Peer: cellStr(r[2]),
			Records: cellInt(r[3]), Bytes: cellInt(r[4]), MinTS: cellInt(r[5]), MaxTS: cellInt(r[6]), MaxSeq: cellInt(r[7]),
			Files: cellInt(r[8])})
	}
	return out, nil
}

func (e *Engine) Lanes(ctx context.Context, typ string) ([]Lane, error) {
	v, err := kept(&e.memo, "L\x00"+typ, true, 0, func() ([]Lane, error) { return e.lanes(ctx, typ) })
	return slices.Clone(v), err
}

func (e *Engine) lanes(ctx context.Context, typ string) ([]Lane, error) {
	rs, err := e.summary(ctx, summaryLanes, typ, colsLanes)
	if err != nil {
		return nil, err
	}
	out := make([]Lane, 0, len(rs.cells))
	for _, r := range rs.cells {
		out = append(out, Lane{Type: cellStr(r[0]), Producer: cellStr(r[1]),
			Tag: Tag{Provider: cellStr(r[2]), Source: cellStr(r[3]), Batch: cellStr(r[4]), ContentKeyID: cellStr(r[5]),
				ProducerPeer: cellStr(r[6]), ProducerPubkey: cellStr(r[7]), SourceURL: cellStr(r[8])},
			Records: cellInt(r[9]), Bytes: cellInt(r[10]), MaxSeq: cellInt(r[11]), First: cellInt(r[12]),
			Updated: cellInt(r[13]), MinW: cellInt(r[14]), MaxW: cellInt(r[15])})
	}
	return out, nil
}

func (e *Engine) Disk(ctx context.Context) ([]DiskSummary, error) {
	v, err := kept(&e.memo, "D", false, memoDiskAge, func() ([]DiskSummary, error) { return e.disk(ctx) })
	return slices.Clone(v), err
}

func (e *Engine) disk(ctx context.Context) ([]DiskSummary, error) {
	rs, err := e.summary(ctx, summaryDisk, "", colsDisk)
	if err != nil {
		return nil, err
	}
	out := make([]DiskSummary, 0, len(rs.cells))
	for _, r := range rs.cells {
		out = append(out, DiskSummary{Type: cellStr(r[0]), Files: cellInt(r[1]), DBBytes: cellInt(r[2]), WALBytes: cellInt(r[3]),
			JournalBytes: cellInt(r[4]), IndexBytes: cellInt(r[5]), FTSBytes: cellInt(r[6]), FreeBytes: cellInt(r[7])})
	}
	return out, nil
}

func (e *Engine) FTS(ctx context.Context) ([]FTSState, error) {
	rs, err := e.summary(ctx, summaryFTS, "", colsFTS)
	if err != nil {
		return nil, err
	}
	out := make([]FTSState, 0, len(rs.cells))
	for _, r := range rs.cells {
		out = append(out, FTSState{Type: cellStr(r[0]), State: cellStr(r[1]), Through: cellInt(r[2])})
	}
	return out, nil
}

// SQL runs one statement and streams its output (QRP pages, or raw frames with
// Raw) to sink. A sandboxed statement runs on the sandbox lane unless a class
// is given.
func (e *Engine) SQL(ctx context.Context, req SQLRequest, sink func(chunk []byte) error) (SQLStats, error) {
	class := req.Class
	switch {
	case class == 0 && req.Sandbox:
		class = ClassSandbox
	case class == 0:
		class = ClassInteractive
	case class == ClassWrite || class > ClassSandbox:
		return SQLStats{}, &StatusError{Op: "SQL", Status: StatusArg, Msg: fmt.Sprintf("class %d", class)}
	}
	var flags uint32
	if req.Raw {
		flags |= flagRaw
	}
	if req.Sandbox {
		flags |= flagSandbox
	}
	body, encodeErr := encodeSQLRequest(req)
	if encodeErr != nil {
		return SQLStats{}, encodeErr
	}
	if len(req.ReaderKeys) > 0 {
		flags |= flagKeyed
		if body, encodeErr = keyedRequest(req.ReaderKeys, body); encodeErr != nil {
			return SQLStats{}, encodeErr
		}
		defer clear(body)
	}
	ctx, cancel := e.bound(ctx, opSQL)
	defer cancel()
	var busy busyRetry
	for {
		if err := e.live("SQL"); err != nil {
			return SQLStats{}, err
		}
		sent := false
		held, err := e.enter(ctx, false)
		if err != nil {
			return SQLStats{}, e.failed(ctx, "SQL", err)
		}
		o, err := e.mb.run(ctx, call{op: opSQL, class: class, flags: flags, req: body, caps: req.Caps}, false, func(b []byte) error {
			sent = true
			if sink == nil {
				return nil
			}
			return sink(b)
		})
		e.leave(held)
		if err != nil {
			return SQLStats{}, e.failed(ctx, "SQL", err)
		}
		st := SQLStats{Rows: o.rows, RowsExamined: o.rowsExamined, BytesRead: o.bytesRead, Queue: o.queue, Run: o.run}
		if o.status == StatusBusy && !sent {
			if err := busy.wait(ctx, "SQL", o.err); err != nil {
				return st, e.failed(ctx, "SQL", err)
			}
			continue
		}
		if o.status != StatusOK {
			return st, &StatusError{Op: "SQL", Status: o.status, Msg: o.err}
		}
		return st, nil
	}
}

func (e *Engine) Surface(ctx context.Context) ([]Relation, error) {
	rs, err := e.do(ctx, opSurface, ClassInteractive, nil, colsSurface)
	if err != nil {
		return nil, err
	}
	var out []Relation
	for _, r := range rs.cells {
		name := cellStr(r[0])
		if n := len(out); n == 0 || out[n-1].Name != name {
			out = append(out, Relation{Name: name, Kind: cellStr(r[1]), Source: cellStr(r[2]), Bound: cellInt(r[5])})
		}
		rel := &out[len(out)-1]
		col := cellStr(r[3])
		rel.Columns = append(rel.Columns, col)
		if cellInt(r[4]) != 0 {
			rel.Placeholder = append(rel.Placeholder, col)
		}
	}
	return out, nil
}
