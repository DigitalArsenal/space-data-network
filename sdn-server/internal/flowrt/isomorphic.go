package flowrt

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/MBL"
	piv "github.com/DigitalArsenal/spacedatastandards.org/lib/go/PIV"
	plg "github.com/DigitalArsenal/spacedatastandards.org/lib/go/PLG"
	flatbuffers "github.com/google/flatbuffers/go"

	"github.com/spacedatanetwork/sdn-server/internal/modulert"
	"github.com/spacedatanetwork/sdn-server/internal/wasmrt"
)

const (
	sdsManifestSectionName = "sds.manifest"
	recTrailerMagic        = "$REC"
	recStandardMBL         = "MBL"

	isomorphicConfigPortID   = "config"
	isomorphicArenaAlignment = 8

	defaultIsomorphicMemoryPages uint32 = 4096 // 256 MiB ceiling; grows on demand
	defaultIsomorphicTimeout            = 30 * time.Second
	defaultIsomorphicCostLimit   uint   = 4_000_000_000
)

// IsomorphicChildArtifact supplies the exact raw artifact bytes (with any
// appended SDS $REC publication trailer intact) for one child plugin
// dependency referenced by an isomorphic flow node.
type IsomorphicChildArtifact struct {
	PluginID          string
	WASMBytes         []byte
	TrustedPublicKeys []modulert.PublisherKey
	RequireSignature  bool
	SignaturePolicy   *modulert.ModuleSignaturePolicy
	CapRegistry       *modulert.CapabilityRegistry
	NodeCtx           *modulert.NodeContext
	ExtraWasmOpts     []wasmrt.Option
}

// IsomorphicMountOptions configures integrity verification, ML-DSA signature
// trust, and child WasmEdge runtime settings for MountIsomorphicChildren.
type IsomorphicMountOptions struct {
	// DataProxy provisions every child as a data_proxy, as its parent flow
	// is (FlowMountDeps.DataProxy).
	DataProxy bool

	// RequestDriven provisions every child for an HTTP mount, as its parent
	// flow is (FlowMountDeps.RequestDriven).
	RequestDriven bool

	// TrustedPublicKeys are ML-DSA-65 / ML-DSA-87 publisher public keys.
	// Supplying any key or setting RequireSignature=true enables fail-closed
	// publication-trailer signature verification on parent and child artifacts.
	TrustedPublicKeys []modulert.PublisherKey
	RequireSignature  bool

	// SignaturePolicy optionally provides a full modulert.ModuleSignaturePolicy.
	// When nil and TrustedPublicKeys or RequireSignature is configured, a
	// fail-closed policy is derived automatically.
	SignaturePolicy *modulert.ModuleSignaturePolicy

	// Optional child runtime capability & resource configuration.
	CapRegistry      *modulert.CapabilityRegistry
	NodeCtx          *modulert.NodeContext
	MaxMemoryPages   uint32
	ExecutionTimeout time.Duration
	CostLimit        uint
}

// MountedIsomorphicChild holds one isolated WasmEdge child instance mounted for
// a single isomorphic graph node.
type MountedIsomorphicChild struct {
	NodeID            string
	PluginID          string
	MethodID          string
	SHA256            string
	Config            []byte
	ConfigInputPortID string

	mod          *wasmrt.Module
	bridge       *modulert.HostBridge
	invokeSymbol string
	allocSymbol  string
	freeSymbol   string
	freeTwoArgs  bool
	configInput  *isomorphicTypeRef
	mu           sync.Mutex
	closed       bool
}

// MountedIsomorphicChildren holds all isolated WasmEdge child instances mounted
// for a FlowRuntime alongside a nodeID-keyed HandlerMap ready for Drain.
type MountedIsomorphicChildren struct {
	Handlers HandlerMap
	Children map[string]*MountedIsomorphicChild

	reservedKeys map[string]struct{}
	closeOnce    sync.Once
}

// Close releases all mounted child WasmEdge instances cleanly. Safe to call
// multiple times or on a nil receiver.
func (m *MountedIsomorphicChildren) Close() error {
	if m == nil {
		return nil
	}
	m.closeOnce.Do(func() {
		for _, child := range m.Children {
			child.close()
		}
	})
	return nil
}

// MergeHandlers validates that custom handlers do not attempt to override any
// node-scoped isomorphic dispatch key, then returns a merged HandlerMap with
// the mounted isomorphic child handlers applied.
func (m *MountedIsomorphicChildren) MergeHandlers(custom HandlerMap) (HandlerMap, error) {
	if m == nil {
		merged := make(HandlerMap, len(custom))
		for k, v := range custom {
			merged[k] = v
		}
		return merged, nil
	}
	for key := range custom {
		if _, reserved := m.reservedKeys[key]; reserved {
			return nil, fmt.Errorf("custom handler %q cannot override node-scoped isomorphic dispatch", key)
		}
	}
	return custom.Merge(m.Handlers), nil
}

func (c *MountedIsomorphicChild) close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.closed = true
	if c.mod != nil {
		c.mod.Release()
		c.mod = nil
	}
}

type isomorphicTypeRef struct {
	PortID         string
	SchemaName     string
	FileIdentifier string
	SchemaVersion  string
	RootTypeName   string
	SchemaHash     []byte
}

type signedFlowNodeDecl struct {
	NodeID        string
	PluginID      string
	MethodID      string
	DispatchModel string
	Config        []byte
}

type parentDepDecl struct {
	DependencyID       string
	PluginID           string
	Version            string
	SHA256             string
	MallocSymbol       string
	FreeSymbol         string
	StreamInvokeSymbol string
}

type verifiedChildArtifact struct {
	artifact      IsomorphicChildArtifact
	pluginID      string
	sha256Hex     string
	portableBytes []byte
	dep           parentDepDecl
}

