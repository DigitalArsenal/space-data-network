package api

// Source metadata routes (stack #2365): the $DSR the node holds for each
// external source a data_proxy flow serves by pass-through.
//
//	GET /api/v1/source        every source's $DSR, ordered by SOURCE_ID
//	GET /api/v1/source/{id}   one source's $DSR
//
// Both answer a size-prefixed FlatBuffer stream like the other typed routes.
// The records of a source, GET|POST /api/v1/source/{id}/records, are not
// served here: each is the HTTP trigger of that source's data_proxy flow,
// mounted through flows.mounts. The flow turns the request into upstream
// requests in WASM and streams the translated records back. The node stores
// none.
//
// Answers are shared-cacheable (the route class is public): a strong ETag,
// Cache-Control from the $DSR's own REFRESH_CADENCE_S, and no Set-Cookie or
// Vary: Origin (SourceRouteClass, applied in front of the mux).

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"

	"github.com/spacedatanetwork/sdn-server/internal/sources"
)

// sourceDefaultCadenceS is the freshness window of a $DSR that states no
// REFRESH_CADENCE_S (0 = not scheduled): it changes only when its proxy
// writes it again.
const sourceDefaultCadenceS = 300

// SourceHandler serves the source metadata routes.
type SourceHandler struct {
	sources *sources.Store
}

// NewSourceHandler returns the handler over the node's source store.
func NewSourceHandler(store *sources.Store) *SourceHandler {
	return &SourceHandler{sources: store}
}

// RegisterRoutes mounts the list and the one-source read.
func (h *SourceHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET "+sources.RoutePrefix, h.handleList)
	mux.HandleFunc("GET "+sources.RoutePrefix+"/{id}", h.handleOne)
}

func (h *SourceHandler) handleList(w http.ResponseWriter, r *http.Request) {
	all, err := h.sources.List()
	if err != nil {
		WriteErrorFrame(w, http.StatusInternalServerError, "internal", "read source metadata: "+err.Error(), 0)
		return
	}
	writeSources(w, r, all)
}

func (h *SourceHandler) handleOne(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	source, found, err := h.sources.Get(id)
	if err != nil {
		WriteErrorFrame(w, http.StatusInternalServerError, "internal", "read source metadata: "+err.Error(), 0)
		return
	}
	if !found {
		WriteErrorFrame(w, http.StatusNotFound, "not_found", fmt.Sprintf("this node serves no source %q", id), 0)
		return
	}
	writeSources(w, r, []sources.Source{source})
}

// writeSources answers the $DSR records as one cacheable frame stream. The
// ETag names exactly the records served; max-age is the shortest refresh
// cadence among them, so no answer outlives its freshest source.
func writeSources(w http.ResponseWriter, r *http.Request, all []sources.Source) {
	sum := sha256.New()
	cadence := uint32(0)
	frames := make([][]byte, 0, len(all))
	for _, source := range all {
		fmt.Fprintf(sum, "%s\x00%s\x00", source.ID, source.CID)
		c := source.RefreshCadenceS
		if c == 0 {
			c = sourceDefaultCadenceS
		}
		if cadence == 0 || c < cadence {
			cadence = c
		}
		frame := make([]byte, 4+len(source.Record))
		binary.LittleEndian.PutUint32(frame, uint32(len(source.Record)))
		copy(frame[4:], source.Record)
		frames = append(frames, frame)
	}
	if cadence == 0 {
		cadence = sourceDefaultCadenceS
	}
	etag := `"` + hex.EncodeToString(sum.Sum(nil)) + `"`
	hdr := w.Header()
	hdr.Set("ETag", etag)
	hdr.Set("Cache-Control", SourceCacheControl(cadence))
	hdr.Set("X-SDN-Schema", "DSR")
	if match := r.Header.Get("If-None-Match"); match != "" && etagMatches(match, etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	WriteFrameStream(w, http.StatusOK, frames, nil)
}

// SourceCacheControl is the shared-cache policy of a source answer fresh for
// cadenceS seconds: served stale while it revalidates for one more cadence,
// and for a day when the node errors.
func SourceCacheControl(cadenceS uint32) string {
	return fmt.Sprintf("public, max-age=%d, stale-while-revalidate=%d, stale-if-error=86400", cadenceS, cadenceS)
}

// SourceRouteClass wraps a response so that every answer in the source route
// class, host- or flow-served, is shared-cacheable. It allows any origin and
// drops Set-Cookie and Vary: Origin, which would keep a CDN from caching the
// answer or split it per origin. It leaves the answer's own Cache-Control
// and ETag alone.
func SourceRouteClass(w http.ResponseWriter) http.ResponseWriter {
	return &sourceClassWriter{ResponseWriter: w}
}

type sourceClassWriter struct {
	http.ResponseWriter
	wrote bool
}

func (s *sourceClassWriter) clean() {
	if s.wrote {
		return
	}
	s.wrote = true
	hdr := s.ResponseWriter.Header()
	hdr.Set("Access-Control-Allow-Origin", "*")
	hdr.Set("Cross-Origin-Resource-Policy", "cross-origin")
	hdr.Del("Set-Cookie")
	var kept []string
	for _, raw := range hdr.Values("Vary") {
		for _, token := range strings.Split(raw, ",") {
			token = strings.TrimSpace(token)
			if token != "" && !strings.EqualFold(token, "Origin") {
				kept = append(kept, token)
			}
		}
	}
	hdr.Del("Vary")
	if len(kept) > 0 {
		hdr.Set("Vary", strings.Join(kept, ", "))
	}
}

func (s *sourceClassWriter) WriteHeader(status int) {
	s.clean()
	s.ResponseWriter.WriteHeader(status)
}

func (s *sourceClassWriter) Write(b []byte) (int, error) {
	s.clean()
	return s.ResponseWriter.Write(b)
}

// Flush keeps flow-streamed records streaming through the wrapper.
func (s *sourceClassWriter) Flush() {
	s.clean()
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the connection.
func (s *sourceClassWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }
