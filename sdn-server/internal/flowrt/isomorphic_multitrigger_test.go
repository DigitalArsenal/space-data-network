package flowrt

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/MBL"
	flatbuffers "github.com/google/flatbuffers/go"

	"github.com/spacedatanetwork/sdn-server/internal/config"
	"github.com/spacedatanetwork/sdn-server/internal/modulert"
	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
)

func readTestHexKey(t *testing.T, path string) modulert.PublisherKey {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read pubkey %s: %v", path, err)
	}
	key, err := hex.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("decode pubkey %s: %v", path, err)
	}
	return key
}

func enqueueFlowFrame(t *testing.T, rt *FlowRuntime, triggerIdx uint32, portID string, payload []byte) {
	t.Helper()
	portBytes := append([]byte(portID), 0)
	buf := make([]byte, flowFrameDescriptorSize+len(portBytes)+len(payload))
	copy(buf[flowFrameDescriptorSize:], portBytes)
	copy(buf[flowFrameDescriptorSize+len(portBytes):], payload)
	framePtr, err := rt.Module().AllocateSize(uint32(len(buf)))
	if err != nil {
		t.Fatalf("AllocateSize(%d): %v", len(buf), err)
	}
	encodeFrameDescriptor(
		buf[:flowFrameDescriptorSize],
		newIngressFrameDescriptor(framePtr, len(portBytes), len(payload)),
	)
	if err := rt.Module().WriteMemory(framePtr, buf); err != nil {
		t.Fatalf("WriteMemory: %v", err)
	}
	rt.EnqueueTriggerFrame(triggerIdx, framePtr)
}

