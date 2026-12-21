package main

// kubo-tier: operator actions for the R2-backed Kubo blockstore tier
// (storage.kubo_remote, stack #3225 / #3190):
//
//	spacedatanetwork kubo-tier seed      upload local flatfs blocks to R2
//	spacedatanetwork kubo-tier verify    verify local and remote block parity
//	spacedatanetwork kubo-tier cutover   seed, verify, then drain local flatfs copies
//	spacedatanetwork kubo-tier rollback  restore remote R2 blocks back into local flatfs
//	spacedatanetwork kubo-tier status    report cache and R2 blockstore counters

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/spf13/cobra"

	"github.com/spacedatanetwork/sdn-server/internal/api"
)

var kuboTierCmd = &cobra.Command{
	Use:       "kubo-tier <seed|verify|cutover|rollback|status>",
	Short:     "Seed, verify, cut over to or roll back from the R2 Kubo blockstore (storage.kubo_remote)",
	Args:      cobra.ExactArgs(1),
	ValidArgs: []string{"seed", "verify", "cutover", "rollback", "status"},
	RunE: func(cmd *cobra.Command, args []string) error {
		action := args[0]
		method, path := http.MethodPost, api.KuboRemoteTierPath+"/"+action
		switch action {
		case "seed", "verify", "cutover", "rollback":
		case "status":
			method, path = http.MethodGet, api.KuboRemoteTierPath
		default:
			return fmt.Errorf("unknown action %q (seed, verify, cutover, rollback, status)", action)
		}
		c, err := newAdminClient(cmd)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), 31*time.Minute)
		defer cancel()
		req, err := c.newRequest(ctx, method, path, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Accept", api.StreamContentType)
		hc := *c.http
		hc.Timeout = 31 * time.Minute
		resp, err := hc.Do(req)
		if err != nil {
			return fmt.Errorf("kubo-tier %s: daemon unavailable at %s: %w", action, c.baseURL, err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if resp.StatusCode == http.StatusNotFound {
			return fmt.Errorf("kubo-tier %s: this node has no Kubo R2 blockstore (storage.kubo_remote is not configured)", action)
		}
		ok, text, err := renderQRPRow(body)
		if err != nil {
			return fmt.Errorf("kubo-tier %s: HTTP %d: %v", action, resp.StatusCode, err)
		}
		fmt.Fprint(cmd.OutOrStdout(), text)
		if !ok || resp.StatusCode/100 != 2 {
			return fmt.Errorf("kubo-tier %s did not complete", action)
		}
		return nil
	},
}

func init() { rootCmd.AddCommand(kuboTierCmd) }
