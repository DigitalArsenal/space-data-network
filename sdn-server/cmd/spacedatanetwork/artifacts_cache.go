package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/ipfs/go-cid"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/spacedatanetwork/sdn-server/internal/license"
	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
)

const (
	openGrantSchemaV1       = "SDN-OPEN-GRANT-V1"
	openGrantPrefix         = "/artifacts/open-grant/"
	artifactsPrefix         = "/artifacts/"
	immutableArtifactCache  = "public, max-age=31536000, immutable, no-transform"
	sharedPublicMetadataTTL = "public, max-age=60, s-maxage=300, stale-while-revalidate=3600, stale-if-error=86400"
)

// openGrantSource supplies the node identity, grant-signing key, and plugin
// registry needed to issue ML-DSA-65-signed cacheable grants for modules whose
// effective grant policy is open (owner ruling 2026-12-07).
type openGrantSource interface {
	PeerID() peer.ID
	GrantSigningKey() []byte
	PluginRegistry() *license.PluginRegistry
}

type openGrantResponse struct {
	Schema                 string `json:"schema"`
	ProviderPeerID         string `json:"providerPeerId"`
	GrantVerifierPublicKey string `json:"grantVerifierPublicKey"`
	ModuleID               string `json:"moduleId"`
	ModuleVersion          string `json:"moduleVersion"`
	KeyID                  string `json:"keyId"`
	BundleSHA256           string `json:"bundleSha256"`
	SizeBytes              int64  `json:"sizeBytes"`
	ContentKeyHex          string `json:"contentKeyHex"`
	SignatureAlgorithm     string `json:"signatureAlgorithm"`
	SignatureHex           string `json:"signatureHex"`
}

// openGrantCanonicalStatement is the exact newline-delimited statement signed
// with ML-DSA-65 (FIPS 204 pure, empty context) over the open-grant fields.
func openGrantCanonicalStatement(
	providerPeerID, grantVerifierPubHex, moduleID, moduleVersion, keyID, bundleSHA256 string,
	sizeBytes int64,
	contentKeyHex string,
) string {
	return strings.Join([]string{
		openGrantSchemaV1,
		"provider_peer_id:" + providerPeerID,
		"grant_verifier_pubkey:" + grantVerifierPubHex,
		"module_id:" + moduleID,
		"module_version:" + moduleVersion,
		"key_id:" + keyID,
		"bundle_sha256:" + bundleSHA256,
		"size_bytes:" + strconv.FormatInt(sizeBytes, 10),
		"content_key_hex:" + contentKeyHex,
	}, "\n")
}

// stripVaryOrigin removes Origin from Vary while keeping any other Vary tokens
// (e.g. Accept-Encoding or Accept). An anonymous Access-Control-Allow-Origin: *
// response carrying Vary: Origin fragments or defeats Cloudflare shared caching.
func stripVaryOrigin(header http.Header) {
	values := header.Values("Vary")
	if len(values) == 0 {
		return
	}
	kept := make([]string, 0, len(values))
	for _, raw := range values {
		for _, part := range strings.Split(raw, ",") {
			token := strings.TrimSpace(part)
			if token == "" || strings.EqualFold(token, "Origin") {
				continue
			}
			kept = append(kept, token)
		}
	}
	header.Del("Vary")
	if len(kept) > 0 {
		header.Set("Vary", strings.Join(kept, ", "))
	}
}

// applySharedCacheHeaders stamps CORS, CORP, Cache-Control, and optional ETag
// for anonymous, CDN-cacheable public reads served under <peer-label>.spacedatanetwork.org.
func applySharedCacheHeaders(header http.Header, cacheControl, etag string) {
	header.Set("Access-Control-Allow-Origin", "*")
	header.Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
	header.Set("Access-Control-Max-Age", "86400")
	header.Set("Access-Control-Expose-Headers", "Content-Length, Content-Range, ETag, Last-Modified, Accept-Ranges")
	header.Set("Cross-Origin-Resource-Policy", "cross-origin")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Del("Set-Cookie")
	stripVaryOrigin(header)
	if cacheControl != "" {
		header.Set("Cache-Control", cacheControl)
	}
	if etag != "" {
		header.Set("ETag", etag)
	}
}

