package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/CAT"
	flatbuffers "github.com/google/flatbuffers/go"

	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
)

// TestCatalogReclaimRealDaemons covers stack #3253 on one real daemon with a
// paired catalog source (index CAT.fbs naming OMM.fbs products), set up the
// way the catalog publisher has it.
//
//  1. Set 1: reclaimObjects products, one journal entry each, then the index.
//     Its generation completes and both batches publish.
//  2. Set 2: a newer product and index row for every object, the index in two
//     entries of one batch; only the second completes the generation. Set 1's
//     index entry is no longer selected, and reclamation may take set 1's
//     entries. The lane interval keeps set 2 unpublished.
//  3. A further entry of set 2's index batch names a product the node never
//     received. The reply says the records are stored and names the product,
//     the object and the batch; the batch is not split into one entry per
//     record. Three failed attempts quarantine the batch and set aside its
//     entries without a generation: the first half of the objects returns to
//     set 1's rows wherever reclamation kept them.
//  4. A discard of set 2's products is refused while set 2's index names them.
//  5. Set 3 omits object 0 (it left the producer's set). Its generation must
//     complete: no kept index row may name a product the node no longer holds.
//
// Before the fix, reclamation dropped set 1's products 64 entries a pass,
// ahead of set 1's index entry, and step 5 failed on object 0's set-1 row.
func TestCatalogReclaimRealDaemons(t *testing.T) {
	if os.Getenv("SDN_E2E_PUBLICATION") != "1" {
		t.Skip("set SDN_E2E_PUBLICATION=1 for catalog reclamation on a real daemon")
	}
	exe := publicationBinary(t)
	d := newPublicationDaemon(t, exe, "catalog-reclaim", "", "", "keep-all")
	d.pairedCatalogSource(t)
	d.start(t)

	const n = reclaimObjects
	// Set 1: one entry per product, so reclamation needs two passes for them.
	// They go one at a time: concurrent sends of one batch share entries.
	first := make([]string, n)
	frames := make([][]byte, n, n+1)
	for i := range frames {
		frames[i] = reclaimProduct(i, 1)
		first[i] = storage.ComputeCID(frames[i][4:])
		d.sendCatalog(t, "OMM.fbs", reclaimProducts, "set-1", frames[i:i+1])
	}
	if errs := d.sendCatalog(t, "CAT.fbs", reclaimIndex, "set-1:complete", reclaimRows(0, n, first)).CatalogGenerationErrors; len(errs) != 0 {
		t.Fatalf("set 1 generation: %v", errs)
	}
	d.awaitPublished(t, n+1, 3*time.Minute)

	// Set 2: every object again, products in one entry, the index in two
	// entries of one batch. Page A also names a product the node never
	// received for object x, so its generation fails; page B names x's real
	// product and completes the generation. Page A keeps no generation, so a
	// later quarantine of the batch sets it aside, and objects [0, n/2) return
	// to set 1's rows: the publisher's state in #2770.
	x := n + 100
	second := make([]string, n)
	frames = frames[:n]
	for i := range frames {
		frames[i] = reclaimProduct(i, 2)
		second[i] = storage.ComputeCID(frames[i][4:])
	}
	frames = append(frames, reclaimProduct(x, 2))
	d.sendCatalog(t, "OMM.fbs", reclaimProducts, "set-2", frames)
	lost := storage.ComputeCID(reclaimProduct(x, 9)[4:])
	pageA := append(reclaimRows(0, n/2, second), reclaimRow(x, lost))
	if errs := d.sendCatalog(t, "CAT.fbs", reclaimIndex, "set-2:complete", pageA).CatalogGenerationErrors; len(errs) != 1 || !strings.Contains(errs[0], lost) {
		t.Fatalf("set 2 page A generation errors %v, want one naming %s", errs, lost)
	}
	pageB := append(reclaimRows(n/2, n, second), reclaimRow(x, storage.ComputeCID(frames[n][4:])))
	if errs := d.sendCatalog(t, "CAT.fbs", reclaimIndex, "set-2:complete", pageB).CatalogGenerationErrors; len(errs) != 0 {
		t.Fatalf("set 2 generation: %v", errs)
	}

	// A further entry of set 2 names a product that was never sent.
	missing := storage.ComputeCID(reclaimProduct(n, 2)[4:])
	extra := reclaimRows(n, n+reclaimMissingRows, nil)
	extra[0] = reclaimRow(n, missing)
	entries := d.journalEntries(t)
	started := time.Now()
	reply := d.sendCatalog(t, "CAT.fbs", reclaimIndex, "set-2:complete", extra)
	took := time.Since(started)
	if got := d.journalEntries(t) - entries; got != 1 {
		t.Fatalf("an index batch whose generation failed became %d journal entries, want 1", got)
	}
	if len(reply.CatalogGenerationErrors) != 1 {
		t.Fatalf("reply names %d generation errors, want 1: %+v", len(reply.CatalogGenerationErrors), reply)
	}
	why := reply.CatalogGenerationErrors[0]
	for _, want := range []string{"records stored", "1 unresolved product reference", missing, "set-2:complete", fmt.Sprint(reclaimNorad(n))} {
		if !strings.Contains(why, want) {
			t.Fatalf("generation error %q does not name %q", why, want)
		}
	}
	if strings.Contains(readFileString(d.logPath), "storing each record on its own") {
		t.Fatal("the node fell back to one entry per record")
	}
	t.Logf("failed generation answered in %s: %s", took.Round(time.Millisecond), why)
	d.awaitLog(t, "catalog generation quarantined after three attempts", 3*time.Minute)

	// The products set 2's index names cannot be discarded under it.
	status, raw := d.answer(t, "POST", "/api/v1/admin/dataset-updates/batch?format=json", "application/json",
		[]byte(fmt.Sprintf(`{"schema":"OMM.fbs","providerId":"publication-e2e","sourceName":%q,"batchId":"set-2","action":"discard"}`, reclaimProducts)))
	if status != http.StatusBadRequest || !bytes.Contains(raw, []byte("set-2:complete")) || !bytes.Contains(raw, []byte("still names")) {
		t.Fatalf("discard of named products: HTTP %d %s, want 400 naming the index batch", status, raw)
	}

	// Set 3 without object 0.
	third := make([]string, n)
	frames = frames[:0]
	for i := 1; i < n; i++ {
		frame := reclaimProduct(i, 3)
		third[i] = storage.ComputeCID(frame[4:])
		frames = append(frames, frame)
	}
	d.sendCatalog(t, "OMM.fbs", reclaimProducts, "set-3", frames)
	if errs := d.sendCatalog(t, "CAT.fbs", reclaimIndex, "set-3:complete", reclaimRows(1, n, third)).CatalogGenerationErrors; len(errs) != 0 {
		t.Fatalf("set 3 generation after reclamation: %v", errs)
	}
}

