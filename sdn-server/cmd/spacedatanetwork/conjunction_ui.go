package main

// Root-surface serving and the auth/login surface configuration.
//
// The primary route "/" serves the SDN Node Status $APP homepage — ONE
// self-contained file built by sdn-js/dashboard (build-dashboard.mjs) from the
// SpaceAware-Student-UI design components, go:embed'ed here. It reads the
// node's public read-only /ws/status feed exclusively. The self-hosted display
// + mono web fonts it references are served same-origin at /fonts/*.woff2. The
// isolated wallet callback (auth machinery, not UI content) is unchanged, and
// so is the 404 behavior for every other root-surface path. New user-facing
// surfaces are Iris's (ui-oracle) domain.

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/auth"
	"github.com/spacedatanetwork/sdn-server/internal/modulesign"
	"github.com/spacedatanetwork/sdn-server/internal/node"
	"github.com/spacedatanetwork/sdn-server/internal/vcard"
)

//go:embed embedded/wallet_callback.html
var walletCallbackHTML []byte

// walletCallbackCSP isolates the generated callback document from every
// application capability except loading its immutable helper from the reviewed
// static asset origin. The helper completes the opener handshake using browser
// primitives; it does not need a connect-src destination.
const walletCallbackCSP = "default-src 'none'; " +
	"script-src https://static.spacedatanetwork.org; " +
	"style-src 'none'; " +
	"connect-src 'none'; " +
	"img-src 'none'; " +
	"font-src 'none'; " +
	"object-src 'none'; " +
	"base-uri 'none'; " +
	"frame-ancestors 'none'; " +
	"form-action 'none'"

// placeholderCSP locks the placeholder page to itself: no scripts, no
// external fetches, nothing to misuse while the real UI is absent.
const placeholderCSP = "default-src 'none'; " +
	"style-src 'unsafe-inline'; " +
	"base-uri 'none'; " +
	"frame-ancestors 'none'; " +
	"form-action 'none'"

// placeholderHTML is the self-contained wordmark page kept on disk as the
// graceful fallback served at "/" when the dashboard artifact has not been
// built into the binary (embedded/dashboard.html empty).
//
//go:embed embedded/placeholder.html
var placeholderHTML []byte

// dashboardHTML is the built SDN Node Status $APP homepage: ONE self-contained
// file emitted by sdn-js/dashboard/build-dashboard.mjs (design components +
// theme tokens, fed by the /ws/status $NST feed). It is the "/" content.
//
//go:embed embedded/dashboard.html
var dashboardHTML []byte

// dashboardCSPRaw is the appSurfaceCSP-grade policy for the dashboard, emitted
// by build-dashboard.mjs alongside the html so the inline-script hash in
// script-src always matches the shipped bytes.
//
//go:embed embedded/dashboard.csp
var dashboardCSPRaw string

// dashboardFonts holds the self-hosted display + mono web fonts (Chakra Petch +
// IBM Plex Mono) served same-origin at /fonts/*.woff2, so the dashboard's
// @font-face rules resolve without any external Google Fonts request.
//
//go:embed embedded/fonts/*.woff2
var dashboardFonts embed.FS

// flatsqlBrowserWasm is the browser build of the FlatSQL engine (the same
// engine core the node runs under WasmEdge). The dashboard's local FlatSQL
// window is created from it: the node hands over raw record frames, the
// browser engine projects them. build-dashboard.mjs regenerates it from the
// flatsql pin on every embed build (embed == pin), so it is never hand-edited.
// The node serves it signed (browserEngine).
//
//go:embed embedded/sdn-js/flatsql.wasm
var flatsqlBrowserWasm []byte

//go:embed embedded/sdn-js/runtime/*
var flatsqlBrowserRuntime embed.FS

// dashboardCSP returns the trimmed, build-generated CSP for the "/" dashboard.
func dashboardCSP() string { return strings.TrimSpace(dashboardCSPRaw) }

