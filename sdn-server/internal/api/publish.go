package api

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/abac"
	"github.com/spacedatanetwork/sdn-server/internal/auth"
	"github.com/spacedatanetwork/sdn-server/internal/config"
	"github.com/spacedatanetwork/sdn-server/internal/logservice"
	"github.com/spacedatanetwork/sdn-server/internal/peers"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
)

// StorageQuotaManager enforces per-peer storage limits.
type StorageQuotaManager struct {
	store             *storage.FlatSQLStore
	defaultQuotaBytes int64
	schemaMaxBytes    map[string]int64
	peerQuotas        map[string]int64
	mu                sync.RWMutex
}

// NewStorageQuotaManager creates a new quota manager.
func NewStorageQuotaManager(store *storage.FlatSQLStore, defaultQuota int64) *StorageQuotaManager {
	return &StorageQuotaManager{
		store:             store,
		defaultQuotaBytes: defaultQuota,
		schemaMaxBytes:    make(map[string]int64),
		peerQuotas:        make(map[string]int64),
	}
}

// SetPeerQuota sets a per-peer storage quota override.
func (q *StorageQuotaManager) SetPeerQuota(peerID string, bytes int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.peerQuotas[peerID] = bytes
}

// CheckQuota verifies a peer has quota remaining for a write of dataSize bytes.
func (q *StorageQuotaManager) CheckQuota(peerID string, dataSize int) error {
	q.mu.RLock()
	quota, ok := q.peerQuotas[peerID]
	if !ok {
		quota = q.defaultQuotaBytes
	}
	q.mu.RUnlock()

	used, err := q.store.PeerStorageBytes(peerID)
	if err != nil {
		return fmt.Errorf("failed to check storage usage: %w", err)
	}

	if used+int64(dataSize) > quota {
		return fmt.Errorf("storage quota exceeded: %d used + %d new > %d limit", used, dataSize, quota)
	}

	return nil
}

// TipPublisher is an optional interface for announcing new data via PNM.
type TipPublisher interface {
	PublishTip(ctx context.Context, schema, cid string) error
}

// PublishHandler accepts data writes from authenticated peers.
type PublishHandler struct {
	store        *storage.FlatSQLStore
	validator    *sds.Validator
	quotas       *StorageQuotaManager
	cfg          *config.PublishingConfig
	authHandler  *auth.Handler
	logService   *logservice.Service
	policyEngine auth.PolicyEngine              // optional; nil = policies disabled
	blockstore   RecordBlockstore               // optional; nil = records stay in the record store only
	onPublished  func(schema string, data []byte) // optional; nil = no live /ws or gossip fan-out hook
	diskGuard    *DiskHealthGuard                 // optional; nil = no free-disk publish floor gate
	open         openLane
	readerKey    func(peerID string) ([]byte, error) // optional; nil = records can be encrypted for this node only
}

// NewPublishHandler creates a new publish handler.
func NewPublishHandler(
	store *storage.FlatSQLStore,
	validator *sds.Validator,
	quotas *StorageQuotaManager,
	cfg *config.PublishingConfig,
	authHandler *auth.Handler,
) *PublishHandler {
	return &PublishHandler{
		store:       store,
		validator:   validator,
		quotas:      quotas,
		cfg:         cfg,
		authHandler: authHandler,
	}
}

// SetPolicyEngine attaches an ABAC policy engine.  When set, every publish
// request is evaluated against the policy after the trust-level gate.
// Pass nil to disable (default).
func (h *PublishHandler) SetPolicyEngine(engine auth.PolicyEngine) {
	h.policyEngine = engine
}

// SetLogService sets the publication log service for PLG entry creation.
func (h *PublishHandler) SetLogService(ls *logservice.Service) {
	h.logService = ls
}

// SetOnPublished attaches a schema-agnostic fan-out hook invoked after a
// record is validated and stored (e.g. local /ws broadcast + GossipSub, #3320).
func (h *PublishHandler) SetOnPublished(fn func(schema string, data []byte)) {
	h.onPublished = fn
}

// SetDiskGuard attaches the free-disk publish floor guard (stack #3252).
func (h *PublishHandler) SetDiskGuard(guard *DiskHealthGuard) {
	h.diskGuard = guard
}

func (h *PublishHandler) publishAdmissionError() (int, string) {
	if !h.cfg.Enabled {
		return http.StatusForbidden, "data publishing is disabled on this node"
	}
	if h.diskGuard != nil {
		if err := h.diskGuard.RequirePublishSpace("data publish"); err != nil {
			return http.StatusInsufficientStorage, err.Error()
		}
	}
	return 0, ""
}