// MountIsomorphicChildren verifies parent and child artifacts against the
// parent flow's signed bound $PLG manifest and dependency SHA-256 descriptors,
// instantiates one isolated WasmEdge child instance per isomorphic node, and
// returns a nodeID-keyed HandlerMap ready for FlowRuntime.Drain.
func MountIsomorphicChildren(
	rt *FlowRuntime,
	parentWasmBytes []byte,
	children []IsomorphicChildArtifact,
	opts IsomorphicMountOptions,
) (*MountedIsomorphicChildren, error) {
	if rt == nil || rt.Module() == nil {
		return nil, errors.New("flowrt: MountIsomorphicChildren requires a loaded FlowRuntime")
	}

	// 1. Optional ML-DSA-65 / ML-DSA-87 parent signature enforcement.
	parentSigPolicy := resolveIsomorphicSigPolicy(
		opts.SignaturePolicy,
		opts.TrustedPublicKeys,
		opts.RequireSignature,
		opts.NodeCtx,
	)
	if parentSigPolicy != nil {
		if len(parentWasmBytes) == 0 {
			return nil, errors.New("flowrt: parent artifact bytes are required when signature verification is configured")
		}
		if _, _, sigErr := modulert.EnforceModuleSignaturePolicy(parentSigPolicy, parentWasmBytes); sigErr != nil {
			return nil, fmt.Errorf("flowrt: parent signature verification failed: %w", sigErr)
		}
	}

	// 2. Read parent's signed bound $PLG manifest (code manifest verified against
	// any unsigned $REC trailer copy).
	parentManifestBytes, err := readBoundManifestBytes(parentWasmBytes, rt.Module())
	if err != nil {
		return nil, fmt.Errorf("flowrt: parent bound manifest: %w", err)
	}
	if len(parentManifestBytes) == 0 {
		return nil, fmt.Errorf("flowrt: isomorphic flow artifact carries no $PLG manifest in its signed code (no %s section and no manifest export)", sdsManifestSectionName)
	}
	manifestNodes, err := decodeParentPLGFlowNodes(parentManifestBytes)
	if err != nil {
		return nil, fmt.Errorf("flowrt: decode parent $PLG manifest: %w", err)
	}

	// 3. Enumerate parent dependency descriptors.
	declaredDeps := make(map[string]parentDepDecl, rt.DepCount)
	for i := uint32(0); i < rt.DepCount; i++ {
		dd, ddErr := rt.GetDependencyDescriptor(i)
		if ddErr != nil {
			return nil, fmt.Errorf("flowrt: read dependency descriptor %d: %w", i, ddErr)
		}
		pluginID := strings.TrimSpace(rt.readCStringAt(dd.PluginIDPointer))
		if pluginID == "" {
			continue
		}
		if _, dup := declaredDeps[pluginID]; dup {
			return nil, fmt.Errorf("flowrt: parent flow declares duplicate dependency %q", pluginID)
		}
		declaredDeps[pluginID] = parentDepDecl{
			DependencyID:       strings.TrimSpace(rt.readCStringAt(dd.DependencyIDPointer)),
			PluginID:           pluginID,
			Version:            strings.TrimSpace(rt.readCStringAt(dd.VersionPointer)),
			SHA256:             strings.ToLower(strings.TrimSpace(rt.readCStringAt(dd.SHA256Pointer))),
			MallocSymbol:       strings.TrimSpace(rt.readCStringAt(dd.MallocSymbolPointer)),
			FreeSymbol:         strings.TrimSpace(rt.readCStringAt(dd.FreeSymbolPointer)),
			StreamInvokeSymbol: strings.TrimSpace(rt.readCStringAt(dd.StreamInvokeSymbolPointer)),
		}
	}

	// 4. Verify every supplied child artifact against parent SHA-256 lock and
	// ML-DSA signature policy before instantiating any child VM.
	verifiedByPlugin := make(map[string]*verifiedChildArtifact, len(children))
	for _, child := range children {
		pluginID := strings.TrimSpace(child.PluginID)
		if pluginID == "" {
			return nil, errors.New("flowrt: isomorphic child artifact requires a non-empty pluginId")
		}
		if _, dup := verifiedByPlugin[pluginID]; dup {
			return nil, fmt.Errorf("flowrt: isomorphic child %q supplied more than once", pluginID)
		}
		if len(child.WASMBytes) == 0 {
			return nil, fmt.Errorf("flowrt: isomorphic child %q has empty WASM bytes", pluginID)
		}
		dep, ok := declaredDeps[pluginID]
		if !ok || dep.SHA256 == "" {
			return nil, fmt.Errorf("flowrt: isomorphic child %q is not bound by a parent dependency SHA-256 descriptor", pluginID)
		}
		sum := sha256.Sum256(child.WASMBytes)
		actualHash := hex.EncodeToString(sum[:])
		if actualHash != dep.SHA256 {
			return nil, fmt.Errorf("flowrt: isomorphic child %q SHA-256 mismatch: expected %s, got %s", pluginID, dep.SHA256, actualHash)
		}

		childPolicy := parentSigPolicy
		if child.SignaturePolicy != nil || child.RequireSignature || len(child.TrustedPublicKeys) > 0 {
			childPolicy = resolveIsomorphicSigPolicy(
				child.SignaturePolicy,
				child.TrustedPublicKeys,
				child.RequireSignature,
				child.NodeCtx,
			)
		} else if childPolicy == nil && child.NodeCtx != nil && child.NodeCtx.ModuleSignaturePolicy != nil {
			childPolicy = child.NodeCtx.ModuleSignaturePolicy
		}

		portable, _, sigErr := modulert.EnforceModuleSignaturePolicy(childPolicy, child.WASMBytes)
		if sigErr != nil {
			return nil, fmt.Errorf("flowrt: isomorphic child %q signature verification failed: %w", pluginID, sigErr)
		}
		verifiedByPlugin[pluginID] = &verifiedChildArtifact{
			artifact:      child,
			pluginID:      pluginID,
			sha256Hex:     actualHash,
			portableBytes: portable,
			dep:           dep,
		}
	}

	// 5. Enumerate parent node dispatch descriptors and mount one isolated
	// WasmEdge child instance per isomorphic node.
	mounted := &MountedIsomorphicChildren{
		Handlers:     make(HandlerMap),
		Children:     make(map[string]*MountedIsomorphicChild),
		reservedKeys: make(map[string]struct{}),
	}

	cleanupOnErr := func(mountErr error) (*MountedIsomorphicChildren, error) {
		_ = mounted.Close()
		return nil, mountErr
	}

	for i := uint32(0); i < rt.NodeCount; i++ {
		nd, ndErr := rt.GetNodeDispatchDescriptor(i)
		if ndErr != nil {
			return cleanupOnErr(fmt.Errorf("flowrt: read node dispatch descriptor %d: %w", i, ndErr))
		}
		dispatchModel := strings.TrimSpace(rt.readCStringAt(nd.DispatchModelPointer))
		if dispatchModel != "isomorphic" {
			continue
		}

		nodeID := strings.TrimSpace(rt.readCStringAt(nd.NodeIDPointer))
		pluginID := strings.TrimSpace(rt.readCStringAt(nd.PluginIDPointer))
		methodID := strings.TrimSpace(rt.readCStringAt(nd.MethodIDPointer))
		depID := strings.TrimSpace(rt.readCStringAt(nd.DependencyIDPointer))

		if nodeID == "" {
			return cleanupOnErr(fmt.Errorf("flowrt: isomorphic node at index %d has empty nodeId", i))
		}
		if _, dup := mounted.Children[nodeID]; dup {
			return cleanupOnErr(fmt.Errorf("flowrt: flow declares duplicate isomorphic node %q", nodeID))
		}

		verified, ok := verifiedByPlugin[pluginID]
		if !ok {
			return cleanupOnErr(fmt.Errorf("flowrt: missing exact isomorphic child artifact %q for node %q", pluginID, nodeID))
		}

		signedNode, ok := manifestNodes[nodeID]
		if !ok || signedNode.PluginID != pluginID {
			return cleanupOnErr(fmt.Errorf("flowrt: runtime node %q (%q) does not match signed parent $PLG node declaration", nodeID, pluginID))
		}
		if signedNode.MethodID != "" && methodID != "" && signedNode.MethodID != methodID {
			return cleanupOnErr(fmt.Errorf("flowrt: runtime node %q method %q does not match signed parent $PLG method %q", nodeID, methodID, signedNode.MethodID))
		}

		childInst, childErr := instantiateIsomorphicChild(nodeID, methodID, nd, verified, signedNode.Config, opts)
		if childErr != nil {
			return cleanupOnErr(childErr)
		}

		mounted.Children[nodeID] = childInst
		mounted.Handlers[nodeID] = childInst.handleInvocation

		mounted.reservedKeys[nodeID] = struct{}{}
		if methodID != "" {
			mounted.reservedKeys[nodeID+":"+methodID] = struct{}{}
			if pluginID != "" {
				mounted.reservedKeys[pluginID+":"+methodID] = struct{}{}
			}
			if depID != "" {
				mounted.reservedKeys[depID+":"+methodID] = struct{}{}
			}
		}
		if depID != "" {
			mounted.reservedKeys[depID] = struct{}{}
		}
	}

	return mounted, nil
}

