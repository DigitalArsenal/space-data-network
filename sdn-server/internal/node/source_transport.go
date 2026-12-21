package node

// Libp2p request/response connector for proxied sources (stack #2388).
//
// Protocol: /sdn/source/1
// Wire framing (pure FlatBuffers, zero JSON):
//   request:  [u32le len][$HTQ HttpRequest]
//   response: [u32le len][$HTR HttpResponse]
//
// The host stays connectors-only: it verifies that the request targets a public
// route in the source route class (/api/v1/source, /api/v1/source/<id>, or
// /api/v1/source/<id>/records) and dispatches it through the node's exact same
// mounted handler chain as HTTP (SourceHandler for $DSR metadata;
// flowrt/httpmount.go + answerSeal for data_proxy records). The data_proxy flow
// parses the query / $QRP body; the host does not.

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"runtime/debug"
	"strings"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	libp2pprotocol "github.com/libp2p/go-libp2p/core/protocol"

	"github.com/spacedatanetwork/sdn-server/internal/httpabi"
	"github.com/spacedatanetwork/sdn-server/internal/sources"
	"github.com/spacedatanetwork/sdn-server/internal/streamseal"
	"github.com/spacedatanetwork/sdn-server/internal/syncwire"
)

// SourceProtocolID is the libp2p stream protocol for proxied source metadata
// ($DSR) and pass-through data_proxy record queries ($QRP -> $QRP + records +
// $SSG).
const SourceProtocolID libp2pprotocol.ID = "/sdn/source/1"

const (
	sourceFrameStreamMediaType = "application/vnd.sdn.flatbuffers.stream"
	maxSourceRequestBytes      = 1 << 20  // 1 MiB ($HTQ + optional $QRP body)
	maxSourceResponseBytes     = 64 << 20 // 64 MiB ($HTR + $QRP page + records + $SSG)
	sourceStreamTimeout        = 30 * time.Second
	sourceMaxConcurrency       = 32
)

var allowedSourceRequestHeaders = map[string]string{
	"accept":        "Accept",
	"content-type":  "Content-Type",
	"if-none-match": "If-None-Match",
}

var droppedSourceResponseHeaders = map[string]bool{
	"connection":          true,
	"keep-alive":          true,
	"proxy-authenticate":  true,
	"proxy-authorization": true,
	"set-cookie":          true,
	"te":                  true,
	"trailer":             true,
	"transfer-encoding":   true,
	"upgrade":             true,
}

type boundedSourceResponse struct {
	header   http.Header
	body     bytes.Buffer
	status   int
	overflow bool
}

func (w *boundedSourceResponse) Header() http.Header { return w.header }

func (w *boundedSourceResponse) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

func (w *boundedSourceResponse) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.body.Len()+len(p) > maxSourceResponseBytes {
		w.overflow = true
		return 0, fmt.Errorf("source response exceeds %d bytes", maxSourceResponseBytes)
	}
	return w.body.Write(p)
}

func (w *boundedSourceResponse) Flush() {}

// RegisterSourceTransport mounts the /sdn/source/1 libp2p handler on this
// node's host, dispatching public source-route requests into handler.
func (n *Node) RegisterSourceTransport(handler http.Handler, public func(method, path string) bool) {
	if n == nil || n.host == nil || handler == nil {
		return
	}
	RegisterSourceTransport(n.host, handler, public)
}

