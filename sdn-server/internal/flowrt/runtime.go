package flowrt

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	logging "github.com/ipfs/go-log/v2"
	"github.com/spacedatanetwork/sdn-server/internal/modulert"
	"github.com/spacedatanetwork/sdn-server/internal/wasmrt"
)

var log = logging.Logger("flowrt")

// FlowRuntime hosts a compiled SDN runtime WASM artifact. It binds the flow
// runtime ABI exports and provides a drain loop that dispatches node
// invocations to registered handlers.
type FlowRuntime struct {
	mod *wasmrt.Module
	mu  sync.Mutex

	// Descriptor counts cached at init
	NodeCount    uint32
	EdgeCount    uint32
	TriggerCount uint32
	DepCount     uint32

	// nodeInfo caches each node's STATIC dispatch identity (plugin/method/
	// node/dependency ids + dispatch model — constant data compiled into the
	// artifact) so the drain loop does not re-read descriptor structs and
	// C strings out of linear memory on every dispatch (loop C.5c: those
	// reads were ~40 cgo round-trips per request on an 8-node flow).
	nodeInfo []flowNodeInfo

	// edgeInfo caches the static generation-2 edge/type descriptor table when
	// the artifact exports it, so host and isomorphic boundaries can read exact
	// input type identity and validate/stamp output TypeDescriptorIdx.
	edgeInfo       []flowEdgeInfo
	routeEdgeCount uint32

	// hasDrainLinked reports the artifact exports the C.5c in-wasm scheduler
	// loop (space_data_module_runtime_drain_linked); probed once at load.
	hasDrainLinked bool

	// hasInvocationGen reports the artifact exports
	// space_data_module_runtime_get_current_invocation_generation (required for
	// active-generation validation of host/isomorphic output frames).
	hasInvocationGen bool

	// hasFree reports the artifact exports "free" for releasing host-allocated
	// invocation output frame descriptors and payloads after apply.
	hasFree bool

	// linkedSection, when set (loop C.7 direct linkage), brackets every
	// in-wasm drain_linked execution: the mount supplies a wrapper that holds
	// the store engine lock for the duration of the linked calls
	// (SQLITE_THREADSAFE=0) and harvests engine body-references before
	// releasing it. run() returns the drain execution error so the wrapper
	// can poison the engine on a trap.
	linkedSection func(run func() error) error

	// flowID is the program id handlers see as InvocationArgs.FlowID.
	flowID string
}

// SetFlowID names the flow this runtime runs (InvocationArgs.FlowID).
func (rt *FlowRuntime) SetFlowID(id string) {
	rt.flowID = id
}

// SetLinkedSection installs the linked-drain wrapper (see linkedSection).
func (rt *FlowRuntime) SetLinkedSection(fn func(run func() error) error) {
	rt.linkedSection = fn
}

// flowNodeInfo is the cached static identity of one flow node.
type flowNodeInfo struct {
	PluginID      string
	MethodID      string
	DependencyID  string
	NodeID        string
	DispatchModel string
}

// flowEdgeInfo is the cached static identity of one flow edge / type descriptor.
type flowEdgeInfo struct {
	FromNode                   uint32
	FromPort                   string
	ToNode                     uint32
	ToPort                     string
	SchemaName                 string
	FileIdentifier             string
	SchemaVersion              string
	SchemaHash                 []byte
	RootTypeName               string
	CanonicalFallbackAvailable bool
	Opaque                     bool
}

// hasIsomorphicNodes reports whether any node in the flow uses the
// "isomorphic" dispatch model.
func (rt *FlowRuntime) hasIsomorphicNodes() bool {
	if rt == nil {
		return false
	}
	for _, info := range rt.nodeInfo {
		if info.DispatchModel == "isomorphic" {
			return true
		}
	}
	return false
}

