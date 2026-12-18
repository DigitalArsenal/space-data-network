package main

// THE UPDATE CHANNEL, END TO END, ON REAL DAEMONS (stack issue 670).
//
// The helper tests in update_cli_test.go run a fixture daemon. This one runs
// the node itself: three real builds of ./cmd/spacedatanetwork, a real bundle,
// a signed HTTPS feed, and `spacedatanetwork update install` exactly as an
// operator types it, with a real daemon answering on loopback so the install
// goes through the helper (stop, swap, restart, gate on /api/v1/ready, revert).
//
//	pass       v1 -> v2: /api/v1/id reports v2's bundle_version and
//	           build_sha256, state.json has v2's sequence, nothing is
//	           quarantined, and the ledger shows health-passed.
//	unhealthy  v2 -> v3, a build whose /api/v1/ready answers 503 for good
//	           (-tags sdn_e2e_not_ready): the helper reports "rolled back to"
//	           v2, v2 runs again, and v3 is quarantined under updates/failed/.
//	wrong key  v4 signed by a key the bundle does not trust: refused with
//	           "untrusted update signing key" before anything is staged.
//
// Gated: SDN_E2E_REAL_DAEMON=1. Linux only: the CLI fetches the feed with the
// system roots, and the test makes it trust the feed's certificate through
// SSL_CERT_FILE, which Go ignores on macOS. CI runs it in the ci.yml job
// "Update channel E2E (real daemon)". SDN_E2E_REAL_DAEMON_BIN_DIR may name a
// directory holding prebuilt spacedatanetwork-v1, -v2 and -v3 (v3 built with
// -tags sdn_e2e_not_ready); otherwise the test builds them through
// scripts/go-with-wasmedge.sh, which needs WASMEDGE_DIR.
//
// Every key is a throwaway generated here. The feed and the admin API are on
// loopback and the daemons dial no peer (writeRealDaemonConfig;
// requireIsolatedConfig refuses, before any daemon starts, a config whose
// bootstrap list would fall back to the built-in peers, and requireIsolated
// checks every daemon's log, the helper-started ones included). The daemon's
// own bond attestation still queries the public chain services it always does.
//
// Also asserted: `update install` hands the helper the node's
// update.health_timeout_seconds (the helper's argv, and how long v3's gate
// waited), and every helper and daemon the test caused is stopped at the end,
// however it ends.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	libp2p "github.com/libp2p/go-libp2p"
	ps "github.com/libp2p/go-libp2p-pubsub"
	ma "github.com/multiformats/go-multiaddr"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	libp2pcrypto "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/spacedatanetwork/sdn-server/internal/bootstrap"
	"github.com/spacedatanetwork/sdn-server/internal/config"
	"github.com/spacedatanetwork/sdn-server/internal/keys"
	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
	"github.com/spacedatanetwork/sdn-server/internal/sigdomain"
	"github.com/spacedatanetwork/sdn-server/internal/update"
	"github.com/spacedatanetwork/sdn-server/internal/updatesign"
	walletwasm "github.com/spacedatanetwork/sdn-server/internal/wasm"
)

const (
	realE2EEnv       = "SDN_E2E_REAL_DAEMON"
	realE2EBinDirEnv = "SDN_E2E_REAL_DAEMON_BIN_DIR"
	realE2EChannel   = "release"
)

// realBuild is one build of the node and the update that ships it.
type realBuild struct {
	template string
	name     string
	version  string
	updateID string
	sequence int64
	path     string
	sha      string
}

func TestUpdateChannelRealDaemonE2E(t *testing.T) {
	if os.Getenv(realE2EEnv) != "1" {
		t.Skip("set SDN_E2E_REAL_DAEMON=1 to run the update channel against real daemons (Linux)")
	}
	if runtime.GOOS != "linux" {
		t.Skipf("Linux only: the CLI trusts the test feed through SSL_CERT_FILE, which Go ignores on %s", runtime.GOOS)
	}
	if os.Geteuid() == 0 {
		t.Fatal("real-daemon tests require a non-root user for permission checks and readable artifacts")
	}
	builds := realE2EBuilds(t, filepath.Join(t.TempDir(), "builds"))
	t.Setenv(realE2EBinDirEnv, filepath.Dir(builds[0].path))
	t.Run("feed-recovery", runRealFeedRecovery)
	t.Run("installed-v1.1.9-push", func(t *testing.T) {
		if os.Getenv("SDN_E2E_INSTALLED_BUNDLE") == "" {
			t.Fatal("SDN_E2E_INSTALLED_BUNDLE must name the published 1.1.9 archive; installed receiver proof cannot run")
		}
		runRealPushChannelReceiver(t, true)
	})
	t.Run("rollout-fleet", runRealRolloutFleet)
	t.Run("config-flag-tls", runRealConfigFlagTLS)
	t.Run("fleet-status-guard", runRealFleetStatusGuard)
	t.Run("rollout-signals", runRealRolloutSignals)
	t.Run("rollout-races", runRealRolloutRaces)
	t.Run("pull", func(t *testing.T) { runRealDaemonUpdateChannel(t, installThroughCLI) })
	t.Run("push-catchup-withdrawal-validation", runRealPushChannel)
	t.Run("home-read-only-install", runRealHomeUpdate)

}

// realScenario is one installed bundle, its daemon's config and its feed.
type realScenario struct {
	work, exe, cfg, adminBase, store string
	env                              []string
	paths                            update.Paths
	feed                             *realE2EFeed
	healthSeconds                    int
}

// realInstaller installs the release just published for b, as `update install`
// does, and returns its output file and the install command's error.
type realInstaller func(t *testing.T, s *realScenario, b realBuild, label string) (string, error)

// installThroughCLI is the operator's command: `spacedatanetwork update install`.
func installThroughCLI(t *testing.T, s *realScenario, _ realBuild, label string) (string, error) {
	return runRealCLI(t, s.work, label, s.exe, s.cfg, s.env)
}

func runRealDaemonUpdateChannel(t *testing.T, install realInstaller) {
	healthSeconds := envInt(t, "SDN_E2E_REAL_DAEMON_HEALTH_SECONDS", 180)
	bootBudget := time.Duration(envInt(t, "SDN_E2E_REAL_DAEMON_BOOT_SECONDS", 600)) * time.Second

	work, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	keepRealLogs(t, work)
	builds := realE2EBuilds(t, filepath.Join(work, "builds"))
	v1, v2, v3, v4 := builds[0], builds[1], builds[2], builds[1]
	v4.name, v4.version, v4.updateID, v4.sequence = "v4", "1.1.2-e2e.4", "cli-bundle-release-e2e-4", 400

	// The release key the bundle trusts, and one it does not.
	pub, priv, err := generateE2EReleaseKey()
	if err != nil {
		t.Fatal(err)
	}
	_, strangerPriv, err := generateE2EReleaseKey()
	if err != nil {
		t.Fatal(err)
	}
	feed := newRealE2EFeed(t, work)

	// The installed bundle: v1, its manifest naming the test feed, its roots.
	root := filepath.Join(work, "bundle")
	paths := update.PathsFor(root)
	exe := filepath.Join(root, "bin", "spacedatanetwork")
	copyExecutable(t, v1.path, exe)
	writeE2EJSON(t, filepath.Join(root, "manifest.json"), realBundleManifest(v1, feed.base))
	spki, err := pqcrypto.MarshalMLDSASPKI(pub)
	if err != nil {
		t.Fatal(err)
	}
	writeE2EJSON(t, paths.Trust, update.TrustedRoots{update.RootKeyID(pub): base64.StdEncoding.EncodeToString(spki)})

	home := filepath.Join(work, "home")
	store := filepath.Join(work, "store")
	for _, dir := range []string{home, store} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	adminPort := freeLoopbackPort(t)
	cfg := filepath.Join(work, "config.yaml")
	writeRealDaemonConfig(t, cfg, store, adminPort, freeLoopbackPort(t), freeLoopbackPort(t), healthSeconds)
	adminBase := "http://127.0.0.1:" + strconv.Itoa(adminPort)
	// A Linux node whose account cannot read the machine fingerprint's DMI
	// source refuses its first start without a key password file, and the
	// installers give such a node one. Whether a hosted CI runner is such a
	// host differs from run to run, so these daemons have the file on every
	// host. It is named in their environment, as a service unit names it, and
	// never in this test process's own.
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		t.Fatal(err)
	}
	keyPassword := filepath.Join(work, "key-password")
	if err := os.WriteFile(keyPassword, []byte(hex.EncodeToString(secret)), 0o400); err != nil {
		t.Fatal(err)
	}
	env := append(environWithout("INVOCATION_ID", "SDN_CONFIG", "SDN_UPDATE_TRUST_ROOTS", "HOME", "SSL_CERT_FILE", "SSL_CERT_DIR", config.EnvKeyPassword, config.EnvKeyPasswordFile),
		"HOME="+home, "SSL_CERT_FILE="+feed.certFile, config.EnvKeyPasswordFile+"="+keyPassword)
	// The compiled FlatSQL engine is cached per host (graph/e2e/sdn-node.mjs
	// shares it too): the daemons reuse the runner's cache instead of
	// compiling it again under the throwaway HOME.
	if os.Getenv("XDG_CACHE_HOME") == "" {
		if cache, err := os.UserCacheDir(); err == nil {
			env = append(env, "XDG_CACHE_HOME="+cache)
		}
	}

	tracker := &realDaemonTracker{root: root}
	t.Cleanup(tracker.stopAll)
	s := &realScenario{work: work, exe: exe, cfg: cfg, adminBase: adminBase, store: store, env: env, paths: paths, feed: feed, healthSeconds: healthSeconds}
	healthBudget := time.Duration(healthSeconds) * time.Second
	installed := func(b realBuild, label string) string {
		t.Helper()
		out, err := install(t, s, b, label)
		// Tracked before anything can fail: the helper and every daemon it
		// starts are stopped when the test ends (waitRealHelper keeps adding).
		tracker.addFrom(out)
		if err != nil {
			t.Fatalf("update install (%s): %v\n%s", label, err, readFileString(out))
		}
		if text := readFileString(out); !strings.Contains(text, "helper_started=") {
			t.Fatalf("update install (%s) did not go through the helper; a daemon is running:\n%s", label, text)
		}
		return out
	}

	// Isolation is checked BEFORE any daemon starts, on the config the daemon
	// reads: a fallback to the built-in bootstrap peers would already have
	// dialed production nodes by the time a log said so.
	requireIsolatedConfig(t, cfg)

	// Says in the log whether this host would have refused a node without the
	// key password file (ok, absent or refused).
	t.Logf("machine fingerprint for this account on this host: %s", keys.CheckMachineFingerprint().Status)

	// v1, started by hand like an operator's first run.
	daemonLogs := []string{filepath.Join(work, "daemon-v1.log")}
	v1Log, err := os.Create(daemonLogs[0])
	if err != nil {
		t.Fatal(err)
	}
	defer v1Log.Close()
	daemon := exec.Command(exe, "daemon", "--allow-multi-daemon", "--config", cfg)
	daemon.Dir, daemon.Env, daemon.Stdout, daemon.Stderr = work, env, v1Log, v1Log
	if err := daemon.Start(); err != nil {
		t.Fatal(err)
	}
	tracker.add(daemon.Process.Pid)
	v1Exited := make(chan struct{})
	go func() {
		_ = daemon.Wait()
		close(v1Exited)
	}()
	waitRealReadyOrExit(t, adminBase, bootBudget, filepath.Join(work, "daemon-v1.log"), v1Exited)
	requireIsolated(t, filepath.Join(work, "daemon-v1.log"))
	requireRealIdentity(t, adminBase, v1)

	// PASS: v1 -> v2 through the helper.
	feed.publish(t, v2, priv)
	out := installed(v2, "v2")
	daemonLogs = append(daemonLogs, out)
	requireHelperHealthBudget(t, out, healthBudget)
	waitRealHelper(t, tracker, out, time.Duration(2*healthSeconds)*time.Second+bootBudget)
	// The daemons the helper starts write into its output: none may have
	// reached a bootstrap peer either.
	requireIsolated(t, out)
	requireRealIdentity(t, adminBase, v2)
	if state, err := update.LoadState(paths); err != nil || state.Sequence != v2.sequence || state.UpdateID != v2.updateID {
		t.Fatalf("state after v2 = %+v (%v), want sequence %d update %s", state, err, v2.sequence, v2.updateID)
	}
	if update.HasFailedUpdate(paths, v2.updateID) {
		t.Fatalf("v2 was quarantined:\n%s", readFileString(out))
	}
	if !ledgerHas(t, root, v2.updateID, "health-passed") {
		t.Fatalf("the ledger shows no health-passed for %s: %v\nhelper output:\n%s", v2.updateID, ledgerActions(t, root), readFileString(out))
	}

	// UNHEALTHY: v2 -> v3, never ready. Reverted to v2 and quarantined.
	feed.publish(t, v3, priv)
	out = installed(v3, "v3")
	daemonLogs = append(daemonLogs, out)
	requireHelperHealthBudget(t, out, healthBudget)
	waitRealHelper(t, tracker, out, time.Duration(3*healthSeconds)*time.Second+bootBudget)
	requireIsolated(t, out)
	// The gate gave v3 the configured budget: neither the helper's old bare
	// 60 s nor the 600 s default.
	requireGateWaited(t, root, v3, healthBudget)
	if text := readFileString(out); !strings.Contains(text, "rolled back to "+v2.version) {
		t.Fatalf("the helper did not report a rollback to %s:\n%s", v2.version, text)
	}
	requireRealIdentity(t, adminBase, v2)
	if !update.HasFailedUpdate(paths, v3.updateID) {
		t.Fatalf("v3 was reverted but not quarantined under updates/failed/%s", v3.updateID)
	}
	if !ledgerHas(t, root, v3.updateID, "health-failed") {
		t.Fatalf("the ledger shows no health-failed for %s: %v", v3.updateID, ledgerActions(t, root))
	}
	if state, err := update.LoadState(paths); err != nil || state.Sequence != v2.sequence {
		t.Fatalf("state after the revert = %+v (%v), want v2's sequence %d", state, err, v2.sequence)
	}

	// WRONG KEY: v4 signed by a key the bundle does not trust.
	feed.publish(t, v4, strangerPriv)
	out, err = install(t, s, v4, "v4")
	if err == nil {
		t.Fatalf("update install (v4) succeeded, want a refusal:\n%s", readFileString(out))
	}
	if text := readFileString(out); !strings.Contains(text, "untrusted update signing key") || strings.Contains(text, "helper_pid=") {
		t.Fatalf("a release signed by an untrusted key was not refused before the helper:\n%s", text)
	}
	if _, err := os.Stat(filepath.Join(paths.Staged, v4.updateID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the untrusted release was staged (%v)", err)
	}
	requireRealIdentity(t, adminBase, v2)

	// Once more at the end: the daemons kept logging after their helper exited.
	for _, log := range daemonLogs {
		requireIsolated(t, log)
	}
}

