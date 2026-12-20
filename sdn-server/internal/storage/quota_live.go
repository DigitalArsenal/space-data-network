package storage

import (
	"fmt"

	"github.com/spacedatanetwork/sdn-server/internal/storage/format4"
)

// SetQuotaBytes changes the store's disk quota while it runs (owner
// 2026-10-07: the dashboard's storage editor sets the limit). A format-4
// store hands it to its engine, which applies it to writes from then on; the
// node's periodic quota pass reads the node's limit on its own.
func (s *FlatSQLStore) SetQuotaBytes(bytes int64) error {
	if s == nil {
		return nil
	}
	if bytes < 0 {
		return fmt.Errorf("storage quota must not be negative")
	}
	if s.f4 != nil {
		if s.f4.tier != nil {
			s.f4.quotaBase.Store(bytes)
			return s.f4.applyQuota()
		}
		return s.f4.api().SetQuota(bytes)
	}
	return nil
}

// QuotaEvictedRecords returns the number of records evicted by storage quota
// enforcement since the store opened. On store format 5 this reads
// flatsql_stats index 43 (kStQuotaRecords, FlatSQL 3.12.19+), covering both
// the engine's own once-a-second pass after flatsql_set_quota and explicit
// QUOTA_GC calls alike.
func (s *FlatSQLStore) QuotaEvictedRecords() (int64, error) {
	if s == nil {
		return 0, nil
	}
	if err := s.closedErr(); err != nil {
		return 0, err
	}
	if s.f4 != nil {
		st, err := s.f4.api().Stats()
		if err != nil {
			return 0, err
		}
		if len(st) <= format4.StatQuotaRecords {
			return 0, fmt.Errorf("format 5: engine stats has %d entries, want > %d (kStQuotaRecords)", len(st), format4.StatQuotaRecords)
		}
		return int64(st[format4.StatQuotaRecords]), nil
	}
	return s.quotaEvictedRecords.Load(), nil
}
