package remotepages

import (
	"bufio"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/flatsqlrt"
)

// Config is one node's remote tier (config storage.remote).
type Config struct {
	Endpoint, Region, Bucket, Prefix string
	Credentials                      func() (Credentials, error)
	NodeID                           string // the lease holder's name (the node's peer id)

	Lanes  []string // store-relative path prefixes routed to the tier
	Suffix string   // only files whose name ends so (default ".fsdata")

	ChunkBytes           uint64        // default 8 MiB
	CacheBytes           int64         // resident bytes of routed files the cache keeps (default 2 GiB)
	MaxUnreplicatedBytes int64         // health reports past this (default 1 GiB)
	FetchWait            time.Duration // how long a reader waits for a chunk (default 10 s)
	UploadEvery          time.Duration // write-behind cadence (default 2 s)
	LeaseTTL             time.Duration // default 60 s
	MarginChunks         int           // chunks below the synced end never evicted (default 2)
	WriteHold            time.Duration // a chunk written this recently is never evicted (default 10 min)
	BootWindow           time.Duration // chunks read this long after attach stay local (default 2 min)

	StateDir string // local state (<storage.path>/remote-tier): the evicted-paths registry

	Logf           func(format string, args ...any)
	OnEvictedBytes func(int64) // the bytes now held only remotely, after each change
}

// Defaults.
const (
	DefaultChunkBytes = 8 << 20
	DefaultCacheBytes = 2 << 30
	DefaultSuffix     = ".fsdata"
)

// ErrColdReadRefused: a read reached a chunk the tier could not fetch in
// time (the remote store is unreachable or slow). The local store is intact.
var ErrColdReadRefused = errors.New("remote tier: a chunk held only in the remote store could not be fetched in time")

// ErrStillRemote: the store holds chunks only in the remote store, but the
// remote tier is not configured for them.
var ErrStillRemote = errors.New("remote tier: chunks of these files are held only in the remote store")

const registryName = "evicted-paths"

// CheckUnconfigured is the guard for a node whose storage.remote is absent:
// it refuses a store whose files still have chunks only in the remote store
// (run `store-tier rollback` first). A store that never used the tier has no
// registry and passes untouched.
func CheckUnconfigured(stateDir string) error {
	paths, err := readRegistry(stateDir)
	if err != nil {
		return err
	}
	if len(paths) > 0 {
		return fmt.Errorf("%w (%d file(s), e.g. %s): configure storage.remote or run `spacedatanetwork store-tier rollback`",
			ErrStillRemote, len(paths), paths[0])
	}
	return nil
}

