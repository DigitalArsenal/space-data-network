package storage

import (
	"errors"
	"fmt"
	"time"
)

// ErrStorageFull is a write refused because the store holds storage.max_size.
// Nothing is evicted to make room: the publisher is told, and the storage
// status shows that writes are refused until the operator raises the limit or
// frees space.
var ErrStorageFull = errors.New("storage full")

// StorageFullError names the limit and what the store holds.
type StorageFullError struct {
	Limit int64
	Used  int64
}

func (e *StorageFullError) Error() string {
	return fmt.Sprintf("storage full: the store holds %d bytes and storage.max_size is %d bytes; the write was refused and no record was removed", e.Used, e.Limit)
}

func (e *StorageFullError) Unwrap() error { return ErrStorageFull }

// applyLimits records the opened store's limit.
func (s *FlatSQLStore) applyLimits(cfg storeConfig) {
	s.quotaLimit.Store(cfg.quotaBytes)
}

// refuseWhenFull runs before every write: a store at its limit refuses it.
func (s *FlatSQLStore) refuseWhenFull() error {
	limit := s.quotaLimit.Load()
	if limit <= 0 {
		s.writesRefused.Store(false)
		return nil
	}
	used := s.usedDiskBytes()
	if used >= limit {
		s.writesRefused.Store(true)
		return &StorageFullError{Limit: limit, Used: used}
	}
	s.writesRefused.Store(false)
	return nil
}

// usedDiskBytes is DiskUsageBytes, measured at most once a second.
func (s *FlatSQLStore) usedDiskBytes() int64 {
	now := time.Now().UnixNano()
	if at := s.usedAt.Load(); at != 0 && now-at < int64(time.Second) {
		return s.usedBytes.Load()
	}
	used, err := s.DiskUsageBytes()
	if err != nil {
		return s.usedBytes.Load()
	}
	s.usedBytes.Store(used)
	s.usedAt.Store(now)
	return used
}

// WritesRefused reports whether the store refuses writes now (storage.max_size reached).
func (s *FlatSQLStore) WritesRefused() bool {
	if s == nil {
		return false
	}
	limit := s.quotaLimit.Load()
	return limit > 0 && s.usedDiskBytes() >= limit
}
