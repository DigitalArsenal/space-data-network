package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/spf13/cobra"

	"github.com/spacedatanetwork/sdn-server/internal/node"
)

// handleUpdateCheckNow serves /api/v1/admin/update/check-now: POST runs the
// node's feed check at once (the same code as the periodic check: index,
// signatures, deploy lock, prewarm, helper hand-off, minus the rollout wait),
// GET reports the last check. Admin only, by the /api/v1/admin/ prefix. It is
// no second install path: the feed-check code installs (stack #3078).
func handleUpdateCheckNow(n *node.Node) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var (
			status  node.FeedCheckStatus
			started bool
			err     error
		)
		switch r.Method {
		case http.MethodGet:
			status, err = n.UpdateCheckStatus()
		case http.MethodPost:
			status, started, err = n.UpdateCheckNow()
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			if started {
				w.WriteHeader(http.StatusAccepted)
			} else {
				w.WriteHeader(http.StatusConflict)
			}
		}
		_ = json.NewEncoder(w).Encode(status)
	}
}

var (
	updateCheckNowWait time.Duration
	updateCheckNowJSON bool
)

var updateCheckNowCmd = &cobra.Command{
	Use:   "check-now",
	Short: "Run this node's feed check now (the signed update channel), and wait for its result",
	Long: "Asks the running daemon, over its loopback admin API, to run its feed check at once. " +
		"It is the same code as the periodic check: the feed's signed index and manifest are verified " +
		"against the bundle's trust roots, the install takes the deploy lock, the new build prewarms its " +
		"AOT cache, and only then the helper stops the daemon, swaps and restarts it. The rollout wait " +
		"is the one thing skipped. Admin only. This is how a roll is triggered; do not run `update install` by hand.",
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := newAdminClient(cmd)
		if err != nil {
			return err
		}
		const path = "/api/v1/admin/update/check-now"
		var status node.FeedCheckStatus
		if err := client.postJSON(cmd.Context(), path, map[string]any{}, &status, ""); err != nil {
			return err
		}
		out := cmd.OutOrStdout()
		deadline := time.Now().Add(updateCheckNowWait)
		for status.State == "running" && time.Now().Before(deadline) {
			select {
			case <-cmd.Context().Done():
				return cmd.Context().Err()
			case <-time.After(2 * time.Second):
			}
			if err := client.get(cmd.Context(), path, &status); err != nil {
				// The daemon stops for the swap: a lost connection after an
				// install was handed off is the roll, not a failure.
				fmt.Fprintf(out, "check_now=connection_lost error=%q (the daemon may be restarting for an update; read the ledger)\n", err.Error())
				return nil
			}
		}
		if updateCheckNowJSON {
			enc := json.NewEncoder(out)
			enc.SetIndent("", "  ")
			return enc.Encode(status)
		}
		fmt.Fprintf(out, "check_now=%s started_at=%s finished_at=%s\n", status.Result, status.StartedAt, status.FinishedAt)
		if status.Detail != "" {
			fmt.Fprintf(out, "detail=%s\n", status.Detail)
		}
		if status.State == "running" {
			fmt.Fprintln(out, "check_now=running (still working after the wait; read the deploy ledger)")
		}
		if status.Result == "failed" || status.Result == "feed-unreachable" {
			return fmt.Errorf("feed check %s: %s", status.Result, status.Detail)
		}
		return nil
	},
}

func init() {
	updateCheckNowCmd.Flags().DurationVar(&updateCheckNowWait, "wait", 40*time.Minute, "how long to wait for the check (the prewarm and the deploy lock wait count)")
	updateCheckNowCmd.Flags().BoolVar(&updateCheckNowJSON, "json", false, "print the check's status as JSON")
	updateCmd.AddCommand(updateCheckNowCmd)
}
