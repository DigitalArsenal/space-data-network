package main

// prewarm_aot.go: `spacedatanetwork prewarm-aot` AOT-compiles the FlatSQL
// engine (and the engine-link shim) into the machine-wide AOT cache the
// daemon reads at startup. Production daemons open the engine with
// WithPrecompiledAOTCache and NEVER invoke the WasmEdge AOT compiler on the
// service path; on a cache miss they fall back to the interpreter, which is
// ~100x slower for query workloads. An operator runs this once per host — as
// the SAME user/HOME the daemon runs under, so the cache dir resolves
// identically — to populate the cache. Idempotent: a second run is a fast
// no-op.

import (
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/config"
	"github.com/spacedatanetwork/sdn-server/internal/flatsqlrt"
	"github.com/spacedatanetwork/sdn-server/internal/flowrt"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
	"github.com/spacedatanetwork/sdn-server/internal/storage/format2"
	"github.com/spacedatanetwork/sdn-server/internal/storage/format4"
	"github.com/spf13/cobra"
)

var (
	prewarmAOTCacheDir string
	prewarmAOTFlows    []string
)

var prewarmAOTCmd = &cobra.Command{
	Use:   "prewarm-aot",
	Short: "Precompile the FlatSQL engine AOT artifact into the daemon's cache",
	Long: `Precompile the FlatSQL-WASM engine (and the engine-link shim) into the
machine-wide AOT artifact cache the daemon reads at startup.

Production daemons open the engine with a precompiled-only cache and never
invoke the WasmEdge AOT compiler on the service path; on a cache miss they
fall back to the interpreter, which is ~100x slower for query workloads. Run
this once per host to populate the cache so daemon startup finds a native
artifact instead of interpreting.

FLOWS. The same is true, and worse, for flow modules: a timer-served ingest
flow that misses its artifact runs interpreted for its whole run — tens of
minutes on a small host instead of seconds. Pass --config and every flow that
config declares under flows.services is prewarmed too, resolved exactly the way
the daemon resolves it; --flow prewarms an individual flow (program ID, bundle
directory, or .wasm path) without a config.

--cache-dir defaults to the exact directory the daemon resolves
(os.UserCacheDir()/flatsql-aot, i.e. $XDG_CACHE_HOME/flatsql-aot), so run this
as the SAME user/HOME the daemon runs under or the daemon won't find the
artifact. A daemon started with PrivateTmp/ProtectHome resolves a DIFFERENT
directory than a shell on the same box — check the daemon's "AOT artifact
unavailable" log line for the path it actually wants. The command is
idempotent: a second run finds the cached artifacts and exits fast without
recompiling.`,
	RunE: runPrewarmAOT,
}

func init() {
	prewarmAOTCmd.Flags().StringVar(&prewarmAOTCacheDir, "cache-dir", "", "AOT artifact cache directory (default: the daemon's os.UserCacheDir()/flatsql-aot)")
	prewarmAOTCmd.Flags().StringArrayVar(&prewarmAOTFlows, "flow", nil, "flow to prewarm (program ID, bundle directory, or .wasm path); repeatable. Added to any flows found via --config")
	rootCmd.AddCommand(prewarmAOTCmd)
}

func runPrewarmAOT(cmd *cobra.Command, args []string) error {
	cacheDir := strings.TrimSpace(prewarmAOTCacheDir)
	if cacheDir == "" {
		cacheDir = storage.EngineAOTCacheDir()
	}
	flows, store, err := prewarmFlowTargets(cmd.OutOrStdout())
	if err != nil {
		return err
	}
	if err := prewarmAOTArtifacts(cmd.OutOrStdout(), cacheDir); err != nil {
		return err
	}
	return prewarmFlowAOTArtifacts(cmd.OutOrStdout(), cacheDir, flows, store)
}

// prewarmFlowTargets collects the flows to prewarm: the ones this daemon's
// config declares as services, plus any named with --flow. The config is
// optional — an operator priming one bundle by path should not need one — but
// when it is given, the flow STORE is opened from it so installed-by-program-ID
// references resolve the same way the daemon resolves them.
func prewarmFlowTargets(out io.Writer) ([]string, *flowrt.FlowStore, error) {
	flows := append([]string(nil), prewarmAOTFlows...)
	if strings.TrimSpace(configPath) == "" {
		return flows, nil, nil
	}
	cfg, _, err := config.LoadResolved(configPath)
	if err != nil {
		return nil, nil, fmt.Errorf("load config for flow prewarm: %w", err)
	}
	storagePath := strings.TrimSpace(cfg.Flows.StoragePath)
	var store *flowrt.FlowStore
	if storagePath != "" {
		store, err = flowrt.NewFlowStore(storagePath)
		if err != nil {
			return nil, nil, fmt.Errorf("open flow store %s: %w", storagePath, err)
		}
	}
	for _, service := range cfg.Flows.Services {
		if ref := strings.TrimSpace(service.Flow); ref != "" && !slices.Contains(flows, ref) {
			flows = append(flows, ref)
		}
	}
	fmt.Fprintf(out, "config %s declares %d flow service(s)\n", configPath, len(cfg.Flows.Services))
	return flows, store, nil
}