func readRegistry(dir string) ([]string, error) {
	f, err := os.Open(filepath.Join(dir, registryName))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []string
	seen := map[string]bool{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if p := strings.TrimSpace(sc.Text()); p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out, sc.Err()
}

// ClearRegistry removes the registry once every chunk is local again.
func ClearRegistry(stateDir string) error {
	err := os.Remove(filepath.Join(stateDir, registryName))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

type fileState struct {
	rel string
	id  uint32

	mu         sync.Mutex // manifest load and commit
	loaded     bool
	committed  *Manifest // nil: none in the store
	etag       string
	verifyTail bool
	pendingCut uint64

	synced        uint64
	gen           uint64
	lagSince      time.Time
	lastCommit    time.Time
	pendingDelete bool
	unlinkedAt    time.Time
	badChunk      bool // the remote chunk size differs from the config
}

func (f *fileState) replicated() uint64 {
	if f.committed == nil {
		return 0
	}
	return f.committed.Length
}

type attachment struct {
	st     *flatsqlrt.NativeStore
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// Manager is the remote tier's host side for one store. It implements
// flatsqlrt.TierAttacher.
type Manager struct {
	cfg    Config
	client *Client
	layout Layout

	mu         sync.Mutex
	att        *attachment
	files      map[string]*fileState
	registered map[string]bool
	booted     bool
	bootGen    int

	// The writer lease.
	leaseHeld   bool
	leaseEpoch  uint64
	leaseETag   string
	leaseUntil  time.Time
	fenced      string // why this node may no longer write (permanent this run)
	refusedBy   string // the holder that keeps this node from writing
	leaseErr    string
	lastErr     string
	lastErrAt   time.Time
	evictedLast int64

	refusals        atomic.Uint64
	refusedDetached atomic.Uint64
	passMu          sync.Mutex  // one write-behind pass at a time (a pass commits manifests)
	noEvict         atomic.Bool // rollback: nothing is evicted again this run
	evictDown       atomic.Bool // cutover: the next pass evicts every chunk it may
	// lastOrphanGC is when the work loop last removed objects no manifest
	// names (an upload a crash cut short leaves its chunk behind).
	lastOrphanGC time.Time

	ctx    context.Context
	cancel context.CancelFunc
	loops  sync.WaitGroup
}

// New checks the configuration. It does not touch the network.
func New(cfg Config) (*Manager, error) {
	if cfg.Endpoint == "" || cfg.Bucket == "" || cfg.Credentials == nil || cfg.NodeID == "" || len(cfg.Lanes) == 0 || cfg.StateDir == "" {
		return nil, errors.New("remote tier: endpoint, bucket, credentials, node id, lanes and state dir are required")
	}
	if cfg.Region == "" {
		cfg.Region = "auto"
	}
	if cfg.Suffix == "" {
		cfg.Suffix = DefaultSuffix
	}
	if cfg.ChunkBytes == 0 {
		cfg.ChunkBytes = DefaultChunkBytes
	}
	if cfg.ChunkBytes%(64<<10) != 0 {
		return nil, errors.New("remote tier: chunk_bytes must be a multiple of 64 KiB")
	}
	if cfg.CacheBytes <= 0 {
		cfg.CacheBytes = DefaultCacheBytes
	}
	if cfg.MaxUnreplicatedBytes <= 0 {
		cfg.MaxUnreplicatedBytes = 1 << 30
	}
	if cfg.FetchWait <= 0 {
		cfg.FetchWait = 10 * time.Second
	}
	if cfg.UploadEvery <= 0 {
		cfg.UploadEvery = 2 * time.Second
	}
	if cfg.LeaseTTL <= 0 {
		cfg.LeaseTTL = time.Minute
	}
	if cfg.MarginChunks <= 0 {
		cfg.MarginChunks = 2
	}
	if cfg.WriteHold <= 0 {
		cfg.WriteHold = 10 * time.Minute
	}
	if cfg.BootWindow <= 0 {
		cfg.BootWindow = 2 * time.Minute
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	for _, l := range cfg.Lanes {
		if l == "" || strings.HasPrefix(l, "/") || strings.Contains(l, "..") {
			return nil, fmt.Errorf("remote tier: lane %q is not a store-relative path prefix", l)
		}
	}
	m := &Manager{cfg: cfg, layout: Layout{Prefix: cfg.Prefix}, files: map[string]*fileState{}, registered: map[string]bool{}}
	m.client = &Client{Endpoint: cfg.Endpoint, Region: cfg.Region, Bucket: cfg.Bucket, Creds: cfg.Credentials,
		HTTP: newHTTPClient()}
	paths, err := readRegistry(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	for _, p := range paths {
		if !m.routes(p) {
			return nil, fmt.Errorf("%w: %s is no longer routed by storage.remote.lanes; add its lane back or run `spacedatanetwork store-tier rollback` with the old lanes", ErrStillRemote, p)
		}
		m.registered[p] = true
	}
	m.ctx, m.cancel = context.WithCancel(context.Background())
	return m, nil
}

func (m *Manager) routes(rel string) bool {
	if !strings.HasSuffix(rel, m.cfg.Suffix) {
		return false
	}
	for _, l := range m.cfg.Lanes {
		if strings.HasPrefix(rel, l) {
			return true
		}
	}
	return false
}

// OnEvicted sets the function told the bytes held only remotely after each
// change (the store widens its quota by them).
func (m *Manager) OnEvicted(fn func(int64)) {
	m.mu.Lock()
	m.cfg.OnEvictedBytes = fn
	m.mu.Unlock()
}

// Client is the manager's object-store client (counters, store-tier).
func (m *Manager) Client() *Client { return m.client }

// Layout is the manager's object layout.
func (m *Manager) Layout() Layout { return m.layout }

// Start runs the lease and write-behind loops until Close.
func (m *Manager) Start() {
	m.loops.Add(2)
	go m.leaseLoop()
	go m.workLoop()
}

// Close stops the loops. The store must already be detached.
func (m *Manager) Close() {
	m.cancel()
	m.loops.Wait()
}

// AttachStore routes the configured lanes of st to the tier, registers the
// routed files already on disk and starts the fetchers. It never touches the
// network, so a store opens while the remote store is unreachable.
func (m *Manager) AttachStore(st *flatsqlrt.NativeStore) error {
	// An engine reopen (format 5 reopens a fenced engine) attaches its new
	// store while the old one still exists: the old attachment stops first,
	// so no eviction of the old one punches a chunk the new one scanned as
	// local.
	m.mu.Lock()
	old := m.att
	m.att = nil
	m.mu.Unlock()
	if old != nil {
		old.st.TierClose()
		old.cancel()
		old.wg.Wait()
	}
	m.mu.Lock()
	for _, f := range m.files {
		f.mu.Lock()
		f.verifyTail = true
		f.mu.Unlock()
	}
	m.mu.Unlock()
	if err := st.AttachTier(flatsqlrt.TierRoutes{
		ChunkBytes: m.cfg.ChunkBytes, MarginBytes: uint64(m.cfg.MarginChunks) * m.cfg.ChunkBytes,
		Wait: m.cfg.FetchWait, Hold: m.cfg.WriteHold, Suffix: m.cfg.Suffix, Prefixes: m.cfg.Lanes,
	}); err != nil {
		return err
	}
	root := st.Root()
	adopted := 0
	for _, lane := range m.cfg.Lanes {
		dir := lane
		if !strings.HasSuffix(dir, "/") {
			dir = filepath.Dir(dir)
		}
		err := filepath.WalkDir(filepath.Join(root, filepath.FromSlash(dir)), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return nil
				}
				return err
			}
			if !d.Type().IsRegular() {
				return nil
			}
			rel, rerr := filepath.Rel(root, p)
			if rerr != nil {
				return rerr
			}
			rel = filepath.ToSlash(rel)
			if !st.TierRouted(rel) {
				return nil
			}
			id, aerr := st.TierAdopt(rel)
			if aerr != nil {
				return aerr
			}
			adopted++
			f := m.fileFor(rel)
			f.mu.Lock()
			f.id = id
			f.mu.Unlock()
			return nil
		})
		if err != nil {
			st.TierClose()
			return fmt.Errorf("remote tier: register %s: %w", lane, err)
		}
	}
	// Every file the registry names must be routed and on disk; a missing one
	// is reported, not invented.
	for rel := range m.registered {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel))); err != nil && !errors.Is(err, os.ErrNotExist) {
			st.TierClose()
			return err
		}
	}
	// The chunks the last boot read stay local this run as well: the
	// engine's open reads much the same set again (its newest checkpoint and
	// segments), and a boot must not need the object store.
	sticky := m.readBootSet(st)
	st.TierSetBooting(true)
	ctx, cancel := context.WithCancel(m.ctx)
	a := &attachment{st: st, ctx: ctx, cancel: cancel}
	m.mu.Lock()
	m.att = a
	m.booted = false
	m.bootGen++
	gen := m.bootGen
	m.mu.Unlock()
	for i := 0; i < 4; i++ {
		a.wg.Add(1)
		go m.fetcher(a)
	}
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		select {
		case <-ctx.Done():
		case <-time.After(m.cfg.BootWindow):
			m.bootDone(gen)
		}
	}()
	m.cfg.Logf("remote tier: attached %d routed file(s) under %d lane(s) to %s/%s (chunk %d bytes, cache %d bytes, %d boot chunk(s) kept local)",
		adopted, len(m.cfg.Lanes), m.cfg.Bucket, m.layout.base(), m.cfg.ChunkBytes, m.cfg.CacheBytes, sticky)
	return nil
}

