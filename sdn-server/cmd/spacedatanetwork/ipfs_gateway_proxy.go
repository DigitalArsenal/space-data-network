package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"

	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
)

// onlyIfCached is the IPFS gateway request directive (Cache-Control) that makes
// Kubo answer only from content it already holds and refuse — 412 Precondition
// Failed, immediately — anything it would have to fetch from the network.
const onlyIfCached = "only-if-cached"

// newIPFSGatewayProxy builds the same-origin /ipfs/* proxy in front of the
// node's Kubo HTTP gateway. The node exposes the gateway so its own dashboard
// can read the shards, manifests and archives this node holds; it must not be
// a public fetch gateway that pulls arbitrary CIDs from the network on behalf
// of anonymous callers (SEC-04). Every proxied request therefore carries
// only-if-cached, and a 412 from Kubo is reported as 404: this node does not
// hold that content. An EPM is held in the record store whether or not Kubo has
// its block (it does not keep the unpinned ones), so record answers for those;
// nil when there is no store.
//
// The gateway owns the CORS headers on /ipfs/. /ipfs/ is on the public access
// list, so the admin middleware has already written its own
// Access-Control-Allow-Origin before this handler runs; the reverse proxy then
// adds the gateway's, and a response carrying two values is refused by every
// browser (SpaceAware terrain tiles and water mask went dark that way). The
// earlier header set is dropped so exactly one survives.
func newIPFSGatewayProxy(target *url.URL, record func(cid string) []byte) http.Handler {
	proxy := httputil.NewSingleHostReverseProxy(target)
	director := proxy.Director
	proxy.Director = func(req *http.Request) {
		director(req)
		req.Header.Del("Origin")
		req.Header.Del("Referer")
		req.Header.Del("User-Agent")
		req.Header.Set("Cache-Control", onlyIfCached)
	}
	proxy.ModifyResponse = func(resp *http.Response) error {
		normalizeIPFSGatewayCORSHeaders(resp.Header)
		stripVaryOrigin(resp.Header)
		resp.Header.Del("Set-Cookie")
		resp.Header.Set("Cross-Origin-Resource-Policy", "cross-origin")
		resp.Header.Set("X-Content-Type-Options", "nosniff")
		if resp.StatusCode == http.StatusPreconditionFailed && record != nil {
			if data := record(strings.TrimPrefix(resp.Request.URL.Path, "/ipfs/")); len(data) > 0 {
				_ = resp.Body.Close()
				resp.StatusCode, resp.Status = http.StatusOK, "200 OK"
				resp.Body, resp.ContentLength = io.NopCloser(bytes.NewReader(data)), int64(len(data))
				resp.Header.Set("Content-Length", strconv.Itoa(len(data)))
				resp.Header.Set("Content-Type", "application/octet-stream")
			}
		}
		if resp.StatusCode == http.StatusPreconditionFailed {
			resp.StatusCode = http.StatusNotFound
			resp.Status = "404 Not Found"
			resp.Header.Set("X-SDN-IPFS", "not-held")
			resp.Header.Set("Cache-Control", "no-store")
			return nil
		}
		if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent {
			resp.Header.Set("Cache-Control", immutableArtifactCache)
		}
		return nil
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		http.Error(w, "upstream IPFS gateway unavailable", http.StatusBadGateway)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, name := range ipfsGatewayCORSHeaders {
			w.Header().Del(name)
		}
		stripVaryOrigin(w.Header())
		proxy.ServeHTTP(w, r)
	})
}

// epmByCID is a stored EPM, encrypted or in the clear, by its address.
func epmByCID(store *storage.FlatSQLStore) func(cid string) []byte {
	if store == nil {
		return nil
	}
	return func(cid string) []byte {
		if !strings.HasPrefix(cid, "bafkrei") {
			return nil
		}
		for _, schema := range []string{sds.SealedSchemaName("EPM.fbs"), "EPM.fbs"} {
			if data, err := store.Get(schema, cid); err == nil {
				return data
			}
		}
		return nil
	}
}

var ipfsGatewayCORSHeaders = []string{
	"Access-Control-Allow-Origin",
	"Access-Control-Allow-Methods",
	"Access-Control-Allow-Headers",
	"Access-Control-Expose-Headers",
	"Access-Control-Allow-Credentials",
	"Access-Control-Max-Age",
}
