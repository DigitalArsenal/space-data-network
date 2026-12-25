package flatsqlrt

// p4instance.go: the format-4 engine's one threaded instance (stack design
// docs/architecture/flatsql-sqlite-partitions.md §5.1; build-out contract
// §3.3, §3.4, §5.3), on the partition-store substrate (psinstance.go):
//
//   - the artifact AOT-compiled with THREADS and Interruptible, the only way
//     it loads, checked to run native; its own VM, executor and shared
//     memory, so it poisons only itself;
//   - the C host I/O module (hostio_native.c) in its "env";
//   - malloc and free are flatsql_alloc and flatsql_free;
//   - boot: _initialize -> flatsql_init(config TLV) -> flatsql_layout
//     (640 bytes, version 1) -> the doorbell over doorbell[0..nThreads) (each
//     thread's state word follows its doorbell) and the completion poller ->
//     the heap grown to the memory's maximum (growHeap) -> flatsql_start;
//   - stop: the stop word, notifies, flatsql_stop(deadline ms), a wait
//     for the service threads, then an executor stop for any that remain; a
//     fenced (poisoned) instance cannot run flatsql_stop, so it goes
//     straight to the executor stop and OnFailure runs at once.
//
// Format 4 has ONE instance for writers, read lanes and maintenance (the
// shared WAL index must live in one memory). The raw layout goes to
// storage/format4, which programs the mailbox against it; this file knows
// the boot and the control calls, nothing about records.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/wasmrt"
)

var ErrP4Capabilities = errors.New("format4: requires an engine with unlimited-relations capability")

// The engine's layout block (flatsql_p4.h FlatsqlP4Layout).
const (
	P4LayoutBytes   = 640
	p4LayoutVersion = 1
	p4SlotHeader    = 448
)

// P4Config configures the instance.
type P4Config struct {
	RequiredCapabilities uint32
	Wasm                 []byte // the portable artifact; it runs only AOT-compiled
	AOTCacheDir          string
	CompileOnMiss        bool         // compile a missing artifact (tests, prewarm)
	Store                *NativeStore // the node's shared native store; StoreRoot opens a private one
	StoreRoot            string
	FDBudget             int    // open fds the instance's host I/O keeps (0: P4FDBudget)
	InitConfig           []byte // flatsql_init's config TLV
	MaxThreads           int    // guest threads (default 64, the engine layout's limit)
	// ControlBudget bounds each control call (default 5 min: init replays
	// journals and recovers WALs, activation checkpoints every file).
	ControlBudget time.Duration
	// OnFailure runs once, on its own goroutine, when a service thread traps
	// or hangs, or a control call poisons the instance. It is fenced by then.
	OnFailure func(*P4Instance, error)
	// Tier routes files of the instance's store to a remote tier (nil: off).
	Tier TierAttacher
}

// The format-4 instance's default share of the process's file descriptors.
//
// Its host I/O keeps at most FDBudget fds open and evicts (closes) the least
// recently used one to open another; a handle whose fd was evicted reopens on
// its next use. A feed's reader connection holds <feed>.db and its WAL, and a
// read also needs <feed>.fsdata, so the engine's connection pools must fit
// the budget or every type-wide read churns through close/reopen. At 600 MPE
// feeds with 1,024 reader connections the instance held 1,837 fds, past the
// old fixed 1,024 (SDN-FD-REPORT); format4 sizes its pools from this budget.
//
// The share is a quarter of the soft RLIMIT_NOFILE: libp2p's resource manager
// sizes itself from half of it (internal/node numFDs()/2), and the last
// quarter is the reserve for everything else (the IPFS datastore, HTTP
// listeners, the format-1/2 instances, logs). It never falls below the old
// fixed 1,024 and never exceeds the handle table (an fd belongs to a handle,
// so more could never be used). P4Config.FDBudget (format4.Options.FDBudget)
// overrides it.
const (
	p4FDBudgetFloor = 1024
	p4FDBudgetCap   = psDefaultMaxHandles
)

// P4FDBudget is the format-4 instance's fd budget and how it was chosen: a
// positive override as configured, else the share of the soft RLIMIT_NOFILE.
func P4FDBudget(override int) (budget int, basis string) {
	if override > 0 {
		return override, "configured"
	}
	soft, hard := processNoFile()
	return p4FDShare(soft), fmt.Sprintf("a quarter of RLIMIT_NOFILE soft %s (hard %s), %d..%d",
		limitText(soft), limitText(hard), p4FDBudgetFloor, p4FDBudgetCap)
}