// NewFlowRuntime loads a compiled flow WASM artifact and binds the runtime ABI.
// Extra wasmrt options (e.g. additional host import modules such as the
// module-SDK hostcall bridge) are appended after the defaults.
func NewFlowRuntime(wasmBytes []byte, maxMemoryPages uint32, extraOpts ...wasmrt.Option) (*FlowRuntime, error) {
	// Accept publication-protected artifacts directly: the runtime payload is
	// the bytes before any appended SDS $REC trailer (module publication
	// standard). No-op for plain wasm.
	wasmBytes = modulert.StripPublicationTrailer(wasmBytes)
	opts := []wasmrt.Option{
		wasmrt.WithWASI(),
		wasmrt.WithHostModule("sdn", buildFlowHostFuncs("sdn")),
		wasmrt.WithHostModule("env", buildFlowHostFuncs("env")),
	}
	if maxMemoryPages > 0 {
		opts = append(opts, wasmrt.WithMaxMemoryPages(maxMemoryPages))
	}
	opts = append(opts, extraOpts...)

	mod, err := wasmrt.NewModule(wasmBytes, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create flow WASM module: %w", err)
	}

	// Run a declared initializer before reading any runtime descriptors.
	switch {
	case mod.HasFunction("_initialize"):
		if _, initErr := mod.Execute("_initialize"); initErr != nil {
			mod.Release()
			return nil, fmt.Errorf("flowrt: run WASI reactor initialization: %w", initErr)
		}
	case mod.HasFunction("__wasm_call_ctors"):
		if _, initErr := mod.Execute("__wasm_call_ctors"); initErr != nil {
			mod.Release()
			return nil, fmt.Errorf("flowrt: run command module constructors: %w", initErr)
		}
	}

	rt := &FlowRuntime{mod: mod}

	counts := []struct {
		name string
		dst  *uint32
	}{
		{runtimeExportNodeDescriptorCount, &rt.NodeCount},
		{runtimeExportEdgeDescriptorCount, &rt.EdgeCount},
		{runtimeExportTriggerDescriptorCount, &rt.TriggerCount},
		{runtimeExportDependencyDescriptorCount, &rt.DepCount},
	}
	for _, count := range counts {
		value, countErr := rt.executeUint32(count.name)
		if countErr != nil {
			rt.Release()
			return nil, fmt.Errorf("flowrt: read descriptor count %s: %w", count.name, countErr)
		}
		*count.dst = value
	}

	// Cache the static per-node dispatch identities once.
	rt.nodeInfo = make([]flowNodeInfo, rt.NodeCount)
	for i := uint32(0); i < rt.NodeCount; i++ {
		if dd, err := rt.GetNodeDispatchDescriptor(i); err == nil {
			rt.nodeInfo[i] = flowNodeInfo{
				PluginID:      rt.readCStringAt(dd.PluginIDPointer),
				MethodID:      rt.readCStringAt(dd.MethodIDPointer),
				DependencyID:  rt.readCStringAt(dd.DependencyIDPointer),
				NodeID:        rt.readCStringAt(dd.NodeIDPointer),
				DispatchModel: rt.readCStringAt(dd.DispatchModelPointer),
			}
		}
	}

	// Probe for the optional in-wasm scheduler loop (0 iterations = no-op),
	// checking export presence BEFORE calling Execute so missing optional
	// exports never poison the wasmrt.Module.
	if exportName, ok := rt.resolveExport(runtimeExportDrainLinked); ok {
		if _, err := rt.mod.Execute(exportName, int32(0)); err == nil {
			rt.hasDrainLinked = true
		}
	}

	_, rt.hasInvocationGen = rt.resolveExport(runtimeExportCurrentInvocationGeneration)
	rt.hasFree = rt.mod.HasFunction("free")

	// Cache generation-2 edge/type descriptors when exported by the artifact.
	if _, hasGen := rt.resolveExport(runtimeExportDescriptorABIGeneration); hasGen {
		if abiGen, genErr := rt.executeUint32(runtimeExportDescriptorABIGeneration); genErr == nil && abiGen == flowDescriptorABIGeneration2 {
			if _, hasEdges := rt.resolveExport(runtimeExportEdgeDescriptors); hasEdges {
				if basePtr, edgeErr := rt.executeUint32(runtimeExportEdgeDescriptors); edgeErr == nil && basePtr != 0 && rt.EdgeCount > 0 {
					rt.routeEdgeCount = rt.EdgeCount
					if _, hasRouteCount := rt.resolveExport(runtimeExportRouteEdgeDescriptorCount); hasRouteCount {
						if rc, rcErr := rt.executeUint32(runtimeExportRouteEdgeDescriptorCount); rcErr == nil && rc <= rt.EdgeCount {
							rt.routeEdgeCount = rc
						}
					}
					rt.edgeInfo = make([]flowEdgeInfo, rt.EdgeCount)
					for i := uint32(0); i < rt.EdgeCount; i++ {
						ed, edErr := readEdgeDescriptor(rt.mod, basePtr+i*flowEdgeDescriptorSize)
						if edErr != nil {
							rt.edgeInfo = nil
							break
						}
						var schemaHash []byte
						if ed.SchemaHashPointer != 0 && ed.SchemaHashSize > 0 && ed.SchemaHashSize <= 64 {
							schemaHash, _ = rt.mod.ReadMemory(ed.SchemaHashPointer, ed.SchemaHashSize)
						}
						rt.edgeInfo[i] = flowEdgeInfo{
							FromNode:                   ed.FromNode,
							FromPort:                   rt.readCStringAt(ed.FromPortPointer),
							ToNode:                     ed.ToNode,
							ToPort:                     rt.readCStringAt(ed.ToPortPointer),
							SchemaName:                 rt.readCStringAt(ed.SchemaNamePointer),
							FileIdentifier:             rt.readCStringAt(ed.FileIdentifierPointer),
							SchemaVersion:              rt.readCStringAt(ed.SchemaVersionPointer),
							SchemaHash:                 schemaHash,
							RootTypeName:               rt.readCStringAt(ed.RootTypeNamePointer),
							CanonicalFallbackAvailable: ed.CanonicalFallbackAvailable != 0,
							Opaque:                     ed.Opaque != 0,
						}
					}
				}
			}
		}
	}

	log.Infof("Flow runtime loaded: %d nodes, %d edges, %d triggers, %d deps (in-wasm linked drain: %v)",
		rt.NodeCount, rt.EdgeCount, rt.TriggerCount, rt.DepCount, rt.hasDrainLinked)

	return rt, nil
}

