package remotepages

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/flatsqlrt"
)

// Report is what one store-tier action found or did.
type Report struct {
	Action     string
	Files      int
	Chunks     int   // evicted (cutover), fetched (rollback), checked (verify)
	Bytes      int64 // their bytes
	Mismatches int   // verify: chunks or objects that do not match
	Orphans    int   // verify: objects no manifest names
	Lag        uint64
	Evicted    int64 // bytes held only remotely afterwards
	Registry   bool  // the evicted-paths record remains
	Detail     string
}

// Seed replicates every routed file through its synced end and waits until
// the lag is zero (or ctx ends).
func (m *Manager) Seed(ctx context.Context) (Report, error) {
	r := Report{Action: "seed"}
	for {
		m.Flush()
		h := m.Health()
		r.Files, r.Lag, r.Evicted = h.Files, h.Lag, h.Evicted
		if h.Writer != "held" {
			return r, fmt.Errorf("this node does not hold the writer lease (%s %s%s)", h.Writer, h.RefusedBy, h.Fenced)
		}
		if h.Lag == 0 {
			r.Registry = m.registryPresent()
			return r, nil
		}
		select {
		case <-ctx.Done():
			return r, fmt.Errorf("lag still %d bytes: %w", h.Lag, ctx.Err())
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// Cutover seeds, then evicts every replicated chunk the tier may evict now
// (the margin below each file's synced end, chunks written within the write
// hold, pinned chunks and chunks read at boot stay local).
func (m *Manager) Cutover(ctx context.Context) (Report, error) {
	r, err := m.Seed(ctx)
	r.Action = "cutover"
	if err != nil {
		return r, err
	}
	before := m.evictedBytes()
	m.noEvict.Store(false)
	m.evictDown.Store(true)
	m.Flush()
	m.evictDown.Store(false)
	h := m.Health()
	r.Evicted = h.Evicted
	r.Bytes = h.Evicted - before
	r.Chunks = int(r.Bytes / int64(m.cfg.ChunkBytes))
	r.Registry = m.registryPresent()
	return r, nil
}

// Rollback fetches every evicted chunk back and stops eviction for the rest
// of this run; once none is left it removes the evicted-paths record, so the
// node may then start without storage.remote.
func (m *Manager) Rollback(ctx context.Context) (Report, error) {
	r := Report{Action: "rollback"}
	m.noEvict.Store(true)
	a := m.use()
	if a == nil {
		return r, errors.New("no store is attached")
	}
	defer a.wg.Done()
	remaining := 0
	for id := uint32(0); id < a.st.TierCount(); id++ {
		if ctx.Err() != nil {
			return r, ctx.Err()
		}
		state, _, _ := a.st.TierChunks(id)
		had := false
		for c, s := range state {
			if s != flatsqlrt.TierEvicted && s != flatsqlrt.TierFetching {
				continue
			}
			had = true
			if err := a.st.TierFault(id, uint32(c), m.cfg.FetchWait); err != nil {
				remaining++
				continue
			}
			r.Chunks++
			r.Bytes += int64(m.cfg.ChunkBytes)
		}
		if had {
			r.Files++
		}
	}
	m.reportEvicted(a)
	r.Evicted = m.evictedBytes()
	if remaining > 0 || r.Evicted > 0 {
		r.Registry = true
		return r, fmt.Errorf("%d chunk(s) could not be fetched; run rollback again", remaining)
	}
	if err := ClearRegistry(m.cfg.StateDir); err != nil {
		r.Registry = true
		return r, err
	}
	m.mu.Lock()
	m.registered = map[string]bool{}
	m.mu.Unlock()
	r.Detail = "every chunk is local; storage.remote may be removed"
	return r, nil
}

// Verify checks every routed file's committed manifest against the object
// store (each named object present, of its size) and against the local file
// (each local chunk and the tail hash as the manifest says), and counts the
// objects no manifest names.
func (m *Manager) Verify(ctx context.Context) (Report, error) {
	r := Report{Action: "verify"}
	a := m.use()
	if a == nil {
		return r, errors.New("no store is attached")
	}
	defer a.wg.Done()
	objs, err := m.client.List(ctx, m.layout.FilesPrefix())
	if err != nil {
		return r, err
	}
	sizes := map[string]int64{}
	for _, o := range objs {
		sizes[o.Key] = o.Size
	}
	named := map[string]bool{}
	var bad []string
	for id := uint32(0); id < a.st.TierCount(); id++ {
		info, err := a.st.TierInfo(id, false)
		if err != nil || info.Unlinked {
			continue
		}
		data, _, err := m.client.Get(ctx, m.layout.ManifestKey(info.Rel), 0, -1)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return r, err
		}
		named[m.layout.ManifestKey(info.Rel)] = true
		man, err := DecodeManifest(data)
		if err != nil {
			r.Mismatches++
			bad = append(bad, info.Rel+": manifest unreadable")
			continue
		}
		r.Files++
		state, _, _ := a.st.TierChunks(id)
		base := m.layout.FileBase(info.Rel)
		for i, sum := range man.Chunks {
			key := base + ChunkName(uint64(i), sum)
			named[key] = true
			r.Chunks++
			r.Bytes += int64(man.Chunk)
			if sizes[key] != int64(man.Chunk) {
				r.Mismatches++
				bad = append(bad, key+": missing or short")
				continue
			}
			if i < len(state) && state[i] != flatsqlrt.TierResident {
				continue
			}
			b, err := m.readLocal(a.st, info.Rel, uint64(i)*man.Chunk, man.Chunk)
			if err != nil || sha256.Sum256(b) != sum {
				r.Mismatches++
				bad = append(bad, fmt.Sprintf("%s: local chunk %d differs", info.Rel, i))
			}
		}
		if man.TailLen > 0 {
			key := base + TailName(man.TailSHA, man.TailLen)
			named[key] = true
			if sizes[key] != int64(man.TailLen) {
				r.Mismatches++
				bad = append(bad, key+": missing or short")
			} else if b, err := m.readLocal(a.st, info.Rel, man.Full(), man.TailLen); err != nil || sha256.Sum256(b) != man.TailSHA {
				r.Mismatches++
				bad = append(bad, info.Rel+": local tail differs")
			}
		}
	}
	for _, o := range objs {
		if !named[o.Key] {
			r.Orphans++
		}
	}
	r.Lag = m.Health().Lag
	r.Evicted = m.evictedBytes()
	r.Registry = m.registryPresent()
	if len(bad) > 0 {
		if len(bad) > 5 {
			bad = append(bad[:5], fmt.Sprintf("and %d more", len(bad)-5))
		}
		r.Detail = strings.Join(bad, "; ")
	}
	return r, nil
}

func (m *Manager) evictedBytes() int64 {
	if a := m.use(); a != nil {
		defer a.wg.Done()
		return m.liveEvictedBytes(a.st)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.evictedLast
}

func (m *Manager) registryPresent() bool {
	_, err := os.Stat(filepath.Join(m.cfg.StateDir, registryName))
	return err == nil
}
