package storage

import (
	"fmt"

	"github.com/spacedatanetwork/sdn-server/internal/remotepages"
)

// RemoteTier is the store's remote tier (storage.remote, stack #3224), or nil.
func (s *FlatSQLStore) RemoteTier() *remotepages.Manager {
	if s == nil || s.f4 == nil {
		return nil
	}
	return s.f4.tier
}

// RemoteTierRefusals counts the reads the remote tier refused so far (a
// chunk held only remotely that could not be fetched in time); 0 without one.
func (s *FlatSQLStore) RemoteTierRefusals() uint64 {
	if t := s.RemoteTier(); t != nil {
		return t.RefusedReads()
	}
	return 0
}

// RemoteTierError types a read failure the remote tier caused: err when the
// tier refused nothing since before (RemoteTierRefusals), else err wrapped in
// remotepages.ErrColdReadRefused.
func (s *FlatSQLStore) RemoteTierError(err error, before uint64) error {
	if err == nil || s.RemoteTierRefusals() <= before {
		return err
	}
	return fmt.Errorf("%w: %v", remotepages.ErrColdReadRefused, err)
}