func envInt(t *testing.T, name string, fallback int) int {
	t.Helper()
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		t.Fatalf("%s=%q is not a positive integer", name, raw)
	}
	return n
}

// realE2EBuilds returns v1, v2 and v3 (never ready), prebuilt or built here.
func realE2EBuilds(t *testing.T, dir string) []realBuild {
	t.Helper()
	builds := []realBuild{
		{name: "v1", version: "1.1.2-e2e.1", updateID: "cli-bundle-release-e2e-1", sequence: 100},
		{name: "v2", version: "1.1.2-e2e.2", updateID: "cli-bundle-release-e2e-2", sequence: 200},
		{name: "v3", version: "1.1.2-e2e.3", updateID: "cli-bundle-release-e2e-3", sequence: 300},
	}
	prebuilt := strings.TrimSpace(os.Getenv(realE2EBinDirEnv))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range builds {
		b := &builds[i]
		if prebuilt != "" {
			b.path = filepath.Join(prebuilt, "spacedatanetwork-"+b.name)
		} else {
			b.path = filepath.Join(dir, "spacedatanetwork-"+b.name)
			args := []string{"build", "-o", b.path}
			if b.name == "v3" {
				args = append(args, "-tags", "sdn_e2e_not_ready")
			}
			args = append(args, "./cmd/spacedatanetwork")
			moduleRoot, err := filepath.Abs(filepath.Join("..", ".."))
			if err != nil {
				t.Fatal(err)
			}
			build := exec.Command(filepath.Join(moduleRoot, "..", "scripts", "go-with-wasmedge.sh"), args...)
			build.Dir = moduleRoot
			// The release stamp travels in SDN_GO_LDFLAGS: an -ldflags argument
			// would replace the wrapper's static WasmEdge link line.
			build.Env = append(environWithout("SDN_GO_LDFLAGS"),
				"SDN_GO_LDFLAGS=-X github.com/spacedatanetwork/sdn-server/internal/versioninfo.ReleaseTag=e2e-"+b.name)
			start := time.Now()
			if output, err := build.CombinedOutput(); err != nil {
				t.Fatalf("build %s: %v\n%s", b.name, err, output)
			}
			t.Logf("built %s in %s", b.name, time.Since(start).Round(time.Second))
		}
		b.sha = e2eFileSHA256(b.path)
		if b.sha == "" {
			t.Fatalf("no %s build at %s", b.name, b.path)
		}
	}
	if builds[0].sha == builds[1].sha || builds[1].sha == builds[2].sha {
		t.Fatal("the builds are not distinct binaries")
	}
	return builds
}

func copyExecutable(t *testing.T, src, dst string) {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, data, 0o755); err != nil {
		t.Fatal(err)
	}
}

// realBundleManifest is the manifest.json of a bundle running b, on the
// release channel of the test feed.
func realBundleManifest(b realBuild, feedBase string) map[string]any {
	return map[string]any{
		"schema":    "org.spacedatanetwork.bundle.v1",
		"version":   b.version,
		"channel":   realE2EChannel,
		"signature": "e2e",
		"os":        runtime.GOOS,
		"arch":      runtime.GOARCH,
		"update": map[string]any{
			"feedBaseUrl":   feedBase,
			"pubsubTopic":   "/sdn/updates/v1/" + realE2EChannel,
			"updaterModule": "org.spacedatanetwork.updater",
			"updaterWasm":   "runtime/modules/org.spacedatanetwork.updater.wasm",
		},
		"artifacts": []map[string]any{{"path": "bin/spacedatanetwork", "sha256": b.sha}},
	}
}

