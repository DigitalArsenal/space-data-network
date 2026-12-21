package kubo

// Garbage collection of the in-process Kubo repository.
//
// Plain Kubo collects garbage only when started as `ipfs daemon --enable-gc`
// (corerepo.PeriodicGC). The node builds Kubo in process and never ran that
// loop, so Datastore.GCPeriod, Datastore.StorageMax and
// Datastore.StorageGCWatermark of the repository's config were never read and
// every block the node ever fetched or unpinned stayed on disk (host-01,
// 2026-11-28: 157.52 GB against a StorageMax of 120 GB, its volume 98 % full).
//
// This is that loop, with the same three settings and the same defaults: every
// GCPeriod (1h; "0" turns it off) the repository's size is compared with
// StorageMax x StorageGCWatermark % (10GB, 90), and above it a collection
// removes every block that is not kept. Kept are what Kubo keeps (recursive
// and direct pins with their DAGs, the MFS root) and the publications the
// node's store names as still in use (Config.GCKeep): a follower does not pin
// the publications it imports, and its readers fetch the current one from this
// repository.
//
// A collection never runs while an import is between its first fetch and the
// store taking the result (HoldGC), and an import that starts while a
// collection runs, or waits to run, waits for it to end.
//
// A collection that ends still above the watermark has shown that what remains
// is kept, so the next one waits until there can be something to free: until
// the repository has grown by the headroom between the watermark and
// StorageMax past where that collection left it, or for gcFloorRetryPeriods
// periods (what was unpinned meanwhile without the repository growing). Plain
// Kubo collects again every period, and each collection holds Kubo's
// collection lock, which every pinned add and pin waits for: host-01 kept 59 GB
// against a watermark of 58.5 GB, and from December 2026 collected every hour
// for 11 to 110 minutes while module publishes waited and failed (stack #2706).

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/ipfs/go-cid"
	"github.com/ipfs/kubo/config"
	"github.com/ipfs/kubo/core/corerepo"
	"github.com/ipfs/kubo/gc"
)

// Kubo's own defaults for a repository whose config leaves them out
// (corerepo.NewGC, corerepo.PeriodicGC).
const (
	defaultGCPeriod           = "1h"
	defaultStorageMax         = "10GB"
	defaultStorageGCWatermark = 90
)

// gcPlan is the repository's garbage collection settings, resolved.
type gcPlan struct {
	// period is the time between two checks; 0 is Kubo's "collection off".
	period time.Duration
	// storageMax is Datastore.StorageMax in bytes, and watermark the size
	// above which a check collects.
	storageMax, watermark uint64
}

// gcFloorRetryPeriods is how many periods a collection that ended above the
// watermark waits at most before the next one, however little the repository
// grew: a day at Kubo's default period of an hour.
const gcFloorRetryPeriods = 24

// headroom is how much the repository grows past where a collection left it,
// above the watermark, before the next one runs: the room between the
// watermark and StorageMax, at least a hundredth of StorageMax.
func (p gcPlan) headroom() uint64 {
	room := p.storageMax - p.watermark
	return max(room, p.storageMax/100)
}

// gcFloor is where the last collection left the repository when that was
// still above the watermark; the zero gcFloor is none.
type gcFloor struct {
	// size is the repository's size when that collection ended, and at when.
	size uint64
	at   time.Time
	// told is whether a check has said it waits for this floor.
	told bool
}

// due reports whether a check at size and now collects: with no floor, or
// once the repository has grown by the headroom past it, or the floor is
// gcFloorRetryPeriods periods old.
func (f gcFloor) due(plan gcPlan, size uint64, now time.Time) bool {
	return f.at.IsZero() || size >= f.size+plan.headroom() || !now.Before(f.retryAt(plan))
}

func (f gcFloor) retryAt(plan gcPlan) time.Time {
	return f.at.Add(gcFloorRetryPeriods * plan.period)
}