// p4FDShare is a quarter of the soft limit, clamped to the floor and the cap.
func p4FDShare(softNoFile uint64) int {
	b := softNoFile / 4
	if b < p4FDBudgetFloor {
		return p4FDBudgetFloor
	}
	if b > p4FDBudgetCap {
		return p4FDBudgetCap
	}
	return int(b)
}

// limitText prints an rlimit (RLIM_INFINITY reads as "unlimited").
func limitText(v uint64) string {
	if v >= 1<<62 {
		return "unlimited"
	}
	return fmt.Sprint(v)
}

// P4CallError is a control export that returned a negative engine status.
type P4CallError struct {
	Export string
	Status int32
}

func (e *P4CallError) Error() string {
	return fmt.Sprintf("flatsqlrt: %s returned status %d", e.Export, e.Status)
}

// P4Instance is the running format-4 engine.
type P4Instance struct {
	ps *PSInstance
	mu sync.Mutex // one alloc-call-free sequence at a time (contract §3.10)
}

// OpenP4Instance creates, initializes and starts the instance. A negative
// init status comes back as a *P4CallError.
func OpenP4Instance(cfg P4Config) (*P4Instance, error) {
	if len(cfg.Wasm) == 0 {
		return nil, ErrNoP4Artifact
	}
	if cfg.FDBudget <= 0 {
		cfg.FDBudget, _ = P4FDBudget(0)
	}
	if cfg.ControlBudget <= 0 {
		cfg.ControlBudget = 5 * time.Minute
	}
	if cfg.MaxThreads <= 0 {
		// The unified engine sizes its lanes from the host's core count.
		// Match its 64-entry layout instead of the older instance's 24-thread cap.
		cfg.MaxThreads = 64
	}
	p4 := &P4Instance{}
	ps, err := OpenPSInstance(PSConfig{
		RequiredP4Capabilities: cfg.RequiredCapabilities,
		// One instance does everything; its I/O runs at the writer class.
		Role: PSRoleWriter, ABI: PSABIP4,
		Wasm: cfg.Wasm, AOTCacheDir: cfg.AOTCacheDir, AOTPrefix: P4ThreadsAOTPrefix, CompileOnMiss: cfg.CompileOnMiss,
		Store: cfg.Store, StoreRoot: cfg.StoreRoot, FDBudget: cfg.FDBudget, MaxThreads: cfg.MaxThreads,
		InitConfig: cfg.InitConfig, ControlBudget: cfg.ControlBudget, Tier: cfg.Tier,
		HeartbeatStale: -1, // the engine has no heartbeat words: a hang is a control-call budget or a trap
		OnFailure: func(_ *PSInstance, cause error) {
			if cfg.OnFailure != nil {
				cfg.OnFailure(p4, cause)
			}
		},
	})
	if err != nil {
		return nil, err
	}
	p4.ps = ps
	return p4, nil
}

