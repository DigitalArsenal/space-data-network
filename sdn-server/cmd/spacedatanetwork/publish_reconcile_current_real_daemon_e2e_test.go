package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"testing"

	"github.com/spacedatanetwork/sdn-server/internal/sds"
)

// TestPublishBatchReconcileCurrentRealDaemon verifies stack #3268 end-to-end
// against a real isolated daemon:
//   - republishing a lane without reconcile=current accumulates old + new
//     records in a fullCatalog snapshot (reproducing #3268);
//   - republishing with reconcile=current evicts older-batch records while
//     retaining byte-identical records re-tagged under the new batch, so a
//     fullCatalog snapshot holds only the current batch;
//   - invalid modes, missing lane attribution, empty bodies, and partially
//     invalid batches fail closed without storing partial data or wiping the
//     existing snapshot.
func TestPublishBatchReconcileCurrentRealDaemon(t *testing.T) {
	exe := publicationBinary(t)
	d := newPublicationDaemon(t, exe, "publish-reconcile-current", "", "", "keep-all")
	d.start(t)

	const (
		schema   = "OMM.fbs"
		provider = "publication-e2e"
		source   = "reconcile-snapshot"
	)

	makeOMM := func(norad uint32, label string) []byte {
		return sds.NewOMMBuilder().
			WithNoradCatID(norad).
			WithObjectName(label).
			WithEpoch("2026-01-01T00:00:00Z").
			WithEpochTimestamp(1767225600).
			WithMeanMotion(15.5).
			Build()
	}
	packFrames := func(frames [][]byte) ([]byte, map[string]int) {
		var buf bytes.Buffer
		want := make(map[string]int, len(frames))
		for _, frame := range frames {
			buf.Write(frame)
			sum := sha256.Sum256(frame)
			want[hex.EncodeToString(sum[:])]++
		}
		return buf.Bytes(), want
	}
	publishSnapshot := func() publicationResult {
		body, _ := json.Marshal(map[string]any{
			"schema":      schema,
			"providerId":  provider,
			"sourceName":  source,
			"chunkSize":   50000,
			"fullCatalog": true,
		})
		raw := d.request(t, "POST", "/api/v1/admin/dataset-updates/publish", "application/json", body, http.StatusAccepted)
		var res publicationResult
		if err := json.Unmarshal(raw, &res); err != nil {
			t.Fatal(err)
		}
		if res.ManifestCID == "" {
			t.Fatal("snapshot publication returned empty manifestCid")
		}
		return res
	}
	postBatch := func(query url.Values, body []byte, wantStatus int) []byte {
		return d.request(t, "POST", "/api/v1/data/publish/batch/"+schema+"?"+query.Encode(), publicationStreamType, body, wantStatus)
	}

	// Shared byte-identical records carried across batches (mirrors the 6
	// byte-identical $SPC records reported in #3268).
	shared := [][]byte{
		makeOMM(900001, "SHARED-A"),
		makeOMM(900002, "SHARED-B"),
	}

	// 1. Initial batch b1 (10 records) -> fullCatalog snapshot has 10 records.
	b1Frames := append([][]byte{}, shared...)
	for i := 0; i < 8; i++ {
		b1Frames = append(b1Frames, makeOMM(uint32(900100+i), fmt.Sprintf("B1-%02d", i)))
	}
	b1Body, b1Set := packFrames(b1Frames)
	postBatch(url.Values{
		"provider_id": {provider},
		"source_name": {source},
		"batch_id":    {"b1"},
	}, b1Body, http.StatusCreated)

	if got := d.scan(t, schema, source); !reflect.DeepEqual(got, b1Set) {
		t.Fatalf("after b1: scan holds %d distinct records, want %d", len(got), len(b1Set))
	}
	snap1 := publishSnapshot()
	if snap1.RecordCount != 10 {
		t.Fatalf("b1 snapshot RecordCount=%d, want 10", snap1.RecordCount)
	}

	// 2. Republish b2 (2 identical + 8 changed) WITHOUT reconcile=current ->
	//    fullCatalog snapshot accumulates old + new = 18 records (repro #3268).
	b2Frames := append([][]byte{}, shared...)
	for i := 0; i < 8; i++ {
		b2Frames = append(b2Frames, makeOMM(uint32(900100+i), fmt.Sprintf("B2-%02d", i)))
	}
	b2Body, _ := packFrames(b2Frames)
	postBatch(url.Values{
		"provider_id": {provider},
		"source_name": {source},
		"batch_id":    {"b2"},
	}, b2Body, http.StatusCreated)

	snap2 := publishSnapshot()
	if snap2.RecordCount != 18 {
		t.Fatalf("unreconciled b2 snapshot RecordCount=%d, want 18 (10 old + 8 new)", snap2.RecordCount)
	}

	// 3. Republish b3 (2 identical + 8 changed) WITH reconcile=current ->
	//    evicts b1 & b2 while retaining the 2 byte-identical records under b3,
	//    so fullCatalog snapshot has exactly 10 records matching b3.
	b3Frames := append([][]byte{}, shared...)
	for i := 0; i < 8; i++ {
		b3Frames = append(b3Frames, makeOMM(uint32(900100+i), fmt.Sprintf("B3-%02d", i)))
	}
	b3Body, b3Set := packFrames(b3Frames)
	rawB3 := postBatch(url.Values{
		"provider_id": {provider},
		"source_name": {source},
		"batch_id":    {"b3"},
		"reconcile":   {"current"},
	}, b3Body, http.StatusCreated)
	var b3Resp struct {
		Count                int    `json:"count"`
		Reconcile            string `json:"reconcile"`
		ReconciledOldBatches int64  `json:"reconciled_old_batches"`
	}
	if err := json.Unmarshal(rawB3, &b3Resp); err != nil {
		t.Fatal(err)
	}
	if b3Resp.Count != 10 || b3Resp.Reconcile != "current" || b3Resp.ReconciledOldBatches < 18 {
		t.Fatalf("b3 reconcile response = %+v, want count=10 reconcile=current reconciled_old_batches>=18", b3Resp)
	}
	if got := d.scan(t, schema, source); !reflect.DeepEqual(got, b3Set) {
		t.Fatalf("after b3 reconcile=current: scan holds %d distinct records, want exact 10 records of b3", len(got))
	}
	snap3 := publishSnapshot()
	if snap3.RecordCount != 10 {
		t.Fatalf("reconciled b3 snapshot RecordCount=%d, want 10", snap3.RecordCount)
	}

	// 4. Fail-closed checks: bad parameters, empty body, and partially invalid
	//    batch must reject without modifying b3.
	postBatch(url.Values{
		"provider_id": {provider},
		"source_name": {source},
		"batch_id":    {"b4"},
		"reconcile":   {"bogus"},
	}, b3Body, http.StatusBadRequest)

	postBatch(url.Values{
		"provider_id": {provider},
		"source_name": {source},
		"reconcile":   {"current"},
	}, b3Body, http.StatusBadRequest)

	postBatch(url.Values{
		"provider_id": {provider},
		"batch_id":    {"b4"},
		"reconcile":   {"current"},
	}, b3Body, http.StatusBadRequest)

	postBatch(url.Values{
		"provider_id": {provider},
		"source_name": {source},
		"batch_id":    {"b4"},
		"reconcile":   {"current"},
	}, nil, http.StatusBadRequest)

	// Partially invalid stream: 1 valid record + 1 garbage frame.
	var partialInvalid bytes.Buffer
	partialInvalid.Write(makeOMM(900999, "SHOULD-NOT-LAND"))
	badPayload := []byte("not-a-valid-omm-flatbuffer-record")
	var badLen [4]byte
	binary.LittleEndian.PutUint32(badLen[:], uint32(len(badPayload)))
	partialInvalid.Write(badLen[:])
	partialInvalid.Write(badPayload)
	postBatch(url.Values{
		"provider_id": {provider},
		"source_name": {source},
		"batch_id":    {"b4"},
		"reconcile":   {"current"},
	}, partialInvalid.Bytes(), http.StatusUnprocessableEntity)

	if got := d.scan(t, schema, source); !reflect.DeepEqual(got, b3Set) {
		t.Fatalf("after fail-closed checks: scan drifted to %d records, want b3 untouched (10 records)", len(got))
	}

	// 5. Completely disjoint replacement batch b5 (6 records) -> snapshot has 6.
	b5Frames := make([][]byte, 0, 6)
	for i := 0; i < 6; i++ {
		b5Frames = append(b5Frames, makeOMM(uint32(900500+i), fmt.Sprintf("B5-%02d", i)))
	}
	b5Body, b5Set := packFrames(b5Frames)
	rawB5 := postBatch(url.Values{
		"provider_id": {provider},
		"source_name": {source},
		"batch_id":    {"b5"},
		"reconcile":   {"current"},
	}, b5Body, http.StatusCreated)
	var b5Resp struct {
		ReconciledOldBatches int64 `json:"reconciled_old_batches"`
	}
	if err := json.Unmarshal(rawB5, &b5Resp); err != nil {
		t.Fatal(err)
	}
	if b5Resp.ReconciledOldBatches != 10 {
		t.Fatalf("b5 reconciled_old_batches=%d, want 10", b5Resp.ReconciledOldBatches)
	}
	if got := d.scan(t, schema, source); !reflect.DeepEqual(got, b5Set) {
		t.Fatalf("after b5 reconcile=current: scan holds %d distinct records, want exact 6 records of b5", len(got))
	}
	snap5 := publishSnapshot()
	if snap5.RecordCount != 6 {
		t.Fatalf("reconciled b5 snapshot RecordCount=%d, want 6", snap5.RecordCount)
	}
}