// gcPlanFrom reads Datastore.GCPeriod, StorageMax and StorageGCWatermark as
// Kubo reads them. Nothing is written back to the repository's config.
func gcPlanFrom(k *config.Config) (gcPlan, error) {
	periodText := k.Datastore.GCPeriod
	if periodText == "" {
		periodText = defaultGCPeriod
	}
	period, err := time.ParseDuration(periodText)
	if err != nil {
		return gcPlan{}, fmt.Errorf("Datastore.GCPeriod %q: %w", k.Datastore.GCPeriod, err)
	}
	if period < 0 {
		return gcPlan{}, fmt.Errorf("Datastore.GCPeriod %q is negative", k.Datastore.GCPeriod)
	}
	maxText := k.Datastore.StorageMax
	if maxText == "" {
		maxText = defaultStorageMax
	}
	storageMax, err := humanize.ParseBytes(maxText)
	if err != nil {
		return gcPlan{}, fmt.Errorf("Datastore.StorageMax %q: %w", k.Datastore.StorageMax, err)
	}
	percent := k.Datastore.StorageGCWatermark
	if percent == 0 {
		percent = defaultStorageGCWatermark
	}
	if percent < 0 || percent > 100 {
		return gcPlan{}, fmt.Errorf("Datastore.StorageGCWatermark %d is not a percentage", percent)
	}
	return gcPlan{period: period, storageMax: storageMax, watermark: storageMax * uint64(percent) / 100}, nil
}

// gcGate keeps collections and imports apart. Any number of holds may be out
// at once. A collection begins only when none is, and from the moment one is
// asked for until it has ended, a new hold waits: the collection waits for
// the imports in flight alone, so imports that overlap cannot keep it from
// ever starting. A goroutine that has a hold must not ask for a second one.
type gcGate struct {
	mu sync.Mutex
	// holds is the holds out; waiting a collection that waits for them to
	// end; collecting one that runs.
	holds      int
	waiting    bool
	collecting bool
	changed    chan struct{}
}

func newGCGate() *gcGate { return &gcGate{changed: make(chan struct{})} }

// signal wakes every waiter; the caller holds mu.
func (g *gcGate) signal() {
	close(g.changed)
	g.changed = make(chan struct{})
}

// await blocks until ready reports true (asked under mu) and returns with mu
// held, or returns false, without mu, when ctx ends first.
func (g *gcGate) await(ctx context.Context, ready func() bool) bool {
	for {
		g.mu.Lock()
		if ready() {
			return true
		}
		changed := g.changed
		g.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return false
		}
	}
}

// hold takes a hold and returns its release, which is safe to call twice. It
// reports false, with a release that does nothing, when ctx ended before the
// hold could be taken: the caller is not protected and must not go on.
func (g *gcGate) hold(ctx context.Context) (func(), bool) {
	if !g.await(ctx, func() bool { return !g.collecting && !g.waiting }) {
		return func() {}, false
	}
	g.holds++
	g.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			g.holds--
			g.signal()
			g.mu.Unlock()
		})
	}, true
}

// begin waits until no hold is out and marks a collection running; false
// when ctx ended first.
func (g *gcGate) begin(ctx context.Context) bool {
	g.mu.Lock()
	g.waiting = true
	g.mu.Unlock()
	if !g.await(ctx, func() bool { return g.holds == 0 }) {
		g.mu.Lock()
		g.waiting = false
		g.signal()
		g.mu.Unlock()
		return false
	}
	g.waiting, g.collecting = false, true
	g.mu.Unlock()
	return true
}

// held is the number of holds out.
func (g *gcGate) held() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.holds
}

func (g *gcGate) end() {
	g.mu.Lock()
	g.collecting = false
	g.signal()
	g.mu.Unlock()
}

// HoldGC keeps garbage collection from starting until the returned release is
// called, and first waits for a collection that is running, or waiting to
// run, to end. An import holds it from its first fetch until the node's store
// has taken what it fetched: the blocks it fetches are not pinned, and a
// collection in between would remove them from the repository the node's
// readers fetch from. It reports false when ctx ended before the hold was
// taken: the caller must not fetch. The release is safe to call twice. A nil
// node has no collection to hold: it reports true.
func (n *Node) HoldGC(ctx context.Context) (release func(), held bool) {
	if n == nil || n.gcGate == nil {
		return func() {}, true
	}
	return n.gcGate.hold(ctx)
}

