package main

// Stack #2986: POST /api/v1/admin/store/supersede must recognize a keep_batch
// composed exclusively of re-sent records (never 404 keep_batch does not exist)
// and its dry-run counts (TagsDeleted, RecordsDeleted, RetiredBatches) must
// match real SupersedeSourceBatches exactly.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"testing"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/OCM"
	flatbuffers "github.com/google/flatbuffers/go"
)

func ocmFixtureFrame(index int) []byte {
	b := flatbuffers.NewBuilder(256)
	orig := b.CreateString("supersede-e2e")
	OCM.HeaderStart(b)
	OCM.HeaderAddORIGINATOR(b, orig)
	header := OCM.HeaderEnd(b)

	name := b.CreateString(fmt.Sprintf("SUP-OBJ-%d", index))
	OCM.MetadataStart(b)
	OCM.MetadataAddOBJECT_NAME(b, name)
	meta := OCM.MetadataEnd(b)

	OCM.OCMStart(b)
	OCM.OCMAddHEADER(b, header)
	OCM.OCMAddMETADATA(b, meta)
	OCM.FinishSizePrefixedOCMBuffer(b, OCM.OCMEnd(b))
	return append([]byte(nil), b.FinishedBytes()...)
}

func TestStoreSupersedeResentKeepBatchRealDaemon(t *testing.T) {
	const (
		schema   = "OCM.fbs"
		provider = "publication-e2e"
	)
	d := newPublicationDaemon(t, publicationBinary(t), "supersede-resent", "", "", "keep-all")
	d.start(t)

	ingestBatch := func(source, batch string, frames ...[]byte) []string {
		t.Helper()
		var body []byte
		for _, f := range frames {
			body = append(body, f...)
		}
		query := url.Values{"provider_id": {provider}, "source_name": {source}, "batch_id": {batch}}
		raw := d.request(t, "POST", "/api/v1/data/publish/batch/"+schema+"?"+query.Encode(), publicationStreamType, body, http.StatusCreated)
		var resp struct {
			Results []struct {
				CID   string `json:"cid"`
				Error string `json:"error"`
			} `json:"results"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			t.Fatalf("decode publish batch response: %v", err)
		}
		if len(resp.Results) != len(frames) {
			t.Fatalf("ingest %s/%s returned %d results, want %d", source, batch, len(resp.Results), len(frames))
		}
		cids := make([]string, len(resp.Results))
		for i, r := range resp.Results {
			if r.Error != "" || r.CID == "" {
				t.Fatalf("ingest %s/%s[%d] failed: %+v", source, batch, i, r)
			}
			cids[i] = r.CID
		}
		return cids
	}

	type supersedeResp struct {
		SchemaName     string   `json:"SchemaName"`
		ProviderID     string   `json:"ProviderID"`
		SourceName     string   `json:"SourceName"`
		KeepBatch      string   `json:"KeepBatch"`
		TagsDeleted    int64    `json:"TagsDeleted"`
		RecordsDeleted int64    `json:"RecordsDeleted"`
		FilesDeleted   int      `json:"FilesDeleted"`
		DryRun         bool     `json:"dry_run"`
		RetiredBatches []string `json:"retired_batches"`
	}
	callSupersede := func(source, keep string, dryRun bool, wantStatus int) supersedeResp {
		t.Helper()
		body, _ := json.Marshal(map[string]string{
			"schema":      schema,
			"provider_id": provider,
			"source_name": source,
			"keep_batch":  keep,
		})
		path := "/api/v1/admin/store/supersede"
		if dryRun {
			path += "?dry_run=true"
		}
		raw := d.request(t, "POST", path, "application/json", body, wantStatus)
		var out supersedeResp
		if wantStatus == http.StatusOK {
			if err := json.Unmarshal(raw, &out); err != nil {
				t.Fatalf("decode supersede response: %v (%s)", err, string(raw))
			}
		}
		return out
	}

	r1, r2, r3, r4 := ocmFixtureFrame(1), ocmFixtureFrame(2), ocmFixtureFrame(3), ocmFixtureFrame(4)

	// Case 1 (#2986 step 1): post 3 records under batch-a, then re-send the exact
	// same 3 records under batch-b. Keeping batch-b must succeed (never 404),
	// report TagsDeleted=3, RecordsDeleted=0 in both dry run and apply, and keep
	// all 3 records readable.
	const lane1 = "resent-only-keep"
	cids1 := ingestBatch(lane1, "batch-a", r1, r2, r3)
	cids1Again := ingestBatch(lane1, "batch-b", r1, r2, r3)
	if !reflect.DeepEqual(cids1, cids1Again) {
		t.Fatalf("re-sent CIDs differed: %v vs %v", cids1, cids1Again)
	}
	dry1 := callSupersede(lane1, "batch-b", true, http.StatusOK)
	want1 := supersedeResp{
		SchemaName:     schema,
		ProviderID:     provider,
		SourceName:     lane1,
		KeepBatch:      "batch-b",
		TagsDeleted:    3,
		RecordsDeleted: 0,
		DryRun:         true,
		RetiredBatches: []string{"batch-a"},
	}
	if !reflect.DeepEqual(dry1, want1) {
		t.Fatalf("step 1 dry_run = %+v, want %+v", dry1, want1)
	}
	apply1 := callSupersede(lane1, "batch-b", false, http.StatusOK)
	want1.DryRun = false
	if !reflect.DeepEqual(apply1, want1) {
		t.Fatalf("step 1 apply = %+v, want %+v", apply1, want1)
	}
	for _, cid := range cids1 {
		d.request(t, "GET", "/api/v1/data/records/"+schema+"/"+cid, "", nil, http.StatusOK)
	}

	// Case 2 (#2986 step 2): post 3 records under batch-a, re-send all 3 under
	// batch-b, then post 2 of them plus 1 new record under batch-c. Dry run and
	// apply must BOTH report TagsDeleted=6, RecordsDeleted=1, RetiredBatches=[batch-a, batch-b].
	const lane2 = "resent-plus-new-keep"
	cidsA := ingestBatch(lane2, "batch-a", r1, r2, r3)
	_ = ingestBatch(lane2, "batch-b", r1, r2, r3)
	cidsC := ingestBatch(lane2, "batch-c", r1, r2, r4)

	dry2 := callSupersede(lane2, "batch-c", true, http.StatusOK)
	want2 := supersedeResp{
		SchemaName:     schema,
		ProviderID:     provider,
		SourceName:     lane2,
		KeepBatch:      "batch-c",
		TagsDeleted:    6,
		RecordsDeleted: 1,
		DryRun:         true,
		RetiredBatches: []string{"batch-a", "batch-b"},
	}
	if !reflect.DeepEqual(dry2, want2) {
		t.Fatalf("step 2 dry_run = %+v, want %+v", dry2, want2)
	}
	apply2 := callSupersede(lane2, "batch-c", false, http.StatusOK)
	want2.DryRun = false
	if !reflect.DeepEqual(apply2, want2) {
		t.Fatalf("step 2 apply = %+v, want %+v", apply2, want2)
	}
	for _, cid := range cidsC {
		d.request(t, "GET", "/api/v1/data/records/"+schema+"/"+cid, "", nil, http.StatusOK)
	}
	// Note r3 (cidsA[2]) still exists in lane1, so verify lane2 scan holds only cidsC (3 records).
	if got := d.scan(t, schema, lane2); len(got) != 3 {
		t.Fatalf("lane2 scan holds %d records after supersede, want 3 (%v)", len(got), got)
	}
	if got := d.scan(t, schema, lane2); got[cidsA[2]] != 0 {
		t.Fatalf("retired record %s still present in %s", cidsA[2], lane2)
	}

	// Case 3: a genuinely absent keep_batch still returns 404.
	_ = callSupersede(lane2, "batch-does-not-exist", true, http.StatusNotFound)
	_ = callSupersede(lane2, "batch-does-not-exist", false, http.StatusNotFound)
}
