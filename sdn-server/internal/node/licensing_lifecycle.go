package node

// The licensing module's publications over their life: a call into the module
// is never cut off while it waits for Kubo, a faulted instance is replaced by
// the node itself, and a retired version lets go of its copy in Kubo.
//
// Before this (host-01, December 2026):
//   - the module adds each published version's encrypted bundle to Kubo. While
//     Kubo collected garbage that add waited, the call was cut off at its 30 s
//     budget, and what it had allocated stayed in the module's fixed 32 MB.
//     After eleven such calls it had no room for the 3 MB ffm module, and every
//     engine release failed to install (stack #1989, #2524);
//   - a faulted instance (out of memory, a trap, a call cut off) stayed in
//     service until someone restarted the whole node, which took
//     sdn.spaceaware.io down for about four minutes each time;
//   - every version ever published stayed pinned in Kubo: 906 engine releases
//     since 2026-10-16 (stack #2785).

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	plg "github.com/DigitalArsenal/spacedatastandards.org/lib/go/PLG"
	flatbuffers "github.com/google/flatbuffers/go"

	"github.com/spacedatanetwork/sdn-server/internal/license"
	"github.com/spacedatanetwork/sdn-server/internal/modulert"
	"github.com/spacedatanetwork/sdn-server/internal/modulert/caps"
	"github.com/spacedatanetwork/sdn-server/internal/pinpolicy"
	"github.com/spacedatanetwork/sdn-server/internal/wasmrt"
)

// licensingInvokeBudget is the wall-clock budget of one call into the
// licensing module. It is longer than one ipfs.* call may take
// (caps.IPFSCallTimeout), so when Kubo does not answer, the key server's add
// fails inside the guest and the guest returns, freeing what it copied,
// instead of being cut off while it waits.
const licensingInvokeBudget = caps.IPFSCallTimeout + 30*time.Second

// licensingInvokeContext is the context of one call into the licensing module.
func licensingInvokeContext() context.Context {
	return wasmrt.WithExecBudget(context.Background(), wasmrt.ExecBudget{Timeout: licensingInvokeBudget})
}

// licensingCopyBook keeps the Kubo copy of each published version: the
// licensing module adds a version's encrypted bundle to Kubo when it publishes
// it (key_server_publish_module, ipfs.add pinned under the module's FLOW_ASSET
// scope) and answers with its content address. A version holds its copy while
// it can be granted, and lets go of it when it is retired.
type licensingCopyBook struct {
	mu sync.Mutex
	// scope is where the module's adds are pinned; unset, nothing is unpinned.
	scope *pinpolicy.Scope
	// byKey is the content address of each published version's copy, by its
	// KEY_ID (<moduleId>:<version>).
	byKey map[string]string
}

// licensingCopies is the node's book; tests set its scope like the node does.
var licensingCopies = &licensingCopyBook{byKey: map[string]string{}}

// use sets the scope the licensing module's adds are pinned under: the
// module's own FLOW_ASSET scope, as its ipfs capability adds them.
func (b *licensingCopyBook) use(pins *pinpolicy.Policy, moduleID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if pins == nil {
		b.scope = nil
		return
	}
	scope := pins.Scope(pinpolicy.FlowAsset, moduleID)
	b.scope = &scope
}

// record notes keyID's copy, named by the $PLG the publish answered with. The
// caller is a publish, which holds licensingContentKeysMu. When the same
// version was published before with other bytes, its earlier copy is let go
// of once the publish is done.
func (b *licensingCopyBook) record(keyID string, descriptor []byte) {
	cid := publishedCopyCID(descriptor)
	if cid == "" {
		return
	}
	b.mu.Lock()
	previous := b.byKey[keyID]
	b.byKey[keyID] = cid
	b.mu.Unlock()
	if previous != "" && previous != cid {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
			defer cancel()
			if _, err := b.unpinUnlessCurrent(ctx, previous); err != nil {
				log.Warnf("licensing module: the earlier Kubo copy %s of %s is still pinned: %v", previous, keyID, err)
			}
		}()
	}
}

// release unpins the copy of a retired keyID, unless a version that is still
// published has the same content. It answers the copy's content address.
func (b *licensingCopyBook) release(ctx context.Context, keyID string) (string, error) {
	b.mu.Lock()
	cid := b.byKey[keyID]
	delete(b.byKey, keyID)
	b.mu.Unlock()
	if cid == "" {
		return "", nil
	}
	_, err := b.unpinUnlessCurrent(ctx, cid)
	return cid, err
}

// unpinUnlessCurrent unpins cid unless a published version uses it, and
// reports whether it did. It holds licensingContentKeysMu, which a publish
// holds from its add to its record, so a copy a publish has just added is
// never taken for an old one.
func (b *licensingCopyBook) unpinUnlessCurrent(ctx context.Context, cid string) (bool, error) {
	licensingContentKeysMu.Lock()
	defer licensingContentKeysMu.Unlock()
	b.mu.Lock()
	defer b.mu.Unlock()
	if cid == "" || b.scope == nil {
		return false, nil
	}
	for _, current := range b.byKey {
		if current == cid {
			return false, nil
		}
	}
	if err := b.scope.Unpin(ctx, cid); err != nil {
		return false, err
	}
	return true, nil
}

// dropStale unpins every copy the node's pin ledger names under the module's
// scope that no published version uses: the copies of versions retired before
// this node started, or before retiring a version unpinned its copy. Call it
// only once the whole catalog published without an error, so every current
// copy is in the book.
func (b *licensingCopyBook) dropStale(ctx context.Context) (released int, bytes int64, err error) {
	b.mu.Lock()
	scope := b.scope
	b.mu.Unlock()
	if scope == nil {
		return 0, 0, nil
	}
	rows, err := scope.Ledgered()
	if err != nil {
		return 0, 0, fmt.Errorf("list the module's copies: %w", err)
	}
	var errs []error
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		unpinned, err := b.unpinUnlessCurrent(ctx, row.CID)
		if err != nil {
			errs = append(errs, fmt.Errorf("unpin %s: %w", row.CID, err))
			continue
		}
		if unpinned {
			released++
			bytes += row.Bytes
		}
	}
	return released, bytes, errors.Join(errs...)
}

