package main

// Stack #1387 (the owner, 2026-11-30: "fix those two limits"; his 2026-11-14
// order, #651): no store hides or drops records silently. Through a real
// daemon's publish, scan and storage routes:
//   - every record published is returned, past the old 10,000-record window,
//     also after a restart;
//   - at storage.max_size the next publish is refused (HTTP 507), the storage
//     status says writes are refused, and every earlier record is still there.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/sds"
)

type storageStatus struct {
	MaxBytes      int64 `json:"max_bytes"`
	UsedBytes     int64 `json:"used_bytes"`
	WritesRefused bool  `json:"writes_refused"`
}

func (d *publicationDaemon) storageStatus(t *testing.T) storageStatus {
	t.Helper()
	var s storageStatus
	if err := json.Unmarshal(d.request(t, "GET", "/api/v1/storage", "", nil, http.StatusOK), &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func ommBatch(offset, n int) []byte {
	var body bytes.Buffer
	for i := 0; i < n; i++ {
		body.Write(sds.NewOMMBuilder().WithNoradCatID(uint32(3000000 + offset + i)).WithObjectName(fmt.Sprintf("NOLOSS-%08d", offset+i)).WithEpoch("2026-01-01T00:00:00Z").WithEpochTimestamp(1767225600).WithMeanMotion(15.5).Build())
	}
	return body.Bytes()
}

func TestStoreNoSilentLossRealDaemons(t *testing.T) {
	if os.Getenv("SDN_E2E_PUBLICATION") != "1" {
		t.Skip("set SDN_E2E_PUBLICATION=1 for the no-silent-loss checks on a real daemon")
	}
	exe := publicationBinary(t)

	t.Run("every record visible", func(t *testing.T) {
		a := newPublicationDaemon(t, exe, "noloss-all", "", "", "keep-all")
		a.start(t)
		// Past the old 10,000-record window (and its OMM epoch index).
		a.ingest(t, "OMM.fbs", "noloss", "first", ommBatch(0, 150), 150)
		a.ingest(t, "OMM.fbs", "noloss", "second", ommBatch(150, 10_050), 10_050)
		if got := len(a.scan(t, "OMM.fbs", "noloss")); got != 10_200 {
			t.Fatalf("the store shows %d of its 10,200 records", got)
		}
		a.stop(t)
		a.start(t)
		if got := len(a.scan(t, "OMM.fbs", "noloss")); got != 10_200 {
			t.Fatalf("after a restart the store shows %d of its 10,200 records", got)
		}
	})

	t.Run("max_size refuses, keeps every record", func(t *testing.T) {
		b := newPublicationDaemon(t, exe, "noloss-full", "", "", "keep-all")
		b.start(t)
		b.ingest(t, "OMM.fbs", "full", "seed", ommBatch(20_000, 100), 100)
		used := b.storageStatus(t).UsedBytes
		limit := used + 4<<20
		body, _ := json.Marshal(map[string]string{"max_size": fmt.Sprint(limit)})
		b.request(t, "PUT", "/api/v1/storage", "application/json", body, http.StatusOK)
		stored := 100
		refused := false
		for round := 0; round < 200 && !refused; round++ {
			time.Sleep(1100 * time.Millisecond) // the store measures its disk use at most once a second
			query := url.Values{"provider_id": {"publication-e2e"}, "source_name": {"full"}, "batch_id": {fmt.Sprint("b", round)}}
			req, err := http.NewRequest("POST", b.base+"/api/v1/data/publish/batch/OMM.fbs?"+query.Encode(), bytes.NewReader(ommBatch(30_000+round*2_000, 2_000)))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", publicationStreamType)
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			switch res.StatusCode {
			case http.StatusCreated:
				stored += 2_000
			case http.StatusInsufficientStorage:
				refused = true
			default:
				t.Fatalf("publish answered HTTP %d, want 201 or 507", res.StatusCode)
			}
		}
		if !refused {
			t.Fatalf("no publish was refused under a %d-byte max_size", limit)
		}
		if s := b.storageStatus(t); !s.WritesRefused {
			t.Fatalf("the storage status does not say writes are refused: %+v", s)
		}
		if got := len(b.scan(t, "OMM.fbs", "full")); got != stored {
			t.Fatalf("after the refusal the store shows %d of the %d records it accepted", got, stored)
		}
		t.Logf("refused at %d bytes after %d records; all %d still returned", limit, stored, stored)
	})
}
