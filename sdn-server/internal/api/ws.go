package api

import (
	"encoding/binary"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/DSS"
	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/gorilla/websocket"

	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/syncwire"
)

const (
	maxWSTopicsPerConn   = 64
	maxWSFrameBytes      = 1 << 20 // 1 MiB max inbound /ws frame
	wsOutboundQueueDepth = 64
	defaultWSWriteTimeout = 5 * time.Second
)

var safeChannelOrOpsTopic = regexp.MustCompile(`^/spacedatanetwork/(channels/[A-Za-z0-9._-]{1,128}/(chat|presence)|ops/[A-Za-z0-9._-]{1,128}/(clock|presence|tracks|sig|signal|orders|cot|adjudication|belief/[A-Za-z0-9._-]{1,64}))$`)

func isValidWSTopic(raw string) bool {
	return safeChannelOrOpsTopic.MatchString(strings.TrimSpace(raw))
}

var wsUpgrader = websocket.Upgrader{
	ReadBufferSize:  4096,
	WriteBufferSize: 4096,
	// Gap B10.3(b): this handler is registered outside the /api/ prefix the
	// top-level auth wall's isAPIOrPlugin check inspects, so
	// cmd/spacedatanetwork/main.go self-gates the whole /ws route behind
	// RequireAuth(Standard) before a connection ever reaches here (same
	// pattern as /webui). CheckOrigin is a second, independent layer: a
	// same-origin-only check so a session cookie cannot be ridden by a
	// cross-origin page's browser-initiated WebSocket handshake (a classic
	// CSWSH — cross-site WebSocket hijacking — vector). There is no
	// separate configured-origins allowlist elsewhere in this codebase to
	// reuse, so "same host as the request" is the whole policy; a
	// same-origin connection can both subscribe AND publish (state-
	// changing: publish fans out into local and libp2p pubsub) — anonymous
	// or cross-origin READ-only access, if ever wanted, must be a
	// deliberate future decision, not an accidental default.
	CheckOrigin: checkSameOriginHost,
}

// checkSameOriginHost rejects a WebSocket upgrade whose Origin header names
// a different host than the request itself. Browsers always send Origin on
// a WebSocket handshake; non-browser clients (curl, server-side tooling,
// this codebase's own test dialers) typically omit it entirely and are let
// through, matching gorilla/websocket's own documented secure default.
func checkSameOriginHost(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

// /ws speaks binary FlatBuffer frames only; every message is one
// size-prefixed SDS frame.
//
//	client -> node: $DSS{REQUESTED_ACTION=Subscribe|Unsubscribe, SCHEMA_NAME}
//	                subscribes or unsubscribes; any other SDS record frame is
//	                a publish (schema = its file identifier).
//	node -> client: $DSS{SCHEMA_NAME, SUBSCRIBED} acknowledges; a delivered
//	                message is the published record frame verbatim; an error
//	                is one $QRP{KIND=Error} frame. Text frames are refused.

// $DSS dssAction values.
const (
	dssActionSubscribe   int8 = 2
	dssActionUnsubscribe int8 = 3
)

// dssAckFrame is the $DSS{SCHEMA_NAME, SUBSCRIBED} acknowledgement.
func dssAckFrame(schema string, subscribed bool) []byte {
	b := flatbuffers.NewBuilder(64)
	name := b.CreateString(schema)
	DSS.DSSStart(b)
	DSS.DSSAddSCHEMA_NAME(b, name)
	DSS.DSSAddSUBSCRIBED(b, subscribed)
	DSS.FinishSizePrefixedDSSBuffer(b, DSS.DSSEnd(b))
	return b.FinishedBytes()
}

func wsErrorFrame(code, msg string) []byte {
	return syncwire.ErrorFrame(syncwire.QRPStatusError, code, msg, http.StatusBadRequest, 0)
}

// wsConn wraps a single WebSocket connection with a bounded non-blocking
// outbound queue and dedicated writer goroutine so a stalled client can never
// block wsHub.broadcast or sibling subscribers (#3357, T-11).
type wsConn struct {
	conn         *websocket.Conn
	sendCh       chan []byte
	done         chan struct{}
	closeOnce    sync.Once
	closed       atomic.Bool
	writeTimeout time.Duration
	topics       map[string]struct{}
}

func newWSConn(conn *websocket.Conn, writeTimeout time.Duration) *wsConn {
	if writeTimeout <= 0 {
		writeTimeout = defaultWSWriteTimeout
	}
	return &wsConn{
		conn:         conn,
		sendCh:       make(chan []byte, wsOutboundQueueDepth),
		done:         make(chan struct{}),
		writeTimeout: writeTimeout,
	}
}

func (c *wsConn) close() {
	c.closeOnce.Do(func() {
		c.closed.Store(true)
		close(c.done)
		_ = c.conn.Close()
	})
}

func (c *wsConn) enqueue(frame []byte) bool {
	if c == nil || c.closed.Load() {
		return false
	}
	select {
	case <-c.done:
		return false
	case c.sendCh <- frame:
		return true
	default:
		// Outbound buffer full (stalled consumer): drop connection immediately
		// rather than blocking broadcast to healthy subscribers.
		c.close()
		return false
	}
}

func (c *wsConn) send(frame []byte) error {
	if !c.enqueue(frame) {
		return websocket.ErrCloseSent
	}
	return nil
}

func (c *wsConn) writeLoop(onClose func()) {
	defer func() {
		c.close()
		if onClose != nil {
			onClose()
		}
	}()
	for {
		select {
		case <-c.done:
			return
		case frame := <-c.sendCh:
			_ = c.conn.SetWriteDeadline(time.Now().Add(c.writeTimeout))
			if err := c.conn.WriteMessage(websocket.BinaryMessage, frame); err != nil {
				return
			}
		}
	}
}

// wsHub manages WebSocket connections, routing published messages to subscribers.
type wsHub struct {
	mu        sync.RWMutex
	subs      map[string][]*wsConn // schema -> connections
	publisher topicPublisher
	validator *sds.Validator
}

func newWSHub(publisher topicPublisher, validator *sds.Validator) *wsHub {
	return &wsHub{
		subs:      make(map[string][]*wsConn),
		publisher: publisher,
		validator: validator,
	}
}

// subscribe registers conn for the given schema or validated channel/ops topic.
// Returns false if the connection has already reached maxWSTopicsPerConn.
func (h *wsHub) subscribe(key string, c *wsConn) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if c.topics == nil {
		c.topics = make(map[string]struct{})
	}
	if _, exists := c.topics[key]; exists {
		return true
	}
	if len(c.topics) >= maxWSTopicsPerConn {
		return false
	}
	c.topics[key] = struct{}{}
	h.subs[key] = append(h.subs[key], c)
	return true
}

