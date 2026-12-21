package node

// FLOW PAYLOADS ON THE SIGNED RELEASE CHANNEL (stack #3424).
//
// A flow-bundle payload travels through the same signed release channel as CLI
// and UI bundles:
//   - index: <feedBaseUrl>/flow-bundle/<channel>/any/any/index.json
//   - signed manifest: org.spacedatanetwork.update.v1 (ML-DSA-65 under
//     SDN-UPDATE-MANIFEST-V1, verified against the node's trust roots)
//   - verified bundle files under flow/ (runtime.wasm, flow.json, optional
//     artifact.json and children/*.wasm), plus signed flow.config,
//     flow.intervals, flow.capabilities, and hot_reload / restart_required.
//
// Apply sequence (driven by feed-check or gossipsub signal):
//   1. Verify manifest + carrier against trust roots & feed boundary.
//   2. Acquire the node deploy lock (ACQUIRE).
//   3. Prewarm AOT into the node's AOT cache BEFORE swapping (PREWARM).
//   4. Capture rollback slot + promote files + write APPLY ledger line.
//   5. Apply signed capability approvals for the verified portable wasm hash
//      and hot-replace matching ServiceFlow / MountedFlow without a full node
//      restart when allowed (or signal restart only when needed).
//   6. On success: write HEALTH-PASSED (trigger=feed-check|signal), release lock.
//      On failure: roll back to prior slot + prior FlowStore + prior approvals,
//      quarantine failed update_id, write HEALTH-FAILED / ROLLBACK /
//      HEALTH-REVERTED, raise update_failed alert, release lock.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/flatsqldrv"
	"github.com/spacedatanetwork/sdn-server/internal/flowrt"
	"github.com/spacedatanetwork/sdn-server/internal/modulert"
	"github.com/spacedatanetwork/sdn-server/internal/ops"
	"github.com/spacedatanetwork/sdn-server/internal/update"
)

// FlowApplyRequest carries one verified, prewarmed, committed flow package to
// the running daemon's flow host for hot replacement or restart scheduling.
type FlowApplyRequest struct {
	FlowID          string
	UpdateID        string
	Version         string
	Sequence        int64
	Channel         string
	Kind            string
	MountPath       string
	FlowDir         string
	WasmPath        string
	Config          map[string]any
	Intervals       map[string]string
	Capabilities    []string
	RestartRequired bool
	SigningKeyID    string
	Trigger         string
}

// FlowApplyResult describes how the running daemon applied a flow package.
type FlowApplyResult struct {
	HotReloaded  bool
	NeedsRestart bool
	Detail       string
}

// httpStatusError records a non-200 HTTP response from update fetch so callers
// can distinguish an absent optional index (404) from an unreachable feed.
type httpStatusError struct {
	URL        string
	StatusCode int
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("%s returned HTTP %d", e.URL, e.StatusCode)
}

// checkFlowFeed checks <feedBaseUrl>/flow-bundle/<channel>/any/any/index.json
// and applies any newer signed flow packages for this channel under the deploy
// lock, with AOT prewarm, rollback slot, and hot replacement when allowed.
func (s *UpdateSignalSubscriber) checkFlowFeed(ctx context.Context, immediate bool) (applied int, resultErr error) {
	indexURL, err := update.ProviderFlowFeedIndexURL(s.feed.String(), s.deps.Channel)
	if err != nil {
		return 0, err
	}
	fetchCtx, cancel := context.WithTimeout(ctx, signalFetchTimeout)
	raw, err := s.fetch(fetchCtx, indexURL, 16<<20)
	cancel()
	if err != nil {
		var statusErr *httpStatusError
		if errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusNotFound {
			// A feed that has not published flow-bundle yet is not an error.
			return 0, nil
		}
		return 0, &feedReadError{operation: "fetch flow update index", err: err}
	}
	feed, err := update.ParseProviderFeed(raw)
	if err != nil {
		return 0, &feedReadError{operation: "parse flow update index", err: err}
	}
	flowState, err := update.LoadFlowState(s.deps.Paths)
	if err != nil {
		return 0, fmt.Errorf("load installed flow update state: %w", err)
	}
	candidates := feed.SelectFlowCandidates(update.FlowFeedSelection{
		Channel: s.deps.Channel,
		InstalledSequence: func(flowID string) int64 {
			if pkg := flowState.Flows[flowID]; pkg != nil {
				return pkg.Sequence
			}
			return 0
		},
		Exclude: func(entry update.ProviderFeedUpdate) bool {
			return update.HasFailedUpdate(s.deps.Paths, entry.UpdateID)
		},
	})
	if len(candidates) == 0 {
		return 0, nil
	}

	var lastErr error
	for _, entry := range candidates {
		if err := entry.AssertUnderFeed(s.feed); err != nil {
			lastErr = &feedInstallError{id: entry.UpdateID, err: err}
			s.reportFailure("flow-feed-install", entry.UpdateID, err)
			continue
		}
		signal := update.SignalFromFeedEntry(entry, s.feed.String(), s.deps.Now(), false)
		ok, err := s.applyFlowEntry(ctx, signal, "feed-check")
		if errors.Is(err, update.ErrDeployLockBusy) {
			return applied, fmt.Errorf("%w: %v", errFeedCheckDeferred, err)
		}
		var superseded *update.FlowPackageSupersededError
		if errors.As(err, &superseded) {
			log.Infof("%v", err)
			continue
		}
		if err != nil {
			lastErr = &feedInstallError{id: entry.UpdateID, err: err}
			s.reportFailure("flow-feed-install", entry.UpdateID, err)
			continue
		}
		if ok {
			applied++
		}
	}
	return applied, lastErr
}

