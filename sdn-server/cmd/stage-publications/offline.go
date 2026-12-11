package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"time"
)

// startOfflineKubo uses only an isolated repository, dynamic loopback ports
// and the offline Kubo API. Neither the staging host nor its callers ever
// need to open the repository config or handle a node identity.
func startOfflineKubo(ctx context.Context) (string, func(), error) {
	dir, err := os.MkdirTemp("", "sdn-stage-ipfs-")
	if err != nil {
		return "", nil, err
	}
	var daemon *exec.Cmd
	cleanup := func() {
		if daemon != nil && daemon.Process != nil {
			daemon.Process.Signal(os.Interrupt)
			daemon.Wait()
		}
		os.RemoveAll(dir) // This exact directory is a disposable, privately owned Kubo repository.
	}
	cmd := func(args ...string) *exec.Cmd {
		c := exec.CommandContext(ctx, "ipfs", args...)
		c.Env = []string{"IPFS_PATH=" + dir, "HOME=" + dir, "PATH=" + os.Getenv("PATH")}
		return c
	}
	for _, args := range [][]string{
		{"init", "--empty-repo", "--profile=test"},
		{"config", "Addresses.API", "/ip4/127.0.0.1/tcp/0"},
		{"config", "Addresses.Gateway", "/ip4/127.0.0.1/tcp/0"},
	} {
		if err = cmd(args...).Run(); err != nil {
			cleanup()
			return "", nil, fmt.Errorf("isolated ipfs %s: %w", args[0], err)
		}
	}
	daemon = cmd("daemon", "--offline")
	if err = daemon.Start(); err != nil {
		cleanup()
		return "", nil, err
	}
	localhost := regexp.MustCompile("^/ip4/127[.]0[.]0[.]1/tcp/([0-9]+)\\s*$")
	for range 200 {
		api, e := os.ReadFile(filepath.Join(dir, "api"))
		if e == nil {
			if match := localhost.FindSubmatch(api); match != nil {
				return "http://127.0.0.1:" + string(match[1]), cleanup, nil
			}
		}
		select {
		case <-ctx.Done():
			cleanup()
			return "", nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	cleanup()
	return "", nil, errors.New("no offline ipfs API after 10s")
}