// DetachStore refuses parked callers, stops every use of st and returns.
func (m *Manager) DetachStore(st *flatsqlrt.NativeStore) {
	m.mu.Lock()
	a := m.att
	if a == nil || a.st != st {
		m.mu.Unlock()
		return
	}
	m.att = nil
	m.mu.Unlock()
	m.refusedDetached.Add(st.TierStats().Refused)
	st.TierClose()
	a.cancel()
	a.wg.Wait()
}

// RefusedEver counts the reads refused since the manager started, over
// every store it was attached to.
func (m *Manager) RefusedEver() uint64 { return m.refusedDetached.Load() + m.RefusedReads() }

// BootDone ends the boot window: chunks read from now on may be evicted.
// The store calls it once the engine is open; the window also ends by itself.
func (m *Manager) BootDone() {
	m.mu.Lock()
	gen := m.bootGen
	m.mu.Unlock()
	m.bootDone(gen)
}

func (m *Manager) bootDone(gen int) {
	m.mu.Lock()
	a := m.att
	if a == nil || m.bootGen != gen || m.booted {
		m.mu.Unlock()
		return
	}
	m.booted = true
	m.mu.Unlock()
	a.st.TierSetBooting(false)
	if err := m.writeBootSet(a.st); err != nil {
		m.noteErr("record the boot chunks: %v", err)
	}
}

const bootSetName = "boot-chunks"

// writeBootSet records the sticky chunks (those read while booting, and the
// last boot's) so the next run keeps them local too.
func (m *Manager) writeBootSet(st *flatsqlrt.NativeStore) error {
	var b strings.Builder
	for id := uint32(0); id < st.TierCount(); id++ {
		info, err := st.TierInfo(id, false)
		if err != nil || info.Unlinked {
			continue
		}
		_, sticky, _ := st.TierChunks(id)
		for c, v := range sticky {
			if v == 1 { // read by this boot (2: carried from the last one)
				fmt.Fprintf(&b, "%s\t%d\n", info.Rel, c)
			}
		}
	}
	if err := os.MkdirAll(m.cfg.StateDir, 0o700); err != nil {
		return err
	}
	tmp := filepath.Join(m.cfg.StateDir, bootSetName+".tmp")
	if err := os.WriteFile(tmp, []byte(b.String()), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(m.cfg.StateDir, bootSetName))
}

// readBootSet marks the last boot's chunks sticky on st; it returns how many.
func (m *Manager) readBootSet(st *flatsqlrt.NativeStore) int {
	data, err := os.ReadFile(filepath.Join(m.cfg.StateDir, bootSetName))
	if err != nil {
		return 0
	}
	n := 0
	for _, line := range strings.Split(string(data), "\n") {
		rel, cs, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		var c uint32
		if _, err := fmt.Sscanf(cs, "%d", &c); err != nil {
			continue
		}
		m.mu.Lock()
		f := m.files[rel]
		m.mu.Unlock()
		if f == nil {
			continue
		}
		f.mu.Lock()
		id := f.id
		f.mu.Unlock()
		st.TierSetSticky(id, c)
		n++
	}
	return n
}

