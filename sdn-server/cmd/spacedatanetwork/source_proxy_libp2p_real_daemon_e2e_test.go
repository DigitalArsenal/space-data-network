package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	OMM "github.com/DigitalArsenal/spacedatastandards.org/lib/go/OMM"
	QRP "github.com/DigitalArsenal/spacedatastandards.org/lib/go/QRP"
	flatbuffers "github.com/google/flatbuffers/go"
	libp2p "github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"

	"github.com/spacedatanetwork/sdn-server/internal/httpabi"
	"github.com/spacedatanetwork/sdn-server/internal/node"
	"github.com/spacedatanetwork/sdn-server/internal/streamseal"
)

func buildSizePrefixedTestOMM(name, objectID string, norad uint32, epoch string) []byte {
	b := flatbuffers.NewBuilder(512)
	nameOff := b.CreateString(name)
	idOff := b.CreateString(objectID)
	epochOff := b.CreateString(epoch)
	OMM.OMMStart(b)
	OMM.OMMAddOBJECT_NAME(b, nameOff)
	OMM.OMMAddOBJECT_ID(b, idOff)
	OMM.OMMAddNORAD_CAT_ID(b, norad)
	OMM.OMMAddEPOCH(b, epochOff)
	OMM.OMMAddMEAN_MOTION(b, 15.5)
	OMM.OMMAddECCENTRICITY(b, 0.0003)
	OMM.OMMAddINCLINATION(b, 51.64)
	OMM.FinishSizePrefixedOMMBuffer(b, OMM.OMMEnd(b))
	return append([]byte(nil), b.FinishedBytes()...)
}

func buildSizePrefixedQRPRequest(schema string, limit uint32) []byte {
	b := flatbuffers.NewBuilder(256)
	schemaOff := b.CreateString(schema)
	QRP.QRPStart(b)
	QRP.QRPAddKIND(b, QRP.EnumValuesqrpKind["Request"])
	QRP.QRPAddSCHEMA_NAME(b, schemaOff)
	QRP.QRPAddLIMIT(b, limit)
	QRP.FinishSizePrefixedQRPBuffer(b, QRP.QRPEnd(b))
	return append([]byte(nil), b.FinishedBytes()...)
}

func headerValue(headers []httpabi.Header, name string) string {
	for _, h := range headers {
		if strings.EqualFold(h.Name, name) {
			return h.Value
		}
	}
	return ""
}

func decodeSingleQRPError(t *testing.T, body []byte) (code, msg string) {
	t.Helper()
	if len(body) < 12 {
		t.Fatalf("expected size-prefixed $QRP error frame, got %d bytes", len(body))
	}
	frameLen := int(binary.LittleEndian.Uint32(body[:4]))
	if frameLen != len(body)-4 {
		t.Fatalf("expected single $QRP error frame (len %d), got total %d bytes", frameLen, len(body))
	}
	root := body[4:]
	if !QRP.QRPBufferHasIdentifier(root) {
		t.Fatalf("error frame is not $QRP")
	}
	q := QRP.GetRootAsQRP(root, 0)
	if q.KIND() != QRP.EnumValuesqrpKind["Error"] {
		t.Fatalf("expected $QRP Error kind, got %d", q.KIND())
	}
	return string(q.ERROR_CODE()), string(q.MESSAGE())
}