// makeRootHandler serves the SDN Node Status dashboard at "/" (and
// "/index.html") with its build-generated CSP, the isolated wallet callback
// routes unchanged, and a 404 for every other root-surface path. If the
// dashboard artifact was not built into the binary it falls back to the
// self-contained wordmark placeholder. A request under the node's public name
// (<peer-label>.spacedatanetwork.org) gets the node's homepage at "/" instead,
// and /home/ is the homepage on any address (homepage_site.go).
func makeRootHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isWalletCallbackPath(r.URL.Path) {
			serveWalletCallback(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		root := r.URL.Path == "/" || r.URL.Path == "/index.html"
		if isHomepagePath(r.URL.Path) || (root && isNodeSiteRequest(r)) {
			serveHomepage(w, r)
			return
		}
		if !root {
			http.NotFound(w, r)
			return
		}
		ui := servedUI.current()
		body := ui.dashboard
		csp := ui.dashboardCSP
		w.Header().Set("X-SDN-UI", ui.label)
		if len(body) == 0 || csp == "" {
			// Dashboard artifact absent — serve the wordmark placeholder.
			body = placeholderHTML
			csp = placeholderCSP
		}
		w.Header().Set("Content-Security-Policy", csp)
		// Cross-origin isolation: the CONSOLE tab frames the SpaceAware console,
		// whose engine needs shared WebAssembly memory, and a frame is isolated
		// only when the page that embeds it is. Use credentialless (not
		// require-corp) so browser wallet extensions (e.g. Phantom) can still
		// inject their provider scripts without CORP failures (#1246).
		w.Header().Set("Cross-Origin-Opener-Policy", "same-origin")
		w.Header().Set("Cross-Origin-Embedder-Policy", "credentialless")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(body)
		}
	})
}

// makeFontsHandler serves the self-hosted dashboard web fonts at
// /fonts/<name>.woff2 (GET/HEAD only, public, immutable). These are the exact
// same-origin font paths the built dashboard's @font-face rules reference.
func makeFontsHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		name := strings.TrimPrefix(r.URL.Path, "/fonts/")
		if name == "" || strings.Contains(name, "/") || !strings.HasSuffix(name, ".woff2") {
			http.NotFound(w, r)
			return
		}
		body, err := fs.ReadFile(dashboardFonts, path.Join("embedded/fonts", name))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "font/woff2")
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(body)
		}
	})
}

// dashboardMedia is the video the dashboard plays (the Node Directory
// explainer, owner 2026-10-07), served same-origin at /media/<name>.
// build-dashboard.mjs regenerates the folder from the dashboard build, and
// every name carries a content hash, so a copy is cached for good.
//
//go:embed embedded/media
var dashboardMedia embed.FS

// mediaTypes are the files /media/ serves.
var mediaTypes = map[string]string{".mp4": "video/mp4"}

// makeMediaHandler serves /media/<name> (GET/HEAD only, public, immutable,
// with byte ranges, which video players ask for).
func makeMediaHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		name := strings.TrimPrefix(r.URL.Path, "/media/")
		contentType := mediaTypes[path.Ext(name)]
		if name == "" || strings.Contains(name, "/") || contentType == "" {
			http.NotFound(w, r)
			return
		}
		body, ok := servedUI.current().media[name]
		if !ok {
			var err error
			if body, err = fs.ReadFile(dashboardMedia, path.Join("embedded/media", name)); err != nil {
				http.NotFound(w, r)
				return
			}
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(body))
	})
}

// browserEngine is the FlatSQL engine as this node serves it at
// /sdn-js/flatsql.wasm: a module artifact, the wasm with an appended $REC
// trailer whose $MBL listing carries this node's signature (owner 2026-10-07:
// the engine ships like every other module, with no checksum file beside it).
// It is signed once, on first request, with the node's publisher key, and the
// signature is audited like every other one over that key. The dashboard
// checks it against the publisher_key /api/v1/id reports before running it.
type browserEngine struct {
	once sync.Once
	node *node.Node
	body []byte
	etag string
}

func (e *browserEngine) artifact() ([]byte, string) {
	e.once.Do(func() {
		signer, err := modulesign.NewSigner(e.node.PublicationSeed(), e.node.PeerID().String(), modulesign.NewAuditLog(modulesign.DefaultAuditPath()))
		if err != nil {
			log.Errorf("Dashboard engine not served: %v", err)
			return
		}
		signed, err := signer.Sign(modulesign.Request{Artifact: flatsqlBrowserWasm, Requester: "node:dashboard-engine"})
		if err != nil {
			log.Errorf("Dashboard engine not served: signing failed: %v", err)
			return
		}
		body, err := modulesign.Artifact(flatsqlBrowserWasm, signed.Entry)
		if err != nil {
			log.Errorf("Dashboard engine not served: %v", err)
			return
		}
		sum := sha256.Sum256(body)
		e.body, e.etag = body, `"`+hex.EncodeToString(sum[:])[:16]+`"`
	})
	return e.body, e.etag
}