// initP4 brings up the format-4 engine (PSABIP4).
func (p *PSInstance) initP4() error {
	if p.cfg.RequiredP4Capabilities != 0 {
		if !p.mod.HasFunction("flatsql_capabilities") {
			return fmt.Errorf("%w: required capability bits %d, found no export (%s)", ErrP4Capabilities, p.cfg.RequiredP4Capabilities, P4ThreadsPackage)
		}
		values, err := p.control("flatsql_capabilities")
		if err != nil {
			return fmt.Errorf("%w: %v", ErrP4Capabilities, err)
		}
		if len(values) == 0 || uint32(wasmrt.ToInt32(values[0]))&p.cfg.RequiredP4Capabilities != p.cfg.RequiredP4Capabilities {
			return fmt.Errorf("%w: required capability bits %d are absent", ErrP4Capabilities, p.cfg.RequiredP4Capabilities)
		}
	}
	if _, err := p.control("_initialize"); err != nil {
		return fmt.Errorf("flatsqlrt: p4 _initialize: %w", err)
	}
	mem, err := p.mod.SharedMemory()
	if err != nil {
		return err
	}
	p.mem = mem
	var ptr uint32
	if len(p.cfg.InitConfig) > 0 {
		if ptr, err = p.mod.Allocate(p.cfg.InitConfig); err != nil {
			return fmt.Errorf("flatsqlrt: p4 config: %w", err)
		}
	}
	v, err := p.control("flatsql_init", int32(ptr), int32(len(p.cfg.InitConfig)))
	if ptr != 0 {
		p.mod.Deallocate(ptr)
	}
	if err != nil {
		return fmt.Errorf("flatsqlrt: flatsql_init: %w", err)
	}
	if rc := wasmrt.ToInt32(v[0]); rc < 0 {
		return &P4CallError{Export: "flatsql_init", Status: rc}
	}
	out, err := p.mod.AllocateSize(P4LayoutBytes)
	if err != nil {
		return err
	}
	v, err = p.control("flatsql_layout", int32(out))
	if err != nil {
		p.mod.Deallocate(out)
		return fmt.Errorf("flatsqlrt: flatsql_layout: %w", err)
	}
	raw := p.mem.ReadBytes(out, P4LayoutBytes)
	p.mod.Deallocate(out)
	if n := wasmrt.ToInt32(v[0]); n != P4LayoutBytes {
		return fmt.Errorf("flatsqlrt: flatsql_layout wrote %d bytes, want %d (engine ABI changed)", n, P4LayoutBytes)
	}
	u := func(off int) uint32 { return binary.LittleEndian.Uint32(raw[off:]) }
	if u(0) != p4LayoutVersion || u(4) != P4LayoutBytes || u(8) != p4SlotHeader {
		return fmt.Errorf("flatsqlrt: p4 layout version %d size %d header %d, want %d/%d/%d (engine ABI changed)",
			u(0), u(4), u(8), p4LayoutVersion, P4LayoutBytes, p4SlotHeader)
	}
	// stopWord at 12; nThreads at 120; doorbell[64] at 384, each thread's
	// state word at doorbell+4.
	n := int(u(120))
	if n < 1 || n > 64 {
		return fmt.Errorf("flatsqlrt: p4 layout reports %d service threads", n)
	}
	for i := 0; i < n; i++ {
		p.doorbellAddrs = append(p.doorbellAddrs, u(384+4*i))
	}
	p.layout.StopWord = u(12)
	if err := p.mem.Check(p.layout.StopWord, 4); err != nil || p.layout.StopWord == 0 {
		return fmt.Errorf("flatsqlrt: p4 stop word %#x: %v", p.layout.StopWord, err)
	}
	p.engineLayout = raw
	p.layout.DoorbellCount = uint32(n)
	if p.doorbell, err = p.mod.StartDoorbellAt(p.mem, "flatsql_wake", p.doorbellAddrs); err != nil {
		return err
	}
	p.poller = wasmrt.StartCompletionPoller(p.mem, p.cfg.PollInterval)
	p.growHeap()
	v, err = p.control("flatsql_start")
	if err == nil && wasmrt.ToInt32(v[0]) < 0 {
		err = &P4CallError{Export: "flatsql_start", Status: wasmrt.ToInt32(v[0])}
	}
	if err != nil {
		p.doorbell.Close()
		p.poller.Close()
		return fmt.Errorf("flatsqlrt: flatsql_start: %w", err)
	}
	p.started = int(wasmrt.ToInt32(v[0]))
	return nil
}

// HasFunction probes an export without calling a missing function.
func (p *P4Instance) HasFunction(name string) bool { return p.ps.mod.HasFunction(name) }

// growHeap grows the shared memory to its maximum before the engine's
// threads start (flatsql docs/STORE-FORMAT-4.md, host: "grow the shared heap
// before flatsql_start"). A sandbox lane makes its heap arena (config tag
// 48, 64 MiB by default) at its first untrusted statement, while every
// thread runs; with the heap grown first, the arenas and every later
// allocation come from space the guest allocator already holds, and the
// memory never grows under running threads. Blocks taken through
// flatsql_alloc halve from 1 GiB to 1 MiB until each size fails, then
// are all freed: the allocator keeps the space (wasm memory never shrinks),
// and pages nothing touches cost no resident memory.
func (p *PSInstance) growHeap() {
	var held []uint32
	for n := uint32(1 << 30); n >= 1<<20; n >>= 1 {
		for {
			ptr, err := p.mod.AllocateSize(n)
			if err != nil {
				break
			}
			held = append(held, ptr)
		}
	}
	for _, ptr := range held {
		p.mod.Deallocate(ptr)
	}
}

// EngineLayout returns the raw flatsql_layout block.
func (p *P4Instance) EngineLayout() []byte { return p.ps.EngineLayout() }

// Memory returns the shared-memory accessor; bracket accesses with Enter/Exit.
func (p *P4Instance) Memory() *wasmrt.SharedMemory { return p.ps.Memory() }

// Enter registers a Go accessor of the shared memory; false once stopping.
func (p *P4Instance) Enter() bool { return p.ps.Enter() }

// Exit ends an access Enter began.
func (p *P4Instance) Exit() { p.ps.Exit() }