func strongBodyETag(prefix string, body []byte) string {
	sum := sha256.Sum256(body)
	return `"` + prefix + "-" + hex.EncodeToString(sum[:16]) + `"`
}

func strongETagMatches(ifNoneMatch, etag string) bool {
	if ifNoneMatch == "" || etag == "" {
		return false
	}
	for _, part := range strings.Split(ifNoneMatch, ",") {
		part = strings.TrimSpace(part)
		if part == "*" || part == etag || strings.TrimPrefix(part, "W/") == etag {
			return true
		}
	}
	return false
}

func writeArtifactError(w http.ResponseWriter, status int, message string) {
	applySharedCacheHeaders(w.Header(), "no-store", "")
	http.Error(w, message, status)
}

// newArtifactsHandler serves Cloudflare-default-cacheable .bin artifacts under
// /artifacts/:
//   - GET/HEAD /artifacts/open-grant/<moduleId>/<version>.bin
//     ML-DSA-65-signed open-grant records ONLY for modules whose effective
//     grant policy is open (paid/allowlist/refused modules return 403 no-store).
//   - GET/HEAD /artifacts/<cid>.bin (and /artifacts/<cid>/<subpath>)
//     Held IPFS content proxied through Kubo (only-if-cached) with immutable
//     Cloudflare caching and CORP headers.
func newArtifactsHandler(src openGrantSource, ipfsProxy http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		applySharedCacheHeaders(w.Header(), "", "")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD, OPTIONS")
			writeArtifactError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		if r.URL.RawQuery != "" {
			writeArtifactError(w, http.StatusBadRequest, "queries are not supported on immutable artifact routes")
			return
		}

		if strings.HasPrefix(r.URL.Path, openGrantPrefix) {
			serveOpenGrantArtifact(w, r, src)
			return
		}
		serveCIDArtifact(w, r, ipfsProxy)
	})
}

