package main

// Stack #2024: the supersede route read every record of the lane into the
// daemon to collect the lane's batch names, and host-02 (MemoryMax 6.25 GiB)
// was OOM-killed on a lane of 263 KB cloud records. Through a real daemon: a
// lane past one 5,000-record preview page is cut to one batch, the daemon's
// resident memory does not follow the lane's payload, and the answer and what
// the lane holds afterwards are exact.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"os"
	"reflect"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/WXF"
	flatbuffers "github.com/google/flatbuffers/go"
)

const (
	supersedeBatches = 60
	supersedePerPull = 90 // records a batch: 5,400 in all, past storePreviewPage
	// supersedeSamples float32 values make a record of about 263 KB, a world
	// cloud band's size.
	supersedeSamples = 65_700
	// supersedeMaxGrowth bounds what the two supersede calls may add to the
	// daemon's resident memory. The lane holds 1.42 GB; reading it added 5.7 GB.
	supersedeMaxGrowth = 400 << 20
)

// cloudRecord is a $WXF record of a cloud band's size. Its samples are random,
// so the system's memory compression cannot hide a copy of it.
func cloudRecord(rng *rand.Rand, batch, index int) []byte {
	b := flatbuffers.NewBuilder(supersedeSamples*4 + 512)
	WXF.WXFStartVALUESVector(b, supersedeSamples)
	for range supersedeSamples {
		b.PrependFloat32(rng.Float32())
	}
	values := b.EndVector(supersedeSamples)
	id := b.CreateString(fmt.Sprintf("cloud-%03d-%03d", batch, index))
	model := b.CreateString("supersede-e2e")
	WXF.WXFGridStart(b)
	WXF.WXFGridAddNLAT(b, 1)
	WXF.WXFGridAddNLON(b, supersedeSamples)
	grid := WXF.WXFGridEnd(b)
	WXF.WXFStart(b)
	WXF.WXFAddGRID(b, grid)
	WXF.WXFAddFIELD_ID(b, id)
	WXF.WXFAddMODEL_ID(b, model)
	WXF.WXFAddVALID_TIME_MS(b, uint64(1767225600000+batch*600000))
	WXF.WXFAddTILE_INDEX(b, uint32(index))
	WXF.WXFAddTILE_COUNT(b, supersedePerPull)
	WXF.WXFAddVALUES(b, values)
	WXF.FinishSizePrefixedWXFBuffer(b, WXF.WXFEnd(b))
	return b.FinishedBytes()
}

// residentBytes is the daemon's resident memory.
func (d *publicationDaemon) residentBytes(t *testing.T) int64 {
	t.Helper()
	kib, err := strconv.ParseInt(processField(d.cmd.Process.Pid, "rss"), 10, 64)
	if err != nil {
		t.Fatalf("daemon resident memory: %v", err)
	}
	return kib << 10
}

// peakResident runs fn and returns the daemon's highest resident memory from
// its start until settle after its end (the engine's follow-up work).
func (d *publicationDaemon) peakResident(t *testing.T, settle time.Duration, fn func()) int64 {
	t.Helper()
	pid := d.cmd.Process.Pid
	stop, done := make(chan struct{}), make(chan int64)
	go func() {
		var peak int64
		for {
			if kib, err := strconv.ParseInt(processField(pid, "rss"), 10, 64); err == nil {
				peak = max(peak, kib<<10)
			}
			select {
			case <-stop:
				done <- peak
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}()
	fn()
	time.Sleep(settle)
	close(stop)
	return <-done
}

func TestStoreSupersedeMemoryRealDaemon(t *testing.T) {
	if os.Getenv("SDN_E2E_PUBLICATION") != "1" {
		t.Skip("set SDN_E2E_PUBLICATION=1 for the supersede memory check on a real daemon")
	}
	const schema, source = "WXF.fbs", "supersede-clouds"
	d := newPublicationDaemon(t, publicationBinary(t), "supersede-memory", "", "", "keep-all")
	// The lane is past the publisher's default 100 MB quota.
	raw, err := os.ReadFile(d.cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg := bytes.Replace(raw, []byte("publishing:\n"), []byte("publishing:\n  default_quota_bytes: 34359738368\n"), 1)
	if err := os.WriteFile(d.cfg, cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	d.start(t)

	rng := rand.New(rand.NewSource(2024))
	batchName := func(i int) string { return fmt.Sprintf("clouds:%03d", i) }
	keep := batchName(supersedeBatches - 1)
	var payload int64
	var size int
	for i := range supersedeBatches {
		for sent := 0; sent < supersedePerPull; sent += 10 { // 10 a call, as the cloud job sends them
			var body []byte
			for j := range 10 {
				record := cloudRecord(rng, i, sent+j)
				size = len(record)
				body = append(body, record...)
			}
			d.ingest(t, schema, source, batchName(i), body, 10)
			payload += int64(len(body))
		}
	}
	want := d.scanBatch(t, schema, source, keep)
	if len(want) != supersedePerPull {
		t.Fatalf("the kept batch holds %d records, want %d", len(want), supersedePerPull)
	}

	// A fresh process: the ingest's own memory is not the supersede's.
	d.stop(t)
	d.start(t)
	base := d.residentBytes(t)

	type answer struct {
		SchemaName, ProviderID, SourceName, KeepBatch string
		TagsDeleted, RecordsDeleted                   int64
		FilesDeleted                                  int
		DryRun                                        bool     `json:"dry_run"`
		RetiredBatches                                []string `json:"retired_batches"`
	}
	supersede := func(query string) (got answer) {
		body, _ := json.Marshal(map[string]string{"schema": schema, "provider_id": "publication-e2e", "source_name": source, "keep_batch": keep})
		raw := d.request(t, "POST", "/api/v1/admin/store/supersede"+query, "application/json", body, http.StatusOK)
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	var preview, applied answer
	previewPeak := d.peakResident(t, 0, func() { preview = supersede("?dry_run=true") })
	appliedPeak := d.peakResident(t, 10*time.Second, func() { applied = supersede("") })
	d.requireAlive(t)
	t.Logf("%d records of %d bytes (%d bytes): resident memory %d MiB before, peak %d MiB in the dry run, %d MiB in the supersede and 10 s after",
		supersedeBatches*supersedePerPull, size, payload, base>>20, previewPeak>>20, appliedPeak>>20)

	expected := answer{SchemaName: schema, ProviderID: "publication-e2e", SourceName: source, KeepBatch: keep,
		TagsDeleted: (supersedeBatches - 1) * supersedePerPull, RecordsDeleted: (supersedeBatches - 1) * supersedePerPull}
	for i := range supersedeBatches - 1 {
		expected.RetiredBatches = append(expected.RetiredBatches, batchName(i))
	}
	sort.Strings(expected.RetiredBatches)
	if !reflect.DeepEqual(applied, expected) {
		t.Errorf("supersede answered %+v, want %+v", applied, expected)
	}
	expected.DryRun = true
	if !reflect.DeepEqual(preview, expected) {
		t.Errorf("the dry run answered %+v, want %+v", preview, expected)
	}
	if got := d.scan(t, schema, source); !reflect.DeepEqual(got, want) {
		t.Errorf("the lane holds %d distinct records after the supersede, want the kept batch's %d", len(got), len(want))
	}
	if growth := max(previewPeak, appliedPeak) - base; growth > supersedeMaxGrowth {
		t.Errorf("superseding a lane of %d payload bytes grew the daemon by %d bytes, over the %d bound", payload, growth, int64(supersedeMaxGrowth))
	}
}