// RegisterRoutes registers publish API routes.
func (h *PublishHandler) RegisterRoutes(mux *http.ServeMux) {
	if h.authHandler == nil {
		panic("PublishHandler.RegisterRoutes requires an authentication handler")
	}
	minTrust := peers.Standard
	if h.cfg.MinTrustLevel != "" {
		if parsed, err := peers.ParseTrustLevel(h.cfg.MinTrustLevel); err == nil {
			minTrust = parsed
		}
	}

	protect := func(next http.HandlerFunc) http.HandlerFunc {
		return h.authHandler.RequireAuth(minTrust, next)
	}
	// The single-record route also serves publishing.open_schemas without a
	// node session (publish_open.go); batches always need one.
	mux.HandleFunc(publishPath, h.openOr(protect, h.handlePublish))
	mux.HandleFunc("/api/v1/data/publish/batch/", protect(h.handlePublishBatch))
}

// RegisterUnauthenticatedRoutes explicitly mounts publishing for a node whose
// operator disabled admin authentication. The supplied principal is recorded
// as the publisher identity for quotas, provenance, and audit instead of
// silently falling through to another /api/v1/data/ handler.
func (h *PublishHandler) RegisterUnauthenticatedRoutes(mux *http.ServeMux, principal string) {
	principal = strings.TrimSpace(principal)
	if principal == "" {
		panic("PublishHandler.RegisterUnauthenticatedRoutes requires an audit principal")
	}
	session := &auth.Session{XPub: principal, TrustLevel: peers.Untrusted}
	h.registerRoutes(mux, func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			ctx := auth.ContextWithSession(r.Context(), session)
			next(w, r.WithContext(ctx))
		}
	})
}

// RegisterLocalLaneRoutes mounts the publish routes on a PRIVATE mux that is
// served by a separate, loopback-bound listener (config publishing.local_publish_addr)
// for a data pipeline running ON this host. It is the ONLY unauthenticated write
// lane on a node that has admin auth enabled.
//
// SECURITY — why this is a second socket and not an exemption on the public one:
// nginx reverse-proxies the public listener, so a request from the internet already
// reaches the daemon with RemoteAddr 127.0.0.1. Any "loopback ⇒ trusted" rule on
// the public listener would hand writes to the entire internet, and X-Forwarded-For
// / X-Real-IP are attacker-controlled and can never carry an auth decision. The
// authority here comes from the SOCKET — a listener bound to a loopback address that
// the reverse proxy does not forward to — not from an inspected client address.
//
// The loopback check below is defence in depth, not the primary control: it fails
// closed if the listener is ever misconfigured onto a routable interface, and it
// rejects any request bearing proxy headers, which would mean someone has put a
// reverse proxy in front of this lane.
func (h *PublishHandler) RegisterLocalLaneRoutes(mux *http.ServeMux, principal string) {
	principal = strings.TrimSpace(principal)
	if principal == "" {
		panic("PublishHandler.RegisterLocalLaneRoutes requires an audit principal")
	}
	session := &auth.Session{XPub: principal, TrustLevel: peers.Admin}

	protect := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if err := requireLoopbackClient(r); err != nil {
				writeError(w, http.StatusForbidden, "local publish lane: "+err.Error())
				return
			}
			ctx := auth.ContextWithSession(r.Context(), session)
			next(w, r.WithContext(ctx))
		}
	}

	h.registerRoutes(mux, protect)

	// Query-param alias so an operator/pipeline can name the schema without
	// building a path: POST /api/v1/admin/publish?schema=OMM.fbs&source_name=...
	mux.HandleFunc("/api/v1/admin/publish", protect(h.aliasPublish("/api/v1/data/publish/", h.handlePublish)))
	mux.HandleFunc("/api/v1/admin/publish/batch", protect(h.aliasPublish("/api/v1/data/publish/batch/", h.handlePublishBatch)))
}

// aliasPublish adapts ?schema=NAME to the path-based publish handlers.
func (h *PublishHandler) aliasPublish(prefix string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		schema := strings.TrimSpace(r.URL.Query().Get("schema"))
		if schema == "" {
			writeError(w, http.StatusBadRequest, "missing schema query parameter")
			return
		}
		if err := sds.ValidateSchemaName(schema); err != nil {
			writeError(w, http.StatusBadRequest, "invalid schema name: "+err.Error())
			return
		}
		rewritten := r.Clone(r.Context())
		rewritten.URL.Path = prefix + schema
		next(w, rewritten)
	}
}