// prewarmFlowAOTArtifacts compiles each flow into cacheDir.
//
// One flow failing does not stop the others: these are independent modules, and
// an operator priming three ingest flows is better served by two hits and a
// named failure than by a run that stops at the first problem. The failure is
// still reported and still fails the command, so a deploy step notices.
//
// A flow named by program ID that is not installed is skipped, not failed: there
// is nothing to compile, and the daemon does not run it either (a mount answers
// 503 and a service is not started until module delivery installs the bundle).
// The default config mounts the data-retrieval flow at /api/v1/data/ on every
// node, installed or not, and an update's prewarm passes every mount with --flow,
// so failing here kept host-02 from taking 1.2.23 at all (stack #3148). A path
// that does not exist is still a failure: that is a typo, not a bundle to come.
func prewarmFlowAOTArtifacts(out io.Writer, cacheDir string, flows []string, store *flowrt.FlowStore) error {
	var failed []string
	for _, flowRef := range flows {
		path, present, err := flowrt.PrewarmFlowAOT(flowRef, store, cacheDir)
		if err != nil && errors.Is(err, flowrt.ErrFlowNotInstalled) && !strings.ContainsRune(flowRef, os.PathSeparator) && !strings.HasSuffix(flowRef, ".wasm") {
			fmt.Fprintf(out, "  flow %s: not installed, skipped (nothing to compile; the daemon runs it only once it is installed)\n", flowRef)
			continue
		}
		if err != nil {
			fmt.Fprintf(out, "  flow %s: FAILED (%v)\n", flowRef, err)
			failed = append(failed, flowRef)
			continue
		}
		reportPrewarm(out, "flow "+flowRef, path, present)
	}
	if len(failed) > 0 {
		return fmt.Errorf("prewarm failed for %d flow(s): %s", len(failed), strings.Join(failed, ", "))
	}
	return nil
}

// prewarmAOTArtifacts compiles the engine (mandatory) and the engine-link shim
// (best-effort) into cacheDir, printing each artifact path with its status. It
// is factored out of the cobra RunE so tests can drive it against a temp cache
// dir with a captured writer.
func prewarmAOTArtifacts(out io.Writer, cacheDir string) error {
	fmt.Fprintf(out, "prewarming FlatSQL AOT artifacts into %s\n", cacheDir)

	// The engine artifact is the one that matters: without it every daemon
	// query runs INTERPRETED. Fail loud (non-zero exit) if it can't compile —
	// the usual cause is a libwasmedge built without the AOT/LLVM compiler.
	enginePath, enginePresent, err := flatsqlrt.PrewarmEngineAOT(cacheDir)
	if err != nil {
		return fmt.Errorf("prewarm FlatSQL engine AOT artifact: %w\n"+
			"the linked libwasmedge has no AOT compiler — install/point at a libwasmedge built with the AOT (LLVM) compiler and re-run", err)
	}
	reportPrewarm(out, "flatsql engine", enginePath, enginePresent)

	// The engine-link shim only matters for engine-linked flow mounts. Compile
	// it best-effort: the engine compiled above, so the same compiler is
	// available, but a shim failure must never mask the successful engine
	// prewarm. Both share cacheDir under distinct prefixes.
	shimPath, shimPresent, shimErr := flowrt.PrewarmLinkShimAOT(cacheDir)
	if shimErr != nil {
		fmt.Fprintf(out, "  flatsql-link shim: SKIPPED (%v)\n", shimErr)
	} else {
		reportPrewarm(out, "flatsql-link shim", shimPath, shimPresent)
	}

	// The partition-store engine (store format 2, flatsql-ps-threads.wasm):
	// a format-2 instance loads ONLY this THREADS + Interruptible artifact and
	// refuses to start without it (design A30: no interpreter fallback). It
	// is compiled on every host so format 2 can be selected without another
	// prewarm; a compile failure fails the command only on a node that has
	// selected format 2, and is reported everywhere else.
	psPath, psPresent, psErr := flatsqlrt.PrewarmPSThreadsAOT(cacheDir)
	if psErr != nil {
		if format2.Selected() {
			return fmt.Errorf("prewarm the partition-store engine (%s): %w", flatsqlrt.PSThreadsPackage, psErr)
		}
		fmt.Fprintf(out, "  partition-store engine (%s): SKIPPED (%v)\n", flatsqlrt.PSThreadsPackage, psErr)
	} else {
		reportPrewarm(out, "partition-store engine ("+flatsqlrt.PSThreadsPackage+")", psPath, psPresent)
	}

	// The format-4 engine (store format 4, the default; flatsql-p4-threads.wasm):
	// its one threaded instance, like format 2's, loads ONLY this THREADS +
	// Interruptible artifact. Compiled on every host; a failure fails the
	// command on a node that may run format 4 (format4Expected).
	p4Path, p4Present, p4Err := flatsqlrt.PrewarmP4ThreadsAOT(cacheDir)
	if p4Err != nil {
		if format4Expected() {
			return fmt.Errorf("prewarm the format-4 engine (%s): %w", flatsqlrt.P4ThreadsPackage, p4Err)
		}
		fmt.Fprintf(out, "  format-4 engine (%s): SKIPPED (%v)\n", flatsqlrt.P4ThreadsPackage, p4Err)
	} else {
		reportPrewarm(out, "format-4 engine ("+flatsqlrt.P4ThreadsPackage+")", p4Path, p4Present)
	}
	return nil
}

