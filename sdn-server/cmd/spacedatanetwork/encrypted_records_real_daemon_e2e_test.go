package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/QRP"
	flatbuffers "github.com/google/flatbuffers/go"

	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/syncwire"
)

// Encrypted records between two real nodes (stack #829): the writer chooses
// per record who can read it. The record is stored, published, followed and
// queried like any other; only a reader's own node sees what it says, and no
// file on either node holds it.
func TestEncryptedRecordsRealDaemons(t *testing.T) {
	if os.Getenv("SDN_E2E_PUBLICATION") != "1" {
		t.Skip("set SDN_E2E_PUBLICATION=1 for encrypted records between real daemons")
	}
	exe := publicationBinary(t)
	a := newPublicationDaemon(t, exe, "writer", "", "", "keep-all")
	a.start(t)
	b := newPublicationDaemon(t, exe, "reader", a.address, a.id, "keep-all")
	b.start(t)

	const lane = "mixed"
	record := func(id uint32, name string) []byte {
		return sds.NewOMMBuilder().WithNoradCatID(id).WithObjectName(name).WithEpoch("2026-01-01T00:00:00Z").
			WithEpochTimestamp(1767225600).WithMeanMotion(15.5).Build()
	}
	clear, forB, own := record(1000001, "SYNTHETIC-IN-THE-CLEAR"), record(1000002, "SYNTHETIC-FOR-THE-READER"), record(1000003, "SYNTHETIC-FOR-THE-WRITER")
	a.ingest(t, "OMM.fbs", lane, "first", clear, 1)
	// The writer takes a reader's key from the EPM the reader's node answered
	// with when the two connected.
	var forReader string
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Second) {
		status, raw := a.publishFor(t, lane, b.id, forB)
		if status == http.StatusCreated {
			forReader = encryptedCID(t, raw)
			break
		}
		if time.Now().After(deadline) || !strings.Contains(string(raw), "holds no EPM") {
			t.Fatalf("publish for a reader: HTTP %d %.512s", status, raw)
		}
	}
	status, raw := a.publishFor(t, lane, "", own)
	if status != http.StatusCreated {
		t.Fatalf("publish for the writer alone: HTTP %d %.512s", status, raw)
	}
	forWriter := encryptedCID(t, raw)

	b.follow(t, a, "OMM_SEALED", lane, "")
	a.publish(t, "OMM_SEALED.fbs", lane, "first")
	want := a.scan(t, "OMM_SEALED.fbs", lane)
	if len(want) != 2 {
		t.Fatalf("the writer holds %d encrypted records, want 2", len(want))
	}
	b.awaitRecords(t, "OMM_SEALED.fbs", lane, want, 3*time.Minute)

	const all = `SELECT _cid, OBJECT_NAME, NORAD_CAT_ID FROM OMM_SEALED ORDER BY _cid`
	rows := func(names ...[2]string) map[string]string {
		out := map[string]string{}
		for _, n := range names {
			out[n[0]] = n[1]
		}
		return out
	}
	check := func(when string) {
		t.Helper()
		if got, want := a.names(t, all), rows([2]string{forReader, "SYNTHETIC-FOR-THE-READER 1000002"}, [2]string{forWriter, "SYNTHETIC-FOR-THE-WRITER 1000003"}); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: the writer reads %v, want %v", when, got, want)
		}
		if got, want := b.names(t, all), rows([2]string{forReader, "SYNTHETIC-FOR-THE-READER 1000002"}, [2]string{forWriter, "NULL NULL"}); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: the reader reads %v, want %v", when, got, want)
		}
		filter := `SELECT _cid, OBJECT_NAME, NORAD_CAT_ID FROM OMM_SEALED WHERE NORAD_CAT_ID > 1000000 AND OBJECT_NAME LIKE 'SYNTHETIC-FOR%'`
		if got := b.names(t, filter); len(got) != 1 || got[forReader] == "" {
			t.Fatalf("%s: the reader's filter finds %v, want its one record", when, got)
		}
	}
	check("after delivery")
	if got := a.names(t, `SELECT _cid, OBJECT_NAME, NORAD_CAT_ID FROM OMM`); len(got) != 1 {
		t.Fatalf("OMM holds %d records, want only the one in the clear", len(got))
	}

	// What anyone can fetch says nothing, and a changed copy is refused.
	stored := b.request(t, "GET", "/api/v1/data/records/OMM_SEALED.fbs/"+forReader, "", nil, http.StatusOK)
	if bytes.Contains(stored, []byte("SYNTHETIC")) {
		t.Fatal("the record as served shows its contents")
	}
	stored = sds.BareRecord(stored)
	for part, at := range map[string]int{"the contents": 60, "the signature": len(stored) - 200, "the end": len(stored) - 17} {
		changed := bytes.Clone(stored)
		changed[at] ^= 1
		for _, d := range []*publicationDaemon{a, b} {
			if status, raw := d.answer(t, "POST", "/api/v1/data/publish/OMM_SEALED.fbs", publicationStreamType, changed); status != http.StatusBadRequest {
				t.Fatalf("a record changed in %s was answered HTTP %d %.512s", part, status, raw)
			}
		}
	}

	b.stop(t)
	b.start(t)
	check("after a restart")
	a.stop(t)
	b.stop(t)
	for _, d := range []*publicationDaemon{a, b} {
		for _, secret := range []string{"SYNTHETIC-FOR-THE-READER", "SYNTHETIC-FOR-THE-WRITER"} {
			if hits := publicationPlaintextFiles(t, d.root, []byte(secret)); len(hits) > 0 {
				t.Fatalf("%s is in the clear in %v", secret, hits)
			}
		}
	}
	if hits := publicationPlaintextFiles(t, a.store, []byte("SYNTHETIC-IN-THE-CLEAR")); len(hits) == 0 {
		t.Fatal("the search does not find the record in the clear either")
	}
}

