package api

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/SPW"
	flatbuffers "github.com/google/flatbuffers/go"

	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
)

const (
	connectorsTestProducer = "16Uiu2HAmGjaPxkWFSXBbmhs9K5x1Zo6euJw95VjS6Jj2bcPpYr2U"
	connectorsTestGPURL    = "https://celestrak.org/NORAD/elements/gp.php?SPECIAL=full-catalog&FORMAT=csv"
	connectorsTestSPWURL   = "https://celestrak.org/SpaceData/SW-All.csv"
)

func newConnectorsTestStore(t *testing.T) *storage.FlatSQLStore {
	t.Helper()
	tmpDir, err := os.MkdirTemp("", "sdn-connectors-test-*")
	if err != nil {
		t.Fatalf("temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })
	validator, err := sds.NewValidator(nil)
	if err != nil {
		t.Fatalf("validator: %v", err)
	}
	store, err := storage.NewFlatSQLStore(filepath.Join(tmpDir, "db"), validator)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	for i, norad := range []uint32{25544, 40909} {
		payload := sds.NewOMMBuilder().
			WithNoradCatID(norad).
			WithObjectName("OBJECT-" + string(rune('A'+i))).
			WithEpoch("2026-09-03T12:00:00Z").
			Build()
		if _, err := store.StoreWithSourceTags("OMM.fbs", payload, "source:celestrak", nil, storage.SourceTags{
			ProviderID:     "space-data-network-02",
			SourceName:     "celestrak-gp",
			SourceURL:      connectorsTestGPURL,
			BatchID:        "gp-batch-1",
			ProducerPeerID: connectorsTestProducer,
		}); err != nil {
			t.Fatalf("store OMM %d: %v", norad, err)
		}
	}
	b := flatbuffers.NewBuilder(256)
	date := b.CreateString("2026-09-03")
	SPW.SPWStart(b)
	SPW.SPWAddDATE(b, date)
	SPW.SPWAddBSRN(b, 2600)
	SPW.FinishSizePrefixedSPWBuffer(b, SPW.SPWEnd(b))
	if _, err := store.StoreWithSourceTags("SPW.fbs", b.FinishedBytes(), "source:celestrak", nil, storage.SourceTags{
		ProviderID:     "space-data-network-02",
		SourceName:     "celestrak-space-weather",
		SourceURL:      connectorsTestSPWURL,
		BatchID:        "spw-batch-1",
		ProducerPeerID: connectorsTestProducer,
	}); err != nil {
		t.Fatalf("store SPW: %v", err)
	}
	return store
}