// Wake bumps service thread i's doorbell and notifies it.
func (p *P4Instance) Wake(i int) error { return p.ps.Wake(i) }

// Stopping is closed once a stop has begun.
func (p *P4Instance) Stopping() <-chan struct{} { return p.ps.Stopping() }

// Failure returns the error that fenced the instance, or nil.
func (p *P4Instance) Failure() error { return p.ps.Failure() }

// Fence fences the instance as a trap does (fault injection).
func (p *P4Instance) Fence(cause error) { p.ps.Fence(cause) }

// Started returns how many service threads flatsql_start reported.
func (p *P4Instance) Started() int { return p.ps.Started() }

// AOTPath is the artifact the instance runs.
func (p *P4Instance) AOTPath() string { return p.ps.AOTPath() }

// Stats snapshots the substrate (threads, I/O, doorbell).
func (p *P4Instance) Stats() PSStats { return p.ps.Stats() }

// ControlCall calls a scalar control export and returns its i32 result.
func (p *P4Instance) ControlCall(export string, args ...interface{}) (int32, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	v, err := p.ps.Control(export, args...)
	if err != nil {
		return 0, err
	}
	if len(v) == 0 {
		return 0, nil
	}
	return wasmrt.ToInt32(v[0]), nil
}

// ControlBytes copies in into guest memory and calls export(ptr, len).
func (p *P4Instance) ControlBytes(export string, in []byte) (int32, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.ps.Enter() {
		return 0, ErrPSNotLive
	}
	defer p.ps.Exit()
	ptr, err := p.ps.mod.Allocate(in)
	if err != nil {
		return 0, err
	}
	defer p.ps.mod.Deallocate(ptr)
	v, err := p.ps.control(export, int32(ptr), int32(len(in)))
	if err != nil {
		return 0, err
	}
	return wasmrt.ToInt32(v[0]), nil
}

// ControlOut calls export(ptr, capacity) on a guest buffer and returns the
// result's first rc bytes (rc is the export's i32 result).
func (p *P4Instance) ControlOut(export string, capacity int) ([]byte, int32, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.ps.Enter() {
		return nil, 0, ErrPSNotLive
	}
	defer p.ps.Exit()
	ptr, err := p.ps.mod.AllocateSize(uint32(capacity))
	if err != nil {
		return nil, 0, err
	}
	defer p.ps.mod.Deallocate(ptr)
	v, err := p.ps.control(export, int32(ptr), int32(capacity))
	if err != nil {
		return nil, 0, err
	}
	rc := wasmrt.ToInt32(v[0])
	if rc <= 0 {
		return nil, rc, nil
	}
	if int(rc) > capacity {
		return nil, rc, fmt.Errorf("flatsqlrt: %s wrote %d bytes into %d", export, rc, capacity)
	}
	return p.ps.mem.ReadBytes(ptr, int(rc)), rc, nil
}

// ControlRequest copies in into guest memory, calls export(op, ptr, len, &out,
// &outLen) and returns the buffer the guest allocated, with the export's i32
// result.
func (p *P4Instance) ControlRequest(export string, op int32, in []byte) ([]byte, int32, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.ps.Enter() {
		return nil, 0, ErrPSNotLive
	}
	defer p.ps.Exit()
	ptr, err := p.ps.mod.Allocate(in)
	if err != nil {
		return nil, 0, err
	}
	defer p.ps.mod.Deallocate(ptr)
	res, err := p.ps.mod.Allocate(make([]byte, 8))
	if err != nil {
		return nil, 0, err
	}
	defer p.ps.mod.Deallocate(res)
	v, err := p.ps.control(export, op, int32(ptr), int32(len(in)), int32(res), int32(res+4))
	if err != nil {
		return nil, 0, err
	}
	rc := wasmrt.ToInt32(v[0])
	head := p.ps.mem.ReadBytes(res, 8)
	at, n := binary.LittleEndian.Uint32(head), binary.LittleEndian.Uint32(head[4:])
	if at == 0 {
		return nil, rc, nil
	}
	defer p.ps.mod.Deallocate(at)
	return p.ps.mem.ReadBytes(at, int(n)), rc, nil
}

// StopWithin stops the instance with deadline as its cooperative bound and
// returns flatsql_stop's status (P4_OK, or P4_E_BUSY when it did not drain
// in time). The status is valid only on a nil error. A failed or skipped
// call survives cleanup. A second stop returns the first one's answer.
func (p *P4Instance) StopWithin(deadline time.Duration) (int32, error) {
	err := p.ps.StopWithin(deadline)
	return p.ps.stopStatus.Load(), err
}