// unsubscribe removes conn from the given schema or topic.
func (h *wsHub) unsubscribe(key string, c *wsConn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if c.topics != nil {
		delete(c.topics, key)
	}
	existing := h.subs[key]
	filtered := existing[:0]
	for _, x := range existing {
		if x != c {
			filtered = append(filtered, x)
		}
	}
	h.subs[key] = filtered
}

// remove removes conn from all schema and topic subscriptions.
func (h *wsHub) remove(c *wsConn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c.topics = nil
	for key, conns := range h.subs {
		filtered := conns[:0]
		for _, x := range conns {
			if x != c {
				filtered = append(filtered, x)
			}
		}
		h.subs[key] = filtered
	}
}

// broadcast enqueues a frame non-blockingly to all connections subscribed to
// schema. Stalled clients whose bounded queue overflows are dropped and removed
// without blocking healthy subscribers (#3357, T-11).
func (h *wsHub) broadcast(schema string, frame []byte) {
	h.mu.RLock()
	conns := make([]*wsConn, len(h.subs[schema]))
	copy(conns, h.subs[schema])
	h.mu.RUnlock()

	var dropped []*wsConn
	for _, c := range conns {
		if !c.enqueue(frame) {
			dropped = append(dropped, c)
		}
	}
	for _, c := range dropped {
		h.remove(c)
	}
}

// WSHandler is an http.Handler that upgrades connections to WebSocket and
// handles subscribe / publish frames.
type WSHandler struct {
	hub          *wsHub
	writeTimeout atomic.Int64
}

// NewWSHandler creates a WSHandler with the given publisher and validator.
// The publisher may be nil (local delivery only); without a validator every
// frame is refused, since no schema can be resolved.
func NewWSHandler(publisher topicPublisher, validator *sds.Validator) *WSHandler {
	h := &WSHandler{hub: newWSHub(publisher, validator)}
	h.writeTimeout.Store(int64(defaultWSWriteTimeout))
	return h
}

// SetWriteTimeout overrides the per-message write deadline used to drop stalled
// /ws connections.
func (wh *WSHandler) SetWriteTimeout(d time.Duration) {
	if wh == nil || d <= 0 {
		return
	}
	wh.writeTimeout.Store(int64(d))
}

