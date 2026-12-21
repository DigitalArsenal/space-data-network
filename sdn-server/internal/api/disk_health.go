package api

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/ops"
)

const (
	// DefaultDiskWarnFreePercent raises an operational warning alert on
	// /api/v1/health and /api/v1/status/alerts once free disk drops below 15%
	// (stack #3252).
	DefaultDiskWarnFreePercent = 15.0

	// DefaultPublishMinFreeDiskBytes refuses new publishes once free disk
	// drops below 5 GiB (matching ingest's built-in disk floor) so a full
	// disk cannot take catalog read lanes down (stack #3252).
	DefaultPublishMinFreeDiskBytes uint64 = 5 << 30

	kuboSizeCacheTTL     = 5 * time.Second
	kuboSizeProbeTimeout = time.Second
)

// ErrPublishLowDisk is wrapped when a new publish or dataset publication is
// refused because free disk is below the configured floor.
var ErrPublishLowDisk = errors.New("insufficient free disk space for publish")

// PublishRefusedLowDisk reports whether err is a low-disk publish refusal.
func PublishRefusedLowDisk(err error) bool {
	return errors.Is(err, ErrPublishLowDisk)
}

// ResolvePublishMinFreeDiskBytes resolves the publish free-disk floor in
// bytes: publishing.min_free_disk_bytes, else ingest.min_free_disk_gb, else
// DefaultPublishMinFreeDiskBytes (5 GiB).
func ResolvePublishMinFreeDiskBytes(publishingMinBytes int64, ingestMinGB float64) uint64 {
	if publishingMinBytes > 0 {
		return uint64(publishingMinBytes)
	}
	if ingestMinGB > 0 {
		return uint64(ingestMinGB * 1024 * 1024 * 1024)
	}
	return DefaultPublishMinFreeDiskBytes
}

// HealthStorage is the numeric disk and Kubo repository summary carried on
// /health and /api/v1/health (stack #3252). It carries numbers only — never
// filesystem paths or peer identities — so it remains safe on the anonymous
// liveness route.
type HealthStorage struct {
	FreeDiskBytes           uint64  `json:"free_disk_bytes"`
	TotalDiskBytes          uint64  `json:"total_disk_bytes"`
	FreeDiskPercent         float64 `json:"free_disk_percent"`
	WarnFreeDiskPercent     float64 `json:"warn_free_disk_percent"`
	PublishMinFreeDiskBytes uint64  `json:"publish_min_free_disk_bytes"`
	PublishBlocked          bool    `json:"publish_blocked"`
	KuboRepoBytes           *uint64 `json:"kubo_repo_bytes,omitempty"`
}

// DiskHealthConfig configures DiskHealthGuard.
type DiskHealthConfig struct {
	// Paths are the storage and Kubo paths whose filesystems are checked.
	Paths []string
	// MinFreeDiskBytes is the publish admission floor in bytes.
	// 0 defaults to DefaultPublishMinFreeDiskBytes.
	MinFreeDiskBytes uint64
	// WarnFreePercent is the free-space warning threshold in percent.
	// 0 defaults to DefaultDiskWarnFreePercent (15%).
	WarnFreePercent float64
	// Alerts receives KindDiskLow warning/error transitions (nil tolerated).
	Alerts *ops.Registry
	// KuboRepoSize returns the embedded Kubo repository size in bytes
	// (second return false when Kubo is not running). Optional.
	KuboRepoSize func(context.Context) (uint64, bool, error)
}

// DiskHealthGuard measures free disk and Kubo repository size for health,
// maintains the KindDiskLow operational alert, and refuses new publishes
// (never reads) when free disk drops below the configured floor (stack #3252).
type DiskHealthGuard struct {
	paths        []string
	floorBytes   uint64
	warnPercent  float64
	alerts       *ops.Registry
	kuboRepoSize func(context.Context) (uint64, bool, error)

	kuboMu        sync.Mutex
	kuboHasSample bool
	kuboBytes     uint64
	kuboAt        time.Time
	kuboSampling  bool
}

// NewDiskHealthGuard constructs a DiskHealthGuard. Returns nil when no paths
// and no Kubo probe are provided.
func NewDiskHealthGuard(cfg DiskHealthConfig) *DiskHealthGuard {
	seen := make(map[string]struct{}, len(cfg.Paths))
	paths := make([]string, 0, len(cfg.Paths))
	for _, raw := range cfg.Paths {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		cleaned := filepath.Clean(p)
		if _, dup := seen[cleaned]; dup {
			continue
		}
		seen[cleaned] = struct{}{}
		paths = append(paths, cleaned)
	}
	if len(paths) == 0 && cfg.KuboRepoSize == nil {
		return nil
	}
	floor := cfg.MinFreeDiskBytes
	if floor == 0 {
		floor = DefaultPublishMinFreeDiskBytes
	}
	warn := cfg.WarnFreePercent
	if warn <= 0 {
		warn = DefaultDiskWarnFreePercent
	}
	return &DiskHealthGuard{
		paths:        paths,
		floorBytes:   floor,
		warnPercent:  warn,
		alerts:       cfg.Alerts,
		kuboRepoSize: cfg.KuboRepoSize,
	}
}

type diskMeasurement struct {
	freeBytes  uint64
	totalBytes uint64
	freePct    float64
}