// buildArtifactWithTamperedTrailerManifest keeps the exact portable WASM bytes
// and original ML-DSA-65 signature entry intact while replacing the trailer's
// unsigned MBL manifest entry with tamperedManifest.
func buildArtifactWithTamperedTrailerManifest(t *testing.T, signedArtifact []byte, tamperedManifest []byte) []byte {
	t.Helper()
	portable := modulert.StripPublicationTrailer(signedArtifact)
	recBytes := modulert.PublicationTrailerRecordBytes(signedArtifact)
	if len(recBytes) == 0 {
		t.Fatal("signedArtifact has no publication trailer")
	}

	// Locate original signature entry payload from the existing MBL record.
	rootPos := flatbuffers.GetUOffsetT(recBytes)
	rootTab := flatbuffers.Table{Bytes: recBytes, Pos: rootPos}
	recordsFieldOff := flatbuffers.UOffsetT(rootTab.Offset(6))
	recCount := rootTab.VectorLen(recordsFieldOff)
	vecBase := rootTab.Vector(recordsFieldOff)

	var sigPayload []byte
	for i := 0; i < recCount; i++ {
		elemPos := rootTab.Indirect(vecBase + flatbuffers.UOffsetT(i)*4)
		recTab := flatbuffers.Table{Bytes: recBytes, Pos: elemPos}
		stdOff := flatbuffers.UOffsetT(recTab.Offset(8))
		if stdOff == 0 || !strings.EqualFold(strings.TrimSpace(string(recTab.ByteVector(stdOff+recTab.Pos))), "MBL") {
			continue
		}
		var mblTab flatbuffers.Table
		recTab.Union(&mblTab, flatbuffers.UOffsetT(recTab.Offset(6)))
		mbl := &MBL.MBL{}
		mbl.Init(mblTab.Bytes, mblTab.Pos)
		var entry MBL.ModuleBundleEntry
		for j := 0; j < mbl.EntriesLength(); j++ {
			if mbl.Entries(&entry, j) && entry.Role() == MBL.ModuleBundleEntryRoleSIGNATURE {
				sigPayload = append([]byte(nil), entry.PayloadBytes()...)
				break
			}
		}
	}
	if len(sigPayload) == 0 {
		t.Fatal("could not find original signature entry in trailer")
	}

	b := flatbuffers.NewBuilder(len(sigPayload) + len(tamperedManifest) + 512)

	sigID := b.CreateString("signature")
	sigSec := b.CreateString("sds.signature")
	sigBody := b.CreateByteVector(sigPayload)
	MBL.ModuleBundleEntryStart(b)
	MBL.ModuleBundleEntryAddEntryId(b, sigID)
	MBL.ModuleBundleEntryAddRole(b, MBL.ModuleBundleEntryRoleSIGNATURE)
	MBL.ModuleBundleEntryAddSectionName(b, sigSec)
	MBL.ModuleBundleEntryAddPayloadEncoding(b, MBL.ModulePayloadEncodingJSON_UTF8)
	MBL.ModuleBundleEntryAddPayload(b, sigBody)
	sigEntry := MBL.ModuleBundleEntryEnd(b)

	manID := b.CreateString("manifest")
	manSec := b.CreateString("sds.manifest")
	manBody := b.CreateByteVector(tamperedManifest)
	MBL.ModuleBundleEntryStart(b)
	MBL.ModuleBundleEntryAddEntryId(b, manID)
	MBL.ModuleBundleEntryAddRole(b, MBL.ModuleBundleEntryRoleMANIFEST)
	MBL.ModuleBundleEntryAddSectionName(b, manSec)
	MBL.ModuleBundleEntryAddPayloadEncoding(b, MBL.ModulePayloadEncodingFLATBUFFER)
	MBL.ModuleBundleEntryAddPayload(b, manBody)
	manEntry := MBL.ModuleBundleEntryEnd(b)

	MBL.MBLStartEntriesVector(b, 2)
	b.PrependUOffsetT(manEntry)
	b.PrependUOffsetT(sigEntry)
	entriesVec := b.EndVector(2)

	MBL.MBLStart(b)
	MBL.MBLAddEntries(b, entriesVec)
	mblOff := MBL.MBLEnd(b)

	stdOff := b.CreateString("MBL")
	b.StartObject(3)
	b.PrependUOffsetTSlot(2, stdOff, 0)
	b.PrependUOffsetTSlot(1, mblOff, 0)
	b.PrependByteSlot(0, 80, 0)
	recordOff := b.EndObject()

	b.StartVector(4, 1, 4)
	b.PrependUOffsetT(recordOff)
	recordsVec := b.EndVector(1)

	verOff := b.CreateString("1.0.0")
	b.StartObject(2)
	b.PrependUOffsetTSlot(1, recordsVec, 0)
	b.PrependUOffsetTSlot(0, verOff, 0)
	rootOff := b.EndObject()
	b.FinishWithFileIdentifier(rootOff, []byte("$REC"))

	return appendFlowPublicationTrailer(portable, b.FinishedBytes())
}