func resolveIsomorphicSigPolicy(
	explicit *modulert.ModuleSignaturePolicy,
	trustedKeys []modulert.PublisherKey,
	requireSig bool,
	nodeCtx *modulert.NodeContext,
) *modulert.ModuleSignaturePolicy {
	if explicit != nil {
		cp := *explicit
		if len(trustedKeys) > 0 {
			cp.TrustedSigners = append(append([]modulert.PublisherKey(nil), explicit.TrustedSigners...), trustedKeys...)
		}
		return &cp
	}
	if requireSig || len(trustedKeys) > 0 {
		return &modulert.ModuleSignaturePolicy{
			TrustedSigners: append([]modulert.PublisherKey(nil), trustedKeys...),
		}
	}
	if nodeCtx != nil && nodeCtx.ModuleSignaturePolicy != nil {
		return nodeCtx.ModuleSignaturePolicy
	}
	return nil
}

func instantiateIsomorphicChild(
	nodeID string,
	methodID string,
	nd *FlowNodeDispatchDescriptor,
	verified *verifiedChildArtifact,
	signedConfig []byte,
	opts IsomorphicMountOptions,
) (*MountedIsomorphicChild, error) {
	nodeCtx := verified.artifact.NodeCtx
	if nodeCtx == nil {
		nodeCtx = opts.NodeCtx
	}
	capReg := verified.artifact.CapRegistry
	if capReg == nil {
		capReg = opts.CapRegistry
	}

	bridge := modulert.NewHostBridge(nodeCtx, nil)
	logFunc := func(level int32, msg string) {
		switch {
		case level <= 0:
			log.Debugf("[flow-child:%s] %s", nodeID, msg)
		case level == 1:
			log.Infof("[flow-child:%s] %s", nodeID, msg)
		case level == 2:
			log.Warnf("[flow-child:%s] %s", nodeID, msg)
		default:
			log.Errorf("[flow-child:%s] %s", nodeID, msg)
		}
	}

	pages := opts.MaxMemoryPages
	if pages == 0 {
		pages = defaultIsomorphicMemoryPages
	}
	timeout := opts.ExecutionTimeout
	if timeout <= 0 {
		timeout = defaultIsomorphicTimeout
	}
	costLimit := opts.CostLimit
	if costLimit == 0 {
		costLimit = defaultIsomorphicCostLimit
	}

	wasmOpts := []wasmrt.Option{
		wasmrt.WithWASI(),
		wasmrt.WithMaxMemoryPages(pages),
		wasmrt.WithExecTimeout(timeout),
		wasmrt.WithCostLimit(costLimit),
		wasmrt.WithHostModule("sdn", wasmrt.SharedHostFuncs("sdn", logFunc)),
		wasmrt.WithHostModule("env", wasmrt.SharedHostFuncs("env", logFunc)),
		wasmrt.WithHostModule(modulert.HostcallImportModule, bridge.BuildWasmEdgeHostFuncs()),
	}
	wasmOpts = append(wasmOpts, verified.artifact.ExtraWasmOpts...)

	childMod, err := wasmrt.NewModule(verified.portableBytes, wasmOpts...)
	if err != nil {
		return nil, fmt.Errorf("flowrt: instantiate isomorphic child %q (%s): %w", nodeID, verified.pluginID, err)
	}

	switch {
	case childMod.HasFunction("_initialize"):
		if _, initErr := childMod.Execute("_initialize"); initErr != nil {
			childMod.Release()
			return nil, fmt.Errorf("flowrt: isomorphic child %q WASI reactor initialization: %w", nodeID, initErr)
		}
	case childMod.HasFunction("__wasm_call_ctors"):
		if _, initErr := childMod.Execute("__wasm_call_ctors"); initErr != nil {
			childMod.Release()
			return nil, fmt.Errorf("flowrt: isomorphic child %q command module constructors: %w", nodeID, initErr)
		}
	}

	// Read and verify the child's bound manifest against any trailer manifest copy.
	childManifestBytes, err := readBoundManifestBytes(verified.artifact.WASMBytes, childMod)
	if err != nil {
		childMod.Release()
		return nil, fmt.Errorf("flowrt: isomorphic child %q bound manifest: %w", nodeID, err)
	}

	// Provision declared child capabilities (fail-closed against policy & missing factories).
	if len(childManifestBytes) > 0 {
		caps, capErr := decodePLGCapabilities(childManifestBytes)
		if capErr != nil {
			childMod.Release()
			return nil, fmt.Errorf("flowrt: isomorphic child %q manifest capabilities: %w", nodeID, capErr)
		}
		var capPolicy *modulert.CapabilityPolicyStore
		if nodeCtx != nil {
			capPolicy = nodeCtx.CapabilityPolicy
		}
		identity := modulert.ProvisionIdentity{
			ContentHash:   modulert.ContentHashHex(verified.portableBytes),
			PluginID:      verified.pluginID,
			Policy:        capPolicy,
			PluginFamily:  modulert.PLGPluginFamily(childManifestBytes),
			DataProxy:     opts.DataProxy,
			RequestDriven: opts.RequestDriven,
		}
		if provErr := modulert.ProvisionBridge(bridge, capReg, caps, nil, identity); provErr != nil {
			childMod.Release()
			return nil, fmt.Errorf("flowrt: isomorphic child %q capabilities: %w", nodeID, provErr)
		}
	}

	// Extract canonical FlatBuffer config port if parent signed opaque CONFIG bytes.
	var configInput *isomorphicTypeRef
	configCopy := append([]byte(nil), signedConfig...)
	if len(configCopy) > 0 {
		if len(childManifestBytes) == 0 {
			childMod.Release()
			return nil, fmt.Errorf("flowrt: isomorphic node %q has signed CONFIG bytes, but child %q exposes no $PLG manifest", nodeID, verified.pluginID)
		}
		cfgRef, cfgErr := resolveCanonicalConfigInput(childManifestBytes, methodID, nodeID)
		if cfgErr != nil {
			childMod.Release()
			return nil, cfgErr
		}
		configInput = cfgRef
	}

	// Resolve invoke / allocator symbols on the child instance.
	invokeSym := selectChildExport(childMod,
		verified.dep.StreamInvokeSymbol,
		"plugin_invoke_stream",
		"plugin_invoke",
	)
	if invokeSym == "" {
		childMod.Release()
		return nil, fmt.Errorf("flowrt: isomorphic child %q (%s) exports no plugin_invoke_stream / plugin_invoke symbol", nodeID, verified.pluginID)
	}
	allocSym := selectChildExport(childMod,
		verified.dep.MallocSymbol,
		"plugin_alloc",
		"malloc",
	)
	if allocSym == "" {
		childMod.Release()
		return nil, fmt.Errorf("flowrt: isomorphic child %q (%s) exports no plugin_alloc / malloc symbol", nodeID, verified.pluginID)
	}
	freeSym := selectChildExport(childMod,
		verified.dep.FreeSymbol,
		"plugin_free",
		"free",
	)
	freeTwoArgs := freeSym == "plugin_free"
	_ = nd // dispatch descriptor already validated by caller

	cfgPortID := ""
	if configInput != nil {
		cfgPortID = configInput.PortID
	}

	return &MountedIsomorphicChild{
		NodeID:            nodeID,
		PluginID:          verified.pluginID,
		MethodID:          methodID,
		SHA256:            verified.sha256Hex,
		Config:            configCopy,
		ConfigInputPortID: cfgPortID,
		mod:               childMod,
		bridge:            bridge,
		invokeSymbol:      invokeSym,
		allocSymbol:       allocSym,
		freeSymbol:        freeSym,
		freeTwoArgs:       freeTwoArgs,
		configInput:       configInput,
	}, nil
}

