package kubo

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/crypto"

	"github.com/spacedatanetwork/sdn-server/internal/remotepages"
	"github.com/spacedatanetwork/sdn-server/internal/remotepages/fakes3"
)

func addBlobViaKuboRPC(t *testing.T, apiURL string, data []byte, pin bool) string {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("file", "blob.bin")
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := part.Write(data); err != nil {
		t.Fatalf("Write part: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("Close multipart: %v", err)
	}
	pinParam := "false"
	if pin {
		pinParam = "true"
	}
	req, err := http.NewRequest(http.MethodPost, apiURL+"/api/v0/add?pin="+pinParam+"&cid-version=1&raw-leaves=true", &body)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /api/v0/add: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/v0/add HTTP %d: %s", resp.StatusCode, raw)
	}
	var parsed struct {
		Hash string `json:"Hash"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed.Hash == "" {
		t.Fatalf("decode add response %q: %v", raw, err)
	}
	return parsed.Hash
}

func readAllFromKubo(t *testing.T, n *Node, cidText string) []byte {
	t.Helper()
	rc, size, err := n.Open(cidText)
	if err != nil {
		t.Fatalf("Node.Open(%s): %v", cidText, err)
	}
	defer rc.Close()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll(%s): %v", cidText, err)
	}
	if int64(len(got)) != size {
		t.Fatalf("Node.Open(%s) reported size %d, read %d bytes", cidText, size, len(got))
	}
	return got
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	return b
}

// TestKuboR2BlockStoreE2E exercises a real in-process Kubo 0.43.2 node with
// storage.kubo_remote against a SigV4-verified fakes3 server (stack #3225):
//
//  1. Write-through to R2 with bounded local LRU disk cache eviction.
//  2. Cold restart after wiping the local block cache serves byte-identical
//     blocks from R2 and repopulates the local cache.
//  3. Kubo GC with GCKeep deletes unpinned blocks from R2 while keeping both
//     pinned and GCKeep publication blocks intact.
//  4. Pre-existing local flatfs blocks seamlessly fall back, then migrate via
//     Seed -> Verify -> Cutover (reclaiming local flatfs) and Rollback back to
//     a plain local Kubo repo.
func TestKuboR2BlockStoreE2E(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	s3, err := fakes3.Start("sdn-kubo-test", "AKIAKUBOTEST", "secret-kubo-test-key", "auto")
	if err != nil {
		t.Fatalf("fakes3.Start: %v", err)
	}
	defer s3.Close()

	priv, _, err := crypto.GenerateEd25519Key(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateEd25519Key: %v", err)
	}

	creds := func() (remotepages.Credentials, error) {
		return remotepages.Credentials{
			AccessKeyID: s3.AccessKey,
			Secret:      remotepages.Secret(s3.Secret),
		}, nil
	}

	repoPath := filepath.Join(t.TempDir(), "kubo-repo")
	var keepCIDs []string
	startNode := func(r2Cfg *RemoteBlocksConfig) *Node {
		t.Helper()
		n, err := Start(ctx, Config{
			RepoPath:     repoPath,
			Key:          priv,
			DHT:          DHTOff,
			APIAddr:      "127.0.0.1:0",
			GatewayAddr:  "",
			GC:           false,
			GCKeep:       func() ([]string, error) { return append([]string(nil), keepCIDs...), nil },
			RemoteBlocks: r2Cfg,
			Logf:         t.Logf,
		})
		if err != nil {
			t.Fatalf("kubo.Start: %v", err)
		}
		return n
	}

	// ---- Phase 1: Write-through + bounded local cache eviction ----
	r2Cfg := &RemoteBlocksConfig{
		Endpoint:    s3.URL(),
		Region:      s3.Region,
		Bucket:      s3.Bucket,
		Prefix:      "node-a",
		Credentials: creds,
		CacheBytes:  32 << 10, // 32 KiB cache budget
		Timeout:     10 * time.Second,
	}
	n := startNode(r2Cfg)

	pinnedData := randomBytes(t, 20<<10)   // 20 KiB pinned
	keptData := randomBytes(t, 20<<10)     // 20 KiB unpinned, held by GCKeep
	unpinnedData := randomBytes(t, 20<<10) // 20 KiB unpinned, eligible for GC

	pinnedCID := addBlobViaKuboRPC(t, n.APIURL(), pinnedData, true)
	keptCID := addBlobViaKuboRPC(t, n.APIURL(), keptData, false)
	unpinnedCID := addBlobViaKuboRPC(t, n.APIURL(), unpinnedData, false)
	keepCIDs = []string{keptCID}

	if s3.BadSignatures.Load() != 0 {
		t.Fatalf("fakes3 saw %d bad SigV4 signatures", s3.BadSignatures.Load())
	}
	if keys := s3.Keys("node-a/blocks/"); len(keys) < 3 {
		t.Fatalf("expected >= 3 blocks in R2, got %d (%v)", len(keys), keys)
	}
	st := n.RemoteBlocks().Status()
	if st.CacheBytes > st.CacheBudgetBytes {
		t.Fatalf("local cache exceeded budget: %d > %d", st.CacheBytes, st.CacheBudgetBytes)
	}
	if st.CacheEvictions == 0 {
		t.Fatalf("expected local LRU cache eviction for 60 KiB of blocks under 32 KiB budget, got 0 evictions")
	}

	// All three blobs must read back byte-identical (evicted ones fetched from R2).
	for name, tc := range map[string]struct {
		cid  string
		want []byte
	}{
		"pinned":   {pinnedCID, pinnedData},
		"kept":     {keptCID, keptData},
		"unpinned": {unpinnedCID, unpinnedData},
	} {
		sz, ok := n.Held(tc.cid)
		if !ok || sz != int64(len(tc.want)) {
			t.Fatalf("%s Held(%s) = (%d, %v), want (%d, true)", name, tc.cid, sz, ok, len(tc.want))
		}
		if got := readAllFromKubo(t, n, tc.cid); !bytes.Equal(got, tc.want) {
			t.Fatalf("%s content mismatch", name)
		}
	}
	if err := n.Stop(); err != nil {
		t.Fatalf("Stop phase 1: %v", err)
	}

	// ---- Phase 2: Cold restart with wiped local cache ----
	if err := os.RemoveAll(filepath.Join(repoPath, kuboBlocksCacheDirName)); err != nil {
		t.Fatalf("wipe local block cache: %v", err)
	}
	n = startNode(r2Cfg)
	if got := readAllFromKubo(t, n, pinnedCID); !bytes.Equal(got, pinnedData) {
		t.Fatalf("pinned content mismatch after cold cache wipe")
	}
	stAfterCold := n.RemoteBlocks().Status()
	if stAfterCold.CacheMisses == 0 {
		t.Fatalf("expected cold read cache miss from R2, got 0")
	}
	// Repeat read should hit the repopulated local cache.
	if got := readAllFromKubo(t, n, pinnedCID); !bytes.Equal(got, pinnedData) {
		t.Fatalf("pinned content mismatch on warm read")
	}
	if n.RemoteBlocks().Status().CacheHits == 0 {
		t.Fatalf("expected warm read cache hit after repopulation, got 0")
	}

	// ---- Phase 3: Kubo GC removes unpinned block from R2, keeps pinned & GCKeep ----
	keysBeforeGC := len(s3.Keys("node-a/blocks/"))
	plan := gcPlan{period: time.Hour, storageMax: 1, watermark: 0}
	cfgForGC := Config{
		GCKeep: func() ([]string, error) { return []string{keptCID}, nil },
		Logf:   t.Logf,
	}
	_ = n.collectAboveWatermark(ctx, cfgForGC, plan, gcFloor{})
	keysAfterGC := len(s3.Keys("node-a/blocks/"))
	if keysAfterGC >= keysBeforeGC || s3.Deletes.Load() == 0 {
		t.Fatalf("expected Kubo GC to delete unpinned block from R2: keys %d -> %d, deletes=%d",
			keysBeforeGC, keysAfterGC, s3.Deletes.Load())
	}
	if _, ok := n.Held(unpinnedCID); ok {
		t.Fatalf("unpinned CID %s still reported Held after GC", unpinnedCID)
	}
	if got := readAllFromKubo(t, n, pinnedCID); !bytes.Equal(got, pinnedData) {
		t.Fatalf("pinned CID corrupted after GC")
	}
	if got := readAllFromKubo(t, n, keptCID); !bytes.Equal(got, keptData) {
		t.Fatalf("GCKeep CID corrupted after GC")
	}
	if err := n.Stop(); err != nil {
		t.Fatalf("Stop phase 3: %v", err)
	}

	// ---- Phase 4: Pre-existing local flatfs -> Seed -> Verify -> Cutover -> Rollback ----
	migRepo := filepath.Join(t.TempDir(), "kubo-migrate")
	startMig := func(r2 *RemoteBlocksConfig) *Node {
		t.Helper()
		node, err := Start(ctx, Config{
			RepoPath:     migRepo,
			Key:          priv,
			DHT:          DHTOff,
			APIAddr:      "127.0.0.1:0",
			GC:           false,
			RemoteBlocks: r2,
			Logf:         t.Logf,
		})
		if err != nil {
			t.Fatalf("kubo.Start(migrate): %v", err)
		}
		return node
	}

	// 4a. Plain local flatfs node writes a block before R2 is enabled.
	localNode := startMig(nil)
	legacyData := randomBytes(t, 24<<10)
	legacyCID := addBlobViaKuboRPC(t, localNode.APIURL(), legacyData, true)
	if err := localNode.Stop(); err != nil {
		t.Fatalf("Stop plain local node: %v", err)
	}

	// 4b. Restart with R2 enabled: pre-existing local flatfs block reads via fallback.
	migR2Cfg := &RemoteBlocksConfig{
		Endpoint:    s3.URL(),
		Region:      s3.Region,
		Bucket:      s3.Bucket,
		Prefix:      "node-mig",
		Credentials: creds,
		CacheBytes:  64 << 10,
		Timeout:     10 * time.Second,
	}
	r2Node := startMig(migR2Cfg)
	if got := readAllFromKubo(t, r2Node, legacyCID); !bytes.Equal(got, legacyData) {
		t.Fatalf("legacy flatfs read failed under R2 fallback")
	}
	if r2Node.RemoteBlocks().Status().LocalFallbackHits == 0 {
		t.Fatalf("expected LocalFallbackHits > 0 for pre-migration local block")
	}

	// 4c. Seed -> Verify -> Cutover drains local flatfs copy after confirming R2 parity.
	seedRep, err := r2Node.RemoteBlocks().Seed(ctx)
	if err != nil || seedRep.Uploaded == 0 {
		t.Fatalf("Seed = (%+v, %v), want Uploaded > 0", seedRep, err)
	}
	verRep, err := r2Node.RemoteBlocks().Verify(ctx)
	if err != nil || verRep.Mismatches != 0 {
		t.Fatalf("Verify = (%+v, %v), want 0 mismatches", verRep, err)
	}
	cutRep, err := r2Node.RemoteBlocks().Cutover(ctx)
	if err != nil || cutRep.DrainedLocal == 0 {
		t.Fatalf("Cutover = (%+v, %v), want DrainedLocal > 0", cutRep, err)
	}
	if got := readAllFromKubo(t, r2Node, legacyCID); !bytes.Equal(got, legacyData) {
		t.Fatalf("post-cutover read from R2 failed")
	}

	// 4d. Rollback copies all R2 blocks back into local flatfs; plain local boot reads offline.
	rbRep, err := r2Node.RemoteBlocks().Rollback(ctx)
	if err != nil || rbRep.Downloaded == 0 {
		t.Fatalf("Rollback = (%+v, %v), want Downloaded > 0", rbRep, err)
	}
	if err := r2Node.Stop(); err != nil {
		t.Fatalf("Stop r2Node: %v", err)
	}

	restoredLocal := startMig(nil)
	defer restoredLocal.Stop()
	if got := readAllFromKubo(t, restoredLocal, legacyCID); !bytes.Equal(got, legacyData) {
		t.Fatalf("post-rollback plain local read failed")
	}
	if s3.BadSignatures.Load() != 0 {
		t.Fatalf("fakes3 saw %d bad SigV4 signatures across entire E2E", s3.BadSignatures.Load())
	}
}
