package api

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/remotepages"
)

// RemoteTierUnavailableCode is the $QRP error code of a read the remote tier
// refused: records held only in the object store, which did not answer in
// time (stack #3224). The local store is intact; the read can be retried.
const RemoteTierUnavailableCode = "remote_tier_unavailable"

// RemoteTierHealthPath reports the remote tier's state (registered only on
// a node with storage.remote).
const RemoteTierHealthPath = "/api/v1/admin/storage/remote-tier"

// RemoteTierHealthHandler answers GET with one $QRP table row: the writer
// lease, replication lag, the local cache, the tier's counters and the
// object-store traffic. It carries no credential.
func RemoteTierHealthHandler(m *remotepages.Manager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			WriteErrorFrame(w, http.StatusMethodNotAllowed, "method_not_allowed", "remote-tier takes GET", 0)
			return
		}
		h := m.Health()
		cols := []qrpCol{
			{Name: "writer", Type: colString}, {Name: "epoch", Type: colInt64}, {Name: "refused_by", Type: colString},
			{Name: "fenced", Type: colString}, {Name: "lease_error", Type: colString},
			{Name: "files", Type: colInt64}, {Name: "synced_bytes", Type: colInt64, Unit: "B"},
			{Name: "replicated_bytes", Type: colInt64, Unit: "B"}, {Name: "lag_bytes", Type: colInt64, Unit: "B"},
			{Name: "lag_seconds", Type: colDouble, Unit: "s"}, {Name: "over_lag", Type: colBool},
			{Name: "resident_bytes", Type: colInt64, Unit: "B"}, {Name: "evicted_bytes", Type: colInt64, Unit: "B"},
			{Name: "cache_bytes", Type: colInt64, Unit: "B"}, {Name: "largest_file_bytes", Type: colInt64, Unit: "B"},
			{Name: "free_disk_bytes", Type: colInt64, Unit: "B"},
			{Name: "misses", Type: colInt64}, {Name: "refused_reads", Type: colInt64}, {Name: "refused_cuts", Type: colInt64},
			{Name: "fetched", Type: colInt64}, {Name: "fetch_failed", Type: colInt64}, {Name: "evicted_chunks", Type: colInt64},
			{Name: "wait_seconds", Type: colDouble, Unit: "s"},
			{Name: "puts", Type: colInt64}, {Name: "put_bytes", Type: colInt64, Unit: "B"},
			{Name: "gets", Type: colInt64}, {Name: "get_bytes", Type: colInt64, Unit: "B"}, {Name: "failures", Type: colInt64},
			{Name: "last_error", Type: colString}, {Name: "last_error_age_seconds", Type: colDouble, Unit: "s"},
		}
		row := []qrpVal{
			textVal(h.Writer), intVal(int64(h.Epoch)), textVal(h.RefusedBy), textVal(h.Fenced), textVal(h.LeaseError),
			intVal(int64(h.Files)), intVal(int64(h.Synced)), intVal(int64(h.Replicated)), intVal(int64(h.Lag)),
			floatVal(h.LagSeconds), boolVal(h.OverLag), intVal(h.Resident), intVal(h.Evicted), intVal(h.CacheBytes),
			intVal(h.LargestFile), intVal(h.FreeDisk),
			intVal(int64(h.Tier.Misses)), intVal(int64(h.Tier.Refused)), intVal(int64(h.Tier.RefusedCuts)),
			intVal(int64(h.Tier.Fetched)), intVal(int64(h.Tier.FetchFailed)), intVal(int64(h.Tier.Evicted)),
			floatVal(h.Tier.Waits.Seconds()),
			intVal(h.Puts), intVal(h.PutBytes), intVal(h.Gets), intVal(h.GetBytes), intVal(h.Failures),
			textVal(h.LastError), floatVal(h.LastErrorAge.Seconds()),
		}
		writeTablePage(w, qrpTable{Status: QRPStatusOk, Columns: cols, Rows: [][]qrpVal{row}, TotalCount: 1, AsOfMs: time.Now().UnixMilli()})
	}
}

// RemoteTierActionHandler answers POST <RemoteTierHealthPath>/<action>, the
// store-tier command's actions: seed (replicate every routed file, wait for
// zero lag), verify (manifests against the object store and the local
// files), cutover (seed, then evict every chunk the tier may), rollback
// (fetch every chunk back, stop evicting; clears the evicted-paths record
// once nothing is held only remotely). One $QRP table row reports it.
func RemoteTierActionHandler(m *remotepages.Manager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			WriteErrorFrame(w, http.StatusMethodNotAllowed, "method_not_allowed", "store-tier actions take POST", 0)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Minute)
		defer cancel()
		var rep remotepages.Report
		var err error
		switch strings.TrimPrefix(r.URL.Path, RemoteTierHealthPath+"/") {
		case "seed":
			rep, err = m.Seed(ctx)
		case "verify":
			rep, err = m.Verify(ctx)
		case "cutover":
			rep, err = m.Cutover(ctx)
		case "rollback":
			rep, err = m.Rollback(ctx)
		default:
			WriteErrorFrame(w, http.StatusNotFound, "not_found", "store-tier actions: seed, verify, cutover, rollback", 0)
			return
		}
		status, msg := QRPStatusOk, rep.Detail
		if err != nil {
			status, msg = QRPStatusError, err.Error()
		}
		cols := []qrpCol{
			{Name: "action", Type: colString}, {Name: "ok", Type: colBool}, {Name: "files", Type: colInt64},
			{Name: "chunks", Type: colInt64}, {Name: "bytes", Type: colInt64, Unit: "B"}, {Name: "mismatches", Type: colInt64},
			{Name: "orphans", Type: colInt64}, {Name: "lag_bytes", Type: colInt64, Unit: "B"},
			{Name: "evicted_bytes", Type: colInt64, Unit: "B"}, {Name: "registry", Type: colBool}, {Name: "detail", Type: colString},
		}
		row := []qrpVal{
			textVal(rep.Action), boolVal(err == nil), intVal(int64(rep.Files)), intVal(int64(rep.Chunks)), intVal(rep.Bytes),
			intVal(int64(rep.Mismatches)), intVal(int64(rep.Orphans)), intVal(int64(rep.Lag)), intVal(rep.Evicted),
			boolVal(rep.Registry), textVal(msg),
		}
		writeTablePage(w, qrpTable{Status: status, Columns: cols, Rows: [][]qrpVal{row}, TotalCount: 1, AsOfMs: time.Now().UnixMilli()})
	}
}
