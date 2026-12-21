package update

// FLOW PACKAGES: signed flow bundles (runtime.wasm + flow.json + optional
// artifact.json / children/*.wasm), their node config, and their capability
// approvals delivered through the signed release channel (stack #3424).
//
// A flow package uses the same org.spacedatanetwork.update.v1 manifest, the
// same ML-DSA-65 SDN-UPDATE-MANIFEST-V1 signature and node trust roots, and
// the same feed origin as CLI and UI bundles:
//
//   - target {kind: "flow-bundle", platform: "any", arch: "any"};
//   - modules[]: every file it carries under flow/ with its sha256
//     (flow/runtime.wasm and flow/flow.json are required);
//   - flow: {flow_id, kind, mount_path, config, intervals, capabilities,
//     hot_reload, restart_required};
//   - optional compatibility.bundle_versions and optional envelope (per-node
//     encrypted carrier).
//
// Installed state lives per flow_id under updates/flows/state.json with up to
// five verified rollback slots under updates/flows/rollback/<safe-flow-id>/.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// TargetKindFlowBundle is the target.kind of a flow payload on the signed
	// release channel (stack #3424).
	TargetKindFlowBundle = "flow-bundle"

	flowDirName       = "flow"
	flowsUpdatesDir   = "flows"
	flowStateFile     = "state.json"
	flowPackagesDir   = "packages"
	flowRollbackDir   = "rollback"
	flowLockName      = ".install.lock"
	flowStateSchema   = "org.spacedatanetwork.update.flows.v1"
	flowPackageSchema = "org.spacedatanetwork.update.flow.v1"
	flowSlotSchema    = "org.spacedatanetwork.update.flow-rollback.v1"
	// flowRollbackKeep keeps up to five verified rollback slots per flow.
	flowRollbackKeep = 5
)

// ManifestFlowPayload describes a flow bundle carried by a signed
// target.kind == "flow-bundle" manifest. Because CanonicalManifestBytes signs
// the entire JSON document, every field here is covered by the ML-DSA-65
// release signature.
type ManifestFlowPayload struct {
	// FlowID is the canonical program ID of the flow (e.g.
	// "com.digitalarsenal.flows.swpc-realtime").
	FlowID string `json:"flow_id"`
	// Kind is "service" (timer-served cron flow), "mount" (HTTP-mounted flow),
	// "both", or empty (infer from existing mounts/services or flow.json).
	Kind string `json:"kind,omitempty"`
	// MountPath optionally names the HTTP mux path when Kind includes "mount".
	MountPath string `json:"mount_path,omitempty"`
	// Config carries node-config entries served via plugin.getConfig.
	Config map[string]any `json:"config,omitempty"`
	// Intervals optionally overrides timer intervals (triggerId -> Go duration).
	Intervals map[string]string `json:"intervals,omitempty"`
	// Capabilities lists the sensitive capabilities approved by the release
	// signer for this flow's verified runtime.wasm content hash.
	Capabilities []string `json:"capabilities,omitempty"`
	// HotReload controls whether the node may hot-replace the flow without a
	// full daemon restart. Defaults to true when nil and RestartRequired is false.
	HotReload *bool `json:"hot_reload,omitempty"`
	// RestartRequired forces a controlled restart instead of hot replacement.
	RestartRequired bool `json:"restart_required,omitempty"`
}

// NeedsRestart reports whether applying this flow payload requires a full
// daemon restart rather than hot flow replacement.
func (f *ManifestFlowPayload) NeedsRestart() bool {
	if f == nil {
		return false
	}
	if f.RestartRequired {
		return true
	}
	if f.HotReload != nil && !*f.HotReload {
		return true
	}
	return false
}

// flowRequiredFiles are the files every flow package carries relative to flow/.
var flowRequiredFiles = []string{"runtime.wasm", "flow.json"}

