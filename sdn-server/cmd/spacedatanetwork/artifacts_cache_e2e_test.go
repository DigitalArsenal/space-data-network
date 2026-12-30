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
	"strconv"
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
	ipfsProxy := newIPFSGatewayProxy(kuboURL, nil)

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

// TestArtifactsCacheHardeningE2E verifies end-to-end #1975 hardening across the
// full HTTP stack:
//   - open_grant_artifact: false disables static /artifacts/open-grant/ key export
//     (403 no-store) while EvaluatePublication still reports Publish: true, Policy: open
//     so interactive $LCH/$LPF/$LGR module delivery stays unaffected;
//   - per-IP rate limiting on /artifacts/ returns 429 no-store + Retry-After on burst
//     exhaustion while preserving 200 immutable + CORS/CORP headers on normal hits,
//     isolating distinct proxied CF-Connecting-IP clients behind loopback, and ignoring
//     spoofed forwarding headers from direct non-loopback peers;
//   - deployment/license/grant-policy.json parses and validates cleanly with
//     LoadGrantPolicyConfig and enforces the expected weather-core and ORION-WX rules.
func TestArtifactsCacheHardeningE2E(t *testing.T) {
	t.Parallel()

	privKey, _, err := crypto.GenerateSecp256k1Key(bytes.NewReader(bytes.Repeat([]byte{0x53}, 64)))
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
	grantSeed := bytes.Repeat([]byte{0x41}, pqcrypto.MLDSASeedSize)
	grantPub, err := pqcrypto.MLDSA65PublicKey(grantSeed)
	if err != nil {
		t.Fatalf("MLDSA65PublicKey: %v", err)
	}

	root := t.TempDir()
	openKey := bytes.Repeat([]byte{0xaa}, pqcrypto.HybridSeedSize)
	weatherKey := bytes.Repeat([]byte{0xcc}, pqcrypto.HybridSeedSize)
	orionKey := bytes.Repeat([]byte{0xdd}, pqcrypto.HybridSeedSize)
	aiAssistantKey := bytes.Repeat([]byte{0xee}, pqcrypto.HybridSeedSize)
	consoleModulesKey := bytes.Repeat([]byte{0xef}, pqcrypto.HybridSeedSize)
	const openVer = "1.147.0"
	const weatherVer = "1.0.0"
	const orionVer = "0.1.0"
	const aiAssistantVer = "0.1.16"
	const consoleModulesVer = "0.1.0"

	for name, content := range map[string][]byte{
		"core.enc":            []byte("encrypted-core-payload"),
		"core.key":            []byte(base64.RawStdEncoding.EncodeToString(openKey)),
		"weather.enc":         []byte("encrypted-weather-core-payload"),
		"weather.key":         []byte(base64.RawStdEncoding.EncodeToString(weatherKey)),
		"orion.enc":           []byte("encrypted-orion-wx-payload"),
		"orion.key":           []byte(base64.RawStdEncoding.EncodeToString(orionKey)),
		"ai-assistant.enc":    []byte("encrypted-ai-assistant-payload"),
		"ai-assistant.key":    []byte(base64.RawStdEncoding.EncodeToString(aiAssistantKey)),
		"console-modules.enc": []byte("encrypted-console-modules-payload"),
		"console-modules.key": []byte(base64.RawStdEncoding.EncodeToString(consoleModulesKey)),
	} {
		if err := os.WriteFile(filepath.Join(root, name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	catalogBytes, err := json.Marshal(license.PluginCatalogFile{
		Plugins: []license.PluginCatalogEntry{
			{
				ID:            "com.orbpro.wasm-engine",
				Version:       openVer,
				EncryptedPath: "core.enc",
				KeyPath:       "core.key",
			},
			{
				ID:            "com.orbpro.weather-core",
				Version:       weatherVer,
				EncryptedPath: "weather.enc",
				KeyPath:       "weather.key",
			},
			{
				ID:            "com.digitalarsenal.data-source.orion-wx-source",
				Version:       orionVer,
				EncryptedPath: "orion.enc",
				KeyPath:       "orion.key",
			},
			{
				ID:            "com.spaceaware.ai-assistant",
				Version:       aiAssistantVer,
				EncryptedPath: "ai-assistant.enc",
				KeyPath:       "ai-assistant.key",
				GrantPolicy:   license.GrantPolicyAllowlist,
				AllowedXpubs:  []string{license.AnyAccountXpub},
			},
			{
				ID:            "com.spaceaware.console-modules",
				Version:       consoleModulesVer,
				EncryptedPath: "console-modules.enc",
				KeyPath:       "console-modules.key",
				GrantPolicy:   license.GrantPolicyAllowlist,
				AllowedXpubs:  []string{license.AnyAccountXpub},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "catalog.json"), catalogBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// Load the real fleet grant-policy.json into this plugin root so the E2E
	// exercises the exact policy file shipped in deployment/license/grant-policy.json.
	repoPolicyDir := filepath.Join("..", "..", "..", "deployment", "license")
	repoPolicyCfg, err := license.LoadGrantPolicyConfig(repoPolicyDir)
	if err != nil {
		t.Fatalf("LoadGrantPolicyConfig(%s): %v", repoPolicyDir, err)
	}
	repoPolicyBytes, err := os.ReadFile(filepath.Join(repoPolicyDir, license.GrantPolicyFileName))
	if err != nil {
		t.Fatalf("read deployment/license/grant-policy.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, license.GrantPolicyFileName), repoPolicyBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	reg, err := license.LoadPluginRegistry(root)
	if err != nil {
		t.Fatalf("LoadPluginRegistry: %v", err)
	}

	// 1. Validate real deployment/license/grant-policy.json rules.
	if repoPolicyCfg.AllowsOpenGrantArtifact("com.orbpro.weather-core") {
		t.Fatal("deployment/license/grant-policy.json must disable open_grant_artifact for com.orbpro.weather-core")
	}
	if repoPolicyCfg.AllowsOpenGrantArtifact("com.spaceaware.ai-assistant") {
		t.Fatal("deployment/license/grant-policy.json must disable open_grant_artifact for com.spaceaware.ai-assistant")
	}
	if aiResolved := repoPolicyCfg.Resolve("com.spaceaware.ai-assistant", ""); aiResolved.Policy != license.GrantPolicyAllowlist || aiResolved.Pinned {
		t.Fatalf("com.spaceaware.ai-assistant Resolve = %+v, want {Policy:%q Pinned:false}", aiResolved, license.GrantPolicyAllowlist)
	}
	aiAsset, ok := reg.Get("com.spaceaware.ai-assistant")
	if !ok {
		t.Fatal("com.spaceaware.ai-assistant missing from registry")
	}
	aiDecision := license.EvaluatePublication(aiAsset, reg.GrantPolicyConfig())
	if !aiDecision.Publish || aiDecision.Policy != license.GrantPolicyAllowlist {
		t.Fatalf("com.spaceaware.ai-assistant EvaluatePublication = {Publish:%v Policy:%q}, want {Publish:true Policy:%q}",
			aiDecision.Publish, aiDecision.Policy, license.GrantPolicyAllowlist)
	}
	if repoPolicyCfg.AllowsOpenGrantArtifact("com.spaceaware.console-modules") {
		t.Fatal("deployment/license/grant-policy.json must disable open_grant_artifact for com.spaceaware.console-modules")
	}
	if cmResolved := repoPolicyCfg.Resolve("com.spaceaware.console-modules", ""); cmResolved.Policy != license.GrantPolicyAllowlist || cmResolved.Pinned {
		t.Fatalf("com.spaceaware.console-modules Resolve = %+v, want {Policy:%q Pinned:false}", cmResolved, license.GrantPolicyAllowlist)
	}
	cmEmptyDecision := license.EvaluatePublication(&license.PluginAsset{ID: "com.spaceaware.console-modules", Version: consoleModulesVer}, repoPolicyCfg)
	if cmEmptyDecision.Publish || cmEmptyDecision.Policy != license.GrantPolicyAllowlist {
		t.Fatalf("com.spaceaware.console-modules empty-allowlist EvaluatePublication = {Publish:%v Policy:%q}, want fail-closed {Publish:false Policy:%q}",
			cmEmptyDecision.Publish, cmEmptyDecision.Policy, license.GrantPolicyAllowlist)
	}
	cmAsset, ok := reg.Get("com.spaceaware.console-modules")
	if !ok {
		t.Fatal("com.spaceaware.console-modules missing from registry")
	}
	cmDecision := license.EvaluatePublication(cmAsset, reg.GrantPolicyConfig())
	if !cmDecision.Publish || cmDecision.Policy != license.GrantPolicyAllowlist {
		t.Fatalf("com.spaceaware.console-modules EvaluatePublication = {Publish:%v Policy:%q}, want {Publish:true Policy:%q}",
			cmDecision.Publish, cmDecision.Policy, license.GrantPolicyAllowlist)
	}
	if !repoPolicyCfg.AllowsOpenGrantArtifact("com.orbpro.wasm-engine") {
		t.Fatal("deployment/license/grant-policy.json must keep open_grant_artifact enabled for com.orbpro.wasm-engine")
	}
	weatherAsset, ok := reg.Get("com.orbpro.weather-core")
	if !ok {
		t.Fatal("com.orbpro.weather-core missing from registry")
	}
	weatherDecision := license.EvaluatePublication(weatherAsset, reg.GrantPolicyConfig())
	if !weatherDecision.Publish || weatherDecision.Policy != license.GrantPolicyOpen {
		t.Fatalf("com.orbpro.weather-core EvaluatePublication = {Publish:%v Policy:%q}, want {Publish:true Policy:%q} so interactive $LCH/$LPF/$LGR delivery stays open",
			weatherDecision.Publish, weatherDecision.Policy, license.GrantPolicyOpen)
	}
	for _, id := range []string{
		"com.digitalarsenal.data-source.orion-wx-source",
		"com.digitalarsenal.data-source.nws-alerts-source",
		"com.digitalarsenal.analysis.weather-voxel-tiler",
		"com.digitalarsenal.analysis.flood-surface",
		"com.digitalarsenal.flows.orion-wx-ingest",
		"com.digitalarsenal.flows.nws-alerts-ingest",
	} {
		dec := license.EvaluatePublication(&license.PluginAsset{ID: id, Version: "0.1.0"}, repoPolicyCfg)
		if dec.Policy != license.GrantPolicyAllowlist || dec.Publish {
			t.Fatalf("%s EvaluatePublication = {Publish:%v Policy:%q}, want fail-closed {Publish:false Policy:%q}",
				id, dec.Publish, dec.Policy, license.GrantPolicyAllowlist)
		}
	}

	// Build the full HTTP handler stack with a tight deterministic rate limit (burst 3).
	heldDigest, err := mh.Sum([]byte("held-weather-tile-bytes"), mh.SHA2_256, -1)
	if err != nil {
		t.Fatal(err)
	}
	heldCID := cid.NewCidV1(cid.Raw, heldDigest).String()

	kubo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ipfs/"+heldCID {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Vary", "Origin, Accept-Encoding")
			w.Header().Set("ETag", `"`+heldCID+`"`)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("held-weather-tile-bytes"))
			return
		}
		w.WriteHeader(http.StatusPreconditionFailed)
	}))
	defer kubo.Close()

	kuboURL, err := url.Parse(kubo.URL)
	if err != nil {
		t.Fatal(err)
	}
	ipfsProxy := newIPFSGatewayProxy(kuboURL, nil)
	openSrc := fakeOpenGrantSource{peerID: peerID, grantSeed: grantSeed, reg: reg}

	policy, err := accessgate.New(accessgate.DefaultPublic, nil, nil)
	if err != nil {
		t.Fatalf("accessgate.New: %v", err)
	}
	publicCheck := func(method, path string) bool {
		return policy.Public(method, path) || isPublicAPIRequest(method, path)
	}

	mux := http.NewServeMux()
	mux.Handle("/ipfs/", ipfsProxy)
	mux.Handle("/artifacts/", newArtifactsHandler(openSrc, ipfsProxy, withArtifactsRateLimit(0.01, 3)))

	wall := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveAdminMuxRequest(w, r, mux, true, false, &auth.Handler{}, publicCheck, nil, false)
	})
	secured := adminSecurityMiddleware(wall, tlsmgr.ModeDisabled, publicCheck)
	gw := &siteGateway{self: peerID}
	handler := gw.wrap(secured)

	// 2. Interactive-only open module (open_grant_artifact: false) returns 403 no-store
	//    with zero key leakage, while com.orbpro.wasm-engine still serves 200 immutable.
	wxReq := httptest.NewRequest(http.MethodGet, "https://"+peerHost+"/artifacts/open-grant/com.orbpro.weather-core/"+weatherVer+".bin", nil)
	wxReq.Host = peerHost
	wxReq.RemoteAddr = "127.0.0.1:40100"
	wxReq.Header.Set("CF-Connecting-IP", "203.0.113.1")
	wxReq.Header.Set("Origin", "https://spaceaware.io")
	wxRec := httptest.NewRecorder()
	handler.ServeHTTP(wxRec, wxReq)
	if wxRec.Code != http.StatusForbidden {
		t.Fatalf("weather-core open-grant status = %d body=%q, want 403", wxRec.Code, wxRec.Body.String())
	}
	if got := wxRec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("weather-core refusal Cache-Control = %q, want no-store", got)
	}
	if !strings.Contains(wxRec.Body.String(), "open grant artifact disabled for module; use interactive module-delivery handshake") {
		t.Fatalf("weather-core refusal body = %q, want interactive handshake guidance", wxRec.Body.String())
	}
	if strings.Contains(wxRec.Body.String(), hex.EncodeToString(weatherKey)) {
		t.Fatal("weather-core refusal leaked bundle key material")
	}

	coreReq := httptest.NewRequest(http.MethodGet, "https://"+peerHost+"/artifacts/open-grant/com.orbpro.wasm-engine/"+openVer+".bin", nil)
	coreReq.Host = peerHost
	coreReq.RemoteAddr = "127.0.0.1:40101"
	coreReq.Header.Set("CF-Connecting-IP", "203.0.113.2")
	coreReq.Header.Set("Origin", "https://spaceaware.io")
	coreRec := httptest.NewRecorder()
	handler.ServeHTTP(coreRec, coreReq)
	if coreRec.Code != http.StatusOK {
		t.Fatalf("wasm-engine open-grant status = %d body=%q, want 200", coreRec.Code, coreRec.Body.String())
	}
	if got := coreRec.Header().Get("Cache-Control"); got != immutableArtifactCache {
		t.Fatalf("wasm-engine open-grant Cache-Control = %q, want %q", got, immutableArtifactCache)
	}
	var parsed openGrantResponse
	if err := json.Unmarshal(coreRec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("decode wasm-engine open-grant: %v", err)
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
		t.Fatalf("MLDSA65Verify wasm-engine open-grant failed: %v", err)
	}

	// Allowlisted server-side ORION-WX module returns 403 no-store with zero key leakage.
	orionReq := httptest.NewRequest(http.MethodGet, "https://"+peerHost+"/artifacts/open-grant/com.digitalarsenal.data-source.orion-wx-source/"+orionVer+".bin", nil)
	orionReq.Host = peerHost
	orionReq.RemoteAddr = "127.0.0.1:40102"
	orionReq.Header.Set("CF-Connecting-IP", "203.0.113.3")
	orionRec := httptest.NewRecorder()
	handler.ServeHTTP(orionRec, orionReq)
	if orionRec.Code != http.StatusForbidden || orionRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("orion-wx-source open-grant status=%d cc=%q, want 403 no-store", orionRec.Code, orionRec.Header().Get("Cache-Control"))
	}
	if strings.Contains(orionRec.Body.String(), hex.EncodeToString(orionKey)) {
		t.Fatal("orion-wx-source refusal leaked bundle key material")
	}

	// Allowlist + open_grant_artifact: false ai-assistant module returns 403 no-store with zero key leakage (#2283).
	aiReq := httptest.NewRequest(http.MethodGet, "https://"+peerHost+"/artifacts/open-grant/com.spaceaware.ai-assistant/"+aiAssistantVer+".bin", nil)
	aiReq.Host = peerHost
	aiReq.RemoteAddr = "127.0.0.1:40103"
	aiReq.Header.Set("CF-Connecting-IP", "203.0.113.4")
	aiRec := httptest.NewRecorder()
	handler.ServeHTTP(aiRec, aiReq)
	if aiRec.Code != http.StatusForbidden || aiRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("ai-assistant open-grant status=%d cc=%q, want 403 no-store", aiRec.Code, aiRec.Header().Get("Cache-Control"))
	}
	if strings.Contains(aiRec.Body.String(), hex.EncodeToString(aiAssistantKey)) {
		t.Fatal("ai-assistant refusal leaked bundle key material")
	}

	// Allowlist + open_grant_artifact: false console-modules bundle returns 403 no-store with zero key leakage (#4475/#4476).
	cmReq := httptest.NewRequest(http.MethodGet, "https://"+peerHost+"/artifacts/open-grant/com.spaceaware.console-modules/"+consoleModulesVer+".bin", nil)
	cmReq.Host = peerHost
	cmReq.RemoteAddr = "127.0.0.1:40104"
	cmReq.Header.Set("CF-Connecting-IP", "203.0.113.5")
	cmRec := httptest.NewRecorder()
	handler.ServeHTTP(cmRec, cmReq)
	if cmRec.Code != http.StatusForbidden || cmRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("console-modules open-grant status=%d cc=%q, want 403 no-store", cmRec.Code, cmRec.Header().Get("Cache-Control"))
	}
	if strings.Contains(cmRec.Body.String(), hex.EncodeToString(consoleModulesKey)) {
		t.Fatal("console-modules refusal leaked bundle key material")
	}

	// 3. Per-IP rate limiting on /artifacts/<cid>.bin: burst 3 succeeds with 200 immutable
	//    and all required CORS/CORP headers; 4th request returns 429 no-store + Retry-After.
	for i := 1; i <= 3; i++ {
		req := httptest.NewRequest(http.MethodGet, "https://"+peerHost+"/artifacts/"+heldCID+".bin", nil)
		req.Host = peerHost
		req.RemoteAddr = "127.0.0.1:41000"
		req.Header.Set("CF-Connecting-IP", "203.0.113.10")
		req.Header.Set("Origin", "https://spaceaware.io")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Body.String() != "held-weather-tile-bytes" {
			t.Fatalf("burst req %d status=%d body=%q, want 200", i, rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Cache-Control"); got != immutableArtifactCache {
			t.Fatalf("burst req %d Cache-Control = %q, want %q", i, got, immutableArtifactCache)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
			t.Fatalf("burst req %d ACAO = %q, want *", i, got)
		}
		if got := rec.Header().Get("Cross-Origin-Resource-Policy"); got != "cross-origin" {
			t.Fatalf("burst req %d CORP = %q, want cross-origin", i, got)
		}
		if got := strings.ToLower(strings.Join(rec.Header().Values("Vary"), ",")); strings.Contains(got, "origin") {
			t.Fatalf("burst req %d Vary = %q must not contain Origin", i, got)
		}
		if got := rec.Header().Get("Set-Cookie"); got != "" {
			t.Fatalf("burst req %d Set-Cookie = %q, want empty", i, got)
		}
	}

	limitedReq := httptest.NewRequest(http.MethodGet, "https://"+peerHost+"/artifacts/"+heldCID+".bin", nil)
	limitedReq.Host = peerHost
	limitedReq.RemoteAddr = "127.0.0.1:41000"
	limitedReq.Header.Set("CF-Connecting-IP", "203.0.113.10")
	limitedReq.Header.Set("Origin", "https://spaceaware.io")
	limitedRec := httptest.NewRecorder()
	handler.ServeHTTP(limitedRec, limitedReq)
	if limitedRec.Code != http.StatusTooManyRequests {
		t.Fatalf("4th request from same IP status = %d body=%q, want 429", limitedRec.Code, limitedRec.Body.String())
	}
	if got := limitedRec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("429 Cache-Control = %q, want no-store", got)
	}
	retryAfter, err := strconv.Atoi(limitedRec.Header().Get("Retry-After"))
	if err != nil || retryAfter < 1 {
		t.Fatalf("429 Retry-After = %q, want positive integer seconds", limitedRec.Header().Get("Retry-After"))
	}

	// Distinct client IP behind loopback still gets 200 immutable.
	otherIPReq := httptest.NewRequest(http.MethodGet, "https://"+peerHost+"/artifacts/"+heldCID+".bin", nil)
	otherIPReq.Host = peerHost
	otherIPReq.RemoteAddr = "127.0.0.1:41001"
	otherIPReq.Header.Set("CF-Connecting-IP", "203.0.113.11")
	otherIPRec := httptest.NewRecorder()
	handler.ServeHTTP(otherIPRec, otherIPReq)
	if otherIPRec.Code != http.StatusOK || otherIPRec.Header().Get("Cache-Control") != immutableArtifactCache {
		t.Fatalf("distinct client IP status=%d cc=%q, want 200 immutable", otherIPRec.Code, otherIPRec.Header().Get("Cache-Control"))
	}

	// Direct non-loopback peer cannot bypass rate limit by spoofing CF-Connecting-IP / X-Forwarded-For.
	for i := 1; i <= 4; i++ {
		spoofReq := httptest.NewRequest(http.MethodGet, "https://"+peerHost+"/artifacts/"+heldCID+".bin", nil)
		spoofReq.Host = peerHost
		spoofReq.RemoteAddr = "198.51.100.50:44321"
		spoofReq.Header.Set("CF-Connecting-IP", "10.0.0."+strconv.Itoa(i))
		spoofReq.Header.Set("X-Forwarded-For", "10.0.1."+strconv.Itoa(i))
		spoofRec := httptest.NewRecorder()
		handler.ServeHTTP(spoofRec, spoofReq)
		if i <= 3 && spoofRec.Code != http.StatusOK {
			t.Fatalf("direct peer req %d status=%d, want 200", i, spoofRec.Code)
		}
		if i == 4 && (spoofRec.Code != http.StatusTooManyRequests || spoofRec.Header().Get("Cache-Control") != "no-store") {
			t.Fatalf("direct peer spoofed 4th req status=%d cc=%q, want 429 no-store", spoofRec.Code, spoofRec.Header().Get("Cache-Control"))
		}
	}
}
