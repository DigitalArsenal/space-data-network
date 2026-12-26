package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/TRK"
	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/ipfs/go-cid"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	mh "github.com/multiformats/go-multihash"

	"github.com/spacedatanetwork/sdn-server/internal/accessgate"
	"github.com/spacedatanetwork/sdn-server/internal/auth"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
	"github.com/spacedatanetwork/sdn-server/internal/tlsmgr"
)

// tileTrack is one $TRK as a producer writes it.
func tileTrack(id, callSign string, speed float64, tags ...string) []byte {
	b := flatbuffers.NewBuilder(256)
	offsets := make([]flatbuffers.UOffsetT, len(tags))
	for i, tag := range tags {
		offsets[i] = b.CreateString(tag)
	}
	TRK.TRKStartTAGSVector(b, len(tags))
	for i := len(offsets) - 1; i >= 0; i-- {
		b.PrependUOffsetT(offsets[i])
	}
	tagsAt := b.EndVector(len(tags))
	idAt, callSignAt := b.CreateString(id), b.CreateString(callSign)
	TRK.TRKStart(b)
	TRK.TRKAddID(b, idAt)
	TRK.TRKAddCALL_SIGN(b, callSignAt)
	TRK.TRKAddENVIRONMENT(b, 4) // LAND; the generated constant is unexported
	TRK.TRKAddLAT(b, 37.7793)
	TRK.TRKAddLON(b, -122.4193)
	TRK.TRKAddSPD(b, speed)
	TRK.TRKAddTAGS(b, tagsAt)
	TRK.FinishTRKBuffer(b, TRK.TRKEnd(b))
	return slices.Clone(b.FinishedBytes())
}

// TestTileArtifactsE2E reads /artifacts/tiles/<schema>/<z>/<x>/<y>.bin through
// the node's public HTTP stack from a store in each production format (stack
// #4175).
func TestTileArtifactsE2E(t *testing.T) {
	for _, format := range []string{"4", "5"} {
		t.Run("format"+format, func(t *testing.T) { testTileArtifacts(t, format) })
	}
}