// makeSdnJsAssetsHandler serves /sdn-js/flatsql.wasm, the signed engine
// (GET/HEAD only, public, cacheable for a day, strong ETag with
// If-None-Match), and the three browser runtime module scripts. Other names
// under /sdn-js/ return 404. The engine path is what
// sdn-js's engine loader fetches for wasmPath=`${origin}/sdn-js`.
func makeSdnJsAssetsHandler(n *node.Node) http.Handler {
	engine := &browserEngine{node: n}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		asset := strings.TrimPrefix(r.URL.Path, "/sdn-js/")
		switch asset {
		case "runtime/browser-guest.mjs", "runtime/wasiThreadBrowserWorker.mjs", "runtime/opfsIoWorker.mjs":
			body, err := flatsqlBrowserRuntime.ReadFile("embedded/sdn-js/" + asset)
			if err != nil {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			w.Header().Set("Cross-Origin-Embedder-Policy", "require-corp")
			w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			http.ServeContent(w, r, path.Base(asset), time.Time{}, bytes.NewReader(body))
			return
		}
		if asset != "flatsql.wasm" {
			http.NotFound(w, r)
			return
		}
		body, etag := engine.artifact()
		if len(body) == 0 {
			http.Error(w, "the dashboard engine is not available on this node", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/wasm")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.Header().Set("ETag", etag)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if match := r.Header.Get("If-None-Match"); match != "" && strings.Contains(match, etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(body)
		}
	})
}

// embeddingAssetExts allow-lists the file types the /embedding/* surface may
// serve: the sentence-embedding model, its tokenizer vocab, and the
// onnxruntime-web runtime artifacts the dashboard's semantic search loads
// same-origin. Everything else (and any nested path) 404s.
var embeddingAssetExts = map[string]string{
	".onnx": "application/octet-stream",
	".txt":  "text/plain; charset=utf-8",
	".wasm": "application/wasm",
	".mjs":  "text/javascript; charset=utf-8",
}

// makeEmbeddingHandler serves the semantic-search assets at
// /embedding/<name> from the configured assets dir (GET/HEAD only, flat
// namespace, extension allow-list). Fail-open like the geoip mmdb: an empty
// dir path or missing files simply 404 and the dashboard keeps substring
// search. Responses are cacheable for a day — operators replace assets by
// re-running deployment/embedding/fetch-model.sh, not live-swapping.
func makeEmbeddingHandler(assetsDir string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		name := strings.TrimPrefix(r.URL.Path, "/embedding/")
		mediaType, allowed := embeddingAssetExts[strings.ToLower(path.Ext(name))]
		if assetsDir == "" || name == "" || !allowed ||
			strings.Contains(name, "/") || strings.Contains(name, "\\") || strings.HasPrefix(name, ".") {
			http.NotFound(w, r)
			return
		}
		f, err := os.Open(filepath.Join(assetsDir, name))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil || info.IsDir() {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", mediaType)
		w.Header().Set("Cache-Control", "public, no-cache")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		http.ServeContent(w, r, name, info.ModTime(), f)
	})
}

// walletWasmAssetExts allow-lists the file types the /wallet-wasm/* surface
// may serve: the emscripten loader (.js), the runtime ES modules (.mjs) and
// the standalone WASI artifact (.wasm). Everything else 404s.
var walletWasmAssetExts = map[string]string{
	".js":   "text/javascript; charset=utf-8",
	".mjs":  "text/javascript; charset=utf-8",
	".wasm": "application/wasm",
}