// requireLoopbackClient rejects anything that did not come from a process on this
// host over the loopback interface. See RegisterLocalLaneRoutes for why this is a
// backstop rather than the primary control.
func requireLoopbackClient(r *http.Request) error {
	// A proxy header on the private lane means a reverse proxy has been placed in
	// front of it — exactly the misconfiguration this lane must never survive.
	// We do not parse these headers (they are forgeable); their mere presence is
	// disqualifying.
	for _, header := range []string{"X-Forwarded-For", "X-Real-IP", "Forwarded", "X-Forwarded-Host"} {
		if r.Header.Get(header) != "" {
			return fmt.Errorf("request carries %s: this lane must never be reverse-proxied", header)
		}
	}

	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(strings.TrimSpace(host))
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("client %q is not on the loopback interface", r.RemoteAddr)
	}
	return nil
}

func (h *PublishHandler) registerRoutes(mux *http.ServeMux, protect func(http.HandlerFunc) http.HandlerFunc) {
	mux.HandleFunc("/api/v1/data/publish/", protect(h.handlePublish))
	mux.HandleFunc("/api/v1/data/publish/batch/", protect(h.handlePublishBatch))
}

func (h *PublishHandler) handlePublish(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if status, msg := h.publishAdmissionError(); status != 0 {
		writeError(w, status, msg)
		return
	}

	// Extract schema from URL: /api/v1/data/publish/{schema}
	schema := strings.TrimPrefix(r.URL.Path, "/api/v1/data/publish/")
	schema = strings.TrimSuffix(schema, "/")
	if schema == "" {
		writeError(w, http.StatusBadRequest, "missing schema in URL path")
		return
	}

	if err := sds.ValidateSchemaName(schema); err != nil {
		writeError(w, http.StatusBadRequest, "invalid schema name: "+err.Error())
		return
	}

	if !h.isSchemaAllowed(schema) {
		writeError(w, http.StatusForbidden, "schema not allowed for publishing: "+schema)
		return
	}

	session := auth.SessionFromContext(r.Context())
	if session == nil {
		writeError(w, http.StatusUnauthorized, "no session")
		return
	}
	peerID := session.XPub // use xpub as peer identifier for published records

	// ABAC policy check — runs after trust gate (defence in depth).
	if h.policyEngine != nil {
		sub := abac.Subject{
			XPub:       session.XPub,
			TrustLevel: int(session.TrustLevel),
			Attrs:      map[string]string{},
		}
		res := abac.Resource{Schema: schema}
		decision := h.policyEngine.Evaluate(sub, abac.ActionPublish, res)
		if !decision.Allowed {
			writeError(w, http.StatusForbidden, "access denied by policy: "+decision.Reason)
			return
		}
	}

	// Read body with size limit
	maxBytes := int64(h.cfg.MaxRecordBytes)
	if maxBytes <= 0 {
		maxBytes = 10 * 1024 * 1024
	}
	body := http.MaxBytesReader(w, r.Body, maxBytes)
	data, err := io.ReadAll(body)
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
		return
	}

	if len(data) == 0 {
		writeError(w, http.StatusBadRequest, "empty request body")
		return
	}

	// ROUTE ON THE HEADER. The URL path segment is a COMMITMENT about the
	// bytes that follow, so the record's own size prefix + file_identifier
	// decides where it goes and a disagreement is a 400 naming both. The
	// declared name has already gated the allow-list and ABAC above, and the
	// route can only equal it or fail, so a caller can never reach another
	// schema's table through an allowed path.
	if h.validator != nil {
		decision, routeErr := h.validator.RouteBuffer(schema, data)
		if routeErr != nil {
			writeError(w, http.StatusBadRequest, routeErr.Error())
			return
		}
		if err := decision.MismatchError(); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		schema = decision.Schema
	}

	schema, data, envelope, err := h.recordToStore(r, schema, data)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Check quota
	if h.quotas != nil {
		if err := h.quotas.CheckQuota(peerID, len(data)); err != nil {
			writeError(w, http.StatusForbidden, err.Error())
			return
		}
	}

	// Store — with source tags when the publisher identifies its lane
	// (?source_name=&provider_id=&batch_id=&source_url=). Tagged records feed
	// the per-(source,batch) progress aggregates on /api/v1/stats; untagged
	// publishes keep the legacy path.
	cid, err := h.storeWithOptionalTags(schema, data, peerID, r)
	var incomplete *storage.CatalogGenerationError
	if err != nil && (!errors.As(err, &incomplete) || cid == "") {
		status := http.StatusInternalServerError
		if publicationRetryAfter(w, err) {
			status = http.StatusServiceUnavailable
		} else if errors.Is(err, sds.ErrSealedRecord) {
			status = http.StatusBadRequest
		}
		writeError(w, status, "failed to store record: "+err.Error())
		return
	}

	// Append PLG entry for this published record (non-blocking on failure)
	if h.logService != nil && schema != "PLOG.fbs" && schema != "PLHD.fbs" {
		if _, _, logErr := h.logService.AppendEntry(schema, cid, nil, ""); logErr != nil {
			// Log but don't fail the publish
			_ = logErr
		}
	}

	response := map[string]interface{}{
		"cid":       cid,
		"schema":    schema,
		"stored_at": time.Now().UTC().Format(time.RFC3339),
		"bytes":     len(data),
		"envelope":  string(envelope),
	}
	if incomplete != nil {
		response["catalog_generation_errors"] = []string{incomplete.Error()}
	}
	w.Header().Set("X-SDN-Schema", schema)
	w.Header().Set("X-SDN-Record-ID", cid)
	exposeHeaders := "X-SDN-Schema, X-SDN-Record-ID"
	if published := h.publishToIPFS(r.Context(), schema, cid, data); published != nil {
		response["ipfs"] = published
		w.Header().Set("X-SDN-IPFS-Pinned", strconv.FormatBool(published.Pinned))
		w.Header().Set("X-SDN-IPFS-Provided", strconv.FormatBool(published.Provided))
		exposeHeaders += ", X-SDN-IPFS-Pinned, X-SDN-IPFS-Provided"
	}
	w.Header().Set("Access-Control-Expose-Headers", exposeHeaders)
	if h.onPublished != nil {
		h.onPublished(schema, data)
	}
	writeJSON(w, http.StatusCreated, response)
}

