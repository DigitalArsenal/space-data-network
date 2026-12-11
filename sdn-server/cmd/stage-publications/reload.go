package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// An opt-in, process-local equivalent of xargs -0. Only input options can
// change. Files are posted by the operator, never by a network request.
func (s *server) reload(ctx context.Context) {
	inbox := filepath.Join(s.root, "inbox")
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		entries, err := os.ReadDir(inbox)
		if err != nil {
			fmt.Fprintln(os.Stderr, "reload:", err)
			return
		}
		for _, e := range entries {
			if !strings.HasSuffix(e.Name(), ".args") || !e.Type().IsRegular() {
				continue
			}
			p := filepath.Join(inbox, e.Name())
			if err = os.Rename(p, p+".active"); err != nil {
				continue
			}
			result := "ok"
			if err = s.appendArgs(ctx, p+".active"); err != nil {
				result = err.Error()
				fmt.Fprintln(os.Stderr, "reload:", err)
			}
			if err = os.WriteFile(p+".status", []byte(result), 0600); err == nil {
				err = os.Rename(p+".status", p+".result")
			}
			if err != nil {
				fmt.Fprintln(os.Stderr, "reload:", err)
			}
			os.Remove(p + ".active")
		}
	}
}

func (s *server) appendArgs(ctx context.Context, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	const max = 1024 * 1024
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return err
	}
	if len(b) < 2 || len(b) > max || b[len(b)-1] != 0 {
		return fmt.Errorf("expected NUL-terminated arguments")
	}
	var input streams
	args := flag.NewFlagSet("reload", flag.ContinueOnError)
	args.SetOutput(io.Discard)
	input.options(args)
	if err = args.Parse(strings.Split(string(b[:len(b)-1]), "\x00")); err != nil {
		return err
	}
	if args.NArg() != 0 || len(input.assets)+len(input.feeds) == 0 {
		return fmt.Errorf("expected only stream or asset options")
	}
	return s.stage(ctx, input)
}
