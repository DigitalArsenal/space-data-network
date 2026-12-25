package storage

// format4_daemon.go — the daemon on store format 5, "p4": one SQLite table
// file per source feed x standard (P/<TYPE>/<provider@source>.db, untagged
// records in P/<TYPE>/local.db), in the FlatSQL engine (stack design
// docs/architecture/flatsql-sqlite-partitions.md §10, G7; build-out contract
// §5.4, §5.5, C-37). A row holds no provider or source string: the file is
// the feed, and a row's batch and publishing node are small per-file ids.
//
// It is the default store format: SDN_STORE_FORMAT unset (or "4"/"sqlite",
// any case) selects it, "1" is format 1 and "2" is format 2, both unchanged
// (storeFormatFor). NewFlatSQLStore then opens:
//
//   - THE ENGINE (internal/storage/format4): one threaded instance holding
//     every record in its feed files, the per-file batch counters, the type
//     indexes and the
//     full-text index under <data>/fsql5/. Every record read and write of the
//     node goes there through format4Backend (format4_daemon_writes.go,
//     format4_daemon_reads.go). No record path takes s.mu or the control
//     instance's lock, and no read waits on a writer.
//   - THE CONTROL INSTANCE (control_instance.go) on <data>/fsql5/control.db:
//     the control tables only, as format 2's.
//
// Format 4 opens an activated format-4 store, or creates a fresh one in an
// empty data directory. It refuses formats 2 and 3 by name and a format-1
// store store-migrate has not migrated (§2.4); formats 1 and 2 refuse a
// format-4 store before they touch a file (format4RefusedByOtherFormats).
// The duplicate rank (W-h) and the engine hot window (W-m) do not exist here.

import (
	"context"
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

	"github.com/spacedatanetwork/sdn-server/internal/flatsqldrv"
	"github.com/spacedatanetwork/sdn-server/internal/remotepages"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage/format2"
	"github.com/spacedatanetwork/sdn-server/internal/storage/format4"
	"github.com/spacedatanetwork/sdn-server/internal/storage/format4/marker"
	"github.com/spacedatanetwork/sdn-server/internal/versioninfo"
)

// format4ControlDBName is the control instance's database under fsql4/.
const format4ControlDBName = "control.db"

// format4CloseDeadline bounds the engine's stop at Close: the node's
// shutdown drain (cmd/spacedatanetwork nodeDrainTimeout).
const format4CloseDeadline = 30 * time.Second

// ErrFormat4Store: a format-1 or format-2 open of a format-4 store. Neither
// may recreate record tables beside it.
var ErrFormat4Store = errors.New("the store requires the format-5 engine; start the daemon without SDN_STORE_FORMAT (or with SDN_STORE_FORMAT=5); existing format-4 stores convert automatically, or use store-migrate --to 5")

// Test hooks: the daemon never compiles an artifact; tests do, and they name
// the engine build they run on (SDN_P4_WASM).
var (
	format4CompileOnMiss = false
	format4AOTCacheDir   = func() string { return engineAOTCacheDir() }
	format4OpenEngine    = func(ctx context.Context, opt format4.Options) (format4.API, error) {
		e, err := format4.Open(ctx, opt)
		if err != nil {
			return nil, err
		}
		return e, nil
	}
)

// format4Daemon is the daemon-side state of a format-4 store.
type format4Daemon struct {
	// ctx is what record reads and writes run under: canceled at Close,
	// never a deadline.
	ctx    context.Context
	cancel context.CancelFunc
	opt    format4.Options

	// engine is the open engine. A trap fences it (every call ErrStopped)
	// and reopen swaps in a fresh one; init replays the journal.
	engine     atomic.Pointer[format4Engine]
	reopenMu   sync.Mutex
	reopening  atomic.Bool
	quotaBytes int64

	// types are the schemas registered with the engine (C-5 keeps them on
	// disk; a write registers a schema the open did not).
	typesMu sync.Mutex
	types   map[string]bool
	// sealed are the encrypted types this store has registered ("EPM_SEALED.fbs"):
	// each on its first record, and at start those the store already holds.
	sealed      []string
	sealedAdded func()
	ident       func(schema string) (string, bool)

	// derived is what the reads derive from the engine's counters, kept
	// under its counter-state stamp (f4Keep).
	derived f4Derived

	// tier is the remote tier (storage.remote; nil: none). The engine's
	// quota counts logical stream sizes, which include the chunks held only
	// remotely, so the quota it is given is the node's plus those bytes.
	tier        *remotepages.Manager
	quotaBase   atomic.Int64
	tierEvicted atomic.Int64
}