func publicationRetryAfter(w http.ResponseWriter, err error) bool {
	var pressure *storage.PublicationCapacityError
	if !errors.As(err, &pressure) {
		return false
	}
	seconds := max(1, int((time.Until(pressure.RetryAt)+time.Second-1)/time.Second))
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	return true
}

func (h *PublishHandler) handlePublishBatch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if status, msg := h.publishAdmissionError(); status != 0 {
		writeError(w, status, msg)
		return
	}

	// Extract schema from URL: /api/v1/data/publish/batch/{schema}
	schema := strings.TrimPrefix(r.URL.Path, "/api/v1/data/publish/batch/")
	schema = strings.TrimSuffix(schema, "/")
	if schema == "" {
		writeError(w, http.StatusBadRequest, "missing schema in URL path")
		return
	}

	reconcile, paramErr := parsePublishBatchReconcile(r)
	if paramErr == nil {
		if err := sds.ValidateSchemaName(schema); err != nil {
			paramErr = fmt.Errorf("invalid schema name: %w", err)
		}
	}
	if paramErr != nil {
		writeError(w, http.StatusBadRequest, paramErr.Error())
		return
	}

	if !h.isSchemaAllowed(schema) {
		writeError(w, http.StatusForbidden, "schema not allowed for publishing: "+schema)
		return
	}

	session := auth.SessionFromContext(r.Context())
	if session == nil {
		writeError(w, http.StatusUnauthorized, "no session")
		return
	}
	peerID := session.XPub

	// ABAC policy check — runs after trust gate (defence in depth).
	if h.policyEngine != nil {
		sub := abac.Subject{
			XPub:       session.XPub,
			TrustLevel: int(session.TrustLevel),
			Attrs:      map[string]string{},
		}
		res := abac.Resource{Schema: schema}
		decision := h.policyEngine.Evaluate(sub, abac.ActionPublish, res)
		if !decision.Allowed {
			writeError(w, http.StatusForbidden, "access denied by policy: "+decision.Reason)
			return
		}
	}

	// Read native FlatSQL little-endian uint32 size-prefixed stream.
	// Total body limit: 10x single record max.
	maxTotal := int64(h.cfg.MaxRecordBytes) * 10
	if maxTotal <= 0 {
		maxTotal = 100 * 1024 * 1024
	}
	body := http.MaxBytesReader(w, r.Body, maxTotal)

	// Read, route, and validate every frame first, then store the valid ones
	// through the chunked batch path. The earlier per-record loop paid a full
	// quota scan (a SUM over every schema table through the WASM engine) plus
	// its own store transaction and engine ingest per record — measured ~50x
	// slower than the batch store on identical records.
	type batchFrame struct {
		schema   string
		data     []byte
		errMsg   string
		envelope sds.EnvelopeForm
	}
	var frames []batchFrame
	var lenBuf [4]byte

	for {
		if _, err := io.ReadFull(body, lenBuf[:]); err != nil {
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				break
			}
			writeError(w, http.StatusBadRequest, "failed to read record length: "+err.Error())
			return
		}

		recLen := binary.LittleEndian.Uint32(lenBuf[:])
		if recLen == 0 || int64(recLen) > int64(h.cfg.MaxRecordBytes) {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid record size: %d", recLen))
			return
		}

		data := make([]byte, recLen)
		if _, err := io.ReadFull(body, data); err != nil {
			writeError(w, http.StatusBadRequest, "truncated record data")
			return
		}

		// Route each frame on its own header; the batch URL is a commitment
		// for every record in the stream, so a frame whose identifier
		// disagrees is reported and skipped rather than stored under the
		// declared name.
		f := batchFrame{schema: schema, data: data}
		if h.validator != nil {
			decision, routeErr := h.validator.RouteBuffer(schema, data)
			switch {
			case routeErr != nil:
				f.errMsg = routeErr.Error()
			case decision.MismatchError() != nil:
				f.errMsg = decision.MismatchError().Error()
			default:
				f.schema = decision.Schema
				if err := h.validator.Validate(r.Context(), f.schema, data); err != nil {
					f.errMsg = "validation failed: " + err.Error()
				} else {
					f.data, f.envelope = h.canonicalRecordBytes(f.schema, data)
				}
			}
		}
		frames = append(frames, f)
	}

	readers, encrypt, readersErr := h.requestedReaders(r)
	for i := range frames {
		if f := &frames[i]; encrypt && f.errMsg == "" {
			err := readersErr
			if err == nil {
				f.schema, f.data, err = h.store.SealRecord(f.schema, f.data, readers)
			}
			if err != nil {
				f.errMsg = "encrypt the record: " + err.Error()
			}
		}
	}

	// One quota check for the whole batch: the batch is admitted or refused as
	// a unit, and a refusal stores nothing.
	totalBytes := 0
	for _, f := range frames {
		if f.errMsg == "" {
			totalBytes += len(f.data)
		}
	}
	if h.quotas != nil && totalBytes > 0 {
		if err := h.quotas.CheckQuota(peerID, totalBytes); err != nil {
			for i := range frames {
				if frames[i].errMsg == "" {
					frames[i].errMsg = err.Error()
				}
			}
		}
	}

	// Store valid frames grouped by routed schema through the chunked batch
	// path.
	groups := make(map[string][][]byte)
	preStoreFailed := 0
	for _, f := range frames {
		if f.errMsg == "" {
			groups[f.schema] = append(groups[f.schema], f.data)
		} else {
			preStoreFailed++
		}
	}
	tags, tagged := sourceTagsFromRequest(r, peerID)

	responseStatus := http.StatusCreated
	var reconcileErr string
	var reconciledOldBatches int64
	var reconciledDuplicates int64
	beforeMatched := make(map[string]int64, len(groups))
	dupReconcile := (reconcile == "current" || reconcile == "duplicates") && !h.store.PartitionedRecords()
	skipStore := false

	// Under reconcile=current the batch replaces the lane's older batches, so
	// an empty or partially failing request must never store partial records or
	// evict the existing snapshot (stack #3268).
	switch {
	case reconcile == "current" && len(frames) == 0:
		skipStore = true
		responseStatus = http.StatusBadRequest
		reconcileErr = "reconcile=current requires at least one record"
	case reconcile == "current" && preStoreFailed > 0:
		skipStore = true
		responseStatus = http.StatusUnprocessableEntity
		reconcileErr = "batch had frame errors; nothing stored and older batches were preserved"
	case reconcile == "current" || reconcile == "duplicates":
		for groupSchema := range groups {
			if dupReconcile {
				if _, err := h.store.ReconcileSourceBatchIndexedDuplicates(groupSchema, tags.ProviderID, tags.SourceName, tags.BatchID, true); err != nil {
					skipStore = true
					responseStatus = http.StatusInternalServerError
					reconcileErr = "pre-ingest duplicate reconcile failed: " + err.Error()
					break
				}
			}
			if reconcile == "current" {
				before, err := h.store.ReconcileSourceBatch(groupSchema, tags.ProviderID, tags.SourceName, tags.BatchID, false)
				if err != nil {
					skipStore = true
					responseStatus = http.StatusInternalServerError
					reconcileErr = "pre-ingest current-batch count failed: " + err.Error()
					break
				}
				beforeMatched[groupSchema] = before.Matched
			}
		}
	}

	storeFailed := make(map[string]bool)
	// refused: records the store refused while it stored the rest of their
	// schema's batch (store format 2), by CID.
	refused := make(map[string]error)
	// A catalog index batch can be stored whole while the generation it closes
	// does not complete. Its records are not stored again: the node retries the
	// generation, and the producer is told why (stack #3253).
	var generation []string
	batchFailed := make(map[string]error)
	if !skipStore {
		for groupSchema, records := range groups {
			var err error
			if tagged {
				_, err = h.store.StoreBatchWithSourceTags(groupSchema, records, peerID, nil, tags)
			} else {
				_, err = h.store.StoreBatch(groupSchema, records, peerID, nil)
			}
			var some *storage.RefusedRecordsError
			var incomplete *storage.CatalogGenerationError
			switch {
			case errors.As(err, &some):
				for cid, why := range some.Refused {
					refused[cid] = why
				}
			case errors.As(err, &incomplete):
				generation = append(generation, incomplete.Error())
			case err != nil && tagged && h.store.RetainsPublicationSource(groupSchema, tags.ProviderID, tags.SourceName):
				// A retained source is not split into one journal entry per record:
				// that turned one failed 33,000-row batch into 46 h of single-record
				// entries (stack #3253). Every record reports the batch's error.
				// Only ask for a whole-request retry when no other group could
				// have committed. Storage logs capacity once per cooldown.
				var pressure *storage.PublicationCapacityError
				if !errors.As(err, &pressure) {
					log.Warnf("publish batch %s %s/%s %q (%d records): the batch store failed: %v", groupSchema, tags.ProviderID, tags.SourceName, tags.BatchID, len(records), err)
				} else if len(groups) == 1 && preStoreFailed == 0 {
					publicationRetryAfter(w, err)
					responseStatus = http.StatusServiceUnavailable
				}
				batchFailed[groupSchema] = err
			case err != nil:
				log.Warnf("publish batch %s (%d records): the batch store failed, storing each record on its own: %v", groupSchema, len(records), err)
				storeFailed[groupSchema] = true
			}
		}
	}

	results := make([]map[string]interface{}, 0, len(frames))
	plgPending := make(map[string][]string) // schema -> stored CIDs, stream order
	postStoreFailed := 0
	for _, f := range frames {
		if f.errMsg != "" {
			results = append(results, map[string]interface{}{
				"error": f.errMsg,
				"bytes": len(f.data),
			})
			continue
		}
		if skipStore {
			results = append(results, map[string]interface{}{
				"skipped": true,
				"bytes":   len(f.data),
			})
			continue
		}

		cid := storage.ComputeCID(f.data)
		if err := batchFailed[f.schema]; err != nil {
			postStoreFailed++
			results = append(results, map[string]interface{}{
				"error": "store failed: " + err.Error(),
				"bytes": len(f.data),
			})
			continue
		}
		if why, no := refused[cid]; no {
			postStoreFailed++
			results = append(results, map[string]interface{}{
				"error": "store failed: " + why.Error(),
				"bytes": len(f.data),
			})
			continue
		}
		if storeFailed[f.schema] {
			// The batch path failed for this schema, and a chunked commit may
			// have landed part of it. Storing is CID-checked and idempotent,
			// so re-store per record: each record reports its own outcome
			// exactly like the single-record path.
			var err error
			cid, err = h.storeWithOptionalTags(f.schema, f.data, peerID, r)
			var incomplete *storage.CatalogGenerationError
			if err != nil && errors.As(err, &incomplete) && cid != "" {
				generation = append(generation, incomplete.Error())
				err = nil
			}
			if err != nil {
				postStoreFailed++
				results = append(results, map[string]interface{}{
					"error": "store failed: " + err.Error(),
					"bytes": len(f.data),
				})
				continue
			}
		}

		if h.logService != nil && f.schema != "PLOG.fbs" && f.schema != "PLHD.fbs" {
			plgPending[f.schema] = append(plgPending[f.schema], cid)
		}

		results = append(results, map[string]interface{}{
			"cid":      cid,
			"bytes":    len(f.data),
			"envelope": string(f.envelope),
		})
	}

	// Post-store reconciliation (mirrors storage.ingest_with_source, stack #3268).
	if !skipStore && (reconcile == "current" || reconcile == "duplicates") && len(groups) > 0 {
		if postStoreFailed > 0 {
			if reconcile == "current" {
				if responseStatus != http.StatusServiceUnavailable {
					responseStatus = http.StatusInternalServerError
				}
				reconcileErr = "batch store had errors; older batches were preserved"
			}
		} else {
			for groupSchema := range groups {
				if reconcile == "current" {
					batchResult, err := h.store.ReconcileSourceBatch(groupSchema, tags.ProviderID, tags.SourceName, tags.BatchID, true)
					if err != nil {
						responseStatus = http.StatusInternalServerError
						reconcileErr = "post-ingest current-batch reconcile failed: " + err.Error()
						break
					}
					oldRows := beforeMatched[groupSchema]
					if batchResult.Deleted > oldRows {
						oldRows = batchResult.Deleted
					}
					reconciledOldBatches += oldRows
				}
				if dupReconcile {
					dupResult, err := h.store.ReconcileSourceBatchIndexedDuplicates(groupSchema, tags.ProviderID, tags.SourceName, tags.BatchID, true)
					if err != nil {
						responseStatus = http.StatusInternalServerError
						reconcileErr = "post-ingest duplicate reconcile failed: " + err.Error()
						break
					}
					reconciledDuplicates += dupResult.Deleted
				}
				if err := h.store.RefreshSourceBatchSummary(groupSchema, tags.ProviderID, tags.SourceName, tags.BatchID); err != nil {
					responseStatus = http.StatusInternalServerError
					reconcileErr = "refresh source batch summary failed: " + err.Error()
					break
				}
			}
		}
	}

	// One chained PLG append per schema for everything stored (non-blocking on
	// failure, matching the single-record path).
	for plgSchema, cids := range plgPending {
		if _, logErr := h.logService.AppendEntryBatch(plgSchema, cids); logErr != nil {
			_ = logErr
		}
	}

	response := map[string]interface{}{
		"schema":    schema,
		"stored_at": time.Now().UTC().Format(time.RFC3339),
		"results":   results,
		"count":     len(results),
	}
	if len(generation) > 0 {
		response["catalog_generation_errors"] = generation
	}
	if reconcile != "" {
		response["reconcile"] = reconcile
		if reconcileErr != "" {
			response["error"] = map[string]interface{}{"message": reconcileErr}
			response["reconcile_error"] = reconcileErr
		} else {
			if reconcile == "current" {
				response["reconciled_old_batches"] = reconciledOldBatches
			}
			if reconcile == "current" || reconcile == "duplicates" {
				response["reconciled_duplicates"] = reconciledDuplicates
			}
		}
	}
	writeJSON(w, responseStatus, response)
}