// startGC runs the repository's periodic garbage collection until ctx ends.
// It reports whether the loop was started: false when the node's switch is
// off, the repository's GCPeriod is 0, or its settings cannot be read.
func (n *Node) startGC(ctx context.Context, cfg Config, k *config.Config) bool {
	if !cfg.GC {
		cfg.Logf("Kubo garbage collection is off (the node's storage.kubo_gc): unpinned blocks stay in the repository")
		return false
	}
	plan, err := gcPlanFrom(k)
	if err != nil {
		// A node that ran before this loop existed still starts with a
		// setting the loop cannot read; it says so and collects nothing.
		cfg.Logf("Kubo garbage collection NOT started, unpinned blocks stay in the repository: the repository config's %v", err)
		return false
	}
	if plan.period == 0 {
		cfg.Logf("Kubo garbage collection is off (the repository's Datastore.GCPeriod is 0): unpinned blocks stay in the repository")
		return false
	}
	cfg.Logf("Kubo garbage collection every %s when the repository is above %s (%s of Datastore.StorageMax %s)",
		plan.period, humanize.Bytes(plan.watermark), percentOf(plan.watermark, plan.storageMax), humanize.Bytes(plan.storageMax))
	n.gcDone = make(chan struct{})
	go func() {
		defer close(n.gcDone)
		timer := time.NewTimer(plan.period)
		defer timer.Stop()
		var floor gcFloor
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			floor = n.collectAboveWatermark(ctx, cfg, plan, floor)
			timer.Reset(plan.period)
		}
	}()
	return true
}

func percentOf(part, whole uint64) string {
	if whole == 0 {
		return "0 %"
	}
	return fmt.Sprintf("%d %%", (part*100+whole/2)/whole)
}

// gcWaitNotice is how long a collection waits for imports before it says so.
const gcWaitNotice = time.Minute

// gcStopWait is how long Stop waits for a collection to end before it closes
// the node under one that is still waiting for Kubo's collection lock.
const gcStopWait = 15 * time.Second

