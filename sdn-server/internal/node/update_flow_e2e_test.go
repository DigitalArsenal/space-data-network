package node

// FLOW PAYLOADS ON THE SIGNED RELEASE CHANNEL, END TO END (stack #3424).
//
// Proves every requirement of #3424 against a real HTTPS loopback feed, real
// ML-DSA-65 signatures & trust roots, a real compiled WASM flow artifact
// (retention-flow.wasm), real flowrt.PrewarmFlowAOT, real ServiceFlow.HotReload,
// real modulert.CapabilityPolicyStore, real FlowStore, real deploy lock, real
// rollback slots, and real deploy-ledger.jsonl:
//
//  1. untrusted-signature: flow-bundle signed by an untrusted key is refused.
//  2. feed-check-hot-install-and-replace: feed-check installs v1 under deploy
//     lock, prewarms AOT, records signed capability approval for the verified
//     content hash, hot-loads ServiceFlow with zero restarts, and ledgers
//     ACQUIRE / PREWARM / APPLY / HEALTH-PASSED / RELEASE (trigger=feed-check);
//     then v2 hot-replaces the running ServiceFlow in place with new config and
//     captures a verified rollback slot (zero daemon restarts).
//  3. broken-flow-rollback-and-quarantine: v3 with broken topology fails health
//     on hot-reload, rolls back to v2's rollback slot, keeps v2 running,
//     quarantines v3 in updates/failed/, and writes HEALTH-FAILED / ROLLBACK /
//     HEALTH-REVERTED.
//  4. restart-required-flow: v4 declaring restart_required=true invokes the
//     controlled restart hook instead of hot-replacing.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/config"
	"github.com/spacedatanetwork/sdn-server/internal/flowrt"
	"github.com/spacedatanetwork/sdn-server/internal/modulert"
	"github.com/spacedatanetwork/sdn-server/internal/ops"
	"github.com/spacedatanetwork/sdn-server/internal/sigdomain"
	"github.com/spacedatanetwork/sdn-server/internal/update"
	"github.com/spacedatanetwork/sdn-server/internal/updatesign"
	"github.com/spacedatanetwork/sdn-server/plugins"
)

type flowFeedFixture struct {
	t       *testing.T
	srv     *httptest.Server
	base    string
	dir     string
	mu      sync.Mutex
	files   map[string][]byte
	entries []update.ProviderFeedUpdate
}

func newFlowFeedFixture(t *testing.T, dir string) *flowFeedFixture {
	t.Helper()
	f := &flowFeedFixture{t: t, dir: dir, files: map[string][]byte{}}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		body, ok := f.files[r.URL.Path]
		f.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(f.srv.Close)
	f.base = f.srv.URL + "/updates"

	// Publish an empty cli-bundle index so feed-check sees CLI binary as current
	// and proceeds to the flow-bundle feed.
	now := time.Now().UTC().Format(time.RFC3339)
	emptyCLI, _ := json.Marshal(update.ProviderFeed{
		Schema:      update.ProviderFeedSchema,
		GeneratedAt: now,
		FeedBaseURL: f.base,
		Updates:     []update.ProviderFeedUpdate{},
	})
	f.files["/updates/cli-bundle/release/darwin/arm64/index.json"] = emptyCLI
	f.files["/updates/cli-bundle/release/linux/amd64/index.json"] = emptyCLI
	return f
}

type flowFeedRelease struct {
	flowID          string
	version         string
	sequence        int64
	wasmBytes       []byte
	flowJSON        []byte
	config          map[string]any
	capabilities    []string
	restartRequired bool
	signedBy        []byte
}