func selectChildExport(mod *wasmrt.Module, candidates ...string) string {
	for _, name := range candidates {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if mod.HasFunction(name) {
			return name
		}
	}
	return ""
}

func (c *MountedIsomorphicChild) handleInvocation(ctx context.Context, args *InvocationArgs) (*InvocationResult, error) {
	if args == nil {
		return nil, fmt.Errorf("isomorphic node %q: invocation args are nil", c.NodeID)
	}

	// Enforce signed CONFIG immutability BEFORE touching the child WasmEdge VM.
	if c.configInput != nil {
		for _, frame := range args.Frames {
			if frame.PortID == c.configInput.PortID {
				return nil, fmt.Errorf("isomorphic node %q invocation cannot override its signed CONFIG input port %q", c.NodeID, c.configInput.PortID)
			}
		}
	}

	// Separate child instances exchange canonical FlatBuffers only unless a
	// shared arena is explicitly proven.
	for _, frame := range args.Frames {
		if frame.WireFormat == flowWireFormatAlignedBinary {
			return nil, fmt.Errorf("isomorphic node %q requires canonical FlatBuffer input frames (aligned-binary needs a shared arena)", c.NodeID)
		}
	}

	methodID := strings.TrimSpace(args.MethodID)
	if methodID == "" {
		methodID = c.MethodID
	}
	if methodID == "" {
		return nil, fmt.Errorf("isomorphic node %q: method id is required", c.NodeID)
	}

	pivInputs := make([]isomorphicPIVInput, 0, len(args.Frames)+1)
	if c.configInput != nil && len(c.Config) > 0 {
		pivInputs = append(pivInputs, isomorphicPIVInput{
			PortID:         c.configInput.PortID,
			Payload:        c.Config,
			SchemaName:     c.configInput.SchemaName,
			FileIdentifier: c.configInput.FileIdentifier,
			SchemaVersion:  c.configInput.SchemaVersion,
			RootTypeName:   c.configInput.RootTypeName,
			SchemaHash:     c.configInput.SchemaHash,
		})
	}
	for _, frame := range args.Frames {
		pivInputs = append(pivInputs, isomorphicPIVInput{
			PortID:         frame.PortID,
			Payload:        frame.Bytes,
			SchemaName:     frame.SchemaName,
			FileIdentifier: frame.FileIdentifier,
			SchemaVersion:  frame.SchemaVersion,
			RootTypeName:   frame.RootTypeName,
			SchemaHash:     frame.SchemaHash,
			FrameID:        encodeSDSFrameID(frame.Sequence, frame.EndOfStream),
		})
	}

	reqBytes, err := encodeIsomorphicPIVRequest(methodID, pivInputs)
	if err != nil {
		return nil, fmt.Errorf("isomorphic node %q: encode $PIV request: %w", c.NodeID, err)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.mod == nil {
		return nil, fmt.Errorf("isomorphic node %q: child runtime is closed", c.NodeID)
	}

	respBytes, err := c.invokeChildLocked(ctx, reqBytes)
	if err != nil {
		return nil, fmt.Errorf("isomorphic node %q: invoke %s: %w", c.NodeID, methodID, err)
	}

	result, err := decodeIsomorphicPIVResponse(respBytes)
	if err != nil {
		return nil, fmt.Errorf("isomorphic node %q: decode $PIV response: %w", c.NodeID, err)
	}
	return result, nil
}

func (c *MountedIsomorphicChild) allocLocked(size uint32) (uint32, error) {
	if size == 0 {
		size = 1
	}
	res, err := c.mod.Execute(c.allocSymbol, int32(size))
	if err != nil {
		return 0, fmt.Errorf("%s(%d): %w", c.allocSymbol, size, err)
	}
	if len(res) == 0 {
		return 0, fmt.Errorf("%s(%d) returned no pointer", c.allocSymbol, size)
	}
	ptr := uint32(wasmrt.ToInt32(res[0]))
	if ptr == 0 {
		return 0, fmt.Errorf("%s(%d) returned null", c.allocSymbol, size)
	}
	return ptr, nil
}

func (c *MountedIsomorphicChild) freeLocked(ptr, size uint32) {
	if ptr == 0 || c.freeSymbol == "" {
		return
	}
	if c.freeTwoArgs {
		_, _ = c.mod.Execute(c.freeSymbol, int32(ptr), int32(size))
	} else {
		_, _ = c.mod.Execute(c.freeSymbol, int32(ptr))
	}
}

func (c *MountedIsomorphicChild) invokeChildLocked(ctx context.Context, reqBytes []byte) ([]byte, error) {
	reqPtr, err := c.allocLocked(uint32(len(reqBytes)))
	if err != nil {
		return nil, fmt.Errorf("allocate request: %w", err)
	}
	defer c.freeLocked(reqPtr, uint32(len(reqBytes)))
	if err := c.mod.WriteMemory(reqPtr, reqBytes); err != nil {
		return nil, fmt.Errorf("write request: %w", err)
	}

	outLenPtr, err := c.allocLocked(4)
	if err != nil {
		return nil, fmt.Errorf("allocate response length: %w", err)
	}
	defer c.freeLocked(outLenPtr, 4)
	if err := c.mod.WriteMemory(outLenPtr, []byte{0, 0, 0, 0}); err != nil {
		return nil, fmt.Errorf("zero response length: %w", err)
	}

	results, err := c.mod.ExecuteContext(ctx, c.invokeSymbol,
		int32(reqPtr), int32(len(reqBytes)), int32(outLenPtr),
	)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", c.invokeSymbol, err)
	}
	if len(results) == 0 {
		return nil, fmt.Errorf("%s returned no pointer", c.invokeSymbol)
	}
	respPtr := uint32(wasmrt.ToInt32(results[0]))

	lenBytes, err := c.mod.ReadMemory(outLenPtr, 4)
	if err != nil {
		return nil, fmt.Errorf("read response length: %w", err)
	}
	respLen := binary.LittleEndian.Uint32(lenBytes)
	if respLen == 0 {
		return nil, fmt.Errorf("%s returned empty response", c.invokeSymbol)
	}
	if respPtr == 0 {
		return nil, fmt.Errorf("%s returned null response pointer", c.invokeSymbol)
	}
	defer c.freeLocked(respPtr, respLen)

	respBytes, err := c.mod.ReadMemory(respPtr, respLen)
	if err != nil {
		return nil, fmt.Errorf("read response bytes: %w", err)
	}
	return respBytes, nil
}

