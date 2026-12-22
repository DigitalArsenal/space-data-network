package api

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/libp2p/go-libp2p/core/crypto"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	channelmodel "github.com/spacedatanetwork/sdn-server/internal/channels"
	"github.com/spacedatanetwork/sdn-server/internal/config"
	"github.com/spacedatanetwork/sdn-server/internal/datasync"
	"github.com/spacedatanetwork/sdn-server/internal/ops"
	"github.com/spacedatanetwork/sdn-server/internal/pinpolicy"
	sdnpubsub "github.com/spacedatanetwork/sdn-server/internal/pubsub"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
	"github.com/spacedatanetwork/sdn-server/internal/typedfb/ingestresult"
)

const (
	defaultDatasetPublicationLimit         = 250
	maxDatasetPublicationChunkSize         = 50000
	defaultFullCatalogPublicationChunkSize = maxDatasetPublicationChunkSize
)

// DefaultDatasetPublicationMaxShardBytes bounds a shard by BYTES as well as by
// records — the second half of "aware of the length of the flatbuffer if that
// is going to matter in terms of sharding".
//
// Until this existed a shard was a record-COUNT window only, so its size was
// whatever the records happened to weigh: 250 x 132 B ($CAT) is ~33 KB, 250 x
// 128 MiB is 32 GiB. Both were "one shard".
//
// 64 MiB is chosen against MEASURED record sizes, not a round number:
//   - $OMM frames run 228-268 B and $CAT 132-188 B (31,141 and 69,998 real
//     frames walked in flatsql-abi-stream-contract-read), so a catalog-scale
//     window of ~250K small records is ~60 MB — the count limits still bind
//     first for ordinary feeds and shard identity for them does not change;
//   - it is 1/8 of DefaultShardGroupCARMaxSourceBytes (512 MiB), so a CAR
//     bundle still groups a useful number of shards;
//   - it keeps one shard, its deterministic index, and the engine response
//     that builds it comfortably inside the wasm32 4 GiB ceiling even when a
//     query materializes a second copy.
//
// A single record larger than the budget is still published WHOLE, as its own
// shard: buffers are never split.
const DefaultDatasetPublicationMaxShardBytes int64 = 64 << 20

// DatasetPublicationRequest describes a local request to export, pin, sign,
// and announce a dataset update from the daemon's current FlatSQL store.
//
// There is deliberately NO license field here. A publication's license terms
// are a property of the source batch that was ingested — recorded at ingest
// from the parser module's own declaration (storage.ingest_with_source) and
// looked up per batch at export time — not of the caller who asks for the
// batch to be published. An override here would let a local caller re-license
// somebody else's data by typing a different string into a request body,
// which is exactly the failure the license carriage exists to prevent. Fix a
// wrong license at the source (re-ingest the batch with correct metadata, or
// UpsertSourceBatchLicense), then republish.
type DatasetPublicationRequest struct {
	DatastoreKey string `json:"datastoreKey,omitempty"`
	Schema       string `json:"schema"`
	ProviderID   string `json:"providerId,omitempty"`
	SourceName   string `json:"sourceName,omitempty"`
	BatchID      string `json:"batchId,omitempty"`
	DatasetID    string `json:"datasetId,omitempty"`
	Limit        int    `json:"limit,omitempty"`
	ChunkSize    int    `json:"chunkSize,omitempty"`
	// MaxShardBytes caps ONE shard in bytes. 0 = the node default
	// (DefaultDatasetPublicationMaxShardBytes); negative = explicitly
	// unbounded (the pre-2026-08-07 behavior, kept so an operator can
	// reproduce an old shard exactly).
	MaxShardBytes       int64    `json:"maxShardBytes,omitempty"`
	FullCatalog         bool     `json:"fullCatalog,omitempty"`
	AnnounceExisting    bool     `json:"announceExisting,omitempty"`
	AnnouncementSchemas []string `json:"announcementSchemas,omitempty"`
}

// DatasetPublicationResult is the safe summary returned after publication.
type DatasetPublicationResult struct {
	Schema       string                     `json:"schema"`
	RecordCount  int                        `json:"recordCount"`
	ShardCID     string                     `json:"shardCid"`
	IndexCID     string                     `json:"indexCid"`
	ManifestCID  string                     `json:"manifestCid"`
	PNMCID       string                     `json:"pnmCid,omitempty"`
	Publications []DatasetPublicationResult `json:"publications,omitempty"`
}

type datasetPublicationResponse struct {
	StandardCode string                       `json:"standardCode"`
	RecordCount  int                          `json:"recordCount"`
	ShardCID     string                       `json:"shardCid"`
	IndexCID     string                       `json:"indexCid"`
	ManifestCID  string                       `json:"manifestCid"`
	PNMCID       string                       `json:"pnmCid,omitempty"`
	Publications []datasetPublicationResponse `json:"publications,omitempty"`
}

type datasetPublicationSourceIdentity struct {
	ProviderID string
	SourceName string
	BatchID    string
}

// DatasetPublicationService publishes dataset updates.
type DatasetPublicationService interface {
	PublishDatasetUpdate(ctx context.Context, req DatasetPublicationRequest) (*DatasetPublicationResult, error)
}

// DatasetUpdatePublisher is implemented by the running SDN node.
type DatasetUpdatePublisher interface {
	PublishDatasetUpdatePNM(context.Context, sdnpubsub.DatasetUpdateAnnouncement) error
}

type DatasetPublicationChannelUpdate struct {
	Schema            string
	SourceID          string
	PNMBytes          []byte
	ManifestBytes     []byte
	ProviderPublicKey crypto.PubKey
	PublishedShard    storage.DatasetShardPublication
}

type DatasetPublicationChannelRecorder interface {
	RecordDatasetPublicationChannelUpdate(DatasetPublicationChannelUpdate) error
}

// DatasetPublicationChannelForgetter is a channel recorder that can also drop
// a retracted lane's channel.
type DatasetPublicationChannelForgetter interface {
	ForgetDatasetPublicationChannel(schema, sourceID string) error
}

// DatasetPublicationHandler exposes local-only dataset publication operations.
type DatasetPublicationHandler struct {
	service DatasetPublicationService
}

// NewDatasetPublicationHandler creates a local-only dataset publication handler.
func NewDatasetPublicationHandler(service DatasetPublicationService) *DatasetPublicationHandler {
	return &DatasetPublicationHandler{service: service}
}

// RegisterRoutes registers local admin dataset publication routes.
func (h *DatasetPublicationHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/api/v1/admin/dataset-updates/publish", h.handlePublish)
	mux.HandleFunc("/api/v1/admin/dataset-updates/retention", h.handleRetention)
	mux.HandleFunc("/api/v1/admin/dataset-updates/retract", h.handleRetract)
	mux.HandleFunc("/api/v1/admin/dataset-updates/batch", h.handlePublicationBatch)
}

// handleRetention plans (dry run) or applies one retention pass over a lane of
// this node's own publications (dataset_publication_hygiene.go). Local daemon
// clients only, by the same rule as publish (requireDatasetUpdatesLocalClient).
func (h *DatasetPublicationHandler) handleRetention(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !requireDatasetUpdatesLocalClient(w, r, "dataset publication retention") {
		return
	}
	runner, ok := h.service.(DatasetPublicationRetentionRunner)
	if !ok || h.service == nil {
		writeError(w, http.StatusServiceUnavailable, "dataset publication retention unavailable")
		return
	}
	var req DatasetPublicationRetentionRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request: "+err.Error())
		return
	}
	report, err := runner.RunPublicationRetention(r.Context(), req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, report)
}

func (h *DatasetPublicationHandler) handlePublish(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !requireDatasetUpdatesLocalClient(w, r, "dataset publication") {
		return
	}
	if h.service == nil {
		writeError(w, http.StatusServiceUnavailable, "dataset publication service unavailable")
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64*1024))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid request: "+err.Error())
		return
	}
	var req DatasetPublicationRequest
	if len(body) >= framePrefixLength+frameIdentifierLength && ingestresult.IngestResultBufferHasIdentifier(body) {
		// A typed ingest flow names the batch it just stored with its
		// IngestResult (INGR), the same frame its storage hostcall answered.
		req, err = datasetPublicationRequestFromIngestResult(body)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid request: "+err.Error())
			return
		}
	} else {
		decoder := json.NewDecoder(bytes.NewReader(body))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid request: "+err.Error())
			return
		}
	}

	// The answer is the completed publication, which can take longer than the
	// server's write timeout: this response has no write deadline.
	if err := http.NewResponseController(w).SetWriteDeadline(time.Time{}); err != nil {
		log.Warnf("dataset publication: the answer keeps the server's write timeout (%v)", err)
	}
	result, err := h.service.PublishDatasetUpdate(r.Context(), req)
	if err != nil {
		status := http.StatusBadRequest
		if PublicationRefusedForRestart(err) {
			// The node is stopping or restarting for an update: retryable.
			w.Header().Set("Retry-After", "60")
			status = http.StatusServiceUnavailable
		} else if PublishRefusedLowDisk(err) {
			status = http.StatusInsufficientStorage
		}
		writeError(w, status, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, publicDatasetPublicationResult(result))
}

// datasetPublicationRequestFromIngestResult reads the lane and batch a typed
// ingest's IngestResult names: the publication of exactly that batch, every
// other field at its default. A result whose ingest refused the batch names
// nothing to publish.
func datasetPublicationRequestFromIngestResult(body []byte) (req DatasetPublicationRequest, err error) {
	defer func() {
		// The Go FlatBuffers reader has no verifier: a truncated or forged
		// table panics on an out-of-range offset, which is a bad request.
		if recovered := recover(); recovered != nil {
			req, err = DatasetPublicationRequest{}, fmt.Errorf("malformed IngestResult: %v", recovered)
		}
	}()
	result := ingestresult.GetRootAsIngestResult(body, 0)
	if refused := string(result.Refused()); refused != "" {
		return DatasetPublicationRequest{}, fmt.Errorf("the ingest refused batch %q: %s", result.BatchId(), refused)
	}
	req = DatasetPublicationRequest{
		Schema:     string(result.Schema()),
		ProviderID: string(result.ProviderId()),
		SourceName: string(result.SourceName()),
		BatchID:    string(result.BatchId()),
	}
	if req.Schema == "" || req.BatchID == "" {
		return DatasetPublicationRequest{}, errors.New("an IngestResult names no SCHEMA and BATCH_ID to publish")
	}
	return req, nil
}