// TestSourceProxyLibp2pRealDaemons verifies stack #2388 end-to-end: a real
// scratch SDN daemon serving a data_proxy WASM flow over HTTP and libp2p
// /sdn/source/1, queried by a second real libp2p peer, returns byte-identical
// $DSR metadata and verified $QRP+$OMM record streams (GET & POST) with zero
// records ingested on the serving node.
func TestSourceProxyLibp2pRealDaemons(t *testing.T) {
	omms := [][]byte{
		buildSizePrefixedTestOMM("ISS (ZARYA)", "1998-067A", 25544, "2026-12-21T12:00:00.000Z"),
		buildSizePrefixedTestOMM("HST", "1990-037B", 20580, "2026-12-21T11:00:00.000Z"),
		buildSizePrefixedTestOMM("NOAA 19", "2009-005A", 33591, "2026-12-21T10:00:00.000Z"),
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/revision":
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("ETag", `"rev-r1"`)
			_, _ = w.Write([]byte("r1 3"))
		case "/records":
			limit := len(omms)
			if raw := r.URL.Query().Get("limit"); raw != "" {
				if n, err := strconv.Atoi(raw); err == nil && n >= 0 && n < limit {
					limit = n
				}
			}
			var buf bytes.Buffer
			if r.URL.Query().Get("schema") == "OMM" {
				for _, frame := range omms[:limit] {
					buf.Write(frame)
				}
			}
			w.Header().Set("Content-Type", publicationStreamType)
			w.Header().Set("ETag", `"up-1"`)
			w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
			_, _ = w.Write(buf.Bytes())
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	exe := publicationBinary(t)
	a := newPublicationDaemon(t, exe, "source-proxy-a", "", "", "keep-all")

	// Mount the committed source-proxy WASM guest as a data_proxy flow on Node A.
	flowsDir := filepath.Join(a.root, "flows")
	programDir := filepath.Join(flowsDir, sourceProxyProgram)
	if err := os.MkdirAll(programDir, 0o700); err != nil {
		t.Fatal(err)
	}
	guestDir := filepath.Join("..", "..", "internal", "sources", "testdata", "source-proxy-guest", "source-proxy")
	var wasmBytes []byte
	for _, name := range []string{"flow.json", "runtime.wasm"} {
		raw, err := os.ReadFile(filepath.Join(guestDir, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(programDir, name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if name == "runtime.wasm" {
			wasmBytes = raw
		}
	}
	moduleHash := sha256.Sum256(wasmBytes)
	hashHex := hex.EncodeToString(moduleHash[:])
	nowISO := time.Now().UTC().Format(time.RFC3339)
	policyJSON := fmt.Sprintf(
		`{"version":1,"approvals":[{"module_hash":%q,"capability":"http","plugin_id":%q,"approved_at":%q,"approved_by":%q},{"module_hash":%q,"capability":"storage_write","plugin_id":%q,"approved_at":%q,"approved_by":%q}]}`,
		hashHex, sourceProxyProgram, nowISO, t.Name(),
		hashHex, sourceProxyProgram, nowISO, t.Name(),
	)
	policyPath := filepath.Join(a.root, "capability-policy.json")
	if err := os.WriteFile(policyPath, []byte(policyJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	a.env = append(
		slices.DeleteFunc(a.env, func(kv string) bool { return strings.HasPrefix(kv, "SDN_MODULE_SIGNATURE_ENFORCE=") }),
		"SDN_MODULE_CAPABILITY_POLICY_PATH="+policyPath,
	)

	proxyCfg := fmt.Sprintf("{upstream_url: %q, source_id: %q}", upstream.URL, "test-proxy")
	cfgBytes, err := os.ReadFile(a.cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfgBytes = append(cfgBytes, []byte(fmt.Sprintf(
		"flows:\n  enabled: true\n  storage_path: %q\n  first_fire_when_due: true\n  mounts:\n    - {path: /api/v1/source/test-proxy/records, flow: %s, pool: 1, config: %s}\n  services:\n    - {flow: %s, intervals: {refresh: 60s}, retrieval_interval: 500ms, config: %s}\n",
		flowsDir, sourceProxyProgram, proxyCfg, sourceProxyProgram, proxyCfg,
	))...)
	if err := os.WriteFile(a.cfg, cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	a.start(t)
	a.awaitSourceRevision(t, "test-proxy", "r1", 30*time.Second)

	// Read Node A's ML-DSA-65 publisher_key from GET /api/v1/id.
	idResp, err := http.Get(a.base + "/api/v1/id")
	if err != nil {
		t.Fatalf("GET /api/v1/id: %v", err)
	}
	idBody, err := io.ReadAll(idResp.Body)
	idResp.Body.Close()
	if err != nil || idResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/id: status=%d err=%v body=%q", idResp.StatusCode, err, idBody)
	}
	keyMatch := regexp.MustCompile(`"publisher_key"\s*:\s*"([0-9a-fA-F]+)"`).FindSubmatch(idBody)
	if len(keyMatch) != 2 {
		t.Fatalf("publisher_key missing in /api/v1/id response: %s", idBody)
	}
	pubKey, err := hex.DecodeString(string(keyMatch[1]))
	if err != nil {
		t.Fatalf("decode publisher_key: %v", err)
	}

	// Boot scratch Peer B (independent Go libp2p host) and connect to Node A.
	peerB, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
	if err != nil {
		t.Fatalf("create peer B libp2p host: %v", err)
	}
	defer peerB.Close()

	addrA, err := ma.NewMultiaddr(a.address)
	if err != nil {
		t.Fatalf("parse node A multiaddr %q: %v", a.address, err)
	}
	infoA, err := peer.AddrInfoFromP2pAddr(addrA)
	if err != nil {
		t.Fatalf("addrInfo from %q: %v", a.address, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := peerB.Connect(ctx, *infoA); err != nil {
		t.Fatalf("peer B connect to node A (%s): %v", a.address, err)
	}

	httpDo := func(method, target string, body []byte, headers map[string]string) (int, http.Header, []byte) {
		t.Helper()
		var rdr io.Reader
		if len(body) > 0 {
			rdr = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, a.base+target, rdr)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Accept", publicationStreamType)
		req.Header.Set("X-Forwarded-For", "203.0.113.9")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, resp.Header, raw
	}

	// 1. $DSR set: GET /api/v1/source byte-identical to HTTP + If-None-Match 304.
	httpStatus, httpHdr, httpDSRSet := httpDo("GET", "/api/v1/source", nil, nil)
	if httpStatus != http.StatusOK {
		t.Fatalf("HTTP GET /api/v1/source status=%d", httpStatus)
	}
	p2pDSRSet, err := node.QueryPeerSource(ctx, peerB, infoA.ID, &httpabi.Request{
		Method:  "GET",
		Path:    "/api/v1/source",
		Headers: []httpabi.Header{{Name: "accept", Value: publicationStreamType}},
	})
	if err != nil {
		t.Fatalf("libp2p GET /api/v1/source: %v", err)
	}
	if p2pDSRSet.Status != http.StatusOK {
		t.Fatalf("libp2p GET /api/v1/source status=%d, want 200", p2pDSRSet.Status)
	}
	if !bytes.Equal(p2pDSRSet.Body, httpDSRSet) {
		t.Fatalf("libp2p GET /api/v1/source body differs from HTTP (%d vs %d bytes)", len(p2pDSRSet.Body), len(httpDSRSet))
	}
	etagSet := headerValue(p2pDSRSet.Headers, "etag")
	if etagSet == "" || etagSet != httpHdr.Get("ETag") {
		t.Fatalf("libp2p GET /api/v1/source etag=%q, HTTP etag=%q", etagSet, httpHdr.Get("ETag"))
	}
	p2pDSR304, err := node.QueryPeerSource(ctx, peerB, infoA.ID, &httpabi.Request{
		Method: "GET",
		Path:   "/api/v1/source",
		Headers: []httpabi.Header{
			{Name: "accept", Value: publicationStreamType},
			{Name: "if-none-match", Value: etagSet},
		},
	})
	if err != nil || p2pDSR304.Status != http.StatusNotModified || len(p2pDSR304.Body) != 0 {
		t.Fatalf("libp2p GET /api/v1/source If-None-Match: status=%d len=%d err=%v", p2pDSR304.Status, len(p2pDSR304.Body), err)
	}

	// 2. Single $DSR: GET /api/v1/source/test-proxy byte-identical + missing source 404.
	httpStatus, _, httpDSROne := httpDo("GET", "/api/v1/source/test-proxy", nil, nil)
	if httpStatus != http.StatusOK {
		t.Fatalf("HTTP GET /api/v1/source/test-proxy status=%d", httpStatus)
	}
	p2pDSROne, err := node.QueryPeerSource(ctx, peerB, infoA.ID, &httpabi.Request{
		Method:  "GET",
		Path:    "/api/v1/source/test-proxy",
		Headers: []httpabi.Header{{Name: "accept", Value: publicationStreamType}},
	})
	if err != nil || p2pDSROne.Status != http.StatusOK || !bytes.Equal(p2pDSROne.Body, httpDSROne) {
		t.Fatalf("libp2p GET /api/v1/source/test-proxy mismatch: status=%d equal=%v err=%v", p2pDSROne.Status, bytes.Equal(p2pDSROne.Body, httpDSROne), err)
	}
	p2pMissing, err := node.QueryPeerSource(ctx, peerB, infoA.ID, &httpabi.Request{
		Method: "GET",
		Path:   "/api/v1/source/does-not-exist",
	})
	if err != nil || p2pMissing.Status != http.StatusNotFound {
		t.Fatalf("libp2p GET missing source: status=%d err=%v", p2pMissing.Status, err)
	}

	// 3. GET records: /api/v1/source/test-proxy/records?SCHEMA_NAME=OMM&LIMIT=3
	// Verified covered stream ($QRP Page + 3 $OMM records) byte-identical to HTTP + valid $SSG.
	const getQuery = "SCHEMA_NAME=OMM&LIMIT=3"
	const getTarget = "/api/v1/source/test-proxy/records?" + getQuery
	httpStatus, httpRecHdr, httpRecBody := httpDo("GET", getTarget, nil, nil)
	if httpStatus != http.StatusOK {
		t.Fatalf("HTTP GET records status=%d", httpStatus)
	}
	httpVerified, err := streamseal.Verify(httpRecBody, getTarget, pubKey)
	if err != nil {
		t.Fatalf("verify HTTP GET $SSG: %v", err)
	}
	p2pRec, err := node.QueryPeerSource(ctx, peerB, infoA.ID, &httpabi.Request{
		Method:  "GET",
		Path:    "/api/v1/source/test-proxy/records",
		Query:   getQuery,
		Headers: []httpabi.Header{{Name: "accept", Value: publicationStreamType}},
	})
	if err != nil || p2pRec.Status != http.StatusOK {
		t.Fatalf("libp2p GET records: status=%d err=%v", p2pRec.Status, err)
	}
	p2pVerified, err := streamseal.Verify(p2pRec.Body, getTarget, pubKey)
	if err != nil {
		t.Fatalf("verify libp2p GET $SSG: %v", err)
	}
	if !bytes.Equal(p2pVerified.Covered, httpVerified.Covered) {
		t.Fatalf("libp2p GET records covered stream differs from HTTP (%d vs %d bytes)", len(p2pVerified.Covered), len(httpVerified.Covered))
	}
	recEtag := headerValue(p2pRec.Headers, "etag")
	if recEtag == "" || recEtag != httpRecHdr.Get("ETag") {
		t.Fatalf("libp2p GET records etag=%q, HTTP etag=%q", recEtag, httpRecHdr.Get("ETag"))
	}
	p2pRec304, err := node.QueryPeerSource(ctx, peerB, infoA.ID, &httpabi.Request{
		Method: "GET",
		Path:   "/api/v1/source/test-proxy/records",
		Query:  getQuery,
		Headers: []httpabi.Header{
			{Name: "accept", Value: publicationStreamType},
			{Name: "if-none-match", Value: recEtag},
		},
	})
	if err != nil || p2pRec304.Status != http.StatusNotModified || len(p2pRec304.Body) != 0 {
		t.Fatalf("libp2p GET records If-None-Match: status=%d len=%d err=%v", p2pRec304.Status, len(p2pRec304.Body), err)
	}

	// 4. POST $QRP records: /api/v1/source/test-proxy/records with size-prefixed $QRP Request (LIMIT=2).
	const postTarget = "/api/v1/source/test-proxy/records"
	qrpReq := buildSizePrefixedQRPRequest("OMM", 2)
	httpStatus, _, httpPostBody := httpDo("POST", postTarget, qrpReq, map[string]string{"Content-Type": publicationStreamType})
	if httpStatus != http.StatusOK {
		t.Fatalf("HTTP POST records status=%d", httpStatus)
	}
	httpPostVerified, err := streamseal.Verify(httpPostBody, postTarget, pubKey)
	if err != nil {
		t.Fatalf("verify HTTP POST $SSG: %v", err)
	}
	p2pPost, err := node.QueryPeerSource(ctx, peerB, infoA.ID, &httpabi.Request{
		Method: "POST",
		Path:   postTarget,
		Headers: []httpabi.Header{
			{Name: "accept", Value: publicationStreamType},
			{Name: "content-type", Value: publicationStreamType},
		},
		Body: qrpReq,
	})
	if err != nil || p2pPost.Status != http.StatusOK {
		t.Fatalf("libp2p POST records: status=%d err=%v", p2pPost.Status, err)
	}
	p2pPostVerified, err := streamseal.Verify(p2pPost.Body, postTarget, pubKey)
	if err != nil {
		t.Fatalf("verify libp2p POST $SSG: %v", err)
	}
	if !bytes.Equal(p2pPostVerified.Covered, httpPostVerified.Covered) {
		t.Fatalf("libp2p POST records covered stream differs from HTTP (%d vs %d bytes)", len(p2pPostVerified.Covered), len(httpPostVerified.Covered))
	}

	// 5. Flow-parsed error + host route confinement.
	p2pUnknownSchema, err := node.QueryPeerSource(ctx, peerB, infoA.ID, &httpabi.Request{
		Method:  "GET",
		Path:    postTarget,
		Query:   "SCHEMA_NAME=CAT",
		Headers: []httpabi.Header{{Name: "accept", Value: publicationStreamType}},
	})
	if err != nil || p2pUnknownSchema.Status != http.StatusNotFound {
		t.Fatalf("libp2p unknown schema: status=%d err=%v", p2pUnknownSchema.Status, err)
	}
	errVerified, err := streamseal.Verify(p2pUnknownSchema.Body, postTarget+"?SCHEMA_NAME=CAT", pubKey)
	if err != nil {
		t.Fatalf("verify libp2p flow error $SSG: %v", err)
	}
	if code, _ := decodeSingleQRPError(t, errVerified.Covered); code != "not-found" {
		t.Fatalf("libp2p unknown schema error code=%q, want not-found", code)
	}

	p2pNonSource, err := node.QueryPeerSource(ctx, peerB, infoA.ID, &httpabi.Request{
		Method: "GET",
		Path:   "/api/v1/catalog",
	})
	if err != nil || p2pNonSource.Status != http.StatusNotFound {
		t.Fatalf("libp2p non-source route /api/v1/catalog: status=%d err=%v", p2pNonSource.Status, err)
	}
	if code, _ := decodeSingleQRPError(t, p2pNonSource.Body); code != "not_found" {
		t.Fatalf("libp2p non-source error code=%q, want not_found", code)
	}

	p2pBadMethod, err := node.QueryPeerSource(ctx, peerB, infoA.ID, &httpabi.Request{
		Method: "POST",
		Path:   "/api/v1/source",
	})
	if err != nil || p2pBadMethod.Status != http.StatusMethodNotAllowed {
		t.Fatalf("libp2p POST /api/v1/source: status=%d err=%v", p2pBadMethod.Status, err)
	}
	if code, _ := decodeSingleQRPError(t, p2pBadMethod.Body); code != "method_not_allowed" {
		t.Fatalf("libp2p POST /api/v1/source error code=%q, want method_not_allowed", code)
	}

	// 6. Zero OMM records stored on Node A (pure pass-through).
	if n := a.sqlCount(t, "OMM"); n != 0 {
		t.Fatalf("node A stored %d OMM records, want 0 (data_proxy must stay pass-through)", n)
	}
}
