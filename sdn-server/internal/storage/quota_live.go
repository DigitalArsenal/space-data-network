package storage

import "fmt"

// SetQuotaBytes changes storage.max_size while the store runs (owner
// 2026-10-07: the dashboard's storage editor sets the limit). From then on a
// write past it is refused (ErrStorageFull); nothing is evicted.
func (s *FlatSQLStore) SetQuotaBytes(bytes int64) error {
	if s == nil {
		return nil
	}
	if bytes < 0 {
		return fmt.Errorf("storage quota must not be negative")
	}
	s.quotaLimit.Store(bytes)
	s.usedAt.Store(0)
	return nil
}
