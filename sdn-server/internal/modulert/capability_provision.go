package modulert

import (
	"fmt"
	"strings"
)

// ProvisionIdentity carries the content-hash identity used for the operator
// capability-policy gate (checkCapabilityPolicy) when the caller has no
// *Module to derive it from — e.g. a compiled flow bundle (see
// flowrt/httpmount.go loadFlowInstance), which is a raw WASM artifact driven
// through the hostcall bridge without ever becoming a *Module.
//
// Loop B1-followup: before this existed, ProvisionBridge's policy gate was
// enforced ONLY when mod != nil. In practice mod is nil at ProvisionBridge's
// one production call site (the flow-bundle mount path) — the gate was
// therefore always skipped there, letting a flow bundle obtain sensitive
// capabilities (wallet_sign, http, storage_write, ...) with no operator
// approval record. ProvisionIdentity lets a mod==nil caller supply the exact
// same three inputs checkCapabilityPolicy needs, so the gate applies
// uniformly regardless of whether the artifact is a *Module or a flow bundle.
type ProvisionIdentity struct {
	// ContentHash is the lowercase hex SHA-256 digest (ContentHashHex) of the
	// artifact's raw, canonical WASM bytes — the SAME bytes an operator
	// hashes to record a CapabilityApproval. For flow bundles this MUST be
	// computed from the portable artifact bytes (post publication-trailer
	// strip, pre-AOT-compile): an AOT-compiled artifact's bytes are
	// platform/runtime-version-specific, so hashing them would make a
	// recorded approval silently stop matching on a different host or
	// libwasmedge version. A blank ContentHash denies every sensitive
	// capability — checkCapabilityPolicy/IsApproved never match a blank
	// identity — so an identity-less caller fails closed rather than
	// bypassing the gate.
	ContentHash string
	// PluginID is display/audit-only, exactly as CapabilityApproval.PluginID
	// — never consulted for the approve/deny decision.
	PluginID string
	// Policy is the operator's persisted capability allowlist. A nil Policy
	// is equivalent to an empty one (checkCapabilityPolicy): default deny.
	Policy *CapabilityPolicyStore
	// PluginFamily is the artifact manifest's family (Manifest.PluginFamily).
	// A data_proxy artifact is provisioned under dataProxyRefusedCapabilities.
	PluginFamily string
	// DataProxy provisions the artifact as a data_proxy whatever its family:
	// the host serves it in the source route class (flowrt.FlowMountDeps).
	DataProxy bool
	// RequestDriven provisions the artifact for an HTTP mount (stack #2906):
	// it answers one request and holds no copy of what it fetches, so its
	// requests carry exactly the headers it set (HostBridge.ExactHeaders).
	RequestDriven bool
}

// DataProxyFamily is the manifest family of a data_proxy artifact (stack
// #2360, owner 2026-12-14): it serves an external source by pass-through and
// keeps only the source's one $DSR.
const DataProxyFamily = "DATA_PROXY"

// dataProxyRefusedCapabilities are the grants a data_proxy artifact may never
// hold. A data_proxy manifest that declares one does not load (fail closed).
// It persists no records, so it has no use for record ingest.
var dataProxyRefusedCapabilities = []string{"storage_ingest"}

// Lookup returns the registered factory for a capability: the exact
// registration if there is one, otherwise the longest matching family prefix
// (RegisterFamily — used by the open-ended "secrets:<lane>" family).
func (r *CapabilityRegistry) Lookup(capability string) (BridgeCapFactory, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.lookupLocked(capability)
}

// ProvisionBridge restricts the bridge's granted set to exactly the given
// capability list and registers a handler from the registry for each one.
// Unlike the tolerant module path (which logs and skips capabilities the node
// cannot serve), this REJECTS: it returns an error naming every capability the
// registry has no factory for, so callers can refuse to load an artifact whose
// declared capability set the host cannot satisfy.
//
// mod may be nil for artifacts that are not driven through the Module
// invocation surface (e.g. compiled flow bundles); factories must tolerate a
// nil module. When mod is nil, identity supplies the content-hash identity
// for the capability-policy gate below (see ProvisionIdentity); when mod is
// non-nil, identity is ignored in favor of the Module's own identity — the
// two are never merged, so a caller cannot smuggle an approval past a real
// module's actual content hash.
func ProvisionBridge(bridge *HostBridge, reg *CapabilityRegistry, capabilities []string, mod *Module, identity ProvisionIdentity) error {
	if bridge == nil {
		return fmt.Errorf("provision bridge: bridge is nil")
	}

	// Operator capability policy gate (loop B1 — defensive hardening, FAIL
	// CLOSED; extended to mod==nil callers in loop B1-followup): the same
	// check module.go instantiateWASM applies to the generic module load
	// path now ALSO runs for flow bundles — there is no branch that skips
	// this gate. A flow bundle requesting a sensitive capability with no
	// recorded approval for its content hash is denied exactly like a
	// module would be.
	contentHash := identity.ContentHash
	pluginID := identity.PluginID
	policy := identity.Policy
	family := identity.PluginFamily
	if mod != nil {
		contentHash = mod.ContentHash()
		pluginID = ""
		family = ""
		if manifest := mod.Manifest(); manifest != nil {
			pluginID = manifest.PluginID
			family = manifest.PluginFamily
		}
		policy = nil
		if nodeCtx := mod.NodeContext(); nodeCtx != nil {
			policy = nodeCtx.CapabilityPolicy
		}
	}
	dataProxy := strings.EqualFold(strings.TrimSpace(family), DataProxyFamily) || identity.DataProxy
	if dataProxy {
		for _, refused := range dataProxyRefusedCapabilities {
			for _, capability := range capabilities {
				if capability == refused {
					return fmt.Errorf("data_proxy %q declares %s: a data_proxy serves its source by pass-through and persists no records", pluginID, refused)
				}
			}
		}
	}
	if err := checkCapabilityPolicy(policy, contentHash, pluginID, capabilities); err != nil {
		return err
	}
	bridge.dataProxy = dataProxy
	bridge.requestDriven = identity.RequestDriven

	// Producer identity for provenance. Capability handlers that stamp who
	// produced a record (caps/storage.go) read this off the bridge, so a FLOW
	// bundle attributes its records to its own program id instead of an empty
	// producer. mod != nil already carries its manifest id; mod == nil (the
	// flow-bundle path) is exactly the case that used to have none.
	bridge.producerID = pluginID

	granted := make(map[string]bool, len(capabilities))
	for _, c := range capabilities {
		granted[c] = true
	}
	bridge.granted = granted

	var missing []string
	for _, capability := range capabilities {
		if bridgeServedCapabilities[capability] {
			continue // the bridge answers these operations itself (Dispatch, DispatchTyped)
		}
		var factory BridgeCapFactory
		ok := false
		if reg != nil {
			factory, ok = reg.Lookup(capability)
		}
		if !ok {
			missing = append(missing, capability)
			continue
		}
		bridge.RegisterCapHandler(capPrefixFromName(capability), factory(mod, bridge))
	}
	if len(missing) > 0 {
		return fmt.Errorf("host cannot satisfy required capabilities: %s", strings.Join(missing, ", "))
	}
	return nil
}

// bridgeServedCapabilities are the capabilities whose operations the HostBridge answers itself (clock.*,
// random.bytes): a flow bundle declaring them needs no registered factory, as a module loaded through NewModule
// never did.
var bridgeServedCapabilities = map[string]bool{"clock": true, "random": true}