// applyQuota hands the engine the node's quota widened by the bytes the
// remote tier holds (a tiered store only).
func (d *format4Daemon) applyQuota() error {
	base := d.quotaBase.Load()
	if base > 0 {
		base += d.tierEvicted.Load()
	}
	return d.api().SetQuota(base)
}

// f4Derived holds the totals and summaries the daemon derives from the
// engine's counters (format4_daemon_reads.go), for one engine and one
// counter-state stamp (format4.API State: no write started or ended since).
// Formats 1 and 2 answer the same reads from counters they keep in host
// memory; this is that for format 4, with the engine's counters as the one
// source.
type f4Derived struct {
	mu    sync.Mutex
	eng   *format4Engine
	stamp uint64
	vals  map[any]any
}

// f4DerivedKeys bounds the kept answers (heads are kept per filter).
const f4DerivedKeys = 1024

// f4Keep answers key from what the daemon keeps, or from load, keeping its
// answer while the engine's counter state stands. clone copies an answer
// out, so a caller owns what it gets (nil: the value is immutable).
func f4Keep[T any](d *format4Daemon, key any, clone func(T) T, load func() (T, error)) (T, error) {
	out := func(v T) T {
		if clone == nil {
			return v
		}
		return clone(v)
	}
	eng := d.engine.Load()
	stamp, ok := eng.State()
	if ok {
		d.derived.mu.Lock()
		v, hit := d.derived.vals[key]
		hit = hit && d.derived.eng == eng && d.derived.stamp == stamp
		d.derived.mu.Unlock()
		if hit {
			return out(v.(T)), nil
		}
	}
	v, err := load()
	if err != nil || !ok {
		return v, err
	}
	if now, still := eng.State(); still && now == stamp {
		d.derived.mu.Lock()
		if d.derived.eng != eng || d.derived.stamp != stamp || len(d.derived.vals) >= f4DerivedKeys {
			d.derived.eng, d.derived.stamp, d.derived.vals = eng, stamp, map[any]any{}
		}
		d.derived.vals[key] = v
		d.derived.mu.Unlock()
		return out(v), nil
	}
	return v, nil
}

// format4Engine boxes the API for the atomic pointer.
type format4Engine struct{ format4.API }

func (d *format4Daemon) api() format4.API { return d.engine.Load().API }

// format4WriteReopenWait bounds how long a write the fenced engine refused
// waits for onFailure's reopen (stack #1347).
var format4WriteReopenWait = 2 * time.Minute

// putAcrossReopen puts a batch. When the engine refuses it because a trap or
// hang fenced it (ErrStopped), the write waits for onFailure to swap in the
// reopened engine and puts once more, so a publication or registry write does
// not fail for a fence the daemon recovers from on its own. Records are
// content addressed: one the fenced engine already made durable comes back a
// DUP, never a second copy. Only writes wait; reads answer at once.
func (d *format4Daemon) putAcrossReopen(ctx context.Context, batch format4.Batch) ([]format4.Outcome, error) {
	fenced := d.engine.Load()
	got, err := fenced.API.Put(ctx, batch)
	if err == nil || !errors.Is(err, format4.ErrStopped) {
		return got, err
	}
	deadline := time.NewTimer(format4WriteReopenWait)
	defer deadline.Stop()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return got, err
		case <-deadline.C:
			return got, err
		case <-tick.C:
			if next := d.engine.Load(); next != fenced {
				log.Infof("format 5: a %s write the fenced engine refused is retried on the reopened engine", batch.Type)
				return next.API.Put(ctx, batch)
			}
		}
	}
}

// format4RefusedByOtherFormats is the format-1 and format-2 guard: a store
// with format-4 markers never opens as either, and nothing is touched first.
func format4RefusedByOtherFormats(basePath string) error {
	m, err := marker.Read(basePath)
	if err != nil {
		return fmt.Errorf("inspect %s: %w", filepath.Join(basePath, marker.Dir), err)
	}
	if m.Format4() {
		return fmt.Errorf("%w (%s)", ErrFormat4Store, basePath)
	}
	return nil
}