// ---------------------------------------------------------------------------
// Generic $PIV FlatBuffer request/response codec for isomorphic children
// ---------------------------------------------------------------------------

type isomorphicPIVInput struct {
	PortID         string
	Payload        []byte
	SchemaName     string
	FileIdentifier string
	SchemaVersion  string
	RootTypeName   string
	SchemaHash     []byte
	FrameID        uint64
}

func encodeSDSFrameID(sequence uint32, endOfStream bool) uint64 {
	id := uint64(sequence) << 1
	if endOfStream {
		id |= 1
	}
	return id
}

func decodeSDSFrameID(frameID uint64) (sequence uint32, endOfStream bool) {
	return uint32(frameID >> 1), (frameID & 1) == 1
}

func alignUpU32(offset, alignment uint32) uint32 {
	if alignment <= 1 {
		return offset
	}
	rem := offset % alignment
	if rem == 0 {
		return offset
	}
	return offset + (alignment - rem)
}

func encodeIsomorphicPIVRequest(methodID string, inputs []isomorphicPIVInput) ([]byte, error) {
	if methodID == "" {
		return nil, errors.New("method id is required")
	}

	type packedInput struct {
		in     isomorphicPIVInput
		offset uint32
		size   uint32
	}

	packed := make([]packedInput, 0, len(inputs))
	arena := make([]byte, 0)
	var cursor uint32

	for _, in := range inputs {
		if in.PortID == "" {
			return nil, errors.New("input frame port id is required")
		}
		aligned := alignUpU32(cursor, isomorphicArenaAlignment)
		if pad := int(aligned - cursor); pad > 0 {
			arena = append(arena, make([]byte, pad)...)
		}
		arena = append(arena, in.Payload...)
		packed = append(packed, packedInput{
			in:     in,
			offset: aligned,
			size:   uint32(len(in.Payload)),
		})
		cursor = aligned + uint32(len(in.Payload))
	}

	builder := flatbuffers.NewBuilder(256 + len(arena))
	methodOff := builder.CreateString(methodID)

	builder.StartVector(1, len(arena), isomorphicArenaAlignment)
	for i := len(arena) - 1; i >= 0; i-- {
		builder.PrependByte(arena[i])
	}
	arenaOff := builder.EndVector(len(arena))

	tabOffsets := make([]flatbuffers.UOffsetT, 0, len(packed))
	for _, p := range packed {
		var typeRefOff flatbuffers.UOffsetT
		if p.in.SchemaName != "" || p.in.FileIdentifier != "" || p.in.RootTypeName != "" || p.in.SchemaVersion != "" || len(p.in.SchemaHash) > 0 {
			var schemaOff, fileIDOff, verOff, rootOff, hashOff flatbuffers.UOffsetT
			if p.in.SchemaName != "" {
				schemaOff = builder.CreateString(p.in.SchemaName)
			}
			if p.in.FileIdentifier != "" {
				fileIDOff = builder.CreateString(p.in.FileIdentifier)
			}
			if p.in.SchemaVersion != "" {
				verOff = builder.CreateString(p.in.SchemaVersion)
			}
			if p.in.RootTypeName != "" {
				rootOff = builder.CreateString(p.in.RootTypeName)
			}
			if len(p.in.SchemaHash) > 0 {
				hashOff = builder.CreateByteVector(p.in.SchemaHash)
			}
			piv.FlatBufferTypeRefStart(builder)
			if schemaOff != 0 {
				piv.FlatBufferTypeRefAddSchemaName(builder, schemaOff)
			}
			if fileIDOff != 0 {
				piv.FlatBufferTypeRefAddFileIdentifier(builder, fileIDOff)
			}
			if verOff != 0 {
				piv.FlatBufferTypeRefAddSchemaVersion(builder, verOff)
			}
			if rootOff != 0 {
				piv.FlatBufferTypeRefAddRootType(builder, rootOff)
			}
			if hashOff != 0 {
				piv.FlatBufferTypeRefAddSchemaHash(builder, hashOff)
			}
			piv.FlatBufferTypeRefAddWireFormat(builder, piv.EnumValuespayloadWireFormat["FLATBUFFER"])
			typeRefOff = piv.FlatBufferTypeRefEnd(builder)
		}

		portOff := builder.CreateString(p.in.PortID)
		piv.TABStart(builder)
		piv.TABAddOffset(builder, p.offset)
		piv.TABAddSize(builder, p.size)
		piv.TABAddAlignment(builder, isomorphicArenaAlignment)
		piv.TABAddWireFormat(builder, piv.EnumValuespayloadWireFormat["FLATBUFFER"])
		if typeRefOff != 0 {
			piv.TABAddTypeRef(builder, typeRefOff)
		}
		piv.TABAddMutability(builder, piv.EnumValuesbufferMutability["IMMUTABLE"])
		piv.TABAddOwnership(builder, piv.EnumValuesbufferOwnership["HOST_OWNED"])
		if p.in.FrameID != 0 {
			piv.TABAddFrameId(builder, p.in.FrameID)
		}
		piv.TABAddPortId(builder, portOff)
		tabOffsets = append(tabOffsets, piv.TABEnd(builder))
	}

	piv.PIVRequestStartInputsVector(builder, len(tabOffsets))
	for i := len(tabOffsets) - 1; i >= 0; i-- {
		builder.PrependUOffsetT(tabOffsets[i])
	}
	inputsOff := builder.EndVector(len(tabOffsets))

	piv.PIVRequestStart(builder)
	piv.PIVRequestAddMethodId(builder, methodOff)
	piv.PIVRequestAddInputs(builder, inputsOff)
	piv.PIVRequestAddPayloadArena(builder, arenaOff)
	reqOff := piv.PIVRequestEnd(builder)

	piv.PIVStart(builder)
	piv.PIVAddRequest(builder, reqOff)
	root := piv.PIVEnd(builder)
	piv.FinishPIVBuffer(builder, root)
	return builder.FinishedBytes(), nil
}