func testTileArtifacts(t *testing.T, format string) {
	t.Setenv("SDN_STORE_FORMAT", format)
	validator, err := sds.NewValidator(nil)
	if err != nil {
		t.Fatal(err)
	}
	store, err := storage.NewFlatSQLStore(filepath.Join(t.TempDir(), "store"), validator, storage.WithPrivateSchemas([]string{"AIS"}))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	heldDigest, err := mh.Sum([]byte("held-shard"), mh.SHA2_256, -1)
	if err != nil {
		t.Fatal(err)
	}
	heldCID := cid.NewCidV1(cid.Raw, heldDigest).String()
	kubo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ipfs/"+heldCID {
			t.Errorf("a tile address reached the IPFS gateway: %s", r.URL.Path)
		}
		_, _ = w.Write([]byte("held-shard"))
	}))
	defer kubo.Close()
	kuboURL, err := url.Parse(kubo.URL)
	if err != nil {
		t.Fatal(err)
	}

	// The whole public stack: peer subdomain, access gate and security headers.
	key, _, err := crypto.GenerateSecp256k1Key(bytes.NewReader(bytes.Repeat([]byte{0x41}, 64)))
	if err != nil {
		t.Fatal(err)
	}
	self, err := peer.IDFromPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := accessgate.New(accessgate.DefaultPublic, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	public := func(method, path string) bool { return policy.Public(method, path) || isPublicAPIRequest(method, path) }
	mux := http.NewServeMux()
	mux.Handle("/artifacts/", newArtifactsHandler(nil, newIPFSGatewayProxy(kuboURL, nil), withTileArtifacts(store), withArtifactsRateLimit(1000, 1000)))
	wall := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveAdminMuxRequest(w, r, mux, true, false, &auth.Handler{}, public, nil, false)
	})
	handler := (&siteGateway{self: self}).wrap(adminSecurityMiddleware(wall, tlsmgr.ModeDisabled, public))
	host := strings.TrimPrefix(nodeSiteURL(self), "https://")
	send := func(method, path, ifNoneMatch string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "https://"+host+path, nil)
		req.Header.Set("Origin", "https://spaceaware.io")
		if ifNoneMatch != "" {
			req.Header.Set("If-None-Match", ifNoneMatch)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
			t.Fatalf("%s %s: Access-Control-Allow-Origin = %q", method, path, got)
		}
		if got := rec.Header().Get("Cross-Origin-Resource-Policy"); got != "cross-origin" {
			t.Fatalf("%s %s: Cross-Origin-Resource-Policy = %q", method, path, got)
		}
		if vary := strings.ToLower(strings.Join(rec.Header().Values("Vary"), ",")); strings.Contains(vary, "origin") {
			t.Fatalf("%s %s: Vary = %q", method, path, vary)
		}
		if cookies := rec.Header().Values("Set-Cookie"); len(cookies) != 0 {
			t.Fatalf("%s %s: Set-Cookie = %q", method, path, cookies)
		}
		return rec
	}
	const tile = "/artifacts/tiles/TRK/10/163/395.bin"
	const cache = "public, max-age=15, s-maxage=30, stale-while-revalidate=120, stale-if-error=3600, no-transform"
	// A tile answer, once the index holds the newest write.
	read := func(path string, count int) *httptest.ResponseRecorder {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			rec := send(http.MethodGet, path, "")
			if rec.Code == http.StatusOK && rec.Header().Get("X-SDN-Record-Count") == fmt.Sprint(count) {
				if got := rec.Header().Get("Cache-Control"); got != cache {
					t.Fatalf("Cache-Control = %q", got)
				}
				sum := sha256.Sum256(rec.Body.Bytes())
				if got := rec.Header().Get("ETag"); got != `"`+hex.EncodeToString(sum[:])+`"` {
					t.Fatalf("ETag = %s, not the body's SHA-256", got)
				}
				return rec
			}
			if rec.Code == http.StatusServiceUnavailable && (rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Retry-After") == "") {
				t.Fatalf("a building index answered %v", rec.Header())
			}
			if time.Now().After(deadline) {
				t.Fatalf("GET %s = %d, %s records, %q; want %d", path, rec.Code, rec.Header().Get("X-SDN-Record-Count"), rec.Body.String()[:min(200, rec.Body.Len())], count)
			}
		}
	}
	// The frames of a tile body, by record ID in stream order.
	frames := func(body []byte) (ids []string, byID map[string][]byte) {
		t.Helper()
		byID = map[string][]byte{}
		for len(body) > 0 {
			size := int(binary.LittleEndian.Uint32(body))
			record := body[4 : 4+size]
			if !TRK.TRKBufferHasIdentifier(record) {
				t.Fatal("a frame is not a $TRK")
			}
			id := string(TRK.GetRootAsTRK(record, 0).ID())
			ids, byID[id], body = append(ids, id), record, body[4+size:]
		}
		return ids, byID
	}
	ingest := func(source, batch, contentKey string, records ...[]byte) {
		t.Helper()
		tags := storage.SourceTags{ProviderID: "tiles-e2e", SourceName: source, BatchID: batch, ContentKeyID: contentKey}
		if _, err := store.StoreBatchWithSourceTags("TRK.fbs", records, "tiles-e2e", nil, tags); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ReconcileSourceBatch("TRK.fbs", tags.ProviderID, source, batch, true); err != nil {
			t.Fatal(err)
		}
	}
	publish := func(source, batch string) {
		t.Helper()
		export, err := store.ExportDatasetWindow(filepath.Join(store.DatasetPublicationOutputDir(), "TRK"), storage.IndexedRecordQuery{SchemaName: "TRK.fbs", ProviderID: "tiles-e2e", SourceName: source, BatchID: batch, Limit: 100, AllowLargeResultSet: true})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertDatasetShardPublication(storage.DatasetShardPublication{SchemaName: "TRK.fbs", ProviderID: "tiles-e2e", SourceName: source, BatchID: batch, QueryProfile: storage.DatasetPublicationQueryProfile, Limit: 100, RecordCount: export.RecordCount, ByteCount: export.ShardBytes, ShardCID: export.ShardCID, IndexCID: export.IndexCID, ShardSHA256: export.ShardSHA256, IndexSHA256: export.IndexSHA256, QuerySHA256: export.QuerySHA256, ResultSHA256: export.ResultSHA256, PublishedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}

	// 1. A standard the store holds none of is an empty tile, cached like any other.
	empty := read(tile, 0)
	if empty.Body.Len() != 0 {
		t.Fatalf("empty tile body = %d bytes", empty.Body.Len())
	}

	// 2. The tile's published records, whole and in CID order; nothing else.
	inTile := map[string][]byte{
		"road:1": tileTrack("road:1", "US-101", 0.027, "tile:10/163/395", "road_flow"),
		"road:2": tileTrack("road:2", "I-80", 0, "road_flow", "tile:10/163/395"),
		"bus:7":  tileTrack("bus:7", "14 Mission", 0.008, "tile:10/163/395", "transit"),
	}
	ingest("roads", "r1", "", inTile["road:1"], inTile["road:2"],
		tileTrack("elsewhere", "I-5", 0.03, "tile:10/163/396"),
		tileTrack("deeper", "I-5", 0.03, "tile:10/163/3950"),
		tileTrack("mention", "ramp at tile:10/163/395 north", 0.03, "tile:10/164/395"))
	ingest("buses", "b1", "public", inTile["bus:7"])
	// Both withheld lanes also hold a record that a published lane holds.
	ingest("unpublished", "u1", "", tileTrack("withheld", "", 0.01, "tile:10/163/395"), inTile["road:2"], inTile["bus:7"])
	ingest("keyed", "k1", "content-key-1", tileTrack("sealed", "", 0.01, "tile:10/163/395"), inTile["road:1"])
	if rec := read(tile, 0); rec.Body.Len() != 0 {
		t.Fatal("records of lanes that are not published were served")
	}
	publish("roads", "r1")
	publish("buses", "b1")
	publish("keyed", "k1")
	full := read(tile, 3)
	ids, byID := frames(full.Body.Bytes())
	for id, want := range inTile {
		if !bytes.Equal(byID[id], want) {
			t.Fatalf("%s did not come back byte for byte; the tile holds %v", id, ids)
		}
	}
	stored, err := store.QueryRawRecords(storage.RawRecordQuery{SchemaName: "TRK.fbs", Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(stored, func(a, b *storage.Record) int { return strings.Compare(a.CID, b.CID) })
	var inOrder []string
	for _, record := range stored {
		if id := string(TRK.GetRootAsTRK(record.Data, 0).ID()); inTile[id] != nil {
			inOrder = append(inOrder, id)
		}
	}
	if inOrder = slices.Compact(inOrder); !slices.Equal(ids, inOrder) {
		t.Fatalf("stream order = %v, CID order = %v", ids, inOrder)
	}
	if got := full.Header().Get("Access-Control-Expose-Headers"); !strings.Contains(got, "X-SDN-Record-Count") || !strings.Contains(got, "ETag") {
		t.Fatalf("Access-Control-Expose-Headers = %q", got)
	}
	if got := full.Header().Get("Content-Type"); got != "application/octet-stream" {
		t.Fatalf("Content-Type = %q", got)
	}

	// 3. Revalidation and HEAD.
	etag := full.Header().Get("ETag")
	same := send(http.MethodGet, tile, etag)
	if same.Code != http.StatusNotModified || same.Body.Len() != 0 || same.Header().Get("ETag") != etag || same.Header().Get("Cache-Control") != cache {
		t.Fatalf("If-None-Match = %d, %d bytes, %v", same.Code, same.Body.Len(), same.Header())
	}
	head := send(http.MethodHead, tile, "")
	if head.Code != http.StatusOK || head.Body.Len() != 0 || head.Header().Get("Content-Length") != fmt.Sprint(full.Body.Len()) || head.Header().Get("ETag") != etag {
		t.Fatalf("HEAD = %d, %v", head.Code, head.Header())
	}

	// 4. The next batch replaces the lane's records, before its own publication is written.
	ingest("roads", "r2", "", tileTrack("road:1", "US-101", 0.011, "tile:10/163/395", "road_flow"))
	next := read(tile, 2)
	if _, byID := frames(next.Body.Bytes()); TRK.GetRootAsTRK(byID["road:1"], 0).SPD() != 0.011 {
		t.Fatal("the tile still holds the batch before")
	}
	if rec := send(http.MethodGet, tile, etag); rec.Code != http.StatusOK {
		t.Fatalf("the old ETag answered %d for new records", rec.Code)
	}

	// 5. A retracted lane is withdrawn.
	if err := store.MarkDatasetPublicationLaneRetracted(storage.DatasetPublicationLane{SchemaName: "TRK.fbs", ProviderID: "tiles-e2e", SourceName: "roads"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if ids, _ := frames(read(tile, 1).Body.Bytes()); !slices.Equal(ids, []string{"bus:7"}) {
		t.Fatalf("after the retraction the tile holds %v", ids)
	}

	// 6. What is not a tile is refused, and no refusal is cached.
	for path, status := range map[string]int{
		"/artifacts/tiles/TRK/10/1024/395.bin":                 http.StatusBadRequest,
		"/artifacts/tiles/TRK/10/163/1024.bin":                 http.StatusBadRequest,
		"/artifacts/tiles/TRK/25/163/395.bin":                  http.StatusBadRequest,
		"/artifacts/tiles/TRK/10/-1/395.bin":                   http.StatusBadRequest,
		"/artifacts/tiles/TRK/10/+163/395.bin":                 http.StatusBadRequest,
		"/artifacts/tiles/TRK/10/0163/395.bin":                 http.StatusBadRequest,
		"/artifacts/tiles/TRK/10/163/x.bin":                    http.StatusBadRequest,
		"/artifacts/tiles/TRK/10/163/18446744073709552011.bin": http.StatusBadRequest,
		tile + "?v=1":                          http.StatusBadRequest,
		"/artifacts/tiles/TRK/10/163/395":      http.StatusNotFound,
		"/artifacts/tiles/TRK/10/163.bin":      http.StatusNotFound,
		"/artifacts/tiles/trk/10/163/395.bin":  http.StatusNotFound,
		"/artifacts/tiles/ZZZ/10/163/395.bin":  http.StatusNotFound,
		"/artifacts/tiles/AIS/10/163/395.bin":  http.StatusNotFound,
		"/artifacts/tiles/%2e%2e/10/163/3.bin": http.StatusNotFound,
	} {
		if rec := send(http.MethodGet, path, ""); rec.Code != status || rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("GET %s = %d %q, want %d no-store", path, rec.Code, rec.Header().Get("Cache-Control"), status)
		}
	}
	// 7. The published shard beside the tiles stays immutable at /artifacts/<cid>.bin.
	if rec := send(http.MethodGet, "/artifacts/"+heldCID+".bin", ""); rec.Code != http.StatusOK || rec.Body.String() != "held-shard" || rec.Header().Get("Cache-Control") != immutableArtifactCache {
		t.Errorf("CID artifact = %d %q", rec.Code, rec.Header().Get("Cache-Control"))
	}
}