// format2StorePresent reports format-2 or format-3 markers (fsql2/STORE or
// fsql2/MIGRATED, a finished or unfinished format-2 migration).
func format2StorePresent(basePath string) (bool, error) {
	for _, name := range []string{"STORE", "MIGRATED"} {
		if _, err := os.Lstat(filepath.Join(basePath, format2.Dir, name)); err == nil {
			return true, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	return false, nil
}

// StoreFormat is the store format NewFlatSQLStore opens basePath as.
// SDN_STORE_FORMAT names it when set. Unset, the default, is format 5, but a
// store an earlier format holds keeps that format: a format-1 store opens as
// format 1 until store-migrate --to 5 migrates it (offline, the daemon
// stopped), and an activated format-2 store is refused by name. A process
// that cannot run format 5 (format4.Runnable) opens an empty data directory
// as format 1; one whose runtime self-test is inconclusive refuses to open it.
func StoreFormat(basePath string) (int, error) {
	format, _, err := storeFormat(basePath)
	return format, err
}

// storeFormatFor is StoreFormat for NewFlatSQLStore, which says when the
// default leaves a format-1 store on format 1.
func storeFormatFor(basePath string) (int, error) {
	format, keptFormat1, err := storeFormat(basePath)
	if keptFormat1 {
		log.Warnf("store format 5 is the default, but %s holds a format-1 store: it opens as format 1. To migrate it, stop the daemon and run `spacedatanetwork store-migrate --to 5 --store %s`; SDN_STORE_FORMAT=1 keeps format 1 without this notice",
			basePath, basePath)
	}
	return format, err
}

// storeFormat is StoreFormat, and whether the default keeps a format-1 store
// on format 1.
func storeFormat(basePath string) (format int, keptFormat1 bool, err error) {
	if requested, err := format4.Requested(); err != nil || requested != 0 {
		return requested, false, err
	}
	held, err := heldStoreFormat(basePath)
	if err != nil || held != 0 {
		return held, held == 1, err
	}
	ok, unconfirmed, why := format4.RunnableState()
	if unconfirmed {
		// A new store's format is permanent; a busy start must not make it 1.
		return 0, false, fmt.Errorf("store format 5 (the default) is not confirmed for the new store in %s: %s; start again, or set SDN_STORE_FORMAT", basePath, why)
	}
	if !ok {
		format4NotRunnableOnce.Do(func() {
			log.Warnf("store format 5 (the default) cannot run in this process: %s; a new store is format 1", why)
		})
		return 1, false, nil
	}
	return 5, false, nil
}

var format4NotRunnableOnce sync.Once

// heldStoreFormat is the format of the store in basePath: 4 for a format-4
// store (activated, or activating: fsql4 markers, or control.flatsqldb a
// directory), 1 for a format-1 store (control.flatsqldb a file, a format-4
// migration of it unfinished included), 0 for none. An activated format-2
// store is ErrFormat2Store.
func heldStoreFormat(basePath string) (int, error) {
	if migrated, err := format2.Migrated(basePath); err != nil {
		return 0, fmt.Errorf("inspect %s: %w", filepath.Join(basePath, format2.Dir), err)
	} else if migrated {
		return 0, fmt.Errorf("%w (%s)", ErrFormat2Store, basePath)
	}
	m, err := marker.Read(basePath)
	if err != nil {
		return 0, fmt.Errorf("inspect %s: %w", filepath.Join(basePath, marker.Dir), err)
	}
	switch {
	case m.Format4() || m.LegacyControlDir:
		if m.StoreValid {
			return int(m.Format), nil
		}
		return 5, nil
	case m.LegacyControlFile:
		return 1, nil
	}
	return 0, nil
}

// format4CreateMode decides how the engine opens <data>/fsql5 (§5.5): an
// activated store opens; an activation store-migrate left half done is
// finished first; a format-1 store it has not migrated is refused; an
// empty data directory is created fresh. Caller holds the store lock.
func format4CreateMode(basePath string) (format4.CreateMode, error) {
	if f2, err := format2StorePresent(basePath); err != nil {
		return 0, err
	} else if f2 {
		return 0, fmt.Errorf("%w (%s)", format4.ErrWrongFormat, basePath)
	}
	m, err := marker.Read(basePath)
	if err != nil {
		return 0, err
	}
	if m.NeedsFinish() {
		if err := marker.FinishActivation(basePath); err != nil {
			return 0, fmt.Errorf("format 5: finish the activation: %w", err)
		}
		log.Infof("format 5: finished the activation store-migrate began (%s moved to %s)", marker.LegacyControl, marker.PreFormat4Dir)
		if m, err = marker.Read(basePath); err != nil {
			return 0, err
		}
	}
	switch {
	case m.Activated() || m.RecoverablePromotion || m.LegacyControlDir:
		// The engine checks the markers (P4_E_FORMAT when they are not an
		// activated store's).
		return format4.OpenExisting, nil
	case m.LegacyControlFile:
		return 0, fmt.Errorf("%w (%s)", format4.ErrNotMigrated, basePath)
	default:
		return format4.CreateFresh, nil
	}
}

// format4StampedLayout is the store layout this binary's embedded engine
// supports (versioninfo.MaxStoreLayout, which a test holds equal to the
// engine's capability). Tests set it to exercise a layout-2 build.
var format4StampedLayout = versioninfo.MaxStoreLayout

// RemoteTierStateDir is the remote tier's local state under storage.path
// (stack #3224): the record of files with chunks held only remotely.
const RemoteTierStateDir = "remote-tier"

// newFormat4Store is NewFlatSQLStore on store format 5.
func newFormat4Store(basePath string, validator *sds.Validator, cfg storeConfig) (*FlatSQLStore, error) {
	if err := os.MkdirAll(basePath, 0o700); err != nil {
		return nil, fmt.Errorf("failed to create storage directory: %w", err)
	}
	lock, err := acquireStoreLock(basePath)
	if err != nil {
		return nil, err
	}
	opened := false
	defer func() {
		if !opened {
			if cfg.remoteTier != nil {
				cfg.remoteTier.Close()
			}
			_ = lock.release()
		}
	}()
	if err := migrateStore5Locked(context.Background(), basePath); err != nil {
		return nil, err
	}
	if cfg.remoteTier == nil {
		// A store whose files still have chunks only in an object store does
		// not open without the tier that holds them.
		if err := remotepages.CheckUnconfigured(filepath.Join(basePath, RemoteTierStateDir)); err != nil {
			return nil, err
		}
	}
	mode, err := format4CreateMode(basePath)
	if err != nil {
		return nil, err
	}
	// Every record of every standard is visible to SQL (layout 2): there is no
	// window. An existing layout-1 store is promoted at its first registration
	// (one way).
	if format4StampedLayout < 2 {
		return nil, fmt.Errorf("format 5: this build's engine supports layout %d; every record visible needs layout 2", format4StampedLayout)
	}

	ctx, cancel := context.WithCancel(context.Background())
	d := &format4Daemon{ctx: ctx, cancel: cancel, types: map[string]bool{}, sealedAdded: func() {}}
	if validator != nil {
		d.ident = validator.FileIdentifier
	}
	dataRoot, err := filepath.Abs(basePath)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("format 5: %w", err)
	}
	d.opt = format4.Options{
		UnlimitedVisibility: true,
		Tuning:              format4.Tuning{RowCacheBytes: cfg.rowCacheBytes},
		DataRoot:            dataRoot,
		Create:              mode,
		GseqFloor:           1,
		Cores:               runtime.NumCPU(),
		AOTCacheDir:         format4AOTCacheDir(),
		CompileOnMiss:       format4CompileOnMiss,
	}
	d.opt.OnFailure = d.onFailure
	if cfg.remoteTier != nil {
		d.tier = cfg.remoteTier
		d.opt.Tier = cfg.remoteTier
		d.quotaBase.Store(cfg.quotaBytes)
		cfg.remoteTier.OnEvicted(func(n int64) {
			d.tierEvicted.Store(n)
			if d.engine.Load() == nil {
				return // the open sets the quota once the engine is up
			}
			if err := d.applyQuota(); err != nil {
				log.Warnf("format 5: widen the quota by the %d bytes held remotely: %v", n, err)
			}
		})
		cfg.remoteTier.Start()
	}
	engineStart := time.Now()
	api, err := format4OpenEngine(ctx, d.opt)
	if err != nil {
		cancel()
		if d.tier != nil && d.tier.RefusedEver() > 0 {
			// Safe (nothing was cut), but the open needs the object store.
			return nil, fmt.Errorf("format 5: open the engine: %w: the open reads chunks held only in the remote store, which did not answer (%v); the node starts once it does", remotepages.ErrColdReadRefused, err)
		}
		return nil, fmt.Errorf("format 5: open the engine: %w", err)
	}
	d.engine.Store(&format4Engine{api})
	// A reopen after a trap opens what is now an activated store.
	d.opt.Create = format4.OpenExisting
	log.Infof("format 5: engine open in %s (%s)", time.Since(engineStart).Round(time.Millisecond), describeFormat4Mode(mode))
	closeEngine := func() {
		cancel()
		cctx, ccancel := context.WithTimeout(context.Background(), format4CloseDeadline)
		_ = d.api().Close(cctx)
		ccancel()
	}
	auxiliaryMetadata, err := openAuxiliaryMetadataStore(filepath.Join(basePath, auxiliaryMetadataFileName), false)
	if err != nil {
		closeEngine()
		return nil, fmt.Errorf("failed to open auxiliary metadata: %w", err)
	}
	auxiliaryMetadata.chunkBytes = cfg.auxReplayChunkBytes
	auxiliaryOpened := false
	defer func() {
		if !auxiliaryOpened {
			auxiliaryMetadata.Close()
		}
	}()

	// The control instance lives beside the feed files.
	controlDir := filepath.Join(basePath, marker.Dir)
	if err := os.MkdirAll(controlDir, 0o700); err != nil {
		closeEngine()
		return nil, fmt.Errorf("format 5: %w", err)
	}
	dbPath := filepath.Join(basePath, "sdn.db") // salts the local-EPM key, as in format 1
	controlDBPath := filepath.Join(controlDir, format4ControlDBName)
	start := time.Now()
	engine, engineDB, mark, err := openControlInstance(basePath, controlDBPath)
	if err != nil {
		closeEngine()
		return nil, err
	}
	log.Infof("format 5: control instance on %s (%s) in %s", controlDBPath, controlDurabilityDescription(engineDB),
		time.Since(start).Round(time.Millisecond))
	db := flatsqldrv.Open(engineDB)
	if mib := resolveEnginePageCacheMiB(); mib > 0 {
		if _, err := db.Exec(fmt.Sprintf("PRAGMA cache_size = -%d", mib*1024)); err != nil {
			log.Warnf("format 5: control page cache: %v", err)
		}
	}
	if _, err := db.Exec("PRAGMA foreign_keys = ON"); err != nil {
		db.Close()
		engine.Close()
		closeEngine()
		return nil, fmt.Errorf("failed to enable foreign keys: %w", err)
	}

	store := &FlatSQLStore{
		db:                   db,
		engine:               engine,
		engineDB:             engineDB,
		auxiliaryMetadata:    auxiliaryMetadata,
		assetPinTransactions: sqlAssetPinTransactionBeginner{db: db},
		validator:            validator,
		dbPath:               dbPath,
		basePath:             basePath,
		lock:                 lock,
		engineSources:        map[string]bool{},
		engineResident:       map[string]int64{},
		engineSchemaLoaded:   map[string]bool{},
		engineExcluded:       map[string]bool{},
		engineEpoch:          1,
		poisonWatch:          newEnginePoisonWatch(),
		controlDBDurable:     true,
		controlDBPath:        controlDBPath,
		checkpointStop:       make(chan struct{}),
		checkpointDone:       make(chan struct{}),
		f4:                   d,
	}
	store.rb = format4Backend{s: store, d: d}
	store.clearSortTemp()
	// Record reads never consult a hot window: none exists here.
	store.engineHotHydrated.Store(true)
	auxiliaryOpened = true
	fail := func(err error) (*FlatSQLStore, error) {
		store.Close()
		return nil, err
	}

	auxResume := auxiliaryResumeOffset(mark, auxiliaryMetadata)
	store.bootAuxFrom = auxResume
	store.bootAuxWarm = auxResume > 0
	store.auxCheckpointedOffset.Store(auxResume)
	store.auxAppliedOffset.Store(auxResume)
	if err := store.initControlTables(); err != nil {
		return fail(fmt.Errorf("failed to initialize control tables: %w", err))
	}
	auxApplied, auxThrough, err := auxiliaryMetadata.ReplayFrom(store, auxResume)
	if err != nil {
		return fail(fmt.Errorf("failed to replay auxiliary metadata: %w", err))
	}
	store.noteAuxiliaryAppliedThrough(auxThrough)
	store.bootAuxFrames = auxApplied
	store.auxReplayed.Store(true)

	if mode == format4.CreateFresh {
		// Last: pre-format-4 binaries now fail loudly on this store (§2.1).
		if err := createLegacyControlDir(basePath); err != nil {
			return fail(err)
		}
	}
	d.sealedAdded = func() { store.recognizedCache.Store(nil) }
	if err := d.registerTypes(validator); err != nil {
		return fail(err)
	}
	if m, err := marker.Read(basePath); err == nil {
		log.Infof("storage: backend format 5, stream format %d, layout %d", m.Format, m.Layout)
	}
	if cfg.quotaBytes > 0 {
		d.quotaBytes = cfg.quotaBytes
		set := func() error { return d.api().SetQuota(cfg.quotaBytes) }
		if d.tier != nil {
			set = d.applyQuota
		}
		if err := set(); err != nil {
			return fail(fmt.Errorf("format 5: set the quota: %w", err))
		}
	}
	format4Backend{s: store, d: d}.warmCounters()

	if err := store.Checkpoint(); err != nil {
		log.Warnf("format 5: initial checkpoint failed (nothing is lost): %v", err)
	}
	if interval := resolveCheckpointInterval(); interval > 0 {
		store.checkpointRunning.Store(true)
		go store.runCheckpointLoop(interval)
	}
	if err := store.recoverPublicationJournal(); err != nil {
		return fail(err)
	}
	store.startEnginePoisonWatch()
	if d.tier != nil {
		d.tier.BootDone()
	}
	opened = true
	return store, nil
}

func describeFormat4Mode(mode format4.CreateMode) string {
	if mode == format4.CreateFresh {
		return "a fresh store, or the one this directory holds"
	}
	return "an activated store"
}

// createLegacyControlDir makes <data>/control.flatsqldb a directory, so a
// binary from before format 4 fails on it instead of creating an empty
// format-1 store beside this one.
func createLegacyControlDir(basePath string) error {
	p := filepath.Join(basePath, marker.LegacyControl)
	if err := os.Mkdir(p, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("format 5: create %s: %w", p, err)
	}
	dir, err := os.Open(basePath)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// Format4TypeSpec is a schema's engine registration, the one rule the daemon
// and store-migrate --to 5 both register by: format4.TypeSpecFor (a sealed
// standard CID-only, one whose sealed field a rule reads refused: C-46 (7)),
// or, for a routed standard with no embedded binary schema (an encrypted one,
// C-25), the CID-only spec with its file identifier (ident, the validator's).
// Such a type still stores and serves its frames by CID, arrival and tags;
// the engine extracts nothing from it and creates no SQL relation.
func Format4TypeSpec(schema string, ident func(schema string) (string, bool)) (format4.TypeSpec, error) {
	spec, err := format4.TypeSpecFor(schema)
	if err == nil || ident == nil || errors.Is(err, format2.ErrSealedRuleField) {
		return spec, err
	}
	typ, terr := sds.SchemaNameToTable(schema)
	if terr != nil {
		return spec, err
	}
	id, ok := ident(typ + ".fbs")
	if !ok || len(id) != 4 {
		return spec, err
	}
	var fid [4]byte
	copy(fid[:], id)
	return format4.CIDOnlyTypeSpec(typ, fid), nil
}

// format4TypeSpec is Format4TypeSpec with the daemon's validator.
func (d *format4Daemon) format4TypeSpec(schema string) (format4.TypeSpec, error) {
	spec, err := Format4TypeSpec(schema, d.ident)
	spec.A18Bound, spec.UnlimitedVisibility = 0, true
	return spec, err
}

// format4RecordSchemas are the standards the validator embeds that the
// stream store registers as record types: every schema with a table name,
// except the engine's own journal and checkpoint frames.
func format4RecordSchemas(validator *sds.Validator) []string {
	var schemas []string
	for _, schema := range validator.Schemas() {
		// These schemas describe the engine's own journal/checkpoint frames;
		// their identifiers cannot be registered as user record types.
		if id, ok := validator.FileIdentifier(schema); ok && (id == "$FMB" || id == "$FCK" || id == "$FSG") {
			continue
		}
		if _, err := sds.SchemaNameToTable(schema); err != nil {
			continue
		}
		schemas = append(schemas, schema)
	}
	return schemas
}

// UnregisteredStandard is a standard the stream store does not register.
type UnregisteredStandard struct {
	Schema string
	Err    error
}

// SealedRuleRefusals are the embedded standards the stream store leaves
// unregistered because a field SDN seals at rest is one an extraction rule
// reads (format2.ErrSealedRuleField: its plaintext would land in an index).
// Bounded and unlimited stores treat them alike: the node starts, the
// standard has no SQL relation (a statement naming it is an error) and every
// write to it is refused with that error. It reads only the binary's
// registries, never a store, so `spacedatanetwork status` and
// `store-migrate --status` report the same list the daemon logs at start.
func SealedRuleRefusals(validator *sds.Validator) []UnregisteredStandard {
	if validator == nil {
		return nil
	}
	var out []UnregisteredStandard
	for _, schema := range format4RecordSchemas(validator) {
		if _, err := Format4TypeSpec(schema, validator.FileIdentifier); errors.Is(err, format2.ErrSealedRuleField) {
			out = append(out, UnregisteredStandard{Schema: schema, Err: err})
		}
	}
	return out
}

// registerTypes registers every standard the validator embeds (§5.5 step 7).
// Re-registering identical bytes is a no-op in the engine. A standard
// SealedRuleRefusals names is left unregistered, with a warning, on a bounded
// and an unlimited store alike; any other refusal of an unlimited
// registration aborts before the first registration (and so before the
// store's one-way promotion).
func (d *format4Daemon) registerTypes(validator *sds.Validator) error {
	if validator == nil {
		return nil
	}
	refused := map[string]bool{}
	for _, r := range SealedRuleRefusals(validator) {
		refused[r.Schema] = true
		log.Warnf("format 5: %s is not registered; its writes are refused and it has no SQL relation: %v", r.Schema, r.Err)
	}
	var schemas []string
	for _, schema := range format4RecordSchemas(validator) {
		if !refused[schema] {
			schemas = append(schemas, schema)
		}
	}
	if d.opt.UnlimitedVisibility {
		for _, schema := range schemas {
			spec, err := d.format4TypeSpec(schema)
			if err == nil {
				err = d.api().ValidateType(spec)
			}
			if err != nil {
				return fmt.Errorf("format 5: registration preflight %s: %w", schema, err)
			}
		}
	}
	for _, schema := range schemas {
		if err := d.ensureType(schema); err != nil {
			if d.opt.UnlimitedVisibility || errors.Is(err, format4.ErrUnlimitedRelationsUnsupported) {
				if m, readErr := marker.Read(d.opt.DataRoot); d.opt.UnlimitedVisibility && readErr == nil && m.Unlimited {
					log.Errorf("format 5: %s unavailable after layout promotion: %v", schema, err)
					continue
				}
				return fmt.Errorf("format 5: %s is not registered: %w", schema, err)
			}
			log.Warnf("format 5: %s is not registered: %v", schema, err)
		}
	}
	held, err := d.api().Types(d.ctx)
	if err != nil {
		return fmt.Errorf("format 5: list the stored types: %w", err)
	}
	for _, t := range held {
		if _, sealed := sds.SealedBase(t.Type); sealed {
			if err := d.ensureType(t.Type + ".fbs"); err != nil {
				log.Warnf("format 5: %s is not registered: %v", t.Type, err)
			}
		}
	}
	return nil
}

// ensureType registers schema with the engine once per daemon.
func (d *format4Daemon) ensureType(schema string) error {
	d.typesMu.Lock()
	defer d.typesMu.Unlock()
	if d.types[schema] {
		return nil
	}
	spec, err := d.format4TypeSpec(schema)
	if err != nil {
		return err
	}
	var before marker.Markers
	if spec.UnlimitedVisibility {
		before, err = marker.Read(d.opt.DataRoot)
		if err != nil {
			return err
		}
	}
	if spec.UnlimitedVisibility && !before.Unlimited {
		log.Infof("format 5: promoting the store (stream format %d, layout %d) to unlimited SQL visibility", before.Format, before.Layout)
	}
	if err := d.api().RegisterType(spec); err != nil {
		return fmt.Errorf("register %s: %w", schema, err)
	}
	if spec.UnlimitedVisibility && !before.Unlimited {
		after, err := marker.Read(d.opt.DataRoot)
		if err != nil {
			return err
		}
		log.Infof("format 5: SQL visibility registration complete; stream format %d layout %d", after.Format, after.Layout)
	}
	d.types[schema] = true
	if _, sealed := sds.SealedBase(schema); sealed && !slices.Contains(d.sealed, schema) {
		d.sealed = append(d.sealed, schema)
		d.sealedAdded()
	}
	return nil
}

// onFailure is the engine's OnFailure: a trap or hang fenced it. The daemon
// reopens it (init replays the journal); calls meanwhile answer ErrStopped.
func (d *format4Daemon) onFailure(err error) {
	log.Errorf("format 5: the engine failed and is fenced (%v); reopening", err)
	if !d.reopening.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer d.reopening.Store(false)
		for attempt := 1; d.ctx.Err() == nil; attempt++ {
			d.reopenMu.Lock()
			if d.ctx.Err() != nil {
				d.reopenMu.Unlock()
				return
			}
			api, err := format4OpenEngine(d.ctx, d.opt)
			if err == nil {
				if d.quotaBytes > 0 {
					q := d.quotaBytes
					if d.tier != nil {
						q += d.tierEvicted.Load()
					}
					if qerr := api.SetQuota(q); qerr != nil {
						log.Warnf("format 5: reapply quota after reopen: %v", qerr)
					}
				}
				old := d.engine.Swap(&format4Engine{api})
				d.reopenMu.Unlock()
				cctx, cancel := context.WithTimeout(context.Background(), time.Second)
				_ = old.Close(cctx)
				cancel()
				d.typesMu.Lock()
				d.types = map[string]bool{} // re-registered on use (a no-op for persisted specs)
				d.typesMu.Unlock()
				log.Infof("format 5: engine reopened after %d attempt(s)", attempt)
				return
			}
			d.reopenMu.Unlock()
			log.Errorf("format 5: reopen attempt %d failed: %v", attempt, err)
			select {
			case <-d.ctx.Done():
				return
			case <-time.After(format4ReopenBackoff(attempt)):
			}
		}
	}()
}

// format4ReopenBackoff is the wait before reopen attempt+1: a second per
// attempt, at most 30 s.
func format4ReopenBackoff(attempt int) time.Duration {
	if d := time.Duration(attempt) * time.Second; d < 30*time.Second {
		return d
	}
	return 30 * time.Second
}

// close stops the engine within the shutdown drain deadline.
func (d *format4Daemon) close() error {
	d.cancel()
	d.reopenMu.Lock()
	defer d.reopenMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), format4CloseDeadline)
	defer cancel()
	err := d.api().Close(ctx)
	if d.tier != nil {
		d.tier.Close()
	}
	return err
}