// handleFlowSignal processes a gossipsub signal for target.kind == "flow-bundle".
func (s *UpdateSignalSubscriber) handleFlowSignal(ctx context.Context, signal *update.Signal, checked func()) {
	var installed int64
	if flowID := strings.TrimSpace(signal.FlowID); flowID != "" {
		if active, err := update.ActiveFlowPackage(s.deps.Paths, flowID); err == nil && active != nil {
			installed = active.Sequence
		}
	}
	if err := signal.Verify(update.SignalVerifyOptions{
		TrustedRoots:    s.deps.TrustedRoots,
		Kind:            update.TargetKindFlowBundle,
		Channel:         s.deps.Channel,
		CurrentSequence: installed,
		Now:             s.deps.Now(),
		FeedBaseURL:     s.feed.String(),
	}); err != nil {
		log.Debugf("flow package signal %s not actionable here: %v", signal.UpdateID, err)
		return
	}
	if signal.Rollback {
		log.Warnf("flow package signal %s declares a source-lineage ROLLBACK; this box will NOT install it automatically.", signal.UpdateID)
		return
	}
	if update.HasFailedUpdate(s.deps.Paths, signal.UpdateID) {
		log.Warnf("flow package signal %s refused: quarantined in updates/failed/%s.", signal.UpdateID, signal.UpdateID)
		return
	}
	checked()
	if _, err := s.applyFlowEntry(ctx, signal, "signal"); err != nil {
		var superseded *update.FlowPackageSupersededError
		if errors.As(err, &superseded) {
			log.Infof("%v", err)
			return
		}
		log.Errorf("Flow package %s not installed: %v", signal.UpdateID, err)
		s.deps.Alerts.Raise(ops.KindUpdateFailed, signal.UpdateID, ops.SeverityError, err.Error())
		return
	}
}

