package node

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/update"
)

// A prewarm that runs longer than this stops the install; the node keeps
// serving the build it has. A cold flow compile took 3 to 4 minutes on the
// fleet's slowest box (2026-12-18); a changed engine has taken longer.
const defaultPrewarmTimeout = 30 * time.Minute

// prewarmNewBuild runs the NEW build's own `prewarm-aot` for this node's
// config and its mounted flows, before the daemon is stopped (stack #3078).
//
// A new build with a new engine compiles it at start, before HTTP serves: host-02
// was down 17 minutes that way with 1.2.14. The AOT cache is keyed by the wasm
// hash, the WasmEdge version and the CPU, not by the SDN binary, so with nothing
// changed this finds every artifact and returns in seconds. The build is
// extracted beside the running one (the helper extracts it again) and runs under
// nice, with this daemon's own environment, so the cache directory resolves
// as the daemon resolves it.
func (s *UpdateSignalSubscriber) prewarmNewBuild(ctx context.Context, staged *update.StagedUpdate, trigger string) error {
	prepared, err := update.Prepare(s.deps.Paths, update.ApplyOptions{
		UpdateID:  staged.UpdateID,
		DryRun:    true,
		StoreRoot: s.deps.StoreRoot,
	})
	if err != nil {
		return fmt.Errorf("prepare the new build for its prewarm: %w", err)
	}
	defer prepared.Discard()
	binary := prepared.DaemonBinary()
	if binary == "" {
		log.Infof("Update %s ships no daemon binary; nothing to prewarm.", staged.UpdateID)
		return nil
	}
	timeout := s.deps.PrewarmTimeout
	if timeout <= 0 {
		timeout = defaultPrewarmTimeout
	}
	args := []string{"prewarm-aot"}
	if cfg := strings.TrimSpace(s.deps.ConfigPath); cfg != "" {
		args = append(args, "-c", cfg)
	}
	for _, flow := range s.deps.PrewarmFlows {
		args = append(args, "--flow", flow)
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var cmd *exec.Cmd
	if nice, lookErr := exec.LookPath("nice"); lookErr == nil && runtime.GOOS != "windows" {
		cmd = exec.CommandContext(runCtx, nice, append([]string{"-n", "19", binary}, args...)...)
	} else {
		cmd = exec.CommandContext(runCtx, binary, args...)
	}
	cmd.Env = os.Environ()
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.WaitDelay = 10 * time.Second
	began := time.Now()
	log.Infof("Update %s: prewarming the new build's AOT cache before the daemon stops (%s %s).", staged.UpdateID, binary, strings.Join(args, " "))
	runErr := cmd.Run()
	took := time.Since(began).Round(time.Millisecond)
	tail := tailLines(out.String(), 6)
	if runErr != nil {
		if runCtx.Err() != nil && ctx.Err() == nil {
			runErr = fmt.Errorf("timed out after %s", timeout)
		}
		return fmt.Errorf("prewarm-aot of the new build failed after %s: %v: %s", took, runErr, tail)
	}
	log.Infof("Update %s: prewarm finished in %s.", staged.UpdateID, took)
	if err := update.RecordDeployLedgerEntry(s.deps.Paths, update.DeployLedgerEntry{
		Action: "prewarm", UpdateID: staged.UpdateID, Version: staged.Result.Version, Sequence: staged.Result.Sequence,
		Channel: staged.Result.Channel, Trigger: trigger,
		Reason: fmt.Sprintf("prewarm-aot finished in %s (%d flow mount(s))", took, len(s.deps.PrewarmFlows)),
	}); err != nil {
		return err
	}
	return nil
}

func tailLines(text string, n int) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " | ")
}
