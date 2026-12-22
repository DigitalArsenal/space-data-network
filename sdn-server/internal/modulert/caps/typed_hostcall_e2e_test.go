package caps

// Typed contracts 1.0, end to end: a C++ module built by the space-data-module-sdk compiler
// (testdata/typed-hostcall-guest, see its README) runs under the node's WasmEdge runtime and calls the node through
// typedHostcall.hpp - SDS $PIV hostcalls carrying HostOps aligned records and raw / list frames, no JSON. The
// capabilities are the node's own: a real FlatSQL store, the crypto handler, the p2p handler over a stubbed network
// view, the operator capability policy.

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	piv "github.com/DigitalArsenal/spacedatastandards.org/lib/go/PIV"
	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/spacedatanetwork/sdn-server/internal/modulert"
	"github.com/spacedatanetwork/sdn-server/internal/modulert/hostops"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
	ingq "github.com/spacedatanetwork/sdn-server/internal/typedfb/ingestrequest"
)

// typedP2POptions is the stubbed network view the p2p ops read: this node, the provider (connected, with an $EPM) and
// an unconnected peer; the provider's signed dataset publications, whose FILE_IDs are 72 bytes (the 0.9.0 bound was
// 16); the newest OMM batch pinned and materialized.
func typedP2POptions(t *testing.T) (P2PCapOptions, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	batch := "batch-" + strings.Repeat("7", 33)
	fileID := "sdn-OMM-full:OMM.fbs:" + batch + ":part-000001"
	if len(fileID) != 72 {
		t.Fatalf("FILE_ID is %d bytes, want 72", len(fileID))
	}
	newest := buildSignedTestPNM(t, priv, fileID, "bafy-omm-newest", "2026-07-06T06:00:00Z")
	older := buildSignedTestPNM(t, priv, "sdn-OMM-full:OMM.fbs:batch-old:part-000001", "bafy-omm-old", "2026-07-06T03:00:00Z")
	cat := buildSignedTestPNM(t, priv, "sdn-CAT-full:CAT.fbs:batch-cat-"+strings.Repeat("c", 45)+":part-000001", "bafy-cat", "2026-07-06T05:00:00Z")
	pnms := []P2PPNMRecord{{PeerID: testProviderID, Data: newest}, {PeerID: testProviderID, Data: cat}, {PeerID: testProviderID, Data: older}}
	providerEPM, selfEPM := buildTestEPM(t, "provider"), buildTestEPM(t, "self-node")
	batchStream := latestStreamFixtureBytes()
	return P2PCapOptions{
		SelfID:           testSelfID,
		SelfAgentVersion: "spacedatanetwork/test",
		SelfAddrs:        func() []string { return []string{"/ip4/10.0.0.1/tcp/4001", "/ip6/::1/tcp/4001"} },
		SelfEPM:          func() []byte { return selfEPM },
		Peers: func() []P2PPeerInfo {
			return []P2PPeerInfo{
				{ID: testProviderID, Addrs: []string{"/ip4/167.172.219.213/tcp/4001"}, Connected: true, AgentVersion: "spacedatanetwork/1.0.4"},
				{ID: "16Uiu2HAmZZunconnected", Connected: false},
			}
		},
		PeerEPM: func(peerID string) []byte {
			if peerID == testProviderID {
				return providerEPM
			}
			return nil
		},
		RecentPNMs: func(int) []P2PPNMRecord { return pnms },
		PublisherKeys: func(peerID string) []P2PPublisherKey {
			if peerID == testProviderID {
				return []P2PPublisherKey{{PublicKey: publisherKeyBytes(t, pub), Source: "epm-directory"}}
			}
			return nil
		},
		SchemaForStandard: func(standard string) string {
			if standard == "OMM" {
				return "OMM.fbs"
			}
			return ""
		},
		PinnedDataset: func(peerID, schemaName string) bool { return peerID == testProviderID && schemaName == "OMM.fbs" },
		LatestDatasetBatch: func(schemaName, batchID string, includeBytes bool) (*P2PDatasetBatch, bool) {
			if schemaName != "OMM.fbs" || batchID != batch {
				return nil, false
			}
			b := &P2PDatasetBatch{ProviderID: "space-data-network-02", SourceName: "provider-gp", BatchID: batchID, RecordCount: 2, Parts: 1,
				PublishedAt: "2026-07-06T06:00:00Z", FNV1a64: 0xdeadbeefcafef00d}
			if includeBytes {
				b.Bytes = batchStream
			}
			return b, true
		},
	}, fileID
}

type typedGuest struct {
	t   *testing.T
	mod interface {
		Execute(string, ...interface{}) ([]interface{}, error)
		ReadMemory(uint32, uint32) ([]byte, error)
		Allocate([]byte) (uint32, error)
	}
}