// walletUIAssetExts allow-lists the file types the /wallet-ui/* surface may
// serve: the hd-wallet-ui ES modules (.js/.mjs) and the package's reference
// stylesheet (.css).
//
// .html is deliberately ABSENT. hd-wallet-ui also ships dist/wallet-origin-host
// — a complete standalone wallet DOCUMENT (index.html + hashed js/css/wasm).
// Serving operator-staged HTML from this node's own origin is a materially
// different surface from serving modules the dashboard imports: a wrong or
// swapped staged file would become same-origin executable page content rather
// than a module the page chose to import. Hosting that document is a separate
// decision (see §11 of graph/tasks/nst-node-admin-contract.md); until it is
// taken, this route serves modules and styles only.
var walletUIAssetExts = map[string]string{
	".js":   "text/javascript; charset=utf-8",
	".mjs":  "text/javascript; charset=utf-8",
	".css":  "text/css; charset=utf-8",
	".wasm": "application/wasm",
}

// walletWasmMaxDepth bounds how deep under a staged root a request may reach.
// The hd-wallet-wasm dist tree is at most dist/runtime/generated/aligned/<file>
// — three directories; hd-wallet-ui's is shallower. Anything deeper is not part
// of either package and is refused rather than walked.
const walletWasmMaxDepth = 4

// makeWalletWasmHandler serves the hd-wallet-wasm package's dist tree at
// /wallet-wasm/<relative-path> from the configured assets dir (GET/HEAD only,
// extension allow-list, no traversal). The dashboard's sign-in loads the
// wallet SAME-ORIGIN — its CSP is default-src 'self' — so the loader, the
// runtime ES modules it imports relatively (./aligned.mjs, ./sdn-typed.mjs,
// ../hd-wallet.js …) and the WASI artifact must all resolve under this one
// prefix with the package's own layout preserved. Hence a nested path rather
// than the flat namespace /embedding/* uses.
//
// Fail-open like /embedding/*: an empty dir path or missing files simply 404,
// and the dashboard reports sign-in as unavailable instead of reaching
// off-origin. Responses are cacheable for a day — operators replace assets by
// re-running deployment/wallet-wasm/stage-wallet-wasm.sh, not live-swapping.
func makeWalletWasmHandler(assetsDir string) http.Handler {
	return makeStagedModuleTreeHandler("/wallet-wasm/", assetsDir, walletWasmAssetExts)
}

// makeWalletUIHandler serves the hd-wallet-ui package's dist tree at
// /wallet-ui/<relative-path>, on exactly the same terms as /wallet-wasm/*.
//
// OWNER LAW 2026-07-27: "we do NOT load anything from a site." The wallet
// sign-in experience must therefore come from THIS node and nowhere else —
// hd-wallet-ui's registered-site client (dist/client, dist/client/sdn) opens
// https://wallet.spacedatanetwork.org and is inadmissible. What the dashboard
// imports instead is the in-page application (dist/compat + dist/wallet-origin),
// which this route serves.
//
// Both trees are staged from the SAME pinned npm version, and the module tree
// depends on it: dist/compat/index.js and dist/wallet-origin/index.js each
// import the BARE specifier "hd-wallet-wasm", which the page resolves to this
// node's /wallet-wasm/runtime/index.mjs through an import map. Staging the two
// at mismatched versions would silently pair a UI with a different wallet core,
// so deployment/wallet-wasm/stage-wallet-wasm.sh stages both together and
// refuses to stage a mismatch.
func makeWalletUIHandler(assetsDir string) http.Handler {
	return makeStagedModuleTreeHandler("/wallet-ui/", assetsDir, walletUIAssetExts)
}

// makeStagedModuleTreeHandler is the shared implementation behind the staged
// same-origin module surfaces. It serves prefix+<relative-path> from assetsDir
// under a fixed policy: GET/HEAD only, an extension allow-list, no traversal,
// no dot-files, bounded depth, and fail-open 404 when the tree is unstaged.
func makeStagedModuleTreeHandler(prefix, assetsDir string, exts map[string]string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		name, mediaType, ok := stagedAssetPath(assetsDir, strings.TrimPrefix(r.URL.Path, prefix), exts)
		if !ok {
			http.NotFound(w, r)
			return
		}
		f, err := os.Open(filepath.Join(assetsDir, filepath.FromSlash(name)))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil || info.IsDir() {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", mediaType)
		w.Header().Set("Cache-Control", "public, no-cache")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		http.ServeContent(w, r, name, info.ModTime(), f)
	})
}