func serveOpenGrantArtifact(w http.ResponseWriter, r *http.Request, src openGrantSource) {
	if src == nil || src.PluginRegistry() == nil {
		writeArtifactError(w, http.StatusServiceUnavailable, "module registry unavailable")
		return
	}
	tail := strings.TrimPrefix(r.URL.Path, openGrantPrefix)
	parts := strings.Split(tail, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		writeArtifactError(w, http.StatusNotFound, "open grant not found")
		return
	}
	moduleID, err1 := url.PathUnescape(parts[0])
	versionFile, err2 := url.PathUnescape(parts[1])
	if err1 != nil || err2 != nil || !strings.HasSuffix(versionFile, ".bin") {
		writeArtifactError(w, http.StatusNotFound, "open grant not found")
		return
	}
	moduleID = strings.TrimSpace(moduleID)
	version := strings.TrimSpace(strings.TrimSuffix(versionFile, ".bin"))
	if moduleID == "" || version == "" || strings.Contains(moduleID, "..") || strings.Contains(version, "..") {
		writeArtifactError(w, http.StatusNotFound, "open grant not found")
		return
	}

	reg := src.PluginRegistry()
	asset, ok := reg.Get(moduleID)
	if !ok || asset == nil || asset.Version != version {
		writeArtifactError(w, http.StatusNotFound, "open grant not found")
		return
	}

	// Enforce the exact same publication + grant policy gate used by the
	// licensing runtime. Paid/allowlist/subscription/refused modules are NEVER
	// served on this public cacheable route.
	decision := license.EvaluatePublication(asset, reg.GrantPolicyConfig())
	if !decision.Publish || !license.IsOpenGrantPolicy(decision.Policy) {
		writeArtifactError(w, http.StatusForbidden, "module is not open-grant eligible")
		return
	}

	contentKey, err := reg.ReadBundleKey(moduleID)
	if err != nil || len(contentKey) != pqcrypto.HybridSeedSize {
		writeArtifactError(w, http.StatusNotFound, "open grant key unavailable")
		return
	}
	defer func() {
		for i := range contentKey {
			contentKey[i] = 0
		}
	}()

	grantSeed := src.GrantSigningKey()
	if len(grantSeed) != pqcrypto.MLDSASeedSize {
		writeArtifactError(w, http.StatusServiceUnavailable, "grant signing key unavailable")
		return
	}
	pubBytes, err := pqcrypto.MLDSA65PublicKey(grantSeed)
	if err != nil {
		writeArtifactError(w, http.StatusServiceUnavailable, "grant verifier key unavailable")
		return
	}
	peerID := strings.TrimSpace(src.PeerID().String())
	if peerID == "" {
		writeArtifactError(w, http.StatusServiceUnavailable, "provider peer id unavailable")
		return
	}

	pubHex := hex.EncodeToString(pubBytes)
	keyID := fmt.Sprintf("%s:%s", asset.ID, asset.Version)
	bundleSHA256 := strings.ToLower(strings.TrimSpace(asset.BundleSHA256))
	contentKeyHex := hex.EncodeToString(contentKey)
	statement := openGrantCanonicalStatement(
		peerID,
		pubHex,
		asset.ID,
		asset.Version,
		keyID,
		bundleSHA256,
		asset.SizeBytes,
		contentKeyHex,
	)
	sigBytes, err := pqcrypto.MLDSA65Sign(grantSeed, []byte(statement))
	if err != nil {
		writeArtifactError(w, http.StatusInternalServerError, "open grant signing failed")
		return
	}

	payload := openGrantResponse{
		Schema:                 openGrantSchemaV1,
		ProviderPeerID:         peerID,
		GrantVerifierPublicKey: pubHex,
		ModuleID:               asset.ID,
		ModuleVersion:          asset.Version,
		KeyID:                  keyID,
		BundleSHA256:           bundleSHA256,
		SizeBytes:              asset.SizeBytes,
		ContentKeyHex:          contentKeyHex,
		SignatureAlgorithm:     pqcrypto.AlgMLDSA65,
		SignatureHex:           hex.EncodeToString(sigBytes),
	}
	body, err := json.Marshal(payload)
	if err != nil {
		writeArtifactError(w, http.StatusInternalServerError, "open grant marshal failed")
		return
	}

	sum := sha256.Sum256(body)
	etag := `"og-` + hex.EncodeToString(sum[:16]) + `"`
	applySharedCacheHeaders(w.Header(), immutableArtifactCache, etag)
	w.Header().Set("Content-Type", "application/octet-stream")
	if strongETagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(body)
	}
}

func serveCIDArtifact(w http.ResponseWriter, r *http.Request, ipfsProxy http.Handler) {
	if ipfsProxy == nil {
		writeArtifactError(w, http.StatusNotFound, "artifact gateway unavailable")
		return
	}
	tail := strings.TrimPrefix(r.URL.Path, artifactsPrefix)
	if tail == "" || strings.Contains(tail, "..") {
		writeArtifactError(w, http.StatusNotFound, "artifact not found")
		return
	}
	rawCID := tail
	subpath := ""
	if idx := strings.IndexByte(tail, '/'); idx >= 0 {
		rawCID = tail[:idx]
		subpath = tail[idx:]
	} else {
		if !strings.HasSuffix(rawCID, ".bin") {
			writeArtifactError(w, http.StatusNotFound, "artifact must end in .bin or carry a subpath")
			return
		}
		rawCID = strings.TrimSuffix(rawCID, ".bin")
	}
	parsedCID, err := cid.Decode(rawCID)
	if err != nil {
		writeArtifactError(w, http.StatusNotFound, "invalid artifact CID")
		return
	}

	out := r.Clone(r.Context())
	out.URL.Path = "/ipfs/" + parsedCID.String() + subpath
	out.URL.RawPath = ""
	ipfsProxy.ServeHTTP(w, out)
}
