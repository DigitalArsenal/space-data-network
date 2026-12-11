package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/modulert"
	"github.com/spacedatanetwork/sdn-server/plugins"
)

// TestFlowRefusalReasonRealDaemon (stack #1516): the catalog builder flow,
// served by a real daemon with a ModuleConfig its control step refuses, runs
// by hand. The control node returns status 1 and says why in a FlowNotice of
// kind Missing on egress; the node logs that reason with the flow and the
// trigger, the run answers it as its message, and the module's history keeps
// it, where before each said only "status 1" / "manual run ok".
func TestFlowRefusalReasonRealDaemon(t *testing.T) {
	const (
		flowID  = "com.digitalarsenal.flows.catalog-builder"
		trigger = "refresh"
		why     = "Invalid catalog ModuleConfig: catalog.object_product_set must be single or gp-xp-ap."
	)
	modules := os.Getenv("SDN_E2E_MODULES")
	required := modules != ""
	if !required {
		modules = filepath.Join("..", "..", "..", "..", "space-data-network-modules")
	}
	dist, err := filepath.Abs(filepath.Join(modules, "flows", "catalog-builder", "dist", "flow", "runtime"))
	if err != nil {
		t.Fatal(err)
	}
	wasm, err := os.ReadFile(filepath.Join(dist, "runtime.wasm"))
	if err != nil {
		if required {
			t.Fatalf("catalog builder flow not found under %s: %v", modules, err)
		}
		t.Skipf("catalog builder flow not found (set SDN_E2E_MODULES): %v", err)
	}

	d := newPublicationDaemon(t, publicationBinary(t), "flow-refusal", "", "", "keep-all")
	hash := modulert.ContentHashHex(modulert.StripPublicationTrailer(wasm))
	approvals := []map[string]string{}
	for _, capability := range []string{"clock", "storage_query", "storage_ingest"} {
		approvals = append(approvals, map[string]string{"module_hash": hash, "capability": capability})
	}
	policy, _ := json.Marshal(map[string]any{"version": 1, "approvals": approvals})
	policyPath := filepath.Join(d.root, "capability_policy.json")
	if err := os.WriteFile(policyPath, policy, 0o600); err != nil {
		t.Fatal(err)
	}
	d.env = append(d.env, "SDN_MODULE_CAPABILITY_POLICY_PATH="+policyPath)
	cfg := readFileString(d.cfg) + fmt.Sprintf("flows:\n  first_fire_when_due: false\n  services:\n    - flow: %q\n      config:\n        \"catalog.object_product_set\": bogus\n", dist)
	if err := os.WriteFile(d.cfg, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	d.start(t)

	// The manual run, once the flow service is registered.
	runPath := "/api/v1/modules/runtime/" + url.PathEscape(flowID) + "/schedules/" + trigger + "/run"
	var run plugins.RuntimeModuleScheduleRun
	deadline := time.Now().Add(5 * time.Minute)
	for {
		res, err := http.Post(d.base+runPath, "application/json", bytes.NewReader(nil))
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode == http.StatusOK {
			if err := json.Unmarshal(body, &run); err != nil {
				t.Fatalf("run answer: %v: %s", err, body)
			}
			break
		}
		if !strings.Contains(string(body), "not found") || time.Now().After(deadline) {
			t.Fatalf("POST %s: HTTP %d %s", runPath, res.StatusCode, body)
		}
		time.Sleep(2 * time.Second)
	}
	t.Logf("run: status=%s message=%q", run.Status, run.Message)
	if !strings.HasPrefix(run.Message, "refused: "+why) {
		t.Fatalf("the run's message does not say why the flow refused: %+v", run)
	}

	logged := publicationAwaitLog(t, d, `Flow service "`+flowID+`": trigger "`+trigger+`" refused: `, time.Minute)
	if !strings.HasPrefix(logged, why) || len(logged) > 512+len("…") {
		t.Fatalf("logged refusal is not the flow's bounded reason: %q", logged)
	}

	var history struct {
		History []plugins.RuntimeModuleCommandHistoryEntry `json:"history"`
	}
	if err := json.Unmarshal(d.request(t, "GET", "/api/v1/modules/runtime/"+url.PathEscape(flowID)+"/history", "", nil, http.StatusOK), &history); err != nil {
		t.Fatal(err)
	}
	if n := len(history.History); n == 0 || !strings.Contains(history.History[n-1].Summary, why) {
		t.Fatalf("the module's history does not keep the refusal: %+v", history.History)
	}
	t.Logf("history: %s", history.History[len(history.History)-1].Summary)
}