// walletWasmAssetPath validates a /wallet-wasm/ request suffix against the
// hd-wallet-wasm extension allow-list.
func walletWasmAssetPath(assetsDir, raw string) (string, string, bool) {
	return stagedAssetPath(assetsDir, raw, walletWasmAssetExts)
}

// stagedAssetPath validates a staged-tree request suffix and returns the
// cleaned slash-relative asset name plus its media type. It refuses anything
// that is not a plain, bounded, forward-only relative path with an allow-listed
// extension — no absolute paths, no "..", no dot-files, no backslashes (which
// Windows path handling would treat as separators), no empty segments.
func stagedAssetPath(assetsDir, raw string, exts map[string]string) (string, string, bool) {
	if assetsDir == "" || raw == "" || strings.Contains(raw, "\\") {
		return "", "", false
	}
	cleaned := path.Clean(raw)
	if cleaned == "." || strings.HasPrefix(cleaned, "/") || strings.HasPrefix(cleaned, "..") {
		return "", "", false
	}
	segments := strings.Split(cleaned, "/")
	if len(segments) > walletWasmMaxDepth {
		return "", "", false
	}
	for _, segment := range segments {
		if segment == "" || strings.HasPrefix(segment, ".") {
			return "", "", false
		}
	}
	mediaType, allowed := exts[strings.ToLower(path.Ext(cleaned))]
	if !allowed {
		return "", "", false
	}
	return cleaned, mediaType, true
}

// identitySource feeds the anonymous /identity/* download surface with the
// node's own artifacts and observed-peer lookups. Kept as closures so this
// file stays free of node wiring.
type identitySource struct {
	SelfID    string
	SelfVCard func() (string, error)
	SelfEPM   func() []byte
	// SelfQRVCard returns the node's compact scannable card (contact fields
	// + the complete verification-chain email aliases).
	SelfQRVCard func() (string, error)
	PeerVCard   func(peerID string) (string, bool)
	PeerEPM     func(peerID string) ([]byte, bool)
	// PeerQRVCard returns a peer's compact scannable card (from its
	// published EPM when available, else the minimal peer-alias card).
	PeerQRVCard func(peerID string) (string, bool)
}

// makeIdentityHandler serves node identity artifacts for the status
// dashboard's node modal: /identity/<peerId>.vcf (the vCard, importable by
// phones) and /identity/<peerId>.epm (the peer's serialized EPM record —
// signed per the owner rule with the signing key derived at the signing path
// published in the vCard's sign/xpub email aliases). This is the same
// public read-only surface class as /ws/status: every vCard served here
// already streams in the feed's VCARD field, and EPM records are what peers
// publish to the network. GET/HEAD only; unknown ids/extensions 404.
func makeIdentityHandler(src identitySource) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		name := strings.TrimPrefix(r.URL.Path, "/identity/")
		id, ext, ok := strings.Cut(name, ".")
		if !ok || id == "" || strings.ContainsAny(id, "/\\.") {
			http.NotFound(w, r)
			return
		}
		var body []byte
		var contentType, filename string
		disposition := "attachment"
		switch ext {
		case "qr.png":
			// The same density-locked card qr.vcf serves, rendered server-side
			// with the already-vendored encoder so the dashboard's contact card
			// can show a scannable QR without shipping a client QR library.
			var card string
			if id == src.SelfID {
				if src.SelfQRVCard != nil {
					card, _ = src.SelfQRVCard()
				}
			} else if src.PeerQRVCard != nil {
				card, _ = src.PeerQRVCard(id)
			}
			// OWNER LAW 2026-07-31: every scannable card leads to the full
			// crypto identity (the link to the signed record, stack #4021) or
			// is not served at all — for SELF exactly as for peers.
			if strings.TrimSpace(card) == "" || !vcard.CardCarriesCryptoIdentity(card) {
				http.NotFound(w, r)
				return
			}
			png, err := vcard.VCardToQR(card, 320)
			if err != nil {
				http.Error(w, "qr render failed", http.StatusInternalServerError)
				return
			}
			body = png
			contentType = "image/png"
			filename = id + ".qr.png"
			disposition = "inline"
		case "qr.vcf":
			var card string
			if id == src.SelfID {
				if src.SelfQRVCard != nil {
					card, _ = src.SelfQRVCard()
				}
			} else if src.PeerQRVCard != nil {
				card, _ = src.PeerQRVCard(id)
			}
			// Same law as qr.png: no crypto identity, no scannable card.
			if strings.TrimSpace(card) == "" || !vcard.CardCarriesCryptoIdentity(card) {
				http.NotFound(w, r)
				return
			}
			body = []byte(card)
			contentType = "text/vcard; charset=utf-8"
			filename = id + ".qr.vcf"
		case "vcf":
			var card string
			if id == src.SelfID {
				if src.SelfVCard != nil {
					card, _ = src.SelfVCard()
				}
			} else if src.PeerVCard != nil {
				card, _ = src.PeerVCard(id)
			}
			if strings.TrimSpace(card) == "" {
				http.NotFound(w, r)
				return
			}
			body = []byte(card)
			contentType = "text/vcard; charset=utf-8"
			filename = id + ".vcf"
		case "epm":
			var epmBytes []byte
			if id == src.SelfID {
				if src.SelfEPM != nil {
					epmBytes = src.SelfEPM()
				}
			} else if src.PeerEPM != nil {
				epmBytes, _ = src.PeerEPM(id)
			}
			if len(epmBytes) == 0 {
				http.NotFound(w, r)
				return
			}
			body = epmBytes
			contentType = "application/x-flatbuffers"
			filename = id + ".epm"
		default:
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Content-Disposition", disposition+`; filename="`+filename+`"`)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(body)
		}
	})
}