// collectAboveWatermark is one check: above the watermark, and past the floor
// the last collection left (gcFloor.due), it collects and logs the one line of
// that run. It answers the floor for the next check.
func (n *Node) collectAboveWatermark(ctx context.Context, cfg Config, plan gcPlan, floor gcFloor) gcFloor {
	before, err := n.ipfs.Repo.GetStorageUsage(ctx)
	if err != nil {
		if ctx.Err() == nil {
			cfg.Logf("Kubo GC: could not read the repository size: %v", err)
		}
		return floor
	}
	if before <= plan.watermark {
		return gcFloor{}
	}
	if !floor.due(plan, before, time.Now()) {
		if !floor.told {
			floor.told = true
			cfg.Logf("Kubo GC: repository at %s, above %s, not collected: the last collection left it at %s, pinned or publications in use; the next collects once it is past %s, or at %s",
				humanize.Bytes(before), humanize.Bytes(plan.watermark), humanize.Bytes(floor.size),
				humanize.Bytes(floor.size+plan.headroom()), floor.retryAt(plan).UTC().Format(time.RFC3339))
		}
		return floor
	}
	// A collection waits for the imports in flight; it says so once when the
	// wait is long, and names how long it waited in its line.
	waitStart := time.Now()
	noticeCtx, stopNotice := context.WithCancel(ctx)
	go func() {
		select {
		case <-noticeCtx.Done():
		case <-time.After(gcWaitNotice):
			cfg.Logf("Kubo GC: repository at %s, above %s; waiting for %d imports in flight to end", humanize.Bytes(before), humanize.Bytes(plan.watermark), n.gcGate.held())
		}
	}()
	began := n.gcGate.begin(ctx)
	stopNotice()
	if !began {
		return floor
	}
	defer n.gcGate.end()
	waited := time.Since(waitStart)
	// The imports the collection waited for added their blocks meanwhile: the
	// bytes freed are counted from the size the collection starts at.
	if waited >= 100*time.Millisecond {
		if before, err = n.ipfs.Repo.GetStorageUsage(ctx); err != nil {
			if ctx.Err() == nil {
				cfg.Logf("Kubo GC: could not read the repository size: %v", err)
			}
			return floor
		}
	}

	// What the node's store still holds is read before Kubo's collection lock
	// is taken: the store is never asked while that lock is held.
	var keep []cid.Cid
	if cfg.GCKeep != nil {
		held, err := cfg.GCKeep()
		if err != nil {
			// Without the list the collection would remove the publications
			// the node serves. The next check tries again.
			cfg.Logf("Kubo GC: not run, repository at %s: the publications in use could not be listed: %v", humanize.Bytes(before), err)
			return floor
		}
		for _, text := range held {
			c, err := cid.Decode(text)
			if err != nil {
				// An address that cannot be kept is content that would be
				// removed: nothing is collected until the list reads whole.
				cfg.Logf("Kubo GC: not run, repository at %s: a publication in use has the content address %q, which does not parse: %v", humanize.Bytes(before), text, err)
				return floor
			}
			keep = append(keep, c)
		}
	}

	start := time.Now()
	removed := 0
	// Advance heldGen before GC starts so no concurrent Held() walk caches
	// pre-GC results, and clear again once GC finishes so collected roots/leaves
	// cannot remain cached.
	n.invalidateHeldCache()
	// gc.GC waits here for Kubo's collection lock, which every add and pin in
	// flight holds and which no context ends. The roots are asked for once
	// the lock is held: a node that began to stop meanwhile collects nothing
	// and reads nothing.
	results := gc.GC(ctx, n.ipfs.Blockstore, n.ipfs.Repo.Datastore(), n.ipfs.Pinning, func(gcCtx context.Context) ([]cid.Cid, error) {
		if err := gcCtx.Err(); err != nil {
			return nil, err
		}
		roots, err := corerepo.BestEffortRoots(n.ipfs)
		if err != nil {
			return nil, err
		}
		return append(roots, keep...), nil
	})
	runErr := corerepo.CollectResult(ctx, results, func(cid.Cid) { removed++ })
	// CollectResult returns when ctx ends, with the sweep still on its way
	// out. The run is over, and the lock released, when the results close.
	for range results {
	}
	n.invalidateHeldCache()
	took := time.Since(start)

	sizeCtx := ctx
	if ctx.Err() != nil {
		// The node is stopping: the line still says what the run freed.
		var cancel context.CancelFunc
		sizeCtx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
	}
	after, err := n.ipfs.Repo.GetStorageUsage(sizeCtx)
	if err != nil {
		cfg.Logf("Kubo GC: removed %d blocks in %s, repository was %s; its size now could not be read: %v", removed, took.Round(time.Millisecond), humanize.Bytes(before), err)
		return gcFloor{}
	}
	var freed uint64
	if before > after {
		freed = before - after
	}
	line := fmt.Sprintf("Kubo GC: freed %d bytes (%s) in %d blocks, repository %s -> %s (collects above %s, Datastore.StorageMax %s), kept %d content addresses of publications in use besides the pins, took %s",
		freed, humanize.Bytes(freed), removed, humanize.Bytes(before), humanize.Bytes(after), humanize.Bytes(plan.watermark), humanize.Bytes(plan.storageMax), len(keep), took.Round(time.Millisecond))
	if waited >= time.Second {
		line += fmt.Sprintf(" after waiting %s for imports", waited.Round(time.Second))
	}
	if runErr != nil {
		line += fmt.Sprintf("; ended with: %v", runErr)
	}
	next := gcFloor{}
	if after > plan.watermark {
		next = gcFloor{size: after, at: time.Now()}
		over := "the size it collects at"
		if after > plan.storageMax {
			over = "Datastore.StorageMax"
		}
		line += fmt.Sprintf("; still above %s: what remains is pinned or a publication in use, so the next collection waits until the repository is past %s, or until %s",
			over, humanize.Bytes(after+plan.headroom()), next.retryAt(plan).UTC().Format(time.RFC3339))
	}
	cfg.Logf("%s", line)
	return next
}