func publicDatasetPublicationResult(result *DatasetPublicationResult) *datasetPublicationResponse {
	if result == nil {
		return nil
	}
	public := datasetPublicationResponse{
		StandardCode: publicDatasetPublicationStandardCode(result.Schema),
		RecordCount:  result.RecordCount,
		ShardCID:     result.ShardCID,
		IndexCID:     result.IndexCID,
		ManifestCID:  result.ManifestCID,
		PNMCID:       result.PNMCID,
	}
	if len(result.Publications) > 0 {
		public.Publications = make([]datasetPublicationResponse, 0, len(result.Publications))
		for _, publication := range result.Publications {
			public.Publications = append(public.Publications, datasetPublicationResponse{
				StandardCode: publicDatasetPublicationStandardCode(publication.Schema),
				RecordCount:  publication.RecordCount,
				ShardCID:     publication.ShardCID,
				IndexCID:     publication.IndexCID,
				ManifestCID:  publication.ManifestCID,
				PNMCID:       publication.PNMCID,
			})
		}
	}
	return &public
}

func publicDatasetPublicationStandardCode(schema string) string {
	standardCode, err := channelmodel.StandardCodeFromSchemaName(schema)
	if err == nil {
		return standardCode
	}
	return strings.TrimSpace(schema)
}

// requireDatasetUpdatesLocalClient is the ONE local-client rule of the
// dataset-updates routes (publish and retention). The daemon's wallet wall
// waves both through from this box (cmd/spacedatanetwork
// isLoopbackSelfGatedAdminPath), and on a require_auth:false node nothing else
// stands in front of them, so the handler must refuse what the wall would:
// a caller that is not on the loopback interface, and a loopback request that
// carries reverse-proxy headers (a proxy on this host makes every internet
// caller arrive from 127.0.0.1). The §19 publish trigger is a flow calling
// 127.0.0.1 directly and sends no proxy headers.
func requireDatasetUpdatesLocalClient(w http.ResponseWriter, r *http.Request, route string) bool {
	if err := requireLoopbackClient(r); err != nil {
		writeError(w, http.StatusForbidden, route+" is only available to local daemon clients: "+err.Error())
		return false
	}
	return true
}

// ConcreteDatasetPublicationService exports local records and publishes one
// signed DPM announcement PNM through the running node.
type ConcreteDatasetPublicationService struct {
	selection      *storage.PublicationSelection
	pairedSnapshot bool
	// plan is the request lane's records in CID order on a format-4 store,
	// taken with the fingerprint: a series reads its windows from it.
	plan *storage.PublicationPlan
	// selectionTotal is the exact pre-pagination matching record count captured
	// once alongside the fingerprint/plan on this request's private copy so
	// every window in a series signs the identical DPMRecordWindow total.
	selectionTotal    int
	selectionTotalSet bool

	store           *storage.FlatSQLStore
	publisher       DatasetUpdatePublisher
	signingKey      ed25519.PrivateKey
	providerPeerID  string
	providerEPMCID  string
	ipfsAPIURL      string
	pins            *pinpolicy.Policy
	outputDir       string
	channelRecorder DatasetPublicationChannelRecorder
	now             func() time.Time
	// hygiene is the retention / IPNS pointer / change-detection policy
	// (dataset_publication_hygiene.go). A pointer so the per-request copy
	// PublishDatasetUpdate makes shares it.
	hygiene *publicationHygiene
	// runs is the running publications (dataset_publication_runs.go), shared
	// by the per-request copies.
	runs   *publicationRuns
	alerts    *ops.Registry
	diskGuard *DiskHealthGuard
	// privacy is storage.private_schemas and storage.public_epm_providers
	// (dataset_publication_privacy.go). Nil: no privacy refusal here.
	privacy *config.StorageConfig
	// organizationEPMOnly marks a per-request copy publishing the
	// public_epm_providers exemption: Organization $EPM records only, and
	// announced on PNM.fbs alone.
	organizationEPMOnly bool
}

// NewConcreteDatasetPublicationService creates the production publication service.
func NewConcreteDatasetPublicationService(
	store *storage.FlatSQLStore,
	publisher DatasetUpdatePublisher,
	signingKey []byte,
	providerPeerID string,
	providerEPMCID string,
	ipfsAPIURL string,
	outputDir string,
) *ConcreteDatasetPublicationService {
	runs := newPublicationRuns()
	if dir := strings.TrimSpace(outputDir); dir != "" {
		runs.marks = filepath.Join(dir, publicationRunsDir)
	}
	return &ConcreteDatasetPublicationService{
		store:          store,
		publisher:      publisher,
		signingKey:     ed25519.PrivateKey(append([]byte(nil), signingKey...)),
		providerPeerID: strings.TrimSpace(providerPeerID),
		providerEPMCID: strings.TrimSpace(providerEPMCID),
		ipfsAPIURL:     strings.TrimSpace(ipfsAPIURL),
		outputDir:      strings.TrimSpace(outputDir),
		now:            func() time.Time { return time.Now().UTC() },
		hygiene:        newPublicationHygiene(),
		runs:           runs,
	}
}

// lanePins is the PUBLICATION pin scope of one lane.
func (s *ConcreteDatasetPublicationService) lanePins(schema, providerID, sourceName string) pinpolicy.Scope {
	return s.pins.Scope(pinpolicy.Publication, pinpolicy.PublicationFeed(schema, providerID, sourceName))
}

// SetPinPolicy binds the node pin policy every publication adds through.
func (s *ConcreteDatasetPublicationService) SetPinPolicy(pins *pinpolicy.Policy) {
	if s != nil {
		s.pins = pins
	}
}

func (s *ConcreteDatasetPublicationService) SetChannelRecorder(recorder DatasetPublicationChannelRecorder) {
	if s != nil {
		s.channelRecorder = recorder
	}
}

// SetDiskGuard binds the free-disk publish floor guard (stack #3252).
func (s *ConcreteDatasetPublicationService) SetDiskGuard(guard *DiskHealthGuard) {
	if s != nil {
		s.diskGuard = guard
	}
}

// PublishDatasetUpdate exports a dataset window, pins shard/index/DPM to IPFS,
// builds a signed PNM, and announces it over SDN pub/sub.
func (s *ConcreteDatasetPublicationService) PublishDatasetUpdate(ctx context.Context, req DatasetPublicationRequest) (*DatasetPublicationResult, error) {
	if s == nil || s.store == nil {
		return nil, fmt.Errorf("dataset store is unavailable")
	}
	if s.publisher == nil {
		return nil, fmt.Errorf("dataset update publisher is unavailable")
	}
	if len(s.signingKey) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("ed25519 signing key is unavailable")
	}
	if s.providerPeerID == "" {
		return nil, fmt.Errorf("provider peer id is required")
	}
	if s.ipfsAPIURL == "" {
		return nil, fmt.Errorf("ipfs api url is required")
	}
	if s.outputDir == "" {
		return nil, fmt.Errorf("dataset publication output dir is required")
	}
	if s.diskGuard != nil {
		if err := s.diskGuard.RequirePublishSpace("dataset publication"); err != nil {
			return nil, err
		}
	}
	return s.runDatasetPublication(ctx, req, func(ctx context.Context) (*DatasetPublicationResult, error) {
		return s.publishDatasetUpdateRun(ctx, req)
	})
}

// publishDatasetUpdateRun is one publication, on the run's own context.
func (s *ConcreteDatasetPublicationService) publishDatasetUpdateRun(ctx context.Context, req DatasetPublicationRequest) (*DatasetPublicationResult, error) {
	activeStore, activeReq, closeStore, err := s.publicationStoreForRequest(req)
	if err != nil {
		return nil, atPublicationStep("open datastore", err)
	}
	defer closeStore()
	activeService := *s
	activeService.store = activeStore
	if key := strings.TrimSpace(req.DatastoreKey); key != "" {
		// A datastore's publications, whose rows live in the datastore, have
		// a directory of their own (datastorePublicationsDir).
		activeService.outputDir = filepath.Join(s.outputDir, datastorePublicationsDir, safeDatasetPathComponent(key))
	}

	schema := normalizeDatasetPublicationSchema(activeReq.Schema)
	if err := sds.ValidateSchemaName(schema); err != nil {
		return nil, fmt.Errorf("invalid schema: %w", err)
	}
	// storage.private_schemas, before anything is selected, exported or
	// pinned (dataset_publication_privacy.go).
	organizationOnly, err := activeService.admitPublicationLane(schema, activeReq)
	if err != nil {
		return nil, atPublicationStep("check private schema", err)
	}
	activeService.organizationEPMOnly = organizationOnly
	if activeReq.AnnounceExisting {
		ctx, cancel := context.WithTimeout(ctx, storage.DatasetPublicationDeadline)
		defer cancel()
		result, err := activeService.announceExistingDatasetPublications(ctx, activeReq, schema)
		return result, atPublicationStep("announce existing", err)
	}
	return activeService.publishSelectedDatasetUpdate(ctx, activeReq, schema, func(service *ConcreteDatasetPublicationService, ctx context.Context, req DatasetPublicationRequest, schema string) (*DatasetPublicationResult, []string, error) {
		return service.publishDatasetUpdateScope(ctx, req, schema)
	})
}

