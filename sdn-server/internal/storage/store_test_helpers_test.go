package storage

import (
	"testing"

	"github.com/spacedatanetwork/sdn-server/internal/sds"
)

func bootTestValidator(t *testing.T) *sds.Validator {
	t.Helper()
	v, err := sds.NewValidator(nil)
	if err != nil {
		t.Fatalf("NewValidator: %v", err)
	}
	return v
}

// reopenDeferred reopens a store the way the daemon does: the engine hot
// window is not rebuilt at open.
func reopenDeferred(t *testing.T, basePath string) *FlatSQLStore {
	t.Helper()
	t.Setenv(checkpointIntervalEnv, "0")
	store, err := NewFlatSQLStore(basePath, bootTestValidator(t), WithDeferredBootRebuilds())
	if err != nil {
		t.Fatalf("NewFlatSQLStore(%s, deferred): %v", basePath, err)
	}
	return store
}
