package node

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/config"
	sdnpubsub "github.com/spacedatanetwork/sdn-server/internal/pubsub"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
)

// --- D4 tunables fold-in: config.TipQueue -> newTipQueueConfig ----------

func TestNewTipQueueConfigAppliesConfiguredTunables(t *testing.T) {
	n := &Node{
		config: &config.Config{
			TipQueue: config.TipQueueConfig{
				MaxFetchBytes:        1 << 20,
				MaxConcurrentFetches: 7,
				MinFetchInterval:     123 * time.Millisecond,
			},
		},
	}
	cfg := n.newTipQueueConfig()
	if cfg.MaxFetchBytes != 1<<20 {
		t.Fatalf("MaxFetchBytes = %d, want %d", cfg.MaxFetchBytes, 1<<20)
	}
	if cfg.MaxConcurrentFetches != 7 {
		t.Fatalf("MaxConcurrentFetches = %d, want 7", cfg.MaxConcurrentFetches)
	}
	if cfg.MinFetchInterval != 123*time.Millisecond {
		t.Fatalf("MinFetchInterval = %v, want 123ms", cfg.MinFetchInterval)
	}
}

func TestNewTipQueueConfigZeroTunablesKeepPubsubDefaults(t *testing.T) {
	n := &Node{config: &config.Config{}}
	cfg := n.newTipQueueConfig()
	if cfg.MaxFetchBytes != sdnpubsub.DefaultMaxFetchBytes {
		t.Fatalf("MaxFetchBytes = %d, want built-in default %d", cfg.MaxFetchBytes, sdnpubsub.DefaultMaxFetchBytes)
	}
	if cfg.MaxConcurrentFetches != sdnpubsub.DefaultMaxConcurrentFetches {
		t.Fatalf("MaxConcurrentFetches = %d, want built-in default %d", cfg.MaxConcurrentFetches, sdnpubsub.DefaultMaxConcurrentFetches)
	}
	if cfg.MinFetchInterval != sdnpubsub.DefaultMinFetchInterval {
		t.Fatalf("MinFetchInterval = %v, want built-in default %v", cfg.MinFetchInterval, sdnpubsub.DefaultMinFetchInterval)
	}
}

// --- storage quota enforcement seam (Task D3) ----------------------------

func newQuotaWiringTestNode(t *testing.T) *Node {
	t.Helper()
	tmpDir := t.TempDir()
	validator, err := sds.NewValidator(nil)
	if err != nil {
		t.Fatalf("NewValidator failed: %v", err)
	}
	store, err := storage.NewFlatSQLStore(filepath.Join(tmpDir, "store"), validator)
	if err != nil {
		t.Fatalf("NewFlatSQLStore failed: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	n := &Node{
		store: store,
		config: &config.Config{
			Storage: config.StorageConfig{Path: filepath.Join(tmpDir, "store")},
		},
		ctx:    ctx,
		cancel: cancel,
	}
	t.Cleanup(func() {
		cancel()
		n.wg.Wait()
		if err := store.Close(); err != nil {
			t.Errorf("close quota wiring test store: %v", err)
		}
	})

	return n
}

func TestNewQuotaWiringTestNodeCleanupWaitsForWorkers(t *testing.T) {
	var workerFinished atomic.Bool

	t.Run("worker", func(t *testing.T) {
		n := newQuotaWiringTestNode(t)
		n.wg.Add(1)
		go func() {
			defer n.wg.Done()
			<-n.ctx.Done()
			time.Sleep(25 * time.Millisecond)
			workerFinished.Store(true)
		}()
	})

	if !workerFinished.Load() {
		t.Fatal("newQuotaWiringTestNode cleanup returned before its worker finished")
	}
}
