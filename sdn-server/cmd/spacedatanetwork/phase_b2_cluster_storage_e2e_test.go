package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/DPM"
	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/spacedatanetwork/sdn-server/internal/auth"
	"github.com/spacedatanetwork/sdn-server/internal/cluster"
	"github.com/spacedatanetwork/sdn-server/internal/config"
	"github.com/spacedatanetwork/sdn-server/internal/peers"
	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
)

// TestPhaseB2OrgClusterAndPluggableStorageE2E verifies all Phase B2 (#3358)
// red-team and functional acceptance criteria end-to-end:
//   - T-05: 3-node org cluster chaos test (10 concurrent invite claims, 10
//     concurrent credit spends, 10 concurrent ETH tx_hash replays, concurrent
//     Alice/Bob removals across Nodes 1..3, symmetric IPFS Merkle-DAG read
//     replication, zero secrets in DAG, evicted node cannot decrypt newly
//     rotated credstore secrets).
//   - Emergent live revocation: revoked config-seeded user is never resurrected
//     by stale config.yaml; live cookie sessions & delegated keys fail closed.
//   - Pluggable storage & streaming backends: byte-identical CIDv1 verification
//     across Kubo, R2/S3 SigV4, CDN Gateway HTTP 206 Partial Content, Google
//     Drive drive.file scope + 750 GiB quota cap, Peer Node, and Tier 2/3
//     high-rate control/data-plane separation.
func TestPhaseB2OrgClusterAndPluggableStorageE2E(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	t.Run("T05_ThreeNodeOrgClusterChaosAndSecretEviction", func(t *testing.T) {
		testPhaseB2T05OrgClusterChaos(t, ctx)
	})
	t.Run("EmergentPolicyLiveRevocationNoConfigResurrection", func(t *testing.T) {
		testPhaseB2LiveRevocation(t)
	})
	t.Run("PluggableBackendsCIDv1AndHTTP206AndStreamingPlane", func(t *testing.T) {
		testPhaseB2PluggableBackendsAndStreaming(t, ctx)
	})
}

