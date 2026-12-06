package main

import (
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// TestChannelsRetentionRootKeySignIn (stack #1702): on a node with admin auth
// on and no local console, `channels retention` with no session token and no
// --api-url signs in with the root key of the node --config names, as `sync
// subscribe` does, and reads and sets a channel's rule.
func TestChannelsRetentionRootKeySignIn(t *testing.T) {
	exe := publicationBinary(t)
	d := newPublicationDaemon(t, exe, "retention-root-key", "", "", "keep-all")
	raw, err := os.ReadFile(d.cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg := strings.Replace(string(raw), "  local_console: true\n", "", 1)
	if cfg == string(raw) || !strings.Contains(cfg, "  require_auth: true\n") {
		t.Fatal("test daemon config does not have admin auth on without the local console")
	}
	if err := os.WriteFile(d.cfg, []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	d.start(t)

	// The wall is up: the read the command makes is refused without a session.
	d.request(t, "GET", "/api/v1/sync/defaults", "", nil, http.StatusUnauthorized)

	run := func(args ...string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, exe, append([]string{"--config", d.cfg, "channels", "retention"}, args...)...)
		cmd.Dir = d.root
		for _, kv := range d.env {
			if !strings.HasPrefix(kv, "SDN_SESSION_TOKEN=") && !strings.HasPrefix(kv, "SDN_API_URL=") {
				cmd.Env = append(cmd.Env, kv)
			}
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("channels retention %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	// The node keeps channel rules in channel-subscriptions.json beside its
	// store; the rule of a channel with no lane yet is listed nowhere else.
	rule := func() string {
		t.Helper()
		var found string
		_ = filepath.WalkDir(d.root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() || entry.Name() != "channel-subscriptions.json" {
				return nil
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var body struct {
				Lanes []struct {
					ChannelID string `json:"channel_id"`
					Retention string `json:"retention"`
				} `json:"lanes"`
			}
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Fatalf("%s: %v", path, err)
			}
			for _, c := range body.Lanes {
				if c.ChannelID == "catalog-producer-OCM" {
					found = c.Retention
				}
			}
			return nil
		})
		return found
	}

	before := run()
	if !regexp.MustCompile(`(?m)^CAT\s+replace-current$`).MatchString(before) || !strings.Contains(before, "CHANNEL") {
		t.Fatalf("read did not list the node's rules:\n%s", before)
	}
	if got := rule(); got == "replace-current" {
		t.Fatal("catalog-producer-OCM is replace-current before it was set")
	}
	run("catalog-producer-OCM", "replace-current")
	if got := rule(); got != "replace-current" {
		t.Fatalf("node keeps catalog-producer-OCM as %q after the set, want replace-current", got)
	}
	after := run()
	t.Logf("channels retention after the set:\n%s", after)
}