// Release frees all WasmEdge resources.
func (rt *FlowRuntime) Release() {
	if rt.mod != nil {
		rt.mod.Release()
		rt.mod = nil
	}
}

// Module returns the underlying wasmrt.Module for advanced use.
func (rt *FlowRuntime) Module() *wasmrt.Module { return rt.mod }

// ---------------------------------------------------------------------------
// ABI wrappers — all calls are serialized by the caller's mu.Lock
// ---------------------------------------------------------------------------

// resolveExport returns the exported symbol name (plain or underscore-prefixed)
// without executing a missing symbol (which would poison the wasmrt.Module).
func (rt *FlowRuntime) resolveExport(name string) (string, bool) {
	if rt.mod.HasFunction(name) {
		return name, true
	}
	alt := underscoreRuntimeExportName(name)
	if rt.mod.HasFunction(alt) {
		return alt, true
	}
	return "", false
}

// executeUint32 calls a required no-arg export returning a uint32.
func (rt *FlowRuntime) executeUint32(name string) (uint32, error) {
	exportName, ok := rt.resolveExport(name)
	if !ok {
		return 0, fmt.Errorf("export %q not found", name)
	}
	res, err := rt.mod.Execute(exportName)
	if err != nil {
		return 0, err
	}
	if len(res) == 0 {
		return 0, fmt.Errorf("export %q returned no values", name)
	}
	return uint32(wasmrt.ToInt32(res[0])), nil
}

// callVoid calls a no-arg void export.
func (rt *FlowRuntime) callVoid(name string) {
	if exportName, ok := rt.resolveExport(name); ok {
		rt.mod.Execute(exportName)
	}
}

// readCStringAt reads a null-terminated string from the module's memory.
func (rt *FlowRuntime) readCStringAt(ptr uint32) string {
	if ptr == 0 {
		return ""
	}
	s, _ := rt.mod.ReadCString(ptr, 1024)
	return s
}

// ResetState resets the flow runtime state.
func (rt *FlowRuntime) ResetState() {
	rt.callVoid(runtimeExportResetState)
}

// GetReadyNodeIndex returns the next node index ready for invocation,
// or InvalidIndex if none are ready.
func (rt *FlowRuntime) GetReadyNodeIndex() (uint32, error) {
	return rt.executeUint32(runtimeExportReadyNode)
}

// BeginInvocation begins invocation for the given node with a frame budget.
// Returns the number of consumed frames.
func (rt *FlowRuntime) BeginInvocation(nodeIndex uint32, frameBudget int32) int32 {
	exportName, ok := rt.resolveExport(runtimeExportBeginInvocation)
	if !ok {
		return 0
	}
	res, err := rt.mod.Execute(exportName, int32(nodeIndex), frameBudget)
	if err != nil || len(res) == 0 {
		return 0
	}
	return wasmrt.ToInt32(res[0])
}