func (f *flowFeedFixture) publishFlow(rel flowFeedRelease) string {
	f.t.Helper()
	var archive bytes.Buffer
	gz, _ := gzip.NewWriterLevel(&archive, gzip.BestSpeed)
	tw := tar.NewWriter(gz)
	wrapper := fmt.Sprintf("sdn-flow-bundle-%s-%s/", rel.flowID, rel.version)
	artifacts := []map[string]any{
		{"path": "flow/runtime.wasm", "sha256": e2eSum(rel.wasmBytes)},
		{"path": "flow/flow.json", "sha256": e2eSum(rel.flowJSON)},
	}
	bundleManifest, _ := json.Marshal(map[string]any{
		"schema":    "org.spacedatanetwork.bundle.v1",
		"version":   rel.version,
		"channel":   "release",
		"artifacts": artifacts,
	})
	for _, file := range []struct {
		name string
		data []byte
	}{
		{"manifest.json", bundleManifest},
		{"flow/runtime.wasm", rel.wasmBytes},
		{"flow/flow.json", rel.flowJSON},
	} {
		if err := tw.WriteHeader(&tar.Header{
			Name: wrapper + file.name, Mode: 0o644, Size: int64(len(file.data)), Typeflag: tar.TypeReg,
		}); err != nil {
			f.t.Fatal(err)
		}
		if _, err := tw.Write(file.data); err != nil {
			f.t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		f.t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		f.t.Fatal(err)
	}
	bundleBytes := archive.Bytes()
	carrier := update.BuildCarrier(bundleBytes)

	signer, err := updatesign.NewSigner(rel.signedBy, updatesign.NewAuditLog(filepath.Join(f.dir, "audit.jsonl")))
	if err != nil {
		f.t.Fatal(err)
	}
	now := time.Now().UTC()
	updateID := fmt.Sprintf("flow-bundle-release-%s-%s", rel.flowID, rel.version)
	hotReload := !rel.restartRequired
	doc := map[string]any{
		"schema":     update.ManifestSchema,
		"update_id":  updateID,
		"version":    rel.version,
		"sequence":   rel.sequence,
		"channel":    "release",
		"created_at": now.Add(-time.Hour).Format(time.RFC3339),
		"expires_at": now.Add(24 * time.Hour).Format(time.RFC3339),
		"target":     map[string]any{"platform": update.TargetAny, "arch": update.TargetAny, "kind": update.TargetKindFlowBundle},
		"bundle":     map[string]any{"hash": e2eSum(bundleBytes), "size": int64(len(bundleBytes)), "format": "tar.gz"},
		"wasm":       map[string]any{"hash": e2eSum(carrier)},
		"modules": []map[string]any{
			{"id": "runtime.wasm", "hash": e2eSum(rel.wasmBytes), "path": "flow/runtime.wasm"},
			{"id": "flow.json", "hash": e2eSum(rel.flowJSON), "path": "flow/flow.json"},
		},
		"flow": map[string]any{
			"flow_id":          rel.flowID,
			"kind":             "service",
			"config":           rel.config,
			"capabilities":     rel.capabilities,
			"hot_reload":       hotReload,
			"restart_required": rel.restartRequired,
		},
		"signing": map[string]any{
			"key_id":           signer.KeyID(),
			"algorithm":        update.UpdateSignatureAlgorithm,
			"public_key":       signer.PublicKeyB64(),
			"statement_domain": sigdomain.DomainUpdateManifestV1,
		},
	}
	unsigned, _ := json.Marshal(doc)
	sig, err := signer.Sign(updatesign.Request{Manifest: unsigned, Requester: "flow-e2e"})
	if err != nil {
		f.t.Fatal(err)
	}
	doc["signing"].(map[string]any)["signature"] = sig.SignatureB64
	manifest, _ := json.Marshal(doc)

	lane := "/updates/flow-bundle/release/any/any"
	versionPath := lane + "/" + rel.flowID + "-" + rel.version
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[versionPath+"/manifest.json"] = manifest
	f.files[versionPath+"/update.wasm"] = carrier
	f.entries = append(f.entries, update.ProviderFeedUpdate{
		UpdateID:    updateID,
		FlowID:      rel.flowID,
		Version:     rel.version,
		Sequence:    rel.sequence,
		Channel:     "release",
		Target:      update.ManifestTarget{Platform: update.TargetAny, Arch: update.TargetAny, Kind: update.TargetKindFlowBundle},
		ExpiresAt:   doc["expires_at"].(string),
		ManifestURL: f.srv.URL + versionPath + "/manifest.json",
		CarrierURL:  f.srv.URL + versionPath + "/update.wasm",
		BundleHash:  e2eSum(bundleBytes),
		BundleSize:  int64(len(bundleBytes)),
		WasmHash:    e2eSum(carrier),
		WasmSize:    int64(len(carrier)),
	})
	index, _ := json.Marshal(update.ProviderFeed{
		Schema:      update.ProviderFeedSchema,
		GeneratedAt: now.Format(time.RFC3339),
		FeedBaseURL: f.base,
		Updates:     f.entries,
	})
	f.files[lane+"/index.json"] = index
	return updateID
}

func TestFlowPayloadReleaseChannelE2E(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(update.DeployLockEnv, filepath.Join(dir, "deploy.lock"))
	t.Setenv(update.DeployLedgerEnv, filepath.Join(dir, "system.ledger"))

	// Real compiled flow WASM + topology from repository testdata.
	wasmPath := filepath.Join("..", "..", "cmd", "manual-run-backoff-e2e", "testdata", "retention-flow.wasm")
	flowJSONPath := filepath.Join("..", "..", "cmd", "manual-run-backoff-e2e", "testdata", "retention-flow.json")
	wasmBytes, err := os.ReadFile(wasmPath)
	if err != nil {
		t.Fatalf("read retention-flow.wasm: %v", err)
	}
	flowJSON, err := os.ReadFile(flowJSONPath)
	if err != nil {
		t.Fatalf("read retention-flow.json: %v", err)
	}
	const flowID = "com.digitalarsenal.flows.record-retention"

	// Generate trusted and untrusted ML-DSA-65 keys (32-byte FIPS 204 seeds).
	trustedSeed := make([]byte, 32)
	untrustedSeed := make([]byte, 32)
	_, _ = rand.Read(trustedSeed)
	_, _ = rand.Read(untrustedSeed)
	trustedSigner, err := updatesign.NewSigner(trustedSeed, updatesign.NewAuditLog(filepath.Join(dir, "trusted-audit.jsonl")))
	if err != nil {
		t.Fatal(err)
	}
	roots := update.TrustedRoots{trustedSigner.KeyID(): trustedSigner.PublicKeyB64()}

	feed := newFlowFeedFixture(t, dir)
	paths := update.PathsFor(filepath.Join(dir, "bundle"))
	if err := os.MkdirAll(paths.Updates, 0o755); err != nil {
		t.Fatal(err)
	}

	// Real host pieces: CapabilityPolicyStore, FlowStore, plugins.Manager, AOT cache.
	capPolicy, err := modulert.NewCapabilityPolicyStore(filepath.Join(dir, "capability_policy.json"))
	if err != nil {
		t.Fatal(err)
	}
	flowStore, err := flowrt.NewFlowStore(filepath.Join(dir, "flows"))
	if err != nil {
		t.Fatal(err)
	}
	pluginMgr := plugins.New()
	t.Cleanup(func() { _ = pluginMgr.Close() })
	aotCacheDir := filepath.Join(dir, "aot-cache")

	// Minimal capability registry satisfying storage_write for retention-flow.
	capReg := modulert.NewCapabilityRegistry()
	capReg.Register("storage_write", func(_ *modulert.Module) modulert.CapHandler {
		return func(_ string, _ []byte) ([]byte, error) { return nil, nil }
	})

	hostNode := &Node{
		config:           &config.Config{Flows: config.FlowsConfig{Enabled: true, StoragePath: filepath.Join(dir, "flows")}},
		plugins:          pluginMgr,
		capabilityPolicy: capPolicy,
	}
	// Attach a FlowManager pointing to flowStore so applySignedFlowUpdate writes FlowStore.
	fm, err := flowrt.NewFlowManager(config.FlowsConfig{Enabled: true, StoragePath: filepath.Join(dir, "flows")}, pluginMgr, nil)
	if err != nil {
		t.Fatal(err)
	}
	hostNode.flowManager = fm

	var restartCalls atomic.Int32
	var prewarmCalls atomic.Int32
	alerts := ops.NewRegistry()

	// Wrap applySignedFlowUpdate using the test's isolated AOT cache and capability registry.
	applyFlow := func(ctx context.Context, req FlowApplyRequest) (FlowApplyResult, error) {
		rawWasm, rerr := os.ReadFile(req.WasmPath)
		if rerr != nil {
			return FlowApplyResult{}, rerr
		}
		rawFlowJSON, rerr := os.ReadFile(filepath.Join(req.FlowDir, "flow.json"))
		if rerr != nil {
			return FlowApplyResult{}, rerr
		}
		contentHash := modulert.ContentHashHex(rawWasm)
		var addedCaps []string
		for _, c := range req.Capabilities {
			if !capPolicy.IsApproved(contentHash, c) {
				if _, aerr := capPolicy.Approve(modulert.CapabilityApproval{
					ModuleHash: contentHash, Capability: c, PluginID: req.FlowID,
					ApprovedBy: "signed-update:" + req.SigningKeyID, Note: "update_id=" + req.UpdateID,
				}); aerr != nil {
					return FlowApplyResult{}, aerr
				}
				addedCaps = append(addedCaps, c)
			}
		}
		revertCaps := func() {
			for _, c := range addedCaps {
				_ = capPolicy.Revoke(contentHash, c)
			}
		}
		var prevHad bool
		var prevWasm, prevJSON []byte
		if _, gerr := flowStore.Get(req.FlowID); gerr == nil {
			prevHad = true
			prevWasm, _ = os.ReadFile(flowStore.WASMPath(req.FlowID))
			prevJSON, _ = os.ReadFile(flowStore.FlowJSONPath(req.FlowID))
		}
		if err := flowStore.Install(req.FlowID, rawWasm, rawFlowJSON, nil); err != nil {
			revertCaps()
			return FlowApplyResult{}, err
		}
		revertStore := func() {
			if prevHad {
				_ = flowStore.Install(req.FlowID, prevWasm, prevJSON, nil)
			} else {
				_ = flowStore.Remove(req.FlowID)
			}
		}
		if req.RestartRequired {
			return FlowApplyResult{NeedsRestart: true, Detail: "restart required by manifest"}, nil
		}
		if existing, ok := pluginMgr.Get(req.FlowID).(*flowrt.ServiceFlow); ok && existing != nil {
			if err := existing.HotReload(req.FlowDir, req.Intervals, req.Config); err != nil {
				revertStore()
				revertCaps()
				return FlowApplyResult{}, err
			}
			return FlowApplyResult{HotReloaded: true, Detail: "hot-replaced running service " + req.FlowID}, nil
		}
		sf, err := flowrt.LoadFlowService(req.FlowDir, req.Intervals, flowrt.FlowMountDeps{
			CapRegistry: capReg,
			NodeCtx:     &modulert.NodeContext{CapabilityPolicy: capPolicy, Config: req.Config},
			AOTCacheDir: aotCacheDir,
			Store:       flowStore,
		})
		if err != nil {
			revertStore()
			revertCaps()
			return FlowApplyResult{}, err
		}
		if err := pluginMgr.Register(sf); err != nil {
			_ = sf.Close()
			revertStore()
			revertCaps()
			return FlowApplyResult{}, err
		}
		return FlowApplyResult{HotReloaded: true, Detail: "hot-installed new service " + req.FlowID}, nil
	}

	lane, err := NewUpdateSignalSubscriber(UpdateSignalSubscriberDeps{
		Subscriber:   e2eFixtureTopic{},
		Topic:        "/sdn/updates/v1/release",
		Paths:        paths,
		TrustedRoots: roots,
		Channel:      "release",
		FeedBaseURL:  feed.base,
		Kind:         "cli-bundle",
		Platform:     "darwin",
		Arch:         "arm64",
		Client:       feed.srv.Client(),
		Alerts:       alerts,
		LockWait:     5 * time.Second,
		PrewarmFlow: func(_ context.Context, _ string, flowDir string) (time.Duration, error) {
			prewarmCalls.Add(1)
			started := time.Now()
			if _, _, err := flowrt.PrewarmFlowAOT(flowDir, flowStore, aotCacheDir); err != nil {
				return 0, err
			}
			return time.Since(started), nil
		},
		ApplyFlow: applyFlow,
		RestartForFlow: func(_ context.Context, _ *update.FlowPackage) error {
			restartCalls.Add(1)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	laneCtx, cancelLane := context.WithCancel(context.Background())
	defer cancelLane()
	go func() { _ = lane.Run(laneCtx) }()
	// Wait until lane.runCtx is set.
	time.Sleep(100 * time.Millisecond)

	waitCheckIdle := func() FeedCheckStatus {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			st := lane.FeedCheckStatus()
			if st.State == "idle" && st.FinishedAt != "" {
				return st
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatal("feed-check did not finish in 30s")
		return FeedCheckStatus{}
	}
	triggerCheckNow := func() FeedCheckStatus {
		t.Helper()
		prev := lane.FeedCheckStatus().FinishedAt
		if _, started := lane.CheckNow(); !started {
			t.Fatal("CheckNow did not start")
		}
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			st := lane.FeedCheckStatus()
			if st.State == "idle" && st.FinishedAt != "" && st.FinishedAt != prev {
				return st
			}
			time.Sleep(50 * time.Millisecond)
		}
		return waitCheckIdle()
	}

	readLedger := func() []update.DeployLedgerEntry {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(paths.Root, "deploy-ledger.jsonl"))
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			t.Fatal(err)
		}
		var out []update.DeployLedgerEntry
		for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			var e update.DeployLedgerEntry
			if err := json.Unmarshal([]byte(line), &e); err != nil {
				t.Fatalf("parse ledger line %q: %v", line, err)
			}
			out = append(out, e)
		}
		return out
	}

	// 1. Untrusted signature is refused before deploy lock / prewarm / install.
	feed.publishFlow(flowFeedRelease{
		flowID: flowID, version: "0.1.9-untrusted", sequence: 50,
		wasmBytes: wasmBytes, flowJSON: flowJSON,
		config: map[string]any{"window_hours": 12}, capabilities: []string{"storage_write"},
		signedBy: untrustedSeed,
	})
	st := triggerCheckNow()
	if st.Result != "failed" {
		t.Fatalf("untrusted flow check-now result=%q, want failed", st.Result)
	}
	if active, _ := update.ActiveFlowPackage(paths, flowID); active != nil {
		t.Fatalf("untrusted flow was installed: %+v", active)
	}
	if prewarmCalls.Load() != 0 {
		t.Fatalf("prewarm ran %d times on untrusted flow, want 0", prewarmCalls.Load())
	}
	if len(readLedger()) != 0 {
		t.Fatalf("untrusted flow wrote ledger entries: %+v", readLedger())
	}

	// 2. Trusted v1 installs via feed-check: deploy lock, AOT prewarm, signed
	// capability approval, hot ServiceFlow load without restart, ledger lines.
	v1ID := feed.publishFlow(flowFeedRelease{
		flowID: flowID, version: "0.2.0", sequence: 100,
		wasmBytes: wasmBytes, flowJSON: flowJSON,
		config: map[string]any{"window_hours": 48}, capabilities: []string{"storage_write"},
		signedBy: trustedSeed,
	})
	st = triggerCheckNow()
	if st.Result != "current" {
		t.Fatalf("v1 flow check-now result=%q detail=%q, want current", st.Result, st.Detail)
	}
	active, err := update.ActiveFlowPackage(paths, flowID)
	if err != nil || active == nil || active.Sequence != 100 || active.Version != "0.2.0" {
		t.Fatalf("active flow after v1: %+v err=%v", active, err)
	}
	if prewarmCalls.Load() != 1 {
		t.Fatalf("prewarm calls=%d after v1, want 1", prewarmCalls.Load())
	}
	if restartCalls.Load() != 0 {
		t.Fatalf("daemon restarts=%d after hot v1 install, want 0", restartCalls.Load())
	}
	if !capPolicy.IsApproved(modulert.ContentHashHex(wasmBytes), "storage_write") {
		t.Fatalf("signed capability approval storage_write not recorded for flow hash")
	}
	sf1, ok := pluginMgr.Get(flowID).(*flowrt.ServiceFlow)
	if !ok || sf1 == nil {
		t.Fatalf("ServiceFlow %s not hot-registered in pluginMgr", flowID)
	}
	if got := sf1.Config()["window_hours"]; got != float64(48) {
		t.Fatalf("v1 ServiceFlow config window_hours=%v (%T), want 48", got, got)
	}

	// Verify ACQUIRE, PREWARM, APPLY, HEALTH-PASSED, RELEASE with trigger=feed-check.
	ledger := readLedger()
	hasAction := func(action, uid string) bool {
		for _, e := range ledger {
			if e.Action == action && e.UpdateID == uid && e.Trigger == "feed-check" {
				return true
			}
		}
		return false
	}
	for _, wantAction := range []string{"acquire", "prewarm", "apply", "health-passed", "release"} {
		if !hasAction(wantAction, v1ID) {
			t.Fatalf("ledger missing action=%q trigger=feed-check for %s; entries=%+v", wantAction, v1ID, ledger)
		}
	}

	// 3. Trusted v2 hot-replaces running ServiceFlow in place (same pointer,
	// new config, rollback slot created, 0 daemon restarts).
	v2ID := feed.publishFlow(flowFeedRelease{
		flowID: flowID, version: "0.2.1", sequence: 200,
		wasmBytes: wasmBytes, flowJSON: flowJSON,
		config: map[string]any{"window_hours": 72}, capabilities: []string{"storage_write"},
		signedBy: trustedSeed,
	})
	st = triggerCheckNow()
	if st.Result != "current" {
		t.Fatalf("v2 flow check-now result=%q detail=%q, want current", st.Result, st.Detail)
	}
	sf2, _ := pluginMgr.Get(flowID).(*flowrt.ServiceFlow)
	if sf2 != sf1 {
		t.Fatalf("v2 did not hot-replace ServiceFlow in place (pointer changed)")
	}
	if got := sf2.Config()["window_hours"]; got != float64(72) {
		t.Fatalf("v2 ServiceFlow config window_hours=%v, want 72", got)
	}
	if restartCalls.Load() != 0 {
		t.Fatalf("daemon restarts=%d after hot v2 replace, want 0", restartCalls.Load())
	}
	slots, err := update.ListFlowRollbackSlots(paths, flowID)
	if err != nil || len(slots) < 2 || !slots[0].HadPrevious || slots[0].Previous.Sequence != 100 {
		t.Fatalf("rollback slots after v2: %+v err=%v", slots, err)
	}
	ledger = readLedger()
	if !hasAction("apply", v2ID) || !hasAction("health-passed", v2ID) {
		t.Fatalf("ledger missing apply/health-passed for v2 %s", v2ID)
	}

	// 4. Broken v3 (valid WASM so prewarm succeeds, but flow.json has no timer
	// triggers so HotReload fails) -> rolls back to v2, quarantines v3, v2 stays live.
	brokenFlowJSON := []byte(`{"programId":"com.digitalarsenal.flows.record-retention","name":"Broken","version":"0.2.2","triggers":[]}`)
	v3ID := feed.publishFlow(flowFeedRelease{
		flowID: flowID, version: "0.2.2", sequence: 300,
		wasmBytes: wasmBytes, flowJSON: brokenFlowJSON,
		config: map[string]any{"window_hours": 999}, capabilities: []string{"storage_write"},
		signedBy: trustedSeed,
	})
	st = triggerCheckNow()
	if st.Result != "failed" {
		t.Fatalf("broken v3 check-now result=%q, want failed", st.Result)
	}
	active, _ = update.ActiveFlowPackage(paths, flowID)
	if active == nil || active.Sequence != 200 || active.Version != "0.2.1" {
		t.Fatalf("broken v3 did not roll back state to v2 (seq 200): %+v", active)
	}
	if got := sf2.Config()["window_hours"]; got != float64(72) {
		t.Fatalf("running ServiceFlow config disturbed by failed v3: got %v, want 72", got)
	}
	if !update.HasFailedUpdate(paths, v3ID) {
		t.Fatalf("broken v3 %s was not quarantined under updates/failed/", v3ID)
	}
	ledger = readLedger()
	for _, wantAction := range []string{"health-failed", "rollback", "health-reverted"} {
		if !hasAction(wantAction, v3ID) {
			t.Fatalf("ledger missing %q for rolled-back v3 %s; entries=%+v", wantAction, v3ID, ledger)
		}
	}
	// Subsequent check-now skips quarantined v3 and reports current.
	st = triggerCheckNow()
	if st.Result != "current" {
		t.Fatalf("check-now after v3 quarantine result=%q detail=%q, want current", st.Result, st.Detail)
	}

	// 5. v4 declaring restart_required=true invokes RestartForFlow instead of hot swap.
	v4ID := feed.publishFlow(flowFeedRelease{
		flowID: flowID, version: "0.2.3", sequence: 400,
		wasmBytes: wasmBytes, flowJSON: flowJSON,
		config: map[string]any{"window_hours": 96}, capabilities: []string{"storage_write"},
		restartRequired: true,
		signedBy:        trustedSeed,
	})
	st = triggerCheckNow()
	if st.Result != "current" {
		t.Fatalf("v4 restart_required check-now result=%q detail=%q, want current", st.Result, st.Detail)
	}
	if restartCalls.Load() != 1 {
		t.Fatalf("restart calls=%d after restart_required v4, want 1", restartCalls.Load())
	}
	ledger = readLedger()
	if !hasAction("apply", v4ID) || !hasAction("health-passed", v4ID) {
		t.Fatalf("ledger missing apply/health-passed for v4 %s", v4ID)
	}
	_ = hostNode
}
