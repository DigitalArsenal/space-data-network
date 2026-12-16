// Command srg is the Go leg of scripts/sds-resource-queue.e2e.mjs.
// Rebuild each test resource through generated accessors so a missing
// prediction, a lost field or a changed default is visible to the JS reader.
package main

import (
	"context"
	"io"
	"os"

	srg "github.com/DigitalArsenal/spacedatastandards.org/lib/go/SRG"
	fb "github.com/google/flatbuffers/go"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
)

func resource(b *fb.Builder, r *srg.SRGResource) fb.UOffsetT {
	source := b.CreateByteString(r.SOURCE_ID())
	id := b.CreateByteString(r.RESOURCE_ID())
	url := b.CreateByteString(r.URL())
	format := b.CreateByteString(r.FORMAT())
	t := r.COVERAGE(nil).TEMPORAL(nil)
	start := b.CreateByteString(t.START_EPOCH())
	end := b.CreateByteString(t.END_EPOCH())
	srg.TemporalCoverageStart(b)
	srg.TemporalCoverageAddSTART_EPOCH(b, start)
	srg.TemporalCoverageAddEND_EPOCH(b, end)
	span := srg.TemporalCoverageEnd(b)
	srg.DataCoverageStart(b)
	srg.DataCoverageAddTEMPORAL(b, span)
	coverage := srg.DataCoverageEnd(b)

	var prediction fb.UOffsetT
	if h := r.CPF2_PREDICTION(nil); h != nil {
		agency := b.CreateByteString(h.AGENCY())
		target := b.CreateByteString(h.ILRS_ID())
		srg.SRGCPF2PredictionStart(b)
		srg.SRGCPF2PredictionAddAGENCY(b, agency)
		srg.SRGCPF2PredictionAddILRS_ID(b, target)
		srg.SRGCPF2PredictionAddEPHEMERIS_SEQUENCE(b, h.EPHEMERIS_SEQUENCE())
		srg.SRGCPF2PredictionAddDAILY_SEQUENCE(b, h.DAILY_SEQUENCE())
		prediction = srg.SRGCPF2PredictionEnd(b)
	}
	srg.SRGResourceStart(b)
	srg.SRGResourceAddSOURCE_ID(b, source)
	srg.SRGResourceAddRESOURCE_ID(b, id)
	srg.SRGResourceAddURL(b, url)
	srg.SRGResourceAddFORMAT(b, format)
	srg.SRGResourceAddBYTE_LENGTH(b, r.BYTE_LENGTH())
	srg.SRGResourceAddCOVERAGE(b, coverage)
	if prediction != 0 {
		srg.SRGResourceAddCPF2_PREDICTION(b, prediction)
	}
	return srg.SRGResourceEnd(b)
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}

func main() {
	input, err := io.ReadAll(os.Stdin)
	must(err)
	validator, err := sds.NewValidator(nil)
	must(err)
	must(validator.Validate(context.Background(), "SRG.fbs", input))
	queue := srg.GetSizePrefixedRootAsSRG(input, 0)
	b := fb.NewBuilder(len(input))
	rows := make([]fb.UOffsetT, queue.RESOURCESLength())
	for i := range rows {
		var row srg.SRGResource
		if !queue.RESOURCES(&row, i) {
			panic("missing SRG resource")
		}
		rows[i] = resource(b, &row)
	}
	srg.SRGStartRESOURCESVector(b, len(rows))
	for i := len(rows) - 1; i >= 0; i-- {
		b.PrependUOffsetT(rows[i])
	}
	vector := b.EndVector(len(rows))
	srg.SRGStart(b)
	srg.SRGAddRESOURCES(b, vector)
	b.FinishSizePrefixedWithFileIdentifier(srg.SRGEnd(b), []byte("$SRG"))
	out := b.FinishedBytes()
	must(validator.Validate(context.Background(), "SRG.fbs", out))
	_, err = os.Stdout.Write(out)
	must(err)
}