// RegisterSourceTransport mounts the /sdn/source/1 libp2p handler on h.
func RegisterSourceTransport(h host.Host, handler http.Handler, public func(method, path string) bool) {
	if h == nil || handler == nil {
		return
	}
	slots := make(chan struct{}, sourceMaxConcurrency)
	h.SetStreamHandler(SourceProtocolID, func(stream network.Stream) {
		defer stream.Close()
		defer func() {
			if recovered := recover(); recovered != nil {
				log.Errorf("source stream from %s dropped: handler panicked: %v\n%s",
					remotePeerLabel(stream), recovered, debug.Stack())
				_ = stream.Reset()
			}
		}()

		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			writeSourceError(stream, http.StatusServiceUnavailable, "busy", "source stream concurrency limit reached")
			return
		}

		_ = stream.SetDeadline(time.Now().Add(sourceStreamTimeout))

		rawReq, err := readSourceFrame(stream, maxSourceRequestBytes)
		if err != nil {
			log.Warnf("source stream from %s refused: %v", remotePeerLabel(stream), err)
			writeSourceError(stream, http.StatusBadRequest, "bad_request", "malformed source request frame")
			return
		}

		req, err := httpabi.DecodeRequest(rawReq)
		if err != nil {
			writeSourceError(stream, http.StatusBadRequest, "bad_request", "request frame is not a valid $HTQ")
			return
		}

		method := strings.ToUpper(strings.TrimSpace(req.Method))
		if method != http.MethodGet && method != http.MethodPost {
			writeSourceError(stream, http.StatusMethodNotAllowed, "method_not_allowed", "only GET and POST are supported on /sdn/source/1")
			return
		}
		if method == http.MethodGet && len(req.Body) > 0 {
			writeSourceError(stream, http.StatusBadRequest, "bad_request", "GET source requests must not carry a body")
			return
		}

		if strings.ContainsAny(req.Path, "?#\\") || strings.Contains(req.Path, "..") {
			writeSourceError(stream, http.StatusBadRequest, "bad_request", "invalid source request path")
			return
		}
		target := req.Path
		if req.Query != "" {
			target = req.Path + "?" + req.Query
		}
		if !streamseal.ValidTarget(target) {
			writeSourceError(stream, http.StatusBadRequest, "bad_request", "invalid source request target")
			return
		}

		parsedURL, err := url.ParseRequestURI(target)
		if err != nil || parsedURL.Scheme != "" || parsedURL.Host != "" || parsedURL.Fragment != "" || strings.Contains(parsedURL.Path, "..") {
			writeSourceError(stream, http.StatusBadRequest, "bad_request", "malformed source request target")
			return
		}

		rawIsMeta := sources.IsMetadataRoute(req.Path)
		_, rawIsRec := sources.RecordsRouteID(req.Path)
		parsedIsMeta := sources.IsMetadataRoute(parsedURL.Path)
		_, parsedIsRec := sources.RecordsRouteID(parsedURL.Path)

		if !((rawIsMeta && parsedIsMeta) || (rawIsRec && parsedIsRec)) {
			writeSourceError(stream, http.StatusNotFound, "not_found", "path is outside the /api/v1/source route class")
			return
		}
		if rawIsMeta && method != http.MethodGet {
			writeSourceError(stream, http.StatusMethodNotAllowed, "method_not_allowed", "source metadata routes accept GET only")
			return
		}
		if public != nil && !public(method, parsedURL.Path) {
			writeSourceError(stream, http.StatusNotFound, "not_found", fmt.Sprintf("this node serves no public source at %q", parsedURL.Path))
			return
		}

		ctx, cancel := context.WithTimeout(context.Background(), sourceStreamTimeout)
		defer cancel()

		var bodyReader io.Reader = http.NoBody
		if len(req.Body) > 0 {
			bodyReader = bytes.NewReader(req.Body)
		}
		local, err := http.NewRequestWithContext(ctx, method, "http://sdn-peer"+target, bodyReader)
		if err != nil {
			writeSourceError(stream, http.StatusBadRequest, "bad_request", "failed to construct source request")
			return
		}
		if local.Body == nil {
			local.Body = http.NoBody
		}
		local.RequestURI = target
		local.ContentLength = int64(len(req.Body))
		local.RemoteAddr = "libp2p:" + remotePeerLabel(stream)
		for _, hdr := range req.Headers {
			canonical, ok := allowedSourceRequestHeaders[strings.ToLower(strings.TrimSpace(hdr.Name))]
			if ok {
				local.Header.Add(canonical, hdr.Value)
			}
		}
		// Never apply loopback console trust to peer streams.
		local.Header.Set("Forwarded", `for="_libp2p"`)

		rec := &boundedSourceResponse{header: make(http.Header)}
		handler.ServeHTTP(rec, local)
		if rec.overflow {
			writeSourceError(stream, http.StatusBadGateway, "response_too_large", "source response exceeded stream limit")
			return
		}

		status := rec.status
		if status == 0 {
			status = http.StatusOK
		}
		respHeaders := make([]httpabi.Header, 0, len(rec.header))
		for name, values := range rec.header {
			lower := strings.ToLower(name)
			if droppedSourceResponseHeaders[lower] {
				continue
			}
			for _, value := range values {
				respHeaders = append(respHeaders, httpabi.Header{Name: lower, Value: value})
			}
		}
		encoded := httpabi.EncodeResponse(&httpabi.Response{
			Status:  uint16(status),
			Headers: respHeaders,
			Body:    rec.body.Bytes(),
		})
		if err := writeSourceFrame(stream, encoded); err != nil {
			log.Warnf("source stream reply to %s failed: %v", remotePeerLabel(stream), err)
			_ = stream.Reset()
		}
	})
}