// applyFlowEntry fetches, verifies, prewarms, commits (with rollback slot),
// hot-replaces (or triggers restart when required), and ledgers one signed
// flow-bundle update under the box's deploy lock.
func (s *UpdateSignalSubscriber) applyFlowEntry(ctx context.Context, signal *update.Signal, trigger string) (bool, error) {
	s.flowMu.Lock()
	defer s.flowMu.Unlock()

	if update.HasFailedUpdate(s.deps.Paths, signal.UpdateID) {
		return false, fmt.Errorf("flow update %s is quarantined in updates/failed", signal.UpdateID)
	}

	fetchCtx, cancel := context.WithTimeout(ctx, signalFetchTimeout)
	defer cancel()

	manifestBytes, err := s.fetch(fetchCtx, signal.ManifestURL, maxManifestFetchBytes)
	if err != nil {
		return false, fmt.Errorf("fetch flow manifest: %w", err)
	}
	parsed, err := update.ParseManifest(manifestBytes)
	if err != nil {
		return false, fmt.Errorf("parse flow manifest: %w", err)
	}
	if err := signalMatchesManifest(signal, parsed, 0); err != nil {
		return false, err
	}
	if !parsed.IsFlowPackage() || parsed.Flow == nil {
		return false, fmt.Errorf("manifest %s is not a flow-bundle", parsed.UpdateID)
	}
	flowID := strings.TrimSpace(parsed.Flow.FlowID)
	var installedSeq int64
	if active, err := update.ActiveFlowPackage(s.deps.Paths, flowID); err != nil {
		return false, fmt.Errorf("read installed flow state for %s: %w", flowID, err)
	} else if active != nil {
		installedSeq = active.Sequence
	}
	if parsed.Sequence != nil && *parsed.Sequence <= installedSeq {
		return false, nil
	}

	verifyOpts := update.HostVerifyOptions(s.deps.TrustedRoots, installedSeq, s.deps.Now())
	verifyOpts.RunningBundleVersion = s.runningVersion()
	if _, err := parsed.Validate(parsed.Bundle.Hash, verifyOpts); err != nil {
		return false, fmt.Errorf("verify flow manifest: %w", err)
	}

	var key *update.EnvelopeKey
	if parsed.Envelope != nil {
		if s.deps.EnvelopeKey == nil {
			return false, errors.New("this flow update is sealed and this node has no key to open it")
		}
		if key, err = s.deps.EnvelopeKey(); err != nil {
			return false, fmt.Errorf("load this node's envelope key: %w", err)
		}
		if !parsed.AddressedTo(key.KeyID) {
			return false, fmt.Errorf("flow update %s is not sealed for this node", parsed.UpdateID)
		}
	}

	carrierLimit := int64(maxCarrierFetchBytes)
	if signal.WasmSize < 0 || signal.WasmSize > carrierLimit {
		return false, fmt.Errorf("flow update carrier size %d is outside the download limit", signal.WasmSize)
	}
	if signal.WasmSize > 0 {
		carrierLimit = signal.WasmSize
	}
	carrierBytes, err := s.fetch(fetchCtx, signal.CarrierURL, carrierLimit)
	if err != nil {
		return false, fmt.Errorf("fetch flow carrier: %w", err)
	}
	if err := signalMatchesManifest(signal, parsed, len(carrierBytes)); err != nil {
		return false, err
	}

	staged, err := update.StageFlowPackage(s.deps.Paths, update.FlowInstall{
		Manifest:    manifestBytes,
		Carrier:     carrierBytes,
		Verify:      verifyOpts,
		Key:         key,
		Trigger:     trigger,
		SignalKeyID: signal.Signing.KeyID,
	})
	if err != nil {
		return false, fmt.Errorf("stage flow package: %w", err)
	}
	defer staged.Cleanup()

	// Acquire the box deploy lock (ACQUIRE -> ... -> RELEASE).
	lockWait := s.deps.LockWait
	if lockWait <= 0 {
		lockWait = 15 * time.Minute
	}
	lock, err := update.AcquireDeployLock(ctx, s.deps.Paths, update.DeployLockRequest{
		Holder:   trigger,
		UpdateID: staged.Manifest.UpdateID,
		Version:  staged.Result.Version,
		Sequence: staged.Result.Sequence,
		Channel:  staged.Result.Channel,
		Wait:     lockWait,
	})
	if err != nil {
		return false, err
	}
	releaseReason := "flow update finished"
	defer func() {
		lock.Release(releaseReason)
	}()

	// Prewarm AOT BEFORE swapping the live flow.
	prewarmFn := s.deps.PrewarmFlow
	if prewarmFn == nil {
		prewarmFn = defaultPrewarmFlowAOT
	}
	prewarmStart := time.Now()
	prewarmTook, err := prewarmFn(ctx, staged.FlowID, staged.FlowDir)
	if err != nil {
		releaseReason = "flow prewarm failed"
		return false, fmt.Errorf("prewarm flow %s: %w", staged.FlowID, err)
	}
	if prewarmTook <= 0 {
		prewarmTook = time.Since(prewarmStart)
	}
	if err := update.RecordDeployLedgerEntry(s.deps.Paths, update.DeployLedgerEntry{
		Action:      "prewarm",
		UpdateID:    staged.Manifest.UpdateID,
		Version:     staged.Result.Version,
		Sequence:    staged.Result.Sequence,
		Channel:     staged.Result.Channel,
		Trigger:     trigger,
		SignalKeyID: signal.Signing.KeyID,
		Reason:      fmt.Sprintf("flow %s AOT prewarm finished in %s", staged.FlowID, prewarmTook.Round(time.Millisecond)),
	}); err != nil {
		releaseReason = "flow prewarm ledger write failed"
		return false, err
	}

	// Capture rollback slot, promote package files, write APPLY ledger line.
	pkg, slot, err := update.CommitFlowPackage(s.deps.Paths, staged, trigger, signal.Signing.KeyID)
	if err != nil {
		releaseReason = "flow commit failed"
		return false, err
	}

	pkgDir := update.FlowPackageDir(s.deps.Paths, pkg)
	applyReq := FlowApplyRequest{
		FlowID:          pkg.FlowID,
		UpdateID:        pkg.UpdateID,
		Version:         pkg.Version,
		Sequence:        pkg.Sequence,
		Channel:         pkg.Channel,
		Kind:            pkg.Kind,
		MountPath:       pkg.MountPath,
		FlowDir:         pkgDir,
		WasmPath:        filepath.Join(pkgDir, "runtime.wasm"),
		Config:          pkg.Config,
		Intervals:       pkg.Intervals,
		Capabilities:    append([]string(nil), pkg.Capabilities...),
		RestartRequired: pkg.RestartRequired,
		SigningKeyID:    staged.SigningKeyID,
		Trigger:         trigger,
	}

	var result FlowApplyResult
	if s.deps.ApplyFlow != nil {
		result, err = s.deps.ApplyFlow(ctx, applyReq)
		if err != nil {
			releaseReason = "flow apply failed and rolled back"
			if rbErr := update.RollbackFlowPackage(s.deps.Paths, pkg, slot, trigger, signal.Signing.KeyID, err.Error()); rbErr != nil {
				log.Errorf("Flow package %s rollback error: %v", pkg.UpdateID, rbErr)
			}
			s.deps.Alerts.Raise(ops.KindUpdateFailed, pkg.UpdateID, ops.SeverityError, fmt.Sprintf("Flow update %s (%s) failed and was rolled back: %v", pkg.UpdateID, pkg.FlowID, err))
			return false, fmt.Errorf("apply flow %s: %w", pkg.FlowID, err)
		}
	} else {
		result = FlowApplyResult{HotReloaded: !pkg.RestartRequired, NeedsRestart: pkg.RestartRequired, Detail: fmt.Sprintf("flow %s staged and committed", pkg.FlowID)}
	}

	detail := strings.TrimSpace(result.Detail)
	if detail == "" {
		if result.HotReloaded {
			detail = fmt.Sprintf("flow %s hot-replaced without daemon restart", pkg.FlowID)
		} else if result.NeedsRestart {
			detail = fmt.Sprintf("flow %s installed; restart scheduled", pkg.FlowID)
		} else {
			detail = fmt.Sprintf("flow %s applied", pkg.FlowID)
		}
	}
	if err := update.RecordFlowHealthPassed(s.deps.Paths, pkg, trigger, signal.Signing.KeyID, detail); err != nil {
		releaseReason = "flow health-passed ledger write failed"
		return false, err
	}
	s.deps.Alerts.Clear(ops.KindUpdateFailed, pkg.UpdateID)
	log.Infof("Flow package %s (%s version %s sequence %d) applied via %s: %s",
		pkg.UpdateID, pkg.FlowID, pkg.Version, pkg.Sequence, trigger, detail)

	if result.NeedsRestart && s.deps.RestartForFlow != nil {
		if rerr := s.deps.RestartForFlow(ctx, pkg); rerr != nil {
			log.Warnf("Flow package %s restart trigger failed: %v", pkg.UpdateID, rerr)
		}
	}
	return true, nil
}