// GetCurrentInvocationDescriptor reads the current invocation descriptor.
func (rt *FlowRuntime) GetCurrentInvocationDescriptor() (*FlowInvocationDescriptor, error) {
	ptr, err := rt.executeUint32(runtimeExportCurrentInvocation)
	if err != nil {
		return nil, err
	}
	if ptr == 0 || ptr == InvalidIndex {
		return nil, errors.New("no current invocation descriptor")
	}
	return readInvocationDescriptor(rt.mod, ptr)
}

// ApplyInvocationResult applies a handler's result back to the flow runtime.
// Returns the number of routed output frames.
func (rt *FlowRuntime) ApplyInvocationResult(nodeIndex uint32, result *InvocationResult, framesPtr uint32, frameCount uint32) uint32 {
	routed, err := rt.applyInvocationResult(nodeIndex, result, framesPtr, frameCount)
	if err != nil || routed < 0 {
		return 0
	}
	return uint32(routed)
}

func (rt *FlowRuntime) applyInvocationResult(nodeIndex uint32, result *InvocationResult, framesPtr uint32, frameCount uint32) (int32, error) {
	exportName, ok := rt.resolveExport(runtimeExportApplyInvocationResult)
	if !ok {
		return -1, fmt.Errorf("export %q not found", runtimeExportApplyInvocationResult)
	}
	yielded := int32(0)
	if result.Yielded {
		yielded = 1
	}
	res, err := rt.mod.Execute(exportName,
		int32(nodeIndex),
		result.StatusCode,
		int32(result.BacklogRemaining),
		yielded,
		int32(framesPtr),
		int32(frameCount),
	)
	if err != nil {
		return -1, err
	}
	if len(res) == 0 {
		return 0, nil
	}
	return wasmrt.ToInt32(res[0]), nil
}

func (rt *FlowRuntime) currentInvocationGeneration() uint32 {
	if !rt.hasInvocationGen {
		return 0
	}
	gen, err := rt.executeUint32(runtimeExportCurrentInvocationGeneration)
	if err != nil {
		return 0
	}
	return gen
}

func (rt *FlowRuntime) freeAllocations(allocs []uint32) {
	if !rt.hasFree {
		return
	}
	for i := len(allocs) - 1; i >= 0; i-- {
		if allocs[i] != 0 {
			rt.mod.Deallocate(allocs[i])
		}
	}
}

// CompleteInvocation completes the invocation for a node.
func (rt *FlowRuntime) CompleteInvocation(nodeIndex uint32) {
	rt.mod.Execute(runtimeExportCompleteInvocation, int32(nodeIndex))
}

// EnqueueTrigger enqueues a trigger without frame data.
func (rt *FlowRuntime) EnqueueTrigger(triggerIndex uint32) {
	rt.mod.Execute(runtimeExportEnqueueTriggerFrames, int32(triggerIndex))
}

// EnqueueTriggerFrame enqueues a frame to a trigger's input.
func (rt *FlowRuntime) EnqueueTriggerFrame(triggerIndex uint32, framePtr uint32) {
	rt.mod.Execute(runtimeExportEnqueueTriggerFrame, int32(triggerIndex), int32(framePtr))
}

// GetNodeDispatchDescriptor reads the dispatch descriptor at the given index.
func (rt *FlowRuntime) GetNodeDispatchDescriptor(index uint32) (*FlowNodeDispatchDescriptor, error) {
	basePtr, err := rt.executeUint32(runtimeExportNodeDispatchDescriptors)
	if err != nil {
		return nil, err
	}
	if basePtr == 0 {
		return nil, errors.New("no dispatch descriptors")
	}
	ptr := basePtr + index*flowNodeDispatchDescriptorSize
	return readNodeDispatchDescriptor(rt.mod, ptr)
}

// GetDependencyDescriptor reads the dependency descriptor at the given index.
func (rt *FlowRuntime) GetDependencyDescriptor(index uint32) (*SignedArtifactDependencyDescriptor, error) {
	basePtr, err := rt.executeUint32(runtimeExportDependencyDescriptors)
	if err != nil {
		return nil, err
	}
	if basePtr == 0 {
		return nil, errors.New("no dependency descriptors")
	}
	ptr := basePtr + index*signedArtifactDependencyDescriptorSize
	return readDependencyDescriptor(rt.mod, ptr)
}