// publishSelectedDatasetUpdate owns production selection, sequencing and durable
// completion; the supplied operation is the signing/transport boundary.
func (s *ConcreteDatasetPublicationService) publishSelectedDatasetUpdate(ctx context.Context, activeReq DatasetPublicationRequest, schema string, publish func(*ConcreteDatasetPublicationService, context.Context, DatasetPublicationRequest, string) (*DatasetPublicationResult, []string, error)) (*DatasetPublicationResult, error) {
	activeService := *s
	activeService.pairedSnapshot = false
	activeStore := s.store
	var err error
	// One publication per lane at a time: retention decides what is current
	// from what a lane has published, so two publications of one lane must
	// not interleave their windows.
	// The publication's deadline starts once it holds its lane.
	ctx, release, err := activeService.hygiene.holdLane(ctx, storage.DatasetPublicationDeadline, schema, activeReq.ProviderID, activeReq.SourceName)
	if err != nil {
		return nil, atPublicationStep("wait for the lane", err)
	}
	defer release()
	s.runs.markHeld(runOf(ctx))
	if mark, redo := redoMarkOf(ctx); redo {
		// A redo of a mark checks it again once it holds the lane: a
		// publication of another batch that held the lane while this one
		// waited for it may have published newer data (outdatedMark).
		reason, superseded, err := activeService.outdatedMark(ctx, mark)
		if err != nil {
			return nil, atPublicationStep("check the lane's newest series", err)
		}
		if reason != "" {
			return nil, &redoOutdatedError{lane: datasetPublicationLaneName(activeReq), batch: strings.TrimSpace(activeReq.BatchID), reason: reason, superseded: superseded}
		}
	}
	if publicationLaneHeld != nil {
		publicationLaneHeld(ctx, activeReq)
	}
	if at, retracted, err := activeStore.DatasetPublicationLaneRetractedAt(storage.DatasetPublicationLane{SchemaName: schema, ProviderID: activeReq.ProviderID, SourceName: activeReq.SourceName}); err != nil {
		return nil, atPublicationStep("check retraction", err)
	} else if retracted {
		return nil, atPublicationStep("check retraction", fmt.Errorf("lane %s %s/%s was retracted at %s and is not published again", schema, activeReq.ProviderID, activeReq.SourceName, at.Format(time.RFC3339)))
	}
	var catalogSnapshot *storage.CatalogSnapshot
	if activeReq.FullCatalog && strings.TrimSpace(activeReq.BatchID) == "" && schema == "CAT.fbs" {
		if _, ok := activeStore.CatalogProductSource(activeReq.ProviderID, activeReq.SourceName); ok {
			catalogSnapshot, err = activeStore.CaptureCatalogSnapshot(activeReq.ProviderID, activeReq.SourceName, 0)
			if err != nil {
				return nil, atPublicationStep("select", err)
			}
			defer catalogSnapshot.Close()
			activeService.selection = catalogSnapshot.Index
			activeService.pairedSnapshot = true
		}
	}
	if catalogSnapshot == nil {
		activeService.selection, err = activeStore.SelectPublication(schema, activeReq.ProviderID, activeReq.SourceName, activeReq.BatchID)
		defer activeService.selection.Close()
		if err != nil {
			return nil, atPublicationStep("select", err)
		}
	}
	if activeService.organizationEPMOnly {
		// Every record the publication selects, before any is exported.
		if err := activeService.checkOrganizationSelection(activeStore, schema, activeReq); err != nil {
			return nil, atPublicationStep("check organization records", fmt.Errorf("schema %s %w: %w", schema, errPrivatePublication, err))
		}
	}
	if activeService.selection != nil && activeReq.BatchID != "" {
		if _, count := activeService.selection.Fingerprint(); count == 0 {
			if err := activeStore.CompletePublication(activeService.selection); err != nil {
				return nil, atPublicationStep("record completion", err)
			}
			return &DatasetPublicationResult{RecordCount: 0}, nil
		}
	}
	if activeReq.BatchID != "" {
		if refusal := activeService.snapshotGuardRefusal(ctx, activeStore, schema, activeReq); refusal != nil {
			// The batch stays in the store; only its publication is refused.
			// Its journal entry is closed like an empty batch's, so the
			// refusal is not retried, and nothing is retired: the lane keeps
			// advertising the series it had.
			if err := activeStore.CompletePublication(activeService.selection); err != nil {
				return nil, atPublicationStep("record completion", err)
			}
			return nil, atPublicationStep("snapshot guard", refusal)
		}
	}
	// A compact CAT snapshot publishes its selected products, one series per
	// product standard, before its index. Every series uses one validated
	// cutoff and owns immutable bytes throughout.
	if activeReq.FullCatalog && strings.TrimSpace(activeReq.BatchID) == "" && schema == "CAT.fbs" && activeService.selection != nil {
		if productSource, ok := activeStore.CatalogProductSource(activeReq.ProviderID, activeReq.SourceName); ok {
			snap := catalogSnapshot
			activeService.selection = snap.Index
			for _, products := range snap.Products {
				productService := activeService
				productService.selection = products
				productReq := activeReq
				productReq.Schema = products.Schema
				productReq.SourceName = productSource
				productReq.BatchID = ""
				productReq.DatasetID = ""
				productUnlock, lockErr := activeService.hygiene.lockLane(ctx, products.Schema, productReq.ProviderID, productReq.SourceName)
				if lockErr != nil {
					return nil, atPublicationStep("wait for the lane", lockErr)
				}
				if _, count := products.Fingerprint(); count > 0 {
					result, cars, publishErr := publish(&productService, ctx, productReq, products.Schema)
					if publishErr == nil {
						publishErr = atPublicationStep("record completion", productService.afterPublication(ctx, productReq, products.Schema, result, cars, productService.publicationFingerprint(productReq, products.Schema), activeService.now()))
					}
					productUnlock()
					if publishErr != nil {
						return nil, publishErr
					}
				} else {
					productUnlock()
				}
			}
		}
	}
	startedAt := activeService.now()
	fingerprint := activeService.planAndFingerprintPublication(ctx, activeReq, schema)
	defer activeService.plan.Close()

	result, carCIDs, err := publish(&activeService, ctx, activeReq, schema)
	if err != nil {
		return nil, err
	}
	heldPublicationCompletion(datasetPublicationLaneName(activeReq), activeReq.BatchID)
	if err := injectedPublicationFault(ctx, "record completion"); err != nil {
		return nil, atPublicationStep("record completion", err)
	}
	if err := activeService.afterPublication(ctx, activeReq, schema, result, carCIDs, fingerprint, startedAt); err != nil {
		return nil, atPublicationStep("record completion", err)
	}
	return result, nil
}

// publishDatasetUpdateScope exports, pins, signs and announces the request's
// scope and returns the shard-group CAR bundles that now cover it.
func (s *ConcreteDatasetPublicationService) publishDatasetUpdateScope(ctx context.Context, req DatasetPublicationRequest, schema string) (*DatasetPublicationResult, []string, error) {
	// A request that NAMES a batch has already stated its scope, and the
	// batch filter is what bounds the export. Truncating it to
	// defaultDatasetPublicationLimit published 250 of a 32,141-record batch —
	// and because a publication is idempotent, republishing the same batch
	// returned identical CIDs, so a consumer received the same 250 records
	// forever and its catalog never grew. That is not a default, it is a
	// silent discard of the caller's stated scope. An explicit Limit still
	// wins: asking for a head is a legitimate request, guessing one is not.
	if req.FullCatalog || req.ChunkSize > 0 ||
		datasetPublicationScopedToWholeBatch(req) {
		return s.publishDatasetUpdateSeries(ctx, req, schema)
	}
	limit := req.Limit
	if limit <= 0 {
		limit = defaultDatasetPublicationLimit
	}

	filter, _, err := s.byteBoundedExportFilter(req, schema, limit, 0)
	if err != nil {
		return nil, nil, atPublicationStep("plan window", err)
	}
	if s.selectionTotalSet {
		total := uint64(s.selectionTotal)
		filter.TotalRecordCount = &total
	}
	sourceIdentity := datasetPublicationSourceIdentityFromRequest(req)
	result, err := s.publishDatasetUpdatePart(ctx, req, schema, filter, sourceIdentity, datasetUpdateID(req, s.now(), 0))
	if err != nil {
		return nil, nil, err
	}
	published, err := s.publishedShardFromResult(schema, filter, sourceIdentity, result)
	if err != nil {
		return nil, nil, atPublicationStep("record publication", err)
	}
	carCIDs, err := s.recordShardGroupCARBundle(ctx, []storage.DatasetShardPublication{published}, schema)
	if err != nil {
		return nil, nil, atPublicationStep("CAR bundle", err)
	}
	return result, carCIDs, nil
}

func (s *ConcreteDatasetPublicationService) announceExistingDatasetPublications(ctx context.Context, req DatasetPublicationRequest, schema string) (*DatasetPublicationResult, error) {
	publications, err := s.store.ListDatasetShardPublications(storage.DatasetShardPublicationQuery{
		SchemaName:   schema,
		ProviderID:   strings.TrimSpace(req.ProviderID),
		SourceName:   strings.TrimSpace(req.SourceName),
		BatchID:      strings.TrimSpace(req.BatchID),
		QueryProfile: storage.DatasetPublicationQueryProfile,
	})
	if err != nil {
		return nil, fmt.Errorf("load existing dataset shard publications: %w", err)
	}
	if len(publications) == 0 {
		return nil, fmt.Errorf("no existing dataset shard publications match %s", schema)
	}

	result := &DatasetPublicationResult{Schema: schema}
	rowLimit := req.Limit
	workCtx := context.WithoutCancel(ctx)
	for _, publication := range publications {
		if rowLimit > 0 && result.RecordCount >= rowLimit {
			break
		}
		// A window of a publication that did not complete (running, failed
		// or cut) is not announced again: it is not part of a completed
		// publication.
		unfinished, err := s.store.UnfinishedDatasetPublicationWindow(storage.DatasetPublicationLane{
			SchemaName: publication.SchemaName, ProviderID: publication.ProviderID, SourceName: publication.SourceName,
		}, publication.ShardCID)
		if err != nil {
			return nil, err
		}
		if unfinished {
			log.Infof("Skipping existing dataset publication %s %s offset=%d limit=%d: a publication wrote it and did not complete", publication.SchemaName, publication.ShardCID, publication.Offset, publication.Limit)
			continue
		}
		repaired, err := s.ensureDatasetPublicationAssets(workCtx, req, publication)
		if err != nil {
			log.Warnf("Skipping existing dataset publication %s %s offset=%d limit=%d during announceExisting repair: %v", publication.SchemaName, publication.ShardCID, publication.Offset, publication.Limit, err)
			continue
		}
		publication = repaired
		if publication.PNMCID != "" {
			if pnmRecord, err := s.store.GetRecord("PNM.fbs", publication.PNMCID); err == nil && len(pnmRecord.Data) > 0 {
				if err := s.publisher.PublishDatasetUpdatePNM(workCtx, sdnpubsub.DatasetUpdateAnnouncement{
					PNM:     pnmRecord.Data,
					Schemas: append([]string{publication.SchemaName}, req.AnnouncementSchemas...),
				}); err != nil {
					return nil, err
				}
			}
		}
		result.Publications = append(result.Publications, DatasetPublicationResult{
			Schema:      publication.SchemaName,
			RecordCount: publication.RecordCount,
			ShardCID:    publication.ShardCID,
			IndexCID:    publication.IndexCID,
			ManifestCID: publication.ManifestCID,
			PNMCID:      publication.PNMCID,
		})
		result.RecordCount += publication.RecordCount
	}
	if len(result.Publications) == 0 {
		return nil, fmt.Errorf("no servable existing dataset shard publications selected for %s", schema)
	}
	first := result.Publications[0]
	result.ShardCID = first.ShardCID
	result.IndexCID = first.IndexCID
	result.ManifestCID = first.ManifestCID
	result.PNMCID = first.PNMCID
	return result, nil
}