func defaultPrewarmFlowAOT(_ context.Context, _ string, flowDir string) (time.Duration, error) {
	started := time.Now()
	cacheDir := flatsqldrv.DefaultAOTCacheDir()
	if strings.TrimSpace(cacheDir) == "" {
		return time.Since(started), nil
	}
	if _, _, err := flowrt.PrewarmFlowAOT(flowDir, nil, cacheDir); err != nil {
		return 0, err
	}
	return time.Since(started), nil
}

func (n *Node) prewarmSignedFlow(_ context.Context, _ string, flowDir string) (time.Duration, error) {
	started := time.Now()
	cacheDir := flatsqldrv.DefaultAOTCacheDir()
	var store *flowrt.FlowStore
	if n.flowManager != nil {
		store = n.flowManager.Store()
	}
	if _, _, err := flowrt.PrewarmFlowAOT(flowDir, store, cacheDir); err != nil {
		return 0, err
	}
	return time.Since(started), nil
}

// applySignedFlowUpdate installs a verified signed flow bundle into FlowStore,
// records its signed capability approvals keyed by portable WASM content hash,
// and hot-replaces running ServiceFlow / MountedFlow instances when allowed.
// On any error, prior FlowStore contents and newly added approvals are restored.
func (n *Node) applySignedFlowUpdate(ctx context.Context, req FlowApplyRequest) (FlowApplyResult, error) {
	if n == nil {
		return FlowApplyResult{}, errors.New("node is unavailable")
	}
	wasmBytes, err := os.ReadFile(req.WasmPath)
	if err != nil {
		return FlowApplyResult{}, fmt.Errorf("read verified flow wasm: %w", err)
	}
	flowJSON, err := os.ReadFile(filepath.Join(req.FlowDir, "flow.json"))
	if err != nil {
		return FlowApplyResult{}, fmt.Errorf("read verified flow.json: %w", err)
	}
	artifactMeta, _ := os.ReadFile(filepath.Join(req.FlowDir, "artifact.json"))

	// Enforce node module-signature policy if configured and compute portable
	// content hash for capability policy approvals.
	var sigPolicy *modulert.ModuleSignaturePolicy
	if nodeCtx, ncErr := n.buildModuleNodeContextWithPolicy(); ncErr == nil && nodeCtx != nil {
		sigPolicy = nodeCtx.ModuleSignaturePolicy
	}
	portableBytes, _, err := modulert.EnforceModuleSignaturePolicy(sigPolicy, wasmBytes)
	if err != nil {
		return FlowApplyResult{}, fmt.Errorf("flow %s signature policy: %w", req.FlowID, err)
	}
	contentHash := modulert.ContentHashHex(portableBytes)

	// Record signed capability approvals (tracking newly added ones for rollback).
	var addedCaps []string
	if n.capabilityPolicy != nil && len(req.Capabilities) > 0 {
		for _, capName := range req.Capabilities {
			capName = strings.TrimSpace(capName)
			if capName == "" || n.capabilityPolicy.IsApproved(contentHash, capName) {
				continue
			}
			if _, aerr := n.capabilityPolicy.Approve(modulert.CapabilityApproval{
				ModuleHash: contentHash,
				Capability: capName,
				PluginID:   req.FlowID,
				ApprovedBy: "signed-update:" + req.SigningKeyID,
				Note:       fmt.Sprintf("update_id=%s trigger=%s", req.UpdateID, req.Trigger),
			}); aerr != nil {
				for _, added := range addedCaps {
					_ = n.capabilityPolicy.Revoke(contentHash, added)
				}
				return FlowApplyResult{}, fmt.Errorf("record capability approval %s for %s: %w", capName, req.FlowID, aerr)
			}
			addedCaps = append(addedCaps, capName)
		}
	}
	revertApprovals := func() {
		if n.capabilityPolicy == nil {
			return
		}
		for _, added := range addedCaps {
			_ = n.capabilityPolicy.Revoke(contentHash, added)
		}
	}

	// Backup and install into FlowStore (if FlowManager is active).
	var (
		prevStoreHad  bool
		prevWasm      []byte
		prevFlowJSON  []byte
		prevArtifact  []byte
		flowStore     *flowrt.FlowStore
	)
	if n.flowManager != nil {
		flowStore = n.flowManager.Store()
		if _, gerr := flowStore.Get(req.FlowID); gerr == nil {
			prevStoreHad = true
			prevWasm, _ = os.ReadFile(flowStore.WASMPath(req.FlowID))
			prevFlowJSON, _ = os.ReadFile(flowStore.FlowJSONPath(req.FlowID))
			prevArtifact, _ = os.ReadFile(filepath.Join(filepath.Dir(flowStore.WASMPath(req.FlowID)), "artifact.json"))
		}
		if err := flowStore.Install(req.FlowID, wasmBytes, flowJSON, artifactMeta); err != nil {
			revertApprovals()
			return FlowApplyResult{}, fmt.Errorf("install flow %s into flow store: %w", req.FlowID, err)
		}
	}
	revertStore := func() {
		if flowStore == nil {
			return
		}
		if prevStoreHad {
			_ = flowStore.Install(req.FlowID, prevWasm, prevFlowJSON, prevArtifact)
		} else {
			_ = flowStore.Remove(req.FlowID)
		}
	}

	if req.RestartRequired {
		return FlowApplyResult{
			HotReloaded:  false,
			NeedsRestart: true,
			Detail:       fmt.Sprintf("flow %s installed; manifest requires restart", req.FlowID),
		}, nil
	}

	// Hot-replace running ServiceFlow and/or MountedFlow without restarting the node.
	hotSwapped := 0
	var swappedTargets []string

	if n.plugins != nil {
		if existing, ok := n.plugins.Get(req.FlowID).(*flowrt.ServiceFlow); ok && existing != nil {
			if err := existing.HotReload(req.FlowDir, req.Intervals, req.Config); err != nil {
				revertStore()
				revertApprovals()
				return FlowApplyResult{}, err
			}
			hotSwapped++
			swappedTargets = append(swappedTargets, "service:"+req.FlowID)
		}
	}

	for _, mf := range n.mountedFlows {
		if mf == nil {
			continue
		}
		matches := mf.ProgramID() == req.FlowID ||
			strings.TrimSpace(mf.FlowRef()) == req.FlowID ||
			(req.MountPath != "" && mf.MountPath() == req.MountPath)
		if !matches {
			continue
		}
		if err := mf.HotReload(req.FlowDir, req.Config); err != nil {
			revertStore()
			revertApprovals()
			return FlowApplyResult{}, err
		}
		hotSwapped++
		swappedTargets = append(swappedTargets, "mount:"+mf.MountPath())
	}

	if hotSwapped > 0 {
		return FlowApplyResult{
			HotReloaded:  true,
			NeedsRestart: false,
			Detail:       fmt.Sprintf("hot-replaced %s without daemon restart", strings.Join(swappedTargets, ", ")),
		}, nil
	}

	// Brand-new flow not yet running on this node.
	if req.Kind == "mount" {
		return FlowApplyResult{
			HotReloaded:  false,
			NeedsRestart: true,
			Detail:       fmt.Sprintf("flow %s installed into flow store; restart required to bind new HTTP mount", req.FlowID),
		}, nil
	}

	// Try hot-registering a brand-new timer service flow into plugins.Manager.
	nodeCtx, err := n.buildModuleNodeContextWithPolicy()
	if err != nil {
		revertStore()
		revertApprovals()
		return FlowApplyResult{}, fmt.Errorf("build module node context: %w", err)
	}
	if len(req.Config) > 0 {
		cfgCopy := *nodeCtx
		cfgCopy.Config = req.Config
		nodeCtx = &cfgCopy
	}
	execTimeout := n.config.Modules.ScheduledInvokeTimeout
	if execTimeout <= 0 {
		execTimeout = defaultFlowServiceExecutionTimeout
	}
	deps := flowrt.FlowMountDeps{
		CapRegistry:      n.buildCapRegistry(),
		NodeCtx:          nodeCtx,
		MaxMemoryPages:   n.config.Flows.MaxMemoryPages,
		ExecutionTimeout: execTimeout,
		AOTCacheDir:      flatsqldrv.DefaultAOTCacheDir(),
		SourceFlows:      flowrt.SourceRouteFlows(n.config.Flows.Mounts),
		Store:            flowStore,
	}
	if sourceStore := n.Sources(); sourceStore != nil {
		deps.SourceRecordSink = sourceStore.KeepProbeRecord
	}
	sf, err := flowrt.LoadFlowService(req.FlowDir, req.Intervals, deps)
	if err != nil {
		revertStore()
		revertApprovals()
		return FlowApplyResult{}, fmt.Errorf("load new flow service %s: %w", req.FlowID, err)
	}
	if n.plugins != nil {
		if err := n.plugins.Register(sf); err != nil {
			_ = sf.Close()
			revertStore()
			revertApprovals()
			return FlowApplyResult{}, fmt.Errorf("register new flow service %s: %w", req.FlowID, err)
		}
		if _, err := n.plugins.StartLateRegistered(sf); err != nil {
			_ = sf.Close()
			revertStore()
			revertApprovals()
			return FlowApplyResult{}, fmt.Errorf("start new flow service %s: %w", req.FlowID, err)
		}
	}
	return FlowApplyResult{
		HotReloaded:  true,
		NeedsRestart: false,
		Detail:       fmt.Sprintf("hot-installed new flow service %s without daemon restart", req.FlowID),
	}, nil
}
