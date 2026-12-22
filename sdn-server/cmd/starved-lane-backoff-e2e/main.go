// Command starved-lane-backoff-e2e drives a real published multi-lane WASM
// retrieval flow through flowrt.ServiceFlow, real storage.ingest_with_source
// (FlatSQLStore + caps.NewStorageCapFactoryWithOptions), and sourcemetrics.Store
// wired identically to internal/node, against a loopback HTTP publisher.
//
// The published GP ingest flow (cmd/cron-robustness-e2e/testdata/retrieval-flow.wasm)
// has 10 nodes including two optional publication-HTTP lanes (publish_http_omm,
// publish_http_mpe) that do not run when no publish URL is configured. That
// mirrors any multi-lane flow (swpc-realtime, dsn-now-source, etc.) whose lanes
// do not all run on every cycle (stack #2367).
//
// The E2E proves:
//  1. A scheduled multi-lane run that lands batches while idle lanes never ran
//     is NOT booked as a failure, raises no alert, and does NOT double the
//     debounce window across repeated cycles.
//  2. An operator manual run that lands batches while idle lanes never ran
//     clears a prior failure streak and backoff instead of re-failing it.
//  3. A zero-batch run (no batch landed and no Unchanged notice) STILL fails,
//     records its diagnosis, doubles the debounce window, and raises an alert
//     at 2 consecutive failures — and recovers cleanly once a partial-lane
//     batch lands again.
//  4. A direct RecordIngest path (without RunIngests context tracking) still
//     discards a starved-lane no-batch diagnosis when consecutive_failures == 0,
//     while a real error (drain/context error or local-flow refusal, stack #1018)
//     at consecutive_failures == 0 is still booked as a failure.
//
// Build and run from sdn-server via scripts/go-with-wasmedge.sh.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/flowrt"
	"github.com/spacedatanetwork/sdn-server/internal/modulert"
	"github.com/spacedatanetwork/sdn-server/internal/modulert/caps"
	"github.com/spacedatanetwork/sdn-server/internal/ops"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/sourcemetrics"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
	"github.com/spacedatanetwork/sdn-server/plugins"
)

const (
	fixtureWasm = "cmd/cron-robustness-e2e/testdata/retrieval-flow.wasm"
	fixtureFlow = "cmd/cron-robustness-e2e/testdata/flow.json"
	triggerID   = "timer-gp"
	// Short base window so the E2E can step past base vs doubled backoff quickly.
	baseWindow = 2 * time.Second
)

// Synthetic GP CSV fixture (single test object, zero third-party catalog data).
const syntheticGPCSV = "OBJECT_NAME,OBJECT_ID,EPOCH,MEAN_MOTION,ECCENTRICITY,INCLINATION,RA_OF_ASC_NODE,ARG_OF_PERICENTER,MEAN_ANOMALY,EPHEMERIS_TYPE,CLASSIFICATION_TYPE,NORAD_CAT_ID,ELEMENT_SET_NO,REV_AT_EPOCH,BSTAR,MEAN_MOTION_DOT,MEAN_MOTION_DDOT\n" +
	"SDN-E2E-TESTSAT,2026-001A,2026-12-01T00:00:00.000000,15.50000000,0.0005000,51.6400,10.0000,20.0000,30.0000,0,U,99991,1,100,0.00010000,0.00001000,0.0000000000\n"

func require(ok bool, format string, args ...any) {
	if !ok {
		panic(fmt.Sprintf(format, args...))
	}
}

func wireGate(sf *flowrt.ServiceFlow, ledger *sourcemetrics.Store, window time.Duration) {
	id, baseHours := sf.ID(), window.Hours()
	sf.SetRetrievalGate(func() (bool, string, time.Time, flowrt.RetrievalOutcome) {
		due, reason, allowedAt := ledger.RetrievalDue(id, baseHours, true)
		if !due {
			return false, reason, allowedAt, nil
		}
		stamp := ledger.RecordAttempt(id)
		return true, "", time.Time{}, func(err error) {
			switch {
			case errors.Is(err, flowrt.ErrRetrievalUnchanged):
				ledger.RecordAttemptUnchangedAt(id, stamp)
			case errors.Is(err, flowrt.ErrNothingToStore):
				ledger.RecordAttemptSucceededAt(id, stamp)
			case errors.Is(err, flowrt.ErrLocalRunSucceeded):
				ledger.RecordAttemptLocalSucceededAt(id, stamp)
			default:
				ledger.RecordAttemptOutcome(id, err)
			}
		}
	})
	sf.SetManualRunGate(func() (func(error), time.Time) {
		return ledger.AdmitManualRun(id, baseHours)
	})
}