func isWalletCallbackPath(requestPath string) bool {
	return requestPath == "/wallet/callback" ||
		requestPath == "/wallet/callback/" ||
		requestPath == "/wallet-callback.html"
}

// serveWalletCallback serves the pinner-generated callback document without
// mutation. It is deliberately separate from runtime-config injection and all
// SPA fallbacks: the wallet helper validates this callback URI exactly.
func serveWalletCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", walletCallbackCSP)
	w.Header().Set("Cross-Origin-Opener-Policy", "same-origin")
	w.Header().Set("Cross-Origin-Embedder-Policy", "require-corp")

	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(walletCallbackHTML)
	}
}

// uiMode selects which auth/login surface configuration the daemon runs with.
// The mode gates only the legacy wallet/login development surfaces.
type uiMode int

const (
	// uiModeConjunction is the SHIPPED default: no legacy login route, the
	// external isolated wallet presenter owns authorization.
	uiModeConjunction uiMode = iota
	// uiModeSpaceAware enables the legacy wallet login development surfaces —
	// dev / re-enablement only, never the shipped default.
	uiModeSpaceAware
)

func (m uiMode) String() string {
	if m == uiModeSpaceAware {
		return "spaceaware"
	}
	return "conjunction"
}

// resolveUIMode reads SDN_UI_MODE and returns the UI serving mode. Anything
// other than an explicit "spaceaware"/"full" opt-in yields the shipped
// default (empty, unset, "conjunction", or an unrecognized value).
func resolveUIMode() uiMode {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("SDN_UI_MODE"))) {
	case "spaceaware", "full", "spaceaware-full", "dev":
		return uiModeSpaceAware
	default:
		return uiModeConjunction
	}
}

// legacyWalletUIPathForMode strips legacy wallet configuration from the
// shipped server. This value is passed into auth.Handler as well as the
// optional static mount, so /api/auth/status and routing cannot disagree.
func legacyWalletUIPathForMode(mode uiMode, configuredPath string) string {
	if mode != uiModeSpaceAware {
		return ""
	}
	return strings.TrimSpace(configuredPath)
}

// registerLegacyWalletStaticFiles mounts the generic wallet bundle only for
// the explicitly selected SpaceAware development mode.
func registerLegacyWalletStaticFiles(mux *http.ServeMux, mode uiMode, configuredPath string) (string, bool) {
	walletUIPath := legacyWalletUIPathForMode(mode, configuredPath)
	if walletUIPath == "" {
		return "", false
	}
	serveRoot := auth.WalletUIStaticRoot(walletUIPath)
	if serveRoot == "" {
		serveRoot = walletUIPath
	}
	mux.Handle("/wallet-ui/", http.StripPrefix("/wallet-ui/", http.FileServer(http.Dir(serveRoot))))
	return serveRoot, true
}