// publishedCopyCID is the content address of the copy a $PLG describes.
func publishedCopyCID(descriptor []byte) string {
	if len(descriptor) < 8 || !flatbuffers.BufferHasIdentifier(descriptor, "$PLG") {
		return ""
	}
	var cid string
	func() {
		// A malformed answer names no copy; it never takes the node down.
		defer func() { _ = recover() }()
		cid = strings.TrimSpace(string(plg.GetRootAsPLG(descriptor, 0).WASM_CID()))
	}()
	return cid
}

// dropStaleLicensingCopies runs dropStale under ctx and logs what it let go.
// It keeps Kubo's garbage collection from starting meanwhile (holdGC, nil for
// none), so each unpin is answered at once; the next collection frees what
// it unpinned.
func dropStaleLicensingCopies(ctx context.Context, holdGC func(context.Context) (func(), bool)) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	if holdGC != nil {
		release, held := holdGC(ctx)
		if !held {
			log.Warnf("licensing module: Kubo copies of old module versions were not looked for: %v", ctx.Err())
			return
		}
		defer release()
	}
	released, bytes, err := licensingCopies.dropStale(ctx)
	if released > 0 || err != nil {
		log.Infof("licensing module: unpinned %d Kubo copies (%d bytes) of module versions no longer published", released, bytes)
	}
	if err != nil {
		log.Warnf("licensing module: some Kubo copies of old module versions are still pinned: %v", err)
	}
}

// licensingHealMinInterval paces replacements: an instance that faults again
// at once is replaced at most once a minute. Tests shorten it.
var licensingHealMinInterval = time.Minute

// licensingHealer replaces a faulted licensing instance (modulert
// IsInstanceFault: out of memory, poisoned by a trap, or a call cut off at
// its budget) and loads the new one the way the node does at start, so the
// node never needs a restart for it.
type licensingHealer struct {
	ctx    context.Context
	mod    *modulert.Module
	reg    *license.PluginRegistry
	holdGC func(context.Context) (release func(), held bool)

	mu       sync.Mutex
	lastHeal time.Time
	// loaded is the generation of the last instance whose catalog was loaded.
	loaded atomic.Uint64
}

func newLicensingHealer(ctx context.Context, mod *modulert.Module, reg *license.PluginRegistry, holdGC func(context.Context) (func(), bool)) *licensingHealer {
	if ctx == nil {
		ctx = context.Background()
	}
	if holdGC == nil {
		holdGC = func(context.Context) (func(), bool) { return func() {}, true }
	}
	return &licensingHealer{ctx: ctx, mod: mod, reg: reg, holdGC: holdGC}
}

// watch replaces the module's instance whenever one of its calls ends in an
// instance fault, whoever made the call (a publish, a grant, a retirement).
func (h *licensingHealer) watch() {
	h.mod.SetInstanceFaultHandler(func(generation uint64, cause error) {
		if h.mod.Generation() != generation {
			// Every call to a faulted instance reports it; once it has been
			// replaced, the reports that follow have nothing to do.
			return
		}
		// Loading the catalog adds to Kubo, so garbage collection is held off
		// first. The hold is taken before the healer's lock: a publish that
		// faulted holds one already and heals under the lock, and must never
		// wait for this one.
		release, held := h.holdGC(h.ctx)
		if !held {
			return
		}
		defer release()
		if err := h.heal(generation, cause); err != nil {
			log.Errorf("licensing module: the faulted instance was not replaced: %v", err)
		}
	})
}

// heal replaces the instance of generation failed with a new one, then gives
// it its settings (server_configure_runtime) and the whole catalog, as at
// start. It does nothing when that instance has been replaced already. The
// caller holds off Kubo's garbage collection.
func (h *licensingHealer) heal(failed uint64, cause error) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.mod.Generation() != failed {
		return nil
	}
	if since := time.Since(h.lastHeal); !h.lastHeal.IsZero() && since < licensingHealMinInterval {
		select {
		case <-time.After(licensingHealMinInterval - since):
		case <-h.ctx.Done():
			return h.ctx.Err()
		}
	}
	started := time.Now()
	log.Errorf("licensing module: %v; replacing its instance and loading its settings and catalog again", cause)
	// The new instance has its settings before any other call reaches it;
	// its catalog then loads like any publish, so a grant waits for no more
	// than its own module.
	err := h.mod.Reinstantiate(h.ctx, func(invoke modulert.FrameInvoker) error {
		return configureLicensingRuntime(invoke, h.mod.NodeContext())
	})
	h.lastHeal = time.Now()
	if err != nil {
		return fmt.Errorf("replace the instance: %w", err)
	}
	generation := h.mod.Generation()
	configureLicensingDeliveryAdmission(h.reg)
	err = publishCatalogAssets(h.mod, h.reg, nil)
	h.loaded.Store(generation)
	if err != nil {
		log.Warnf("licensing module: instance %d serves; its catalog loaded with errors: %v", generation, err)
		return nil
	}
	log.Infof("licensing module: instance %d serves, settings and catalog loaded in %s", generation, time.Since(started).Round(time.Millisecond))
	return nil
}

// loadedGeneration is the generation of the last instance the healer put in
// place whose catalog has loaded.
func (h *licensingHealer) loadedGeneration() uint64 { return h.loaded.Load() }