func decodeIsomorphicPIVResponse(data []byte) (res *InvocationResult, err error) {
	defer func() {
		if r := recover(); r != nil {
			res = nil
			err = fmt.Errorf("malformed $PIV response flatbuffer: %v", r)
		}
	}()
	if len(data) < 8 || !piv.PIVBufferHasIdentifier(data) {
		return nil, errors.New("SDS $PIV response buffer identifier mismatch")
	}

	root := piv.GetRootAsPIV(data, 0)
	env := root.Response(nil)
	if env == nil {
		return nil, errors.New("SDS $PIV envelope contains no response")
	}

	statusCode := env.StatusCode()
	status := int32(env.Status())
	errCode := string(env.ErrorCode())
	errMsg := string(env.ErrorMessage())

	const (
		pivStatusNotFound int32 = 1
		pivStatusYielded  int32 = 2
		pivStatusFailed   int32 = 3
	)
	if status == pivStatusNotFound {
		if errMsg != "" {
			return nil, fmt.Errorf("child method not found: %s", errMsg)
		}
		return nil, errors.New("child method not found")
	}
	if status == pivStatusFailed || statusCode != 0 || errCode != "" || errMsg != "" {
		detail := errMsg
		if detail == "" {
			detail = errCode
		}
		if detail != "" {
			return nil, fmt.Errorf("child invocation failed (status=%d): %s", statusCode, detail)
		}
		return nil, fmt.Errorf("child invocation failed with status %d", statusCode)
	}

	arena := env.PayloadArenaBytes()
	outCount := env.OutputsLength()
	outputs := make([]FrameOutput, 0, outCount)
	for i := 0; i < outCount; i++ {
		var tab piv.TAB
		if !env.Outputs(&tab, i) {
			continue
		}
		wireFormat := byte(tab.WireFormat())
		if typeRef := tab.TypeRef(nil); typeRef != nil && byte(typeRef.WireFormat()) == flowWireFormatAlignedBinary {
			wireFormat = flowWireFormatAlignedBinary
		}
		if wireFormat == flowWireFormatAlignedBinary {
			return nil, fmt.Errorf("child output frame on port %q used aligned-binary; isolated isomorphic children must emit canonical FlatBuffer frames", string(tab.PortId()))
		}

		offset := tab.Offset()
		size := tab.Size()
		end := uint64(offset) + uint64(size)
		if end > uint64(len(arena)) {
			return nil, fmt.Errorf("child output frame %q exceeds payload arena: offset=%d size=%d arena=%d",
				string(tab.PortId()), offset, size, len(arena))
		}
		payload := append([]byte(nil), arena[offset:end]...)
		seq, eos := decodeSDSFrameID(tab.FrameId())

		out := FrameOutput{
			PortID:      string(tab.PortId()),
			Bytes:       payload,
			Sequence:    seq,
			EndOfStream: eos,
			WireFormat:  flowWireFormatFlatbuffer,
		}
		if typeRef := tab.TypeRef(nil); typeRef != nil {
			out.SchemaName = string(typeRef.SchemaName())
			out.FileIdentifier = string(typeRef.FileIdentifier())
			out.RootTypeName = string(typeRef.RootType())
		}
		outputs = append(outputs, out)
	}

	return &InvocationResult{
		StatusCode:       statusCode,
		BacklogRemaining: env.BacklogRemaining(),
		Yielded:          env.Yielded() || status == pivStatusYielded,
		Outputs:          outputs,
	}, nil
}

// ---------------------------------------------------------------------------
// Bound manifest extraction & $PLG decoding
// ---------------------------------------------------------------------------

// readBoundManifestBytes extracts the manifest carried by the artifact's signed
// code (sds.manifest custom section in portable bytes, else the running
// instance's plugin_get_manifest_flatbuffer export) and verifies it matches any
// unsigned $REC/MBL trailer manifest entry byte-for-byte.
func readBoundManifestBytes(rawArtifact []byte, mod *wasmrt.Module) ([]byte, error) {
	trailerBytes, err := readTrailerManifestBytes(rawArtifact)
	if err != nil {
		return nil, err
	}

	var codeBytes []byte
	if len(rawArtifact) > 0 {
		portable := modulert.StripPublicationTrailer(rawArtifact)
		secBytes, secErr := readWasmCustomSection(portable, sdsManifestSectionName)
		if secErr == nil && len(secBytes) > 0 {
			codeBytes = secBytes
		}
	}
	if len(codeBytes) == 0 && mod != nil {
		instBytes, instErr := readInstanceManifestBytes(mod)
		if instErr != nil {
			return nil, instErr
		}
		codeBytes = instBytes
	}

	if len(trailerBytes) > 0 && len(codeBytes) == 0 {
		return nil, errors.New("trailer_manifest_unbound: artifact trailer carries a manifest not bound to signed code")
	}
	if len(trailerBytes) > 0 && !bytes.Equal(trailerBytes, codeBytes) {
		return nil, fmt.Errorf("trailer_manifest_mismatch: artifact trailer manifest (%d bytes) does not match signed code manifest (%d bytes)",
			len(trailerBytes), len(codeBytes))
	}
	return codeBytes, nil
}