func (s *ConcreteDatasetPublicationService) ensureDatasetPublicationAssets(ctx context.Context, req DatasetPublicationRequest, publication storage.DatasetShardPublication) (storage.DatasetShardPublication, error) {
	if s == nil || s.store == nil {
		return publication, fmt.Errorf("dataset store is unavailable")
	}
	if avail, _ := s.store.DatasetPublicationAvailability(publication); avail == "available" {
		return publication, nil
	}
	done := s.runs.writingFiles()
	export, err := s.store.RepairDatasetPublicationIndexFromShard(filepath.Join(s.outputDir, safeDatasetPathComponent(publication.SchemaName)), publication)
	if err == nil {
		s.runs.keepFiles(runOf(ctx), export.StaleFiles)
	}
	done()
	if err != nil {
		return publication, fmt.Errorf("repair dataset publication %s index from shard: %w", publication.ShardCID, err)
	}
	if export.RecordCount != publication.RecordCount {
		return publication, fmt.Errorf("repair dataset publication %s record count = %d, want %d", publication.ShardCID, export.RecordCount, publication.RecordCount)
	}
	if export.ShardSHA256 != publication.ShardSHA256 || export.ResultSHA256 != publication.ResultSHA256 {
		return publication, fmt.Errorf("repair dataset publication %s would change shard identity", publication.ShardCID)
	}
	if export.ShardCID == publication.ShardCID &&
		export.IndexCID == publication.IndexCID &&
		export.IndexSHA256 == publication.IndexSHA256 &&
		export.QuerySHA256 == publication.QuerySHA256 {
		s.dropHeldPublicationFiles(export, nil, publication.ShardCID, publication.IndexCID, "")
		return publication, nil
	}
	if publication.ManifestCID != "" && publication.PNMCID != "" {
		if pnm, pnmErr := s.store.GetRecord("PNM.fbs", publication.PNMCID); pnmErr == nil && len(pnm.Data) > 0 {
			if manifestBytes, fetchErr := storage.FetchIPFSBlockByCID(ctx, s.ipfsAPIURL, publication.ManifestCID); fetchErr == nil && len(manifestBytes) > 0 {
				if proof, verifyErr := s.verifyPublicationArtifacts(publication, pnm.Data, manifestBytes); verifyErr == nil && proof.RecordWindow != nil {
					done := s.runs.writingFiles()
					restoreErr := proof.RestorePageIndex(ctx, s.store, publication, s.ipfsAPIURL)
					done()
					if restoreErr != nil {
						return publication, restoreErr
					}
					return publication, nil
				}
			}
		}
	}
	repaired, err := s.republishRepairedDatasetPublication(ctx, req, publication, export)
	if err != nil {
		return publication, err
	}
	return repaired, nil
}

func (s *ConcreteDatasetPublicationService) republishRepairedDatasetPublication(ctx context.Context, req DatasetPublicationRequest, publication storage.DatasetShardPublication, export *storage.DatasetExport) (storage.DatasetShardPublication, error) {
	if publication.Limit <= 0 {
		return publication, fmt.Errorf("repair dataset publication %s: window limit is required", publication.ShardCID)
	}
	repairReq := req
	repairReq.Schema = publication.SchemaName
	repairReq.ProviderID = publication.ProviderID
	repairReq.SourceName = publication.SourceName
	repairReq.BatchID = publication.BatchID
	sourceIdentity := datasetPublicationSourceIdentity{
		ProviderID: publication.ProviderID,
		SourceName: publication.SourceName,
		BatchID:    publication.BatchID,
	}
	filter := storage.IndexedRecordQuery{
		SchemaName:          publication.SchemaName,
		ProviderID:          publication.ProviderID,
		SourceName:          publication.SourceName,
		BatchID:             publication.BatchID,
		Limit:               publication.Limit,
		Offset:              publication.Offset,
		AllowLargeResultSet: true,
		OrderByCID:          true,
	}
	part := publication.Offset/publication.Limit + 1
	updateID := datasetUpdateID(repairReq, s.now(), part)
	_, repaired, err := s.publishDatasetExport(ctx, repairReq, publication.SchemaName, filter, sourceIdentity, updateID, export, false)
	if err != nil {
		return publication, fmt.Errorf("republish repaired dataset publication %s: %w", publication.ShardCID, err)
	}
	return repaired, nil
}

func (s *ConcreteDatasetPublicationService) publicationStoreForRequest(req DatasetPublicationRequest) (*storage.FlatSQLStore, DatasetPublicationRequest, func(), error) {
	datastoreKey := strings.TrimSpace(req.DatastoreKey)
	if datastoreKey == "" {
		return s.store, req, func() {}, nil
	}
	store, err := s.store.OpenRegisteredDatastore(datastoreKey)
	if err != nil {
		return nil, req, nil, fmt.Errorf("open publication datastore %s: %w", datastoreKey, err)
	}
	closeStore := func() { _ = store.Close() }
	identity, ok, err := store.DatastoreIdentity()
	if err != nil {
		closeStore()
		return nil, req, nil, err
	}
	if ok {
		if strings.TrimSpace(req.Schema) == "" {
			req.Schema = identity.SchemaName
		}
		req.ProviderID = identity.ProviderID
		req.SourceName = identity.SourceName
		req.BatchID = identity.BatchHead
	}
	return store, req, closeStore, nil
}

func datasetPublicationExportFilter(req DatasetPublicationRequest, schema string, limit, offset int) storage.IndexedRecordQuery {
	filter := storage.IndexedRecordQuery{
		SchemaName:          schema,
		Limit:               limit,
		Offset:              offset,
		AllowLargeResultSet: true,
		OrderByCID:          true,
	}
	if strings.TrimSpace(req.DatastoreKey) == "" {
		filter.ProviderID = strings.TrimSpace(req.ProviderID)
		filter.SourceName = strings.TrimSpace(req.SourceName)
		filter.BatchID = strings.TrimSpace(req.BatchID)
	}
	return filter
}

// datasetPublicationShardByteBudget resolves the per-shard byte cap for a
// request: explicit value, node default, or explicitly unbounded (negative).
func datasetPublicationShardByteBudget(req DatasetPublicationRequest) int64 {
	switch {
	case req.MaxShardBytes < 0:
		return 0
	case req.MaxShardBytes > 0:
		return req.MaxShardBytes
	default:
		return DefaultDatasetPublicationMaxShardBytes
	}
}

// byteBoundedExportFilter narrows a window to the byte budget BEFORE the export
// reads anything, by probing the record lengths the store already recorded.
//
// The narrowing lands in filter.Limit itself, which is deliberate: a shard's
// identity, its reuse key, and the consumer's cursor are all (offset, limit),
// so a byte-cut shard is an ordinary shard of a smaller window rather than a
// short read of a larger one. Returns the (possibly unchanged) filter and the
// effective record limit.
func (s *ConcreteDatasetPublicationService) byteBoundedExportFilter(
	req DatasetPublicationRequest,
	schema string,
	limit, offset int,
) (storage.IndexedRecordQuery, int, error) {
	filter := datasetPublicationExportFilter(req, schema, limit, offset)
	filter.Selection = s.selection
	budget := datasetPublicationShardByteBudget(req)
	if s.selection != nil {
		if budget > 0 {
			bounded, truncated, err := s.selection.ByteWindow(filter, budget)
			if err != nil {
				return filter, limit, err
			}
			if truncated && bounded > 0 && bounded < limit {
				filter.Limit = bounded
				return filter, bounded, nil
			}
		}
		return filter, limit, nil
	}
	if budget <= 0 || s.store == nil {
		return filter, limit, nil
	}
	bounded, truncated, err := s.store.IndexedRecordWindowLimitForBytes(filter, budget)
	if err != nil {
		return filter, limit, fmt.Errorf("probe shard byte budget: %w", err)
	}
	// ONLY a real byte cut narrows the window. A window that merely holds fewer
	// rows than its limit keeps the limit it was asked for: that number is the
	// shard's identity and the consumer's cursor, and rewriting it for a short
	// tail would republish an existing shard under a new key.
	if !truncated || bounded <= 0 || bounded >= limit {
		return filter, limit, nil
	}
	log.Debugf("Shard byte budget cut %s window offset=%d from %d to %d records (budget %d bytes)",
		schema, offset, limit, bounded, budget)
	return datasetPublicationExportFilter(req, schema, bounded, offset), bounded, nil
}

// seriesExportFilter is byteBoundedExportFilter for a window of a series.
// With a publication plan the window's records come from the plan (its CIDs
// in the filter) and the byte cut from the plan's stored lengths: the same
// window, read by CID instead of re-reading every record before its offset.
func (s *ConcreteDatasetPublicationService) seriesExportFilter(
	req DatasetPublicationRequest,
	schema string,
	limit, offset int,
) (storage.IndexedRecordQuery, int, error) {
	if s.plan == nil {
		return s.byteBoundedExportFilter(req, schema, limit, offset)
	}
	cids, cut, err := s.plan.Next(offset, limit, datasetPublicationShardByteBudget(req))
	if err != nil {
		return storage.IndexedRecordQuery{}, limit, fmt.Errorf("publication plan: %w", err)
	}
	if cut && len(cids) > 0 && len(cids) < limit {
		limit = len(cids)
	}
	filter := datasetPublicationExportFilter(req, schema, limit, offset)
	filter.CIDs = cids
	if filter.CIDs == nil {
		filter.CIDs = []string{}
	}
	log.Infof("Dataset publication window %s %s/%s/%s offset=%d limit=%d: %d records read by CID from the plan",
		schema, filter.ProviderID, filter.SourceName, filter.BatchID, offset, limit, len(cids))
	return filter, limit, nil
}

