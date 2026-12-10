package main

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ipfs/go-cid"
	libp2p "github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	mh "github.com/multiformats/go-multihash"

	"github.com/spacedatanetwork/sdn-server/internal/accessgate"
	"github.com/spacedatanetwork/sdn-server/internal/auth"
	"github.com/spacedatanetwork/sdn-server/internal/license"
	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
	"github.com/spacedatanetwork/sdn-server/internal/tlsmgr"
)

type fakeOpenGrantSource struct {
	peerID    peer.ID
	grantSeed []byte
	reg       *license.PluginRegistry
}

func (f fakeOpenGrantSource) PeerID() peer.ID                         { return f.peerID }
func (f fakeOpenGrantSource) GrantSigningKey() []byte                 { return f.grantSeed }
func (f fakeOpenGrantSource) PluginRegistry() *license.PluginRegistry { return f.reg }

// TestCloudflareSubdomainArtifactCachingE2E verifies the end-to-end HTTP stack
// (adminSecurityMiddleware + serveAdminMuxRequest + siteGateway + artifacts +
// provider descriptor + listings + IPFS proxy) under the canonical
// <peer-label>.spacedatanetwork.org subdomain scheme (stack #1810).
func TestCloudflareSubdomainArtifactCachingE2E(t *testing.T) {
	t.Parallel()

	privKey, _, err := crypto.GenerateSecp256k1Key(bytes.NewReader(bytes.Repeat([]byte{0x42}, 64)))
	if err != nil {
		t.Fatalf("GenerateSecp256k1Key: %v", err)
	}
	h, err := libp2p.New(libp2p.NoListenAddrs, libp2p.Identity(privKey))
	if err != nil {
		t.Fatalf("libp2p.New: %v", err)
	}
	defer h.Close()
	peerID := h.ID()
	peerHost := strings.TrimPrefix(nodeSiteURL(peerID), "https://")
	grantSeed := bytes.Repeat([]byte{0x37}, pqcrypto.MLDSASeedSize)
	grantPub, err := pqcrypto.MLDSA65PublicKey(grantSeed)
	if err != nil {
		t.Fatalf("MLDSA65PublicKey: %v", err)
	}
	grantPubHex := hex.EncodeToString(grantPub)

	// Build a real plugin registry with one open core module and one paid
	// allowlist module, each with its own 96-byte hybrid bundle key.
	root := t.TempDir()
	openKey := bytes.Repeat([]byte{0xaa}, pqcrypto.HybridSeedSize)
	paidKey := bytes.Repeat([]byte{0xbb}, pqcrypto.HybridSeedSize)
	const openVer = "1.147.0-core.20261207T200000Z"
	const paidVer = "1.0.0"

	if err := os.WriteFile(filepath.Join(root, "core.enc"), []byte("encrypted-core-payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "core.key"), []byte(base64.RawStdEncoding.EncodeToString(openKey)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "paid.enc"), []byte("encrypted-paid-payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "paid.key"), []byte(base64.RawStdEncoding.EncodeToString(paidKey)), 0o600); err != nil {
		t.Fatal(err)
	}

	catalogBytes, err := json.Marshal(license.PluginCatalogFile{
		Plugins: []license.PluginCatalogEntry{
			{
				ID:            "com.orbpro.wasm-engine",
				Version:       openVer,
				EncryptedPath: "core.enc",
				KeyPath:       "core.key",
				GrantPolicy:   license.GrantPolicyOpen,
			},
			{
				ID:            "com.orbpro.rf-link",
				Version:       paidVer,
				EncryptedPath: "paid.enc",
				KeyPath:       "paid.key",
				GrantPolicy:   license.GrantPolicyAllowlist,
				AllowedXpubs:  []string{"xpub6ExampleEntitledKey"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "catalog.json"), catalogBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	policyBytes, err := json.Marshal(license.GrantPolicyConfig{
		DefaultPolicy: license.GrantPolicyAllowlist,
		Modules: []license.GrantPolicyRule{
			{Match: "com.orbpro.wasm-engine", Policy: license.GrantPolicyOpen},
			{Match: "com.orbpro.rf-*", Policy: license.GrantPolicyAllowlist},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, license.GrantPolicyFileName), policyBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	reg, err := license.LoadPluginRegistry(root)
	if err != nil {
		t.Fatalf("LoadPluginRegistry: %v", err)
	}

	// Fake Kubo gateway holding one valid CID and refusing another with 412.
	heldDigest, err := mh.Sum([]byte("held-glb-model-bytes"), mh.SHA2_256, -1)
	if err != nil {
		t.Fatal(err)
	}
	heldCID := cid.NewCidV1(cid.Raw, heldDigest).String()
	missingDigest, err := mh.Sum([]byte("missing-block"), mh.SHA2_256, -1)
	if err != nil {
		t.Fatal(err)
	}
	missingCID := cid.NewCidV1(cid.Raw, missingDigest).String()

	kubo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cache-Control") != onlyIfCached {
			t.Errorf("kubo expected %s, got %q", onlyIfCached, r.Header.Get("Cache-Control"))
		}
		if r.URL.Path == "/ipfs/"+heldCID {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Vary", "Origin, Accept-Encoding")
			w.Header().Set("ETag", `"`+heldCID+`"`)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("held-glb-model-bytes"))
			return
		}
		w.WriteHeader(http.StatusPreconditionFailed)
	}))
	defer kubo.Close()

	kuboURL, err := url.Parse(kubo.URL)
	if err != nil {
		t.Fatal(err)
	}
	ipfsProxy := newIPFSGatewayProxy(kuboURL)

	openSrc := fakeOpenGrantSource{peerID: peerID, grantSeed: grantSeed, reg: reg}
	descSrc := fakeProviderDescriptorSource{host: h, peer: peerID, grantVerifierHex: grantPubHex}

	policy, err := accessgate.New(accessgate.DefaultPublic, nil, nil)
	if err != nil {
		t.Fatalf("accessgate.New: %v", err)
	}
	publicCheck := func(method, path string) bool {
		return policy.Public(method, path) || isPublicAPIRequest(method, path)
	}

	mux := http.NewServeMux()
	mux.Handle("/ipfs/", ipfsProxy)
	mux.Handle("/artifacts/", newArtifactsHandler(openSrc, ipfsProxy))
	mux.HandleFunc("/api/module-delivery/provider", handleProviderDescriptor(descSrc))
	mux.HandleFunc("/api/module-delivery/listings", handleModuleDeliveryListings(reg))

	wall := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveAdminMuxRequest(w, r, mux, true, false, &auth.Handler{}, publicCheck, nil, false)
	})
	secured := adminSecurityMiddleware(wall, tlsmgr.ModeDisabled, publicCheck)
	gw := &siteGateway{self: peerID}
	handler := gw.wrap(secured)

	// 1. Open core grant under <peer-label>.spacedatanetwork.org/artifacts/open-grant/<id>/<ver>.bin
	openPath := "/artifacts/open-grant/com.orbpro.wasm-engine/" + openVer + ".bin"
	req := httptest.NewRequest(http.MethodGet, "https://"+peerHost+openPath, nil)
	req.Host = peerHost
	req.Header.Set("Origin", "https://spaceaware.io")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("open grant status = %d body=%q, want 200", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != immutableArtifactCache {
		t.Fatalf("open grant Cache-Control = %q, want %q", got, immutableArtifactCache)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("open grant ACAO = %q, want *", got)
	}
	if got := rec.Header().Get("Cross-Origin-Resource-Policy"); got != "cross-origin" {
		t.Fatalf("open grant CORP = %q, want cross-origin", got)
	}
	if got := strings.ToLower(strings.Join(rec.Header().Values("Vary"), ",")); strings.Contains(got, "origin") {
		t.Fatalf("open grant Vary = %q must not contain Origin", got)
	}
	etag := rec.Header().Get("ETag")
	if !strings.HasPrefix(etag, `"og-`) {
		t.Fatalf("open grant ETag = %q, want strong og- tag", etag)
	}

	var parsed openGrantResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("decode open grant JSON: %v", err)
	}
	if parsed.Schema != openGrantSchemaV1 || parsed.ProviderPeerID != peerID.String() ||
		parsed.GrantVerifierPublicKey != grantPubHex || parsed.ModuleID != "com.orbpro.wasm-engine" ||
		parsed.ModuleVersion != openVer || parsed.KeyID != "com.orbpro.wasm-engine:"+openVer ||
		parsed.ContentKeyHex != hex.EncodeToString(openKey) || parsed.SignatureAlgorithm != pqcrypto.AlgMLDSA65 {
		t.Fatalf("unexpected open grant payload: %+v", parsed)
	}
	stmt := openGrantCanonicalStatement(
		parsed.ProviderPeerID, parsed.GrantVerifierPublicKey, parsed.ModuleID, parsed.ModuleVersion,
		parsed.KeyID, parsed.BundleSHA256, parsed.SizeBytes, parsed.ContentKeyHex,
	)
	sigBytes, err := hex.DecodeString(parsed.SignatureHex)
	if err != nil {
		t.Fatalf("decode signatureHex: %v", err)
	}
	if err := pqcrypto.MLDSA65Verify(grantPub, []byte(stmt), sigBytes); err != nil {
		t.Fatalf("MLDSA65Verify open grant failed: %v", err)
	}

	// Conditional 304 + HEAD support
	req304 := httptest.NewRequest(http.MethodGet, "https://"+peerHost+openPath, nil)
	req304.Host = peerHost
	req304.Header.Set("If-None-Match", etag)
	rec304 := httptest.NewRecorder()
	handler.ServeHTTP(rec304, req304)
	if rec304.Code != http.StatusNotModified {
		t.Fatalf("If-None-Match status = %d, want 304", rec304.Code)
	}

	// 2. Paid/allowlist module MUST be refused 403 no-store with zero key leakage
	paidReq := httptest.NewRequest(http.MethodGet, "https://"+peerHost+"/artifacts/open-grant/com.orbpro.rf-link/"+paidVer+".bin", nil)
	paidReq.Host = peerHost
	paidReq.Header.Set("Origin", "https://spaceaware.io")
	paidRec := httptest.NewRecorder()
	handler.ServeHTTP(paidRec, paidReq)
	if paidRec.Code != http.StatusForbidden {
		t.Fatalf("paid module open-grant status = %d, want 403", paidRec.Code)
	}
	if got := paidRec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("paid module refusal Cache-Control = %q, want no-store", got)
	}
	if strings.Contains(paidRec.Body.String(), hex.EncodeToString(paidKey)) {
		t.Fatalf("paid module refusal leaked key material")
	}

	// 3. Immutable CID .bin artifact under <peer-label>.spacedatanetwork.org/artifacts/<cid>.bin
	cidReq := httptest.NewRequest(http.MethodGet, "https://"+peerHost+"/artifacts/"+heldCID+".bin", nil)
	cidReq.Host = peerHost
	cidReq.Header.Set("Origin", "https://spaceaware.io")
	cidRec := httptest.NewRecorder()
	handler.ServeHTTP(cidRec, cidReq)
	if cidRec.Code != http.StatusOK || cidRec.Body.String() != "held-glb-model-bytes" {
		t.Fatalf("CID artifact status=%d body=%q", cidRec.Code, cidRec.Body.String())
	}
	if got := cidRec.Header().Get("Cache-Control"); got != immutableArtifactCache {
		t.Fatalf("CID artifact Cache-Control = %q, want %q", got, immutableArtifactCache)
	}
	if got := cidRec.Header().Get("Cross-Origin-Resource-Policy"); got != "cross-origin" {
		t.Fatalf("CID artifact CORP = %q, want cross-origin", got)
	}
	if got := strings.ToLower(strings.Join(cidRec.Header().Values("Vary"), ",")); strings.Contains(got, "origin") {
		t.Fatalf("CID artifact Vary = %q must not contain Origin", got)
	}

	// Missing CID returns 404 no-store
	missReq := httptest.NewRequest(http.MethodGet, "https://"+peerHost+"/artifacts/"+missingCID+".bin", nil)
	missReq.Host = peerHost
	missRec := httptest.NewRecorder()
	handler.ServeHTTP(missRec, missReq)
	if missRec.Code != http.StatusNotFound || missRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("missing CID status=%d cc=%q, want 404 no-store", missRec.Code, missRec.Header().Get("Cache-Control"))
	}

	// 4. Provider descriptor & listings carry stale-if-error + strong ETag + CORP + no Vary: Origin
	for _, ep := range []string{"/api/module-delivery/provider", "/api/module-delivery/listings"} {
		r := httptest.NewRequest(http.MethodGet, "https://"+peerHost+ep, nil)
		r.Host = peerHost
		r.Header.Set("Origin", "https://spaceaware.io")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("%s status = %d body=%q, want 200", ep, w.Code, w.Body.String())
		}
		if cc := w.Header().Get("Cache-Control"); !strings.Contains(cc, "stale-if-error=86400") || !strings.Contains(cc, "s-maxage=300") {
			t.Fatalf("%s Cache-Control = %q, want public s-maxage + stale-if-error", ep, cc)
		}
		if got := w.Header().Get("Access-Control-Allow-Origin"); got != "*" {
			t.Fatalf("%s ACAO = %q, want *", ep, got)
		}
		if got := w.Header().Get("Cross-Origin-Resource-Policy"); got != "cross-origin" {
			t.Fatalf("%s CORP = %q, want cross-origin", ep, got)
		}
		if got := strings.ToLower(strings.Join(w.Header().Values("Vary"), ",")); strings.Contains(got, "origin") {
			t.Fatalf("%s Vary = %q must not contain Origin", ep, got)
		}
		if w.Header().Get("ETag") == "" {
			t.Fatalf("%s missing strong ETag", ep)
		}
	}
}