// TestIsomorphicAndMultiTrigger is the single end-to-end verification for
// Phase 4B (stack #2202 REQ-07): real SDK-compiled WASM flow & child artifacts
// executed in WasmEdge covering:
//  1. Mixed linked-direct + artifact-locked isomorphic child execution with
//     isolated per-node instances and signed parent CONFIG injection;
//  2. Fail-closed security/integrity refusals (unmounted isomorphic node,
//     child SHA-256 mismatch, untrusted/tampered ML-DSA-65 signatures,
//     tampered trailer manifest, missing child artifact, and CONFIG override);
//  3. Multi-trigger http-request routing & bundle children/ mounting in
//     httpmount.go over real HTTP requests.
func TestIsomorphicAndMultiTrigger(t *testing.T) {
	fixtureRoot := filepath.Join("testdata", "isomorphic-multitrigger")
	mixedDir := filepath.Join(fixtureRoot, "mixed")
	multiHTTPDir := filepath.Join(fixtureRoot, "multi-http")

	parentWasm, err := os.ReadFile(filepath.Join(mixedDir, "mixed-flow.wasm"))
	if err != nil {
		t.Fatalf("read mixed-flow.wasm: %v", err)
	}
	parentPub := readTestHexKey(t, filepath.Join(mixedDir, "mixed-flow.pub.hex"))

	childWasm, err := os.ReadFile(filepath.Join(mixedDir, "child-echo.wasm"))
	if err != nil {
		t.Fatalf("read child-echo.wasm: %v", err)
	}
	childPub := readTestHexKey(t, filepath.Join(mixedDir, "child-echo.pub.hex"))

	t.Run("mixed_linked_direct_and_isomorphic_roundtrip_and_signed_config", func(t *testing.T) {
		rt, err := NewFlowRuntime(parentWasm, 1024)
		if err != nil {
			t.Fatalf("NewFlowRuntime(mixed-flow): %v", err)
		}
		defer rt.Release()

		// Fail-closed check: draining a flow with an unmounted isomorphic node
		// must return an error rather than silently skipping the node.
		enqueueFlowFrame(t, rt, 0, "request", []byte{0x01, 0x02})
		if _, drainErr := rt.Drain(context.Background(), HandlerMap{}, DrainOptions{}); drainErr == nil {
			t.Fatal("Drain() without mounted isomorphic handlers succeeded, want fail-closed error")
		} else if !strings.Contains(drainErr.Error(), "no mounted handler") {
			t.Fatalf("expected fail-closed unmounted isomorphic error, got: %v", drainErr)
		}
		rt.ResetState()

		mounted, err := MountIsomorphicChildren(
			rt,
			parentWasm,
			[]IsomorphicChildArtifact{
				{
					PluginID:  "test.isomorphic.echo",
					WASMBytes: childWasm,
				},
			},
			IsomorphicMountOptions{
				TrustedPublicKeys: []modulert.PublisherKey{parentPub, childPub},
				RequireSignature:  true,
			},
		)
		if err != nil {
			t.Fatalf("MountIsomorphicChildren: %v", err)
		}
		defer mounted.Close()

		if len(mounted.Children) != 2 {
			t.Fatalf("mounted children = %d, want 2 (iso-a, iso-b)", len(mounted.Children))
		}
		isoA := mounted.Children["iso-a"]
		isoB := mounted.Children["iso-b"]
		if isoA == nil || isoB == nil {
			t.Fatalf("expected iso-a and iso-b children, got keys: %v", mounted.Children)
		}
		if !bytes.Equal(isoA.Config, []byte{0xa1}) || !bytes.Equal(isoB.Config, []byte{0xb2}) {
			t.Fatalf("signed configs = iso-a:%x iso-b:%x, want a1 / b2", isoA.Config, isoB.Config)
		}
		if isoA.ConfigInputPortID != "config" || isoB.ConfigInputPortID != "config" {
			t.Fatalf("config input ports = %q / %q, want config", isoA.ConfigInputPortID, isoB.ConfigInputPortID)
		}

		// Custom handler must not override node-scoped isomorphic dispatch.
		if _, err := mounted.MergeHandlers(HandlerMap{
			"test.isomorphic.echo:echo": func(context.Context, *InvocationArgs) (*InvocationResult, error) {
				return &InvocationResult{StatusCode: 0}, nil
			},
		}); err == nil {
			t.Fatal("MergeHandlers allowed plugin:method override of isomorphic node, want error")
		}

		sinkFrames := map[string][]byte{}
		handlers, err := mounted.MergeHandlers(HandlerMap{
			"test.host.sink-a:collect": func(_ context.Context, args *InvocationArgs) (*InvocationResult, error) {
				if len(args.Frames) > 0 {
					sinkFrames["sink-a"] = append([]byte(nil), args.Frames[0].Bytes...)
				}
				return &InvocationResult{StatusCode: 0}, nil
			},
			"test.host.sink-b:collect": func(_ context.Context, args *InvocationArgs) (*InvocationResult, error) {
				if len(args.Frames) > 0 {
					sinkFrames["sink-b"] = append([]byte(nil), args.Frames[0].Bytes...)
				}
				return &InvocationResult{StatusCode: 0}, nil
			},
		})
		if err != nil {
			t.Fatalf("MergeHandlers: %v", err)
		}

		// Round 1: linked-pre prepends 0x5a, iso-a prepends [0xa1, count=1],
		// iso-b prepends [0xb2, count=1] (separate isolated WasmEdge VM!).
		p1 := []byte{0x11, 0x22, 0x33, 0x44}
		enqueueFlowFrame(t, rt, 0, "request", p1)
		res, err := rt.Drain(context.Background(), handlers, DrainOptions{})
		if err != nil {
			t.Fatalf("Drain round 1: %v", err)
		}
		if res.NodesInvoked < 5 {
			t.Fatalf("round 1 NodesInvoked = %d, want >= 5", res.NodesInvoked)
		}

		wantA1 := []byte{0xa1, 0x01, 0x5a, 0x11, 0x22, 0x33, 0x44}
		wantB1 := []byte{0xb2, 0x01, 0xa1, 0x01, 0x5a, 0x11, 0x22, 0x33, 0x44}
		if !bytes.Equal(sinkFrames["sink-a"], wantA1) {
			t.Fatalf("round 1 sink-a = %x, want %x", sinkFrames["sink-a"], wantA1)
		}
		if !bytes.Equal(sinkFrames["sink-b"], wantB1) {
			t.Fatalf("round 1 sink-b = %x, want %x", sinkFrames["sink-b"], wantB1)
		}

		// Round 2: confirms each node retains its own isolated instance state.
		p2 := []byte{0xfe, 0xed}
		enqueueFlowFrame(t, rt, 0, "request", p2)
		if _, err := rt.Drain(context.Background(), handlers, DrainOptions{}); err != nil {
			t.Fatalf("Drain round 2: %v", err)
		}
		wantA2 := []byte{0xa1, 0x02, 0x5a, 0xfe, 0xed}
		wantB2 := []byte{0xb2, 0x02, 0xa1, 0x02, 0x5a, 0xfe, 0xed}
		if !bytes.Equal(sinkFrames["sink-a"], wantA2) {
			t.Fatalf("round 2 sink-a = %x, want %x", sinkFrames["sink-a"], wantA2)
		}
		if !bytes.Equal(sinkFrames["sink-b"], wantB2) {
			t.Fatalf("round 2 sink-b = %x, want %x", sinkFrames["sink-b"], wantB2)
		}
	})

	t.Run("security_and_integrity_refusals", func(t *testing.T) {
		rt, err := NewFlowRuntime(parentWasm, 1024)
		if err != nil {
			t.Fatalf("NewFlowRuntime: %v", err)
		}
		defer rt.Release()

		untrustedSeed := make([]byte, pqcrypto.MLDSASeedSize)
		if _, err := rand.Read(untrustedSeed); err != nil {
			t.Fatalf("rand.Read: %v", err)
		}
		untrustedPub, err := pqcrypto.MLDSA65PublicKey(untrustedSeed)
		if err != nil {
			t.Fatalf("MLDSA65PublicKey: %v", err)
		}

		// (a) Child SHA-256 mismatch.
		badHashChild := append([]byte(nil), childWasm...)
		badHashChild[len(badHashChild)-1] ^= 0xff
		if m, err := MountIsomorphicChildren(rt, parentWasm, []IsomorphicChildArtifact{
			{PluginID: "test.isomorphic.echo", WASMBytes: badHashChild},
		}, IsomorphicMountOptions{
			TrustedPublicKeys: []modulert.PublisherKey{parentPub, childPub},
			RequireSignature:  true,
		}); err == nil {
			m.Close()
			t.Fatal("MountIsomorphicChildren accepted SHA-256-mismatched child, want refusal")
		} else if !strings.Contains(err.Error(), "SHA-256 mismatch") {
			t.Fatalf("expected SHA-256 mismatch error, got: %v", err)
		}

		// (b) Untrusted ML-DSA-65 signer on parent.
		if m, err := MountIsomorphicChildren(rt, parentWasm, []IsomorphicChildArtifact{
			{PluginID: "test.isomorphic.echo", WASMBytes: childWasm},
		}, IsomorphicMountOptions{
			TrustedPublicKeys: []modulert.PublisherKey{untrustedPub},
			RequireSignature:  true,
		}); err == nil {
			m.Close()
			t.Fatal("MountIsomorphicChildren accepted untrusted parent signer, want refusal")
		} else if !strings.Contains(err.Error(), "parent signature") {
			t.Fatalf("expected parent signature refusal, got: %v", err)
		}

		// (c) Untrusted ML-DSA-65 signer on child (parent trusted, child not).
		if m, err := MountIsomorphicChildren(rt, parentWasm, []IsomorphicChildArtifact{
			{PluginID: "test.isomorphic.echo", WASMBytes: childWasm},
		}, IsomorphicMountOptions{
			TrustedPublicKeys: []modulert.PublisherKey{parentPub},
			RequireSignature:  true,
		}); err == nil {
			m.Close()
			t.Fatal("MountIsomorphicChildren accepted untrusted child signer, want refusal")
		} else if !strings.Contains(err.Error(), "signature verification failed") {
			t.Fatalf("expected child signature refusal, got: %v", err)
		}

		// (d) Tampered ML-DSA-65 signed parent artifact bytes.
		tamperedParent := append([]byte(nil), parentWasm...)
		tamperedParent[16] ^= 0x01
		if m, err := MountIsomorphicChildren(rt, tamperedParent, []IsomorphicChildArtifact{
			{PluginID: "test.isomorphic.echo", WASMBytes: childWasm},
		}, IsomorphicMountOptions{
			TrustedPublicKeys: []modulert.PublisherKey{parentPub, childPub},
			RequireSignature:  true,
		}); err == nil {
			m.Close()
			t.Fatal("MountIsomorphicChildren accepted tampered parent bytes, want refusal")
		} else if !strings.Contains(err.Error(), "parent signature") {
			t.Fatalf("expected tampered parent signature refusal, got: %v", err)
		}

		// (e) Tampered unsigned trailer manifest (portable bytes + signature still valid).
		alteredTrailerParent := buildArtifactWithTamperedTrailerManifest(t, parentWasm, []byte("tampered-manifest"))
		if m, err := MountIsomorphicChildren(rt, alteredTrailerParent, []IsomorphicChildArtifact{
			{PluginID: "test.isomorphic.echo", WASMBytes: childWasm},
		}, IsomorphicMountOptions{
			TrustedPublicKeys: []modulert.PublisherKey{parentPub, childPub},
			RequireSignature:  true,
		}); err == nil {
			m.Close()
			t.Fatal("MountIsomorphicChildren accepted tampered trailer manifest, want refusal")
		} else if !strings.Contains(err.Error(), "trailer_manifest_mismatch") {
			t.Fatalf("expected trailer_manifest_mismatch refusal, got: %v", err)
		}

		// (f) Missing child artifact.
		if m, err := MountIsomorphicChildren(rt, parentWasm, nil, IsomorphicMountOptions{
			TrustedPublicKeys: []modulert.PublisherKey{parentPub, childPub},
			RequireSignature:  true,
		}); err == nil {
			m.Close()
			t.Fatal("MountIsomorphicChildren succeeded with missing child artifact, want refusal")
		} else if !strings.Contains(err.Error(), "missing exact isomorphic child artifact") {
			t.Fatalf("expected missing child artifact refusal, got: %v", err)
		}

		// (g) Attempt to override signed CONFIG input port must fail and NEVER
		// invoke the child WasmEdge VM (proven by invocation_count staying 1 -> 2,
		// not jumping to 3).
		mounted, err := MountIsomorphicChildren(rt, parentWasm, []IsomorphicChildArtifact{
			{PluginID: "test.isomorphic.echo", WASMBytes: childWasm},
		}, IsomorphicMountOptions{
			TrustedPublicKeys: []modulert.PublisherKey{parentPub, childPub},
			RequireSignature:  true,
		})
		if err != nil {
			t.Fatalf("MountIsomorphicChildren (valid): %v", err)
		}
		defer mounted.Close()

		var lastSinkA []byte
		handlers, err := mounted.MergeHandlers(HandlerMap{
			"test.host.sink-a:collect": func(_ context.Context, args *InvocationArgs) (*InvocationResult, error) {
				if len(args.Frames) > 0 {
					lastSinkA = append([]byte(nil), args.Frames[0].Bytes...)
				}
				return &InvocationResult{StatusCode: 0}, nil
			},
			"test.host.sink-b:collect": func(context.Context, *InvocationArgs) (*InvocationResult, error) {
				return &InvocationResult{StatusCode: 0}, nil
			},
		})
		if err != nil {
			t.Fatalf("MergeHandlers: %v", err)
		}

		// Invocation #1 (valid).
		enqueueFlowFrame(t, rt, 0, "request", []byte{0x09})
		if _, err := rt.Drain(context.Background(), handlers, DrainOptions{}); err != nil {
			t.Fatalf("valid drain #1: %v", err)
		}
		if want := []byte{0xa1, 0x01, 0x5a, 0x09}; !bytes.Equal(lastSinkA, want) {
			t.Fatalf("sink-a after valid #1 = %x, want %x", lastSinkA, want)
		}

		// Attempted override via trigger 1 (bound to iso-a.request AND iso-a.config).
		enqueueFlowFrame(t, rt, 1, "config", []byte{0xee})
		if _, err := rt.Drain(context.Background(), handlers, DrainOptions{}); err == nil {
			t.Fatal("Drain() allowed overriding signed CONFIG input port, want refusal")
		} else if !strings.Contains(err.Error(), "cannot override its signed CONFIG") {
			t.Fatalf("expected CONFIG override refusal, got: %v", err)
		}
		rt.ResetState()

		// Invocation #2 (valid): count must be 2 (not 3), proving child never ran.
		enqueueFlowFrame(t, rt, 0, "request", []byte{0x0a})
		if _, err := rt.Drain(context.Background(), handlers, DrainOptions{}); err != nil {
			t.Fatalf("valid drain #2: %v", err)
		}
		if want := []byte{0xa1, 0x02, 0x5a, 0x0a}; !bytes.Equal(lastSinkA, want) {
			t.Fatalf("sink-a after valid #2 = %x, want %x (child must not have been invoked on refused CONFIG override)", lastSinkA, want)
		}
	})

	t.Run("multi_trigger_http_mount_and_children_routing", func(t *testing.T) {
		httpParentPub := readTestHexKey(t, filepath.Join(multiHTTPDir, "runtime.pub.hex"))
		httpChildPub := readTestHexKey(t, filepath.Join(multiHTTPDir, "http-child.pub.hex"))
		sigPolicy := &modulert.ModuleSignaturePolicy{
			TrustedSigners: []modulert.PublisherKey{httpParentPub, httpChildPub},
		}

		mux := http.NewServeMux()
		mounted, err := RegisterFlowMounts(
			mux,
			[]config.FlowMount{{Path: "/api/v1/multi/", Flow: multiHTTPDir, Pool: 2}},
			FlowMountDeps{
				CapRegistry: modulert.NewCapabilityRegistry(),
				NodeCtx: &modulert.NodeContext{
					ModuleSignaturePolicy: sigPolicy,
				},
				MaxMemoryPages: 1024,
			},
		)
		if err != nil {
			t.Fatalf("RegisterFlowMounts(multi-http): %v", err)
		}
		defer func() {
			for _, mf := range mounted {
				mf.Close()
			}
		}()

		if len(mounted) != 1 {
			t.Fatalf("mounted flows = %d, want 1", len(mounted))
		}
		triggers := mounted[0].HTTPTriggers()
		if len(triggers) != 3 {
			t.Fatalf("HTTPTriggers count = %d, want 3: %+v", len(triggers), triggers)
		}
		if triggers[0].TriggerIndex != 0 || triggers[0].TargetPortID != "alpha_req" || triggers[0].Method != "GET" || triggers[0].Path != "/alpha" {
			t.Fatalf("trigger[0] = %+v, want idx=0 port=alpha_req GET /alpha", triggers[0])
		}
		if triggers[1].TriggerIndex != 1 || triggers[1].TargetPortID != "beta_req" || triggers[1].Method != "POST" || triggers[1].Path != "/beta/{id}" {
			t.Fatalf("trigger[1] = %+v, want idx=1 port=beta_req POST /beta/{id}", triggers[1])
		}
		if triggers[2].TriggerIndex != 2 || triggers[2].TargetPortID != "iso_req" || triggers[2].Method != "GET" || triggers[2].Path != "/iso" {
			t.Fatalf("trigger[2] = %+v, want idx=2 port=iso_req GET /iso", triggers[2])
		}

		srv := httptest.NewServer(mux)
		defer srv.Close()

		doReq := func(method, reqPath string, body []byte) (*http.Response, []byte) {
			t.Helper()
			var rdr io.Reader
			if body != nil {
				rdr = bytes.NewReader(body)
			}
			req, err := http.NewRequest(method, srv.URL+reqPath, rdr)
			if err != nil {
				t.Fatalf("NewRequest(%s %s): %v", method, reqPath, err)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("Do(%s %s): %v", method, reqPath, err)
			}
			out, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				t.Fatalf("ReadAll: %v", err)
			}
			return resp, out
		}

		// Route 0: GET /api/v1/multi/alpha -> triggerIndex=0, targetPortID=alpha_req
		resp, body := doReq(http.MethodGet, "/api/v1/multi/alpha", nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /alpha status = %d, body = %q", resp.StatusCode, body)
		}
		if got := resp.Header.Get("X-Route-Id"); got != "alpha" {
			t.Fatalf("GET /alpha X-Route-Id = %q, want alpha", got)
		}
		if got := resp.Header.Get("X-Target-Port"); got != "alpha_req" {
			t.Fatalf("GET /alpha X-Target-Port = %q, want alpha_req", got)
		}
		if want := "alpha|GET|/api/v1/multi/alpha|"; string(body) != want {
			t.Fatalf("GET /alpha body = %q, want %q", string(body), want)
		}

		// Route 1: POST /api/v1/multi/beta/42 -> triggerIndex=1, targetPortID=beta_req
		postPayload := []byte{0x01, 0x02, 'b', 'i', 'n'}
		resp, body = doReq(http.MethodPost, "/api/v1/multi/beta/42", postPayload)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST /beta/42 status = %d, body = %q", resp.StatusCode, body)
		}
		if got := resp.Header.Get("X-Route-Id"); got != "beta" {
			t.Fatalf("POST /beta/42 X-Route-Id = %q, want beta", got)
		}
		if got := resp.Header.Get("X-Target-Port"); got != "beta_req" {
			t.Fatalf("POST /beta/42 X-Target-Port = %q, want beta_req", got)
		}
		wantBeta := append([]byte("beta|POST|/api/v1/multi/beta/42|"), postPayload...)
		if !bytes.Equal(body, wantBeta) {
			t.Fatalf("POST /beta/42 body = %q, want %q", body, wantBeta)
		}

		// Route 2: GET /api/v1/multi/iso -> triggerIndex=2, targetPortID=iso_req
		// routed into the isomorphic child auto-discovered from bundle children/
		// with signed CONFIG = [0xde, 0xad]!
		resp, body = doReq(http.MethodGet, "/api/v1/multi/iso", nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /iso status = %d, body = %q", resp.StatusCode, body)
		}
		if got := resp.Header.Get("X-Route-Id"); got != "iso" {
			t.Fatalf("GET /iso X-Route-Id = %q, want iso", got)
		}
		if got := resp.Header.Get("X-Target-Port"); got != "iso_req" {
			t.Fatalf("GET /iso X-Target-Port = %q, want iso_req", got)
		}
		if want := "iso|GET|/api/v1/multi/iso|cfg=dead|"; string(body) != want {
			t.Fatalf("GET /iso body = %q, want %q", string(body), want)
		}

		// Method mismatch on a known trigger path -> 405 Method Not Allowed.
		resp, _ = doReq(http.MethodPost, "/api/v1/multi/alpha", nil)
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("POST /alpha status = %d, want 405", resp.StatusCode)
		}
		if allow := resp.Header.Get("Allow"); allow != "GET" {
			t.Fatalf("POST /alpha Allow = %q, want GET", allow)
		}

		// Unmatched path -> 404 Not Found.
		resp, _ = doReq(http.MethodGet, "/api/v1/multi/unknown", nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET /unknown status = %d, want 404", resp.StatusCode)
		}

		// Concurrent requests across all 3 routes exercise the 2-instance pool
		// and isolated per-instance isomorphic children simultaneously.
		var wg sync.WaitGroup
		errCh := make(chan error, 12)
		for i := 0; i < 4; i++ {
			idx := i
			wg.Add(3)
			go func() {
				defer wg.Done()
				r, b := doReq(http.MethodGet, "/api/v1/multi/alpha", nil)
				if r.StatusCode != http.StatusOK || string(b) != "alpha|GET|/api/v1/multi/alpha|" {
					errCh <- fmt.Errorf("concurrent alpha[%d]: status=%d body=%q", idx, r.StatusCode, b)
				}
			}()
			go func() {
				defer wg.Done()
				p := fmt.Sprintf("p-%d", idx)
				r, b := doReq(http.MethodPost, fmt.Sprintf("/api/v1/multi/beta/%d", idx), []byte(p))
				want := fmt.Sprintf("beta|POST|/api/v1/multi/beta/%d|%s", idx, p)
				if r.StatusCode != http.StatusOK || string(b) != want {
					errCh <- fmt.Errorf("concurrent beta[%d]: status=%d body=%q want=%q", idx, r.StatusCode, b, want)
				}
			}()
			go func() {
				defer wg.Done()
				r, b := doReq(http.MethodGet, "/api/v1/multi/iso", nil)
				if r.StatusCode != http.StatusOK || string(b) != "iso|GET|/api/v1/multi/iso|cfg=dead|" {
					errCh <- fmt.Errorf("concurrent iso[%d]: status=%d body=%q", idx, r.StatusCode, b)
				}
			}()
		}
		wg.Wait()
		close(errCh)
		for cerr := range errCh {
			t.Fatal(cerr)
		}

		// Verify single catch-all http-request trigger fallback + explicit
		// FlowMountDeps.IsomorphicChildren when no children/ directory exists.
		noChildrenDir := t.TempDir()
		rtBytes, err := os.ReadFile(filepath.Join(multiHTTPDir, "runtime.wasm"))
		if err != nil {
			t.Fatalf("read runtime.wasm: %v", err)
		}
		httpChildBytes, err := os.ReadFile(filepath.Join(multiHTTPDir, "children", "test.isomorphic.httpchild.wasm"))
		if err != nil {
			t.Fatalf("read httpchild.wasm: %v", err)
		}
		if err := os.WriteFile(filepath.Join(noChildrenDir, "runtime.wasm"), rtBytes, 0644); err != nil {
			t.Fatalf("write runtime.wasm: %v", err)
		}
		catchAllFlowJSON := []byte(`{
			"programId": "test.http.multitrigger",
			"triggers": [{"triggerId": "trig-alpha", "kind": "http-request"}],
			"triggerBindings": [{"triggerId": "trig-alpha", "targetNodeId": "node-alpha", "targetPortId": "alpha_req"}]
		}`)
		if err := os.WriteFile(filepath.Join(noChildrenDir, "flow.json"), catchAllFlowJSON, 0644); err != nil {
			t.Fatalf("write catch-all flow.json: %v", err)
		}
		mfExplicit, err := LoadMountedFlow(noChildrenDir, FlowMountDeps{
			CapRegistry: modulert.NewCapabilityRegistry(),
			NodeCtx: &modulert.NodeContext{
				ModuleSignaturePolicy: sigPolicy,
			},
			IsomorphicChildren: []IsomorphicChildArtifact{
				{
					PluginID:  "test.isomorphic.httpchild",
					WASMBytes: httpChildBytes,
				},
			},
		})
		if err != nil {
			t.Fatalf("LoadMountedFlow with explicit IsomorphicChildren: %v", err)
		}
		defer mfExplicit.Close()

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/any/catchall/path", nil)
		mfExplicit.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("catch-all fallback status = %d, body = %q", rec.Code, rec.Body.String())
		}
		if want := "alpha|GET|/any/catchall/path|"; rec.Body.String() != want {
			t.Fatalf("catch-all fallback body = %q, want %q", rec.Body.String(), want)
		}
	})
}