// datasetPublicationScopedToWholeBatch reports a request whose scope is already
// stated by an explicit batch id and which asked for no head. Its export is
// bounded by the batch filter, so the head limit has nothing left to protect
// and only truncates what the caller asked to publish.
func datasetPublicationScopedToWholeBatch(req DatasetPublicationRequest) bool {
	return strings.TrimSpace(req.BatchID) != "" && req.Limit <= 0
}

func datasetPublicationSourceIdentityFromRequest(req DatasetPublicationRequest) datasetPublicationSourceIdentity {
	return datasetPublicationSourceIdentity{
		ProviderID: strings.TrimSpace(req.ProviderID),
		SourceName: strings.TrimSpace(req.SourceName),
		BatchID:    strings.TrimSpace(req.BatchID),
	}
}

func (s *ConcreteDatasetPublicationService) publishDatasetUpdateSeries(ctx context.Context, req DatasetPublicationRequest, schema string) (*DatasetPublicationResult, []string, error) {
	chunkSize := req.ChunkSize
	if chunkSize <= 0 {
		// A whole-batch publication is a sync payload, not a feed head: chunk
		// it like one. At the 250 default a 32k batch would be announced as 129
		// separate signed publications.
		if req.FullCatalog || datasetPublicationScopedToWholeBatch(req) {
			chunkSize = defaultFullCatalogPublicationChunkSize
		} else {
			chunkSize = defaultDatasetPublicationLimit
		}
	}
	if chunkSize > maxDatasetPublicationChunkSize {
		chunkSize = maxDatasetPublicationChunkSize
	}
	totalLimit := req.Limit
	if totalLimit <= 0 {
		totalLimit = unlimitedDatasetPublicationLimit()
	}
	datasetID := strings.TrimSpace(req.DatasetID)
	if datasetID == "" {
		datasetID = "sdn-" + safeDatasetPathComponent(strings.TrimSuffix(schema, ".fbs")) + "-full"
	}
	series := &DatasetPublicationResult{Schema: schema}
	pruneStale := req.FullCatalog && req.Limit <= 0
	pruneOffset := 0
	// The windows this series published. A series with no head limit
	// describes its whole scope, so any other window of the scope is a stale
	// version of it (a byte-cut window that drifted, a tail that shrank) and
	// stops being advertised before the CAR bundle is built over the scope.
	var windows []storage.DatasetShardPublication
	var before []storage.DatasetShardPublication
	if req.Limit <= 0 {
		scope := datasetPublicationSourceIdentityFromRequest(req)
		listed, err := s.store.ListDatasetShardPublications(storage.DatasetShardPublicationQuery{
			SchemaName:   schema,
			ProviderID:   scope.ProviderID,
			SourceName:   scope.SourceName,
			BatchID:      scope.BatchID,
			QueryProfile: storage.DatasetPublicationQueryProfile,
		})
		if err != nil {
			return nil, nil, atPublicationStep("list publications", fmt.Errorf("list dataset shard publications before the series: %w", err))
		}
		before = listed
	}
	signedTotal := 0
	if s.selectionTotalSet {
		signedTotal = s.selectionTotal
	}
	// The cursor advances by the EFFECTIVE window, not by the requested chunk:
	// a byte-budget cut makes a part smaller than chunkSize, and advancing by
	// chunkSize would skip the records the cut deferred.
	for offset, part := 0, 1; offset < totalLimit && (!s.selectionTotalSet || offset < signedTotal); part++ {
		limit := chunkSize
		if remaining := totalLimit - offset; remaining < limit {
			limit = remaining
		}
		partReq := req
		partReq.DatasetID = datasetID
		partCtx := withPublicationWindow(ctx, part)
		filter, effectiveLimit, err := s.seriesExportFilter(partReq, schema, limit, offset)
		if err != nil {
			return nil, nil, atPublicationStep("plan window", err)
		}
		if s.selectionTotalSet {
			total := uint64(signedTotal)
			filter.TotalRecordCount = &total
		}
		publication, err := s.publishDatasetUpdatePart(partCtx, partReq, schema, filter, datasetPublicationSourceIdentityFromRequest(partReq), datasetUpdateID(partReq, s.now(), part))
		if errors.Is(err, storage.ErrPublicationPlanStale) {
			// The lane changed under the plan: this window and the rest of
			// the series read the CID window by offset.
			log.Warnf("Dataset publication %s %s/%s offset=%d: %v; reading the rest of the series by offset", schema, partReq.ProviderID, partReq.SourceName, offset, err)
			s.plan.Close()
			s.plan = nil
			if filter, effectiveLimit, err = s.seriesExportFilter(partReq, schema, limit, offset); err != nil {
				return nil, nil, atPublicationStep("plan window", err)
			}
			if s.selectionTotalSet {
				total := uint64(signedTotal)
				filter.TotalRecordCount = &total
			}
			publication, err = s.publishDatasetUpdatePart(partCtx, partReq, schema, filter, datasetPublicationSourceIdentityFromRequest(partReq), datasetUpdateID(partReq, s.now(), part))
		}
		limit = effectiveLimit
		if err != nil {
			if !s.selectionTotalSet && offset > 0 && strings.Contains(err.Error(), "no records match export query") {
				if pruneStale {
					pruneOffset = offset
				}
				break
			}
			return nil, nil, err
		}
		windows = append(windows, storage.DatasetShardPublication{Offset: filter.Offset, Limit: filter.Limit})
		series.Publications = append(series.Publications, *publication)
		series.RecordCount += publication.RecordCount
		if pruneStale {
			pruneOffset = offset + limit
		}
		if publication.RecordCount < limit {
			break
		}
		offset += limit
	}
	if s.selectionTotalSet {
		if expected := min(totalLimit, signedTotal); expected > 0 && series.RecordCount != expected {
			return nil, nil, atPublicationStep("export", fmt.Errorf("published %d of %d expected records in the pinned selection", series.RecordCount, expected))
		}
	}
	if len(series.Publications) == 0 {
		return nil, nil, atPublicationStep("export", fmt.Errorf("export dataset window: no records match export query"))
	}
	if pruneStale {
		if err := s.pruneStaleDatasetShardPublications(req, schema, pruneOffset); err != nil {
			return nil, nil, atPublicationStep("prune", err)
		}
	}
	if req.Limit <= 0 {
		if err := s.pruneDatasetShardPublicationsOutsideSeries(req, schema, windows, before); err != nil {
			return nil, nil, atPublicationStep("prune", err)
		}
	}
	publications, err := s.store.ListDatasetShardPublications(storage.DatasetShardPublicationQuery{
		SchemaName:   schema,
		ProviderID:   strings.TrimSpace(req.ProviderID),
		SourceName:   strings.TrimSpace(req.SourceName),
		BatchID:      strings.TrimSpace(req.BatchID),
		QueryProfile: storage.DatasetPublicationQueryProfile,
	})
	if err != nil {
		return nil, nil, atPublicationStep("CAR bundle", fmt.Errorf("load dataset shard publications for CAR bundle: %w", err))
	}
	carCIDs, err := s.recordShardGroupCARBundle(ctx, publications, schema)
	if err != nil {
		return nil, nil, atPublicationStep("CAR bundle", err)
	}
	first := series.Publications[0]
	series.ShardCID = first.ShardCID
	series.IndexCID = first.IndexCID
	series.ManifestCID = first.ManifestCID
	series.PNMCID = first.PNMCID
	return series, carCIDs, nil
}

func (s *ConcreteDatasetPublicationService) pruneStaleDatasetShardPublications(req DatasetPublicationRequest, schema string, staleOffset int) error {
	if staleOffset < 0 {
		return fmt.Errorf("prune stale dataset shard publications: stale offset must be non-negative")
	}
	_, err := s.store.DeleteDatasetShardPublicationsAtOrAfterOffset(storage.DatasetShardPublicationQuery{
		SchemaName:   schema,
		ProviderID:   strings.TrimSpace(req.ProviderID),
		SourceName:   strings.TrimSpace(req.SourceName),
		BatchID:      strings.TrimSpace(req.BatchID),
		QueryProfile: storage.DatasetPublicationQueryProfile,
	}, staleOffset)
	if err != nil {
		return fmt.Errorf("prune stale dataset shard publications: %w", err)
	}
	return nil
}

func unlimitedDatasetPublicationLimit() int {
	return int(^uint(0) >> 1)
}

func (s *ConcreteDatasetPublicationService) publishDatasetUpdatePart(ctx context.Context, req DatasetPublicationRequest, schema string, filter storage.IndexedRecordQuery, sourceIdentity datasetPublicationSourceIdentity, updateID string) (*DatasetPublicationResult, error) {
	done := s.runs.writingFiles()
	export, err := s.store.ExportDatasetWindow(filepath.Join(s.outputDir, safeDatasetPathComponent(schema)), storage.IndexedRecordQuery{
		Selection:           filter.Selection,
		CIDs:                filter.CIDs,
		SchemaName:          filter.SchemaName,
		ProviderID:          filter.ProviderID,
		SourceName:          filter.SourceName,
		BatchID:             filter.BatchID,
		Limit:               filter.Limit,
		Offset:              filter.Offset,
		TotalRecordCount:    filter.TotalRecordCount,
		AllowLargeResultSet: filter.AllowLargeResultSet,
		OrderByCID:          true,
	})
	if err == nil {
		s.runs.keepFiles(runOf(ctx), export.StaleFiles)
	}
	done()
	if err != nil {
		return nil, atPublicationStep("export", fmt.Errorf("export dataset window: %w", err))
	}
	if err := s.checkOrganizationExport(export); err != nil {
		return nil, atPublicationStep("check organization records", fmt.Errorf("schema %s %w: %w", schema, errPrivatePublication, err))
	}
	if reusable, ok, err := s.reusableDatasetPublicationResult(ctx, req, schema, filter, sourceIdentity, export); err != nil {
		return nil, atPublicationStep("reuse earlier publication", err)
	} else if ok {
		s.dropHeldPublicationFiles(export, nil, reusable.ShardCID, reusable.IndexCID, "")
		return reusable, nil
	}
	result, _, err := s.publishDatasetExport(ctx, req, schema, filter, sourceIdentity, updateID, export, true)
	return result, err
}

