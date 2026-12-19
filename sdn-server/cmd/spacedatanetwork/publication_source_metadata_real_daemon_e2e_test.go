package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/DSR"

	"github.com/spacedatanetwork/sdn-server/internal/syncwire"
)

const sourceProxyProgram = "com.digitalarsenal.tests.flows.source-proxy"

// proxySource runs d as the node of one data_proxy source: the test guest of
// internal/sources/testdata, timed every second, whose upstream's revision
// the returned counter sets.
func (d *publicationDaemon) proxySource(t *testing.T, id string) *atomic.Int64 {
	t.Helper()
	revision := &atomic.Int64{}
	revision.Store(1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/revision" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, "r%d", revision.Load())
	}))
	t.Cleanup(upstream.Close)
	flows := filepath.Join(d.root, "flows")
	dir := filepath.Join(flows, sourceProxyProgram)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	guest := filepath.Join("..", "..", "internal", "sources", "testdata", "source-proxy-guest", "source-proxy")
	var module []byte
	for _, name := range []string{"flow.json", "runtime.wasm"} {
		raw, err := os.ReadFile(filepath.Join(guest, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		module = raw
	}
	hash := sha256.Sum256(module)
	type approval struct {
		ModuleHash string `json:"module_hash"`
		Capability string `json:"capability"`
		PluginID   string `json:"plugin_id"`
		ApprovedAt string `json:"approved_at"`
		ApprovedBy string `json:"approved_by"`
	}
	policy := struct {
		Version   int        `json:"version"`
		Approvals []approval `json:"approvals"`
	}{Version: 1}
	for _, capability := range []string{"http", "storage_write"} {
		policy.Approvals = append(policy.Approvals, approval{hex.EncodeToString(hash[:]), capability, sourceProxyProgram, time.Now().UTC().Format(time.RFC3339), t.Name()})
	}
	raw, err := json.Marshal(policy)
	if err != nil {
		t.Fatal(err)
	}
	policyPath := filepath.Join(d.root, "capability-policy.json")
	if err := os.WriteFile(policyPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	// The guest is unsigned: the module signature policy stays report-only.
	d.env = append(slices.DeleteFunc(d.env, func(kv string) bool { return strings.HasPrefix(kv, "SDN_MODULE_SIGNATURE_ENFORCE=") }),
		"SDN_MODULE_CAPABILITY_POLICY_PATH="+policyPath)
	config := fmt.Sprintf("{upstream_url: %q, source_id: %q}", upstream.URL, id)
	cfg, err := os.ReadFile(d.cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg = append(cfg, []byte(fmt.Sprintf("flows:\n  enabled: true\n  storage_path: %q\n  first_fire_when_due: true\n  mounts:\n    - {path: /api/v1/source/%s/records, flow: %s, pool: 1, config: %s}\n  services:\n    - {flow: %s, intervals: {refresh: 1s}, retrieval_interval: 500ms, config: %s}\n",
		flows, id, sourceProxyProgram, config, sourceProxyProgram, config))...)
	if err := os.WriteFile(d.cfg, cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	return revision
}

// publicationPublicPeersBinary is a daemon built with the tag
// sdn_e2e_public_peers (internal/kubo/public_peers_e2e.go: Bitswap knows every
// peer by a public address, as two hosts know each other, not by the loopback
// one it always asks): SDN_E2E_PUBLICATION_PUBLIC_PEERS_BINARY, or built here.
func publicationPublicPeersBinary(t *testing.T) string {
	t.Helper()
	if binary := os.Getenv("SDN_E2E_PUBLICATION_PUBLIC_PEERS_BINARY"); binary != "" {
		return binary
	}
	exe := filepath.Join(publicationTemp(t, "build-public-peers"), "spacedatanetwork")
	module, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(filepath.Join(module, "..", "scripts", "go-with-wasmedge.sh"), "build", "-o", exe, "-tags", "sdn_e2e_public_peers", "./cmd/spacedatanetwork")
	cmd.Dir = module
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build the public-peers daemon: %v\n%s", err, tailString(string(out), 20))
	}
	return exe
}

// sourceRevision is the REVISION of the $DSR d answers for source id, "" when
// it answers 404.
func (d *publicationDaemon) sourceRevision(t *testing.T, id string) string {
	t.Helper()
	resp, err := http.Get(d.base + "/api/v1/source/" + id)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode == http.StatusNotFound {
		return ""
	}
	frames, err := syncwire.SplitFrames(raw)
	if resp.StatusCode != http.StatusOK || err != nil || len(frames) != 1 {
		t.Fatalf("GET /api/v1/source/%s: HTTP %d, %d frames, %v", id, resp.StatusCode, len(frames), err)
	}
	record := DSR.GetSizePrefixedRootAsDSR(frames[0], 0)
	if string(record.SOURCE_ID()) != id {
		t.Fatalf("GET /api/v1/source/%s answered the $DSR of %q", id, record.SOURCE_ID())
	}
	return string(record.REVISION())
}

// awaitSourceRevision waits until d answers revision want for source id.
func (d *publicationDaemon) awaitSourceRevision(t *testing.T, id, want string, budget time.Duration) time.Duration {
	t.Helper()
	began := time.Now()
	for {
		got := d.sourceRevision(t, id)
		if got == want {
			return time.Since(began)
		}
		if time.Since(began) > budget {
			t.Fatalf("after %s the node answers revision %q of source %s, want %q; its log on publications:\n%s", budget, got, id, want, d.publicationLog())
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// publicationLog is d's log lines on the test's publications, the last twenty.
func (d *publicationDaemon) publicationLog() string {
	var lines []string
	for _, line := range strings.Split(readFileString(d.logPath), "\n") {
		if strings.Contains(line, "DSR.fbs") || strings.Contains(line, "ICN.fbs") {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines[max(0, len(lines)-20):], "\n")
}

// awaitDeclined waits until d logs that it declined a publication's lane,
// which it reads from the fetched, verified manifest.
func (d *publicationDaemon) awaitDeclined(t *testing.T, line string) {
	t.Helper()
	for deadline := time.Now().Add(150 * time.Second); !strings.Contains(readFileString(d.logPath), line); time.Sleep(time.Second) {
		if time.Now().After(deadline) {
			t.Fatalf("the receiver's log has no %q; its log on publications:\n%s", line, d.publicationLog())
		}
	}
}

// catalogSources is the sources d's catalog names as its own.
func (d *publicationDaemon) catalogSources(t *testing.T) []string {
	t.Helper()
	var catalog struct {
		Sources []string `json:"sources"`
	}
	if err := json.Unmarshal(d.request(t, "GET", "/api/v1/catalog", "", nil, http.StatusOK), &catalog); err != nil {
		t.Fatal(err)
	}
	return catalog.Sources
}

// TestPublicationSourceMetadataRealDaemons: the $DSR one node keeps for an
// external source it proxies is stored and answered by another node (stack
// #2585). The producer runs a real data_proxy flow (the test guest) over a
// local upstream. The receiver's Bitswap knows the producer by a public address
// (publicationPublicPeersBinary), its DHT is off and it follows nothing, which
// is how host-02 knows host-01.
//
//   - Not subscribed, the receiver fetches and verifies the announced manifest
//     and declines the lane, naming it: before the fix the fetch ended at its
//     2-minute budget. It answers 404 for the source, and the producer does
//     not stay peered.
//   - A publication of records without source tags, which names no provider
//     (a $DSR was published so), is verified: before the fix it failed as
//     "invalid Ed25519 signature".
//   - Subscribed to the source's lane (DSR.fbs, the producer's peer ID,
//     SOURCE_ID) publications only, it answers the producer's $DSR, then each
//     new revision within a minute, also after a restart. (The producer
//     refuses the lane's stream: DSR is not on its public read surface.)
//   - The receiver's catalog does not name the source as its own.
func TestPublicationSourceMetadataRealDaemons(t *testing.T) {
	if os.Getenv("SDN_E2E_PUBLICATION") != "1" {
		t.Skip("set SDN_E2E_PUBLICATION=1 for real daemons")
	}
	const source = "test-proxy"
	exe := publicationBinary(t)
	a := newPublicationDaemon(t, exe, "source-producer", "", "", "keep-all")
	revision := a.proxySource(t, source)
	a.start(t)
	a.awaitSourceRevision(t, source, "r1", time.Minute)
	b := newPublicationDaemon(t, publicationPublicPeersBinary(t), "source-receiver", a.address, a.id, "keep-all")
	b.start(t)
	time.Sleep(3 * time.Second)

	revision.Store(2)
	b.awaitDeclined(t, "Not importing DSR.fbs "+a.id+"/"+source+" from")
	if got := b.sourceRevision(t, source); got != "" {
		t.Fatalf("the receiver subscribes to nothing and answers revision %q of the source", got)
	}
	for deadline := time.Now().Add(20 * time.Second); kuboPeered(t, b.kubo, a.id); time.Sleep(500 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the producer stays peered in the receiver's Kubo after the fetch, with no lane followed from it")
		}
	}
	t.Log("not subscribed: the announced manifest was fetched and verified, and its lane declined")
	// The node's own $ICN records carry no source tags, so their publication
	// names no provider.
	a.request(t, "POST", "/api/v1/admin/dataset-updates/publish", "application/json", []byte(`{"schema":"ICN.fbs"}`), http.StatusAccepted)
	b.awaitDeclined(t, "Not importing ICN.fbs ")
	t.Log("a publication naming no provider was verified too")

	if out, err := b.cli(t, "sync", "subscribe", "--schema", "DSR", "--provider-id", a.id, "--source-name", source, "--from", a.id, "--publications", "only"); err != nil {
		t.Fatalf("sync subscribe --publications only: %v\n%s", err, out)
	}
	t.Logf("publications only: the receiver answers the $DSR %s after the subscription", b.awaitSourceRevision(t, source, "r2", 2*time.Minute).Round(time.Millisecond))
	revision.Store(3)
	t.Logf("revision r3 answered by the receiver after %s", b.awaitSourceRevision(t, source, "r3", time.Minute).Round(time.Millisecond))
	if n := b.sqlCount(t, "DSR"); n != 2 {
		t.Fatalf("the receiver, whose DSR rule is the default keep-all, holds %d $DSR after two imports, want 2", n)
	}

	b.stop(t)
	b.start(t)
	if got := b.sourceRevision(t, source); got != "r3" {
		t.Fatalf("after a restart the receiver answers revision %q, want r3", got)
	}
	revision.Store(4)
	t.Logf("after a restart: revision r4 after %s", b.awaitSourceRevision(t, source, "r4", 2*time.Minute).Round(time.Millisecond))
	if own := a.catalogSources(t); !slices.Equal(own, []string{source}) {
		t.Fatalf("the producer's catalog names the sources %v, want %s", own, source)
	}
	if own := b.catalogSources(t); len(own) != 0 {
		t.Fatalf("the receiver's catalog names the sources %v as its own, want none", own)
	}
	for _, bad := range []string{"invalid Ed25519 signature", "fetch manifest CID"} {
		if strings.Contains(readFileString(b.logPath), bad) {
			t.Fatalf("the receiver's log has %q:\n%s", bad, b.publicationLog())
		}
	}
	b.requireAlive(t)
}