const (
	reclaimProducts = "catalog-products"
	reclaimIndex    = "catalog-index"
	// Two reclamation passes (64 entries each) of single-product entries:
	// set 1's index entry falls outside the first.
	reclaimObjects     = 128
	reclaimMissingRows = 20
)

func reclaimNorad(object int) uint32 { return uint32(2000000 + object) }

// reclaimProduct is object's element set, version v (a distinct epoch).
func reclaimProduct(object, v int) []byte {
	return sds.NewOMMBuilder().WithNoradCatID(reclaimNorad(object)).WithObjectName(fmt.Sprintf("RECLAIM-%06d", object)).
		WithEpoch(fmt.Sprintf("2026-01-%02dT00:00:00Z", v)).WithEpochTimestamp(float64(1767225600 + 86400*(v-1))).WithMeanMotion(15.5).Build()
}

// reclaimRows are index rows for objects [from, to), each naming products[i]
// (no product when products is nil).
func reclaimRows(from, to int, products []string) [][]byte {
	rows := make([][]byte, 0, to-from)
	for i := from; i < to; i++ {
		if products == nil {
			rows = append(rows, reclaimRow(i))
		} else {
			rows = append(rows, reclaimRow(i, products[i]))
		}
	}
	return rows
}

func reclaimRow(object int, products ...string) []byte {
	b := flatbuffers.NewBuilder(512)
	refs := make([]flatbuffers.UOffsetT, len(products))
	for i, cid := range products {
		id := b.CreateString(cid)
		CAT.CATProductStart(b)
		CAT.CATProductAddRECORD_CID(b, id)
		refs[i] = CAT.CATProductEnd(b)
	}
	CAT.CATStartPRODUCTSVector(b, len(refs))
	for i := len(refs) - 1; i >= 0; i-- {
		b.PrependUOffsetT(refs[i])
	}
	list := b.EndVector(len(refs))
	name := b.CreateString(fmt.Sprintf("RECLAIM-%06d", object))
	objectID := b.CreateString(fmt.Sprintf("2026-%06dA", object))
	CAT.CATStart(b)
	CAT.CATAddOBJECT_NAME(b, name)
	CAT.CATAddOBJECT_ID(b, objectID)
	CAT.CATAddNORAD_CAT_ID(b, reclaimNorad(object))
	CAT.CATAddPRODUCTS(b, list)
	b.FinishSizePrefixedWithFileIdentifier(CAT.CATEnd(b), []byte("$CAT"))
	return append([]byte(nil), b.FinishedBytes()...)
}

