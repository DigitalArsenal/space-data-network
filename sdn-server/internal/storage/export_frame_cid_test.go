package storage

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/CAT"
	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/OCM"
	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"
)

// TestExportPublicationQueryIndexFrameCID: the QUERY_INDEX of an exported
// publication window names each record by the raw CIDv1 of its exact shard
// frame [offset, offset+4+length), the CID SDS $CAT RECORD_CID names (#1708).
func TestExportPublicationQueryIndexFrameCID(t *testing.T) {
	t.Setenv("SDN_STORE_FORMAT", "4")
	s := reclamationStore(t, t.TempDir())
	defer s.Close()

	rawCID := func(b []byte) string {
		sum, err := mh.Sum(b, mh.SHA2_256, -1)
		if err != nil {
			t.Fatal(err)
		}
		return cid.NewCidV1(cid.Raw, sum).String()
	}
	const count = 5
	var products, indexes [][]byte
	catRecordCIDs := map[string]bool{}
	for i := 0; i < count; i++ {
		b := flatbuffers.NewBuilder(256)
		name := b.CreateString(fmt.Sprintf("frame-cid-%d", i))
		OCM.MetadataStart(b)
		OCM.MetadataAddNORAD_CAT_ID(b, uint32(910000+i))
		OCM.MetadataAddOBJECT_NAME(b, name)
		meta := OCM.MetadataEnd(b)
		OCM.OCMStart(b)
		OCM.OCMAddMETADATA(b, meta)
		b.FinishWithFileIdentifier(OCM.OCMEnd(b), []byte("$OCM"))
		product := append([]byte(nil), b.FinishedBytes()...)
		products = append(products, product)

		frame := binary.LittleEndian.AppendUint32(nil, uint32(len(product)))
		frame = append(frame, product...)
		recordCID := rawCID(frame)
		catRecordCIDs[recordCID] = true

		b = flatbuffers.NewBuilder(256)
		id := b.CreateString(recordCID)
		CAT.CATProductStart(b)
		CAT.CATProductAddRECORD_CID(b, id)
		ref := CAT.CATProductEnd(b)
		CAT.CATStartPRODUCTSVector(b, 1)
		b.PrependUOffsetT(ref)
		refs := b.EndVector(1)
		CAT.CATStart(b)
		CAT.CATAddNORAD_CAT_ID(b, uint32(910000+i))
		CAT.CATAddPRODUCTS(b, refs)
		b.FinishWithFileIdentifier(CAT.CATEnd(b), []byte("$CAT"))
		indexes = append(indexes, b.FinishedBytes())
	}
	for _, x := range []struct {
		schema, source, batch string
		rows                  [][]byte
	}{{"OCM.fbs", "products", "day-00", products}, {"CAT.fbs", "index", "day-00:complete", indexes}} {
		if _, err := s.StoreBatchWithSourceTags(x.schema, x.rows, "synthetic", nil, SourceTags{ProviderID: "synthetic", SourceName: x.source, BatchID: x.batch}); err != nil {
			t.Fatal(err)
		}
	}

	p, err := s.SelectPublication("OCM.fbs", "synthetic", "products", "day-00")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	exp, err := s.ExportDatasetWindow(t.TempDir(), IndexedRecordQuery{SchemaName: "OCM.fbs", ProviderID: "synthetic", SourceName: "products", BatchID: "day-00", Selection: p})
	if err != nil {
		t.Fatal(err)
	}
	shard, err := os.ReadFile(exp.ShardPath)
	if err != nil {
		t.Fatal(err)
	}
	indexJSON, err := os.ReadFile(exp.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	var index struct {
		Records []struct {
			CID      string `json:"cid"`
			FrameCID string `json:"frameCid"`
			Offset   int64  `json:"offset"`
			Length   int64  `json:"length"`
		} `json:"records"`
	}
	if err := json.Unmarshal(indexJSON, &index); err != nil {
		t.Fatal(err)
	}
	if len(index.Records) != count {
		t.Fatalf("QUERY_INDEX has %d records, want %d", len(index.Records), count)
	}
	matched := 0
	for _, r := range index.Records {
		frame := shard[r.Offset : r.Offset+4+r.Length]
		if got := rawCID(frame); r.FrameCID != got {
			t.Fatalf("frameCid %q, shard frame [%d:%d] hashes to %q", r.FrameCID, r.Offset, r.Offset+4+r.Length, got)
		}
		if r.CID != rawCID(frame[4:]) || r.CID == r.FrameCID {
			t.Fatalf("cid %q must stay the unprefixed record CID, distinct from frameCid %q", r.CID, r.FrameCID)
		}
		if catRecordCIDs[r.FrameCID] {
			matched++
		}
	}
	if matched != count {
		t.Fatalf("%d of %d frameCids match $CAT RECORD_CID", matched, count)
	}
}
