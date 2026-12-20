package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spacedatanetwork/sdn-server/internal/config"
)

// TestUpdatePrewarmSkipsUninstalledMountedFlow (stack #3148): an update's
// prewarm runs the new build's `prewarm-aot -c <config> --flow <mount>...` for
// every flow the node's config mounts, with the daemon's own environment. The
// default config mounts the data-retrieval flow at /api/v1/data/ whether or not
// it is installed, and on host-02 it is not: prewarm-aot failed on it, so the
// feed check refused 1.2.23 ("prewarm failed for 1 flow(s):
// com.digitalarsenal.flows.data-retrieval") and the node could take no release
// through the channel. A program ID that is not installed has nothing to
// compile, so the prewarm skips it and succeeds; a path that does not exist is
// still a failure.
func TestUpdatePrewarmSkipsUninstalledMountedFlow(t *testing.T) {
	if os.Getenv("SDN_E2E_PUBLICATION") != "1" {
		t.Skip("set SDN_E2E_PUBLICATION=1 for real daemons")
	}
	exe := publicationBinary(t)
	d := newPublicationDaemon(t, exe, "prewarm-uninstalled", "", "", "keep-all")
	flowsDir := filepath.Join(d.root, "flows")
	if err := os.MkdirAll(flowsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := readFileString(d.cfg) + "flows:\n  enabled: true\n  storage_path: " + flowsDir + "\n"
	if err := os.WriteFile(d.cfg, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	prewarm := func(flow string) (string, error) {
		cmd := exec.Command(exe, "prewarm-aot", "-c", d.cfg, "--flow", flow)
		cmd.Env = d.env
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	out, err := prewarm(config.DataRetrievalFlowID)
	t.Logf("uninstalled mount:\n%s", lastLines(out, 4))
	if err != nil {
		t.Fatalf("prewarm-aot of the default mount's uninstalled flow failed: %v\n%s", err, out)
	}
	if want := "flow " + config.DataRetrievalFlowID + ": not installed, skipped"; !strings.Contains(out, want) {
		t.Fatalf("prewarm-aot output lacks %q:\n%s", want, out)
	}

	missing := filepath.Join(d.root, "no-such-flow", "runtime.wasm")
	out, err = prewarm(missing)
	t.Logf("missing path:\n%s", lastLines(out, 4))
	if err == nil || !strings.Contains(out, "flow "+missing+": FAILED") {
		t.Fatalf("prewarm-aot of a path that does not exist did not fail (err %v):\n%s", err, out)
	}
}

func lastLines(text string, n int) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
