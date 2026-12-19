package storage

// The daemon's record API on store format 2 answers what format 1 answers
// (T6 #7 through the storage API, the parity check A1 requires before any
// legacy path is deleted). The same write sequence runs through the
// storage API into a format-1 store and into a fresh format-2 store; every
// read the node serves from is then compared.

import (
	"fmt"
	"time"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/CAT"
	flatbuffers "github.com/google/flatbuffers/go"

	"github.com/spacedatanetwork/sdn-server/internal/sds"
)

func f2TestOMM(norad uint32, epoch time.Time, name string) []byte {
	data := sds.NewOMMBuilder().
		WithNoradCatID(norad).
		WithObjectName(name).
		WithObjectID(fmt.Sprintf("2026-%03dA", norad%1000)).
		WithEpoch(epoch.UTC().Format("2006-01-02T15:04:05.000000")).
		WithEpochTimestamp(float64(epoch.Unix())).
		WithMeanMotion(15.5).
		Build()
	return data[4:]
}

func f2TestCAT(norad uint32, name, objectType, status string) []byte {
	b := flatbuffers.NewBuilder(256)
	nm := b.CreateString(name)
	id := b.CreateString(fmt.Sprintf("1990-%05dA", norad))
	CAT.CATStart(b)
	CAT.CATAddOBJECT_NAME(b, nm)
	CAT.CATAddOBJECT_ID(b, id)
	CAT.CATAddNORAD_CAT_ID(b, norad)
	if objectType != "" {
		CAT.CATAddOBJECT_TYPE(b, CAT.EnumValuesspaceObjectClass[objectType])
	}
	if status != "" {
		CAT.CATAddOPS_STATUS_CODE(b, CAT.EnumValuesoperationalState[status])
	}
	root := CAT.CATEnd(b)
	b.FinishWithFileIdentifier(root, []byte("$CAT"))
	return append([]byte(nil), b.FinishedBytes()...)
}

// f2Script is the write sequence both stores receive.
type f2Script struct {
	omm, cat   [][]byte
	deleted    string
	reconciled SourceBatchReconcileResult
}

// newF2Script builds the records once (a builder may stamp the time, so
// both stores must receive the same bytes).
func newF2Script() f2Script {
	var sc f2Script
	base := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 240; i++ {
		sc.omm = append(sc.omm, f2TestOMM(uint32(20000+i), base.Add(time.Duration(i)*7*time.Minute), fmt.Sprintf("OBJ-%d", i)))
	}
	for i := 0; i < 30; i++ {
		kind, status := "PAYLOAD", "OPERATIONAL"
		switch i % 5 {
		case 1:
			kind = "DEBRIS"
		case 2:
			status = "DECAYED"
		case 3:
			kind, status = "ROCKET_BODY", ""
		}
		sc.cat = append(sc.cat, f2TestCAT(uint32(100+i), fmt.Sprintf("SAT %d", i), kind, status))
	}
	for i := 0; i < 8; i++ {
		sc.cat = append(sc.cat, f2TestCAT(uint32(100+i), fmt.Sprintf("SAT %d (renamed)", i), "PAYLOAD", "OPERATIONAL"))
	}
	return sc
}

// cidSeq is the record sequence of a result: a legacy page repeats a record
// once per tag row and once per producer table holding it; a format-2 page
// carries each record once (A16). The first occurrence keeps its position.
func cidSeq(recs []*Record) []string {
	out := make([]string, 0, len(recs))
	seen := map[string]bool{}
	for _, r := range recs {
		if seen[r.CID] {
			continue
		}
		seen[r.CID] = true
		out = append(out, r.CID)
	}
	return out
}
