package main

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/storage"
)

// TestCatalogQueuePastStuckBatchRealDaemons covers stack #3345 on one real
// daemon with the catalog publisher's paired source (pairedCatalogSource:
// index batches published at most once a day, settled 15 s).
//
//  1. Index batch a:complete names a product the node never received. Its
//     generation fails. Its batch publication starts the lane's turn and
//     fails: the batch has no completed generation.
//  2. Products and index batch b:complete for every object, a's included,
//     every product sent. b's generation completes, so a can no longer get
//     one.
//  3. a's next failure quarantines it at once (no retry can give it a
//     generation now), and b publishes straight after: the lane's interval
//     runs from a publication that went through, and a published nothing.
//
// Before the fix a's failure was not a content error, so a was retried ahead
// of b for good (the publisher's GP-OMM index lane, 2026-12-08 to 12-20); and
// a batch that did leave the queue still held the next one for the lane's
// interval from its own first attempt (24 h on the publisher's lanes).
func TestCatalogQueuePastStuckBatchRealDaemons(t *testing.T) {
	if os.Getenv("SDN_E2E_PUBLICATION") != "1" {
		t.Skip("set SDN_E2E_PUBLICATION=1 for the catalog publication queue on a real daemon")
	}
	exe := publicationBinary(t)
	d := newPublicationDaemon(t, exe, "catalog-queue", "", "", "keep-all")
	d.pairedCatalogSource(t)
	d.start(t)

	const n = 8
	lost := storage.ComputeCID(reclaimProduct(n, 9)[4:])
	if errs := d.sendCatalog(t, "CAT.fbs", reclaimIndex, "a:complete", [][]byte{reclaimRow(n, lost)}).CatalogGenerationErrors; len(errs) != 1 || !strings.Contains(errs[0], lost) {
		t.Fatalf("a:complete generation errors %v, want one naming %s", errs, lost)
	}
	d.awaitLog(t, `Dataset publication FAILED: CAT.fbs publication-e2e/catalog-index batch "a:complete"`, 2*time.Minute)

	products := make([]string, n+1)
	frames := make([][]byte, n+1)
	for i := range frames {
		frames[i] = reclaimProduct(i, 1)
		products[i] = storage.ComputeCID(frames[i][4:])
	}
	d.sendCatalog(t, "OMM.fbs", reclaimProducts, "b", frames)
	if errs := d.sendCatalog(t, "CAT.fbs", reclaimIndex, "b:complete", reclaimRows(0, n+1, products)).CatalogGenerationErrors; len(errs) != 0 {
		t.Fatalf("b:complete generation: %v", errs)
	}

	quarantined := "publication batch quarantined at its first failure, which no retry can clear"
	d.awaitLog(t, quarantined, 2*time.Minute)
	for _, line := range strings.Split(readFileString(d.logPath), "\n") {
		if strings.Contains(line, quarantined) && !strings.Contains(line, "terminal catalog batch has no completed generation, and the later generation") {
			t.Fatalf("quarantined for another reason: %s", line)
		}
	}
	d.awaitLog(t, `Dataset publication CAT.fbs publication-e2e/catalog-index batch "b:complete" completed`, time.Minute)
}