// GetNodeRuntimeState reads the runtime state for a node.
func (rt *FlowRuntime) GetNodeRuntimeState(index uint32) (*FlowNodeRuntimeState, error) {
	basePtr, err := rt.executeUint32(runtimeExportNodeStates)
	if err != nil {
		return nil, err
	}
	if basePtr == 0 {
		return nil, errors.New("no node states")
	}
	ptr := basePtr + index*flowNodeRuntimeStateSize
	return readNodeRuntimeState(rt.mod, ptr)
}

// GetIngressRuntimeState reads the runtime state for an ingress.
func (rt *FlowRuntime) GetIngressRuntimeState(index uint32) (*FlowIngressRuntimeState, error) {
	basePtr, err := rt.executeUint32(runtimeExportIngressStates)
	if err != nil {
		return nil, err
	}
	if basePtr == 0 {
		return nil, errors.New("no ingress states")
	}
	ptr := basePtr + index*flowIngressRuntimeStateSize
	return readIngressRuntimeState(rt.mod, ptr)
}

// ---------------------------------------------------------------------------
// Drain loop — the core scheduling loop
// ---------------------------------------------------------------------------

// Drain runs the flow scheduling loop: get ready node → begin invocation →
// dispatch to handler → apply result → repeat until idle or maxIterations.
func (rt *FlowRuntime) Drain(ctx context.Context, handlers HandlerMap, opts DrainOptions) (*DrainResult, error) {
	return rt.drain(ctx, handlers, opts, rt.mod.ExecuteContext)
}