// dropHeldPublicationFiles removes the local staging shard, index, and
// manifest files once the node's local IPFS repository confirms it holds the
// full content at the recorded byte length (stack #3251). When no local IPFS
// repository is installed on the store, the files stay on disk as the backing
// store.
func (s *ConcreteDatasetPublicationService) dropHeldPublicationFiles(
	export *storage.DatasetExport,
	manifest *storage.DatasetPublicationManifest,
	shardCID, indexCID, manifestCID string,
) {
	if s == nil || s.store == nil || !s.store.HasPublicationContent() {
		return
	}
	drop := func(role, path, cid string, wantBytes int64) {
		path = strings.TrimSpace(path)
		cid = strings.TrimSpace(cid)
		if path == "" || cid == "" {
			return
		}
		size, held := s.store.PublicationContentHeld(cid)
		if !held || (wantBytes > 0 && size != wantBytes) {
			return
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			log.Warnf("remove staged publication %s %s: %v", role, path, err)
		}
	}
	if export != nil {
		drop("shard", export.ShardPath, shardCID, export.ShardBytes)
		drop("index", export.IndexPath, indexCID, export.IndexBytes)
	}
	if manifest != nil {
		drop("manifest", manifest.Path, manifestCID, manifest.ByteLength)
	}
}

func (s *ConcreteDatasetPublicationService) publishDatasetExport(
	ctx context.Context,
	req DatasetPublicationRequest,
	schema string,
	filter storage.IndexedRecordQuery,
	sourceIdentity datasetPublicationSourceIdentity,
	updateID string,
	export *storage.DatasetExport,
	announce bool,
) (*DatasetPublicationResult, storage.DatasetShardPublication, error) {
	if export == nil {
		return nil, storage.DatasetShardPublication{}, fmt.Errorf("dataset export is required")
	}
	var publicationCutoff, publicationSourceCutoff *int64
	if s.pairedSnapshot {
		const maxCutoff = uint64(1<<63 - 1)
		if filter.Selection == nil || filter.Selection.Cutoff > maxCutoff || filter.Selection.SourceCutoff > maxCutoff {
			return nil, storage.DatasetShardPublication{}, fmt.Errorf("paired snapshot cutoffs must fit int64")
		}
		cutoff, sourceCutoff := int64(filter.Selection.Cutoff), int64(filter.Selection.SourceCutoff)
		publicationCutoff, publicationSourceCutoff = &cutoff, &sourceCutoff
	}
	if err := s.checkOrganizationExport(export); err != nil {
		return nil, storage.DatasetShardPublication{}, atPublicationStep("check organization records", fmt.Errorf("schema %s %w: %w", schema, errPrivatePublication, err))
	}
	pins := s.lanePins(schema, sourceIdentity.ProviderID, sourceIdentity.SourceName)
	published, err := storage.PublishDatasetExportToIPFS(ctx, pins, export)
	if err != nil {
		return nil, storage.DatasetShardPublication{}, atPublicationStep("pin shard and index", err)
	}
	export.ShardCID = published.ShardCID
	export.IndexCID = published.IndexCID

	publishedAt := s.now()
	datasetID := strings.TrimSpace(req.DatasetID)
	if datasetID == "" {
		datasetID = "sdn-" + safeDatasetPathComponent(strings.TrimSuffix(schema, ".fbs"))
	}
	manifest, err := storage.BuildSignedDatasetPublicationManifest(s.outputDir, storage.DatasetPublicationManifestOptions{
		Export:         export,
		DatasetID:      datasetID,
		UpdateID:       updateID,
		ProviderPeerID: s.providerPeerID,
		ProviderEPMCID: s.providerEPMCID,
		PublishedAt:    publishedAt,
		SigningKey:     s.signingKey,
		SchemaHash:     datasetPublicationSchemaHash(schema),
	})
	if err != nil {
		return nil, storage.DatasetShardPublication{}, atPublicationStep("sign manifest", err)
	}
	manifestCID, err := storage.PublishDatasetPublicationManifestToIPFS(ctx, pins, manifest)
	if err != nil {
		return nil, storage.DatasetShardPublication{}, atPublicationStep("pin manifest", err)
	}
	manifest.CID = manifestCID
	pnmBytes, err := storage.BuildDatasetPublicationPNM(manifest, storage.DatasetPublicationPNMOptions{
		PublishedAt: publishedAt,
		SigningKey:  s.signingKey,
	})
	if err != nil {
		return nil, storage.DatasetShardPublication{}, atPublicationStep("sign PNM", err)
	}
	var pnmCID string
	if s.store != nil {
		var err error
		pnmCID, err = s.store.Store("PNM.fbs", pnmBytes, s.providerPeerID, nil)
		if err != nil {
			return nil, storage.DatasetShardPublication{}, atPublicationStep("store PNM", fmt.Errorf("store dataset publication PNM: %w", err))
		}
	}
	shardPublication := storage.DatasetShardPublication{
		SchemaName:              schema,
		ProviderID:              sourceIdentity.ProviderID,
		SourceName:              sourceIdentity.SourceName,
		BatchID:                 sourceIdentity.BatchID,
		QueryProfile:            storage.DatasetPublicationQueryProfile,
		Offset:                  filter.Offset,
		Limit:                   filter.Limit,
		RecordCount:             export.RecordCount,
		ByteCount:               export.ShardBytes,
		ShardCID:                export.ShardCID,
		IndexCID:                export.IndexCID,
		ManifestCID:             manifest.CID,
		PNMCID:                  pnmCID,
		ShardSHA256:             export.ShardSHA256,
		IndexSHA256:             export.IndexSHA256,
		QuerySHA256:             export.QuerySHA256,
		ResultSHA256:            export.ResultSHA256,
		PublishedAt:             publishedAt,
		PublicationCutoff:       publicationCutoff,
		PublicationSourceCutoff: publicationSourceCutoff,
	}
	upsert := s.store.UpsertDatasetShardPublication
	if announce {
		// Until the publication completes, this window is one of a
		// publication that has not: if it fails or is cut from here on, the
		// row stays and must never count as a completed publication. The
		// row and its unfinished mark are written in one transaction.
		lane := storage.DatasetPublicationLane{SchemaName: schema, ProviderID: sourceIdentity.ProviderID, SourceName: sourceIdentity.SourceName}
		upsert = func(pub storage.DatasetShardPublication) error {
			return s.store.UpsertUnfinishedDatasetShardPublication(lane, pub)
		}
	}
	if err := upsert(shardPublication); err != nil {
		return nil, storage.DatasetShardPublication{}, atPublicationStep("record publication", fmt.Errorf("record dataset shard publication: %w", err))
	}
	publishedShard, found, err := s.store.FindDatasetShardPublication(storage.DatasetShardPublicationQuery{
		SchemaName:   schema,
		ProviderID:   sourceIdentity.ProviderID,
		SourceName:   sourceIdentity.SourceName,
		BatchID:      sourceIdentity.BatchID,
		QueryProfile: storage.DatasetPublicationQueryProfile,
		Offset:       filter.Offset,
		Limit:        filter.Limit,
		RecordCount:  export.RecordCount,
	})
	if err != nil {
		return nil, storage.DatasetShardPublication{}, atPublicationStep("record publication", fmt.Errorf("load dataset feed head: %w", err))
	}
	if !found {
		return nil, storage.DatasetShardPublication{}, atPublicationStep("record publication", fmt.Errorf("load dataset feed head: published shard was not found"))
	}
	if err := s.recordDatasetPublicationPins(publishedShard, export, manifest, pnmCID, pnmBytes); err != nil {
		return nil, storage.DatasetShardPublication{}, atPublicationStep("record pins", err)
	}
	s.dropHeldPublicationFiles(export, manifest, publishedShard.ShardCID, publishedShard.IndexCID, publishedShard.ManifestCID)
	if err := s.recordDatasetPublicationChannel(req, sourceIdentity, publishedShard, manifest.Bytes, pnmBytes); err != nil {
		return nil, storage.DatasetShardPublication{}, atPublicationStep("record channel", err)
	}
	if announce {
		if err := injectedPublicationFault(ctx, "announce"); err != nil {
			return nil, storage.DatasetShardPublication{}, atPublicationStep("announce", err)
		}
		if err := s.announceDatasetPublication(ctx, req, publishedShard, pnmBytes); err != nil {
			return nil, storage.DatasetShardPublication{}, atPublicationStep("announce", err)
		}
	}
	return &DatasetPublicationResult{
		Schema:      schema,
		RecordCount: export.RecordCount,
		ShardCID:    export.ShardCID,
		IndexCID:    export.IndexCID,
		ManifestCID: manifest.CID,
		PNMCID:      pnmCID,
	}, publishedShard, nil
}

func (s *ConcreteDatasetPublicationService) recordDatasetPublicationChannel(
	req DatasetPublicationRequest,
	sourceIdentity datasetPublicationSourceIdentity,
	publishedShard storage.DatasetShardPublication,
	manifestBytes []byte,
	pnmBytes []byte,
) error {
	if s == nil || s.channelRecorder == nil {
		return nil
	}
	providerPublicKey, ok := s.signingKey.Public().(ed25519.PublicKey)
	if !ok || len(providerPublicKey) != ed25519.PublicKeySize {
		return fmt.Errorf("record dataset publication channel: provider public key is unavailable")
	}
	sourceID := datasetPublicationChannelSourceID(req, sourceIdentity)
	if sourceID == "" {
		return nil
	}
	wrappedProviderKey, wrapErr := crypto.UnmarshalEd25519PublicKey(providerPublicKey)
	if wrapErr != nil {
		return wrapErr
	}
	return s.channelRecorder.RecordDatasetPublicationChannelUpdate(DatasetPublicationChannelUpdate{
		Schema:            publishedShard.SchemaName,
		SourceID:          sourceID,
		PNMBytes:          pnmBytes,
		ManifestBytes:     manifestBytes,
		ProviderPublicKey: wrappedProviderKey,
		PublishedShard:    publishedShard,
	})
}

func datasetPublicationChannelSourceID(req DatasetPublicationRequest, sourceIdentity datasetPublicationSourceIdentity) string {
	for _, value := range []string{sourceIdentity.ProviderID, req.ProviderID, sourceIdentity.SourceName, req.SourceName} {
		if sourceID := strings.TrimSpace(value); sourceID != "" {
			return sourceID
		}
	}
	return ""
}

