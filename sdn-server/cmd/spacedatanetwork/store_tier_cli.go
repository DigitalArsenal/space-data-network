package main

// store-tier: the remote tier's operator actions (storage.remote, stack
// #3224), run against the node that holds the store:
//
//	spacedatanetwork store-tier seed      replicate every routed file; wait for zero lag
//	spacedatanetwork store-tier verify    manifests against the object store and the local files
//	spacedatanetwork store-tier cutover   seed, then evict every chunk the tier may
//	spacedatanetwork store-tier rollback  fetch every chunk back; clear the evicted-paths record
//	spacedatanetwork store-tier status    the tier's state
//
// A cutover is reversible by rollback; after a rollback reports every chunk
// local, storage.remote may be removed from the config.

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/QRP"
	"github.com/spf13/cobra"

	"github.com/spacedatanetwork/sdn-server/internal/api"
)

var storeTierCmd = &cobra.Command{
	Use:       "store-tier <seed|verify|cutover|rollback|status>",
	Short:     "Seed, verify, cut over to or roll back from the remote tier (storage.remote)",
	Args:      cobra.ExactArgs(1),
	ValidArgs: []string{"seed", "verify", "cutover", "rollback", "status"},
	RunE: func(cmd *cobra.Command, args []string) error {
		action := args[0]
		method, path := http.MethodPost, api.RemoteTierHealthPath+"/"+action
		switch action {
		case "seed", "verify", "cutover", "rollback":
		case "status":
			method, path = http.MethodGet, api.RemoteTierHealthPath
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
			return fmt.Errorf("store-tier %s: daemon unavailable at %s: %w", action, c.baseURL, err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if resp.StatusCode == http.StatusNotFound {
			return fmt.Errorf("store-tier %s: this node has no remote tier (storage.remote is not configured)", action)
		}
		ok, text, err := renderQRPRow(body)
		if err != nil {
			return fmt.Errorf("store-tier %s: HTTP %d: %v", action, resp.StatusCode, err)
		}
		fmt.Fprint(cmd.OutOrStdout(), text)
		if !ok || resp.StatusCode/100 != 2 {
			return fmt.Errorf("store-tier %s did not complete", action)
		}
		return nil
	},
}

func init() { rootCmd.AddCommand(storeTierCmd) }

// renderQRPRow prints one $QRP frame: a table's first row as "name: value"
// lines, or an error frame's code and message. ok is false for an error
// frame or a row whose "ok" column is false.
func renderQRPRow(body []byte) (bool, string, error) {
	if len(body) < 8 {
		return false, "", fmt.Errorf("short answer (%d bytes)", len(body))
	}
	n := int(binary.LittleEndian.Uint32(body))
	if n+4 > len(body) || n < 8 || string(body[8:12]) != "$QRP" {
		return false, "", fmt.Errorf("answer is not a $QRP frame")
	}
	q := QRP.GetRootAsQRP(body[4:4+n], 0)
	if QRP.EnumNamesqrpKind[q.KIND()] == "Error" {
		return false, fmt.Sprintf("error: %s: %s\n", q.ERROR_CODE(), q.MESSAGE()), nil
	}
	var b strings.Builder
	ok := true
	if q.ROWSLength() == 0 {
		return false, "", fmt.Errorf("the table has no row")
	}
	var row QRP.QRPRow
	q.ROWS(&row, 0)
	var col QRP.QRPColumn
	var v QRP.QRPValue
	for i := 0; i < q.COLUMNSLength() && i < row.CELLSLength(); i++ {
		q.COLUMNS(&col, i)
		row.CELLS(&v, i)
		var s string
		switch v.KIND() {
		case 1:
			s = fmt.Sprint(v.BOOL_VALUE())
			if string(col.NAME()) == "ok" && !v.BOOL_VALUE() {
				ok = false
			}
		case 2:
			s = fmt.Sprint(v.INT_VALUE())
		case 3:
			s = fmt.Sprintf("%.3f", v.FLOAT_VALUE())
		case 4:
			s = string(v.TEXT_VALUE())
		default:
			s = ""
		}
		if unit := string(col.UNIT()); unit != "" && s != "" {
			s += " " + unit
		}
		fmt.Fprintf(&b, "%s: %s\n", col.NAME(), s)
	}
	return ok, b.String(), nil
}