func (h *PublishHandler) isSchemaAllowed(schema string) bool {
	if len(h.cfg.AllowedSchemas) == 0 {
		return true
	}
	if standard, sealed := sds.SealedBase(schema); sealed {
		schema = standard
	}
	for _, allowed := range h.cfg.AllowedSchemas {
		if strings.EqualFold(allowed, schema) {
			return true
		}
	}
	return false
}

// SetReaderKeys gives the handler the lookup of a reader's public encryption
// key by peer ID.
func (h *PublishHandler) SetReaderKeys(fn func(peerID string) ([]byte, error)) { h.readerKey = fn }

// recordToStore checks one published record and gives the schema and the bytes
// it is stored as: the canonical ones, encrypted when the publisher asks.
func (h *PublishHandler) recordToStore(r *http.Request, schema string, data []byte) (string, []byte, sds.EnvelopeForm, error) {
	if h.validator != nil {
		if err := h.validator.Validate(r.Context(), schema, data); err != nil {
			return "", nil, "", fmt.Errorf("validation failed: %w", err)
		}
	}
	data, envelope := h.canonicalRecordBytes(schema, data)
	readers, encrypt, err := h.requestedReaders(r)
	if err == nil && encrypt {
		schema, data, err = h.store.SealRecord(schema, data, readers)
	}
	if err != nil {
		return "", nil, envelope, fmt.Errorf("encrypt the record: %w", err)
	}
	return schema, data, envelope, nil
}