// drain separates guest dispatch from host scheduling for failure-path tests.
func (rt *FlowRuntime) drain(ctx context.Context, handlers HandlerMap, opts DrainOptions, execute func(context.Context, string, ...interface{}) ([]interface{}, error)) (*DrainResult, error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()

	maxIter := opts.MaxIterations
	if maxIter <= 0 {
		maxIter = 10000 // safety limit
	}

	result := &DrainResult{}
	linkedExport := runtimeExportDrainLinked
	if rt.hasDrainLinked && !rt.mod.HasFunction(linkedExport) {
		linkedExport = underscoreRuntimeExportName(linkedExport)
	}

	for i := 0; i < maxIter; i++ {
		select {
		case <-ctx.Done():
			return result, ctx.Err()
		default:
		}

		// In-wasm scheduler loop (loop C.5c): run every ready linked-direct
		// node inside ONE guest call — ready-node selection, dispatch, and
		// frame routing never cross the host boundary. The host loop below
		// then only services host-model nodes (and acts as the fallback for
		// artifacts predating the export). Engine-linked artifacts (loop
		// C.7) run the whole drain inside the mount's linkedSection: the
		// store engine lock is held while direct engine calls execute, and
		// engine body-refs are harvested before it is released.
		if rt.hasDrainLinked {
			runLinked := func() error {
				res, err := execute(ctx, linkedExport, int32(maxIter))
				if err != nil {
					return err
				}
				if dispatched := wasmrt.ToInt32(res[0]); dispatched > 0 {
					result.NodesInvoked += int(dispatched)
					result.Iterations += int(dispatched)
				}
				return nil
			}
			if rt.linkedSection != nil {
				if err := rt.linkedSection(runLinked); err != nil {
					return result, fmt.Errorf("linked drain: %w", err)
				}
			} else {
				if err := runLinked(); err != nil && flowContextDone(ctx, err) {
					return result, fmt.Errorf("linked drain: %w", err)
				}
			}
		}

		nodeIndex, readyErr := rt.GetReadyNodeIndex()
		if readyErr != nil {
			return result, fmt.Errorf("flowrt: read ready node: %w", readyErr)
		}
		if nodeIndex == InvalidIndex {
			break // no more ready nodes
		}

		result.Iterations++

		// Begin invocation with default frame budget
		consumed := rt.BeginInvocation(nodeIndex, 64)
		if consumed < 0 {
			log.Warnf("BeginInvocation(%d) returned %d", nodeIndex, consumed)
			rt.CompleteInvocation(nodeIndex)
			continue
		}

		// The node's dispatch identity is static per artifact — served from
		// the init-time cache instead of re-reading descriptor structs and C
		// strings out of linear memory on every dispatch (loop C.5c).
		var info flowNodeInfo
		if nodeIndex < uint32(len(rt.nodeInfo)) {
			info = rt.nodeInfo[nodeIndex]
		}
		pluginID := info.PluginID
		methodID := info.MethodID
		dependencyID := info.DependencyID
		nodeID := info.NodeID

		// Resolve handler BEFORE touching descriptor/input frames:
		// linked-direct nodes consume their (possibly multi-megabyte) frames
		// entirely inside the artifact's linear memory — copying them out
		// here just to discard them was a per-dispatch stream-sized copy.
		//
		// Isomorphic nodes are strictly node-scoped (keyed by nodeID or
		// nodeID:methodID) and fail closed when unmounted rather than silently
		// skipping or allowing a broad plugin/method handler to intercept them.
		var handler Handler
		if info.DispatchModel == "isomorphic" {
			if nodeID != "" && methodID != "" {
				handler = handlers[nodeID+":"+methodID]
			}
			if handler == nil && nodeID != "" {
				handler = handlers[nodeID]
			}
		} else {
			handler = handlers.Resolve(pluginID, methodID, dependencyID, nodeID)
		}
		if handler == nil {
			if info.DispatchModel == "isomorphic" {
				_, _ = rt.applyInvocationResult(nodeIndex, &InvocationResult{StatusCode: -1}, 0, 0)
				rt.CompleteInvocation(nodeIndex)
				return result, fmt.Errorf("flowrt: isomorphic node %q (%s:%s) has no mounted handler", nodeID, pluginID, methodID)
			}
			log.Debugf("No handler for %s:%s (node=%s, dep=%s)", pluginID, methodID, nodeID, dependencyID)
			result.HandlersSkipped++

			if info.DispatchModel == "linked-direct" {
				if err := rt.dispatchDirectWith(ctx, nodeIndex, execute); err != nil {
					return result, err
				}
				result.NodesInvoked++
				continue
			}

			rt.CompleteInvocation(nodeIndex)
			continue
		}

		// Host/isomorphic dispatch: read the invocation descriptor + input frames.
		invDesc, err := rt.GetCurrentInvocationDescriptor()
		if err != nil {
			log.Warnf("GetCurrentInvocationDescriptor: %v", err)
			rt.CompleteInvocation(nodeIndex)
			if info.DispatchModel == "isomorphic" {
				return result, fmt.Errorf("flowrt: isomorphic node %q invocation descriptor: %w", nodeID, err)
			}
			continue
		}
		frames, err := rt.readInputFrames(invDesc)
		if err != nil {
			log.Warnf("readInputFrames: %v", err)
			rt.CompleteInvocation(nodeIndex)
			if info.DispatchModel == "isomorphic" {
				return result, fmt.Errorf("flowrt: isomorphic node %q input frames: %w", nodeID, err)
			}
			continue
		}

		// Invoke handler
		args := &InvocationArgs{
			FlowID:       rt.flowID,
			NodeIndex:    nodeIndex,
			PluginID:     pluginID,
			MethodID:     methodID,
			DependencyID: dependencyID,
			NodeID:       nodeID,
			Frames:       frames,
		}

		handlerResult, err := handler(ctx, args)
		if err != nil {
			if info.DispatchModel == "isomorphic" {
				_, _ = rt.applyInvocationResult(nodeIndex, &InvocationResult{StatusCode: -1}, 0, 0)
				rt.CompleteInvocation(nodeIndex)
				return result, fmt.Errorf("flowrt: isomorphic node %q (%s:%s): %w", nodeID, pluginID, methodID, err)
			}
			log.Warnf("Handler %s:%s error: %v", pluginID, methodID, err)
			handlerResult = &InvocationResult{StatusCode: -1}
		}
		if handlerResult == nil {
			handlerResult = &InvocationResult{StatusCode: 0}
		}

		// Write output frames and apply result
		framesPtr, frameCount, allocs, writeErr := rt.writeOutputFrames(nodeIndex, handlerResult.Outputs)
		if writeErr != nil {
			rt.freeAllocations(allocs)
			_, _ = rt.applyInvocationResult(nodeIndex, &InvocationResult{StatusCode: -1}, 0, 0)
			rt.CompleteInvocation(nodeIndex)
			return result, fmt.Errorf("flowrt: node %q output frames: %w", nodeID, writeErr)
		}
		applied, applyErr := rt.applyInvocationResult(nodeIndex, handlerResult, framesPtr, frameCount)
		rt.freeAllocations(allocs)
		rt.CompleteInvocation(nodeIndex)
		if applyErr != nil {
			return result, fmt.Errorf("flowrt: apply result for node %q: %w", nodeID, applyErr)
		}
		if applied < 0 {
			return result, fmt.Errorf("flowrt: runtime rejected output frames for node %q (code %d)", nodeID, applied)
		}
		result.NodesInvoked++
	}

	return result, nil
}