func scheduledTick(sf *flowrt.ServiceFlow, deadline time.Duration) (skipped bool, reason string) {
	ctx, cancel := context.WithTimeout(plugins.WithScheduledRun(context.Background()), deadline)
	defer cancel()
	out, err := sf.InvokeCron(ctx, triggerID, nil)
	require(err == nil, "scheduled tick error: %v", err)
	var summary struct {
		Skipped bool   `json:"skipped"`
		Reason  string `json:"reason"`
	}
	require(json.Unmarshal(out, &summary) == nil, "unmarshal summary: %s", out)
	return summary.Skipped, summary.Reason
}

func main() {
	t0 := time.Now()
	root, err := os.MkdirTemp("", "starved-lane-backoff-e2e-")
	require(err == nil, "tempdir: %v", err)
	defer os.RemoveAll(root)

	validator, err := sds.NewValidator(nil)
	require(err == nil, "validator: %v", err)
	store, err := storage.NewFlatSQLStore(filepath.Join(root, "store"), validator)
	require(err == nil, "store: %v", err)
	defer store.Close()

	ledger, err := sourcemetrics.Open(filepath.Join(root, "ledger"))
	require(err == nil, "ledger: %v", err)
	defer ledger.Close()
	alerts := ops.NewRegistry()
	ledger.SetAlerts(alerts)

	// Wire observers identically to internal/node/node.go:installSourceMetricsObservers.
	var observedIngests atomic.Int32
	caps.SetFetchObserver(func(url string, status int, bytes, durationMs int64, errMsg string) {
		ledger.RecordFetch(sourcemetrics.Fetch{
			URL:        url,
			Status:     status,
			Bytes:      bytes,
			DurationMs: durationMs,
			Err:        errMsg,
		})
	})
	defer caps.SetFetchObserver(nil)
	caps.SetIngestObserver(func(obs caps.IngestObservation) {
		observedIngests.Add(1)
		ledger.RecordIngest(sourcemetrics.Ingest{
			AppID:      obs.ProducerID,
			ProviderID: obs.ProviderID,
			SourceName: obs.SourceName,
			SourceURL:  obs.SourceURL,
			Schema:     obs.Schema,
			BatchID:    obs.BatchID,
			PullBytes:  obs.PullBytes,
			Records:    obs.Records,
			Inserted:   obs.Inserted,
			OriginID:   obs.OriginID,
			OriginName: obs.OriginName,
			DatasetID:  obs.DatasetID,
		})
	})
	defer caps.SetIngestObserver(nil)

	// Upstream mode: 0 = valid GP CSV (lands $OMM + $MPE, leaving publish_http_* idle),
	//                1 = HTTP 503 (zero batches, refused),
	//                2 = HTTP 200 header-only CSV (zero batches, ingest_* starved).
	var mode atomic.Int32
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		switch mode.Load() {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		case 2:
			w.Header().Set("Content-Type", "text/csv")
			_, _ = w.Write([]byte("OBJECT_NAME,OBJECT_ID,EPOCH,MEAN_MOTION,ECCENTRICITY,INCLINATION,RA_OF_ASC_NODE,ARG_OF_PERICENTER,MEAN_ANOMALY,EPHEMERIS_TYPE,CLASSIFICATION_TYPE,NORAD_CAT_ID,ELEMENT_SET_NO,REV_AT_EPOCH,BSTAR,MEAN_MOTION_DOT,MEAN_MOTION_DDOT\n"))
		default:
			w.Header().Set("Content-Type", "text/csv")
			_, _ = w.Write([]byte(syntheticGPCSV))
		}
	}))
	defer upstream.Close()

	guest, err := os.ReadFile(fixtureWasm)
	require(err == nil, "read %s (run from sdn-server): %v", fixtureWasm, err)
	topology, err := os.ReadFile(fixtureFlow)
	require(err == nil, "read %s (run from sdn-server): %v", fixtureFlow, err)
	artifact := filepath.Join(root, "gp-flow")
	require(os.Mkdir(artifact, 0700) == nil, "mkdir artifact")
	require(os.WriteFile(filepath.Join(artifact, "runtime.wasm"), guest, 0600) == nil, "write wasm")
	require(os.WriteFile(filepath.Join(artifact, "flow.json"), topology, 0600) == nil, "write flow")

	policy, err := modulert.NewCapabilityPolicyStore("")
	require(err == nil, "policy: %v", err)
	for _, capability := range []string{"http", "storage_ingest"} {
		_, err = policy.Approve(modulert.CapabilityApproval{
			ModuleHash: modulert.ContentHashHex(modulert.StripPublicationTrailer(guest)),
			Capability: capability,
		})
		require(err == nil, "approve %s: %v", capability, err)
	}
	storageFactory := caps.NewStorageCapFactoryWithOptions(store, caps.StorageCapOptions{
		RawRoot:          filepath.Join(root, "raw"),
		MinFreeDiskBytes: 1,
	})
	reg := modulert.NewCapabilityRegistry()
	reg.RegisterBridgeAware("http", caps.NewHTTPBridgeCapFactory())
	reg.RegisterBridgeAware("storage_ingest", storageFactory)

	// Intentionally omit celestrak_publish_url so publish_http_omm and
	// publish_http_mpe have 0 invocations (idle/starved lanes) while
	// ingest_omm and ingest_mpe land real batches.
	sf, err := flowrt.LoadFlowService(artifact, nil, flowrt.FlowMountDeps{
		CapRegistry:    reg,
		MaxMemoryPages: 4096,
		NodeCtx: &modulert.NodeContext{
			CapabilityPolicy: policy,
			Config: map[string]interface{}{
				"celestrak_gp_url":          upstream.URL,
				"celestrak_http_timeout_ms": 30000,
			},
		},
	})
	require(err == nil, "load flow service: %v", err)
	defer sf.Close()
	sf.SetReleaseAfterRun(true)
	wireGate(sf, ledger, baseWindow)

	manager := plugins.New()
	require(manager.Register(sf) == nil, "register service flow")
	id := sf.ID()

	// --- Scenario 1: Repeated partial-lane runs that land batches never fail or double debounce.
	for cycle := 1; cycle <= 2; cycle++ {
		if cycle > 1 {
			// Wait just past the base window (well inside a doubled 2*baseWindow backoff!).
			last, _ := ledger.AttemptState(id)
			require(last != nil, "cycle %d: missing last attempt", cycle)
			time.Sleep(time.Until(last.Add(baseWindow)) + 250*time.Millisecond)
		}
		ingestsBefore := observedIngests.Load()
		skipped, reason := scheduledTick(sf, 30*time.Second)
		require(!skipped, "cycle %d: partial-lane tick was skipped (%s) — debounce doubled!", cycle, reason)
		ingestsAfter := observedIngests.Load()
		require(ingestsAfter > ingestsBefore, "cycle %d: expected batches to land, got %d -> %d", cycle, ingestsBefore, ingestsAfter)
		_, failures := ledger.AttemptState(id)
		failReason := ledger.AttemptFailureReason(id)
		require(failures == 0 && failReason == "",
			"cycle %d: partial-lane ingest booked as failure! failures=%d reason=%q", cycle, failures, failReason)
		require(len(alerts.Active()) == 0, "cycle %d: unexpected active alerts: %+v", cycle, alerts.Active())
		fmt.Printf("PASS [1.%d] partial-lane ingest landed %d batch(es) with idle lanes (publish_http_*); failures=0, alerts=0\n",
			cycle, ingestsAfter-ingestsBefore)
	}

	// --- Scenario 2: Manual run with idle lanes clears a prior failure streak and backoff.
	for range 3 {
		ledger.RecordAttempt(id)
		ledger.RecordAttemptOutcome(id, errors.New("seeded prior failure"))
	}
	require(len(alerts.Active()) == 1, "expected seeded alert")
	last, failures := ledger.AttemptState(id)
	require(failures == 3 && last != nil, "expected 3 seeded failures, got %d", failures)
	time.Sleep(time.Until(last.Add(baseWindow)) + 250*time.Millisecond) // past baseWindow, inside 8*baseWindow backoff
	run, err := manager.RunRuntimeModuleScheduleNow(context.Background(), id, triggerID)
	require(err == nil && run.Status == "ok", "manual run failed: %+v %v", run, err)
	_, failures = ledger.AttemptState(id)
	require(failures == 0 && ledger.AttemptFailureReason(id) == "" && len(alerts.Active()) == 0,
		"manual partial-lane run did not clear streak: failures=%d reason=%q alerts=%d",
		failures, ledger.AttemptFailureReason(id), len(alerts.Active()))
	fmt.Println("PASS [2] manual partial-lane run with idle lanes cleared prior failure streak (3 -> 0) and alert")

	// --- Scenario 3: Zero-batch starved run STILL fails, doubles debounce, raises alert, and recovers.
	mode.Store(2) // header-only CSV -> zero records -> ingest_* starved, zero batches land
	last, _ = ledger.AttemptState(id)
	time.Sleep(time.Until(last.Add(baseWindow)) + 250*time.Millisecond)
	ingestsBefore := observedIngests.Load()
	skipped, reason := scheduledTick(sf, 30*time.Second)
	require(!skipped, "zero-batch tick 1 unexpectedly skipped: %s", reason)
	require(observedIngests.Load() == ingestsBefore, "header-only CSV should land 0 batches")
	last, failures = ledger.AttemptState(id)
	failReason := ledger.AttemptFailureReason(id)
	require(failures == 1 && failReason != "",
		"zero-batch starved run must fail with diagnosis: failures=%d reason=%q", failures, failReason)
	// Confirm debounce doubled: just past baseWindow (inside 2*baseWindow) must skip!
	time.Sleep(time.Until(last.Add(baseWindow)) + 250*time.Millisecond)
	skipped, reason = scheduledTick(sf, 500*time.Millisecond)
	require(skipped && strings.Contains(reason, "debounce window"),
		"tick inside doubled window after 1st zero-batch failure must skip: skipped=%v reason=%q", skipped, reason)
	fmt.Printf("PASS [3.1] zero-batch starved run booked failure #1 (%s) and doubled debounce (%s)\n", failReason, reason)

	// Step past 2*baseWindow and fail again -> failures=2, alert raised, 4*baseWindow backoff.
	mode.Store(1) // HTTP 503 -> refused, zero batches
	time.Sleep(time.Until(last.Add(2*baseWindow)) + 250*time.Millisecond)
	skipped, reason = scheduledTick(sf, 30*time.Second)
	require(!skipped, "zero-batch tick 2 unexpectedly skipped: %s", reason)
	last, failures = ledger.AttemptState(id)
	failReason = ledger.AttemptFailureReason(id)
	require(failures == 2 && strings.Contains(failReason, "refused") && len(alerts.Active()) == 1,
		"2nd zero-batch failure must bump to 2 with alert: failures=%d reason=%q alerts=%d",
		failures, failReason, len(alerts.Active()))
	fmt.Printf("PASS [3.2] 2nd zero-batch failure booked failure #2 (%s) and raised lane_failing alert\n", failReason)

	// Recover on partial-lane ingest after backoff expires (or manual run): clears streak and alert.
	mode.Store(0)
	time.Sleep(time.Until(last.Add(baseWindow)) + 250*time.Millisecond)
	run, err = manager.RunRuntimeModuleScheduleNow(context.Background(), id, triggerID)
	require(err == nil && run.Status == "ok", "recovery manual run: %+v %v", run, err)
	_, failures = ledger.AttemptState(id)
	require(failures == 0 && ledger.AttemptFailureReason(id) == "" && len(alerts.Active()) == 0,
		"recovery partial-lane run left failure state: failures=%d reason=%q alerts=%d",
		failures, ledger.AttemptFailureReason(id), len(alerts.Active()))
	fmt.Println("PASS [3.3] recovery partial-lane ingest cleared failure streak (2 -> 0) and alert")

	// --- Scenario 4: Direct RecordIngest (without caps RunIngests), pure zero-batch
	// starved diagnosis ("node(s) never ran"), and real error at failures=0 (#1018).
	var recordIngestOnDirect atomic.Bool
	recordIngestOnDirect.Store(true)
	customReg := modulert.NewCapabilityRegistry()
	customReg.RegisterBridgeAware("http", caps.NewHTTPBridgeCapFactory())
	customReg.Register("storage_ingest", func(*modulert.Module) modulert.CapHandler {
		return func(op string, payload []byte) ([]byte, error) {
			require(op == "storage.ingest_with_source", "unexpected op %s", op)
			record := func() map[string]any {
				if recordIngestOnDirect.Load() {
					// Simulate a batch landing directly in the ledger WITHOUT modulert.RecordRunIngest.
					ledger.RecordIngest(sourcemetrics.Ingest{
						AppID:      id,
						ProviderID: "e2e-direct",
						SourceName: "direct-gp",
						SourceURL:  upstream.URL,
						Schema:     "OMM.fbs",
						BatchID:    "direct-batch-1",
						Records:    1,
						Inserted:   1,
					})
				}
				return map[string]any{"schema": "OMM.fbs", "inserted": 1, "batch_id": "direct-batch-1"}
			}
			if modulert.IsTypedHostcall(payload) {
				return modulert.AnswerStorageIngest(payload, func(modulert.StorageIngest) (map[string]any, error) {
					return record(), nil
				})
			}
			record()
			return []byte(`{"ok":true,"result":{"schema":"OMM.fbs","inserted":1,"batch_id":"direct-batch-1"}}`), nil
		}
	})
	sfDirect, err := flowrt.LoadFlowService(artifact, nil, flowrt.FlowMountDeps{
		CapRegistry:    customReg,
		MaxMemoryPages: 4096,
		NodeCtx: &modulert.NodeContext{
			CapabilityPolicy: policy,
			Config: map[string]interface{}{
				"celestrak_gp_url":          upstream.URL,
				"celestrak_http_timeout_ms": 30000,
			},
		},
	})
	require(err == nil, "load direct flow service: %v", err)
	defer sfDirect.Close()
	sfDirect.SetReleaseAfterRun(true)
	wireGate(sfDirect, ledger, baseWindow)

	last, _ = ledger.AttemptState(id)
	time.Sleep(time.Until(last.Add(baseWindow)) + 250*time.Millisecond)
	skipped, reason = scheduledTick(sfDirect, 30*time.Second)
	require(!skipped, "direct-ingest tick skipped: %s", reason)
	_, failures = ledger.AttemptState(id)
	require(failures == 0 && ledger.AttemptFailureReason(id) == "",
		"sourcemetrics must discard no-batch starved diagnosis when failures==0: failures=%d reason=%q",
		failures, ledger.AttemptFailureReason(id))
	fmt.Println("PASS [4.1] sourcemetrics discards no-batch starved diagnosis when RecordIngest already cleared failures to 0")

	// When NO batch landed and nodes never ran (len(refused)==0, len(starved)>0),
	// the starved diagnosis MUST still be booked as a failure.
	recordIngestOnDirect.Store(false)
	last, _ = ledger.AttemptState(id)
	time.Sleep(time.Until(last.Add(baseWindow)) + 250*time.Millisecond)
	skipped, reason = scheduledTick(sfDirect, 30*time.Second)
	require(!skipped, "zero-batch starved direct tick skipped: %s", reason)
	_, failures = ledger.AttemptState(id)
	failReason = ledger.AttemptFailureReason(id)
	require(failures == 1 && strings.Contains(failReason, "node(s) never ran:"),
		"zero-batch starved run must book node(s) never ran: failures=%d reason=%q", failures, failReason)
	fmt.Printf("PASS [4.2] zero-batch starved run with no batch landed still books failure (%s)\n", failReason)

	// Clear streak back to 0, then verify a genuine error at failures == 0 (#1018) still books failures=1.
	ledger.RecordAttemptUnchanged(id)
	_, failures = ledger.AttemptState(id)
	require(failures == 0, "expected cleared streak before #1018 check")
	ledger.RecordAttemptOutcome(id, errors.New("node(s) refused: control status 2"))
	_, failures = ledger.AttemptState(id)
	require(failures == 1 && ledger.AttemptFailureReason(id) == "node(s) refused: control status 2",
		"real error at failures==0 must still be booked (#1018): failures=%d reason=%q",
		failures, ledger.AttemptFailureReason(id))
	fmt.Println("PASS [4.3] real error at failures==0 is still booked (preserves #1018)")

	fmt.Printf("STARVED-LANE-BACKOFF-E2E PASS: 4 scenarios, %d upstream requests, %s\n",
		requests.Load(), time.Since(t0).Round(time.Millisecond))
}