// writeRealDaemonConfig is an isolated test node: loopback only, no DHT, relay
// or mDNS, loopback admin without TLS — and NO REAL BOOTSTRAP PEER. An empty
// network.bootstrap falls back to the built-in defaults, which are the
// production SDN nodes and the public IPFS bootstrappers; a configured list
// replaces them. So the list names one throwaway peer on a loopback port
// nothing listens on: the node dials nothing off this machine.
func writeRealDaemonConfig(t *testing.T, path, store string, adminPort, kuboPort, gatewayPort, healthSeconds int) {
	t.Helper()
	nowhere, _, err := libp2pcrypto.GenerateEd25519Key(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	nowhereID, err := peer.IDFromPrivateKey(nowhere)
	if err != nil {
		t.Fatal(err)
	}
	bootstrapAddr := fmt.Sprintf("/ip4/127.0.0.1/tcp/%d/p2p/%s", freeLoopbackPort(t), nowhereID)
	lines := []string{
		"mode: full",
		"network:", "  listen:", "    - /ip4/127.0.0.1/tcp/0", "  bootstrap:", fmt.Sprintf("    - %q", bootstrapAddr), "  edge_relays: []", "  enable_relay: false",
		"storage:", fmt.Sprintf("  path: %q", store), "  max_size: 1GB",
		"peers:", "  strict_mode: false", "  enable_dht: false", "  enable_mdns: false",
		"admin:", "  enabled: true", fmt.Sprintf("  listen_addr: \"127.0.0.1:%d\"", adminPort), "  require_auth: true", "  tls_mode: disabled",
		fmt.Sprintf("  ipfs_api_url: \"http://127.0.0.1:%d\"", kuboPort), fmt.Sprintf("  ipfs_gateway_url: \"http://127.0.0.1:%d\"", gatewayPort),
		"setup:", fmt.Sprintf("  data_path: %q", store),
		// No --health-timeout is passed: `update install` must hand the helper
		// this budget (installHealthTimeout). requireHelperHealthBudget checks
		// the helper's argv, requireGateWaited how long v3's gate waited.
		// rollout_window_seconds 0: these nodes act on an update at once;
		// the rollout subtest sets its own window.
		"update:", "  enabled: true", fmt.Sprintf("  health_timeout_seconds: %d", healthSeconds), "  rollout_window_seconds: 0",
		"",
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
}

const (
	// Non-ephemeral loopback port range for real-daemon tests: well below Linux
	// (32768-60999) and macOS/Windows (49152-65535) ephemeral ranges so outgoing
	// client sockets never race with a port picked for a daemon listener.
	loopbackPortRangeBase = 20000
	loopbackPortRangeSpan = 10000
)

var (
	loopbackPortMu       sync.Mutex
	loopbackPortCursor   int
	loopbackPortReserved = map[int]struct{}{}
)

func freeLoopbackPort(t *testing.T) int {
	t.Helper()
	loopbackPortMu.Lock()
	defer loopbackPortMu.Unlock()
	if loopbackPortCursor == 0 {
		loopbackPortCursor = (os.Getpid() * 131) % loopbackPortRangeSpan
	}
	for tried := 0; tried < loopbackPortRangeSpan; tried++ {
		port := loopbackPortRangeBase + ((loopbackPortCursor + tried) % loopbackPortRangeSpan)
		if _, used := loopbackPortReserved[port]; used {
			continue
		}
		listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			continue
		}
		_ = listener.Close()
		loopbackPortReserved[port] = struct{}{}
		loopbackPortCursor = (loopbackPortCursor + tried + 1) % loopbackPortRangeSpan
		return port
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

// realE2EFeed is an HTTPS update feed on loopback.
type realE2EFeed struct {
	srv      *httptest.Server
	base     string
	certFile string
	dir      string

	requestHook func(http.ResponseWriter, *http.Request) bool
	failIndex   bool
	forward     string
	disk        bool
	mu          sync.Mutex
	files       map[string][]byte
	entries     []update.ProviderFeedUpdate
}

func newRealE2EFeed(t *testing.T, work string) *realE2EFeed {
	t.Helper()
	f := &realE2EFeed{files: map[string][]byte{}, dir: filepath.Join(work, "feed")}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		forward, failIndex, hook := f.forward, f.failIndex, f.requestHook
		f.mu.Unlock()
		if hook != nil && hook(w, r) {
			return
		}
		if failIndex && strings.HasSuffix(r.URL.Path, "/index.json") {
			http.Error(w, "test feed outage", http.StatusServiceUnavailable)
			return
		}
		if forward != "" {
			target, _ := url.Parse(forward)
			httputil.NewSingleHostReverseProxy(target).ServeHTTP(w, r)
			return
		}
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
	f.certFile = filepath.Join(work, "feed-ca.pem")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.srv.Certificate().Raw})
	if err := os.WriteFile(f.certFile, certPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *realE2EFeed) lane() string {
	return "/cli-bundle/" + realE2EChannel + "/" + runtime.GOOS + "/" + runtime.GOARCH
}

// publish wraps b as the release lane does — a bundle archive with no trust/,
// in an inert carrier, under a manifest signed through updatesign (statement
// domain) — and adds it to the index.
func (f *realE2EFeed) publish(t *testing.T, b realBuild, signingKey []byte) {
	t.Helper()
	signer, err := updatesign.NewSigner(signingKey, updatesign.NewAuditLog(filepath.Join(f.dir, "audit.jsonl")))
	if err != nil {
		t.Fatal(err)
	}
	f.publishSigned(t, b, signer, nil)
}

// publishSigned is publish with any updatesign signer, including the explicit
// legacy Ed25519 bridge (Hop 1; with an ML-DSA co-signing key, Hop 2, whose
// trustRoots are signed into the manifest).
func (f *realE2EFeed) publishSigned(t *testing.T, b realBuild, signer *updatesign.Signer, trustRoots update.TrustedRoots) {
	t.Helper()
	archive := realBundleArchive(t, b, f.base)
	carrier := update.BuildCarrier(archive)
	algorithm := update.UpdateSignatureAlgorithm
	if signer.LegacyBridge() {
		algorithm = update.LegacyBridgeAlgorithm
	}
	now := time.Now().UTC()
	doc := map[string]any{
		"schema":     update.ManifestSchema,
		"update_id":  b.updateID,
		"version":    b.version,
		"sequence":   b.sequence,
		"channel":    realE2EChannel,
		"created_at": now.Add(-time.Hour).Format(time.RFC3339),
		"expires_at": now.Add(24 * time.Hour).Format(time.RFC3339),
		"target":     map[string]any{"platform": runtime.GOOS, "arch": runtime.GOARCH, "kind": "cli-bundle"},
		"bundle":     map[string]any{"hash": e2eSHA256(archive), "size": int64(len(archive)), "format": "tar.gz"},
		"wasm":       map[string]any{"hash": e2eSHA256(carrier)},
		"signing": map[string]any{
			"key_id":           signer.KeyID(),
			"algorithm":        algorithm,
			"public_key":       signer.PublicKeyB64(),
			"statement_domain": sigdomain.DomainUpdateManifestV1,
		},
	}
	if trustRoots != nil {
		doc["trust_roots"] = trustRoots
	}
	if id := signer.CoSignKeyID(); id != "" {
		doc["signing"].(map[string]any)["pq_key_id"] = id
		doc["signing"].(map[string]any)["pq_algorithm"] = pqcrypto.AlgMLDSA65
	}
	unsigned, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	result, err := signer.Sign(updatesign.Request{Manifest: unsigned, Requester: "e2e"})
	if err != nil {
		t.Fatalf("sign %s: %v", b.name, err)
	}
	doc["signing"].(map[string]any)["signature"] = result.SignatureB64
	if result.PQSignatureB64 != "" {
		doc["signing"].(map[string]any)["pq_signature"] = result.PQSignatureB64
	}
	manifest, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}

	versionPath := "/updates" + f.lane() + "/" + b.version
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[versionPath+"/manifest.json"] = manifest
	f.files[versionPath+"/update.wasm"] = carrier
	// Republishing replaces the version's index entry along with its files.
	f.entries = slices.DeleteFunc(f.entries, func(entry update.ProviderFeedUpdate) bool { return entry.Version == b.version })
	f.entries = append(f.entries, update.ProviderFeedUpdate{
		UpdateID:    b.updateID,
		Version:     b.version,
		Sequence:    b.sequence,
		Channel:     realE2EChannel,
		Target:      update.ManifestTarget{Platform: runtime.GOOS, Arch: runtime.GOARCH, Kind: "cli-bundle"},
		ExpiresAt:   doc["expires_at"].(string),
		ManifestURL: f.srv.URL + versionPath + "/manifest.json",
		CarrierURL:  f.srv.URL + versionPath + "/update.wasm",
		BundleHash:  e2eSHA256(archive),
		BundleSize:  int64(len(archive)),
		WasmHash:    e2eSHA256(carrier),
		WasmSize:    int64(len(carrier)),
	})
	index, err := json.Marshal(update.ProviderFeed{
		Schema:      update.ProviderFeedSchema,
		GeneratedAt: now.Format(time.RFC3339),
		FeedBaseURL: f.base,
		Updates:     f.entries,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.files["/updates"+f.lane()+"/index.json"] = index
	if f.disk {
		dir := filepath.Join(f.dir, strings.TrimPrefix(f.lane(), "/"), b.version)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for name, raw := range map[string][]byte{"manifest.json": manifest, "update.wasm": carrier, "../index.json": index} {
			if err := os.WriteFile(filepath.Join(dir, name), raw, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// realBundleArchive is the bundle payload for b: a wrapper directory holding
// bin/spacedatanetwork and manifest.json, and no trust/ (a payload carrying
// trust/ is refused by every node).
func realBundleArchive(t *testing.T, b realBuild, feedBase string) []byte {
	t.Helper()
	stage := filepath.Join(t.TempDir(), "spacedatanetwork-"+b.version+"-"+runtime.GOOS+"-"+runtime.GOARCH)
	if b.template != "" {
		command := exec.Command("cp", "-a", b.template, stage)
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("copy full release payload: %v %s", err, output)
		}
		if err := os.RemoveAll(filepath.Join(stage, "trust")); err != nil {
			t.Fatal(err)
		}
		copyExecutable(t, b.path, filepath.Join(stage, "runtime", "sdn", "spacedatanetwork"))
		raw, err := os.ReadFile(filepath.Join(stage, "manifest.json"))
		if err != nil {
			t.Fatal(err)
		}
		var manifest map[string]any
		if err := json.Unmarshal(raw, &manifest); err != nil {
			t.Fatal(err)
		}
		manifest["version"], manifest["channel"] = b.version, realE2EChannel
		manifest["update"].(map[string]any)["feedBaseUrl"] = feedBase
		for _, artifact := range manifest["artifacts"].([]any) {
			item := artifact.(map[string]any)
			if item["path"] == "runtime/sdn/spacedatanetwork" {
				item["sha256"] = b.sha
				info, err := os.Stat(b.path)
				if err != nil {
					t.Fatal(err)
				}
				item["size"] = info.Size()
			}
		}
		writeE2EJSON(t, filepath.Join(stage, "manifest.json"), manifest)
	} else {
		copyExecutable(t, b.path, filepath.Join(stage, "bin", "spacedatanetwork"))
		includeWalletRuntime(t, stage)
		writeE2EJSON(t, filepath.Join(stage, "manifest.json"), realBundleManifest(b, feedBase))
	}
	archive := stage + ".tar.gz"
	tarCmd := exec.Command("tar", "-czf", archive, "-C", filepath.Dir(stage), filepath.Base(stage))
	tarCmd.Env = append(os.Environ(), "COPYFILE_DISABLE=1")
	if output, err := tarCmd.CombinedOutput(); err != nil {
		t.Fatalf("tar %s: %v\n%s", b.name, err, output)
	}
	data, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// runRealCLI runs `update install` and returns its output file, which the
// helper it starts keeps writing to after the command exits.
func runRealCLI(t *testing.T, work, label, exe, cfg string, env []string) (string, error) {
	t.Helper()
	path := filepath.Join(work, "install-"+label+".log")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "update", "install", "--config", cfg)
	// An *os.File, not a buffer: the helper inherits it and writes to it after
	// this command has exited, and a pipe would make Wait wait for the helper.
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = work, env, file, file
	return path, cmd.Run()
}

var (
	helperPIDPattern  = regexp.MustCompile(`helper_pid=(\d+)`)
	restartPIDPattern = regexp.MustCompile(`restart=started pid=(\d+)`)
)

// waitRealHelper waits for the helper named in out to exit. Every daemon the
// helper starts is handed to tracker as soon as the helper names it, so a
// failure anywhere still stops it.
func waitRealHelper(t *testing.T, tracker *realDaemonTracker, out string, budget time.Duration) {
	t.Helper()
	pid := realHelperPID(t, out)
	deadline := time.Now().Add(budget)
	for processAlive(pid) {
		tracker.addFrom(out)
		if time.Now().After(deadline) {
			t.Fatalf("the helper (pid %d) is still running after %s:\n%s", pid, budget, readFileString(out))
		}
		time.Sleep(time.Second)
	}
	tracker.addFrom(out)
	t.Logf("helper %d finished:\n%s", pid, tailString(readFileString(out), 60))
}

func realHelperPID(t *testing.T, out string) int {
	t.Helper()
	match := helperPIDPattern.FindStringSubmatch(readFileString(out))
	if match == nil {
		t.Fatalf("no helper pid in:\n%s", readFileString(out))
	}
	pid, _ := strconv.Atoi(match[1])
	return pid
}

// requireHelperHealthBudget: the helper `update install` started was handed
// the node's update.health_timeout_seconds (no --health-timeout was given to
// install), read from the helper's own argv while it runs (Linux /proc).
func requireHelperHealthBudget(t *testing.T, out string, want time.Duration) {
	t.Helper()
	pid := realHelperPID(t, out)
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		t.Fatalf("read the helper's argv (pid %d): %v\n%s", pid, err, readFileString(out))
	}
	args := strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
	i := slices.Index(args, "--health-timeout")
	if i < 0 || i+1 >= len(args) || args[i+1] != want.String() {
		t.Fatalf("the helper was not handed update.health_timeout_seconds (--health-timeout %s): argv %q", want, args)
	}
}

// requireGateWaited: v3 never becomes ready, so its gate runs out its whole
// budget; the ledger's restart and health-failed times for v3 show how long
// that was. Within [budget-2s, budget+90s]: not the helper's bare 60 s, not
// the 600 s default.
func requireGateWaited(t *testing.T, root string, b realBuild, budget time.Duration) {
	t.Helper()
	var restarted, failed time.Time
	for _, e := range readLedger(t, root) {
		if e.UpdateID != b.updateID {
			continue
		}
		at, err := time.Parse(time.RFC3339, e.RecordedAt)
		if err != nil {
			t.Fatalf("ledger time %q: %v", e.RecordedAt, err)
		}
		if e.Action == "restart" && e.Version == b.version && restarted.IsZero() {
			restarted = at
		}
		if e.Action == "health-failed" && failed.IsZero() {
			failed = at
		}
	}
	if restarted.IsZero() || failed.IsZero() {
		t.Fatalf("the ledger has no restart and health-failed for %s: %v", b.updateID, ledgerActions(t, root))
	}
	waited := failed.Sub(restarted)
	if waited < budget-2*time.Second || waited > budget+90*time.Second {
		t.Fatalf("%s's gate waited %s after its restart, want the configured %s", b.name, waited, budget)
	}
	t.Logf("%s's gate waited %s (budget %s)", b.name, waited, budget)
}

// processAlive: the pid exists and is not a zombie.
func processAlive(pid int) bool {
	if err := syscall.Kill(pid, 0); err != nil {
		return false
	}
	return !strings.HasPrefix(processField(pid, "stat"), "Z")
}

// processField reads one ps field of pid ("stat" or "command"); empty when
// the process is gone.
func processField(pid int, field string) string {
	out, err := exec.Command("ps", "-o", field+"=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func waitRealReady(t *testing.T, base string, budget time.Duration, logPath string) {
	t.Helper()
	waitRealReadyOrExit(t, base, budget, logPath, nil)
}

func waitRealReadyOrExit(t *testing.T, base string, budget time.Duration, logPath string, exited <-chan struct{}) {
	t.Helper()
	if err := pollRealReadyOrExit(base, budget, logPath, exited); err != nil {
		t.Fatal(err)
	}
}

func pollRealReadyOrExit(base string, budget time.Duration, logPath string, exited <-chan struct{}) error {
	deadline := time.Now().Add(budget)
	client := &http.Client{Timeout: time.Second}
	for time.Now().Before(deadline) {
		select {
		case <-exited:
			return fmt.Errorf("the daemon exited before becoming ready:\n%s", tailString(readFileString(logPath), 40))
		default:
		}
		if resp, err := client.Get(base + daemonReadyPath); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		if logPath != "" {
			if logText := readFileString(logPath); strings.Contains(logText, "Admin server error: listen tcp") ||
				strings.Contains(logText, "admin server listen ") {
				return fmt.Errorf("the daemon failed to bind its admin listener:\n%s", tailString(logText, 40))
			}
		}
		select {
		case <-exited:
			return fmt.Errorf("the daemon exited before becoming ready:\n%s", tailString(readFileString(logPath), 40))
		case <-time.After(time.Second):
		}
	}
	return fmt.Errorf("the daemon was not ready within %s:\n%s", budget, tailString(readFileString(logPath), 40))
}

// requireIsolatedConfig fails the test before any daemon starts unless the
// config it will read keeps it on this machine: bootstrap peers that resolve
// without the fallback to the built-in defaults (an empty or invalid list
// falls back to the production nodes), every one of them on loopback, no DHT
// or mDNS, and the admin API on loopback.
func requireIsolatedConfig(t *testing.T, cfgPath string) {
	t.Helper()
	if err := isolatedConfigProblem(cfgPath); err != nil {
		t.Fatalf("the test daemon would not be isolated: %v", err)
	}
}

func isolatedConfigProblem(cfgPath string) error {
	cfg, _, err := config.LoadResolved(cfgPath)
	if err != nil {
		return fmt.Errorf("load its config: %w", err)
	}
	peers, usedFallback, err := bootstrap.ResolveBootstrapPeers(cfg.Network.Bootstrap, cfg.Peers.EnableDHT)
	if err != nil || usedFallback || len(peers) == 0 {
		return fmt.Errorf("its bootstrap list %q falls back to the built-in peers (fallback=%t, err=%v)", cfg.Network.Bootstrap, usedFallback, err)
	}
	for _, p := range peers {
		for _, addr := range p.AddrInfo.Addrs {
			if !strings.HasPrefix(addr.String(), "/ip4/127.") {
				return fmt.Errorf("its bootstrap peer %s is not on loopback (%s)", p.AddrInfo.ID, addr)
			}
		}
	}
	if cfg.Peers.EnableDHT || cfg.Peers.EnableMDNS {
		return fmt.Errorf("it would discover peers (dht=%t mdns=%t)", cfg.Peers.EnableDHT, cfg.Peers.EnableMDNS)
	}
	if !strings.HasPrefix(cfg.Admin.ListenAddr, "127.0.0.1:") {
		return fmt.Errorf("its admin API is not on loopback: %q", cfg.Admin.ListenAddr)
	}
	return nil
}

// Not gated: the config the real-daemon E2E writes passes the isolation check,
// and the check refuses the configs that would reach production peers (an
// empty or unparsable bootstrap list falls back to the built-in defaults).
func TestRealDaemonConfigIsIsolated(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.yaml")
	writeRealDaemonConfig(t, cfg, filepath.Join(dir, "store"), freeLoopbackPort(t), freeLoopbackPort(t), freeLoopbackPort(t), 180)
	if err := isolatedConfigProblem(cfg); err != nil {
		t.Fatalf("the E2E's own config: %v", err)
	}
	written, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	bootstrapLine := regexp.MustCompile(`(?m)^  bootstrap:\n    - "/ip4/127\.0\.0\.1/tcp/\d+/p2p/(\w+)"\n`)
	match := bootstrapLine.FindSubmatch(written)
	if match == nil {
		t.Fatalf("no loopback bootstrap peer in the E2E config:\n%s", written)
	}
	for name, replacement := range map[string]string{
		"empty bootstrap list": "  bootstrap: []\n",
		"no peer id":           "  bootstrap:\n    - \"/ip4/127.0.0.1/tcp/4001\"\n",
		// TEST-NET-1 (RFC 5737): only parsed here, never dialed.
		"a peer off this machine": "  bootstrap:\n    - \"/ip4/192.0.2.10/tcp/4001/p2p/" + string(match[1]) + "\"\n",
	} {
		variant := filepath.Join(dir, strings.ReplaceAll(name, " ", "-")+".yaml")
		if err := os.WriteFile(variant, bootstrapLine.ReplaceAll(written, []byte(replacement)), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := isolatedConfigProblem(variant); err == nil {
			t.Errorf("%s: accepted as isolated", name)
		}
	}
}

// requireIsolated fails the test if a daemon's log shows it fell back to the
// built-in bootstrap peers (production nodes) or connected to one. It backs
// up requireIsolatedConfig, which is what keeps the daemons from dialing.
func requireIsolated(t *testing.T, logPath string) {
	t.Helper()
	text := readFileString(logPath)
	for _, leak := range []string{"falling back to built-in defaults", "Connected to bootstrap peer"} {
		if strings.Contains(text, leak) {
			t.Fatalf("the test daemon is not isolated (%q):\n%s", leak, tailString(text, 40))
		}
	}
}

func requireRealIdentity(t *testing.T, base string, want realBuild) {
	t.Helper()
	identity, err := probeDaemonIdentity(context.Background(), &http.Client{Timeout: 10 * time.Second}, base)
	if err != nil {
		t.Fatalf("/api/v1/id: %v", err)
	}
	if identity.BundleVersion != want.version || identity.BuildSHA256 != want.sha {
		t.Fatalf("/api/v1/id = %s, want %s bundle_version=%s build_sha256=%s", identity, want.name, want.version, want.sha)
	}
}

func readLedger(t *testing.T, root string) []update.DeployLedgerEntry {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, "deploy-ledger.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var entries []update.DeployLedgerEntry
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var entry update.DeployLedgerEntry
		if err := json.Unmarshal([]byte(line), &entry); err == nil {
			entries = append(entries, entry)
		}
	}
	return entries
}

func ledgerHas(t *testing.T, root, updateID, action string) bool {
	t.Helper()
	return slices.ContainsFunc(readLedger(t, root), func(e update.DeployLedgerEntry) bool {
		return e.UpdateID == updateID && e.Action == action
	})
}

func ledgerActions(t *testing.T, root string) []string {
	t.Helper()
	var actions []string
	for _, e := range readLedger(t, root) {
		actions = append(actions, e.UpdateID+":"+e.Action)
	}
	return actions
}

func readFileString(path string) string {
	data, _ := os.ReadFile(path)
	return string(data)
}

func tailString(s string, lines int) string {
	all := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(all) > lines {
		all = all[len(all)-lines:]
	}
	return strings.Join(all, "\n")
}

// realDaemonTracker stops, at the end, every daemon this test started or that
// a helper it ran started — and only those: a pid is signalled only while its
// command line still names this test's bundle.
type realDaemonTracker struct {
	root string
	mu   sync.Mutex
	pids []int
}

func (r *realDaemonTracker) add(pid int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !slices.Contains(r.pids, pid) {
		r.pids = append(r.pids, pid)
	}
}

// addFrom tracks the helper an install output names and every daemon that
// helper started.
func (r *realDaemonTracker) addFrom(out string) {
	text := readFileString(out)
	if m := helperPIDPattern.FindStringSubmatch(text); m != nil {
		if pid, err := strconv.Atoi(m[1]); err == nil {
			r.add(pid)
		}
	}
	for _, m := range restartPIDPattern.FindAllStringSubmatch(text, -1) {
		if pid, err := strconv.Atoi(m[1]); err == nil {
			r.add(pid)
		}
	}
}

func (r *realDaemonTracker) ours(pid int) bool {
	return strings.Contains(processField(pid, "command"), r.root)
}

func (r *realDaemonTracker) stopAll() {
	r.mu.Lock()
	pids := append([]int(nil), r.pids...)
	r.mu.Unlock()
	for _, pid := range pids {
		if processAlive(pid) && r.ours(pid) {
			_ = syscall.Kill(pid, syscall.SIGTERM)
		}
	}
	deadline := time.Now().Add(60 * time.Second)
	for _, pid := range pids {
		for processAlive(pid) && time.Now().Before(deadline) {
			time.Sleep(250 * time.Millisecond)
		}
		if processAlive(pid) && r.ours(pid) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}

// runRealPushChannel drives the sender while the receiving daemon acts autonomously.
func runRealPushChannel(t *testing.T) { runRealPushChannelReceiver(t, false) }

func runRealPushChannelReceiver(t *testing.T, installed bool) {
	start := time.Now()
	defer func() { t.Logf("push channel duration: %s", time.Since(start).Round(time.Second)) }()
	work := t.TempDir()
	keepRealLogs(t, work)
	builds := realE2EBuilds(t, filepath.Join(work, "builds"))
	v1, v2, v3, v4 := builds[0], builds[1], builds[2], builds[1]
	installedBundle := ""
	if installed {
		archive := os.Getenv("SDN_E2E_INSTALLED_BUNDLE")
		expected := map[string]string{
			"amd64": "45127438512c09be90a26991c8463401e596af89eae98a66da96c95c1f253e07",
			"arm64": "b585921e0eca17670833291eec6aba3969160a72eb796cf255553e7ae08cc516",
		}[runtime.GOARCH]
		if expected == "" || e2eFileSHA256(archive) != expected {
			t.Fatal("published 1.1.9 archive does not match its pinned release checksum")
		}
		installedBundle = filepath.Join(work, "published")
		if err := os.MkdirAll(installedBundle, 0o755); err != nil {
			t.Fatal(err)
		}
		if output, err := exec.Command("tar", "-xzf", archive, "-C", installedBundle, "--strip-components=1").CombinedOutput(); err != nil {
			t.Fatalf("extract verified published archive: %v %s", err, output)
		}
		t.Logf("published 1.1.9 linux-%s archive verified sha256=%s", runtime.GOARCH, expected)
		v2.template = installedBundle
	}
	v4.name, v4.version, v4.updateID, v4.sequence = "v4", "1.1.2-e2e.4", "cli-bundle-release-e2e-4", 400
	health := envInt(t, "SDN_E2E_REAL_DAEMON_HEALTH_SECONDS", 180)
	boot := time.Duration(envInt(t, "SDN_E2E_REAL_DAEMON_BOOT_SECONDS", 600)) * time.Second
	var ratchet *installedRatchet
	pub, key, err := generateE2EReleaseKey()
	if err != nil {
		t.Fatal(err)
	}
	_, wrong, err := generateE2EReleaseKey()
	if err != nil {
		t.Fatal(err)
	}
	spki, err := pqcrypto.MarshalMLDSASPKI(pub)
	if err != nil {
		t.Fatal(err)
	}
	roots := update.TrustedRoots{update.RootKeyID(pub): base64.StdEncoding.EncodeToString(spki)}
	feed := newRealE2EFeed(t, work)
	feed.disk = true
	if err := os.MkdirAll(feed.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(work, "pipeline-test-key.pem")
	pkcs8, err := pqcrypto.MarshalMLDSA65PKCS8Seed(key)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	signer := realE2ESigner(t, filepath.Join(work, "builds"))
	rootsPath := filepath.Join(work, "pipeline-roots.json")
	writeE2EJSON(t, rootsPath, roots)
	writeE2EJSON(t, filepath.Join(work, "pipeline-repo", "deployment", "release", "fleet-trust-roots.json"), roots)
	if err := os.MkdirAll(filepath.Join(work, "pipeline-repo", "sdn-server"), 0o700); err != nil {
		t.Fatal(err)
	}
	a := newPushDaemon(t, filepath.Join(work, "a"), v1, feed, roots, health)
	// The publisher follows the topic but has no newer installable sequence.
	if err := update.SaveState(a.paths, &update.State{Sequence: 10000}); err != nil {
		t.Fatal(err)
	}
	a.env = append(a.env, "SDN_UPDATE_FEED_DIR="+feed.dir)
	a.start(t, boot)
	feed.mu.Lock()
	feed.forward = a.adminBase
	feed.mu.Unlock()
	b := newPushDaemon(t, filepath.Join(work, "b"), v1, feed, roots, health)
	if installed {
		source := installedBundle
		if err := os.RemoveAll(b.paths.Root); err != nil {
			t.Fatal(err)
		}
		command := exec.Command("cp", "-a", source, b.paths.Root)
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("copy published bundle: %v %s", err, output)
		}
		raw, err := os.ReadFile(filepath.Join(b.paths.Root, "manifest.json"))
		if err != nil {
			t.Fatal(err)
		}
		var manifest map[string]any
		if err := json.Unmarshal(raw, &manifest); err != nil {
			t.Fatal(err)
		}
		if manifest["version"] != "1.1.9" {
			t.Fatal("receiver bundle is not published 1.1.9")
		}
		manifest["update"].(map[string]any)["feedBaseUrl"] = feed.base
		writeE2EJSON(t, filepath.Join(b.paths.Root, "manifest.json"), manifest)
		// The fleet's v1.1.x roots: one Ed25519 release root (K_ed), as every
		// running v1.1.9..v1.1.24 node holds 12cb25de07c0.
		ratchet = newInstalledRatchet(t, work)
		writeE2EJSON(t, b.paths.Trust, ratchet.legacyRoots)
		original := filepath.Join(source, "runtime", "sdn", "spacedatanetwork")
		if e2eFileSHA256(original) != e2eFileSHA256(filepath.Join(b.paths.Root, "runtime", "sdn", "spacedatanetwork")) {
			t.Fatal("published executable changed")
		}
		t.Logf("receiver is unmodified published 1.1.9 executable sha256=%s", e2eFileSHA256(original))
	}
	aInfo := pushPeer(t, a.adminBase)
	b.configure(t, func(cfg *config.Config) {
		cfg.Network.Bootstrap = []string{aInfo.Addrs[0].String() + "/p2p/" + aInfo.ID.String()}
	})
	b.start(t, boot)
	originalPeer := pushPeer(t, b.adminBase).ID

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	third, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"), libp2p.DisableRelay())
	if err != nil {
		t.Fatal(err)
	}
	defer third.Close()
	gossip, err := ps.NewGossipSub(ctx, third)
	if err != nil {
		t.Fatal(err)
	}
	topic, err := gossip.Join(update.SignalTopic(realE2EChannel))
	if err != nil {
		t.Fatal(err)
	}
	defer topic.Close()
	subscription, err := topic.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	defer subscription.Cancel()
	if err := third.Connect(ctx, aInfo); err != nil {
		t.Fatal(err)
	}
	if err := third.Connect(ctx, pushPeer(t, b.adminBase)); err != nil {
		t.Fatal(err)
	}
	waitPush(t, 30*time.Second, "update topic subscriptions", func() bool { return len(topic.ListPeers()) >= 2 })
	time.Sleep(3 * time.Second)

	if installed {
		// The owner's 2026-12-05 ruling: the post-quantum cutover lands on
		// every running v1.1.x node through the update channel, no reinstall.
		ratchet.run(t, &ratchetRun{
			a: a, b: b, feed: feed, work: work, signer: signer,
			builds: builds, template: installedBundle, health: health, boot: boot,
			mldsaKey: key, mldsaPub: pub, mldsaRoots: roots, mldsaRootsPath: rootsPath, mldsaKeyPEM: keyPEM,
			publisher: aInfo, originalPeer: originalPeer,
			ctx: ctx, third: third, topic: topic, subscription: subscription,
		})
		return
	}

	signalPath := func(v realBuild) string {
		return filepath.Join(feed.dir, strings.TrimPrefix(feed.lane(), "/"), v.version, "signal.json")
	}
	publish := func(v realBuild) []byte {
		feed.publish(t, v, key)
		// The release workflow's signer, with the key in its environment.
		signArgs := []string{"--key-env", "SDN_UPDATE_SIGNING_KEY_PEM", "--roots", rootsPath, "--feed-dir", feed.dir}
		runSignalPipelineEnv(t, signer, work, "sign-"+v.name, []string{"SDN_UPDATE_SIGNING_KEY_PEM=" + string(keyPEM)}, signArgs...)
		runSignalPipelineEnv(t, signer, work, "verify-"+v.name, nil, "--verify-only", "--roots", rootsPath, "--feed-dir", feed.dir)
		raw, err := os.ReadFile(signalPath(v))
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	send := func(v realBuild, label string) {
		a.command(t, true, label, "update", "signal", "--from-feed", "--channel", realE2EChannel, "--version", v.version)
	}
	checkTrigger := func(v realBuild, trigger string) {
		if !slices.ContainsFunc(readLedger(t, b.paths.Root), func(e update.DeployLedgerEntry) bool { return e.UpdateID == v.updateID && e.Trigger == trigger }) {
			t.Fatalf("no %s trigger for %s", trigger, v.name)
		}
	}
	v2signal := publish(v2)
	var releaseFeedCheck chan struct{}
	if !installed {
		b.stop(t)
		b.configure(t, func(cfg *config.Config) {
			cfg.Update.CheckDelaySeconds = 2
			cfg.Update.CheckIntervalSeconds = 3600
			cfg.Update.MinIntervalSeconds = 300
		})
		releaseFeedCheck = make(chan struct{})
		feedRequest := make(chan struct{}, 1)
		feed.mu.Lock()
		feed.requestHook = func(w http.ResponseWriter, r *http.Request) bool {
			if !strings.HasSuffix(r.URL.Path, "/index.json") {
				return false
			}
			select {
			case feedRequest <- struct{}{}:
			default:
			}
			select {
			case <-releaseFeedCheck:
			case <-r.Context().Done():
			}
			http.Error(w, "held feed check failed", http.StatusServiceUnavailable)
			return true
		}
		feed.mu.Unlock()
		defer func() {
			select {
			case <-releaseFeedCheck:
			default:
				close(releaseFeedCheck)
			}
		}()
		b.start(t, boot)
		select {
		case <-feedRequest:
		case <-time.After(30 * time.Second):
			t.Fatal("feed check did not enter the controlled index fetch")
		}
	}

	if !installed {
		older, err := update.ParseSignal(v2signal)
		if err != nil {
			t.Fatal(err)
		}
		older.Sequence = v2.sequence - 1
		older.UpdateID = "pending-older-control"
		raw, err := older.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		raw = resignPushSignal(t, raw, key, 0)
		if err := topic.Publish(ctx, raw); err != nil {
			t.Fatal(err)
		}
		messageCtx, messageCancel := context.WithTimeout(ctx, 30*time.Second)
		_, err = nextUpdateSignal(messageCtx, subscription)
		messageCancel()
		if err != nil {
			t.Fatal(err)
		}
		waitPush(t, 30*time.Second, "older signal remembered", func() bool { return strings.Contains(b.logs(), "Update signal pending-older-control remembered") })
	}

	// The local publisher's identity is absent from its release trust roots.
	a.command(t, true, "local-node-signed", "update", "signal", "--channel", realE2EChannel, "--version", v2.version)
	localCtx, localCancel := context.WithTimeout(ctx, 30*time.Second)
	localMessage, localErr := nextUpdateSignal(localCtx, subscription)
	localCancel()
	if localErr != nil {
		t.Fatalf("node-signed publish was not delivered: %v", localErr)
	}
	localSignal, err := update.ParseSignal(localMessage.Data)
	if err != nil {
		t.Fatal(err)
	}
	if _, trusted := roots[localSignal.Signing.KeyID]; trusted {
		t.Fatal("local-publish control uses a trusted identity")
	}
	if err := localSignal.Verify(update.SignalVerifyOptions{TrustedRoots: roots}); err == nil {
		t.Fatal("local signal unexpectedly trusted")
	}
	localOutput := readFileString(filepath.Join(a.work, "local-node-signed.log"))
	if !strings.Contains(localOutput, "warning=Signing key "+localSignal.Signing.KeyID) || !strings.Contains(localOutput, "not one of this node's update roots") || !strings.Contains(localOutput, "published=true") {
		t.Fatal("node-signed command did not report its untrusted signing key")
	}
	t.Log("publisher sent its own untrusted identity's signal through real GossipSub with a key-specific warning")
	// Noncanonical whitespace must survive the authenticated route byte for byte.
	var formatted bytes.Buffer
	if err := json.Indent(&formatted, v2signal, "", "  "); err != nil {
		t.Fatal(err)
	}
	v2signal = formatted.Bytes()
	if err := os.WriteFile(signalPath(v2), v2signal, 0o644); err != nil {
		t.Fatal(err)
	}
	send(v2, "push-v2")
	if !installed {
		waitPush(t, 30*time.Second, "signal remembered during feed check", func() bool {
			return strings.Contains(b.logs(), "Update signal "+v2.updateID+" remembered while an update is in flight")
		})
		feed.mu.Lock()
		feed.requestHook = nil
		feed.mu.Unlock()
		close(releaseFeedCheck)
	}
	messageCtx, messageCancel := context.WithTimeout(ctx, 30*time.Second)
	message, err := nextUpdateSignal(messageCtx, subscription)
	messageCancel()
	if err != nil || !bytes.Equal(message.Data, v2signal) {
		t.Fatalf("published signal bytes changed: %v", err)
	}
	b.waitUpgrade(t, v2, boot+2*time.Duration(health)*time.Second)
	checkTrigger(v2, "signal")
	if strings.Contains(b.logs(), "Update signal accepted: pending-older-control") {
		t.Fatal("older pending signal displaced the newest signal")
	}
	t.Log("push installed v2 and preserved its signed wire bytes")
	if pushPeer(t, b.adminBase).ID != originalPeer {
		t.Fatal("push changed the peer identity")
	}

	publish(v3)
	send(v3, "push-v3")
	waitPush(t, boot+3*time.Duration(health)*time.Second, "v3 quarantine and restored v2", func() bool {
		b.trackHelper()
		return update.HasFailedUpdate(b.paths, v3.updateID) && pushIdentityMatches(b.adminBase, v2)
	})
	waitRealReady(t, b.adminBase, boot, b.helperLog())
	requireGateWaited(t, b.paths.Root, v3, time.Duration(health)*time.Second)
	checkTrigger(v3, "signal")
	var alerts json.RawMessage
	if err := b.client(t).get(ctx, "/api/v1/status/alerts", &alerts); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(alerts, []byte("update_failed")) || !bytes.Contains(alerts, []byte(v3.updateID)) {
		t.Fatalf("restored daemon has no failed-update alert: %s", alerts)
	}
	waitPush(t, boot, "completed rollback", func() bool { return strings.Contains(readFileString(b.helperLog()), "rolled back to "+v2.version) })
	var lastGate update.DeployLedgerEntry
	for _, entry := range readLedger(t, b.paths.Root) {
		if entry.Action == "health-passed" {
			lastGate = entry
		}
	}
	if lastGate.UpdateID != v2.updateID || lastGate.Sequence != v2.sequence {
		t.Errorf("restored gate identity: got %s/%d, want %s/%d", lastGate.UpdateID, lastGate.Sequence, v2.updateID, v2.sequence)
	}
	t.Log("bad pushed build reverted and restored its failure alert")
	countV3 := len(readLedger(t, b.paths.Root))
	refusal := "update signal " + v3.updateID + " refused: this box already tried"
	refusalCount := strings.Count(b.logs(), refusal)
	runSignalPipeline(t, v1.path, work, "resign-v3", "update", "sign-signals", "--key-file", keyPath, "--roots", rootsPath, "--feed-dir", feed.dir)
	send(v3, "push-v3-again")
	waitPush(t, 30*time.Second, "quarantined signal refusal", func() bool { return strings.Count(b.logs(), refusal) > refusalCount })
	if len(readLedger(t, b.paths.Root)) != countV3 {
		t.Fatal("quarantined update was attempted again")
	}
	requireRealIdentity(t, b.adminBase, v2)

	// Exercise recovery records on the real restored daemon, including a
	// same-version failure and an operator state advance without a gate record.
	stateBefore, err := update.LoadState(b.paths)
	if err != nil {
		t.Fatal(err)
	}
	ledgerPath := filepath.Join(b.paths.Root, "deploy-ledger.jsonl")
	ledgerBefore, err := os.ReadFile(ledgerPath)
	if err != nil {
		t.Fatal(err)
	}
	appendRaw := func(raw []byte) {
		f, err := os.OpenFile(ledgerPath, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.Write(raw); err != nil {
			t.Fatal(err)
		}
	}
	appendRaw(append(bytes.Repeat([]byte("x"), 5<<20), '\n'))
	appendRaw([]byte(`{"action":"torn`))
	failureID := "same-version-recovery-proof"
	if err := update.RecordDeployLedgerEntry(b.paths, update.DeployLedgerEntry{Action: "health-reverted", UpdateID: failureID, Version: v2.version, Sequence: v3.sequence, Reason: "health gate proof"}); err != nil {
		t.Fatal(err)
	}
	if err := update.RecordDeployLedgerEntry(b.paths, update.DeployLedgerEntry{Action: "health-passed", UpdateID: v2.updateID, Version: v2.version, Sequence: v2.sequence}); err != nil {
		t.Fatal(err)
	}
	hasRecoveryAlert := func() bool {
		var raw json.RawMessage
		return b.client(t).get(ctx, "/api/v1/status/alerts", &raw) == nil && bytes.Contains(raw, []byte(failureID))
	}
	waitPush(t, 20*time.Second, "same-version revert alert after oversized and torn lines", hasRecoveryAlert)
	if err := os.Chmod(b.paths.State, 0); err != nil {
		t.Fatal(err)
	}
	waitPush(t, 15*time.Second, "unreadable state warning", func() bool { return strings.Contains(b.logs(), "Read update state:") })
	warningCount := strings.Count(b.logs(), "Read update state:")
	time.Sleep(11 * time.Second)
	if strings.Count(b.logs(), "Read update state:") != warningCount {
		t.Fatal("unchanged unreadable state warns repeatedly")
	}
	if err := os.Chmod(b.paths.State, 0o644); err != nil {
		t.Fatal(err)
	}
	advanced := *stateBefore
	advanced.Sequence = v3.sequence
	if err := update.SaveState(b.paths, &advanced); err != nil {
		t.Fatal(err)
	}
	waitPush(t, 20*time.Second, "same sequence clears revert without new ledger record", func() bool { return !hasRecoveryAlert() })
	if err := update.SaveState(b.paths, stateBefore); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ledgerPath, ledgerBefore, 0o644); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(readLedger(t, b.paths.Root), func(e update.DeployLedgerEntry) bool {
		return e.Action == "health-passed" && e.UpdateID == v2.updateID && e.Sequence == v2.sequence
	}) {
		t.Fatal("restored gate did not record the restored update identity")
	}
	t.Log("same-version alert survives restored gate; equal sequence clears; oversized/torn ledger records recover; state error is cached")

	b.stop(t)
	// With v3 quarantined and v2 listed, a fresh recipient selects v2.
	fallback := newPushDaemon(t, filepath.Join(work, "fallback"), v1, feed, roots, health)
	if err := os.MkdirAll(filepath.Join(fallback.paths.Failed, v3.updateID), 0o700); err != nil {
		t.Fatal(err)
	}
	fallback.configure(t, func(cfg *config.Config) { cfg.Update.CheckDelaySeconds = 2; cfg.Update.CheckIntervalSeconds = 3 })
	fallback.start(t, boot)
	fallback.waitUpgrade(t, v2, boot+2*time.Duration(health)*time.Second)
	if !slices.ContainsFunc(readLedger(t, fallback.paths.Root), func(e update.DeployLedgerEntry) bool { return e.UpdateID == v2.updateID && e.Trigger == "feed-check" }) {
		t.Fatal("fallback was not installed by feed check")
	}
	var fallbackAlerts json.RawMessage
	if err := fallback.client(t).get(ctx, "/api/v1/status/alerts", &fallbackAlerts); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(fallbackAlerts, []byte("update_failed")) {
		t.Fatal("unrelated quarantine raised a health-gate alert")
	}
	fallback.stop(t)
	t.Log("feed selected v2 below quarantined v3; unrelated quarantine raised no health-gate alert")
	v3ManifestPath := filepath.Join(filepath.Dir(signalPath(v3)), "manifest.json")
	v3Manifest, err := os.ReadFile(v3ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	var corruptManifest map[string]any
	if err := json.Unmarshal(v3Manifest, &corruptManifest); err != nil {
		t.Fatal(err)
	}
	corruptManifest["signing"].(map[string]any)["signature"] = base64.StdEncoding.EncodeToString(make([]byte, pqcrypto.MLDSA65SignatureSize))
	writeE2EJSON(t, v3ManifestPath, corruptManifest)
	verificationFallback := newPushDaemon(t, filepath.Join(work, "verification-fallback"), v1, feed, roots, health)
	verificationFallback.configure(t, func(cfg *config.Config) { cfg.Update.CheckDelaySeconds = 2; cfg.Update.CheckIntervalSeconds = 3 })
	verificationFallback.start(t, boot)
	verificationFallback.waitUpgrade(t, v2, boot+2*time.Duration(health)*time.Second)
	waitPush(t, 30*time.Second, "manifest verification failure", func() bool {
		return strings.Contains(verificationFallback.logs(), "Update feed-install "+v3.updateID+" failed: verify update manifest:")
	})
	time.Sleep(12 * time.Second)
	var verificationAlerts json.RawMessage
	if err := verificationFallback.client(t).get(ctx, "/api/v1/status/alerts", &verificationAlerts); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(verificationAlerts, []byte("update_feed_unavailable")) {
		t.Fatal("manifest verification failure counted as a feed outage")
	}
	if strings.Count(readFileString(verificationFallback.helperLog()), "Update feed-install "+v3.updateID+" failed:") != 1 {
		t.Fatal("verification failure repeats without recovery")
	}
	verificationFallback.stop(t)
	if err := os.WriteFile(v3ManifestPath, v3Manifest, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Log("invalid newest manifest fell back to v2 in the same feed check and did not raise a feed outage")

	// Hold a signal's manifest fetch beyond its one-second interval floor.
	// Scheduled checks continue ticking but cannot fetch an index during it.
	inflight := newPushDaemon(t, filepath.Join(work, "signal-inflight"), v1, feed, roots, health)
	inflight.configure(t, func(cfg *config.Config) {
		cfg.Network.Bootstrap = []string{aInfo.Addrs[0].String() + "/p2p/" + aInfo.ID.String()}
		cfg.Update.CheckDelaySeconds = 1
		cfg.Update.CheckIntervalSeconds = 1
		cfg.Update.MinIntervalSeconds = 1
	})
	var indexRequests atomic.Int64
	var inflightOutage atomic.Bool
	inflightOutage.Store(true)
	manifestEntered := make(chan struct{}, 1)
	releaseManifest := make(chan struct{})
	defer func() {
		select {
		case <-releaseManifest:
		default:
			close(releaseManifest)
		}
	}()
	emptyIndex, err := json.Marshal(update.ProviderFeed{Schema: update.ProviderFeedSchema, GeneratedAt: time.Now().UTC().Format(time.RFC3339), FeedBaseURL: feed.base, Updates: []update.ProviderFeedUpdate{}})
	if err != nil {
		t.Fatal(err)
	}
	feed.mu.Lock()
	feed.requestHook = func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/index.json") {
			indexRequests.Add(1)
			if inflightOutage.Load() {
				http.Error(w, "inflight outage control", http.StatusServiceUnavailable)
				return true
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(emptyIndex)
			return true
		}
		if strings.HasSuffix(r.URL.Path, "/"+v2.version+"/manifest.json") {
			select {
			case manifestEntered <- struct{}{}:
			default:
			}
			select {
			case <-releaseManifest:
			case <-r.Context().Done():
			}
		}
		return false
	}
	feed.mu.Unlock()
	inflight.start(t, boot)
	if err := third.Connect(ctx, pushPeer(t, inflight.adminBase)); err != nil {
		t.Fatal(err)
	}
	waitPush(t, 30*time.Second, "inflight recipient subscription", func() bool { return slices.Contains(topic.ListPeers(), pushPeer(t, inflight.adminBase).ID) })
	inflightAlert := func() bool {
		var raw json.RawMessage
		return inflight.client(t).get(ctx, "/api/v1/status/alerts", &raw) == nil && bytes.Contains(raw, []byte("update_feed_unavailable"))
	}
	waitPush(t, 20*time.Second, "feed outage before signal", inflightAlert)
	runSignalPipeline(t, v1.path, work, "resign-inflight-v2", "update", "sign-signals", "--key-file", keyPath, "--roots", rootsPath, "--feed-dir", feed.dir)
	send(v2, "signal-inflight-v2")
	select {
	case <-manifestEntered:
	case <-time.After(30 * time.Second):
		t.Fatal("signal did not enter controlled manifest fetch")
	}
	requestsAtSignal := indexRequests.Load()
	time.Sleep(8 * time.Second)
	if indexRequests.Load() != requestsAtSignal {
		t.Fatal("feed fetched during signal install after interval floor elapsed")
	}
	if !inflightAlert() {
		t.Fatal("deferred feed checks cleared an outage without recovery")
	}
	inflightOutage.Store(false)
	close(releaseManifest)
	inflight.waitUpgrade(t, v2, boot+2*time.Duration(health)*time.Second)
	if !slices.ContainsFunc(readLedger(t, inflight.paths.Root), func(e update.DeployLedgerEntry) bool { return e.UpdateID == v2.updateID && e.Trigger == "signal" }) {
		t.Fatal("inflight proof was not a signal install")
	}
	waitPush(t, 20*time.Second, "inflight feed recovery", func() bool { return !inflightAlert() })
	inflight.stop(t)
	feed.mu.Lock()
	feed.requestHook = nil
	feed.mu.Unlock()
	t.Log("signal install excluded scheduled feed reads beyond the minimum interval")

	publish(v4)
	send(v4, "push-v4-offline")
	b.configure(t, func(cfg *config.Config) { cfg.Update.CheckDelaySeconds = 2; cfg.Update.CheckIntervalSeconds = 3 })
	b.start(t, boot)
	b.waitUpgrade(t, v4, boot+2*time.Duration(health)*time.Second)
	checkTrigger(v4, "feed-check")
	t.Log("offline recipient caught up through its own feed check")
	waitPush(t, 30*time.Second, "cleared failed-update alert", func() bool {
		var alerts json.RawMessage
		return b.client(t).get(ctx, "/api/v1/status/alerts", &alerts) == nil && !bytes.Contains(alerts, []byte("update_failed"))
	})

	if pushPeer(t, b.adminBase).ID != originalPeer {
		t.Fatal("catch-up changed the peer identity")
	}

	// A successful up-to-date check resets deduplication and clears an outage alert.
	setOutage := func(value bool) { feed.mu.Lock(); feed.failIndex = value; feed.mu.Unlock() }
	alertActive := func() bool {
		var alerts json.RawMessage
		if err := b.client(t).get(ctx, "/api/v1/status/alerts", &alerts); err != nil {
			t.Fatal(err)
		}
		return bytes.Contains(alerts, []byte("update_feed_unavailable")) && bytes.Contains(alerts, []byte("warning"))
	}
	previousFeedFailures := strings.Count(b.logs(), "Update feed-check  failed:")
	for episode := 1; episode <= 2; episode++ {
		setOutage(true)
		waitPush(t, 40*time.Second, "feed outage alert", alertActive)
		if count := strings.Count(b.logs(), "Update feed-check  failed:"); count != previousFeedFailures+episode {
			t.Fatalf("outage episode %d logged %d causes", episode, count)
		}
		setOutage(false)
		waitPush(t, 20*time.Second, "feed recovery", func() bool { return !alertActive() })
	}
	if strings.Contains(b.logs(), "failed: no compatible update") {
		t.Fatal("up-to-date feed logged a failure")
	}
	t.Log("two feed outages reported once each, warning raised after failures and cleared on success")

	// A later candidate is withheld, then withdrawn while B is offline.
	b.stop(t)
	v5 := v4
	v5.name, v5.version, v5.updateID, v5.sequence = "v5", "1.1.2-e2e.5", "cli-bundle-release-e2e-5", 500
	signed := publish(v5)
	stranger := resignPushSignal(t, signed, wrong, 0)
	if err := os.WriteFile(signalPath(v5), stranger, 0o644); err != nil {
		t.Fatal(err)
	}
	a.command(t, false, "wrong-key", "update", "signal", "--from-feed", "--channel", realE2EChannel, "--version", v5.version)
	if !strings.Contains(readFileString(filepath.Join(a.work, "wrong-key.log")), "untrusted update signal signing key") {
		t.Fatal("sender did not identify the untrusted signal key")
	}
	if err := os.WriteFile(signalPath(v5), signed, 0o644); err != nil {
		t.Fatal(err)
	}
	// An otherwise valid signature with an excessive lifetime is refused too.
	excessive := resignPushSignal(t, signed, key, 8*24*time.Hour)
	if err := os.WriteFile(signalPath(v5), excessive, 0o644); err != nil {
		t.Fatal(err)
	}
	a.command(t, false, "excessive-expiry", "update", "signal", "--from-feed", "--channel", realE2EChannel, "--version", v5.version)
	if !strings.Contains(readFileString(filepath.Join(a.work, "excessive-expiry.log")), "within seven days") {
		t.Fatal("sender did not identify the excessive signal lifetime")
	}
	if err := os.WriteFile(signalPath(v5), signed, 0o644); err != nil {
		t.Fatal(err)
	}
	indexPath := filepath.Join(feed.dir, strings.TrimPrefix(feed.lane(), "/"), "index.json")
	originalIndex, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	versionDir := filepath.Dir(signalPath(v5))
	movedDir := filepath.Join(work, "symlink-control-v5")
	if err := os.Rename(versionDir, movedDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(movedDir, versionDir); err != nil {
		t.Fatal(err)
	}
	a.command(t, false, "withdraw-symlink", "update", "withdraw", "--channel", realE2EChannel, "--version", v5.version)
	afterIndex, err := os.ReadFile(indexPath)
	if err != nil || !bytes.Equal(afterIndex, originalIndex) {
		t.Fatal("refused withdrawal changed the index")
	}
	if err := os.Remove(versionDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(movedDir, versionDir); err != nil {
		t.Fatal(err)
	}
	uiPath := filepath.Join(feed.dir, "ui-bundle", realE2EChannel, "any", "any", v5.version, "signal.json")
	if err := os.MkdirAll(filepath.Dir(uiPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(uiPath, []byte("ui package control"), 0o644); err != nil {
		t.Fatal(err)
	}
	expiredSignal, err := update.ParseSignal(signed)
	if err != nil {
		t.Fatal(err)
	}
	expiredSignal.PublishedAt = time.Now().Add(-8 * 24 * time.Hour).UTC().Format(time.RFC3339)
	expiredSignal.ExpiresAt = time.Now().Add(-24 * time.Hour).UTC().Format(time.RFC3339)
	expiredRaw, err := expiredSignal.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	expired := resignPushSignal(t, expiredRaw, key, 0)
	if err := os.WriteFile(signalPath(v5), expired, 0o644); err != nil {
		t.Fatal(err)
	}
	a.command(t, false, "expired-stored-signal", "update", "signal", "--from-feed", "--channel", realE2EChannel, "--version", v5.version)
	expirationMessage := readFileString(filepath.Join(a.work, "expired-stored-signal.log"))
	if !strings.Contains(expirationMessage, "signed at build time") || !strings.Contains(expirationMessage, "seven days") || !strings.Contains(expirationMessage, "pipeline must sign them again") {
		t.Fatal("expired send does not explain pipeline resigning")
	}
	if err := os.WriteFile(signalPath(v5), signed, 0o644); err != nil {
		t.Fatal(err)
	}
	var malformedTime map[string]any
	if err := json.Unmarshal(signed, &malformedTime); err != nil {
		t.Fatal(err)
	}
	malformedTime["published_at"] = "not-a-timestamp"
	writeE2EJSON(t, signalPath(v5), malformedTime)
	a.command(t, false, "malformed-published-time", "update", "signal", "--from-feed", "--channel", realE2EChannel, "--version", v5.version)
	parseMessage := readFileString(filepath.Join(a.work, "malformed-published-time.log"))
	if !strings.Contains(parseMessage, "parse signal published_at") || strings.Contains(parseMessage, "signed at build time") {
		t.Fatal("malformed publication time did not produce a parse error")
	}
	if err := os.WriteFile(signalPath(v5), signed, 0o644); err != nil {
		t.Fatal(err)
	}

	futureSignal, err := update.ParseSignal(signed)
	if err != nil {
		t.Fatal(err)
	}
	futureSignal.PublishedAt = time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	futureSignal.ExpiresAt = time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)
	futureRaw, err := futureSignal.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	future := resignPushSignal(t, futureRaw, key, 0)
	a.command(t, true, "withdraw-v5", "update", "withdraw", "--channel", realE2EChannel, "--version", v5.version)
	// Recreate interruption after some moves but before index replacement, then resume the plan.
	archiveLine := regexp.MustCompile(`archive=([^\n]+)`).FindStringSubmatch(readFileString(filepath.Join(a.work, "withdraw-v5.log")))
	if len(archiveLine) != 2 {
		t.Fatal("withdrawal did not report its archive")
	}
	archivedVersion := filepath.Join(strings.TrimSpace(archiveLine[1]), strings.TrimPrefix(feed.lane(), "/"), v5.version)
	if err := os.Rename(archivedVersion, versionDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(indexPath, originalIndex, 0o644); err != nil {
		t.Fatal(err)
	}
	a.command(t, true, "withdraw-v5-retry", "update", "withdraw", "--channel", realE2EChannel, "--version", v5.version)
	if _, err := os.Stat(uiPath); err != nil {
		t.Fatal("CLI withdrawal removed a UI package")
	}

	a.command(t, false, "withdraw-complete", "update", "withdraw", "--channel", realE2EChannel, "--version", v5.version)
	if !strings.Contains(readFileString(filepath.Join(a.work, "withdraw-complete.log")), "already withdrawn") {
		t.Fatal("completed withdrawal was not recognized")
	}
	// A withdrawal that finished but stopped before writing its completion
	// marker must not block withdrawing a later republication.
	if err := os.Remove(filepath.Join(strings.TrimSpace(archiveLine[1]), "completed")); err != nil {
		t.Fatal(err)
	}
	publish(v5)
	a.command(t, true, "withdraw-republished", "update", "withdraw", "--channel", realE2EChannel, "--version", v5.version)
	republishedArchive := regexp.MustCompile(`archive=([^\n]+)`).FindStringSubmatch(readFileString(filepath.Join(a.work, "withdraw-republished.log")))
	if len(republishedArchive) != 2 || republishedArchive[1] == archiveLine[1] {
		t.Fatal("republication reused the completed withdrawal archive")
	}
	a.command(t, false, "withdraw-republished-complete", "update", "withdraw", "--channel", realE2EChannel, "--version", v5.version)
	t.Log("completed withdrawal ignored after republication; repeated withdrawal reports already withdrawn")

	a.command(t, false, "send-withdrawn", "update", "signal", "--from-feed", "--channel", realE2EChannel, "--version", v5.version)
	for _, name := range []string{"manifest.json", "update.wasm", "signal.json"} {
		response, err := feed.srv.Client().Get(feed.base + feed.lane() + "/" + v5.version + "/" + name)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusNotFound {
			t.Fatalf("withdrawn %s served: %d", name, response.StatusCode)
		}
	}
	b.start(t, boot)
	if err := third.Connect(ctx, pushPeer(t, b.adminBase)); err != nil {
		t.Fatal(err)
	}
	waitPush(t, 30*time.Second, "rejoined update subscription", func() bool { return slices.Contains(topic.ListPeers(), originalPeer) })
	time.Sleep(4 * time.Second)
	observer, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"), libp2p.DisableRelay())
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Close()
	observerGossip, err := ps.NewGossipSub(ctx, observer)
	if err != nil {
		t.Fatal(err)
	}
	observerTopic, err := observerGossip.Join(update.SignalTopic(realE2EChannel))
	if err != nil {
		t.Fatal(err)
	}
	defer observerTopic.Close()
	observerSub, err := observerTopic.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	defer observerSub.Cancel()
	if err := observer.Connect(ctx, pushPeer(t, b.adminBase)); err != nil {
		t.Fatal(err)
	}
	waitPush(t, 30*time.Second, "downstream observer", func() bool { return len(observerTopic.ListPeers()) == 1 })
	time.Sleep(3 * time.Second)
	before := strings.Count(b.logs(), "Update signal handler received")
	for _, raw := range [][]byte{[]byte("junk"), stranger, excessive, expired, future, bytes.Repeat([]byte("x"), update.SignalMaxBytes+1)} {
		if err := topic.Publish(ctx, raw); err != nil {
			t.Fatal(err)
		}
	}
	noRelayCtx, noRelayCancel := context.WithTimeout(ctx, 5*time.Second)
	relayed, relayErr := nextUpdateSignal(noRelayCtx, observerSub)
	noRelayCancel()
	if relayErr == nil {
		t.Fatalf("rejected gossip relayed downstream: %d bytes", len(relayed.Data))
	}
	if !errors.Is(relayErr, context.DeadlineExceeded) {
		t.Fatalf("relay observation failed: %v", relayErr)
	}
	if got := strings.Count(b.logs(), "Update signal handler received"); got != before {
		t.Fatalf("invalid gossip reached handler: before %d after %d", before, got)
	}
	if _, err := os.Stat(filepath.Join(b.paths.Staged, v5.updateID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("untrusted or withdrawn update staged: %v", err)
	}
	requireRealIdentity(t, b.adminBase, v4)
	// Valid old gossip is delivered, but the withdrawn manifest cannot be fetched.
	if err := topic.Publish(ctx, signed); err != nil {
		t.Fatal(err)
	}
	relayCtx, relayCancel := context.WithTimeout(ctx, 30*time.Second)
	relayed, relayErr = nextUpdateSignal(relayCtx, observerSub)
	relayCancel()
	if relayErr != nil || !bytes.Equal(relayed.Data, signed) {
		t.Fatalf("valid relay control failed: %v", relayErr)
	}
	waitPush(t, 30*time.Second, "withdrawn manifest refusal", func() bool {
		return strings.Contains(b.logs(), "Update signal "+v5.updateID+" failed: fetch update manifest:")
	})
	time.Sleep(5 * time.Second)
	requireRealIdentity(t, b.adminBase, v4)
	if got := strings.Count(b.logs(), "Update signal "+v5.updateID+" failed:"); got != 1 {
		t.Fatalf("withdrawn fetch reported %d times", got)
	}
	t.Log("push, rollback, restored alert, catch-up, withdrawal, and gossip rejection verified")
}

type pushDaemon struct {
	*realScenario
	tracker  *realDaemonTracker
	logPaths []string
	// exited is closed when the daemon this test started last has exited.
	exited chan struct{}
}

func newPushDaemon(t *testing.T, work string, build realBuild, feed *realE2EFeed, roots update.TrustedRoots, health int) *pushDaemon {
	t.Helper()
	for _, name := range []string{"home", "store", "bundle/bin"} {
		if err := os.MkdirAll(filepath.Join(work, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	root := filepath.Join(work, "bundle")
	d := &pushDaemon{realScenario: &realScenario{work: work, exe: filepath.Join(root, "bin", "spacedatanetwork"), cfg: filepath.Join(work, "config.yaml"), store: filepath.Join(work, "store"), paths: update.PathsFor(root), feed: feed, healthSeconds: health}, tracker: &realDaemonTracker{root: root}}
	copyExecutable(t, build.path, d.exe)
	includeWalletRuntime(t, root)
	writeE2EJSON(t, filepath.Join(root, "manifest.json"), realBundleManifest(build, feed.base))
	writeE2EJSON(t, d.paths.Trust, roots)
	port := freeLoopbackPort(t)
	d.adminBase = "http://127.0.0.1:" + strconv.Itoa(port)
	writeRealDaemonConfig(t, d.cfg, d.store, port, freeLoopbackPort(t), freeLoopbackPort(t), health)
	d.configure(t, func(cfg *config.Config) { cfg.Update.MinIntervalSeconds = 1; cfg.Update.CheckDelaySeconds = 3600 })
	password := filepath.Join(work, "test-key-password")
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(password, []byte(hex.EncodeToString(secret)), 0o400); err != nil {
		t.Fatal(err)
	}
	d.env = append(environWithout("INVOCATION_ID", "SDN_CONFIG", "SDN_UPDATE_TRUST_ROOTS", "SDN_UPDATE_FEED_DIR", "HOME", "SSL_CERT_FILE", "SSL_CERT_DIR", config.EnvKeyPassword, config.EnvKeyPasswordFile), "HOME="+filepath.Join(work, "home"), "SSL_CERT_FILE="+feed.certFile, config.EnvKeyPasswordFile+"="+password, "SDN_ALLOW_MULTI_DAEMON=1", "HD_WALLET_WASM_PATH="+filepath.Join(root, "runtime", "modules", "hd-wallet-wasi.wasm"))
	// The compiled FlatSQL engine is the runner's, as the scenario daemons'
	// (runRealDaemonUpdateChannel): compiling it again under each throwaway HOME
	// took about 90s of every push daemon's first start on a CI runner, 11
	// times in one job of run 50214981560.
	if os.Getenv("XDG_CACHE_HOME") == "" {
		if cache, err := os.UserCacheDir(); err == nil {
			d.env = append(d.env, "XDG_CACHE_HOME="+cache)
		}
	}
	t.Cleanup(func() { d.trackHelper(); d.tracker.stopAll() })
	return d
}

func (d *pushDaemon) configure(t *testing.T, change func(*config.Config)) {
	t.Helper()
	cfg, _, err := config.LoadResolved(d.cfg)
	if err != nil {
		t.Fatal(err)
	}
	change(cfg)
	raw, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(d.cfg, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	requireIsolatedConfig(t, d.cfg)
}

func (d *pushDaemon) start(t *testing.T, budget time.Duration) {
	t.Helper()
	name := filepath.Join(d.work, fmt.Sprintf("daemon-%d.log", len(d.logPaths)))
	d.logPaths = append(d.logPaths, name)
	out, err := os.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	cmd := exec.Command(d.exe, "daemon", "--allow-multi-daemon", "--config", d.cfg)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = d.work, d.env, out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	d.tracker.add(cmd.Process.Pid)
	exited := make(chan struct{})
	d.exited = exited
	go func() {
		err := cmd.Wait()
		// Said in the daemon's own log, so a daemon that died (killed by
		// the kernel, a crash) is told apart from one that hung.
		if f, ferr := os.OpenFile(name, os.O_APPEND|os.O_WRONLY, 0); ferr == nil {
			fmt.Fprintf(f, "e2e: daemon pid %d exited: %v (%s)\n", cmd.Process.Pid, err, cmd.ProcessState)
			f.Close()
		}
		close(exited)
	}()
	waitRealReadyOrExit(t, d.adminBase, budget, name, exited)
}

func (d *pushDaemon) stop(t *testing.T) { t.Helper(); d.trackHelper(); d.tracker.stopAll() }
func (d *pushDaemon) helperLog() string {
	return filepath.Join(d.paths.Updates, "helper", "self-upgrade.log")
}
func (d *pushDaemon) logs() string {
	var out strings.Builder
	for _, p := range append(append([]string{}, d.logPaths...), d.helperLog()) {
		out.WriteString(readFileString(p))
	}
	return out.String()
}
func (d *pushDaemon) trackHelper() {
	d.tracker.addFrom(d.helperLog())
	for _, match := range regexp.MustCompile(`Self-upgrade to .* pid (\d+)\)`).FindAllStringSubmatch(d.logs(), -1) {
		pid, _ := strconv.Atoi(match[1])
		d.tracker.add(pid)
	}
}
func (d *pushDaemon) waitUpgrade(t *testing.T, build realBuild, budget time.Duration) {
	t.Helper()
	waitPush(t, budget, "healthy "+build.name, func() bool {
		d.trackHelper()
		return pushIdentityMatches(d.adminBase, build) && ledgerHasIfPresent(d.paths.Root, build.updateID, "health-passed")
	})
	requireRealIdentity(t, d.adminBase, build)
}
func ledgerHasIfPresent(root, id, action string) bool {
	raw := readFileString(filepath.Join(root, "deploy-ledger.jsonl"))
	for _, line := range strings.Split(raw, "\n") {
		var e update.DeployLedgerEntry
		if json.Unmarshal([]byte(line), &e) == nil && e.UpdateID == id && e.Action == action {
			return true
		}
	}
	return false
}
func pushIdentityMatches(base string, b realBuild) bool {
	id, err := probeDaemonIdentity(context.Background(), &http.Client{Timeout: time.Second}, base)
	return err == nil && id.BundleVersion == b.version && id.BuildSHA256 == b.sha
}
func waitPush(t *testing.T, budget time.Duration, what string, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) {
		if ready() {
			return
		}
		time.Sleep(time.Second)
	}
	t.Fatalf("timed out waiting for %s after %s", what, budget)
}

func pushPeer(t *testing.T, base string) peer.AddrInfo {
	t.Helper()
	response, err := http.Get(base + "/api/v1/id")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var body struct {
		PeerID    string   `json:"peer_id"`
		Addresses []string `json:"listen_addresses"`
	}
	if err := json.NewDecoder(response.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	id, err := peer.Decode(body.PeerID)
	if err != nil {
		t.Fatal(err)
	}
	info := peer.AddrInfo{ID: id}
	for _, s := range body.Addresses {
		if strings.HasPrefix(s, "/ip4/127.") {
			addr, err := ma.NewMultiaddr(s)
			if err != nil {
				t.Fatal(err)
			}
			info.Addrs = append(info.Addrs, addr)
		}
	}
	if len(info.Addrs) == 0 {
		t.Fatal("daemon has no loopback peer address")
	}
	return info
}

func (d *pushDaemon) command(t *testing.T, success bool, label string, args ...string) {
	t.Helper()
	out, err := os.Create(filepath.Join(d.work, label+".log"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	args = append(args, "--config", d.cfg)
	cmd := exec.Command(d.exe, args...)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = d.work, d.env, out, out
	err = cmd.Run()
	if (err == nil) != success {
		t.Fatalf("%s: %v\n%s", label, err, readFileString(out.Name()))
	}
}

func (d *pushDaemon) client(t *testing.T) *adminClient {
	t.Helper()
	old := configPath
	configPath = d.cfg
	defer func() { configPath = old }()
	for _, kv := range d.env {
		key, value, ok := strings.Cut(kv, "=")
		if ok && (key == "HOME" || key == config.EnvKeyPasswordFile || key == "HD_WALLET_WASM_PATH") {
			t.Setenv(key, value)
		}
	}
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	client, err := newAdminClient(cmd)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func resignPushSignal(t *testing.T, raw []byte, key []byte, ttl time.Duration) []byte {
	t.Helper()
	signal, err := update.ParseSignal(raw)
	if err != nil {
		t.Fatal(err)
	}
	pub := e2eReleasePublic(t, key)
	spki, err := pqcrypto.MarshalMLDSASPKI(pub)
	if err != nil {
		t.Fatal(err)
	}
	signal.Signing.KeyID, signal.Signing.PublicKey = update.RootKeyID(pub), base64.StdEncoding.EncodeToString(spki)
	if ttl > 0 {
		published, err := time.Parse(time.RFC3339, signal.PublishedAt)
		if err != nil {
			t.Fatal(err)
		}
		signal.ExpiresAt = published.Add(ttl).Format(time.RFC3339)
	}
	unsigned, err := signal.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	statement, err := update.SignalStatement(unsigned)
	if err != nil {
		t.Fatal(err)
	}
	signal.Signing.Signature = base64.StdEncoding.EncodeToString(e2eReleaseSign(t, key, statement))
	signed, err := json.Marshal(signal)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// keepRealLogs preserves diagnostics without retaining test keys or payloads.
func keepRealLogs(t *testing.T, work string) {
	destination := os.Getenv("SDN_E2E_LOG_DIR")
	if destination == "" {
		return
	}
	t.Cleanup(func() {
		err := filepath.WalkDir(work, func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() || (!strings.HasSuffix(entry.Name(), ".log") && entry.Name() != "deploy-ledger.jsonl") {
				return nil
			}
			relative, err := filepath.Rel(work, path)
			if err != nil {
				return err
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			target := filepath.Join(destination, strings.ReplaceAll(t.Name(), "/", "-"), relative)
			if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
				return err
			}
			return os.WriteFile(target, raw, 0o600)
		})
		if err != nil {
			t.Errorf("preserve daemon diagnostics: %v", err)
		}
	})
}

func runSignalPipeline(t *testing.T, exe, work, label string, args ...string) {
	t.Helper()
	runSignalPipelineEnv(t, exe, work, label, nil, args...)
}

// realE2ESigner is the release workflow's signal signer: prebuilt beside the
// fixtures, or built here the way the workflow builds it (no cgo).
func realE2ESigner(t *testing.T, dir string) string {
	t.Helper()
	if prebuilt := strings.TrimSpace(os.Getenv(realE2EBinDirEnv)); prebuilt != "" {
		return filepath.Join(prebuilt, "sdn-update-signal-signer")
	}
	path := filepath.Join(dir, "sdn-update-signal-signer")
	moduleRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	build := exec.Command("go", "build", "-trimpath", "-o", path, "./cmd/sdn-update-signal-signer")
	build.Dir = moduleRoot
	build.Env = append(environWithout("CGO_ENABLED"), "CGO_ENABLED=0")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build signal signer: %v\n%s", err, output)
	}
	return path
}

func runSignalPipelineEnv(t *testing.T, exe, work, label string, env []string, args ...string) {
	t.Helper()
	home := filepath.Join(work, "pipeline-home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	out, err := os.Create(filepath.Join(work, "pipeline-"+label+".log"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	cmd := exec.Command(exe, args...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = filepath.Join(work, "pipeline-repo", "sdn-server"), out, out
	cmd.Env = append(environWithout("HOME", "SDN_CONFIG", "SDN_UPDATE_TRUST_ROOTS", config.EnvKeyPassword, config.EnvKeyPasswordFile), "HOME="+home)
	cmd.Env = append(cmd.Env, env...)
	if err := cmd.Run(); err != nil {
		t.Fatalf("pipeline %s: %v\n%s", label, err, readFileString(out.Name()))
	}
}

func includeWalletRuntime(t *testing.T, root string) {
	t.Helper()
	raw := walletwasm.EmbeddedHDWalletWasm()
	if len(raw) == 0 {
		t.Fatal("embedded wallet runtime failed its hash check")
	}
	dir := filepath.Join(root, "runtime", "modules")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hd-wallet-wasi.wasm"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

// generateE2EReleaseKey is a fresh ML-DSA-65 release key: its 1952-byte public
// key and its 32-byte seed. Update manifests and signals are ML-DSA-65 only
// (DigitalArsenal/spacedatanetwork-stack#1629); an Ed25519 key is refused.
func generateE2EReleaseKey() (pub, seed []byte, err error) {
	seed = make([]byte, pqcrypto.MLDSASeedSize)
	if _, err := rand.Read(seed); err != nil {
		return nil, nil, err
	}
	pub, err = pqcrypto.MLDSA65PublicKey(seed)
	if err != nil {
		return nil, nil, err
	}
	return pub, seed, nil
}

// e2eReleasePublic is the ML-DSA-65 public key of a release key seed.
func e2eReleasePublic(t *testing.T, seed []byte) []byte {
	t.Helper()
	pub, err := pqcrypto.MLDSA65PublicKey(seed)
	if err != nil {
		t.Fatal(err)
	}
	return pub
}

// e2eReleaseSign is the ML-DSA-65 signature of statement under seed.
func e2eReleaseSign(t *testing.T, seed, statement []byte) []byte {
	t.Helper()
	signature, err := pqcrypto.MLDSA65Sign(seed, statement)
	if err != nil {
		t.Fatal(err)
	}
	return signature
}
