package remotepages

import (
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/flatsqlrt"
)

func newHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 2 * time.Minute,
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			MaxIdleConnsPerHost:   16,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: time.Minute,
		},
	}
}

// Health is the tier's state as the node reports it.
type Health struct {
	Writer       string // held | refused | fenced | acquiring | detached
	Epoch        uint64
	RefusedBy    string
	Fenced       string
	LeaseError   string
	Files        int
	Synced       uint64 // bytes the node has synced in routed files
	Replicated   uint64 // bytes the remote store holds a committed copy of
	Lag          uint64 // Synced - Replicated, over files
	LagSeconds   float64
	OverLag      bool  // Lag past max_unreplicated_bytes
	Resident     int64 // bytes the routed files take on the local disk
	Evicted      int64 // bytes held only in the remote store
	CacheBytes   int64
	LargestFile  int64 // the local room a compaction of it needs
	FreeDisk     int64
	Tier         flatsqlrt.TierStats
	Puts         int64
	PutBytes     int64
	Gets         int64
	GetBytes     int64
	Failures     int64
	LastError    string
	LastErrorAge time.Duration
}

// RefusedReads is the number of reads refused so far (cold chunk, no fetch).
func (m *Manager) RefusedReads() uint64 {
	m.mu.Lock()
	a := m.att
	m.mu.Unlock()
	if a == nil {
		return 0
	}
	return a.st.TierStats().Refused
}

// Health snapshots the tier.
func (m *Manager) Health() Health {
	var h Health
	a := m.use()
	if a != nil {
		defer a.wg.Done()
	}
	m.mu.Lock()
	switch {
	case m.fenced != "":
		h.Writer = "fenced"
	case m.leaseHeld:
		h.Writer = "held"
	case m.refusedBy != "":
		h.Writer = "refused"
	default:
		h.Writer = "acquiring"
	}
	if a == nil {
		h.Writer = "detached"
	}
	h.Epoch, h.RefusedBy, h.Fenced, h.LeaseError = m.leaseEpoch, m.refusedBy, m.fenced, m.leaseErr
	h.LastError = m.lastErr
	if !m.lastErrAt.IsZero() {
		h.LastErrorAge = time.Since(m.lastErrAt)
	}
	h.Evicted = m.evictedLast
	files := make([]*fileState, 0, len(m.files))
	for _, f := range m.files {
		files = append(files, f)
	}
	m.mu.Unlock()
	if a != nil {
		h.Evicted = m.liveEvictedBytes(a.st)
	}
	h.CacheBytes = m.cfg.CacheBytes
	var oldest time.Time
	for _, f := range files {
		f.mu.Lock()
		if f.pendingDelete {
			f.mu.Unlock()
			continue
		}
		h.Files++
		h.Synced += f.synced
		rep := f.replicated()
		h.Replicated += rep
		if f.synced > rep {
			h.Lag += f.synced - rep
		}
		if !f.lagSince.IsZero() && (oldest.IsZero() || f.lagSince.Before(oldest)) {
			oldest = f.lagSince
		}
		rel := f.rel
		f.mu.Unlock()
		if a != nil {
			p := filepath.Join(a.st.Root(), filepath.FromSlash(rel))
			h.Resident += allocated(p)
			if fi, err := os.Stat(p); err == nil && fi.Size() > h.LargestFile {
				h.LargestFile = fi.Size()
			}
		}
	}
	if !oldest.IsZero() {
		h.LagSeconds = math.Round(time.Since(oldest).Seconds()*10) / 10
	}
	h.OverLag = int64(h.Lag) > m.cfg.MaxUnreplicatedBytes
	if a != nil {
		h.Tier = a.st.TierStats()
		h.FreeDisk = freeBytes(a.st.Root())
	}
	h.Puts, h.PutBytes = m.client.Stats.Puts.Load(), m.client.Stats.PutBytes.Load()
	h.Gets, h.GetBytes = m.client.Stats.Gets.Load(), m.client.Stats.GetBytes.Load()
	h.Failures = m.client.Stats.Failures.Load()
	return h
}