// requestedReaders reads ?readers=, the publisher's choice to encrypt what it
// publishes: comma-separated peer IDs. This node can always read what it
// encrypts, so an empty list means this node alone.
func (h *PublishHandler) requestedReaders(r *http.Request) (keys [][]byte, encrypt bool, err error) {
	q := r.URL.Query()
	if !q.Has("readers") {
		return nil, false, nil
	}
	for _, id := range strings.Split(q.Get("readers"), ",") {
		if id = strings.TrimSpace(id); id == "" {
			continue
		}
		if h.readerKey == nil {
			return nil, true, errors.New("no reader keys are available")
		}
		key, err := h.readerKey(id)
		if err != nil {
			return nil, true, fmt.Errorf("reader %s: %w", id, err)
		}
		keys = append(keys, key)
	}
	return keys, true, nil
}

// storeWithOptionalTags stores a published record, attaching SourceTags when
// the request identifies its lane via query params (?source_name= and/or
// ?provider_id=, plus optional batch_id / source_url). The producer peer is
// always recorded on tagged stores so tagged publishes stay attributable.
// canonicalRecordBytes returns the bytes that are hashed and stored for a
// published record: the bare finished FlatBuffer, file identifier at byte 4.
// A builder's size-prefixed output (FinishSizePrefixed<X>Buffer) is accepted
// and its own u32 length removed, so the stored record, its CID and every
// stream frame carry exactly one length prefix. Stored verbatim, that form
// reaches clients behind two prefixes: the staged GCAT edition failed every
// independent consumer that way (node-transfer tests, 2026-09-10). The
// returned form tells the publisher what arrived, so a client that computed
// its expected CID over prefixed bytes sees the disagreement instead of a
// silent change. Structural defects stay Validate's verdict.
func (h *PublishHandler) canonicalRecordBytes(schema string, data []byte) ([]byte, sds.EnvelopeForm) {
	if h.validator == nil {
		return data, sds.EnvelopeBare
	}
	form, err := h.validator.DetectEnvelopeForm(schema, data)
	if err != nil || form != sds.EnvelopeSizePrefixed {
		return data, sds.EnvelopeBare
	}
	return data[4:], sds.EnvelopeSizePrefixed
}