// format4Expected reports whether this process may run store format 4, so
// its engine artifact is mandatory: SDN_STORE_FORMAT=4, or the default (unset)
// where format 4 can run (format4.Runnable).
func format4Expected() bool {
	switch requested, err := format4.Requested(); {
	case err != nil:
		return false
	case opensWithFormat5Engine(requested):
		return true
	case requested == 0:
		ok, _ := format4.Runnable()
		return ok
	}
	return false
}

// opensWithFormat5Engine reports whether a store of this format opens through
// the threaded flatsql-p4 engine, which runs from its AOT artifact only: a
// format-5 store, and a format-4 store, which converts to format 5 at its
// first start. A new store under the default is format 5, so a fresh node
// needs the artifact before its store opens.
func opensWithFormat5Engine(format int) bool {
	return format == 4 || format == 5
}

func reportPrewarm(out io.Writer, label, path string, alreadyPresent bool) {
	status := "compiled"
	if alreadyPresent {
		status = "already present"
	}
	fmt.Fprintf(out, "  %s: %s (%s)\n", label, path, status)
}

// prewarmEngineAOTForDaemon compiles the FlatSQL engine artifacts the store
// opens into the daemon's cache before it opens, and prewarms any installed
// config-declared flows.services[] artifacts so daemon startup/upgrades never
// silently drop timer-served flows into interpreted mode.
func prewarmEngineAOTForDaemon(out io.Writer, cfg *config.Config) error {
	cacheDir := storage.EngineAOTCacheDir()
	path, present, err := flatsqlrt.PrewarmEngineAOT(cacheDir)
	if err != nil {
		return err
	}
	if !present {
		fmt.Fprintf(out, "compiled the FlatSQL engine AOT artifact for this host: %s\n", path)
	}
	if cfg != nil && cfg.Mode != "edge" && strings.TrimSpace(cfg.Storage.Path) != "" {
		if format, err := storage.StoreFormat(cfg.Storage.Path); err == nil && opensWithFormat5Engine(format) {
			start := time.Now()
			path, present, err = flatsqlrt.PrewarmP4ThreadsAOT(cacheDir)
			if err != nil {
				return fmt.Errorf("the format-4 engine (%s): %w", flatsqlrt.P4ThreadsPackage, err)
			}
			if !present {
				fmt.Fprintf(out, "compiled the format-4 engine AOT artifact for this host in %s: %s\n", time.Since(start).Round(time.Second), path)
			}
		}
	}
	return prewarmFlowServicesForDaemon(out, cfg, cacheDir)
}

// prewarmFlowServicesForDaemon compiles installed flows.services[] bundles into
// cacheDir before startFlowServices mounts them. Uninstalled bundles are skipped
// cleanly because module delivery may install them later.
func prewarmFlowServicesForDaemon(out io.Writer, cfg *config.Config, cacheDir string) error {
	if cfg == nil || !cfg.Flows.Enabled || len(cfg.Flows.Services) == 0 {
		return nil
	}
	var store *flowrt.FlowStore
	if storagePath := strings.TrimSpace(cfg.Flows.StoragePath); storagePath != "" {
		var err error
		store, err = flowrt.NewFlowStore(storagePath)
		if err != nil {
			return fmt.Errorf("open flow store %s: %w", storagePath, err)
		}
	}
	var flows []string
	for _, service := range cfg.Flows.Services {
		if ref := strings.TrimSpace(service.Flow); ref != "" && !slices.Contains(flows, ref) {
			flows = append(flows, ref)
		}
	}
	var failed []string
	for _, flowRef := range flows {
		start := time.Now()
		path, present, err := flowrt.PrewarmFlowAOT(flowRef, store, cacheDir)
		if err != nil {
			if os.IsNotExist(err) || errors.Is(err, flowrt.ErrFlowNotInstalled) {
				continue
			}
			fmt.Fprintf(out, "warning: prewarm flow %s AOT artifact failed: %v\n", flowRef, err)
			failed = append(failed, flowRef)
			continue
		}
		if !present {
			fmt.Fprintf(out, "compiled flow %s AOT artifact for this host in %s: %s\n", flowRef, time.Since(start).Round(time.Second), path)
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("flow AOT prewarm failed for %d flow(s): %s", len(failed), strings.Join(failed, ", "))
	}
	return nil
}