func (m *Manager) fileFor(rel string) *fileState {
	m.mu.Lock()
	defer m.mu.Unlock()
	f := m.files[rel]
	if f == nil {
		f = &fileState{rel: rel, pendingCut: math.MaxUint64, verifyTail: true}
		m.files[rel] = f
	}
	return f
}

// use pins the current attachment for one piece of work.
func (m *Manager) use() *attachment {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.att == nil {
		return nil
	}
	m.att.wg.Add(1)
	return m.att
}

func (m *Manager) noteErr(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	m.mu.Lock()
	m.lastErr, m.lastErrAt = msg, time.Now()
	m.mu.Unlock()
	m.cfg.Logf("remote tier: %s", msg)
}

// ---- the writer lease ---------------------------------------------------------------

func (m *Manager) canWrite() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.leaseHeld && m.fenced == "" && time.Now().Add(m.cfg.LeaseTTL/4).Before(m.leaseUntil)
}

func (m *Manager) fence(why string) {
	m.mu.Lock()
	if m.fenced == "" {
		m.fenced = why
	}
	m.leaseHeld = false
	m.mu.Unlock()
	m.cfg.Logf("remote tier: FENCED, this node stops writing to the remote store: %s", why)
}

func (m *Manager) leaseLoop() {
	defer m.loops.Done()
	for {
		wait := m.leaseStep()
		select {
		case <-m.ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (m *Manager) leaseStep() time.Duration {
	m.mu.Lock()
	held, fenced, etag, epoch := m.leaseHeld, m.fenced, m.leaseETag, m.leaseEpoch
	m.mu.Unlock()
	if fenced != "" {
		return m.cfg.LeaseTTL
	}
	ctx, cancel := context.WithTimeout(m.ctx, m.cfg.LeaseTTL/4)
	defer cancel()
	key := m.layout.LeaseKey()
	now := time.Now()
	mine := Lease{Holder: m.cfg.NodeID, Epoch: epoch, ExpiresMs: now.Add(m.cfg.LeaseTTL).UnixMilli()}
	setErr := func(err error) {
		m.mu.Lock()
		m.leaseErr = err.Error()
		m.mu.Unlock()
	}
	if held {
		tag, err := m.client.Put(ctx, key, mine.Encode(), Cond{IfMatch: etag})
		switch {
		case err == nil:
			m.mu.Lock()
			m.leaseETag, m.leaseUntil, m.leaseErr = tag, now.Add(m.cfg.LeaseTTL), ""
			m.mu.Unlock()
		case errors.Is(err, ErrPrecondition):
			m.fence("the writer lease was taken by another node")
		default:
			setErr(err)
		}
		return m.cfg.LeaseTTL / 3
	}
	data, tag, err := m.client.Get(ctx, key, 0, -1)
	next := Lease{Holder: m.cfg.NodeID, Epoch: 1, ExpiresMs: mine.ExpiresMs}
	cond := Cond{IfNoneMatch: "*"}
	switch {
	case errors.Is(err, ErrNotFound):
	case err != nil:
		setErr(err)
		return 2 * time.Second
	default:
		cur, derr := DecodeLease(data)
		if derr != nil {
			setErr(derr)
			return 2 * time.Second
		}
		if cur.Holder != m.cfg.NodeID {
			// Another node's prefix, live or not: its evicted chunks live
			// only here, so this node never takes it over by itself.
			state := "live"
			if now.UnixMilli() >= cur.ExpiresMs {
				state = "expired"
			}
			m.mu.Lock()
			m.refusedBy = fmt.Sprintf("%s (epoch %d, %s since %s)", cur.Holder, cur.Epoch, state,
				time.UnixMilli(cur.ExpiresMs).UTC().Format(time.RFC3339))
			m.mu.Unlock()
			return 15 * time.Second
		}
		next.Epoch = cur.Epoch + 1
		cond = Cond{IfMatch: tag}
	}
	newTag, err := m.client.Put(ctx, key, next.Encode(), cond)
	if err != nil {
		if errors.Is(err, ErrPrecondition) {
			m.mu.Lock()
			m.refusedBy = "another node took the lease at the same moment"
			m.mu.Unlock()
		} else {
			setErr(err)
		}
		return 5 * time.Second
	}
	m.mu.Lock()
	m.leaseHeld, m.leaseEpoch, m.leaseETag, m.leaseUntil, m.refusedBy, m.leaseErr = true, next.Epoch, newTag, now.Add(m.cfg.LeaseTTL), "", ""
	m.mu.Unlock()
	m.cfg.Logf("remote tier: writer lease held, epoch %d", next.Epoch)
	return m.cfg.LeaseTTL / 3
}

// ---- write-behind, eviction, deferred deletes ---------------------------------------

func (m *Manager) workLoop() {
	defer m.loops.Done()
	t := time.NewTicker(m.cfg.UploadEvery)
	defer t.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-t.C:
		}
		if a := m.use(); a != nil {
			m.pass(a)
			a.wg.Done()
		}
	}
}

// Flush runs one write-behind pass now (store-tier and tests of the node).
func (m *Manager) Flush() {
	if a := m.use(); a != nil {
		m.pass(a)
		a.wg.Done()
	}
}

func (m *Manager) pass(a *attachment) {
	m.passMu.Lock()
	defer m.passMu.Unlock()
	st := a.st
	m.mu.Lock()
	booted := m.booted
	m.mu.Unlock()
	writable := booted && m.canWrite()
	n := st.TierCount()
	var live []*fileState
	caughtUp := true
	for id := uint32(0); id < n; id++ {
		info, err := st.TierInfo(id, true)
		if err != nil {
			continue
		}
		f := m.fileFor(info.Rel)
		f.mu.Lock()
		f.id = id
		if info.CutFloor < f.pendingCut {
			f.pendingCut = info.CutFloor
		}
		f.synced, f.gen = info.Synced, info.Gen
		if info.Unlinked {
			if !f.pendingDelete {
				f.pendingDelete, f.unlinkedAt = true, time.Now()
			}
			f.mu.Unlock()
			continue
		}
		f.pendingDelete = false
		f.mu.Unlock()
		if writable && a.ctx.Err() == nil {
			m.replicate(a, f, info)
		}
		f.mu.Lock()
		if f.synced > f.replicated() || f.pendingCut != math.MaxUint64 {
			caughtUp = false
			if f.lagSince.IsZero() {
				f.lagSince = time.Now()
			}
		} else {
			f.lagSince = time.Time{}
		}
		f.mu.Unlock()
		live = append(live, f)
	}
	if writable && a.ctx.Err() == nil && !m.noEvict.Load() {
		budget := m.cfg.CacheBytes
		if m.evictDown.Load() {
			budget = 0
		}
		m.evict(a, live, budget)
	}
	if writable && a.ctx.Err() == nil {
		if caughtUp {
			m.deleteUnlinked(a)
			if time.Since(m.lastOrphanGC) > orphanEvery {
				m.collectOrphans(a, live)
				m.lastOrphanGC = time.Now()
			}
		}
	}
	m.reportEvicted(a)
}

func (m *Manager) readLocal(st *flatsqlrt.NativeStore, rel string, off, n uint64) ([]byte, error) {
	buf := make([]byte, n)
	got, err := st.TierPread(rel, buf, int64(off))
	if err != nil {
		return nil, err
	}
	if uint64(got) != n {
		return nil, fmt.Errorf("%s: short read at %d (%d of %d bytes)", rel, off, got, n)
	}
	return buf, nil
}

// loadManifest reads f's committed manifest once (f.mu not held).
func (m *Manager) loadManifest(ctx context.Context, f *fileState) error {
	f.mu.Lock()
	loaded := f.loaded
	f.mu.Unlock()
	if loaded {
		return nil
	}
	data, tag, err := m.client.Get(ctx, m.layout.ManifestKey(f.rel), 0, -1)
	var man *Manifest
	switch {
	case errors.Is(err, ErrNotFound):
		tag = ""
	case err != nil:
		return err
	default:
		if man, err = DecodeManifest(data); err != nil {
			return fmt.Errorf("%s: %w", f.rel, err)
		}
	}
	f.mu.Lock()
	if !f.loaded {
		f.committed, f.etag, f.loaded = man, tag, true
		f.badChunk = man != nil && man.Chunk != m.cfg.ChunkBytes
	}
	f.mu.Unlock()
	return nil
}

// verifiedEnd is how much of work still matches the local file: its length
// clamped to the file, cut back past any resident chunk or tail whose bytes
// differ (a truncate the last run did not get to report). An evicted chunk
// is trusted: its manifest entry was checked against the local bytes before
// they were punched.
func (m *Manager) verifiedEnd(st *flatsqlrt.NativeStore, f *fileState, work *Manifest) uint64 {
	fi, err := os.Stat(filepath.Join(st.Root(), filepath.FromSlash(f.rel)))
	if err != nil {
		return 0
	}
	end := work.Length
	if uint64(fi.Size()) < end {
		end = uint64(fi.Size())
	}
	state, _, _ := st.TierChunks(f.id)
	full := work.Full()
	if work.TailLen > 0 && end == work.Length {
		if b, err := m.readLocal(st, f.rel, full, work.TailLen); err != nil || sha256.Sum256(b) != work.TailSHA {
			end = full
		}
	}
	for i := len(work.Chunks) - 1; i >= 0; i-- {
		if uint64(i+1)*work.Chunk > end {
			continue
		}
		if i < len(state) && state[i] != flatsqlrt.TierResident {
			break
		}
		b, err := m.readLocal(st, f.rel, uint64(i)*work.Chunk, work.Chunk)
		if err == nil && sha256.Sum256(b) == work.Chunks[i] {
			break
		}
		end = uint64(i) * work.Chunk
	}
	return end
}

// replicate brings f's remote copy up to its synced length. Only the work
// loop runs it; f.mu is held only to read and settle f's fields, never
// across the network, so a fetch of f is never held up by an upload.
func (m *Manager) replicate(a *attachment, f *fileState, info flatsqlrt.TierFileInfo) {
	st, ctx := a.st, a.ctx
	if err := m.loadManifest(ctx, f); err != nil {
		m.noteErr("read the manifest of %s: %v", f.rel, err)
		return
	}
	f.mu.Lock()
	committed, etag, cut, verify, bad := f.committed, f.etag, f.pendingCut, f.verifyTail, f.badChunk
	f.mu.Unlock()
	if bad {
		return
	}
	var work *Manifest
	if committed != nil {
		work = committed.Clone()
	} else {
		work = &Manifest{Chunk: m.cfg.ChunkBytes}
	}
	if verify && committed != nil {
		if end := m.verifiedEnd(st, f, work); end < cut {
			cut = end
		}
	}
	chunk := m.cfg.ChunkBytes
	state, _, _ := st.TierChunks(f.id)
	// A chunk that is not local has its only copy here: no cut goes below
	// it. (A truncate below a chunk makes it local first, so only an
	// anomaly reaches this clamp.)
	var floor uint64
	for i := len(state) - 1; i >= 0; i-- {
		if state[i] != flatsqlrt.TierResident {
			floor = uint64(i+1) * chunk
			break
		}
	}
	target := info.Synced
	if cut < floor || target < floor {
		m.noteErr("%s: a cut to %d (synced %d) would drop the only copy of a chunk below %d; the remote copy keeps them", f.rel, cut, target, floor)
		cut = max(cut, floor)
		target = max(target, floor)
	}
	var garbage []string
	if cut < work.Length {
		garbage = append(garbage, work.CutTo(cut)...)
	}
	if target < work.Length {
		garbage = append(garbage, work.CutTo(target)...)
	}
	abort := func(format string, args ...any) {
		f.mu.Lock()
		if cut < f.pendingCut {
			f.pendingCut = cut
		}
		f.mu.Unlock()
		if format != "" {
			m.noteErr(format, args...)
		}
	}
	full := target / chunk
	base := m.layout.FileBase(f.rel)
	for i := uint64(len(work.Chunks)); i < full; i++ {
		if i < uint64(len(state)) && state[i] != flatsqlrt.TierResident {
			abort("%s: chunk %d is not local and not replicated; it is not uploaded", f.rel, i)
			return
		}
		b, err := m.readLocal(st, f.rel, i*chunk, chunk)
		if err != nil {
			abort("%v", err)
			return
		}
		if now, err := st.TierInfo(f.id, false); err != nil || now.Gen != info.Gen {
			abort("")
			return
		}
		sum := sha256.Sum256(b)
		if _, err := m.client.Put(ctx, base+ChunkName(i, sum), b, Cond{IfNoneMatch: "*"}); err != nil && !errors.Is(err, ErrPrecondition) {
			abort("upload chunk %d of %s: %v", i, f.rel, err)
			return
		}
		work.Chunks = append(work.Chunks, sum)
	}
	tail := target - full*chunk
	if tail > 0 {
		b, err := m.readLocal(st, f.rel, full*chunk, tail)
		if err != nil {
			abort("%v", err)
			return
		}
		sum := sha256.Sum256(b)
		if work.TailLen != tail || work.TailSHA != sum {
			if _, err := m.client.Put(ctx, base+TailName(sum, tail), b, Cond{IfNoneMatch: "*"}); err != nil && !errors.Is(err, ErrPrecondition) {
				abort("upload the tail of %s: %v", f.rel, err)
				return
			}
			if work.TailLen > 0 {
				garbage = append(garbage, TailName(work.TailSHA, work.TailLen))
			}
			work.TailLen, work.TailSHA = tail, sum
		}
	} else if work.TailLen > 0 {
		garbage = append(garbage, TailName(work.TailSHA, work.TailLen))
		work.TailLen, work.TailSHA = 0, [32]byte{}
	}
	work.Length = target
	if now, err := st.TierInfo(f.id, false); err != nil || now.Gen != info.Gen {
		abort("")
		return
	}
	if committed != nil && etag != "" && sameContent(committed, work) {
		f.mu.Lock()
		f.verifyTail, f.pendingCut = false, math.MaxUint64
		f.mu.Unlock()
		return
	}
	if !m.canWrite() {
		abort("")
		return
	}
	m.mu.Lock()
	work.Epoch = m.leaseEpoch
	m.mu.Unlock()
	cond := Cond{IfNoneMatch: "*"}
	if etag != "" {
		cond = Cond{IfMatch: etag}
	}
	tag, err := m.client.Put(ctx, m.layout.ManifestKey(f.rel), work.Encode(), cond)
	if errors.Is(err, ErrPrecondition) {
		abort("")
		m.fence("the manifest of " + f.rel + " changed under this node")
		return
	}
	if err != nil {
		abort("commit the manifest of %s: %v", f.rel, err)
		return
	}
	f.mu.Lock()
	f.committed, f.etag, f.lastCommit, f.verifyTail, f.pendingCut = work, tag, time.Now(), false, math.MaxUint64
	f.mu.Unlock()
	keep := map[string]bool{}
	if work.TailLen > 0 {
		keep[TailName(work.TailSHA, work.TailLen)] = true
	}
	for i, c := range work.Chunks {
		keep[ChunkName(uint64(i), c)] = true
	}
	for _, g := range garbage {
		if !keep[g] {
			if err := m.client.Delete(ctx, base+g); err != nil {
				m.noteErr("delete %s%s: %v", base, g, err)
			}
		}
	}
}

func sameContent(a, b *Manifest) bool {
	if a.Length != b.Length || a.Chunk != b.Chunk || a.TailLen != b.TailLen || a.TailSHA != b.TailSHA || len(a.Chunks) != len(b.Chunks) {
		return false
	}
	for i := range a.Chunks {
		if a.Chunks[i] != b.Chunks[i] {
			return false
		}
	}
	return true
}

func (m *Manager) register(rel string) error {
	m.mu.Lock()
	done := m.registered[rel]
	m.mu.Unlock()
	if done {
		return nil
	}
	if err := os.MkdirAll(m.cfg.StateDir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(m.cfg.StateDir, registryName), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(rel + "\n")
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if d, derr := os.Open(m.cfg.StateDir); derr == nil {
		_ = d.Sync()
		d.Close()
	}
	m.mu.Lock()
	m.registered[rel] = true
	m.mu.Unlock()
	return nil
}

type candidate struct {
	f     *fileState
	c     uint32
	atime uint32
}

// evict punches the least recently used replicated chunks until the routed
// files' allocated bytes fit the cache.
func (m *Manager) evict(a *attachment, files []*fileState, budget int64) {
	st := a.st
	var used int64
	var cands []candidate
	for _, f := range files {
		used += allocated(filepath.Join(st.Root(), filepath.FromSlash(f.rel)))
		f.mu.Lock()
		man := f.committed
		f.mu.Unlock()
		if man == nil || f.badChunk {
			continue
		}
		state, sticky, atime := st.TierChunks(f.id)
		for c := 0; c < len(man.Chunks); c++ {
			if c < len(state) && state[c] != flatsqlrt.TierResident {
				continue
			}
			if c < len(sticky) && sticky[c] != 0 {
				continue
			}
			var at uint32
			if c < len(atime) {
				at = atime[c]
			}
			cands = append(cands, candidate{f, uint32(c), at})
		}
	}
	if used <= budget {
		return
	}
	sort.SliceStable(cands, func(i, j int) bool { return cands[i].atime < cands[j].atime })
	chunk := m.cfg.ChunkBytes
	for _, k := range cands {
		if used <= budget || a.ctx.Err() != nil {
			return
		}
		f := k.f
		f.mu.Lock()
		man, gen := f.committed, f.gen
		f.mu.Unlock()
		if man == nil || int(k.c) >= len(man.Chunks) {
			continue
		}
		if err := st.TierEvictBegin(f.id, k.c, gen); err != nil {
			continue
		}
		b, err := m.readLocal(st, f.rel, uint64(k.c)*chunk, chunk)
		if err != nil || sha256.Sum256(b) != man.Chunks[k.c] {
			st.TierEvictEnd(f.id, k.c, false)
			f.mu.Lock()
			if cut := uint64(k.c) * chunk; cut < f.pendingCut {
				f.pendingCut = cut
			}
			f.mu.Unlock()
			m.noteErr("%s: chunk %d differs from its replicated copy; it stays local and is uploaded again", f.rel, k.c)
			continue
		}
		if err := m.register(f.rel); err != nil {
			st.TierEvictEnd(f.id, k.c, false)
			m.noteErr("record %s as tiered: %v", f.rel, err)
			return
		}
		err = st.TierPunch(f.rel, int64(uint64(k.c)*chunk), int64(chunk))
		st.TierEvictEnd(f.id, k.c, err == nil)
		if err != nil {
			m.noteErr("evict chunk %d of %s: %v", k.c, f.rel, err)
			continue
		}
		used -= int64(chunk)
	}
}

// orphanEvery is how often the work loop collects orphaned objects (and
// once after each start, when it first catches up).
const orphanEvery = 10 * time.Minute

// collectOrphans deletes the chunk and tail objects of live files that their
// committed manifest does not name. Only this writer adds objects under the
// prefix, and never outside a pass, so an unnamed object is garbage.
func (m *Manager) collectOrphans(a *attachment, files []*fileState) {
	for _, f := range files {
		f.mu.Lock()
		man, loaded := f.committed, f.loaded
		f.mu.Unlock()
		if !loaded || man == nil {
			continue
		}
		keep := map[string]bool{}
		for i, c := range man.Chunks {
			keep[ChunkName(uint64(i), c)] = true
		}
		if man.TailLen > 0 {
			keep[TailName(man.TailSHA, man.TailLen)] = true
		}
		base := m.layout.FileBase(f.rel)
		objs, err := m.client.List(a.ctx, base)
		if err != nil {
			m.noteErr("list %s: %v", base, err)
			return
		}
		for _, o := range objs {
			name := strings.TrimPrefix(o.Key, base)
			orphan := (strings.HasPrefix(name, "c/") || strings.HasPrefix(name, "t/")) && !strings.Contains(name[2:], "/") && !keep[name]
			if !orphan {
				continue
			}
			if err := m.client.Delete(a.ctx, o.Key); err != nil {
				m.noteErr("delete orphan %s: %v", o.Key, err)
				return
			}
		}
	}
}

// deleteUnlinked removes the remote copies of unlinked files once every live
// file is replicated through its synced end (so a compaction's next
// generation is safe in the store before the old one leaves it).
func (m *Manager) deleteUnlinked(a *attachment) {
	m.mu.Lock()
	var gone []*fileState
	for _, f := range m.files {
		if f.pendingDelete {
			gone = append(gone, f)
		}
	}
	m.mu.Unlock()
	for _, f := range gone {
		f.mu.Lock()
		if !f.pendingDelete {
			f.mu.Unlock()
			continue
		}
		objs, err := m.client.List(a.ctx, m.layout.FileBase(f.rel))
		if err == nil {
			// The manifest first: a copy without one is garbage, never a file.
			sort.SliceStable(objs, func(i, j int) bool {
				return strings.HasSuffix(objs[i].Key, "/m") && !strings.HasSuffix(objs[j].Key, "/m")
			})
			for _, o := range objs {
				if err = m.client.Delete(a.ctx, o.Key); err != nil {
					break
				}
			}
		}
		if err != nil {
			m.noteErr("delete the remote copy of unlinked %s: %v", f.rel, err)
		} else {
			f.pendingDelete, f.committed, f.etag, f.loaded, f.verifyTail = false, nil, "", false, true
			m.mu.Lock()
			delete(m.files, f.rel)
			m.mu.Unlock()
		}
		f.mu.Unlock()
	}
}

func (m *Manager) liveEvictedBytes(st *flatsqlrt.NativeStore) int64 {
	var n int64
	for id := uint32(0); id < st.TierCount(); id++ {
		state, _, _ := st.TierChunks(id)
		for _, s := range state {
			if s == flatsqlrt.TierEvicted {
				n += int64(m.cfg.ChunkBytes)
			}
		}
	}
	return n
}

func (m *Manager) reportEvicted(a *attachment) {
	n := m.liveEvictedBytes(a.st)
	m.mu.Lock()
	changed := n != m.evictedLast
	m.evictedLast = n
	fn := m.cfg.OnEvictedBytes
	m.mu.Unlock()
	if changed && fn != nil {
		fn(n)
	}
}

// ---- fetch on a miss --------------------------------------------------------------------

func (m *Manager) fetcher(a *attachment) {
	defer a.wg.Done()
	for {
		id, c, got, closed := a.st.TierNextMiss(500 * time.Millisecond)
		if closed || a.ctx.Err() != nil {
			return
		}
		if !got {
			continue
		}
		err := m.fetch(a, id, c)
		if err != nil {
			m.noteErr("fetch chunk %d of tier file %d: %v", c, id, err)
		}
		a.st.TierMissDone(id, c, err == nil)
		if err == nil {
			n := m.liveEvictedBytes(a.st)
			m.mu.Lock()
			m.evictedLast = n
			m.mu.Unlock()
		}
	}
}

func (m *Manager) fetch(a *attachment, id, c uint32) error {
	info, err := a.st.TierInfo(id, false)
	if err != nil {
		return err
	}
	f := m.fileFor(info.Rel)
	ctx, cancel := context.WithTimeout(a.ctx, m.cfg.FetchWait*3/4)
	defer cancel()
	if err := m.loadManifest(ctx, f); err != nil {
		return err
	}
	f.mu.Lock()
	man := f.committed
	f.mu.Unlock()
	if man == nil || int(c) >= len(man.Chunks) {
		return fmt.Errorf("%s: chunk %d is a hole the remote store has no copy of", info.Rel, c)
	}
	key := m.layout.FileBase(info.Rel) + ChunkName(uint64(c), man.Chunks[c])
	data, _, err := m.client.Get(ctx, key, 0, -1)
	if err != nil {
		return err
	}
	if uint64(len(data)) != man.Chunk || sha256.Sum256(data) != man.Chunks[c] {
		return fmt.Errorf("%s: the remote chunk %d does not match its manifest", info.Rel, c)
	}
	return a.st.TierFill(info.Rel, data, int64(uint64(c)*man.Chunk))
}