func (g *DiskHealthGuard) measureDisk() (diskMeasurement, bool, error) {
	if g == nil || len(g.paths) == 0 {
		return diskMeasurement{}, false, nil
	}
	var chosen diskMeasurement
	haveChosen := false
	var firstErr error
	for _, p := range g.paths {
		target := nearestExistingDiskPath(p)
		free, total, err := diskSpaceStat(target)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		pct := 0.0
		if total > 0 {
			pct = float64(free) * 100.0 / float64(total)
		}
		m := diskMeasurement{freeBytes: free, totalBytes: total, freePct: pct}
		if !haveChosen {
			chosen = m
			haveChosen = true
			continue
		}
		// Surface the tightest volume: any volume below the publish floor
		// wins by lowest free bytes; otherwise lowest free percentage wins.
		chosenBlocked := chosen.freeBytes < g.floorBytes
		mBlocked := m.freeBytes < g.floorBytes
		switch {
		case mBlocked && !chosenBlocked:
			chosen = m
		case mBlocked && chosenBlocked && m.freeBytes < chosen.freeBytes:
			chosen = m
		case !mBlocked && !chosenBlocked && (m.freePct < chosen.freePct || (m.freePct == chosen.freePct && m.freeBytes < chosen.freeBytes)):
			chosen = m
		}
	}
	if !haveChosen {
		return diskMeasurement{}, false, firstErr
	}
	return chosen, true, nil
}

func (g *DiskHealthGuard) updateAlert(m diskMeasurement) bool {
	blocked := g.floorBytes > 0 && m.freeBytes < g.floorBytes
	if g.alerts == nil {
		return blocked
	}
	switch {
	case blocked:
		g.alerts.Raise(ops.KindDiskLow, "", ops.SeverityError, fmt.Sprintf(
			"free disk %d bytes (%.1f%% of %d bytes) is below publish floor %d bytes; new publishes refused",
			m.freeBytes, m.freePct, m.totalBytes, g.floorBytes))
	case m.totalBytes > 0 && m.freePct < g.warnPercent:
		g.alerts.Raise(ops.KindDiskLow, "", ops.SeverityWarning, fmt.Sprintf(
			"free disk %d bytes (%.1f%% of %d bytes) is below %.0f%% warning threshold",
			m.freeBytes, m.freePct, m.totalBytes, g.warnPercent))
	default:
		g.alerts.Clear(ops.KindDiskLow, "")
	}
	return blocked
}

func (g *DiskHealthGuard) sampleKuboRepoBytes(ctx context.Context) (uint64, bool) {
	if g == nil || g.kuboRepoSize == nil {
		return 0, false
	}
	now := time.Now()
	g.kuboMu.Lock()
	if g.kuboHasSample && now.Sub(g.kuboAt) < kuboSizeCacheTTL {
		size := g.kuboBytes
		g.kuboMu.Unlock()
		return size, true
	}
	if g.kuboSampling {
		size, ok := g.kuboBytes, g.kuboHasSample
		g.kuboMu.Unlock()
		return size, ok
	}
	g.kuboSampling = true
	g.kuboMu.Unlock()

	defer func() {
		g.kuboMu.Lock()
		g.kuboSampling = false
		g.kuboMu.Unlock()
	}()

	probeCtx, cancel := context.WithTimeout(ctx, kuboSizeProbeTimeout)
	defer cancel()
	size, ok, err := g.kuboRepoSize(probeCtx)

	g.kuboMu.Lock()
	defer g.kuboMu.Unlock()
	if err == nil && ok {
		g.kuboBytes = size
		g.kuboHasSample = true
		g.kuboAt = time.Now()
		return size, true
	}
	if g.kuboHasSample {
		return g.kuboBytes, true
	}
	return 0, false
}

// Evaluate measures free disk (always live) and Kubo repository size (briefly
// cached and timeout-bounded), refreshes the KindDiskLow alert, and returns
// the health payload.
func (g *DiskHealthGuard) Evaluate(ctx context.Context) *HealthStorage {
	if g == nil {
		return nil
	}
	out := &HealthStorage{
		WarnFreeDiskPercent:     g.warnPercent,
		PublishMinFreeDiskBytes: g.floorBytes,
	}
	if m, ok, err := g.measureDisk(); err == nil && ok {
		out.FreeDiskBytes = m.freeBytes
		out.TotalDiskBytes = m.totalBytes
		out.FreeDiskPercent = math.Round(m.freePct*100) / 100
		out.PublishBlocked = g.updateAlert(m)
	}
	if size, ok := g.sampleKuboRepoBytes(ctx); ok {
		v := size
		out.KuboRepoBytes = &v
	}
	return out
}

// RequirePublishSpace enforces the publish free-disk floor before admitting a
// new write or dataset publication. Reads never call this method.
func (g *DiskHealthGuard) RequirePublishSpace(action string) error {
	if g == nil {
		return nil
	}
	m, ok, err := g.measureDisk()
	if err != nil {
		return fmt.Errorf("%w: %s could not verify free disk space: %v", ErrPublishLowDisk, action, err)
	}
	if !ok {
		return nil
	}
	if g.updateAlert(m) {
		return fmt.Errorf("%w: %s refused because free disk %d bytes (%.1f%% of %d bytes) is below the %d-byte floor",
			ErrPublishLowDisk, action, m.freeBytes, m.freePct, m.totalBytes, g.floorBytes)
	}
	return nil
}

func nearestExistingDiskPath(path string) string {
	cur := filepath.Clean(path)
	for {
		if _, err := os.Stat(cur); err == nil {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return cur
		}
		cur = parent
	}
}