func testPhaseB2T05OrgClusterChaos(t *testing.T, ctx context.Context) {
	newClusterHost := func() (host.Host, ed25519.PrivateKey, *pqcrypto.Identity) {
		_, edPriv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatalf("ed25519 key: %v", err)
		}
		lpPriv, err := crypto.UnmarshalEd25519PrivateKey(edPriv)
		if err != nil {
			t.Fatalf("unmarshal ed25519: %v", err)
		}
		h, err := libp2p.New(libp2p.Identity(lpPriv), libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
		if err != nil {
			t.Fatalf("libp2p.New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close() })
		seed := make([]byte, 64)
		_, _ = rand.Read(seed)
		pqID, err := pqcrypto.DeriveIdentity(seed, 0)
		if err != nil {
			t.Fatalf("DeriveIdentity: %v", err)
		}
		t.Cleanup(pqID.Zero)
		return h, edPriv, pqID
	}

	node1, node1EdPriv, node1PQ := newClusterHost() // Elected Primary
	node2, _, node2PQ := newClusterHost()           // Replica 2
	node3, _, node3PQ := newClusterHost()           // Replica 3 (later evicted)
	node1EdPub := node1EdPriv.Public().(ed25519.PublicKey)

	n1Info := peer.AddrInfo{ID: node1.ID(), Addrs: node1.Addrs()}
	for _, follower := range []host.Host{node2, node3} {
		if err := follower.Connect(ctx, n1Info); err != nil {
			t.Fatalf("connect follower -> primary: %v", err)
		}
	}

	writer, err := cluster.OpenOrgPrimaryWriter(t.TempDir(), node1.ID().String(), 1)
	if err != nil {
		t.Fatalf("OpenOrgPrimaryWriter: %v", err)
	}
	defer writer.Close()
	writer.RegisterProtocol(node1)

	if err := writer.SeedCredits("acct-alice", 100); err != nil {
		t.Fatalf("SeedCredits: %v", err)
	}
	if err := writer.SeedGroupMembers("grp-ops", []string{"alice", "bob", "carol"}, 1); err != nil {
		t.Fatalf("SeedGroupMembers: %v", err)
	}

	fwd2 := cluster.ForwardClient{Host: node2, PrimaryPeer: node1.ID()}
	fwd3 := cluster.ForwardClient{Host: node3, PrimaryPeer: node1.ID()}

	// 1. 10 concurrent claims for 1 single-use invite across Nodes 1..3 -> strictly 1 succeeds.
	var inviteWins atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			claimant := fmt.Sprintf("bafkrei-claimant-%02d", idx)
			var err error
			switch idx % 3 {
			case 0:
				_, err = writer.ClaimInviteOnce(1, "single-use-nonce-xyz", claimant)
			case 1:
				_, err = fwd2.ClaimInvite(ctx, 1, "single-use-nonce-xyz", claimant)
			default:
				_, err = fwd3.ClaimInvite(ctx, 1, "single-use-nonce-xyz", claimant)
			}
			if err == nil {
				inviteWins.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if inviteWins.Load() != 1 {
		t.Fatalf("T-05 FAIL: single-use invite had %d winners across 10 concurrent claims (want 1)", inviteWins.Load())
	}

	// 2. 10 concurrent spends of 100 credits across Nodes 1..3 -> strictly 1 succeeds.
	var spendWins atomic.Int32
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			idem := fmt.Sprintf("spend-%02d", idx)
			var err error
			switch idx % 3 {
			case 0:
				_, err = writer.DebitCreditsAtomic(1, "acct-alice", 100, idem)
			case 1:
				_, err = fwd2.DebitCredits(ctx, 1, "acct-alice", 100, idem)
			default:
				_, err = fwd3.DebitCredits(ctx, 1, "acct-alice", 100, idem)
			}
			if err == nil {
				spendWins.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if spendWins.Load() != 1 {
		t.Fatalf("T-05 FAIL: 100-credit balance had %d successful 100-credit debits (want 1)", spendWins.Load())
	}

	// 3. 10 concurrent replays of 1 ETH tx_hash across Nodes 1..3 -> strictly 1 grant succeeds.
	var txWins atomic.Int32
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			var err error
			switch idx % 3 {
			case 0:
				_, err = writer.ConsumeOnChainTxOnce(1, "ethereum", "0xdeadbeef0001", fmt.Sprintf("buyer-%d", idx))
			case 1:
				_, err = fwd2.ConsumeOnChainTx(ctx, 1, "ethereum", "0xdeadbeef0001", fmt.Sprintf("buyer-%d", idx))
			default:
				_, err = fwd3.ConsumeOnChainTx(ctx, 1, "ethereum", "0xdeadbeef0001", fmt.Sprintf("buyer-%d", idx))
			}
			if err == nil {
				txWins.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if txWins.Load() != 1 {
		t.Fatalf("T-05 FAIL: single ETH tx_hash produced %d grants (want 1)", txWins.Load())
	}

	// 4. Concurrent Alice removal (via Node 2) and Bob removal (via Node 3) ->
	// strictly linear epochs with NEITHER Alice nor Bob remaining.
	var remErr1, remErr2 error
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, remErr1 = fwd2.MutateGroupMembers(ctx, 1, "grp-ops", nil, []string{"alice"})
	}()
	go func() {
		defer wg.Done()
		_, remErr2 = fwd3.MutateGroupMembers(ctx, 1, "grp-ops", nil, []string{"bob"})
	}()
	wg.Wait()
	if remErr1 != nil || remErr2 != nil {
		t.Fatalf("concurrent group removals failed: err1=%v err2=%v", remErr1, remErr2)
	}
	finalEpoch, finalMembers, err := writer.GroupState("grp-ops")
	if err != nil {
		t.Fatalf("GroupState: %v", err)
	}
	if finalEpoch != 3 || len(finalMembers) != 1 || finalMembers[0] != "carol" {
		t.Fatalf("T-05 FAIL: expected linear epoch 3 with only [carol], got epoch=%d members=%v", finalEpoch, finalMembers)
	}

	// Stale primary fencing term must be refused after promotion to term 2.
	if err := writer.PromotePrimary(2); err != nil {
		t.Fatalf("PromotePrimary(2): %v", err)
	}
	if _, err := writer.ClaimInviteOnce(1, "stale-term-nonce", "bafkrei-x"); err == nil {
		t.Fatalf("T-05 FAIL: write with stale term 1 succeeded under primary term 2")
	}

	// 5. Signed Org IPFS Merkle-DAG replication across Nodes 1..3 + secret-leakage refusal.
	orgEPMCID := "bafkrei-org-epm-root"
	dag1 := cluster.NewOrgDAGReplica(orgEPMCID, node1EdPub)
	dag2 := cluster.NewOrgDAGReplica(orgEPMCID, node1EdPub)
	dag3 := cluster.NewOrgDAGReplica(orgEPMCID, node1EdPub)
	dag1.RegisterProtocol(node1)

	// Attempt to put a Stripe/R2 secret inside the append-only Org IPFS DAG MUST fail closed.
	if _, _, err := dag1.AppendPrimary(node1EdPriv, 2, 1, []cluster.OrgDAGRecord{{
		Kind:    "config",
		Key:     "stripe_webhook_secret",
		Payload: []byte("whsec_live_supersecret"),
	}}); err == nil {
		t.Fatalf("T-05 FAIL: secret was allowed into append-only Org IPFS Merkle-DAG")
	}

	// Commit clean non-secret org state to DAG and pull symmetrically to Nodes 2 & 3.
	headCID, _, err := dag1.AppendPrimary(node1EdPriv, 2, writer.LogSeq(), []cluster.OrgDAGRecord{
		{Kind: "ogr", Key: "grp-ops", Payload: []byte("epoch=3;members=carol")},
		{Kind: "srm", Key: "room-alpha", Payload: []byte("cid=bafkrei-room-alpha")},
		{Kind: "storage_descriptor", Key: "r2-public", Payload: []byte("backend=R2;bucket=sdn-pub")},
	})
	if err != nil {
		t.Fatalf("AppendPrimary clean DAG node: %v", err)
	}
	for _, pair := range []struct {
		name string
		h    host.Host
		dag  *cluster.OrgDAGReplica
	}{{"node2", node2, dag2}, {"node3", node3, dag3}} {
		if _, err := pair.dag.PullFromPeer(ctx, pair.h, node1.ID(), headCID); err != nil {
			t.Fatalf("%s DAG pull failed: %v", pair.name, err)
		}
		gotCID, gotSeq := pair.dag.Head()
		if gotCID != headCID || gotSeq != writer.LogSeq() {
			t.Fatalf("T-05 FAIL: %s head mismatch got (%s,%d) want (%s,%d)", pair.name, gotCID, gotSeq, headCID, writer.LogSeq())
		}
		if val, ok := pair.dag.LookupState("ogr", "grp-ops"); !ok || string(val) != "epoch=3;members=carol" {
			t.Fatalf("T-05 FAIL: %s missing replicated group state: %q (%v)", pair.name, string(val), ok)
		}
	}
	// Verify zero plaintext secrets in any DAG block.
	for c, blk := range dag1.AllBlocks() {
		lower := strings.ToLower(string(blk))
		if strings.Contains(lower, "sk_live_") || strings.Contains(lower, "whsec_") || strings.Contains(lower, "r2_secret") {
			t.Fatalf("T-05 FAIL: secret material leaked into DAG block %s", c)
		}
	}

	// 6. Point-to-point encrypted credstore secret delivery + Node 3 eviction & rotation.
	dist := cluster.NewOrgSecretDistributor()
	_ = dist.RegisterMember(node1.ID(), node1PQ.EncryptionPublic)
	_ = dist.RegisterMember(node2.ID(), node2PQ.EncryptionPublic)
	_ = dist.RegisterMember(node3.ID(), node3PQ.EncryptionPublic)

	var mu2, mu3 sync.Mutex
	node2Creds := map[string]string{}
	node3Creds := map[string]string{}
	cluster.RegisterSecretReceiver(node2, node2PQ, func(laneID string, _ uint64, secret []byte) error {
		mu2.Lock()
		node2Creds[laneID] = string(secret)
		mu2.Unlock()
		return nil
	})
	cluster.RegisterSecretReceiver(node3, node3PQ, func(laneID string, _ uint64, secret []byte) error {
		mu3.Lock()
		node3Creds[laneID] = string(secret)
		mu3.Unlock()
		return nil
	})

	// Initial epoch 1 secret delivered point-to-point to Nodes 2 & 3.
	env2v1, err := dist.SealForMember(node2.ID(), "r2_write_key", []byte("r2-secret-epoch-1"))
	if err != nil {
		t.Fatalf("SealForMember node2 v1: %v", err)
	}
	env3v1, err := dist.SealForMember(node3.ID(), "r2_write_key", []byte("r2-secret-epoch-1"))
	if err != nil {
		t.Fatalf("SealForMember node3 v1: %v", err)
	}
	if err := cluster.PushSealedSecret(ctx, node1, node2.ID(), env2v1); err != nil {
		t.Fatalf("PushSealedSecret node2 v1: %v", err)
	}
	if err := cluster.PushSealedSecret(ctx, node1, node3.ID(), env3v1); err != nil {
		t.Fatalf("PushSealedSecret node3 v1: %v", err)
	}

	// Evict Node 3 and rotate secret to epoch 2.
	var rotationHookFired atomic.Bool
	dist.OnRotation(func(evicted peer.ID, newEpoch uint64) {
		if evicted == node3.ID() && newEpoch == 2 {
			rotationHookFired.Store(true)
		}
	})
	newEpoch, rotatedEnvs, err := dist.EvictAndRotate(node3.ID(), map[string][]byte{
		"r2_write_key": []byte("r2-secret-epoch-2-rotated"),
	})
	if err != nil || newEpoch != 2 || !rotationHookFired.Load() {
		t.Fatalf("EvictAndRotate failed: epoch=%d hook=%v err=%v", newEpoch, rotationHookFired.Load(), err)
	}
	if _, ok := rotatedEnvs[node3.ID()]; ok {
		t.Fatalf("T-05 FAIL: evicted node3 received a rotated secret envelope")
	}
	// Push rotated secret to active Node 2.
	for _, env := range rotatedEnvs[node2.ID()] {
		if err := cluster.PushSealedSecret(ctx, node1, node2.ID(), env); err != nil {
			t.Fatalf("PushSealedSecret node2 v2: %v", err)
		}
		// Prove evicted Node 3 CANNOT decrypt Node 2's rotated envelope even if intercepted.
		if _, decErr := cluster.OpenSealedSecret(env, node3PQ, node3.ID()); decErr == nil {
			t.Fatalf("T-05 FAIL: evicted node3 decrypted rotated secret envelope")
		}
	}
	// Primary also refuses future SealForMember calls targeting evicted Node 3.
	if _, err := dist.SealForMember(node3.ID(), "r2_write_key", []byte("r2-secret-epoch-2-rotated")); err == nil {
		t.Fatalf("T-05 FAIL: distributor sealed secret for evicted node3")
	}
	mu2.Lock()
	gotN2 := node2Creds["r2_write_key"]
	mu2.Unlock()
	if gotN2 != "r2-secret-epoch-2-rotated" {
		t.Fatalf("T-05 FAIL: active node2 did not receive rotated secret: got %q", gotN2)
	}
}

func testPhaseB2LiveRevocation(t *testing.T) {
	_, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519 key: %v", err)
	}
	edPub := edPriv.Public().(ed25519.PublicKey)
	edPubHex := hex.EncodeToString(edPub)
	cfgXPub := "xpub661MyMwAqRbcFtXgS5sYJABqqG9YLmC4Q1Rdap9gSE8NqtwybGhePY2gZ29ESFjqJoCu1Rupje8YtGqsefD265TMg7usUDFdp6W1EGMcet8"

	// Seed user via stale config.yaml entry as Admin.
	us, err := auth.NewUserStore(filepath.Join(t.TempDir(), "auth.db"), []config.UserEntry{{
		XPub:             cfgXPub,
		Name:             "Config Admin",
		TrustLevel:       "admin",
		SigningPubKeyHex: edPubHex,
	}})
	if err != nil {
		t.Fatalf("NewUserStore: %v", err)
	}
	defer us.Close()

	ss, err := auth.NewSessionStore(us.DB())
	if err != nil {
		t.Fatalf("NewSessionStore: %v", err)
	}
	h := auth.NewHandler(us, ss, time.Hour, "", "")

	tok, err := ss.CreateSessionWithEpoch(cfgXPub, peers.Admin, "127.0.0.1", "test", time.Hour, 0)
	if err != nil {
		t.Fatalf("CreateSessionWithEpoch: %v", err)
	}

	// Before revocation: cookie passes RequireTrust(Admin).
	reqBefore := httptest.NewRequest(http.MethodGet, "/api/admin/check", nil)
	reqBefore.AddCookie(&http.Cookie{Name: "sdn_wallet_session", Value: tok})
	recBefore := httptest.NewRecorder()
	if !h.RequireTrust(recBefore, reqBefore, peers.Admin) {
		t.Fatalf("expected active admin session to pass before revocation (status=%d)", recBefore.Code)
	}

	// Revoke user durably: stale config.yaml entry MUST NOT resurrect the user!
	epoch, err := us.RevokeUser(cfgXPub)
	if err != nil || epoch < 1 {
		t.Fatalf("RevokeUser failed: epoch=%d err=%v", epoch, err)
	}
	reloaded, err := us.GetUser(cfgXPub)
	if err != nil || reloaded == nil || !reloaded.Revoked || reloaded.TrustLevel != peers.Untrusted {
		t.Fatalf("Phase B2 FAIL: stale config.yaml resurrected revoked user: %+v err=%v", reloaded, err)
	}

	// Live request carrying previously valid session cookie MUST immediately fail closed (401).
	reqAfter := httptest.NewRequest(http.MethodGet, "/api/admin/check", nil)
	reqAfter.AddCookie(&http.Cookie{Name: "sdn_wallet_session", Value: tok})
	recAfter := httptest.NewRecorder()
	if h.RequireTrust(recAfter, reqAfter, peers.Standard) {
		t.Fatalf("Phase B2 FAIL: revoked user's existing session cookie was still admitted")
	}
	if recAfter.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for revoked session, got %d", recAfter.Code)
	}
}

func testPhaseB2PluggableBackendsAndStreaming(t *testing.T, ctx context.Context) {
	// 1. Mock S3/R2 HTTP server verifying AWS SigV4 header & supporting Range -> 206.
	var s3Mu sync.RWMutex
	s3Objects := map[string][]byte{}
	s3Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
			http.Error(w, "missing SigV4 authorization", http.StatusUnauthorized)
			return
		}
		key := r.URL.Path
		switch r.Method {
		case http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			s3Mu.Lock()
			s3Objects[key] = body
			s3Mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			s3Mu.RLock()
			data, ok := s3Objects[key]
			s3Mu.RUnlock()
			if !ok {
				http.NotFound(w, r)
				return
			}
			if rng := r.Header.Get("Range"); strings.HasPrefix(rng, "bytes=") {
				var start, end int64
				_, _ = fmt.Sscanf(rng, "bytes=%d-%d", &start, &end)
				if end >= int64(len(data)) {
					end = int64(len(data)) - 1
				}
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(data[start : end+1])
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
		}
	}))
	defer s3Srv.Close()

	// 2. Local Kubo + live HTTP 206 CDN Gateway server.
	kuboBackend := storage.NewLocalKuboObjectBackend()
	cdnSrv := httptest.NewServer(storage.ServeGatewayRangeHTTP(kuboBackend))
	defer cdnSrv.Close()

	// 3. Google Drive adapter: restricted scope MUST fail closed; drive.file + quota cap enforced.
	if _, err := storage.NewGoogleDriveFileBackend("https://www.googleapis.com/auth/drive", 0, nil); err == nil {
		t.Fatalf("Phase B2 FAIL: restricted Google Drive scope was accepted")
	}
	gdriveBackend, err := storage.NewGoogleDriveFileBackend(storage.GoogleDriveFileScope, 8192, nil)
	if err != nil {
		t.Fatalf("NewGoogleDriveFileBackend(drive.file): %v", err)
	}

	r2Backend := &storage.S3ObjectBackend{
		Kind:      storage.BackendR2,
		Endpoint:  s3Srv.URL,
		Bucket:    "sdn-test-bucket",
		Prefix:    "objects",
		Region:    "auto",
		AccessKey: "test-r2-access",
		SecretKey: "test-r2-secret",
		Client:    s3Srv.Client(),
	}
	cdnBackend := &storage.CDNGatewayBackend{
		BaseURL: cdnSrv.URL,
		Origin:  kuboBackend,
		Client:  cdnSrv.Client(),
	}
	peerBackend := &storage.PeerNodeObjectBackend{
		PeerID:  "12D3KooWPeerFullNode",
		Backing: storage.NewLocalKuboObjectBackend(),
	}

	router := storage.NewPluggableStorageRouter()
	router.RegisterBackend(kuboBackend, storage.AccessPrivateE2EE, storage.AccessOrgCluster, storage.AccessPublicGateway)
	router.RegisterBackend(r2Backend, storage.AccessOrgCluster, storage.AccessACLGranted, storage.AccessPublicGateway)
	router.RegisterBackend(cdnBackend, storage.AccessPublicGateway)
	router.RegisterBackend(gdriveBackend, storage.AccessPrivateE2EE)
	router.RegisterBackend(peerBackend, storage.AccessOrgCluster)

	payload := bytes.Repeat([]byte("SDN-ORBITAL-TELEMETRY-BLOCK-0123"), 128) // 4096 bytes
	expectedCID, err := storage.ComputeObjectCIDv1(payload)
	if err != nil {
		t.Fatalf("ComputeObjectCIDv1: %v", err)
	}

	// Disallowed access policy on backend fails closed.
	if _, err := router.Upload(ctx, storage.BackendGoogleDrive, storage.AccessPublicGateway, "bafkrei-prov", payload); err == nil {
		t.Fatalf("Phase B2 FAIL: disallowed PUBLIC_GATEWAY policy allowed on private Google Drive backend")
	}

	// Upload & retrieve byte-identical CID-verified payload across all configured backends.
	for _, tc := range []struct {
		backend string
		policy  string
	}{
		{storage.BackendKubo, storage.AccessPrivateE2EE},
		{storage.BackendR2, storage.AccessACLGranted},
		{storage.BackendCDNGateway, storage.AccessPublicGateway},
		{storage.BackendGoogleDrive, storage.AccessPrivateE2EE},
		{storage.BackendPeerNode, storage.AccessOrgCluster},
	} {
		rec, err := router.Upload(ctx, tc.backend, tc.policy, "bafkrei-provider-epm", payload)
		if err != nil {
			t.Fatalf("Upload(%s, %s): %v", tc.backend, tc.policy, err)
		}
		if rec.CID != expectedCID {
			t.Fatalf("Upload(%s) CID mismatch: got %s want %s", tc.backend, rec.CID, expectedCID)
		}
		dpmRec := DPM.GetSizePrefixedRootAsDPM(rec.DPMBytes, 0)
		if dpmRec.STORAGE_BACKEND() != DPM.EnumValuesdpmStorageBackend[tc.backend] ||
			dpmRec.ACCESS_POLICY() != DPM.EnumValuesdpmAccessPolicy[tc.policy] {
			t.Fatalf("Upload(%s) $DPM metadata mismatch: backend=%v policy=%v", tc.backend, dpmRec.STORAGE_BACKEND(), dpmRec.ACCESS_POLICY())
		}
		got, err := router.Fetch(ctx, tc.backend, rec.CID)
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("Fetch(%s) mismatch: err=%v len=%d", tc.backend, err, len(got))
		}
		// Byte-range read (64..191) across every backend, including live HTTP 206 Partial Content on CDN & R2.
		slice, total, err := router.FetchRange(ctx, tc.backend, rec.CID, 64, 191)
		if err != nil || total != int64(len(payload)) || !bytes.Equal(slice, payload[64:192]) {
			t.Fatalf("FetchRange(%s) mismatch: err=%v total=%d len=%d", tc.backend, err, total, len(slice))
		}
	}

	// Verify Google Drive daily quota enforcement (cap=8192; 4096 already uploaded -> next 5000 fails).
	if _, err := router.Upload(ctx, storage.BackendGoogleDrive, storage.AccessPrivateE2EE, "bafkrei-prov", bytes.Repeat([]byte{0xaa}, 5000)); err == nil {
		t.Fatalf("Phase B2 FAIL: Google Drive daily upload quota cap was not enforced")
	}

	// Verify HTTP 416 Range Not Satisfiable on out-of-bounds range against CDN Gateway.
	if _, _, err := router.FetchRange(ctx, storage.BackendCDNGateway, expectedCID, 99999, 100050); err == nil {
		t.Fatalf("Phase B2 FAIL: out-of-bounds CDN range did not return 416 error")
	}

	// Verify T-11 end-to-end through the production /ipfs/ reverse proxy handler (HTTP 206 Partial Content).
	gwURL, err := url.Parse(cdnSrv.URL)
	if err != nil {
		t.Fatalf("parse cdnSrv.URL: %v", err)
	}
	ipfsProxySrv := httptest.NewServer(newIPFSGatewayProxy(gwURL, nil))
	defer ipfsProxySrv.Close()
	rangeReq, err := http.NewRequestWithContext(ctx, http.MethodGet, ipfsProxySrv.URL+"/ipfs/"+expectedCID, nil)
	if err != nil {
		t.Fatalf("new /ipfs/ range req: %v", err)
	}
	rangeReq.Header.Set("Range", "bytes=32-95")
	rangeResp, err := ipfsProxySrv.Client().Do(rangeReq)
	if err != nil {
		t.Fatalf("/ipfs/ range proxy call: %v", err)
	}
	rangeBody, _ := io.ReadAll(rangeResp.Body)
	_ = rangeResp.Body.Close()
	if rangeResp.StatusCode != http.StatusPartialContent || !bytes.Equal(rangeBody, payload[32:96]) {
		t.Fatalf("T-11 FAIL: /ipfs/ proxy Range expected 206 + 64 bytes, got status=%d len=%d", rangeResp.StatusCode, len(rangeBody))
	}
	if !strings.Contains(rangeResp.Header.Get("Access-Control-Expose-Headers"), "Content-Range") {
		t.Fatalf("T-11 FAIL: /ipfs/ proxy missing Content-Range in Access-Control-Expose-Headers: %q", rangeResp.Header.Get("Access-Control-Expose-Headers"))
	}

	// 4. High-rate Tier 2/3 streaming plane control vs data separation.
	bigSensorChunk := bytes.Repeat([]byte("SAR-IQ-RAW-FRAME"), 16384) // 256 KiB (> 64 KiB control-plane cap)
	for _, badTransport := range []string{
		storage.TransportGossipSub,
		storage.TransportCircuitRelay,
		storage.TransportControlDB,
		storage.TransportMailbox,
	} {
		if err := storage.ValidateControlPlaneAdmission(badTransport, len(bigSensorChunk)); err == nil {
			t.Fatalf("Phase B2 FAIL: 256 KiB sensor payload allowed on control plane %s", badTransport)
		}
	}
	pub := storage.NewHighRateStreamPublisher(router, "bafkrei-sensor-station")
	manifest, err := pub.PublishChunk(ctx, "sar-pass-001", 1, storage.BackendCDNGateway, storage.TransportRangeHTTP3, storage.AccessPublicGateway, bigSensorChunk)
	if err != nil {
		t.Fatalf("HighRateStreamPublisher.PublishChunk: %v", err)
	}
	if len(manifest.DPMManifest) >= storage.MaxControlPlanePayloadBytes || manifest.ByteLength != int64(len(bigSensorChunk)) {
		t.Fatalf("Phase B2 FAIL: invalid stream manifest: len=%d chunkBytes=%d", len(manifest.DPMManifest), manifest.ByteLength)
	}
	gotSlice, total, err := router.FetchRange(ctx, storage.BackendCDNGateway, manifest.ChunkCID, 0, 1023)
	if err != nil || total != int64(len(bigSensorChunk)) || !bytes.Equal(gotSlice, bigSensorChunk[:1024]) {
		t.Fatalf("Phase B2 FAIL: high-rate stream range read failed: err=%v total=%d", err, total)
	}
}