func readInstanceManifestBytes(mod *wasmrt.Module) ([]byte, error) {
	if mod == nil {
		return nil, nil
	}
	if !mod.HasFunction("plugin_get_manifest_flatbuffer") || !mod.HasFunction("plugin_get_manifest_flatbuffer_size") {
		return nil, nil
	}
	sizeRes, err := mod.Execute("plugin_get_manifest_flatbuffer_size")
	if err != nil {
		return nil, fmt.Errorf("plugin_get_manifest_flatbuffer_size: %w", err)
	}
	if len(sizeRes) == 0 {
		return nil, nil
	}
	size := wasmrt.ToInt32(sizeRes[0])
	if size <= 0 {
		return nil, nil
	}
	ptrRes, err := mod.Execute("plugin_get_manifest_flatbuffer")
	if err != nil {
		return nil, fmt.Errorf("plugin_get_manifest_flatbuffer: %w", err)
	}
	if len(ptrRes) == 0 {
		return nil, nil
	}
	ptr := uint32(wasmrt.ToInt32(ptrRes[0]))
	if ptr == 0 {
		return nil, nil
	}
	return mod.ReadMemory(ptr, uint32(size))
}

func readWasmCustomSection(portable []byte, wantName string) ([]byte, error) {
	if len(portable) < 8 || string(portable[:4]) != "\x00asm" {
		return nil, errors.New("not a wasm binary")
	}
	offset := 8
	readLEB := func(buf []byte, pos int) (uint32, int, bool) {
		var val uint32
		var shift uint
		for i := 0; i < 5 && pos+i < len(buf); i++ {
			b := buf[pos+i]
			val |= uint32(b&0x7f) << shift
			if b&0x80 == 0 {
				return val, i + 1, true
			}
			shift += 7
		}
		return 0, 0, false
	}

	for offset < len(portable) {
		sectionID := portable[offset]
		offset++
		size, n, ok := readLEB(portable, offset)
		if !ok || offset+n+int(size) > len(portable) {
			return nil, errors.New("malformed wasm section")
		}
		body := portable[offset+n : offset+n+int(size)]
		offset += n + int(size)
		if sectionID != 0 {
			continue
		}
		nameLen, m, ok := readLEB(body, 0)
		if !ok || m+int(nameLen) > len(body) {
			return nil, errors.New("malformed wasm custom section")
		}
		name := string(body[m : m+int(nameLen)])
		if name == wantName {
			return append([]byte(nil), body[m+int(nameLen):]...), nil
		}
	}
	return nil, nil
}

func readTrailerManifestBytes(rawArtifact []byte) (payload []byte, err error) {
	recBytes := modulert.PublicationTrailerRecordBytes(rawArtifact)
	if len(recBytes) == 0 {
		return nil, nil
	}
	defer func() {
		if r := recover(); r != nil {
			payload = nil
			err = fmt.Errorf("malformed publication trailer record collection: %v", r)
		}
	}()
	if len(recBytes) < 8 || !flatbuffers.BufferHasIdentifier(recBytes, recTrailerMagic) {
		return nil, errors.New("publication trailer record collection missing $REC identifier")
	}

	rootPos := flatbuffers.GetUOffsetT(recBytes)
	rootTab := flatbuffers.Table{Bytes: recBytes, Pos: rootPos}
	recordsFieldOff := flatbuffers.UOffsetT(rootTab.Offset(6))
	if recordsFieldOff == 0 {
		return nil, nil
	}
	recCount := rootTab.VectorLen(recordsFieldOff)
	vecBase := rootTab.Vector(recordsFieldOff)

	for i := 0; i < recCount; i++ {
		elemPos := rootTab.Indirect(vecBase + flatbuffers.UOffsetT(i)*4)
		recTab := flatbuffers.Table{Bytes: recBytes, Pos: elemPos}

		stdOff := flatbuffers.UOffsetT(recTab.Offset(8))
		if stdOff == 0 {
			continue
		}
		standard := strings.TrimSpace(string(recTab.ByteVector(stdOff + recTab.Pos)))
		if !strings.EqualFold(standard, recStandardMBL) {
			continue
		}

		valOff := flatbuffers.UOffsetT(recTab.Offset(6))
		if valOff == 0 {
			continue
		}
		var mblTab flatbuffers.Table
		recTab.Union(&mblTab, valOff)

		mbl := &MBL.MBL{}
		mbl.Init(mblTab.Bytes, mblTab.Pos)

		var entry MBL.ModuleBundleEntry
		for j := 0; j < mbl.EntriesLength(); j++ {
			if !mbl.Entries(&entry, j) {
				continue
			}
			entryID := strings.ToLower(strings.TrimSpace(string(entry.EntryId())))
			secName := strings.ToLower(strings.TrimSpace(string(entry.SectionName())))
			if entry.Role() == MBL.ModuleBundleEntryRoleMANIFEST ||
				entryID == "manifest" ||
				secName == sdsManifestSectionName {
				return append([]byte(nil), entry.PayloadBytes()...), nil
			}
		}
		return nil, nil
	}
	return nil, nil
}

func decodeParentPLGFlowNodes(buf []byte) (nodes map[string]signedFlowNodeDecl, err error) {
	defer func() {
		if r := recover(); r != nil {
			nodes = nil
			err = fmt.Errorf("malformed $PLG flatbuffer: %v", r)
		}
	}()
	if len(buf) < 8 || !plg.PLGBufferHasIdentifier(buf) {
		return nil, errors.New("manifest is not a canonical $PLG FlatBuffer")
	}
	root := plg.GetRootAsPLG(buf, 0)
	nodes = make(map[string]signedFlowNodeDecl, root.FLOW_NODESLength())
	var node plg.PLGFlowNode
	for i := 0; i < root.FLOW_NODESLength(); i++ {
		if !root.FLOW_NODES(&node, i) {
			continue
		}
		nodeID := strings.TrimSpace(string(node.NODE_ID()))
		if nodeID == "" {
			return nil, fmt.Errorf("parent $PLG flow node %d has empty NODE_ID", i)
		}
		if _, dup := nodes[nodeID]; dup {
			return nil, fmt.Errorf("parent $PLG declares duplicate flow node %q", nodeID)
		}
		pluginID := strings.TrimSpace(string(node.PLUGIN_ID()))
		if pluginID == "" {
			return nil, fmt.Errorf("parent $PLG flow node %q has empty PLUGIN_ID", nodeID)
		}
		nodes[nodeID] = signedFlowNodeDecl{
			NodeID:        nodeID,
			PluginID:      pluginID,
			MethodID:      strings.TrimSpace(string(node.METHOD_ID())),
			DispatchModel: strings.TrimSpace(string(node.DISPATCH_MODEL())),
			Config:        append([]byte(nil), node.CONFIGBytes()...),
		}
	}
	return nodes, nil
}