func (s *ConcreteDatasetPublicationService) publishedShardFromResult(
	schema string,
	filter storage.IndexedRecordQuery,
	sourceIdentity datasetPublicationSourceIdentity,
	result *DatasetPublicationResult,
) (storage.DatasetShardPublication, error) {
	if result == nil {
		return storage.DatasetShardPublication{}, fmt.Errorf("load dataset shard publication: result is required")
	}
	published, found, err := s.store.FindDatasetShardPublication(storage.DatasetShardPublicationQuery{
		SchemaName:   schema,
		ProviderID:   sourceIdentity.ProviderID,
		SourceName:   sourceIdentity.SourceName,
		BatchID:      sourceIdentity.BatchID,
		QueryProfile: storage.DatasetPublicationQueryProfile,
		Offset:       filter.Offset,
		Limit:        filter.Limit,
		RecordCount:  result.RecordCount,
	})
	if err != nil {
		return storage.DatasetShardPublication{}, fmt.Errorf("load dataset shard publication: %w", err)
	}
	if !found {
		return storage.DatasetShardPublication{}, fmt.Errorf("load dataset shard publication: published shard was not found")
	}
	return published, nil
}

// verifyPublicationArtifacts ties the signed announcement and the DPM to
// this exact listing, including its signed DPMRecordWindow.
func (s *ConcreteDatasetPublicationService) verifyPublicationArtifacts(pub storage.DatasetShardPublication, pnmBytes, manifestBytes []byte) (storage.DatasetPublicationManifestTrustEvidence, error) {
	var empty storage.DatasetPublicationManifestTrustEvidence
	if len(s.signingKey) != ed25519.PrivateKeySize {
		return empty, fmt.Errorf("ed25519 signing key is unavailable")
	}
	providerKey, err := crypto.UnmarshalEd25519PublicKey(s.signingKey.Public().(ed25519.PublicKey))
	if err != nil {
		return empty, err
	}
	announcement, err := channelmodel.VerifySignedPNMEnvelopeWithProviderKey(pnmBytes, providerKey)
	if err != nil {
		return empty, err
	}
	proof, err := storage.VerifySignedDatasetPublicationManifest(manifestBytes, providerKey)
	if err != nil {
		return empty, err
	}
	if announcement.CID != pub.ManifestCID || proof.ManifestCID != pub.ManifestCID || announcement.FileID != proof.FileID ||
		proof.ProviderPeer != s.providerPeerID || (proof.RecordWindow != nil && !proof.MatchesPage(pub)) {
		return empty, fmt.Errorf("signed announcement and manifest do not match publication %s", pub.ManifestCID)
	}
	return proof, nil
}