// run calls one t_* export and reads its report line.
func (g typedGuest) run(name string, args ...interface{}) string {
	g.t.Helper()
	if _, err := g.mod.Execute(name, args...); err != nil {
		g.t.Fatalf("%s: %v", name, err)
	}
	ptr, _ := g.mod.Execute("guest_out_ptr")
	n, _ := g.mod.Execute("guest_out_len")
	out, err := g.mod.ReadMemory(uint32(ptr[0].(int32)), uint32(n[0].(int32)))
	if err != nil {
		g.t.Fatalf("%s: read report: %v", name, err)
	}
	return string(out)
}

func TestTypedHostcallsFromAnSDKModule(t *testing.T) {
	dir := t.TempDir()
	validator, err := sds.NewValidator(nil)
	if err != nil {
		t.Fatalf("NewValidator: %v", err)
	}
	store, err := storage.NewFlatSQLStore(filepath.Join(dir, "store"), validator)
	if err != nil {
		t.Fatalf("NewFlatSQLStore: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	rawRoot := filepath.Join(dir, "raw")

	registry := modulert.NewCapabilityRegistry()
	storageFactory := NewStorageCapFactoryWithOptions(store, StorageCapOptions{FallbackProducer: "typed-test", MinFreeDiskBytes: 1, RawRoot: rawRoot})
	storageCapabilities := []string{"storage_query", "storage_write", "storage_adapter", "storage_ingest"}
	for _, c := range storageCapabilities {
		registry.RegisterBridgeAware(c, storageFactory)
	}
	for _, c := range []string{"crypto_hash", "crypto_sign", "crypto_verify", "crypto_encrypt", "crypto_decrypt", "crypto_key_agreement", "crypto_kdf"} {
		registry.Register(c, NewCryptoCapFactory())
	}
	p2pOptions, fileID := typedP2POptions(t)
	registry.RegisterBridgeAware("p2p_read", NewP2PCapFactory(p2pOptions))
	policy, err := modulert.NewCapabilityPolicyStore(filepath.Join(dir, "capability-policy.json"))
	if err != nil {
		t.Fatalf("policy: %v", err)
	}
	registry.Register("http", NewHTTPCapFactory())
	nodeCtx := &modulert.NodeContext{
		PeerID:           "12D3KooWTypedHostcallTest",
		CapabilityPolicy: policy,
		Config: map[string]interface{}{
			"nwp":        map[string]interface{}{"max_lead": float64(72), "model": "gfs"},
			"targets":    []interface{}{map[string]interface{}{"provider_id": "noaa-ncep"}, map[string]interface{}{"provider_id": "dwd"}},
			"widths":     []interface{}{float64(1), 2.5},
			"names":      []string{"a", "b"},
			"dotted.key": true,
			"unset":      nil,
		},
	}
	load := func(file string, approve ...string) typedGuest {
		t.Helper()
		wasm, err := os.ReadFile(filepath.Join("testdata", "typed-hostcall-guest", file))
		if err != nil {
			t.Fatalf("read guest: %v", err)
		}
		for _, c := range approve {
			if _, err := policy.Approve(modulert.CapabilityApproval{ModuleHash: modulert.ContentHashHex(wasm), Capability: c}); err != nil {
				t.Fatalf("approve %s: %v", c, err)
			}
		}
		module, err := modulert.NewModule(wasm, registry, nodeCtx)
		if err != nil {
			t.Fatalf("NewModule(%s): %v", file, err)
		}
		t.Cleanup(func() { module.Close() })
		return typedGuest{t: t, mod: module.Mod()}
	}
	guest := load("guest.wasm", "storage_ingest", "storage_write", "storage_query", "http")
	run := guest.run

	clock := strings.Fields(run("t_clock"))
	ms, _ := strconv.ParseInt(clock[1], 10, 64)
	if clock[0] != "1" || time.Since(time.UnixMilli(ms)).Abs() > time.Minute {
		t.Fatalf("clock.now: %v", clock)
	}
	if got := run("t_random"); got != "1 16 0 too-large" {
		t.Fatalf("random.bytes: %q (16 bytes, and 9000 refused too-large)", got)
	}
	// plugin.getConfig: one ModuleConfig (MCFG) on raw "config" - nested tables, lists, a key with a dot; nil left out
	if got := run("t_config"); got != "1 5 72 noaa-ncep 2 2.5 b 1 2 gfs" {
		t.Fatalf("plugin.getConfig: %q", got)
	}
	// a 1,000,000-number config (a terrain module's index): one 8 MB ModuleConfig; the module's heap grows by about
	// that, not by an aligned record (~536 bytes) per value
	{
		const n = 1_000_000
		index := make([]interface{}, n)
		for i := range index {
			index[i] = float64(i)
		}
		wasm, err := os.ReadFile(filepath.Join("testdata", "typed-hostcall-guest", "guest.wasm"))
		if err != nil {
			t.Fatalf("read guest: %v", err)
		}
		big, err := modulert.NewModule(wasm, registry, &modulert.NodeContext{PeerID: nodeCtx.PeerID, CapabilityPolicy: policy, Config: map[string]interface{}{"name": "terrain", "index": index}})
		if err != nil {
			t.Fatalf("NewModule(big config): %v", err)
		}
		t.Cleanup(func() { big.Close() })
		fields := strings.Fields(typedGuest{t: t, mod: big.Mod()}.run("t_big_config"))
		if len(fields) != 5 || fields[0] != "1" || fields[1] != strconv.Itoa(n) || fields[2] != strconv.Itoa(n*(n-1)/2) {
			t.Fatalf("plugin.getConfig (1,000,000 numbers): %v", fields)
		}
		payload, _ := strconv.Atoi(fields[3])
		growth, _ := strconv.Atoi(fields[4])
		if payload < n*8 || payload > n*8+4096 || growth < payload || growth > payload+payload/4+(1<<20) {
			t.Fatalf("plugin.getConfig (1,000,000 numbers): a %d-byte ModuleConfig grew the heap %d bytes", payload, growth)
		}
		t.Logf("plugin.getConfig: a %d-byte ModuleConfig grew the module's heap %d bytes", payload, growth)
	}
	if got := run("t_ops"); got != "1 1 1" {
		t.Fatalf("host.listOperations lists storage.expire and storage.query: %q", got)
	}

	// The first instance keeps its shared service. Run the same SDK guest
	// with distinct adapters on the same store and observe actual calls.
	var routes []string
	for _, capability := range storageCapabilities {
		registry.RegisterBridgeAware(capability, func(m *modulert.Module, bridge *modulert.HostBridge) modulert.CapHandler {
			service := storageFactory(m, bridge)
			return func(op string, payload []byte) ([]byte, error) {
				routes = append(routes, capability+"/"+op)
				response, err := service(op, payload)
				if op == "storage.ingest_with_source" && (!modulert.IsTypedHostcall(payload) || !modulert.IsTypedHostcall(response)) {
					return nil, fmt.Errorf("storage service expected typed ingest frames")
				}
				return response, err
			}
		})
	}
	split := load("guest.wasm")
	if got := run("t_duplicate_provenance"); !strings.HasPrefix(got, "0 invalid-params storage.ingest_with_source: expected at most one provenance record") {
		t.Fatalf("duplicate provenance: %q", got)
	}

	// Ingest through the split service. The original guest reads the same
	// rows through its shared service before the split writer expires them.
	records := [][]byte{buildIngestTestOMM(t, 25544, 1791900000), buildIngestTestOMM(t, 43013, 1791900060)}
	stream := sizePrefixedStream(records)
	ptr, err := split.mod.Allocate(stream)
	if err != nil {
		t.Fatalf("allocate: %v", err)
	}
	ingest := split.run("t_ingest", int32(ptr), int32(len(stream)))
	if !strings.HasPrefix(ingest, "1 2 OMM.fbs ") || !strings.HasSuffix(ingest, "|") {
		t.Fatalf("storage.ingest_with_source: %q", ingest)
	}
	// The emitted sidecar is an SDK INGQ. Check every submitted field and the
	// independent original archive after the host has closed both files.
	provenanceFile := strings.TrimSuffix(strings.Fields(ingest)[3], "|")
	provenanceDir := filepath.Join(rawRoot, "provenance", "typed-src")
	if filepath.Dir(provenanceFile) != provenanceDir || filepath.Ext(provenanceFile) != ".ingq" {
		t.Fatalf("unexpected provenance path %q", provenanceFile)
	}
	files, err := os.ReadDir(provenanceDir)
	if err != nil || len(files) != 1 || files[0].Name() != filepath.Base(provenanceFile) {
		t.Fatalf("expected one typed receipt, got %v (%v)", files, err)
	}
	body, err := os.ReadFile(provenanceFile)
	if err != nil || !ingq.IngestRequestBufferHasIdentifier(body) {
		t.Fatalf("read INGQ %q: %v", provenanceFile, err)
	}
	receipt := ingq.GetRootAsIngestRequest(body, 0)
	tags := receipt.Tags(nil)
	if string(receipt.Schema()) != "OMM.fbs" || receipt.Reconcile().String() != "None" || tags == nil ||
		string(tags.ProviderId()) != "typed-test" || string(tags.SourceName()) != "typed-src" ||
		string(tags.BatchId()) != "typed-batch-1" || string(tags.License()) != "LicenseRef-"+strings.Repeat("L", 117) {
		t.Fatalf("receipt lost the original source tags or reconciliation mode")
	}
	archive := receipt.Archive(nil)
	if archive == nil || string(archive.Source()) != "typed-provider" || string(archive.Name()) != "raw.bin" {
		t.Fatal("receipt lost the archive target")
	}
	paths, err := filepath.Glob(filepath.Join(rawRoot, "typed-provider", "*", "raw.bin"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("expected one raw document, got %v (%v)", paths, err)
	}
	raw, err := os.ReadFile(paths[0])
	if err != nil || !bytes.Equal(raw, []byte{0, 255, 1, 0, 2}) {
		t.Fatalf("raw archive changed (%v)", err)
	}
	proof := receipt.Provenance(nil)
	if proof == nil || string(proof.SourceUrl()) != "https://example.test/omm.csv" || proof.HttpStatus() != 200 ||
		string(proof.Etag()) != strings.Repeat("e", 200) || string(proof.Parser()) != strings.Repeat("p", 100) ||
		proof.NormalizedCount() != 2 || proof.RetrievedMs() != 9007199254740993 || !proof.FromCache() ||
		proof.LastModified() != nil || proof.ContentType() == nil || len(proof.ContentType()) != 0 {
		t.Fatal("receipt lost provenance fields or string presence")
	}
	wantAttrs := [][2]string{{"method", "SGP4 mean elements"}, {"units", "rev/day"}, {"date_range", "2026-10-13/2026-10-14"}, {"method", "repeat"}}
	if proof.AttributesLength() != len(wantAttrs) {
		t.Fatalf("attributes = %d, want %d", proof.AttributesLength(), len(wantAttrs))
	}
	for i, want := range wantAttrs {
		var attr ingq.Header
		if !proof.Attributes(&attr, i) || string(attr.Name()) != want[0] || string(attr.Value()) != want[1] {
			t.Fatalf("attribute %d, want %q", i, want)
		}
	}
	if license := storedLicense(t, store); len(license.License) != 128 || len(license.HTTPETag) != 200 || len(license.ParserVersion) != 100 {
		t.Fatalf("stored batch metadata: license=%dB etag=%dB parserVersion=%dB (want 128/200/100)",
			len(license.License), len(license.HTTPETag), len(license.ParserVersion))
	}

	// SQL values in FlatSQL's tagged encoding: a null, bytes, a 300-byte string and an i64 beyond 2^53 reach the real
	// store whole (the WHERE clause holds only then); a malformed run is refused invalid-params
	if got := run("t_sql"); !strings.HasPrefix(got, "1 1 ") || !strings.HasSuffix(got, " 0 invalid-params|") {
		t.Fatalf("storage.flatsql_query_stream with raw params: %q", got)
	}
	// rows answer: list "columns", raw "cells" row-major (integer -> i64, other number -> f64, string, null)
	if got := split.run("t_rows"); got != "1 1 2 5 NORAD_CAT_ID,OBJECT_NAME,empty,half,word|"+
		"i25544 sING-SAT-25544 null f0.5 styped i43013 sING-SAT-43013 null f0.5 styped|" {
		t.Fatalf("storage.query_sandboxed rows: %q", got)
	}
	if got := split.run("t_expire"); !strings.HasPrefix(got, "1 2 0") {
		t.Fatalf("storage.expire (MAX_DELETES 1000000): %q", got)
	}
	if left, err := store.QueryByIndexedFields("OMM.fbs", "", nil, "", 10); err != nil || len(left) != 0 {
		t.Fatalf("records left after expire: %d (%v)", len(left), err)
	}
	// a module that did not declare storage_query is refused, typed
	noQuery := load("guest-no-query.wasm", "storage_ingest", "storage_write", "http")
	if got := noQuery.run("t_ops"); got != "1 1 0" {
		t.Fatalf("host.listOperations without storage_query: %q", got)
	}
	if got := noQuery.run("t_denied"); got != "0 not-authorized" {
		t.Fatalf("storage.query without storage_query: %q", got)
	}
	wantRoutes := []string{"storage_ingest/storage.ingest_with_source", "storage_query/storage.query_sandboxed", "storage_write/storage.expire"}
	if !slices.Equal(routes, wantRoutes) {
		t.Fatalf("storage service calls %v, want %v", routes, wantRoutes)
	}

	// Flow-bundle provisioning (mod == nil) uses the exact same per-capability
	// binding: distinct factories for storage_query, storage_write, and
	// storage_ingest route independently, and an ungranted tier is refused.
	{
		flowStore, err := storage.NewFlatSQLStore(filepath.Join(dir, "flow-store"), validator)
		if err != nil {
			t.Fatalf("NewFlatSQLStore(flow): %v", err)
		}
		t.Cleanup(func() { flowStore.Close() })
		flowFactory := NewStorageCapFactoryWithOptions(flowStore, StorageCapOptions{FallbackProducer: "flow-split", MinFreeDiskBytes: 1, RawRoot: filepath.Join(dir, "flow-raw")})

		var flowRoutes []string
		flowReg := modulert.NewCapabilityRegistry()
		for _, capName := range []string{"storage_query", "storage_write", "storage_ingest"} {
			c := capName
			flowReg.RegisterBridgeAware(c, func(m *modulert.Module, b *modulert.HostBridge) modulert.CapHandler {
				svc := flowFactory(m, b)
				return func(op string, payload []byte) ([]byte, error) {
					flowRoutes = append(flowRoutes, c+"/"+op)
					return svc(op, payload)
				}
			})
		}
		flowHash := strings.Repeat("a", 64)
		for _, c := range []string{"storage_query", "storage_write", "storage_ingest"} {
			if _, err := policy.Approve(modulert.CapabilityApproval{ModuleHash: flowHash, Capability: c}); err != nil {
				t.Fatalf("approve flow %s: %v", c, err)
			}
		}
		flowBridge := modulert.NewHostBridge(nodeCtx, nil)
		if err := modulert.ProvisionBridge(flowBridge, flowReg, []string{"storage_query", "storage_write", "storage_ingest"}, nil, modulert.ProvisionIdentity{
			PluginID: "flow-split-test", ContentHash: flowHash, Policy: policy,
		}); err != nil {
			t.Fatalf("ProvisionBridge(all): %v", err)
		}
		flowBridge.Dispatch("storage.query", []byte(`{"schema":"OMM.fbs"}`))
		flowBridge.Dispatch("storage.write", []byte(`{"schema":"OMM.fbs","data":"`+base64.StdEncoding.EncodeToString(records[0])+`"}`))
		flowIngestParams, err := hostops.Write("StorageIngestParams", map[string]any{
			"SCHEMA": "OMM.fbs", "PROVIDER_ID": "flow-p", "SOURCE_NAME": "flow-s", "BATCH_ID": "flow-b1",
		})
		if err != nil {
			t.Fatalf("hostops.Write flow ingest params: %v", err)
		}
		flowIngestResp := flowBridge.DispatchTyped(buildTestPIVRequest("storage.ingest_with_source", []testPIVInput{
			{port: "params", root: "StorageIngestParams", aligned: true, bytes: flowIngestParams},
			{port: "records", bytes: stream},
		}))
		if resp := piv.GetRootAsPIV(flowIngestResp, 0).Response(nil); resp == nil || resp.StatusCode() != 0 {
			t.Fatalf("flow split ingest failed: status=%v code=%q msg=%q", resp.Status(), resp.ErrorCode(), resp.ErrorMessage())
		}
		wantFlowRoutes := []string{"storage_query/storage.query", "storage_write/storage.write", "storage_ingest/storage.ingest_with_source"}
		if !slices.Equal(flowRoutes, wantFlowRoutes) {
			t.Fatalf("flow storage routes %v, want %v", flowRoutes, wantFlowRoutes)
		}
		// Flow bridge granted only storage_write must refuse storage.query and storage.ingest_with_source.
		writeOnlyHash := strings.Repeat("b", 64)
		if _, err := policy.Approve(modulert.CapabilityApproval{ModuleHash: writeOnlyHash, Capability: "storage_write"}); err != nil {
			t.Fatalf("approve write-only: %v", err)
		}
		writeOnlyBridge := modulert.NewHostBridge(nodeCtx, nil)
		if err := modulert.ProvisionBridge(writeOnlyBridge, flowReg, []string{"storage_write"}, nil, modulert.ProvisionIdentity{
			PluginID: "flow-write-only", ContentHash: writeOnlyHash, Policy: policy,
		}); err != nil {
			t.Fatalf("ProvisionBridge(write-only): %v", err)
		}
		deniedQuery := writeOnlyBridge.DispatchTyped(buildTestPIVRequest("storage.query", nil))
		if resp := piv.GetRootAsPIV(deniedQuery, 0).Response(nil); resp == nil || string(resp.ErrorCode()) != "not-authorized" {
			t.Fatalf("write-only flow storage.query must fail not-authorized, got %q %q", resp.ErrorCode(), resp.ErrorMessage())
		}
		deniedIngest := writeOnlyBridge.DispatchTyped(buildTestPIVRequest("storage.ingest_with_source", []testPIVInput{
			{port: "params", root: "StorageIngestParams", aligned: true, bytes: flowIngestParams},
			{port: "records", bytes: stream},
		}))
		if resp := piv.GetRootAsPIV(deniedIngest, 0).Response(nil); resp == nil || string(resp.ErrorCode()) != "not-authorized" {
			t.Fatalf("write-only flow storage.ingest_with_source must fail not-authorized, got %q %q", resp.ErrorCode(), resp.ErrorMessage())
		}
	}

	// A second reader can return its row objects in any field order.
	// Observe the names, types, dimensions and cells through the same guest.
	var page []byte
	registry.Register("storage_query", func(*modulert.Module) modulert.CapHandler {
		return func(op string, _ []byte) ([]byte, error) {
			if op != "storage.query_sandboxed" {
				return errCapJSON("unexpected read operation"), nil
			}
			return page, nil
		}
	})
	reader := load("guest.wasm")
	readPage := func(doc string, rows, columns any) string {
		result := map[string]any{"kind": "rows", "json": map[string]int{"$bin": 0}}
		if rows != nil {
			result["rows"] = rows
		}
		if columns != nil {
			result["columns"] = columns
		}
		page = modulert.PreEncodedEnvelope(map[string]any{"ok": true, "result": result}, [][]byte{[]byte(doc)})
		return reader.run("t_rows")
	}
	doc := `[{"2":9223372036854775807,"1":1.0,"z":null},{"z":9007199254740993,"1":2e0,"2":-9223372036854775808}]`
	if got := readPage(doc, 2, 3); got != "1 1 2 3 2,1,z|i9223372036854775807 f1 null i-9223372036854775808 f2 i9007199254740993|" {
		t.Fatalf("storage.query_sandboxed reordered projections: %q", got)
	}
	if got := readPage("[]", 0, 5); got != "1 1 0 0 ||" {
		t.Fatalf("storage.query_sandboxed empty projection: %q", got)
	}
	if got := readPage(`[{"\ud83c\udf0d":"\\ud800"}]`, nil, nil); got != `1 1 1 1 🌍|s\ud800|` {
		t.Fatalf("storage.query_sandboxed escaped Unicode: %q", got)
	}
	for _, invalid := range []struct {
		doc           string
		rows, columns any
	}{
		{`[{"a":1,"b":2},{"a":3}]`, nil, nil},
		{`[{"a":1},{"b":2}]`, nil, nil},
		{`[{"a":1,"a":2}]`, nil, nil},
		{`[{"":1}]`, nil, nil},
		{`[{"\ud800":1}]`, nil, nil},
		{`[{"a":"\udc00"}]`, nil, nil},
		{`[{"a":"` + "\xff" + `"}]`, nil, nil},
		{`[{"` + strings.Repeat("é", 128) + `":1}]`, nil, nil},
		{`[{}]`, nil, nil},
		{`[{"a":9223372036854775808}]`, nil, nil},
		{`[{"a":1e400}]`, nil, nil},
		{`[{"a":1}`, nil, nil},
		{`[] []`, nil, nil},
		{doc, 1, 3}, {doc, 2, 4}, {doc, "2", 3}, {"[]", 0, 1 << 32},
	} {
		if got := readPage(invalid.doc, invalid.rows, invalid.columns); !strings.HasPrefix(got, "0 -1 0 0 ||storage.query_sandboxed: ") {
			t.Fatalf("expected a complete refusal for %+v, got %q", invalid, got)
		}
	}

	// crypto: sha256, ed25519 sign / verify, AES-GCM round trip and a refused short nonce
	if got := run("t_sha"); got != "1 ba7816bf 32" {
		t.Fatalf("crypto.hash: %q", got)
	}
	if got := run("t_sign"); got != "1 32 32 64 1 0" {
		t.Fatalf("crypto.generate_key/sign/verify: %q", got)
	}
	if got := run("t_gcm"); got != "1 21 1 hello 0 invalid-params" {
		t.Fatalf("crypto.encrypt/decrypt: %q", got)
	}

	// http: a range request (raw "headers" block), binary body (raw "body"), response headers back as a block
	var gotRange string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRange = r.Header.Get("Range")
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Range", "bytes 0-3/4")
		w.WriteHeader(http.StatusPartialContent)
		w.Write([]byte{0x47, 0x52, 0x49, 0xb2}) //nolint:errcheck
	}))
	defer server.Close()
	port, _ := strconv.Atoi(server.URL[strings.LastIndex(server.URL, ":")+1:])
	if got := run("t_http", int32(port)); got != "1 206 475249b2|1|" || gotRange != "bytes=0-63" {
		t.Fatalf("http.request: %q (range %q)", got, gotRange)
	}

	// p2p: the lists the generic path dropped (peer_addresses, peer_standards), the handler's keys mapped
	// (publish_timestamp -> PUBLISH_MS, signature -> SIGNATURE_HEX, publisher_key -> PUBLISHER_KEY_HEX), the frames on
	// raw "records" and a 72-byte FILE_ID
	selfShort, providerShort := testSelfID[:8], testProviderID[:8]
	epms := len(buildTestEPM(t, "self-node")) + len(buildTestEPM(t, "provider"))
	if got, want := run("t_peers"), "1 "+testSelfID+" "+strconv.Itoa(epms)+"|"+
		testSelfID+":110:spacedatanetwork/test "+testProviderID+":101:spacedatanetwork/1.0.4 16Uiu2HAmZZunconnected:00-1:|"+
		"a:"+selfShort+"=/ip4/10.0.0.1/tcp/4001 a:"+selfShort+"=/ip6/::1/tcp/4001 a:"+providerShort+"=/ip4/167.172.219.213/tcp/4001 "+
		"s:"+providerShort+"=CAT s:"+providerShort+"=OMM|"; got != want {
		t.Fatalf("p2p.peers_snapshot:\n got  %q\n want %q", got, want)
	}
	newestMs := time.Date(2026, 7, 6, 6, 0, 0, 0, time.UTC).UnixMilli()
	catMs := time.Date(2026, 7, 6, 5, 0, 0, 0, time.UTC).UnixMilli()
	pnms := run("t_pnms")
	parts := strings.Split(pnms, "|")
	if len(parts) != 5 || parts[1] != "CAT:88:bafy-cat:"+strconv.FormatInt(catMs, 10)+":0 OMM:72:bafy-omm-newest:"+strconv.FormatInt(newestMs, 10)+":1" ||
		!strings.HasPrefix(parts[0], "1 2 ") || !strings.HasPrefix(parts[2], "1 1 0 1 ") ||
		parts[3] != providerShort+":72:"+strconv.FormatInt(newestMs, 10)+":Ed25519:128:1:signature:72:epm-directory:dataset.fsql" || parts[4] != "" {
		t.Fatalf("p2p.standards_snapshot / pnm_history: %q", pnms)
	}
	batchStream := latestStreamFixtureBytes()
	if got, want := run("t_latest"), "1 1101 OMM OMM.fbs 72 "+strconv.FormatInt(newestMs, 10)+" signature space-data-network-02 provider-gp 2 "+
		strconv.Itoa(len(batchStream))+" 1 "+strconv.FormatInt(newestMs, 10)+" deadbeefcafef00d "+strconv.Itoa(len(batchStream))+"|1 0 "+
		strconv.Itoa(len(batchStream))+" 2 deadbeefcafef00d"; got != want {
		t.Fatalf("p2p.latest_dataset (inline, then DELIVER Ref):\n got  %q\n want %q (FILE_ID %s)", got, want, fileID)
	}

	// #189: oversized storage.ingest_with_source metadata (CITATION > 255, or an aligned
	// StorageIngestParams / Provenance string whose length byte exceeds its bound) must be
	// refused loudly with the offending field named, never silently truncated or dropped.
	bridge := modulert.NewHostBridge(nodeCtx, []string{"storage_ingest"})
	bridge.RegisterCapHandler("storage", storageFactory(nil, bridge))
	oversizedCitation, _ := json.Marshal(map[string]any{
		"schema":      "OMM.fbs",
		"provider_id": "typed-test",
		"source_name": "oversized-citation",
		"batch_id":    "batch-oversized-citation",
		"citation":    strings.Repeat("c", hostops.StorageIngestParamsCITATIONMaxLength+5),
		"records":     base64.StdEncoding.EncodeToString(stream),
	})
	resp := bridge.Dispatch("storage.ingest_with_source", oversizedCitation)
	var envelope struct {
		OK    bool `json:"ok"`
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(resp, &envelope); err != nil {
		t.Fatalf("decode oversized citation refusal: %v (%s)", err, resp)
	}
	if envelope.OK || !strings.Contains(envelope.Error.Message, "CITATION") || !strings.Contains(envelope.Error.Message, "255") {
		t.Fatalf("oversized CITATION must refuse loudly naming CITATION and 255, got: %s", resp)
	}
	if rows, err := store.QueryByIndexedFields("OMM.fbs", "", nil, "", 10); err != nil || len(rows) != 0 {
		t.Fatalf("oversized CITATION batch must store 0 records, got %d (%v)", len(rows), err)
	}

	// Typed $PIV StorageIngestParams with SCHEMA length byte exceeding its 64-byte bound.
	paramsBuf, err := hostops.Write("StorageIngestParams", map[string]any{
		"SCHEMA":      "OMM.fbs",
		"PROVIDER_ID": "typed-test",
		"SOURCE_NAME": "oversized-schema",
		"BATCH_ID":    "batch-oversized-schema",
	})
	if err != nil {
		t.Fatalf("hostops.Write StorageIngestParams: %v", err)
	}
	paramsBuf[hostops.StorageIngestParamsSCHEMAOffset] = hostops.StorageIngestParamsSCHEMAMaxLength + 10
	pivRespBytes := bridge.DispatchTyped(buildTestPIVRequest("storage.ingest_with_source", []testPIVInput{
		{port: "params", root: "StorageIngestParams", aligned: true, bytes: paramsBuf},
		{port: "records", bytes: stream},
	}))
	pivResp := piv.GetRootAsPIV(pivRespBytes, 0).Response(nil)
	if pivResp == nil || pivResp.Status() != piv.EnumValuespivStatus["FAILED"] ||
		string(pivResp.ErrorCode()) != "too-large" || !strings.Contains(string(pivResp.ErrorMessage()), "StorageIngestParams.SCHEMA") {
		t.Fatalf("oversized StorageIngestParams.SCHEMA must fail too-large naming field, got status=%v code=%q msg=%q",
			pivResp.Status(), pivResp.ErrorCode(), pivResp.ErrorMessage())
	}

	// Typed $PIV Provenance list with PARSER_VERSION length byte exceeding its 64-byte bound.
	validParams, err := hostops.Write("StorageIngestParams", map[string]any{
		"SCHEMA":      "OMM.fbs",
		"PROVIDER_ID": "typed-test",
		"SOURCE_NAME": "oversized-prov",
		"BATCH_ID":    "batch-oversized-prov",
	})
	if err != nil {
		t.Fatalf("hostops.Write valid StorageIngestParams: %v", err)
	}
	provBuf, err := hostops.WriteList("Provenance", []map[string]any{{"PARSER_VERSION": "1.0.0"}})
	if err != nil {
		t.Fatalf("hostops.WriteList Provenance: %v", err)
	}
	provBuf[hostops.ProvenancePARSER_VERSIONOffset] = hostops.ProvenancePARSER_VERSIONMaxLength + 10
	provRespBytes := bridge.DispatchTyped(buildTestPIVRequest("storage.ingest_with_source", []testPIVInput{
		{port: "params", root: "StorageIngestParams", aligned: true, bytes: validParams},
		{port: "provenance", root: "Provenance", aligned: true, bytes: provBuf},
		{port: "records", bytes: stream},
	}))
	provResp := piv.GetRootAsPIV(provRespBytes, 0).Response(nil)
	if provResp == nil || provResp.Status() != piv.EnumValuespivStatus["FAILED"] ||
		string(provResp.ErrorCode()) != "too-large" || !strings.Contains(string(provResp.ErrorMessage()), "Provenance[0].PARSER_VERSION") {
		t.Fatalf("oversized Provenance.PARSER_VERSION must fail too-large naming field, got status=%v code=%q msg=%q",
			provResp.Status(), provResp.ErrorCode(), provResp.ErrorMessage())
	}
}

type testPIVInput struct {
	port, root string
	aligned    bool
	bytes      []byte
}

func buildTestPIVRequest(method string, inputs []testPIVInput) []byte {
	var arena []byte
	type laid struct {
		in     testPIVInput
		offset uint32
	}
	placed := make([]laid, 0, len(inputs))
	for _, in := range inputs {
		for len(arena)%8 != 0 {
			arena = append(arena, 0)
		}
		placed = append(placed, laid{in: in, offset: uint32(len(arena))})
		arena = append(arena, in.bytes...)
	}
	b := flatbuffers.NewBuilder(256 + len(arena))
	methodOff := b.CreateString(method)
	arenaOff := b.CreateByteVector(arena)
	tabs := make([]flatbuffers.UOffsetT, 0, len(placed))
	for _, p := range placed {
		portOff := b.CreateString(p.in.port)
		var typeRefOff flatbuffers.UOffsetT
		if p.in.aligned {
			schemaOff := b.CreateString("HostOps.fbs")
			rootOff := b.CreateString(p.in.root)
			piv.FlatBufferTypeRefStart(b)
			piv.FlatBufferTypeRefAddSchemaName(b, schemaOff)
			piv.FlatBufferTypeRefAddRootType(b, rootOff)
			typeRefOff = piv.FlatBufferTypeRefEnd(b)
		}
		piv.TABStart(b)
		piv.TABAddPortId(b, portOff)
		piv.TABAddOffset(b, p.offset)
		piv.TABAddSize(b, uint32(len(p.in.bytes)))
		if p.in.aligned {
			piv.TABAddWireFormat(b, piv.EnumValuespayloadWireFormat["ALIGNED_BINARY"])
			piv.TABAddTypeRef(b, typeRefOff)
		}
		tabs = append(tabs, piv.TABEnd(b))
	}
	piv.PIVRequestStartInputsVector(b, len(tabs))
	for i := len(tabs) - 1; i >= 0; i-- {
		b.PrependUOffsetT(tabs[i])
	}
	inputsOff := b.EndVector(len(tabs))
	piv.PIVRequestStart(b)
	piv.PIVRequestAddMethodId(b, methodOff)
	piv.PIVRequestAddInputs(b, inputsOff)
	piv.PIVRequestAddPayloadArena(b, arenaOff)
	reqOff := piv.PIVRequestEnd(b)
	piv.PIVStart(b)
	piv.PIVAddRequest(b, reqOff)
	piv.FinishPIVBuffer(b, piv.PIVEnd(b))
	return b.FinishedBytes()
}

// storedLicense reads the licence and provenance metadata recorded for the batch t_ingest stored.
func storedLicense(t *testing.T, store *storage.FlatSQLStore) storage.SourceBatchLicense {
	t.Helper()
	license, ok, err := store.SourceBatchLicenseFor("OMM.fbs", "typed-test", "typed-src", "typed-batch-1")
	if err != nil || !ok {
		t.Fatalf("batch licence: %v (found %v)", err, ok)
	}
	return license
}
