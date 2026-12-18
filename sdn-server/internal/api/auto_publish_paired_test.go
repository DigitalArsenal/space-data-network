package api

import (
	"testing"

	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
)

func pairedStore(t *testing.T, dir string) *storage.FlatSQLStore {
	t.Helper()
	// Publication fixtures select the retained-source store format explicitly.
	t.Setenv("SDN_STORE_FORMAT", "4")
	validator, err := sds.NewValidator(nil)
	if err != nil {
		t.Fatal(err)
	}
	store, err := storage.NewFlatSQLStore(dir, validator)
	if err != nil {
		t.Fatal(err)
	}
	return store
}