// publishFor publishes one OMM encrypted for readers (peer IDs) and the
// node itself.
func (d *publicationDaemon) publishFor(t *testing.T, source, readers string, record []byte) (int, []byte) {
	t.Helper()
	query := url.Values{"provider_id": {"publication-e2e"}, "source_name": {source}, "batch_id": {"first"}, "readers": {readers}}
	return d.answer(t, "POST", "/api/v1/data/publish/OMM.fbs?"+query.Encode(), publicationStreamType, record)
}

func encryptedCID(t *testing.T, raw []byte) string {
	t.Helper()
	var answer struct{ CID, Schema string }
	if err := json.Unmarshal(raw, &answer); err != nil || answer.CID == "" || answer.Schema != "OMM_SEALED.fbs" {
		t.Fatalf("publish answered %.512s (%v), want an OMM_SEALED record", raw, err)
	}
	return answer.CID
}

// names runs an admin query of a CID, a name and a number per row.
func (d *publicationDaemon) names(t *testing.T, sql string) map[string]string {
	t.Helper()
	status, raw := d.query(t, sql)
	if status != http.StatusOK {
		t.Fatalf("%s: HTTP %d %.512q", sql, status, raw)
	}
	return namesIn(t, raw)
}

func (d *publicationDaemon) query(t *testing.T, sql string) (int, []byte) {
	t.Helper()
	b := flatbuffers.NewBuilder(256)
	text := b.CreateString(sql)
	QRP.QRPStart(b)
	QRP.QRPAddKIND(b, QRP.EnumValuesqrpKind["Request"])
	QRP.QRPAddSQL(b, text)
	QRP.FinishSizePrefixedQRPBuffer(b, QRP.QRPEnd(b))
	return d.answer(t, "POST", "/api/v1/query", publicationStreamType, b.FinishedBytes())
}

func namesIn(t *testing.T, raw []byte) map[string]string {
	t.Helper()
	frames, err := syncwire.SplitFrames(raw)
	if err != nil || len(frames) != 1 {
		t.Fatalf("SQL answer: %d frames, %v", len(frames), err)
	}
	page, err := syncwire.ParseQRP(frames[0])
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	var row QRP.QRPRow
	var v QRP.QRPValue
	for i := 0; i < page.ROWSLength(); i++ {
		if !page.ROWS(&row, i) || row.CELLSLength() != 3 {
			t.Fatalf("row %d is unreadable", i)
		}
		cells := make([]string, 3)
		for c := range cells {
			row.CELLS(&v, c)
			switch QRP.EnumNamesqrpValueKind[v.KIND()] {
			case "Null":
				cells[c] = "NULL"
			case "Text":
				cells[c] = string(v.TEXT_VALUE())
			default:
				cells[c] = fmt.Sprint(v.INT_VALUE())
			}
		}
		out[cells[0]] = cells[1] + " " + cells[2]
	}
	return out
}