// ReclaimEmptyFeed removes the on-disk .db and .fsdata stream files of a
// format-5 feed that now holds zero live rows (stack #3250). When the feed
// still holds any live record or has no stream file on disk, it returns
// immediately without touching the engine.
func (s *FlatSQLStore) ReclaimEmptyFeed(ctx context.Context, schemaName, providerID, sourceName string) (format4.PruneResult, error) {
	if s == nil || s.f4 == nil || s.f4.tier != nil || s.closed.Load() {
		return format4.PruneResult{}, nil
	}
	b, ok := s.rb.(format4Backend)
	if !ok {
		return format4.PruneResult{}, nil
	}
	typ, err := f4Type(schemaName)
	if err != nil {
		return format4.PruneResult{}, err
	}
	provider := strings.TrimSpace(providerID)
	source := strings.TrimSpace(sourceName)
	if provider == "" || source == "" {
		return format4.PruneResult{}, nil
	}
	d := s.f4
	engineRoot := filepath.Join(d.opt.DataRoot, marker.Dir)
	if !format4.FeedHasStreamFiles(engineRoot, typ, provider, source) {
		return format4.PruneResult{}, nil
	}
	read, done := b.readContext(ctx)
	head, err := d.api().Head(read, format4.Query{Type: typ, Lane: f4Lane(provider, source, "", "", "")})
	done()
	if errors.Is(err, format4.ErrNoType) {
		return format4.PruneResult{}, nil
	}
	if err != nil {
		return format4.PruneResult{}, err
	}
	if head.N > 0 {
		return format4.PruneResult{}, nil
	}

	s.tagMu.Lock()
	defer s.tagMu.Unlock()
	d.reopenMu.Lock()
	defer d.reopenMu.Unlock()
	if s.closed.Load() || d.ctx.Err() != nil {
		return format4.PruneResult{}, ErrStoreClosed
	}
	if !format4.FeedHasStreamFiles(engineRoot, typ, provider, source) {
		return format4.PruneResult{}, nil
	}
	read, done = b.readContext(ctx)
	head, err = d.api().Head(read, format4.Query{Type: typ, Lane: f4Lane(provider, source, "", "", "")})
	done()
	if errors.Is(err, format4.ErrNoType) || (err == nil && head.N > 0) {
		return format4.PruneResult{}, nil
	}
	if err != nil {
		return format4.PruneResult{}, err
	}

	old := d.engine.Load()
	closeCtx, closeCancel := context.WithTimeout(context.Background(), format4CloseDeadline)
	closeErr := old.Close(closeCtx)
	closeCancel()
	var pruned format4.PruneResult
	var pruneErr error
	if closeErr == nil {
		pruned, pruneErr = format4.PruneEmptyAndRetiredFeeds(engineRoot)
	}
	next, openErr := format4OpenEngine(d.ctx, d.opt)
	if openErr != nil {
		d.onFailure(openErr)
		return pruned, fmt.Errorf("reopen format 5 engine after empty-feed reclaim: %w", openErr)
	}
	if d.quotaBytes > 0 {
		if qerr := next.SetQuota(d.quotaBytes); qerr != nil {
			log.Warnf("format 5: reapply quota after empty-feed reclaim: %v", qerr)
		}
	}
	d.engine.Store(&format4Engine{next})
	d.typesMu.Lock()
	d.types = map[string]bool{}
	d.typesMu.Unlock()
	d.derived.mu.Lock()
	d.derived.eng, d.derived.stamp, d.derived.vals = nil, 0, nil
	d.derived.mu.Unlock()
	if closeErr != nil {
		return pruned, fmt.Errorf("close format 5 engine before empty-feed reclaim: %w", closeErr)
	}
	if pruneErr != nil {
		return pruned, pruneErr
	}
	return pruned, nil
}

// Format4 reports whether this store runs store format 5.
func (s *FlatSQLStore) Format4() bool { return s != nil && s.f4 != nil }