// QueryPeerSource sends one $HTQ request over /sdn/source/1 to target and
// returns the decoded $HTR response (status, headers, and exact body bytes).
func (n *Node) QueryPeerSource(ctx context.Context, target peer.ID, req *httpabi.Request) (*httpabi.Response, error) {
	if n == nil || n.host == nil {
		return nil, errors.New("node host is unavailable")
	}
	return QueryPeerSource(ctx, n.host, target, req)
}

// QueryPeerSource sends one $HTQ request over /sdn/source/1 using h.
func QueryPeerSource(ctx context.Context, h host.Host, target peer.ID, req *httpabi.Request) (*httpabi.Response, error) {
	if h == nil {
		return nil, errors.New("libp2p host is nil")
	}
	if req == nil {
		return nil, errors.New("source request is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, sourceStreamTimeout)
		defer cancel()
	}

	stream, err := h.NewStream(ctx, target, SourceProtocolID)
	if err != nil {
		return nil, fmt.Errorf("open %s stream to %s: %w", SourceProtocolID, target, err)
	}
	defer stream.Close()

	stopReset := context.AfterFunc(ctx, func() { _ = stream.Reset() })
	defer stopReset()

	if deadline, ok := ctx.Deadline(); ok {
		_ = stream.SetDeadline(deadline)
	}

	payload := httpabi.EncodeRequest(req)
	if len(payload) > maxSourceRequestBytes {
		return nil, fmt.Errorf("source request exceeds %d bytes", maxSourceRequestBytes)
	}
	if err := writeSourceFrame(stream, payload); err != nil {
		_ = stream.Reset()
		return nil, fmt.Errorf("write source request: %w", err)
	}
	if err := stream.CloseWrite(); err != nil {
		_ = stream.Reset()
		return nil, fmt.Errorf("half-close source request stream: %w", err)
	}

	rawResp, err := readSourceFrame(stream, maxSourceResponseBytes)
	if err != nil {
		_ = stream.Reset()
		return nil, fmt.Errorf("read source response: %w", err)
	}
	resp, err := httpabi.DecodeResponse(rawResp)
	if err != nil {
		return nil, fmt.Errorf("decode source $HTR response: %w", err)
	}
	return resp, nil
}

func readSourceFrame(r io.Reader, maxBytes int) ([]byte, error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return nil, err
	}
	size := int(binary.LittleEndian.Uint32(lenBuf[:]))
	if size <= 0 || size > maxBytes {
		return nil, fmt.Errorf("frame length %d outside 1..%d", size, maxBytes)
	}
	buf := make([]byte, size)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func writeSourceFrame(w io.Writer, payload []byte) error {
	if len(payload) == 0 || len(payload) > maxSourceResponseBytes {
		return fmt.Errorf("frame length %d outside bounds", len(payload))
	}
	var lenBuf [4]byte
	binary.LittleEndian.PutUint32(lenBuf[:], uint32(len(payload)))
	if _, err := w.Write(lenBuf[:]); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

func writeSourceError(stream network.Stream, status int, code, msg string) {
	body := syncwire.ErrorFrame(syncwire.QRPStatusError, code, msg, status, 0)
	encoded := httpabi.EncodeResponse(&httpabi.Response{
		Status: uint16(status),
		Headers: []httpabi.Header{
			{Name: "cache-control", Value: "no-store"},
			{Name: "content-type", Value: sourceFrameStreamMediaType},
		},
		Body: body,
	})
	_ = writeSourceFrame(stream, encoded)
}

func remotePeerLabel(stream network.Stream) string {
	if stream == nil || stream.Conn() == nil {
		return "unknown"
	}
	return stream.Conn().RemotePeer().String()
}