// flowFilePath reports whether a modules[] path names a file a flow package
// may carry under flow/, and returns it relative to flow/.
func flowFilePath(p string) (string, bool) {
	cleaned := path.Clean(filepath.ToSlash(p))
	rel, ok := strings.CutPrefix(cleaned, flowDirName+"/")
	if !ok || rel == "" || strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, "..") {
		return "", false
	}
	switch rel {
	case "runtime.wasm", "flow.json", "artifact.json":
		return rel, true
	}
	child, ok := strings.CutPrefix(rel, "children/")
	if ok && child != "" && !strings.Contains(child, "/") && !strings.HasPrefix(child, ".") && strings.HasSuffix(strings.ToLower(child), ".wasm") {
		return rel, true
	}
	return "", false
}

// isValidFlowID validates a flow program ID for safe on-disk layout.
func isValidFlowID(id string) bool {
	id = strings.TrimSpace(id)
	if id == "" || len(id) > 160 {
		return false
	}
	if strings.ContainsAny(id, `/\`) || strings.Contains(id, "..") || strings.HasPrefix(id, ".") {
		return false
	}
	for _, r := range id {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// assertFlowPackageShape enforces the structural rules of a flow-bundle manifest.
func (m *Manifest) assertFlowPackageShape() error {
	if m.Flow == nil || !isValidFlowID(m.Flow.FlowID) {
		return errors.New("a flow package requires a valid flow.flow_id")
	}
	switch strings.TrimSpace(m.Flow.Kind) {
	case "", "service", "mount", "both":
	default:
		return fmt.Errorf("unsupported flow package kind %q", m.Flow.Kind)
	}
	if mp := strings.TrimSpace(m.Flow.MountPath); mp != "" && !strings.HasPrefix(mp, "/api/") {
		return fmt.Errorf("flow package mount_path %q must start with /api/", mp)
	}
	for _, capName := range m.Flow.Capabilities {
		if strings.TrimSpace(capName) == "" {
			return errors.New("flow package capabilities must not contain empty entries")
		}
	}
	if len(m.Modules) == 0 {
		return errors.New("a flow package names its files in modules")
	}
	have := make(map[string]bool, len(m.Modules))
	for _, module := range m.Modules {
		rel, ok := flowFilePath(module.Path)
		if !ok {
			return fmt.Errorf("flow package file %q is not an allowed artifact under %s/", module.Path, flowDirName)
		}
		have[rel] = true
	}
	for _, name := range flowRequiredFiles {
		if !have[name] {
			return fmt.Errorf("flow package is missing %s/%s", flowDirName, name)
		}
	}
	if m.Envelope != nil {
		if len(m.Envelope.Recipients) == 0 {
			return errors.New("flow package envelope has no recipients")
		}
		if m.Envelope.Schema != EnvelopeSchemaV1 {
			return fmt.Errorf("unsupported update envelope schema %q", m.Envelope.Schema)
		}
	}
	return nil
}

// FlowPackage records one installed flow package under updates/flows/state.json.
type FlowPackage struct {
	Schema          string            `json:"schema"`
	FlowID          string            `json:"flow_id"`
	UpdateID        string            `json:"update_id"`
	Version         string            `json:"version"`
	Sequence        int64             `json:"sequence"`
	Channel         string            `json:"channel"`
	Kind            string            `json:"kind,omitempty"`
	MountPath       string            `json:"mount_path,omitempty"`
	Dir             string            `json:"dir"`
	WasmSHA256      string            `json:"wasm_sha256"`
	Files           map[string]string `json:"files"`
	Config          map[string]any    `json:"config,omitempty"`
	Intervals       map[string]string `json:"intervals,omitempty"`
	Capabilities    []string          `json:"capabilities,omitempty"`
	RestartRequired bool              `json:"restart_required,omitempty"`
	InstalledAt     string            `json:"installed_at"`
}

// FlowState holds every installed flow package indexed by flow_id.
type FlowState struct {
	Schema string                  `json:"schema"`
	Flows  map[string]*FlowPackage `json:"flows"`
}

// FlowRollbackSlot records one backed-up previous flow version for rollback.
type FlowRollbackSlot struct {
	Schema      string       `json:"schema"`
	FlowID      string       `json:"flow_id"`
	SlotID      string       `json:"slot_id"`
	CreatedAt   string       `json:"created_at"`
	Dir         string       `json:"dir,omitempty"`
	HadPrevious bool         `json:"had_previous"`
	Previous    *FlowPackage `json:"previous,omitempty"`
}

// FlowsRoot is where flow packages, state, and rollback slots live.
func FlowsRoot(paths Paths) string { return filepath.Join(paths.Updates, flowsUpdatesDir) }

// FlowStatePath is updates/flows/state.json.
func FlowStatePath(paths Paths) string { return filepath.Join(FlowsRoot(paths), flowStateFile) }

// FlowPackageDir returns the on-disk bundle directory for pkg.
func FlowPackageDir(paths Paths, pkg *FlowPackage) string {
	if pkg == nil || !isValidFlowID(pkg.FlowID) || !isPackageDirName(pkg.Dir) {
		return ""
	}
	return filepath.Join(FlowsRoot(paths), flowPackagesDir, pkg.FlowID, pkg.Dir)
}

// LoadFlowState reads updates/flows/state.json, returning an empty state when
// absent.
func LoadFlowState(paths Paths) (*FlowState, error) {
	data, err := os.ReadFile(FlowStatePath(paths))
	if errors.Is(err, fs.ErrNotExist) {
		return &FlowState{Schema: flowStateSchema, Flows: map[string]*FlowPackage{}}, nil
	}
	if err != nil {
		return nil, err
	}
	var state FlowState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("read flow update state: %w", err)
	}
	if state.Schema != flowStateSchema {
		return nil, fmt.Errorf("unsupported flow update state schema %q", state.Schema)
	}
	if state.Flows == nil {
		state.Flows = map[string]*FlowPackage{}
	}
	return &state, nil
}

// ActiveFlowPackage returns the installed FlowPackage for flowID, or nil.
func ActiveFlowPackage(paths Paths, flowID string) (*FlowPackage, error) {
	state, err := LoadFlowState(paths)
	if err != nil {
		return nil, err
	}
	return state.Flows[strings.TrimSpace(flowID)], nil
}

func saveFlowState(paths Paths, state *FlowState) error {
	if state == nil {
		return errors.New("flow state is nil")
	}
	state.Schema = flowStateSchema
	if state.Flows == nil {
		state.Flows = map[string]*FlowPackage{}
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(FlowsRoot(paths), 0o755); err != nil {
		return err
	}
	return writeFileAtomic(FlowStatePath(paths), append(data, '\n'), 0o644)
}

// FlowInstall holds one fetched flow package and its verification options.
type FlowInstall struct {
	Manifest    []byte
	Carrier     []byte
	Verify      VerifyOptions
	Key         *EnvelopeKey
	Trigger     string
	SignalKeyID string
}

// StagedFlowPackage is a verified, extracted flow bundle awaiting prewarm and
// atomic commit.
type StagedFlowPackage struct {
	Manifest     *Manifest
	Result       *VerifyResult
	FlowID       string
	WorkDir      string
	FlowDir      string
	WasmPath     string
	WasmSHA256   string
	Files        map[string]string
	SigningKeyID string
}

// Cleanup removes the temporary staging directory.
func (s *StagedFlowPackage) Cleanup() {
	if s != nil && strings.TrimSpace(s.WorkDir) != "" {
		_ = os.RemoveAll(s.WorkDir)
	}
}

// StageFlowPackage verifies a fetched flow package manifest and carrier
// against the node's trust roots and extracts its verified flow/ files into a
// staging directory under updates/flows/. Nothing in the live node is mutated.
func StageFlowPackage(paths Paths, in FlowInstall) (*StagedFlowPackage, error) {
	manifest, err := ParseManifest(in.Manifest)
	if err != nil {
		return nil, err
	}
	if !manifest.IsFlowPackage() {
		return nil, fmt.Errorf("%s is not a flow package", manifest.UpdateID)
	}
	if _, err := manifest.Validate(manifest.Bundle.Hash, in.Verify); err != nil {
		return nil, err
	}
	bundle, err := OpenPayload(manifest, in.Carrier, in.Key)
	if err != nil {
		return nil, err
	}
	result, err := manifest.VerifyPayload(in.Carrier, bundle, in.Verify)
	if err != nil {
		return nil, err
	}

	root := FlowsRoot(paths)
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}
	work, err := os.MkdirTemp(root, ".incoming-")
	if err != nil {
		return nil, err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(work)
		}
	}()

	archiveName, err := bundleFileName(manifest.Bundle.Format)
	if err != nil {
		return nil, err
	}
	archive := filepath.Join(work, archiveName)
	if err := os.WriteFile(archive, bundle, 0o644); err != nil {
		return nil, err
	}
	extracted := filepath.Join(work, "bundle")
	if err := extractBundleArchive(archive, manifest.Bundle.Format, extracted); err != nil {
		return nil, fmt.Errorf("extract flow package: %w", err)
	}
	bundleRoot, err := locateBundleRoot(extracted)
	if err != nil {
		return nil, err
	}
	if err := validateIncomingBundle(bundleRoot, result.Version); err != nil {
		return nil, err
	}
	if _, err := verifyModuleTargets(bundleRoot, manifest.Modules); err != nil {
		return nil, err
	}
	files := make(map[string]string, len(manifest.Modules))
	for _, module := range manifest.Modules {
		rel, _ := flowFilePath(module.Path)
		files[rel] = strings.ToLower(module.Hash)
	}
	flowDir := filepath.Join(bundleRoot, flowDirName)
	if err := assertOnlyFlowFiles(flowDir, files); err != nil {
		return nil, err
	}
	wasmPath := filepath.Join(flowDir, "runtime.wasm")
	wasmHash, err := sha256FileHex(wasmPath)
	if err != nil {
		return nil, fmt.Errorf("hash staged flow runtime.wasm: %w", err)
	}
	if wasmHash != files["runtime.wasm"] {
		return nil, fmt.Errorf("staged flow runtime.wasm hash mismatch")
	}

	cleanup = false
	return &StagedFlowPackage{
		Manifest:     manifest,
		Result:       result,
		FlowID:       strings.TrimSpace(manifest.Flow.FlowID),
		WorkDir:      work,
		FlowDir:      flowDir,
		WasmPath:     wasmPath,
		WasmSHA256:   wasmHash,
		Files:        files,
		SigningKeyID: manifest.Signing.KeyID,
	}, nil
}

// FlowPackageSupersededError reports a flow package refused because the same
// or a newer sequence is already installed for that flow_id.
type FlowPackageSupersededError struct {
	FlowID            string
	UpdateID          string
	Sequence          int64
	Installed         string
	InstalledSequence int64
}

func (e *FlowPackageSupersededError) Error() string {
	return fmt.Sprintf("flow package %s (%s, sequence %d) not installed: %s (sequence %d) is already installed",
		e.UpdateID, e.FlowID, e.Sequence, e.Installed, e.InstalledSequence)
}

var flowInstallMu sync.Mutex

// CommitFlowPackage atomically promotes a staged flow package into
// updates/flows/packages/<flow_id>/<sequence>/, captures a verified rollback
// slot for the prior version (if any), writes the APPLY deploy ledger entry,
// and updates updates/flows/state.json.
func CommitFlowPackage(paths Paths, staged *StagedFlowPackage, trigger, signalKeyID string) (*FlowPackage, *FlowRollbackSlot, error) {
	if staged == nil || staged.Manifest == nil || staged.Manifest.Flow == nil {
		return nil, nil, errors.New("staged flow package is required")
	}
	root := FlowsRoot(paths)
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, nil, err
	}

	flowInstallMu.Lock()
	defer flowInstallMu.Unlock()
	lock, err := lockFileWait(root, flowLockName)
	if err != nil {
		return nil, nil, err
	}
	defer lock.Release()

	state, err := LoadFlowState(paths)
	if err != nil {
		return nil, nil, err
	}
	prev := state.Flows[staged.FlowID]
	if prev != nil && prev.Sequence >= staged.Result.Sequence {
		return nil, nil, &FlowPackageSupersededError{
			FlowID:            staged.FlowID,
			UpdateID:          staged.Manifest.UpdateID,
			Sequence:          staged.Result.Sequence,
			Installed:         prev.UpdateID,
			InstalledSequence: prev.Sequence,
		}
	}

	// Capture rollback slot BEFORE swapping.
	slot, err := createFlowRollbackSlot(paths, staged.FlowID, prev)
	if err != nil {
		return nil, nil, fmt.Errorf("create flow rollback slot: %w", err)
	}

	dirName := strconv.FormatInt(staged.Result.Sequence, 10)
	pkgParent := filepath.Join(root, flowPackagesDir, staged.FlowID)
	if err := os.MkdirAll(pkgParent, 0o755); err != nil {
		return nil, nil, err
	}
	dest := filepath.Join(pkgParent, dirName)
	if err := os.RemoveAll(dest); err != nil {
		return nil, nil, err
	}
	if err := os.Rename(staged.FlowDir, dest); err != nil {
		return nil, nil, fmt.Errorf("promote flow package: %w", err)
	}
	staged.FlowDir = dest
	staged.WasmPath = filepath.Join(dest, "runtime.wasm")

	pkg := &FlowPackage{
		Schema:          flowPackageSchema,
		FlowID:          staged.FlowID,
		UpdateID:        staged.Manifest.UpdateID,
		Version:         staged.Result.Version,
		Sequence:        staged.Result.Sequence,
		Channel:         staged.Result.Channel,
		Kind:            strings.TrimSpace(staged.Manifest.Flow.Kind),
		MountPath:       strings.TrimSpace(staged.Manifest.Flow.MountPath),
		Dir:             dirName,
		WasmSHA256:      staged.WasmSHA256,
		Files:           cloneStringMap(staged.Files),
		Config:          cloneAnyMap(staged.Manifest.Flow.Config),
		Intervals:       cloneStringMap(staged.Manifest.Flow.Intervals),
		Capabilities:    append([]string(nil), staged.Manifest.Flow.Capabilities...),
		RestartRequired: staged.Manifest.Flow.NeedsRestart(),
		InstalledAt:     time.Now().UTC().Format(time.RFC3339),
	}

	// Record APPLY in the deploy ledger BEFORE flipping state.json.
	entry := DeployLedgerEntry{
		Action:      "apply",
		UpdateID:    pkg.UpdateID,
		Version:     pkg.Version,
		Sequence:    pkg.Sequence,
		Channel:     pkg.Channel,
		Trigger:     trigger,
		SignalKeyID: signalKeyID,
		Reason:      fmt.Sprintf("flow %s package applied (slot %s)", pkg.FlowID, slot.SlotID),
	}
	if prev != nil {
		entry.FromVersion = prev.Version
		entry.FromSequence = prev.Sequence
	}
	if err := RecordDeployLedgerEntry(paths, entry); err != nil {
		_ = os.RemoveAll(dest)
		return nil, nil, err
	}

	state.Flows[pkg.FlowID] = pkg
	if err := saveFlowState(paths, state); err != nil {
		return nil, nil, err
	}
	pruneFlowPackages(pkgParent, dirName)
	pruneFlowRollbackSlots(filepath.Join(root, flowRollbackDir, pkg.FlowID), slot.SlotID)
	return pkg, slot, nil
}

// RecordFlowHealthPassed writes the HEALTH-PASSED deploy ledger line for a
// flow package that passed hot-reload or install health verification.
func RecordFlowHealthPassed(paths Paths, pkg *FlowPackage, trigger, signalKeyID, detail string) error {
	if pkg == nil {
		return errors.New("flow package is required")
	}
	return RecordDeployLedgerEntry(paths, DeployLedgerEntry{
		Action:      "health-passed",
		UpdateID:    pkg.UpdateID,
		Version:     pkg.Version,
		Sequence:    pkg.Sequence,
		Channel:     pkg.Channel,
		Trigger:     trigger,
		SignalKeyID: signalKeyID,
		Reason:      detail,
	})
}

// RollbackFlowPackage reverts updates/flows/state.json to the rollback slot,
// quarantines failedUpdateID under updates/failed/, and writes health-failed,
// rollback, and health-reverted deploy ledger entries.
func RollbackFlowPackage(paths Paths, pkg *FlowPackage, slot *FlowRollbackSlot, trigger, signalKeyID, reason string) error {
	if pkg == nil {
		return errors.New("flow package is required")
	}
	flowInstallMu.Lock()
	defer flowInstallMu.Unlock()
	root := FlowsRoot(paths)
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}
	lock, err := lockFileWait(root, flowLockName)
	if err != nil {
		return err
	}
	defer lock.Release()

	_ = RecordDeployLedgerEntry(paths, DeployLedgerEntry{
		Action:      "health-failed",
		UpdateID:    pkg.UpdateID,
		Version:     pkg.Version,
		Sequence:    pkg.Sequence,
		Channel:     pkg.Channel,
		Trigger:     trigger,
		SignalKeyID: signalKeyID,
		Reason:      reason,
	})

	state, err := LoadFlowState(paths)
	if err != nil {
		return err
	}
	if slot != nil && slot.HadPrevious && slot.Previous != nil {
		prevDir := FlowPackageDir(paths, slot.Previous)
		if prevDir != "" && slot.Dir != "" {
			if _, statErr := os.Stat(filepath.Join(prevDir, "runtime.wasm")); os.IsNotExist(statErr) {
				if copyErr := copyDirFiles(filepath.Join(slot.Dir, flowDirName), prevDir); copyErr != nil {
					return fmt.Errorf("restore flow rollback slot files: %w", copyErr)
				}
			}
		}
		state.Flows[pkg.FlowID] = slot.Previous
	} else {
		delete(state.Flows, pkg.FlowID)
	}
	if err := saveFlowState(paths, state); err != nil {
		return err
	}

	// Quarantine the failed update_id so feed-check does not retry it.
	if err := os.MkdirAll(filepath.Join(paths.Failed, pkg.UpdateID), 0o700); err != nil {
		return fmt.Errorf("quarantine failed flow update %s: %w", pkg.UpdateID, err)
	}

	_ = RecordDeployLedgerEntry(paths, DeployLedgerEntry{
		Action:      "rollback",
		UpdateID:    pkg.UpdateID,
		Version:     pkg.Version,
		Sequence:    pkg.Sequence,
		Channel:     pkg.Channel,
		Rollback:    true,
		Trigger:     trigger,
		SignalKeyID: signalKeyID,
		Reason:      reason,
	})
	_ = RecordDeployLedgerEntry(paths, DeployLedgerEntry{
		Action:      "health-reverted",
		UpdateID:    pkg.UpdateID,
		Version:     pkg.Version,
		Sequence:    pkg.Sequence,
		Channel:     pkg.Channel,
		Rollback:    true,
		Trigger:     trigger,
		SignalKeyID: signalKeyID,
		Reason:      reason,
	})
	return nil
}

// ListFlowRollbackSlots lists rollback slots for flowID, newest first.
func ListFlowRollbackSlots(paths Paths, flowID string) ([]FlowRollbackSlot, error) {
	if !isValidFlowID(flowID) {
		return nil, nil
	}
	base := filepath.Join(FlowsRoot(paths), flowRollbackDir, flowID)
	entries, err := os.ReadDir(base)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var slots []FlowRollbackSlot
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(base, entry.Name(), "slot.json"))
		if err != nil {
			continue
		}
		var slot FlowRollbackSlot
		if json.Unmarshal(raw, &slot) == nil && slot.Schema == flowSlotSchema {
			slot.Dir = filepath.Join(base, entry.Name())
			slots = append(slots, slot)
		}
	}
	sort.Slice(slots, func(i, j int) bool { return slots[i].SlotID > slots[j].SlotID })
	return slots, nil
}

func createFlowRollbackSlot(paths Paths, flowID string, prev *FlowPackage) (*FlowRollbackSlot, error) {
	slotID := fmt.Sprintf("%d", time.Now().UTC().UnixNano())
	slotDir := filepath.Join(FlowsRoot(paths), flowRollbackDir, flowID, slotID)
	if err := os.MkdirAll(slotDir, 0o755); err != nil {
		return nil, err
	}
	slot := &FlowRollbackSlot{
		Schema:      flowSlotSchema,
		FlowID:      flowID,
		SlotID:      slotID,
		CreatedAt:   time.Now().UTC().Format(time.RFC3339),
		Dir:         slotDir,
		HadPrevious: prev != nil,
		Previous:    prev,
	}
	if prev != nil {
		if prevDir := FlowPackageDir(paths, prev); prevDir != "" {
			if err := copyDirFiles(prevDir, filepath.Join(slotDir, flowDirName)); err != nil {
				return nil, fmt.Errorf("copy previous flow package to rollback slot: %w", err)
			}
		}
	}
	raw, err := json.MarshalIndent(slot, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := writeFileAtomic(filepath.Join(slotDir, "slot.json"), append(raw, '\n'), 0o644); err != nil {
		return nil, err
	}
	return slot, nil
}

func assertOnlyFlowFiles(flowDir string, files map[string]string) error {
	return filepath.WalkDir(flowDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(flowDir, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel == "." || rel == "children" {
				return nil
			}
			return fmt.Errorf("flow package carries an unexpected directory %s/%s", flowDirName, rel)
		}
		if _, ok := files[rel]; !ok || !d.Type().IsRegular() {
			return fmt.Errorf("flow package carries %s/%s, which its manifest does not name", flowDirName, rel)
		}
		return nil
	})
}

func pruneFlowPackages(parent, current string) {
	entries, err := os.ReadDir(parent)
	if err != nil {
		return
	}
	var dirs []int64
	for _, entry := range entries {
		if entry.IsDir() && isPackageDirName(entry.Name()) {
			n, _ := strconv.ParseInt(entry.Name(), 10, 64)
			dirs = append(dirs, n)
		}
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i] > dirs[j] })
	kept := 0
	for _, n := range dirs {
		name := strconv.FormatInt(n, 10)
		if name == current || kept < flowRollbackKeep-1 {
			if name != current {
				kept++
			}
			continue
		}
		_ = os.RemoveAll(filepath.Join(parent, name))
	}
}

func pruneFlowRollbackSlots(parent, current string) {
	entries, err := os.ReadDir(parent)
	if err != nil {
		return
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() {
			names = append(names, entry.Name())
		}
	}
	sort.Slice(names, func(i, j int) bool { return names[i] > names[j] })
	kept := 0
	for _, name := range names {
		if name == current || kept < flowRollbackKeep-1 {
			if name != current {
				kept++
			}
			continue
		}
		_ = os.RemoveAll(filepath.Join(parent, name))
	}
}

func copyDirFiles(src, dst string) error {
	if _, err := os.Stat(src); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("refusing non-regular file %s in flow rollback slot", rel)
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		defer in.Close()
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			_ = out.Close()
			return err
		}
		return out.Close()
	})
}

func sha256FileHex(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneAnyMap(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	raw, err := json.Marshal(in)
	if err != nil {
		out := make(map[string]any, len(in))
		for k, v := range in {
			out[k] = v
		}
		return out
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil
	}
	return out
}
