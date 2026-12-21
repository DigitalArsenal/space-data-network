package node

// THE UPDATE CHANNEL AS THE ONLY ROLL PATH, END TO END (stack #3078).
//
// A throwaway feed (HTTPS on loopback, fresh ML-DSA keys made here, never the
// release key) and two throwaway nodes. Each node is a bundle on disk, a real
// UpdateSignalSubscriber (the code the daemon runs for its feed check), a real
// update helper (`spacedatanetwork update helper-apply`, the built binary) and a
// small fixture daemon that serves the real update control handler and identity.
// A "darwin/arm64" node and a "linux/amd64" node take their builds from the one
// feed. Proved, in order:
//
//	bad signature  a release signed by a key the bundle does not trust is
//	               refused: nothing staged, no deploy lock taken
//	roll           the periodic feed check installs the darwin/arm64 build on
//	               the Mac node: ACQUIRE, PREWARM, STOP-REQUESTED, APPLY, RESTART,
//	               HEALTH-PASSED, RELEASE, every one trigger=feed-check, the lock
//	               holder feed-check; the prewarm ran before the daemon stopped
//	lock           a fake deploy holds the lock: the install waits, nothing is
//	               stopped; when the fake deploy ends it applies
//	lock bounded   a node whose wait is bounded gives up on a held lock,
//	               without a failure, and installs at its next check-now
//	check-now      with a 600 s rollout window the linux node installs at once
//	platforms      the feed's darwin index carries a linux entry and its linux
//	               index a darwin one, at higher sequences: neither node takes
//	               the other's build
//
// Gated: SDN_E2E_UPDATE_CHANNEL=1 with SDN_E2E_HELPER_BIN (the built node
// binary: its `update helper-apply` is the helper) and SDN_E2E_FIXTURE_BIN
// (cmd/update-channel-e2e-daemon). cmd/update-channel-e2e/run.sh builds both.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/ops"
	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
	"github.com/spacedatanetwork/sdn-server/internal/sigdomain"
	"github.com/spacedatanetwork/sdn-server/internal/update"
	"github.com/spacedatanetwork/sdn-server/internal/updatesign"
)

type e2eFixtureTopic struct{}

func (e2eFixtureTopic) Subscribe(string) (updateTopicSubscription, error) {
	return e2eNoMessages{}, nil
}

type e2eNoMessages struct{}

func (e2eNoMessages) Next(ctx context.Context) ([]byte, error) { <-ctx.Done(); return nil, ctx.Err() }

type e2eRelease struct {
	platform, arch string
	version        string
	sequence       int64
	signedBy       []byte // ML-DSA seed
}

type e2eFeed struct {
	t       *testing.T
	srv     *httptest.Server
	base    string
	dir     string
	mu      sync.Mutex
	files   map[string][]byte
	status  map[string]int
	entries map[string][]update.ProviderFeedUpdate // by "platform/arch" index
	fixture []byte
}

func newE2EFeed(t *testing.T, dir string, fixture []byte) *e2eFeed {
	f := &e2eFeed{t: t, dir: dir, files: map[string][]byte{}, status: map[string]int{}, entries: map[string][]update.ProviderFeedUpdate{}, fixture: fixture}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		code := f.status[r.URL.Path]
		body, ok := f.files[r.URL.Path]
		f.mu.Unlock()
		if code != 0 {
			w.WriteHeader(code)
			return
		}
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(f.srv.Close)
	f.base = f.srv.URL + "/updates"
	return f
}

// build is one build of the fixture daemon: the binary plus a trailer.
func (f *e2eFeed) build(tag string) []byte {
	return append(append([]byte{}, f.fixture...), []byte("\nSDN-E2E-BUILD:"+tag+"\n")...)
}

func e2eBundleManifestFor(version, platform, arch, daemonSHA, feedBase string) map[string]any {
	return map[string]any{
		"schema": "org.spacedatanetwork.bundle.v1", "version": version, "channel": "release", "signature": "e2e",
		"os": platform, "arch": arch,
		"update": map[string]any{
			"feedBaseUrl": feedBase, "pubsubTopic": "/sdn/updates/v1/release",
			"updaterModule": "org.spacedatanetwork.updater", "updaterWasm": "runtime/modules/org.spacedatanetwork.updater.wasm",
		},
		"artifacts": []map[string]any{{"path": "bin/spacedatanetwork", "sha256": daemonSHA}},
	}
}

func e2eSum(data []byte) string { s := sha256.Sum256(data); return hex.EncodeToString(s[:]) }