// pairedCatalogSource configures the catalog publisher's paired source: both
// lanes retained, batches published at most once a day after the first.
func (d *publicationDaemon) pairedCatalogSource(t *testing.T) {
	t.Helper()
	raw, err := os.ReadFile(d.cfg)
	if err != nil {
		t.Fatal(err)
	}
	const publishing = "publishing:\n  enabled: true\n"
	if strings.Count(string(raw), publishing) != 1 {
		t.Fatalf("%s has no single %q block", d.cfg, publishing)
	}
	rule := func(schema, source, extra string) string {
		return "    - schema: " + schema + "\n      provider_id: publication-e2e\n      source_name: " + source + "\n" + extra
	}
	// Retained publication requires keep_series 0, as on the publisher.
	lanes := "  retention:\n    keep_series: 0\n  auto_publish:\n" +
		// A product batch published before its index's generation is refused
		// and retried hours later: settle past the longest gap between sends
		// (the publisher settles 10 s).
		rule("OMM.fbs", reclaimProducts, "      retain_for_publication: true\n      min_interval: 24h\n      settle: 15s\n") +
		rule("CAT.fbs", reclaimIndex, "      retain_for_publication: true\n      min_interval: 24h\n      settle: 15s\n") +
		rule("CAT.fbs", reclaimIndex, "      publish_scope: source\n      paired_publication: true\n      catalog_product_source: "+reclaimProducts+"\n      min_interval: 24h\n")
	if err := os.WriteFile(d.cfg, []byte(strings.Replace(string(raw), publishing, publishing+lanes, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	requireIsolatedConfig(t, d.cfg)
}

type catalogSendReply struct {
	Results []struct {
		CID   string `json:"cid"`
		Error string `json:"error"`
	} `json:"results"`
	CatalogGenerationErrors []string `json:"catalog_generation_errors"`
}

// sendCatalog stores size-prefixed records in one batch request and requires
// every record stored under the CID computed from its bytes.
func (d *publicationDaemon) sendCatalog(t *testing.T, schema, source, batch string, frames [][]byte) catalogSendReply {
	t.Helper()
	var body bytes.Buffer
	for _, frame := range frames {
		body.Write(frame)
	}
	query := url.Values{"provider_id": {"publication-e2e"}, "source_name": {source}, "batch_id": {batch}}
	raw := d.request(t, "POST", "/api/v1/data/publish/batch/"+schema+"?"+query.Encode(), publicationStreamType, body.Bytes(), http.StatusCreated)
	var reply catalogSendReply
	if err := json.Unmarshal(raw, &reply); err != nil {
		t.Fatal(err)
	}
	if len(reply.Results) != len(frames) {
		t.Fatalf("%s %s: %d results for %d records", schema, batch, len(reply.Results), len(frames))
	}
	for i, r := range reply.Results {
		if want := storage.ComputeCID(frames[i][4:]); r.Error != "" || r.CID != want {
			t.Fatalf("%s %s record %d: cid %s error %q, want %s stored", schema, batch, i, r.CID, r.Error, want)
		}
	}
	return reply
}

func (d *publicationDaemon) journalDir(t *testing.T) string {
	t.Helper()
	var dir string
	_ = filepath.WalkDir(d.store, func(path string, e os.DirEntry, err error) error {
		if err == nil && e.IsDir() && e.Name() == "publication-journal" {
			dir = path
			return filepath.SkipAll
		}
		return nil
	})
	if dir == "" {
		t.Fatalf("no publication journal under %s", d.store)
	}
	return dir
}

func (d *publicationDaemon) journalEntries(t *testing.T) int {
	t.Helper()
	names, err := filepath.Glob(filepath.Join(d.journalDir(t), strings.Repeat("[0-9]", 20)))
	if err != nil {
		t.Fatal(err)
	}
	return len(names)
}

// awaitPublished waits until want journal entries carry their published marker.
func (d *publicationDaemon) awaitPublished(t *testing.T, want int, budget time.Duration) {
	t.Helper()
	deadline := time.Now().Add(budget)
	for {
		marks, err := filepath.Glob(filepath.Join(d.journalDir(t), strings.Repeat("[0-9]", 20), "published"))
		if err != nil {
			t.Fatal(err)
		}
		if len(marks) >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d journal entries published after %s; log: %s", len(marks), want, budget, tailString(readFileString(d.logPath), 30))
		}
		time.Sleep(time.Second)
	}
}

func (d *publicationDaemon) awaitLog(t *testing.T, line string, budget time.Duration) {
	t.Helper()
	deadline := time.Now().Add(budget)
	for !strings.Contains(readFileString(d.logPath), line) {
		if time.Now().After(deadline) {
			t.Fatalf("log has no %q after %s: %s", line, budget, tailString(readFileString(d.logPath), 30))
		}
		time.Sleep(time.Second)
	}
}
