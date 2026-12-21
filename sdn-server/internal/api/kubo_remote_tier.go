package api

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/kubo"
)

// KuboRemoteTierPath reports the R2-backed Kubo blockstore tier's state and
// operator migration actions (registered only on a node with
// storage.kubo_remote, stack #3225 / #3190).
const KuboRemoteTierPath = "/api/v1/admin/storage/kubo-remote-tier"

// KuboRemoteTierHealthHandler answers GET with one $QRP table row describing
// the local cache and R2 blockstore traffic. It carries no credentials.
func KuboRemoteTierHealthHandler(r2 *kubo.R2BlockStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			WriteErrorFrame(w, http.StatusMethodNotAllowed, "method_not_allowed", "kubo-remote-tier takes GET", 0)
			return
		}
		st := r2.Status()
		cols := []qrpCol{
			{Name: "bucket", Type: colString}, {Name: "prefix", Type: colString},
			{Name: "cache_bytes", Type: colInt64, Unit: "B"}, {Name: "cache_budget_bytes", Type: colInt64, Unit: "B"},
			{Name: "cache_entries", Type: colInt64}, {Name: "cache_hits", Type: colInt64},
			{Name: "cache_misses", Type: colInt64}, {Name: "cache_evictions", Type: colInt64},
			{Name: "local_fallback_hits", Type: colInt64},
			{Name: "remote_puts", Type: colInt64}, {Name: "remote_put_bytes", Type: colInt64, Unit: "B"},
			{Name: "remote_gets", Type: colInt64}, {Name: "remote_get_bytes", Type: colInt64, Unit: "B"},
			{Name: "remote_heads", Type: colInt64}, {Name: "remote_deletes", Type: colInt64},
			{Name: "remote_lists", Type: colInt64}, {Name: "remote_failures", Type: colInt64},
			{Name: "last_error", Type: colString}, {Name: "last_error_age_seconds", Type: colDouble, Unit: "s"},
		}
		row := []qrpVal{
			textVal(st.Bucket), textVal(st.Prefix),
			intVal(st.CacheBytes), intVal(st.CacheBudgetBytes),
			intVal(st.CacheEntries), intVal(st.CacheHits),
			intVal(st.CacheMisses), intVal(st.CacheEvictions),
			intVal(st.LocalFallbackHits),
			intVal(st.RemotePuts), intVal(st.RemotePutBytes),
			intVal(st.RemoteGets), intVal(st.RemoteGetBytes),
			intVal(st.RemoteHeads), intVal(st.RemoteDeletes),
			intVal(st.RemoteLists), intVal(st.RemoteFailures),
			textVal(st.LastError), floatVal(st.LastErrorAge.Seconds()),
		}
		writeTablePage(w, qrpTable{Status: QRPStatusOk, Columns: cols, Rows: [][]qrpVal{row}, TotalCount: 1, AsOfMs: time.Now().UnixMilli()})
	}
}

// KuboRemoteTierActionHandler answers POST <KuboRemoteTierPath>/<action>:
// seed, verify, cutover, rollback. Returns one $QRP table row.
func KuboRemoteTierActionHandler(r2 *kubo.R2BlockStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			WriteErrorFrame(w, http.StatusMethodNotAllowed, "method_not_allowed", "kubo-tier actions take POST", 0)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Minute)
		defer cancel()
		var rep kubo.RemoteBlocksReport
		var err error
		switch strings.TrimPrefix(r.URL.Path, KuboRemoteTierPath+"/") {
		case "seed":
			rep, err = r2.Seed(ctx)
		case "verify":
			rep, err = r2.Verify(ctx)
		case "cutover":
			rep, err = r2.Cutover(ctx)
		case "rollback":
			rep, err = r2.Rollback(ctx)
		default:
			WriteErrorFrame(w, http.StatusNotFound, "not_found", "kubo-tier actions: seed, verify, cutover, rollback", 0)
			return
		}
		status, msg := QRPStatusOk, rep.Detail
		if err != nil {
			status, msg = QRPStatusError, err.Error()
		}
		cols := []qrpCol{
			{Name: "action", Type: colString}, {Name: "ok", Type: colBool},
			{Name: "blocks", Type: colInt64}, {Name: "uploaded", Type: colInt64},
			{Name: "already_remote", Type: colInt64}, {Name: "downloaded", Type: colInt64},
			{Name: "drained_local", Type: colInt64}, {Name: "mismatches", Type: colInt64},
			{Name: "bytes", Type: colInt64, Unit: "B"}, {Name: "detail", Type: colString},
		}
		row := []qrpVal{
			textVal(rep.Action), boolVal(err == nil),
			intVal(rep.Blocks), intVal(rep.Uploaded),
			intVal(rep.AlreadyRemote), intVal(rep.Downloaded),
			intVal(rep.DrainedLocal), intVal(rep.Mismatches),
			intVal(rep.Bytes), textVal(msg),
		}
		writeTablePage(w, qrpTable{Status: status, Columns: cols, Rows: [][]qrpVal{row}, TotalCount: 1, AsOfMs: time.Now().UnixMilli()})
	}
}
