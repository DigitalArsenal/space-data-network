package caps

// Loop C.8a: storage.ingest_with_source — the provenance/batch-capable flow
// ingest cap op. Real FlatSQLStore, real record streams; asserts capability
// policy, SourceTags attribution, replay idempotence (reconcile), current-
// batch reconcile, disk guardrail, and raw/provenance archiving.

import (
	"encoding/binary"
	"fmt"
	"testing"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/sds"
)

func buildIngestTestOMM(t *testing.T, norad uint32, epochUnix int64) []byte {
	t.Helper()
	epoch := time.Unix(epochUnix, 0).UTC().Format("2006-01-02T15:04:05Z")
	data := sds.NewOMMBuilder().
		WithNoradCatID(norad).
		WithObjectName(fmt.Sprintf("ING-SAT-%d", norad)).
		WithObjectID(fmt.Sprintf("2026-%03dA", norad%1000)).
		WithEpoch(epoch).
		WithEpochTimestamp(float64(epochUnix)).
		WithMeanMotion(14.9).
		WithEccentricity(0.0002).
		WithInclination(97.4).
		Build()
	return data[4:]
}

// sizePrefixedStream packs unprefixed records into the [u32le len][bytes]...
// wire shape the parser nodes emit.
func sizePrefixedStream(records [][]byte) []byte {
	var out []byte
	var hdr [4]byte
	for _, rec := range records {
		binary.LittleEndian.PutUint32(hdr[:], uint32(len(rec)))
		out = append(out, hdr[:]...)
		out = append(out, rec...)
	}
	return out
}