func ensureSizePrefixedWSFrame(frame []byte) []byte {
	if frames, err := SplitFrames(frame); err == nil && len(frames) == 1 {
		return frame
	}
	out := make([]byte, 4+len(frame))
	binary.LittleEndian.PutUint32(out[:4], uint32(len(frame)))
	copy(out[4:], frame)
	return out
}

// BroadcastSchema fans out a validated SDS record frame to every /ws client
// subscribed to schema (invoked by GossipSub and HTTP PublishHandler, #3320).
func (wh *WSHandler) BroadcastSchema(schema string, frame []byte) {
	if wh == nil || wh.hub == nil || len(frame) == 0 {
		return
	}
	wh.hub.broadcast(syncwire.NormalizeSchema(schema), ensureSizePrefixedWSFrame(frame))
}

// BroadcastTopic fans out a validated SDS frame to every /ws client subscribed
// to a channel or operational pubsub topic (#3320).
func (wh *WSHandler) BroadcastTopic(topic string, frame []byte) {
	if wh == nil || wh.hub == nil || len(frame) == 0 || !isValidWSTopic(topic) {
		return
	}
	wh.hub.broadcast(strings.TrimSpace(topic), ensureSizePrefixedWSFrame(frame))
}

func (wh *WSHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn, err := wsUpgrader.Upgrade(w, r, nil)
	if err != nil {
		// Upgrade already wrote the error response.
		return
	}

	conn.SetReadLimit(maxWSFrameBytes)
	c := newWSConn(conn, time.Duration(wh.writeTimeout.Load()))
	go c.writeLoop(func() { wh.hub.remove(c) })
	defer func() {
		wh.hub.remove(c)
		c.close()
	}()

	for {
		kind, raw, err := conn.ReadMessage()
		if err != nil {
			break
		}
		if kind != websocket.BinaryMessage {
			_ = c.send(wsErrorFrame("text_frame_refused", "/ws takes binary size-prefixed FlatBuffer frames only"))
			continue
		}
		frames, err := SplitFrames(raw)
		if err != nil || len(frames) != 1 {
			_ = c.send(wsErrorFrame("invalid_frame", "each message is exactly one size-prefixed SDS frame"))
			continue
		}
		frame := frames[0]
		if wh.hub.validator == nil {
			_ = c.send(wsErrorFrame("service_unavailable", "the schema index is not available"))
			continue
		}
		if len(frame) >= frameIdentifierOffset+frameIdentifierLength && DSS.SizePrefixedDSSBufferHasIdentifier(frame) {
			if err := sds.VerifySizePrefixedStructure(SyncSchemaName, frame); err != nil {
				_ = c.send(wsErrorFrame("invalid_frame", "malformed $DSS frame: "+err.Error()))
				continue
			}
			request := DSS.GetSizePrefixedRootAsDSS(frame, 0)
			rawTarget := strings.TrimSpace(string(request.SCHEMA_NAME()))
			action := int8(request.REQUESTED_ACTION())
			if action == dssActionSubscribe || action == dssActionUnsubscribe {
				subKey := ""
				if isValidWSTopic(rawTarget) {
					subKey = rawTarget
				} else {
					schema := syncwire.NormalizeSchema(rawTarget)
					if err := sds.ValidateSchemaName(schema); err != nil {
						_ = c.send(wsErrorFrame("invalid_schema", "invalid schema or topic: "+err.Error()))
						continue
					}
					subKey = schema
				}
				if action == dssActionSubscribe {
					if !wh.hub.subscribe(subKey, c) {
						_ = c.send(wsErrorFrame("subscription_limit", "maximum topic subscriptions per connection exceeded"))
						continue
					}
				} else {
					wh.hub.unsubscribe(subKey, c)
				}
				_ = c.send(dssAckFrame(subKey, action == dssActionSubscribe))
				continue
			}
		}
		schema, ok := recordFrameSchema(wh.hub.validator, frame)
		if !ok {
			_ = c.send(wsErrorFrame("invalid_schema", "the frame's file identifier names no known standard"))
			continue
		}
		if err := wh.hub.validator.Validate(r.Context(), schema, frame); err != nil {
			_ = c.send(wsErrorFrame("validation_failed", "validation failed: "+err.Error()))
			continue
		}
		// Local subscribers first (same process), then libp2p pubsub.
		wh.hub.broadcast(schema, frame)
		if wh.hub.publisher != nil {
			_, _ = publishSchemaPubSubMessage(r.Context(), wh.hub.publisher, schema, frame)
		}
	}
}