func recordWindowsEqual(a, b *storage.DatasetRecordWindow) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func (s *ConcreteDatasetPublicationService) reusableDatasetPublicationResult(
	ctx context.Context,
	req DatasetPublicationRequest,
	schema string,
	filter storage.IndexedRecordQuery,
	sourceIdentity datasetPublicationSourceIdentity,
	export *storage.DatasetExport,
) (*DatasetPublicationResult, bool, error) {
	if s == nil || s.store == nil || export == nil {
		return nil, false, nil
	}
	existing, found, err := s.store.FindDatasetShardPublication(storage.DatasetShardPublicationQuery{
		SchemaName:   schema,
		ProviderID:   sourceIdentity.ProviderID,
		SourceName:   sourceIdentity.SourceName,
		BatchID:      sourceIdentity.BatchID,
		QueryProfile: storage.DatasetPublicationQueryProfile,
		Offset:       filter.Offset,
		Limit:        filter.Limit,
		RecordCount:  export.RecordCount,
	})
	if err != nil {
		return nil, false, fmt.Errorf("find reusable dataset shard publication: %w", err)
	}
	if !found {
		return nil, false, nil
	}
	if strings.TrimSpace(existing.PNMCID) == "" {
		return nil, false, nil
	}
	if existing.RecordCount != export.RecordCount ||
		existing.ByteCount != export.ShardBytes ||
		existing.ShardSHA256 != export.ShardSHA256 ||
		existing.IndexSHA256 != export.IndexSHA256 ||
		existing.QuerySHA256 != export.QuerySHA256 ||
		existing.ResultSHA256 != export.ResultSHA256 ||
		existing.ShardCID == "" ||
		existing.IndexCID == "" ||
		existing.ManifestCID == "" {
		return nil, false, nil
	}
	if s.store.HasPublicationContent() {
		shardSize, shardHeld := s.store.PublicationContentHeld(existing.ShardCID)
		if !shardHeld || (existing.ByteCount > 0 && shardSize != existing.ByteCount) {
			return nil, false, nil
		}
		indexSize, indexHeld := s.store.PublicationContentHeld(existing.IndexCID)
		if !indexHeld || indexSize <= 0 {
			return nil, false, nil
		}
	}
	pnmRecord, err := s.store.GetRecord("PNM.fbs", existing.PNMCID)
	if err != nil {
		if errors.Is(err, storage.ErrRecordNotFound) || strings.Contains(strings.ToLower(err.Error()), "not found") {
			// The publication row outlived its $PNM record (a record store
			// rebuilt from its publishers, or wiped): the window is published
			// again rather than refused on every retry (multi-body round 2).
			log.Infof("Republishing %s %s/%s window offset=%d: its earlier $PNM %s is no longer held",
				schema, sourceIdentity.ProviderID, sourceIdentity.SourceName, filter.Offset, existing.PNMCID)
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("load reusable dataset publication PNM: %w", err)
	}
	if len(pnmRecord.Data) == 0 {
		return nil, false, fmt.Errorf("load reusable dataset publication PNM: empty record %s", existing.PNMCID)
	}
	if s.providerPeerID != "" && strings.TrimSpace(pnmRecord.PeerID) != "" && strings.TrimSpace(pnmRecord.PeerID) != s.providerPeerID {
		return nil, false, nil
	}
	manifestBytes, err := storage.FetchIPFSBlockByCID(ctx, s.ipfsAPIURL, existing.ManifestCID)
	if err != nil {
		return nil, false, fmt.Errorf("load reusable dataset publication DPM: %w", err)
	}
	if len(manifestBytes) == 0 {
		return nil, false, fmt.Errorf("load reusable dataset publication DPM: empty CID %s", existing.ManifestCID)
	}
	if len(s.signingKey) == ed25519.PrivateKeySize {
		proof, err := s.verifyPublicationArtifacts(existing, pnmRecord.Data, manifestBytes)
		if err != nil || !recordWindowsEqual(proof.RecordWindow, export.RecordWindow) {
			return nil, false, nil
		}
	}
	if err := s.recordDatasetPublicationChannel(req, sourceIdentity, existing, manifestBytes, pnmRecord.Data); err != nil {
		return nil, false, err
	}
	if err := s.announceDatasetPublication(ctx, req, existing, pnmRecord.Data); err != nil {
		return nil, false, err
	}
	return &DatasetPublicationResult{
		Schema:      schema,
		RecordCount: existing.RecordCount,
		ShardCID:    existing.ShardCID,
		IndexCID:    existing.IndexCID,
		ManifestCID: existing.ManifestCID,
		PNMCID:      existing.PNMCID,
	}, true, nil
}

func (s *ConcreteDatasetPublicationService) announceDatasetPublication(ctx context.Context, req DatasetPublicationRequest, publishedShard storage.DatasetShardPublication, pnmBytes []byte) error {
	return s.publisher.PublishDatasetUpdatePNM(ctx, sdnpubsub.DatasetUpdateAnnouncement{
		PNM:     pnmBytes,
		Schemas: s.announcementSchemas(publishedShard.SchemaName, req),
	})
}

// recordShardGroupCARBundle makes sure shard-group CAR bundles cover the
// scope's current head and returns their CIDs. Bundles live in kubo: the
// staging file is removed as soon as kubo has pinned it.
//
// Only groups of two or more shards get a bundle (storage.PlanShardGroupCARBundles):
// a one-shard CAR is the shard's bytes pinned a second time. A scope whose
// shards all stand alone — every single-shard lane — gets none, and a
// one-shard bundle recorded before this rule is released here.
func (s *ConcreteDatasetPublicationService) recordShardGroupCARBundle(ctx context.Context, publications []storage.DatasetShardPublication, schema string) ([]string, error) {
	if len(publications) == 0 {
		return nil, nil
	}
	last := publications[len(publications)-1]
	head := last.FeedHead
	if head == "" {
		head = datasync.PublishedFeedHead(schema, last.ProviderID, last.SourceName, last.BatchID, last.QueryProfile, publications)
	}
	carOutputDir := filepath.Join(s.outputDir, safeDatasetPathComponent(schema), "car")
	existing, err := s.store.ListPinLedgerEntries(storage.PinLedgerQuery{
		SchemaName:        schema,
		ProviderPeerID:    s.providerPeerID,
		ProviderID:        last.ProviderID,
		SourceName:        last.SourceName,
		BatchID:           last.BatchID,
		QueryProfile:      last.QueryProfile,
		Role:              "shard-group-car",
		VerificationState: "verified",
	})
	if err != nil {
		return nil, fmt.Errorf("list existing shard-group CAR bundle pins: %w", err)
	}
	var totalRows int64
	var totalBytes int64
	for _, publication := range publications {
		totalRows += int64(publication.RecordCount)
		totalBytes += publication.ByteCount
	}
	bundles := storage.PlanShardGroupCARBundles(publications, storage.DefaultShardGroupCARMaxSourceBytes)
	var bundledRows int64
	for _, bundle := range bundles {
		bundledRows += bundle.Rows
	}
	var existingHeadRows int64
	var existingHeadCIDs []string
	for _, entry := range existing {
		if entry.Head == head && entry.CID != "" && entry.ByteHash != "" && entry.ByteCount > 0 &&
			!storage.ShardGroupCARCoversOneSegment(entry, len(publications)) {
			existingHeadRows += entry.RowCount
			existingHeadCIDs = append(existingHeadCIDs, entry.CID)
		}
	}
	if len(bundles) == 0 {
		return nil, s.retireStaleShardGroupCARBundles(ctx, existing, head, len(publications), carOutputDir)
	}
	if bundledRows > 0 && existingHeadRows >= bundledRows {
		return existingHeadCIDs, s.retireStaleShardGroupCARBundles(ctx, existing, head, len(publications), carOutputDir)
	}

	providerPublicKey := ""
	if len(s.signingKey) == ed25519.PrivateKeySize {
		if pubKey, ok := s.signingKey.Public().(ed25519.PublicKey); ok {
			providerPublicKey = hex.EncodeToString(pubKey)
		}
	}
	verifiedAt := last.PublishedAt
	if verifiedAt.IsZero() {
		verifiedAt = s.now()
	}
	highWaterMark := datasync.PublishedFeedHighWaterMark(publications, totalRows, totalBytes)
	currentCARCIDs := make([]string, 0, len(bundles))
	for _, bundle := range bundles {
		rootCIDs := make([]string, 0, len(bundle.Publications))
		for _, publication := range bundle.Publications {
			if publication.ShardCID != "" {
				rootCIDs = append(rootCIDs, publication.ShardCID)
			}
		}
		publishedCAR, err := storage.PublishShardGroupCARToIPFS(ctx, s.ipfsAPIURL, s.lanePins(schema, last.ProviderID, last.SourceName), carOutputDir, rootCIDs)
		if err != nil {
			return nil, fmt.Errorf("publish shard-group CAR bundle: %w", err)
		}
		// kubo holds the bundle now; the staging file is a second copy
		// (host-02: 10.6 GB of CAR files beside kubo's own).
		if err := os.Remove(publishedCAR.Path); err != nil && !os.IsNotExist(err) {
			log.Warnf("remove staged shard-group CAR %s: %v", publishedCAR.Path, err)
		}
		currentCARCIDs = append(currentCARCIDs, publishedCAR.CID)
		if err := s.store.UpsertPinLedgerEntry(storage.PinLedgerEntry{
			CID:               publishedCAR.CID,
			SchemaName:        schema,
			ProviderPeerID:    s.providerPeerID,
			ProviderPublicKey: providerPublicKey,
			ProviderID:        last.ProviderID,
			SourceName:        last.SourceName,
			BatchID:           last.BatchID,
			QueryProfile:      last.QueryProfile,
			SnapshotID:        head,
			Head:              head,
			HighWaterMark:     highWaterMark,
			ByteHash:          publishedCAR.SHA256,
			Role:              "shard-group-car",
			SegmentStart:      bundle.SegmentStart,
			SegmentCount:      bundle.SegmentCount,
			RowCount:          bundle.Rows,
			ByteCount:         publishedCAR.ByteCount,
			VerificationState: "verified",
			VerifiedAt:        verifiedAt,
			UpdatedAt:         verifiedAt,
		}); err != nil {
			return nil, fmt.Errorf("record shard-group CAR pin ledger: %w", err)
		}
	}
	if err := s.retireStaleShardGroupCARBundles(ctx, existing, head, len(publications), carOutputDir); err != nil {
		return nil, err
	}
	return currentCARCIDs, nil
}

// retireStaleShardGroupCARBundles releases a scope's bundles that no longer
// serve its current head: bundles of a superseded head (marked stale), and
// one-shard bundles of the current head, which only duplicate a shard
// (released as redundant).
func (s *ConcreteDatasetPublicationService) retireStaleShardGroupCARBundles(ctx context.Context, entries []storage.PinLedgerEntry, currentHead string, segmentCount int, carOutputDir string) error {
	for _, entry := range entries {
		if entry.CID == "" {
			continue
		}
		// Explicit role='archive' skip (graph task pin-archive-plane):
		// archive-plane pins are permanent and are never retired by head
		// supersede. Defensive — the query above filters to shard-group-car —
		// but retirement must stay safe if the listing ever widens.
		if entry.Role == storage.PinLedgerRoleArchive {
			continue
		}
		if entry.Head == currentHead || entry.SnapshotID == currentHead {
			if storage.ShardGroupCARCoversOneSegment(entry, segmentCount) {
				if _, err := s.releaseRedundantShardGroupCAR(ctx, entry); err != nil {
					return err
				}
			}
			continue
		}
		if err := s.lanePins(entry.SchemaName, entry.ProviderID, entry.SourceName).Unpin(ctx, entry.CID); err != nil {
			return fmt.Errorf("unpin stale shard-group CAR %s: %w", entry.CID, err)
		}
		entry.VerificationState = "stale"
		entry.UpdatedAt = s.now()
		if err := s.store.UpsertPinLedgerEntry(entry); err != nil {
			return fmt.Errorf("mark stale shard-group CAR %s: %w", entry.CID, err)
		}
		// A bundle staged before bundles were kept in kubo only.
		if len(entry.ByteHash) >= 16 {
			stale := filepath.Join(carOutputDir, "shard-group-"+entry.ByteHash[:16]+".car")
			if err := os.Remove(stale); err != nil && !os.IsNotExist(err) {
				log.Warnf("remove stale shard-group CAR %s: %v", stale, err)
			}
		}
	}
	return nil
}

// releaseRedundantShardGroupCAR unpins a one-shard bundle and marks its ledger
// row retired, so no manifest advertises it again; the shard it duplicated
// stays pinned under its own row. Returns the bytes kubo no longer pins.
func (s *ConcreteDatasetPublicationService) releaseRedundantShardGroupCAR(ctx context.Context, entry storage.PinLedgerEntry) (int64, error) {
	if err := s.lanePins(entry.SchemaName, entry.ProviderID, entry.SourceName).Unpin(ctx, entry.CID); err != nil {
		return 0, fmt.Errorf("unpin one-shard CAR bundle %s: %w", entry.CID, err)
	}
	entry.VerificationState = storage.PinLedgerStateRetired
	entry.UpdatedAt = s.now()
	if err := s.store.UpsertPinLedgerEntry(entry); err != nil {
		return 0, fmt.Errorf("retire one-shard CAR bundle %s: %w", entry.CID, err)
	}
	if len(entry.ByteHash) >= 16 && s.outputDir != "" {
		staged := filepath.Join(s.outputDir, safeDatasetPathComponent(entry.SchemaName), "car", "shard-group-"+entry.ByteHash[:16]+".car")
		if err := os.Remove(staged); err != nil && !os.IsNotExist(err) {
			log.Warnf("remove staged one-shard CAR %s: %v", staged, err)
		}
	}
	log.Infof("released one-shard CAR bundle %s (%d bytes) of %s %s/%s batch %s: the shard is its own bundle",
		entry.CID, entry.ByteCount, entry.SchemaName, entry.ProviderID, entry.SourceName, entry.BatchID)
	return entry.ByteCount, nil
}

func (s *ConcreteDatasetPublicationService) recordDatasetPublicationPins(
	pub storage.DatasetShardPublication,
	export *storage.DatasetExport,
	manifest *storage.DatasetPublicationManifest,
	pnmCID string,
	pnmBytes []byte,
) error {
	if export == nil {
		return fmt.Errorf("record publication pin ledger: export is required")
	}
	if manifest == nil {
		return fmt.Errorf("record publication pin ledger: manifest is required")
	}
	providerPublicKey := ""
	if len(s.signingKey) == ed25519.PrivateKeySize {
		if pubKey, ok := s.signingKey.Public().(ed25519.PublicKey); ok {
			providerPublicKey = hex.EncodeToString(pubKey)
		}
	}
	verifiedAt := pub.PublishedAt
	if verifiedAt.IsZero() {
		verifiedAt = s.now()
	}
	snapshotID := pub.FeedHead
	if snapshotID == "" {
		snapshotID = pub.ManifestCID
	}
	highWaterMark := datasync.PublishedFeedHighWaterMark([]storage.DatasetShardPublication{pub}, int64(pub.RecordCount), pub.ByteCount)
	entries := []storage.PinLedgerEntry{
		{
			CID:           pub.ShardCID,
			ByteHash:      export.ShardSHA256,
			Role:          "shard",
			RowCount:      int64(pub.RecordCount),
			ByteCount:     export.ShardBytes,
			HighWaterMark: highWaterMark,
		},
		{
			CID:           pub.IndexCID,
			ByteHash:      export.IndexSHA256,
			Role:          "index",
			ByteCount:     export.IndexBytes,
			HighWaterMark: highWaterMark,
		},
		{
			CID:           pub.ManifestCID,
			ByteHash:      manifest.SHA256,
			Role:          "manifest",
			ByteCount:     manifest.ByteLength,
			HighWaterMark: highWaterMark,
		},
		{
			CID:           pnmCID,
			ByteHash:      sha256Hex(pnmBytes),
			Role:          "pnm",
			ByteCount:     int64(len(pnmBytes)),
			HighWaterMark: highWaterMark,
		},
	}
	for _, entry := range entries {
		if entry.CID == "" {
			continue
		}
		entry.SchemaName = pub.SchemaName
		entry.ProviderPeerID = s.providerPeerID
		entry.ProviderPublicKey = providerPublicKey
		entry.ProviderID = pub.ProviderID
		entry.SourceName = pub.SourceName
		entry.BatchID = pub.BatchID
		entry.QueryProfile = pub.QueryProfile
		entry.SnapshotID = snapshotID
		entry.Head = pub.FeedHead
		entry.VerificationState = "verified"
		entry.VerifiedAt = verifiedAt
		entry.UpdatedAt = verifiedAt
		if err := s.store.UpsertPinLedgerEntry(entry); err != nil {
			return fmt.Errorf("record publication pin ledger %s %s: %w", entry.Role, entry.CID, err)
		}
	}
	return nil
}

func datasetUpdateID(req DatasetPublicationRequest, publishedAt time.Time, part int) string {
	base := strings.TrimSpace(req.BatchID)
	if base == "" {
		base = publishedAt.UTC().Format("20060102T150405.000000000Z")
	}
	if part > 0 {
		return fmt.Sprintf("%s:part-%06d", base, part)
	}
	return base
}

func datasetPublicationSchemaHash(schema string) string {
	registry, err := sds.NewSchemaRegistry()
	if err != nil {
		return ""
	}
	content, ok := registry.Get(schema)
	if !ok || len(content) == 0 {
		return ""
	}
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func normalizeDatasetPublicationSchema(schema string) string {
	schema = strings.TrimSpace(schema)
	if schema == "" || strings.HasSuffix(schema, ".fbs") {
		return schema
	}
	return schema + ".fbs"
}

func safeDatasetPathComponent(value string) string {
	value = strings.TrimSpace(value)
	value = strings.TrimSuffix(value, ".fbs")
	replacer := strings.NewReplacer("/", "-", "\\", "-", ":", "-", " ", "-")
	value = replacer.Replace(value)
	if value == "" {
		return "dataset"
	}
	return value
}