// DrainOnce runs a single drain pass (convenience for trigger handlers).
func (rt *FlowRuntime) DrainOnce(ctx context.Context, handlers HandlerMap) (*DrainResult, error) {
	return rt.Drain(ctx, handlers, DrainOptions{MaxIterations: 1000})
}

// readInputFrames reads the input frames from an invocation descriptor.
func (rt *FlowRuntime) readInputFrames(inv *FlowInvocationDescriptor) ([]FrameData, error) {
	if inv.FrameCount == 0 || inv.FramesPointer == 0 {
		return nil, nil
	}

	frames := make([]FrameData, 0, inv.FrameCount)
	for i := uint32(0); i < inv.FrameCount; i++ {
		ptr := inv.FramesPointer + i*flowFrameDescriptorSize
		fd, err := readFrameDescriptor(rt.mod, ptr)
		if err != nil {
			return frames, err
		}
		if !fd.Occupied {
			continue
		}

		portID := rt.readCStringAt(fd.PortIDPointer)

		var payload []byte
		if fd.Size > 0 && fd.Offset > 0 {
			payload, err = rt.mod.ReadMemory(fd.Offset, fd.Size)
			if err != nil {
				return frames, fmt.Errorf("read frame payload at %d len %d: %w", fd.Offset, fd.Size, err)
			}
		}

		frame := FrameData{
			PortID:      portID,
			Bytes:       payload,
			StreamID:    fd.StreamID,
			Sequence:    fd.Sequence,
			EndOfStream: fd.EndOfStream,
			WireFormat:  fd.WireFormat,
		}
		if fd.TypeDescriptorIdx < uint32(len(rt.edgeInfo)) {
			edge := rt.edgeInfo[fd.TypeDescriptorIdx]
			if !edge.Opaque {
				frame.SchemaName = edge.SchemaName
				frame.FileIdentifier = edge.FileIdentifier
				frame.RootTypeName = edge.RootTypeName
				frame.SchemaVersion = edge.SchemaVersion
				if len(edge.SchemaHash) > 0 {
					frame.SchemaHash = append([]byte(nil), edge.SchemaHash...)
				}
			}
		}
		frames = append(frames, frame)
	}
	return frames, nil
}

// resolveOutputTypeDescriptor finds the outgoing route edge descriptor index
// matching (nodeIndex, out.PortID) and out's optional SDS type identity.
func (rt *FlowRuntime) resolveOutputTypeDescriptor(nodeIndex uint32, out FrameOutput) (uint32, error) {
	if len(rt.edgeInfo) == 0 || rt.routeEdgeCount == 0 {
		return InvalidIndex, nil
	}
	hasOutgoing := false
	limit := rt.routeEdgeCount
	if uint32(len(rt.edgeInfo)) < limit {
		limit = uint32(len(rt.edgeInfo))
	}
	declaresIdentity := out.SchemaName != "" || out.FileIdentifier != "" || out.RootTypeName != ""
	for edgeIdx := uint32(0); edgeIdx < limit; edgeIdx++ {
		edge := rt.edgeInfo[edgeIdx]
		if edge.FromNode != nodeIndex || edge.FromPort != out.PortID {
			continue
		}
		hasOutgoing = true
		if edge.Opaque {
			if declaresIdentity {
				continue
			}
			return edgeIdx, nil
		}
		if out.SchemaName != "" && out.SchemaName != edge.SchemaName {
			continue
		}
		if out.FileIdentifier != "" && out.FileIdentifier != edge.FileIdentifier {
			continue
		}
		if out.RootTypeName != "" && out.RootTypeName != edge.RootTypeName {
			continue
		}
		return edgeIdx, nil
	}
	if hasOutgoing {
		return InvalidIndex, fmt.Errorf("output frame on port %q (%s/%s/%s) does not match any compiled outgoing edge type",
			out.PortID, out.SchemaName, out.FileIdentifier, out.RootTypeName)
	}
	return InvalidIndex, nil
}