func (h *PublishHandler) storeWithOptionalTags(schema string, data []byte, peerID string, r *http.Request) (string, error) {
	tags, tagged := sourceTagsFromRequest(r, peerID)
	if !tagged {
		return h.store.Store(schema, data, peerID, nil)
	}
	return h.store.StoreWithSourceTags(schema, data, peerID, nil, tags)
}

// parsePublishBatchReconcile parses and validates the optional ?reconcile=
// query parameter on POST /api/v1/data/publish/batch/{schema} (stack #3268).
// Modes mirror storage.ingest_with_source: "" / "none", "duplicates", "current".
// Modes other than "" / "none" require provider_id, source_name and batch_id
// so reconciliation always scopes to a single lane and batch.
func parsePublishBatchReconcile(r *http.Request) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("reconcile")))
	switch mode {
	case "", "none":
		return mode, nil
	case "duplicates", "current":
		q := r.URL.Query()
		if strings.TrimSpace(q.Get("provider_id")) == "" ||
			strings.TrimSpace(q.Get("source_name")) == "" ||
			strings.TrimSpace(q.Get("batch_id")) == "" {
			return "", fmt.Errorf("reconcile=%s requires provider_id, source_name and batch_id", mode)
		}
		return mode, nil
	default:
		return "", fmt.Errorf("unknown reconcile mode %q (none|duplicates|current)", mode)
	}
}

// sourceTagsFromRequest reads the publisher's lane identity from the request
// query (?source_name= and/or ?provider_id=, plus optional batch_id /
// source_url). The second return is false when the request carries no lane
// identity and the untagged store path applies.
func sourceTagsFromRequest(r *http.Request, peerID string) (storage.SourceTags, bool) {
	q := r.URL.Query()
	sourceName := strings.TrimSpace(q.Get("source_name"))
	providerID := strings.TrimSpace(q.Get("provider_id"))
	if sourceName == "" && providerID == "" {
		return storage.SourceTags{}, false
	}
	return storage.SourceTags{
		ProviderID:     providerID,
		SourceName:     sourceName,
		SourceURL:      strings.TrimSpace(q.Get("source_url")),
		BatchID:        strings.TrimSpace(q.Get("batch_id")),
		ProducerPeerID: peerID,
	}, true
}