func decodePLGCapabilities(buf []byte) (caps []string, err error) {
	defer func() {
		if r := recover(); r != nil {
			caps = nil
			err = fmt.Errorf("malformed $PLG flatbuffer: %v", r)
		}
	}()
	if len(buf) < 8 || !plg.PLGBufferHasIdentifier(buf) {
		return nil, errors.New("child manifest is not a canonical $PLG FlatBuffer")
	}
	root := plg.GetRootAsPLG(buf, 0)
	seen := make(map[string]bool, root.CAPABILITIESLength())
	var capTable plg.PluginCapability
	for i := 0; i < root.CAPABILITIESLength(); i++ {
		if !root.CAPABILITIES(&capTable, i) {
			continue
		}
		name := strings.TrimSpace(string(capTable.NAME()))
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		caps = append(caps, name)
	}
	return caps, nil
}

func resolveCanonicalConfigInput(childPLG []byte, methodID string, nodeID string) (ref *isomorphicTypeRef, err error) {
	defer func() {
		if r := recover(); r != nil {
			ref = nil
			err = fmt.Errorf("malformed child $PLG flatbuffer for node %q: %v", nodeID, r)
		}
	}()
	if len(childPLG) < 8 || !plg.PLGBufferHasIdentifier(childPLG) {
		return nil, fmt.Errorf("isomorphic node %q child manifest is not a canonical $PLG FlatBuffer", nodeID)
	}
	root := plg.GetRootAsPLG(childPLG, 0)
	var method plg.PLGMethodManifest
	foundMethod := false
	for i := 0; i < root.METHODSLength(); i++ {
		if !root.METHODS(&method, i) {
			continue
		}
		if strings.TrimSpace(string(method.METHOD_ID())) == methodID {
			foundMethod = true
			break
		}
	}
	if !foundMethod {
		return nil, fmt.Errorf("isomorphic node %q has signed CONFIG bytes, but child manifest declares no method %q", nodeID, methodID)
	}

	var port plg.PLGPortManifest
	foundPort := false
	for i := 0; i < method.INPUT_PORTSLength(); i++ {
		if !method.INPUT_PORTS(&port, i) {
			continue
		}
		if strings.TrimSpace(string(port.PORT_ID())) == isomorphicConfigPortID {
			foundPort = true
			break
		}
	}
	if !foundPort {
		return nil, fmt.Errorf("isomorphic node %q has signed CONFIG bytes, but child method %q declares no generic %q input port",
			nodeID, methodID, isomorphicConfigPortID)
	}

	var typeSet plg.PLGAcceptedTypeSet
	var typeRef plg.FlatBufferTypeRef
	for i := 0; i < port.ACCEPTED_TYPE_SETSLength(); i++ {
		if !port.ACCEPTED_TYPE_SETS(&typeSet, i) {
			continue
		}
		for j := 0; j < typeSet.ALLOWED_TYPESLength(); j++ {
			if !typeSet.ALLOWED_TYPES(&typeRef, j) {
				continue
			}
			if byte(typeRef.WIRE_FORMAT()) == flowWireFormatFlatbuffer {
				return &isomorphicTypeRef{
					PortID:         isomorphicConfigPortID,
					SchemaName:     strings.TrimSpace(string(typeRef.SCHEMA_NAME())),
					FileIdentifier: strings.TrimSpace(string(typeRef.FILE_IDENTIFIER())),
					SchemaVersion:  strings.TrimSpace(string(typeRef.SCHEMA_VERSION())),
					RootTypeName:   strings.TrimSpace(string(typeRef.ROOT_TYPE())),
					SchemaHash:     append([]byte(nil), typeRef.SCHEMA_HASHBytes()...),
				}, nil
			}
		}
	}

	return nil, fmt.Errorf("isomorphic node %q config input port %q has no canonical FlatBuffer representation", nodeID, isomorphicConfigPortID)
}

// decodePLGHTTPTriggers reads FLOW_TRIGGERS and FLOW_TRIGGER_BINDINGS from a
// canonical $PLG FlatBuffer for http-request triggers (used when flow.json is
// absent beside runtime.wasm).
func decodePLGHTTPTriggers(buf []byte) []httpTriggerRoute {
	var routes []httpTriggerRoute
	func() {
		defer func() { _ = recover() }()
		if len(buf) < 8 || !plg.PLGBufferHasIdentifier(buf) {
			return
		}
		root := plg.GetRootAsPLG(buf, 0)
		bindingsByTrigger := make(map[string]string, root.FLOW_TRIGGER_BINDINGSLength())
		var binding plg.PLGFlowTriggerBinding
		for i := 0; i < root.FLOW_TRIGGER_BINDINGSLength(); i++ {
			if !root.FLOW_TRIGGER_BINDINGS(&binding, i) {
				continue
			}
			tid := strings.TrimSpace(string(binding.TRIGGER_ID()))
			portID := strings.TrimSpace(string(binding.TARGET_PORT_ID()))
			if tid != "" && portID != "" {
				bindingsByTrigger[tid] = portID
			}
		}

		var trig plg.PLGFlowTrigger
		for i := 0; i < root.FLOW_TRIGGERSLength(); i++ {
			if !root.FLOW_TRIGGERS(&trig, i) {
				continue
			}
			kind := strings.TrimSpace(string(trig.KIND()))
			if kind != "http-request" {
				continue
			}
			tid := strings.TrimSpace(string(trig.TRIGGER_ID()))
			portID := bindingsByTrigger[tid]
			if portID == "" {
				portID = "request"
			}
			method, path := parseHTTPTriggerRouteSpec("", string(trig.HTTP_PATH()), string(trig.SOURCE()))
			routes = append(routes, httpTriggerRoute{
				TriggerID:    tid,
				TriggerIndex: uint32(i),
				TargetPortID: portID,
				Method:       method,
				Path:         path,
			})
		}
	}()
	return routes
}