// writeOutputFrames allocates output frame descriptors in WASM memory.
// Returns the pointer to the frame array, the count, and all guest pointers to
// free after ApplyInvocationResult completes.
func (rt *FlowRuntime) writeOutputFrames(nodeIndex uint32, outputs []FrameOutput) (uint32, uint32, []uint32, error) {
	if len(outputs) == 0 {
		return 0, 0, nil, nil
	}

	count := uint32(len(outputs))
	totalSize := count * flowFrameDescriptorSize
	arrPtr, err := rt.mod.AllocateSize(totalSize)
	if err != nil {
		return 0, 0, nil, fmt.Errorf("allocate output frame descriptors: %w", err)
	}
	allocs := make([]uint32, 0, 1+len(outputs)*2)
	allocs = append(allocs, arrPtr)

	gen := rt.currentInvocationGeneration()

	for i, out := range outputs {
		typeDescIdx, typeErr := rt.resolveOutputTypeDescriptor(nodeIndex, out)
		if typeErr != nil {
			return 0, 0, allocs, typeErr
		}

		// Allocate payload in WASM memory
		var payloadOffset uint32
		if len(out.Bytes) > 0 {
			payloadOffset, err = rt.mod.Allocate(out.Bytes)
			if err != nil {
				return 0, 0, allocs, fmt.Errorf("allocate output payload for port %q: %w", out.PortID, err)
			}
			allocs = append(allocs, payloadOffset)
		}

		// Allocate portID string
		var portIDPtr uint32
		if out.PortID != "" {
			portIDPtr, err = rt.mod.AllocateString(out.PortID)
			if err != nil {
				return 0, 0, allocs, fmt.Errorf("allocate output portID %q: %w", out.PortID, err)
			}
			allocs = append(allocs, portIDPtr)
		}

		fd := &FlowFrameDescriptor{
			IngressIndex:      gen,
			TypeDescriptorIdx: typeDescIdx,
			PortIDPointer:     portIDPtr,
			Alignment:         1,
			Offset:            payloadOffset,
			Size:              uint32(len(out.Bytes)),
			StreamID:          out.StreamID,
			Sequence:          out.Sequence,
			EndOfStream:       out.EndOfStream,
			Occupied:          true,
			WireFormat:        out.WireFormat,
			Lifetime:          1,
		}

		framePtr := arrPtr + uint32(i)*flowFrameDescriptorSize
		if err := writeFrameDescriptor(rt.mod, framePtr, fd); err != nil {
			return 0, 0, allocs, fmt.Errorf("write output frame descriptor %d: %w", i, err)
		}
	}

	return arrPtr, count, allocs, nil
}

// dispatchDirect calls the linked-direct dispatch for the current invocation.
func (rt *FlowRuntime) dispatchDirect(ctx context.Context, nodeIndex uint32) error {
	return rt.dispatchDirectWith(ctx, nodeIndex, rt.mod.ExecuteContext)
}

func (rt *FlowRuntime) dispatchDirectWith(ctx context.Context, nodeIndex uint32, execute func(context.Context, string, ...interface{}) ([]interface{}, error)) error {
	name := runtimeExportDispatchCurrentInvocation
	if !rt.mod.HasFunction(name) {
		name = underscoreRuntimeExportName(name)
	}
	if _, err := execute(ctx, name, int32(64)); err != nil {
		if flowContextDone(ctx, err) {
			return fmt.Errorf("direct dispatch: %w", err)
		}
		// Preserve the legacy alternate-export attempt and completion on failure.
		if name == runtimeExportDispatchCurrentInvocation {
			if _, err := execute(ctx, underscoreRuntimeExportName(name), int32(64)); err != nil && flowContextDone(ctx, err) {
				return fmt.Errorf("direct dispatch: %w", err)
			}
		}
	}
	rt.CompleteInvocation(nodeIndex)
	return nil
}

// WasmEdge's async wait rounds a deadline down to whole milliseconds. Join the
// context timer across that final fraction before deciding to use the fallback.
func flowContextDone(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return true
	}
	if errors.Is(err, wasmrt.ErrExecutionTimeout) {
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= time.Millisecond {
			<-ctx.Done()
			return true
		}
	}
	return false
}