func (f *e2eFeed) archive(rel e2eRelease, daemon []byte) []byte {
	var archive bytes.Buffer
	gz, _ := gzip.NewWriterLevel(&archive, gzip.BestSpeed)
	tw := tar.NewWriter(gz)
	wrapper := fmt.Sprintf("spacedatanetwork-%s-%s-%s/", rel.version, rel.platform, rel.arch)
	manifest, _ := json.Marshal(e2eBundleManifestFor(rel.version, rel.platform, rel.arch, e2eSum(daemon), f.base))
	for _, file := range []struct {
		name string
		mode int64
		data []byte
	}{{"bin/spacedatanetwork", 0o755, daemon}, {"manifest.json", 0o644, manifest}} {
		if err := tw.WriteHeader(&tar.Header{Name: wrapper + file.name, Mode: file.mode, Size: int64(len(file.data)), Typeflag: tar.TypeReg}); err != nil {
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
	return archive.Bytes()
}

// publish signs a release with rel.signedBy and lists it in the index of its
// own platform/arch.
func (f *e2eFeed) publish(rel e2eRelease) {
	f.t.Helper()
	f.publishInto(rel, rel.platform+"/"+rel.arch)
}

// publishInto lists the release in the index of indexKey ("platform/arch"):
// another platform's index, to see that a node ignores what is not its own.
func (f *e2eFeed) publishInto(rel e2eRelease, indexKey string) {
	f.t.Helper()
	daemon := f.build(rel.platform + "-" + rel.arch + "-" + rel.version)
	archive := f.archive(rel, daemon)
	carrier := update.BuildCarrier(archive)
	signer, err := updatesign.NewSigner(rel.signedBy, updatesign.NewAuditLog(filepath.Join(f.dir, "audit.jsonl")))
	if err != nil {
		f.t.Fatal(err)
	}
	now := time.Now().UTC()
	doc := map[string]any{
		"schema": update.ManifestSchema, "update_id": fmt.Sprintf("cli-bundle-release-%s-%s-%s", rel.platform, rel.arch, rel.version),
		"version": rel.version, "sequence": rel.sequence, "channel": "release",
		"created_at": now.Add(-time.Hour).Format(time.RFC3339), "expires_at": now.Add(24 * time.Hour).Format(time.RFC3339),
		"target": map[string]any{"platform": rel.platform, "arch": rel.arch, "kind": "cli-bundle"},
		"bundle": map[string]any{"hash": e2eSum(archive), "size": int64(len(archive)), "format": "tar.gz"},
		"wasm":   map[string]any{"hash": e2eSum(carrier)},
		"signing": map[string]any{"key_id": signer.KeyID(), "algorithm": update.UpdateSignatureAlgorithm,
			"public_key": signer.PublicKeyB64(), "statement_domain": sigdomain.DomainUpdateManifestV1},
	}
	unsigned, _ := json.Marshal(doc)
	result, err := signer.Sign(updatesign.Request{Manifest: unsigned, Requester: "e2e"})
	if err != nil {
		f.t.Fatal(err)
	}
	doc["signing"].(map[string]any)["signature"] = result.SignatureB64
	manifest, _ := json.Marshal(doc)

	lane := fmt.Sprintf("/updates/cli-bundle/release/%s/%s", rel.platform, rel.arch)
	versionPath := lane + "/" + rel.version
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[versionPath+"/manifest.json"] = manifest
	f.files[versionPath+"/update.wasm"] = carrier
	key := indexKey
	indexLane := "/updates/cli-bundle/release/" + key
	kept := f.entries[key][:0]
	for _, entry := range f.entries[key] {
		if entry.Version != rel.version {
			kept = append(kept, entry)
		}
	}
	f.entries[key] = append(kept, update.ProviderFeedUpdate{
		UpdateID: doc["update_id"].(string), Version: rel.version, Sequence: rel.sequence, Channel: "release",
		Target:    update.ManifestTarget{Platform: rel.platform, Arch: rel.arch, Kind: "cli-bundle"},
		ExpiresAt: doc["expires_at"].(string), ManifestURL: f.srv.URL + versionPath + "/manifest.json", CarrierURL: f.srv.URL + versionPath + "/update.wasm",
		BundleHash: e2eSum(archive), BundleSize: int64(len(archive)), WasmHash: e2eSum(carrier), WasmSize: int64(len(carrier)),
	})
	index, _ := json.Marshal(update.ProviderFeed{Schema: update.ProviderFeedSchema, GeneratedAt: now.Format(time.RFC3339), FeedBaseURL: f.base, Updates: f.entries[key]})
	f.files[indexLane+"/index.json"] = index
}

// e2eNode is one throwaway node: a bundle, its fixture daemon and its lane.
type e2eNode struct {
	t               *testing.T
	name            string
	platform, arch  string
	initialVersion  string
	paths           update.Paths
	events          string
	addr            string
	roots           update.TrustedRoots
	feed            *e2eFeed
	helperBin       string
	rolloutWindow   time.Duration
	lockWait        time.Duration
	checkInterval   time.Duration
	handoffTimeout  time.Duration
	shutdownDelayMs int
	alerts          *ops.Registry

	daemon     *exec.Cmd
	cancelLane context.CancelFunc
	lane       *UpdateSignalSubscriber
}

func newE2ENode(t *testing.T, feed *e2eFeed, name, platform, arch string, roots update.TrustedRoots, helperBin string) *e2eNode {
	return newE2ENodeVersion(t, feed, name, platform, arch, "1.0.0", roots, helperBin)
}

func newE2ENodeVersion(t *testing.T, feed *e2eFeed, name, platform, arch, initialVersion string, roots update.TrustedRoots, helperBin string) *e2eNode {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	n := &e2eNode{t: t, name: name, platform: platform, arch: arch, initialVersion: initialVersion, feed: feed, roots: roots, helperBin: helperBin,
		paths: update.PathsFor(filepath.Join(dir, "bundle")), events: filepath.Join(dir, "events.jsonl"), alerts: ops.NewRegistry()}
	daemon := feed.build(platform + "-" + arch + "-" + initialVersion)
	if err := os.MkdirAll(filepath.Join(n.paths.Root, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(n.paths.Root, "bin", "spacedatanetwork"), daemon, 0o755); err != nil {
		t.Fatal(err)
	}
	writeE2EJSON(t, filepath.Join(n.paths.Root, "manifest.json"), e2eBundleManifestFor(initialVersion, platform, arch, e2eSum(daemon), feed.base))
	writeE2EJSON(t, n.paths.Trust, roots)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	n.addr = listener.Addr().String()
	_ = listener.Close()
	writeE2EJSON(t, filepath.Join(n.paths.Root, "e2e-fixture.json"), map[string]any{"addr": n.addr, "events": n.events})
	t.Cleanup(n.stop)
	return n
}

func (n *e2eNode) startDaemon() {
	n.t.Helper()
	if n.shutdownDelayMs > 0 {
		writeE2EJSON(n.t, filepath.Join(n.paths.Root, "e2e-fixture.json"), map[string]any{
			"addr": n.addr, "events": n.events, "shutdownDelayMs": n.shutdownDelayMs,
		})
	}
	cmd := exec.Command(filepath.Join(n.paths.Root, "bin", "spacedatanetwork"))
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Start(); err != nil {
		n.t.Fatal(err)
	}
	n.daemon = cmd
	go func() { _ = cmd.Wait() }()
	n.waitIdentity(n.initialVersion, 20*time.Second)
}

// stop ends the lane and every process this node's rolls started (by the pids
// the events file recorded; nothing is stopped by name).
func (n *e2eNode) stop() {
	if n.cancelLane != nil {
		n.cancelLane()
	}
	seen := map[int]bool{}
	for _, ev := range n.eventList() {
		if ev.PID > 0 && !seen[ev.PID] && ev.Event == "started" {
			seen[ev.PID] = true
			if p, err := os.FindProcess(ev.PID); err == nil {
				_ = p.Signal(syscall.SIGTERM)
			}
		}
	}
}

type e2eEventLine struct {
	Event   string    `json:"event"`
	PID     int       `json:"pid"`
	At      time.Time `json:"at"`
	Version string    `json:"version"`
	Args    []string  `json:"args"`
}

func (n *e2eNode) eventList() []e2eEventLine {
	raw, _ := os.ReadFile(n.events)
	var out []e2eEventLine
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var ev e2eEventLine
		if json.Unmarshal([]byte(line), &ev) == nil && ev.Event != "" {
			out = append(out, ev)
		}
	}
	return out
}

func (n *e2eNode) identityVersion() string {
	resp, err := http.Get("http://" + n.addr + "/api/v1/id")
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	var id update.Identity
	_ = json.NewDecoder(resp.Body).Decode(&id)
	return id.BundleVersion
}

func (n *e2eNode) waitIdentity(version string, within time.Duration) {
	n.t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if n.identityVersion() == version {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	n.t.Fatalf("%s: the daemon did not report version %s within %s (reports %q)\nledger: %v\nhelper log:\n%s",
		n.name, version, within, n.identityVersion(), n.ledgerActions(), n.helperLog())
}

func (n *e2eNode) helperLog() string {
	raw, _ := os.ReadFile(filepath.Join(n.paths.Updates, "helper", "self-upgrade.log"))
	return string(raw)
}

func (n *e2eNode) ledger() []update.DeployLedgerEntry {
	raw, _ := os.ReadFile(filepath.Join(n.paths.Root, "deploy-ledger.jsonl"))
	var out []update.DeployLedgerEntry
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var e update.DeployLedgerEntry
		if json.Unmarshal([]byte(line), &e) == nil && e.Action != "" {
			out = append(out, e)
		}
	}
	return out
}

func (n *e2eNode) ledgerActions() []string {
	var out []string
	for _, e := range n.ledger() {
		out = append(out, e.Action)
	}
	return out
}

// startLane starts the node's feed check, as the daemon does at start.
func (n *e2eNode) startLane() {
	n.t.Helper()
	if n.cancelLane != nil {
		n.cancelLane()
	}
	roots, err := update.LoadTrustRoots(n.paths)
	if err != nil {
		n.t.Fatal(err)
	}
	lane, err := NewUpdateSignalSubscriber(UpdateSignalSubscriberDeps{
		CheckInterval: n.checkInterval, CheckDelay: time.Second,
		Subscriber: e2eFixtureTopic{}, Topic: "/sdn/updates/v1/release", Paths: n.paths, TrustedRoots: roots,
		Channel: "release", FeedBaseURL: n.feed.base, Kind: "cli-bundle", AdminURL: "http://" + n.addr,
		HealthTimeout: 30 * time.Second, HandoffTimeout: n.handoffTimeout, RolloutWindow: n.rolloutWindow,
		PeerID: n.name, Client: n.feed.srv.Client(), Alerts: n.alerts,
		Platform: n.platform, Arch: n.arch, LockWait: n.lockWait, PrewarmTimeout: time.Minute,
		ConfigPath: filepath.Join(n.paths.Root, "e2e-fixture.json"), PrewarmFlows: []string{"flow-a", "flow-b"},
		Launch: func(p update.Paths, o update.SelfUpgradeOptions) (*update.SelfUpgradeLaunch, error) {
			o.SourceExecutable = n.helperBin
			return update.LaunchSelfUpgrade(p, o)
		},
	})
	if err != nil {
		n.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	n.lane, n.cancelLane = lane, cancel
	go func() { _ = lane.Run(ctx) }()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		lane.mu.Lock()
		ready := lane.runCtx != nil
		lane.mu.Unlock()
		if ready {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	n.t.Fatal("the lane did not start")
}

// waitRoll waits for the helper's RELEASE of the update, which ends a roll.
func (n *e2eNode) waitRoll(updateID string, within time.Duration) {
	n.t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		for _, e := range n.ledger() {
			if e.Action == "release" && e.UpdateID == updateID {
				return
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	n.t.Fatalf("%s: no RELEASE for %s within %s; ledger %v\nhelper log:\n%s", n.name, updateID, within, n.ledgerActions(), n.helperLog())
}

func writeE2EJSON(t *testing.T, path string, v any) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

func e2eKey(t *testing.T) (seed []byte, root update.TrustedRoots) {
	seed = make([]byte, pqcrypto.MLDSASeedSize)
	if _, err := rand.Read(seed); err != nil {
		t.Fatal(err)
	}
	pub, err := pqcrypto.MLDSA65PublicKey(seed)
	if err != nil {
		t.Fatal(err)
	}
	spki, err := pqcrypto.MarshalMLDSASPKI(pub)
	if err != nil {
		t.Fatal(err)
	}
	return seed, update.TrustedRoots{update.RootKeyID(pub): base64.StdEncoding.EncodeToString(spki)}
}

// requireRollOrder is the roll's ledger: every line the roll writes, in order,
// all of them the feed check's.
func requireRollOrder(t *testing.T, n *e2eNode, updateID string) {
	t.Helper()
	want := []string{"acquire", "prewarm", "stop-requested", "apply", "restart", "health-passed", "release"}
	var got []string
	for _, e := range n.ledger() {
		if e.UpdateID != updateID && e.UpdateID != "" {
			continue
		}
		got = append(got, e.Action)
		if (e.Action == "acquire" || e.Action == "prewarm" || e.Action == "apply" || e.Action == "release") && e.Trigger != "feed-check" {
			t.Fatalf("%s: ledger line %s has trigger %q, want feed-check", n.name, e.Action, e.Trigger)
		}
		if e.Action == "apply" && !strings.HasPrefix(e.LockHolder, "feed-check ") {
			t.Fatalf("%s: the APPLY line names lock holder %q, want feed-check", n.name, e.LockHolder)
		}
	}
	at := 0
	for _, g := range got {
		if at < len(want) && g == want[at] {
			at++
		}
	}
	if at != len(want) {
		t.Fatalf("%s: the roll's ledger lines %v do not contain %v in order", n.name, got, want)
	}
}

func requirePrewarmBeforeStop(t *testing.T, n *e2eNode) {
	t.Helper()
	var prewarm, shutdown time.Time
	for _, ev := range n.eventList() {
		switch ev.Event {
		case "prewarm":
			prewarm = ev.At
			joined := strings.Join(ev.Args, " ")
			if !strings.Contains(joined, "/updates/incoming/") || !strings.Contains(joined, " -c ") || !strings.Contains(joined, "--flow flow-a --flow flow-b") {
				t.Fatalf("%s: the prewarm ran with %v, want the NEW build (under updates/incoming), the node's config and its mounted flows", n.name, ev.Args)
			}
		case "shutdown":
			shutdown = ev.At
		}
	}
	if prewarm.IsZero() || shutdown.IsZero() || !prewarm.Before(shutdown) {
		t.Fatalf("%s: the new build's prewarm (%v) did not run before the daemon stopped (%v)", n.name, prewarm, shutdown)
	}
}

func TestUpdateChannelE2E(t *testing.T) {
	if os.Getenv("SDN_E2E_UPDATE_CHANNEL") != "1" {
		t.Skip("set SDN_E2E_UPDATE_CHANNEL=1 (cmd/update-channel-e2e/run.sh builds what it needs)")
	}
	helperBin, fixtureBin := os.Getenv("SDN_E2E_HELPER_BIN"), os.Getenv("SDN_E2E_FIXTURE_BIN")
	if helperBin == "" || fixtureBin == "" {
		t.Fatal("SDN_E2E_HELPER_BIN and SDN_E2E_FIXTURE_BIN are required")
	}
	work, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// One box has one deploy lock and one operator ledger; both nodes share this
	// one, in the throwaway dir and never /run.
	lockPath := filepath.Join(work, "sdn-deploy.lock")
	t.Setenv(update.DeployLockEnv, lockPath)
	t.Setenv(update.DeployLedgerEnv, filepath.Join(work, "sdn-deploy-lock.ledger"))

	fixture, err := os.ReadFile(fixtureBin)
	if err != nil {
		t.Fatal(err)
	}
	trusted, roots := e2eKey(t)
	stranger, _ := e2eKey(t)
	feed := newE2EFeed(t, work, fixture)
	started := time.Now()
	mark := func(label string) {
		t.Logf("E2E %-14s done at +%s", label, time.Since(started).Round(100*time.Millisecond))
	}

	mac := newE2ENode(t, feed, "mac", "darwin", "arm64", roots, helperBin)
	mac.checkInterval, mac.lockWait = 2*time.Second, 90*time.Second
	// A second Mac node: a 600 s rollout window and a lock wait bounded at 3 s.
	mac2 := newE2ENode(t, feed, "mac-2", "darwin", "arm64", roots, helperBin)
	mac2.rolloutWindow, mac2.lockWait = 600*time.Second, 3*time.Second
	// A linux/amd64 node takes only linux builds; no daemon: it ignores the darwin entry.
	linux := newE2ENode(t, feed, "linux", "linux", "amd64", roots, helperBin)
	linux.lockWait = 3 * time.Second
	mac.startDaemon()
	mac2.startDaemon()

	// The feed's decoys: a linux build in the darwin index and a darwin build in
	// the linux index, both at a higher sequence than anything real.
	feed.publishInto(e2eRelease{"linux", "amd64", "9.9.9-decoy", 99, trusted}, "darwin/arm64")
	feed.publishInto(e2eRelease{"darwin", "arm64", "9.9.9-decoy", 98, trusted}, "linux/amd64")

	// BAD SIGNATURE: v2 signed by a key the bundle does not trust.
	t.Run("bad-signature", func(t *testing.T) {
		feed.publish(e2eRelease{"darwin", "arm64", "2.0.0", 2, stranger})
		mac.startLane()
		status, ok := mac.lane.CheckNow()
		if !ok {
			t.Fatalf("check-now did not start: %+v", status)
		}
		final := waitCheck(t, mac, 30*time.Second)
		if final.Result != "failed" || !strings.Contains(final.Detail, "untrusted") {
			t.Fatalf("a release signed by an untrusted key: check result %+v, want a refusal naming the key", final)
		}
		for _, action := range mac.ledgerActions() {
			if action == "acquire" {
				t.Fatalf("the refused release took the deploy lock: %v", mac.ledgerActions())
			}
		}
		if _, err := os.Stat(lockPath); err == nil {
			t.Fatal("the deploy lock exists after a refusal")
		}
		if mac.identityVersion() != "1.0.0" {
			t.Fatalf("the mac node runs %q after a refused release", mac.identityVersion())
		}
	})
	mark("bad-signature")

	// ROLL through the periodic feed check.
	t.Run("roll", func(t *testing.T) {
		mac.cancelLane()
		feed.publish(e2eRelease{"darwin", "arm64", "2.0.0", 2, trusted}) // republished, signed properly
		mac.startLane()                                                  // periodic checks: no check-now
		mac.waitRoll("cli-bundle-release-darwin-arm64-2.0.0", 120*time.Second)
		mac.waitIdentity("2.0.0", 30*time.Second)
		requireRollOrder(t, mac, "cli-bundle-release-darwin-arm64-2.0.0")
		requirePrewarmBeforeStop(t, mac)
		if _, err := os.Stat(lockPath); err == nil {
			t.Fatal("the deploy lock is still held after the roll")
		}
		mirror, _ := os.ReadFile(filepath.Join(work, "sdn-deploy-lock.ledger"))
		for _, want := range []string{"ACQUIRE ", "APPLY ", "HEALTH-PASSED ", "RELEASE ", "trigger=feed-check", `lock_holder="feed-check `} {
			if !strings.Contains(string(mirror), want) {
				t.Fatalf("the operator ledger lacks %q:\n%s", want, mirror)
			}
		}
		if state, err := update.LoadState(mac.paths); err != nil || state.Sequence != 2 {
			t.Fatalf("mac state %+v (%v): want sequence 2, not the linux decoy's", state, err)
		}
	})
	mark("roll")

	// LOCK: a fake deploy holds the lock; the install waits, then applies.
	t.Run("lock", func(t *testing.T) {
		mac.cancelLane()
		if err := os.WriteFile(lockPath, []byte("holder=fake-deploy issue=1 action=a-real-deploy\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		feed.publish(e2eRelease{"darwin", "arm64", "3.0.0", 3, trusted})
		mac.startLane()
		if _, ok := mac.lane.CheckNow(); !ok {
			t.Fatal("check-now did not start")
		}
		time.Sleep(6 * time.Second)
		if v := mac.identityVersion(); v != "2.0.0" {
			t.Fatalf("with the lock held by another deploy the daemon runs %q, want 2.0.0 untouched", v)
		}
		for _, e := range mac.ledger() {
			if e.UpdateID == "cli-bundle-release-darwin-arm64-3.0.0" {
				t.Fatalf("the install wrote ledger line %s while another deploy held the lock", e.Action)
			}
		}
		if raw, _ := os.ReadFile(lockPath); !strings.Contains(string(raw), "fake-deploy") {
			t.Fatalf("the fake deploy's lock was disturbed: %q", raw)
		}
		released := time.Now()
		_ = os.Remove(lockPath) // the fake deploy ends
		mac.waitRoll("cli-bundle-release-darwin-arm64-3.0.0", 120*time.Second)
		mac.waitIdentity("3.0.0", 30*time.Second)
		t.Logf("applied %s after the fake deploy released the lock", time.Since(released).Round(100*time.Millisecond))
		requirePrewarmBeforeStop(t, mac)
	})
	mark("lock")

	// LOCK BOUNDED, then CHECK-NOW with a 600 s rollout window, on the second Mac node.
	t.Run("check-now", func(t *testing.T) {
		if err := os.WriteFile(lockPath, []byte("holder=fake-deploy issue=1 action=a-real-deploy\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		mac2.startLane()
		if _, ok := mac2.lane.CheckNow(); !ok {
			t.Fatal("check-now did not start")
		}
		final := waitCheck(t, mac2, 30*time.Second)
		if final.Result != "deferred" || !strings.Contains(final.Detail, "deploy lock") {
			t.Fatalf("a bounded wait on a held lock: %+v, want deferred", final)
		}
		if mac2.identityVersion() != "1.0.0" {
			t.Fatalf("mac-2 runs %q after a deferred install", mac2.identityVersion())
		}
		_ = os.Remove(lockPath)
		began := time.Now()
		if _, ok := mac2.lane.CheckNow(); !ok {
			t.Fatal("check-now did not start")
		}
		mac2.waitRoll("cli-bundle-release-darwin-arm64-3.0.0", 90*time.Second)
		mac2.waitIdentity("3.0.0", 30*time.Second)
		t.Logf("check-now applied in %s with a %s rollout window", time.Since(began).Round(100*time.Millisecond), mac2.rolloutWindow)
		requireRollOrder(t, mac2, "cli-bundle-release-darwin-arm64-3.0.0")
		requirePrewarmBeforeStop(t, mac2)
	})
	mark("check-now")

	// PLATFORMS: the Macs took darwin builds, never the linux decoy (sequence 99);
	// the linux node, whose index lists only a darwin build, finds nothing to take.
	t.Run("platforms", func(t *testing.T) {
		for _, n := range []*e2eNode{mac, mac2} {
			state, err := update.LoadState(n.paths)
			if err != nil || state.Sequence >= 90 || !strings.Contains(state.UpdateID, "darwin-arm64") {
				t.Fatalf("%s took %+v (%v): a build for another platform", n.name, state, err)
			}
		}
		linux.startLane()
		if _, ok := linux.lane.CheckNow(); !ok {
			t.Fatal("check-now did not start")
		}
		final := waitCheck(t, linux, 30*time.Second)
		if final.Result != "current" {
			t.Fatalf("the linux node's check: %+v, want current (the darwin entry is not its own)", final)
		}
		if entries, _ := os.ReadDir(linux.paths.Staged); len(entries) != 0 {
			t.Fatalf("the linux node staged %d build(s) from a darwin entry", len(entries))
		}
		if actions := linux.ledgerActions(); len(actions) != 0 {
			t.Fatalf("the linux node wrote ledger lines %v for a darwin entry", actions)
		}
	})
	mark("platforms")

	// SEED AND NO DOWNGRADE (stack #3165): a bundle running 2.0.0 with no
	// updates/state.json (sequence 0) must never accept an older version (1.2.1)
	// or reinstall 2.0.0 over itself, even if fetching 2.0.0's manifest returns
	// HTTP 521; and it seeds updates/state.json from its own signed manifest
	// (both local at first start and online from the feed).
	t.Run("seed-and-no-downgrade", func(t *testing.T) {
		seedFeed := newE2EFeed(t, work, fixture)
		seedFeed.publish(e2eRelease{"darwin", "arm64", "1.2.1", 113, trusted})
		seedFeed.publish(e2eRelease{"darwin", "arm64", "2.0.0", 136, trusted})

		// (a) Local signed manifest in updates/installed-manifest.json seeds sequence at first start.
		localNode := newE2ENodeVersion(t, seedFeed, "seed-local", "darwin", "arm64", "2.0.0", roots, helperBin)
		seedFeed.mu.Lock()
		manifest200 := append([]byte(nil), seedFeed.files["/updates/cli-bundle/release/darwin/arm64/2.0.0/manifest.json"]...)
		seedFeed.mu.Unlock()
		if err := os.MkdirAll(localNode.paths.Updates, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(localNode.paths.Updates, "installed-manifest.json"), manifest200, 0o644); err != nil {
			t.Fatal(err)
		}
		localNode.startLane()
		if state, err := update.LoadState(localNode.paths); err != nil || state.Sequence != 136 || state.Version != "2.0.0" {
			t.Fatalf("local signed manifest did not seed sequence 136 at first start: state=%+v err=%v", state, err)
		}
		if _, ok := localNode.lane.CheckNow(); !ok {
			t.Fatal("seed-local check-now did not start")
		}
		if final := waitCheck(t, localNode, 20*time.Second); final.Result != "current" {
			t.Fatalf("seed-local check-now = %+v, want current", final)
		}
		if len(localNode.ledgerActions()) != 0 {
			t.Fatalf("seed-local wrote unexpected ledger actions: %v", localNode.ledgerActions())
		}

		// (b) Fresh bundle with no updates/state.json and no local manifest:
		// simulate HTTP 521 on 2.0.0/manifest.json (css-tiangong scenario) -> must NOT fall back to 1.2.1.
		freshNode := newE2ENodeVersion(t, seedFeed, "seed-fresh", "darwin", "arm64", "2.0.0", roots, helperBin)
		seedFeed.mu.Lock()
		seedFeed.status["/updates/cli-bundle/release/darwin/arm64/2.0.0/manifest.json"] = 521
		seedFeed.mu.Unlock()
		freshNode.startLane()
		if _, ok := freshNode.lane.CheckNow(); !ok {
			t.Fatal("seed-fresh 521 check-now did not start")
		}
		if final := waitCheck(t, freshNode, 20*time.Second); final.Result != "feed-unreachable" || !strings.Contains(final.Detail, "521") {
			t.Fatalf("seed-fresh under 521 = %+v, want feed-unreachable naming 521 (never downgrade to 1.2.1)", final)
		}
		if pending, _ := update.ReadPending(freshNode.paths); pending != nil {
			t.Fatalf("seed-fresh scheduled a pending update during 521: %+v", pending)
		}
		if entries, _ := os.ReadDir(freshNode.paths.Staged); len(entries) != 0 {
			t.Fatalf("seed-fresh staged %d build(s) during 521", len(entries))
		}

		// Clear 521 -> check-now seeds sequence 136 from 2.0.0's signed manifest,
		// does not reinstall 2.0.0 over itself, and reports current.
		seedFeed.mu.Lock()
		delete(seedFeed.status, "/updates/cli-bundle/release/darwin/arm64/2.0.0/manifest.json")
		seedFeed.mu.Unlock()
		if _, ok := freshNode.lane.CheckNow(); !ok {
			t.Fatal("seed-fresh recovery check-now did not start")
		}
		if final := waitCheck(t, freshNode, 20*time.Second); final.Result != "current" {
			t.Fatalf("seed-fresh recovery check-now = %+v, want current", final)
		}
		if state, err := update.LoadState(freshNode.paths); err != nil || state.Sequence != 136 || state.Version != "2.0.0" {
			t.Fatalf("seed-fresh did not seed sequence 136 from feed manifest: state=%+v err=%v", state, err)
		}
		if len(freshNode.ledgerActions()) != 0 {
			t.Fatalf("seed-fresh reinstalled over itself or downgraded: %v", freshNode.ledgerActions())
		}

		// Even with a higher sequence (200), an older version (1.2.1) is refused by both feed selection and signal verification.
		seedFeed.publish(e2eRelease{"darwin", "arm64", "1.2.1", 200, trusted})
		if _, ok := freshNode.lane.CheckNow(); !ok {
			t.Fatal("seed-fresh downgrade-guard check-now did not start")
		}
		if final := waitCheck(t, freshNode, 20*time.Second); final.Result != "current" {
			t.Fatalf("seed-fresh accepted older version 1.2.1 at higher sequence 200: %+v", final)
		}
	})
	mark("seed-and-no-downgrade")

	// SLOW HELPER PROGRESS + ALERT CLEAR (stack #3165 sibling finding):
	// A helper working past handoffTimeout (daemon shutdown takes 5.5 s against
	// a 3 s handoffTimeout) signals progress via updates/helper/progress.json,
	// so the daemon neither raises update_failed nor releases the lock early;
	// and a successful apply clears any prior update_failed alert and
	// updates/handoff-failure.json.
	t.Run("slow-helper-and-alert-clear", func(t *testing.T) {
		slowNode := newE2ENode(t, feed, "slow-helper", "darwin", "arm64", roots, helperBin)
		slowNode.lockWait = 30 * time.Second
		slowNode.handoffTimeout = 5 * time.Second
		slowNode.shutdownDelayMs = 8000
		slowNode.startDaemon()

		feed.publish(e2eRelease{"darwin", "arm64", "4.0.0", 4, trusted})
		targetID := "cli-bundle-release-darwin-arm64-4.0.0"
		// Seed a prior hand-off failure from an earlier attempt to prove
		// successful apply clears both the durable record and the OPS alert.
		if _, err := update.RecordHandoffFailure(slowNode.paths, targetID, "prior attempt timed out", time.Now().Add(-time.Minute)); err != nil {
			t.Fatal(err)
		}
		slowNode.startLane()
		// Confirm the prior failure alert was restored before the retry.
		foundPrior := false
		for _, a := range slowNode.alerts.Active() {
			if a.Kind == ops.KindUpdateFailed && a.Subject == targetID {
				foundPrior = true
			}
		}
		if !foundPrior {
			t.Fatalf("prior hand-off failure alert was not active before retry: %+v", slowNode.alerts.Active())
		}

		if _, ok := slowNode.lane.CheckNow(); !ok {
			t.Fatal("slow-helper check-now did not start")
		}
		slowNode.waitRoll(targetID, 90*time.Second)
		slowNode.waitIdentity("4.0.0", 30*time.Second)
		requireRollOrder(t, slowNode, targetID)
		for _, entry := range slowNode.ledger() {
			if entry.Action == "handoff-failed" {
				t.Fatalf("working helper triggered false handoff-failed: %+v", entry)
			}
		}
		if rec, err := update.LoadHandoffFailure(slowNode.paths); err != nil || rec != nil {
			t.Fatalf("updates/handoff-failure.json was not cleared after successful apply: rec=%+v err=%v", rec, err)
		}
		slowNode.lane.restoreFailedAlerts()
		for _, a := range slowNode.alerts.Active() {
			if a.Kind == ops.KindUpdateFailed {
				t.Fatalf("update_failed alert remained active after successful apply: %+v", a)
			}
		}

		// Also prove that a stale handoff-failure.json written right before
		// restart for an already-applied update is cleared on boot without
		// raising update_failed.
		if _, err := update.RecordHandoffFailure(slowNode.paths, targetID, "raced before stop", time.Now()); err != nil {
			t.Fatal(err)
		}
		slowNode.lane.restoreHandoffFailure()
		if rec, err := update.LoadHandoffFailure(slowNode.paths); err != nil || rec != nil {
			t.Fatalf("stale handoff-failure.json for applied update was not cleared on restore: rec=%+v err=%v", rec, err)
		}
		for _, a := range slowNode.alerts.Active() {
			if a.Kind == ops.KindUpdateFailed {
				t.Fatalf("stale handoff-failure.json raised update_failed for already-applied update: %+v", a)
			}
		}
	})
	mark("slow-helper-and-alert-clear")

	fmt.Printf("UPDATE-CHANNEL-E2E PASS in %s\n", time.Since(started).Round(time.Second))
}

func waitCheck(t *testing.T, n *e2eNode, within time.Duration) FeedCheckStatus {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if s := n.lane.FeedCheckStatus(); s.State == "idle" && s.Result != "" && s.Trigger == "check-now" {
			return s
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("%s: the check did not finish within %s: %+v", n.name, within, n.lane.FeedCheckStatus())
	return FeedCheckStatus{}
}
