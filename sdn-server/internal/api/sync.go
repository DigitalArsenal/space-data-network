package api

// $DSS sync lane (fbcs program): one Data Sync Status record per stored lane
// (schema, provider_id, source_name), computed live from the store's source
// summaries, the dataset publication ledger, the pin ledger, the channel
// subscription registry and the lane's own action state, served as
// size-prefixed $DSS frames. Actions map onto the node's existing primitives
// (channel subscribe, trusted-peer catch-up, Kubo pin, catalog hydrate).
//
//	GET  /api/v1/sync[?schema=&provider_id=&source=&origin=]   anonymous read
//	GET  /api/v1/sync/{schema}/{provider}/{source}             anonymous read
//	POST /api/v1/sync   body = one $DSS with REQUESTED_ACTION   admin
//
// Path segments are url-escaped; "-" stands for an empty provider or source.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/DSS"
	flatbuffers "github.com/google/flatbuffers/go"

	"github.com/spacedatanetwork/sdn-server/internal/channels"
	"github.com/spacedatanetwork/sdn-server/internal/pinpolicy"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
	"github.com/spacedatanetwork/sdn-server/internal/syncwire"
)

func init() {
	RegisterAdminMount("sync", mountSync)
}

const (
	// SyncPath is the sync lane.
	SyncPath = "/api/v1/sync"
	// SyncSchemaName is the store form of the $DSS standard.
	SyncSchemaName = "DSS.fbs"
	// SubscriptionRegistryFileName is the durable subscription list, kept in
	// the storage directory next to the archive plane.
	SubscriptionRegistryFileName = "channel-subscriptions.json"

	// syncActionTimeout bounds one lane action.
	syncActionTimeout = 30 * time.Minute
	// syncRequestFrameBytes bounds a POST /api/v1/sync body.
	syncRequestFrameBytes int64 = 1 << 20
)

// $DSS STATUS values (dssSyncState).
const (
	DSSStateIdle    int8 = 0
	DSSStateSyncing int8 = 1
	DSSStateSynced  int8 = 2
	DSSStateCapped  int8 = 3
	DSSStateError   int8 = 4
)

// $DSS PIN_POLICY values (dssPinPolicy) the node reports: Pin when the
// lane's PUBLICATION pin rule is on and holds the lane's CIDs, else None.
const (
	DSSPinNone int8 = 0
	DSSPinPin  int8 = 2
)

// $DSS REQUESTED_ACTION values (dssAction).
const (
	DSSActionNone        int8 = 0
	DSSActionSync        int8 = 1
	DSSActionSubscribe   int8 = 2
	DSSActionUnsubscribe int8 = 3
	DSSActionPin         int8 = 4
	DSSActionUnpin       int8 = 5
	DSSActionHydrate     int8 = 6
	// DSSActionSetRetention sets RETENTION and leaves the subscription
	// alone: one lane's rule, or, when the frame names no provider and no
	// source, the default of every lane of SCHEMA_NAME.
	DSSActionSetRetention int8 = 7
)

// $DSS RETENTION values (dssRetention): the lane's rule for what the node's
// store keeps. ReplaceCurrent supersedes the lane's previous batch with each
// publication; KeepAll keeps every batch's records and drops older pulls'
// files; ArchiveAll keeps every publication whole (records, files, ledger).
// Retention never pins: Kubo pins follow the node pin policy. A lane without
// a rule of its own follows its standard's default
// (channels.SubscriptionRegistry).
const (
	DSSRetentionReplaceCurrent int8 = 0
	DSSRetentionArchiveAll     int8 = 1
	DSSRetentionKeepAll        int8 = 2
)

// RETENTION's place in $DSS: vtable offset 110, field 53. A request that
// leaves the field out names no rule: Subscribe keeps the lane's rule and
// SetRetention clears it (the lane, or the standard, follows the default
// again). A request that names ReplaceCurrent must write the field even
// though it is the FlatBuffers default (SyncLane.ForceRetention).
const (
	dssRetentionSlot  = 110
	dssRetentionField = 53
)

// retentionWordToOrdinal maps a registry word onto the $DSS enum ordinal.
func retentionWordToOrdinal(word string) int8 {
	switch normalized, _ := channels.NormalizeRetention(word); normalized {
	case channels.RetentionArchiveAll:
		return DSSRetentionArchiveAll
	case channels.RetentionKeepAll:
		return DSSRetentionKeepAll
	}
	return DSSRetentionReplaceCurrent
}

// retentionOrdinalToWord maps a $DSS enum ordinal onto the registry word.
func retentionOrdinalToWord(ordinal int8) (string, bool) {
	switch ordinal {
	case DSSRetentionReplaceCurrent:
		return channels.RetentionReplaceCurrent, true
	case DSSRetentionArchiveAll:
		return channels.RetentionArchiveAll, true
	case DSSRetentionKeepAll:
		return channels.RetentionKeepAll, true
	}
	return "", false
}

// laneKey names one sync lane. schema is the store form ("OMM.fbs").
type laneKey struct {
	schema     string
	providerID string
	sourceName string
}

func newLaneKey(schema, providerID, sourceName string) laneKey {
	return laneKey{
		schema:     storeSchemaName(schema),
		providerID: strings.TrimSpace(providerID),
		sourceName: strings.TrimSpace(sourceName),
	}
}

// code returns the standard code ("OMM").
func (k laneKey) code() string {
	return strings.ToUpper(strings.TrimSuffix(k.schema, ".fbs"))
}

func (k laneKey) String() string {
	return k.schema + "/" + k.providerID + "/" + k.sourceName
}

// storeSchemaName normalizes "omm", "OMM" or "OMM.fbs" to "OMM.fbs".
func storeSchemaName(schema string) string {
	schema = strings.TrimSpace(schema)
	if schema == "" {
		return ""
	}
	return strings.ToUpper(strings.TrimSuffix(schema, ".fbs")) + ".fbs"
}

// SyncFilter narrows a lane listing.
type SyncFilter struct {
	Schema     string
	ProviderID string
	SourceName string
	OriginID   string
	// Exact selects the single lane named by Schema/ProviderID/SourceName
	// (empty provider or source match empty, not "any").
	Exact bool
}

// SyncLane is one resolved lane and its encoded $DSS frame.
type SyncLane struct {
	Key laneKey

	Status            int8
	Error             string
	SyncedRows        uint64
	TotalRows         uint64
	LocalRows         uint64
	PinnedRows        uint64
	MissingRows       uint64
	DeltaRows         uint64
	CachedBytes       uint64
	PinnedBytes       uint64
	ProviderPeerID    string
	ProviderPublicKey string
	SnapshotID        string
	Head              string
	HighWaterMark     string
	QueryProfile      string
	SyncProtocol      string
	LastSyncedAt      string
	LastSyncStartedAt uint64

	DatasetID   string
	ConnectorID string
	OriginID    string
	ChannelID   string
	Topic       string
	Subscribed  bool
	PinPolicy   int8
	Retention   int8
	// ForceRetention writes RETENTION even when it is ReplaceCurrent, the
	// FlatBuffers default: a request that names a rule must carry it.
	ForceRetention bool
	Visibility     string
	Encryption     string
	GrantState     string

	FeedHead           string
	LastPublicationCID string
	LastPNMCID         string

	RequestedAction int8

	// What this node has received from the lane's followed producers
	// (LaneFollow) and served to its followers (LaneServed).
	DownloadedBytes uint64
	DownloadSpeed   uint64
	TransferMs      uint64
	VerifyMs        uint64
	StoreMs         uint64
	SubscriberCount uint32
	ServedBytes     uint64
	ServeSpeed      uint64

	// Frame is the size-prefixed $DSS buffer.
	Frame []byte
}

// laneAction is the per-lane action state the $DSS STATUS reflects.
type laneAction struct {
	running    bool
	action     string
	lastError  string
	startedAt  time.Time
	finishedAt time.Time
	syncedRows int64
}

// SyncHandler serves the sync lane.
type SyncHandler struct {
	deps       *AdminMountDeps
	connectors *ConnectorsHandler

	mu      sync.Mutex
	actions map[laneKey]*laneAction

	subsPath string
}

var (
	syncHandlersMu sync.Mutex
	syncHandlers   = map[*AdminMountDeps]*SyncHandler{}
)

// syncHandlerFor returns the one SyncHandler for a deps value, creating it on
// first use. The archive lane shares it so an import shows on the lane's
// $DSS; mount order between lanes is therefore irrelevant.
func syncHandlerFor(deps *AdminMountDeps) *SyncHandler {
	if deps == nil {
		deps = &AdminMountDeps{}
	}
	syncHandlersMu.Lock()
	defer syncHandlersMu.Unlock()
	if h, ok := syncHandlers[deps]; ok {
		return h
	}
	h := NewSyncHandler(deps)
	syncHandlers[deps] = h
	return h
}

// NewSyncHandler builds a handler over the mount deps and loads the durable
// subscription list into the channel registry.
func NewSyncHandler(deps *AdminMountDeps) *SyncHandler {
	if deps == nil {
		deps = &AdminMountDeps{}
	}
	h := &SyncHandler{
		deps:       deps,
		connectors: NewConnectorsHandler(deps),
		actions:    map[laneKey]*laneAction{},
	}
	if deps.Store != nil {
		if dir := deps.Store.ArchiveOutputDir(); dir != "" {
			h.subsPath = filepath.Join(filepath.Dir(dir), SubscriptionRegistryFileName)
		}
	}
	if deps.Channels != nil && deps.Channels.subscriptions != nil {
		if deps.Config != nil {
			deps.Channels.subscriptions.SetDefaultRetention(deps.Config.Subscriptions.EffectiveDefaultRetention())
		}
		if h.subsPath != "" {
			if err := deps.Channels.subscriptions.AttachFile(h.subsPath, log.Warnf); err != nil {
				log.Warnf("Sync lane: subscription list %s not loaded: %v", h.subsPath, err)
			}
		}
	}
	return h
}

func mountSync(mux *http.ServeMux, deps *AdminMountDeps) {
	h := syncHandlerFor(deps)
	h.RegisterRoutes(mux)
	log.Infof("Sync lane ($DSS) mounted at %s", SyncPath)
}

// RegisterRoutes mounts the sync routes.
func (h *SyncHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc(SyncPath, h.handleCollection)
	mux.HandleFunc(SyncPath+"/", h.handleLane)
	mux.HandleFunc(SyncPlanPath, h.deps.adminGate(h.handlePlan))
	mux.HandleFunc(SyncSubscriptionsPath, h.deps.adminGate(h.handleSubscriptions))
	mux.HandleFunc(SyncLedgerPath, h.deps.adminGate(h.handleLedger))
}

// SubscriptionFilePath is where the durable subscription list lives.
func (h *SyncHandler) SubscriptionFilePath() string {
	return h.subsPath
}

// BuildSyncFrames computes the $DSS set for a filter from the mount deps
// alone (no action state: every lane reads IDLE/SYNCED).
func BuildSyncFrames(deps *AdminMountDeps, filter SyncFilter) ([]SyncLane, error) {
	return NewSyncHandler(deps).build(filter)
}

// build computes the lanes matching filter.
func (h *SyncHandler) build(filter SyncFilter) ([]SyncLane, error) {
	deps := h.deps
	if deps == nil || deps.Store == nil {
		return nil, errors.New("sync lane needs a store")
	}
	filter.Schema = storeSchemaName(filter.Schema)
	filter.ProviderID = strings.TrimSpace(filter.ProviderID)
	filter.SourceName = strings.TrimSpace(filter.SourceName)
	filter.OriginID = strings.TrimSpace(filter.OriginID)

	summary, err := deps.Store.DataSummary()
	if err != nil {
		return nil, fmt.Errorf("read source summaries: %w", err)
	}
	var follows []LaneFollow
	var served []LaneServed
	if deps.LaneFollows != nil {
		follows = deps.LaneFollows()
	}
	if deps.LaneServed != nil {
		served = deps.LaneServed()
	}

	type laneAgg struct {
		localRows  int64
		localBytes int64
		producer   string
		producerPK string
		catalog    *channels.DatasetCatalogEntry
	}
	lanes := map[laneKey]*laneAgg{}
	// Source provenance binds provider aliases to peers. An ambiguous alias
	// cannot identify the publisher of a newly discovered dataset.
	producerByProvider := map[string]*laneAgg{}
	ambiguousProvider := map[string]bool{}
	order := make([]laneKey, 0)
	for _, src := range summary.Sources {
		if src.Count <= 0 {
			continue
		}
		key := newLaneKey(src.SchemaName, src.ProviderID, src.SourceName)
		if producer := strings.TrimSpace(src.ProducerPeerID); producer != "" && key.providerID != "" {
			if previous := producerByProvider[key.providerID]; previous != nil && previous.producer != producer {
				ambiguousProvider[key.providerID] = true
			} else {
				producerByProvider[key.providerID] = &laneAgg{producer: producer, producerPK: strings.TrimSpace(src.ProducerPublicKey)}
			}
		}
		if key.schema == "" || !laneMatches(key, filter) {
			continue
		}
		agg := lanes[key]
		if agg == nil {
			agg = &laneAgg{}
			lanes[key] = agg
			order = append(order, key)
		}
		agg.localRows += src.Count
		agg.localBytes += src.TotalBytes
		if agg.producer == "" && strings.TrimSpace(src.ProducerPeerID) != "" {
			agg.producer = strings.TrimSpace(src.ProducerPeerID)
			agg.producerPK = strings.TrimSpace(src.ProducerPublicKey)
		}
	}
	// Remote catalogs describe available records, never local replicas.
	// The current DSS identity has no publisher segment. Suppress conflicting
	// remote claims rather than silently assigning one source to another peer.
	if entries, err := channels.ReadDatasetCatalog(deps.Store, time.Now()); err == nil {
		remote := map[laneKey]*channels.DatasetCatalogEntry{}
		conflicts := map[laneKey]bool{}
		for i := range entries {
			entry := &entries[i]
			key := newLaneKey(entry.SchemaName, entry.ProviderID, entry.SourceName)
			if !laneMatches(key, filter) {
				continue
			}
			if previous := remote[key]; previous != nil && previous.PeerID != entry.PeerID {
				conflicts[key] = true
			}
			remote[key] = entry
		}
		for key, entry := range remote {
			if conflicts[key] {
				continue
			}
			agg := lanes[key]
			if agg != nil && (agg.producer == "" || agg.producer != entry.PeerID) {
				continue
			}
			if agg == nil {
				agg = &laneAgg{producer: entry.PeerID, producerPK: entry.PublicKey}
				lanes[key] = agg
				order = append(order, key)
			}
			agg.catalog = entry
		}
	} else {
		log.Debugf("sync lane: remote catalogs unavailable: %v", err)
	}
	if filter.Exact {
		// The named lane answers even before it holds records (an import in
		// flight, a lane just subscribed).
		key := newLaneKey(filter.Schema, filter.ProviderID, filter.SourceName)
		if key.schema != "" {
			if _, ok := lanes[key]; !ok {
				lanes[key] = &laneAgg{}
				order = append(order, key)
			}
		}
	}

	// Connector origin per (provider, source).
	connectorByLane := map[connectorLaneKey]*Connector{}
	if connectors, err := h.connectors.snapshot(false); err == nil {
		for i := range connectors {
			c := &connectors[i]
			connectorByLane[connectorLaneKey{providerID: c.ProviderID, sourceName: c.SourceName}] = c
		}
	} else {
		log.Debugf("sync lane: connectors unavailable: %v", err)
	}

	// Newest publication per lane, one ledger read for every schema.
	newestPub := map[laneKey]*storage.DatasetShardPublication{}
	if pubs, err := deps.Store.ListDatasetShardPublicationsForProfile(storage.DatasetPublicationQueryProfile, filter.Schema); err == nil {
		for i := range pubs {
			pub := &pubs[i]
			key := newLaneKey(pub.SchemaName, pub.ProviderID, pub.SourceName)
			if !laneMatches(key, filter) {
				continue
			}
			// A published lane must be discoverable before its first download.
			// Its record count describes the publication, never local storage.
			if lanes[key] == nil && pub.RecordCount > 0 && pub.ManifestCID != "" && pub.PNMCID != "" {
				lanes[key] = &laneAgg{}
				order = append(order, key)
			}
			cur := newestPub[key]
			if cur == nil || pub.FeedSequence > cur.FeedSequence ||
				(pub.FeedSequence == cur.FeedSequence && pub.PublishedAt.After(cur.PublishedAt)) {
				newestPub[key] = pub
			}
		}
	} else {
		log.Debugf("sync lane: publications unavailable: %v", err)
	}

	// Pin ledger, one read, classified per lane.
	pinsByLane := map[laneKey][]storage.PinLedgerEntry{}
	if entries, err := deps.Store.ListPinLedgerEntries(storage.PinLedgerQuery{SchemaName: filter.Schema}); err == nil {
		for _, entry := range entries {
			key := newLaneKey(entry.SchemaName, entry.ProviderID, entry.SourceName)
			pinsByLane[key] = append(pinsByLane[key], entry)
		}
	} else {
		log.Debugf("sync lane: pin ledger unavailable: %v", err)
	}

	// A lane follows its standard's default until someone chooses a rule.
	var subscriptions *channels.SubscriptionRegistry
	if deps.Channels != nil {
		subscriptions = deps.Channels.subscriptions
	}

	pinnedFeeds := deps.Pins.PinnedByFeed(pinpolicy.Publication)

	out := make([]SyncLane, 0, len(order))
	for _, key := range order {
		agg := lanes[key]
		lane := SyncLane{
			Key:          key,
			LocalRows:    uint64(nonNegative64(agg.localRows)),
			CachedBytes:  uint64(nonNegative64(agg.localBytes)),
			QueryProfile: storage.DatasetPublicationQueryProfile,
			SyncProtocol: syncwire.ProtocolPrefix,
			Visibility:   "public",
			Encryption:   "none",
			GrantState:   "not-required",
			Retention:    retentionWordToOrdinal(subscriptions.DefaultRetentionFor(key.code())),
		}
		lane.ProviderPeerID, lane.ProviderPublicKey = agg.producer, agg.producerPK
		if lane.ProviderPeerID == "" && !ambiguousProvider[key.providerID] {
			if producer := producerByProvider[key.providerID]; producer != nil {
				lane.ProviderPeerID, lane.ProviderPublicKey = producer.producer, producer.producerPK
			}
		}

		connectorKey := connectorLaneKey{providerID: key.providerID, sourceName: key.sourceName}
		if c := connectorByLane[connectorKey]; c != nil {
			lane.ConnectorID, lane.OriginID, lane.DatasetID = c.ConnectorID, c.OriginID, c.DatasetID
		} else if id := connectorKey.id(); id != "" {
			lane.ConnectorID = id
		}
		if filter.OriginID != "" && lane.OriginID != filter.OriginID {
			continue
		}

		// Channel identity and subscription state.
		if sourceID := datasetPublicationSourceID(key.providerID, key.sourceName); sourceID != "" {
			if channelID, err := channels.FormatChannelID(channels.ChannelIDInput{SourceID: sourceID, StandardCode: key.code()}); err == nil {
				lane.ChannelID = channelID
				if parsed, err := channels.ParseChannelID(channelID); err == nil && deps.Channels != nil {
					state := deps.Channels.subscriptions.Get(parsed)
					lane.Subscribed = state.Subscribed
					lane.Retention = retentionWordToOrdinal(state.Retention)
					if state.Visibility != "" {
						lane.Visibility = state.Visibility
					}
					if state.EncryptionState != "" {
						lane.Encryption = state.EncryptionState
					}
					if state.GrantState != "" {
						lane.GrantState = state.GrantState
					}
				}
			}
		}
		lane.Topic = channels.DiscoveryTopic(key.code())

		// Pin policy: the lane's PUBLICATION rule and what it holds.
		pins := pinsByLane[key]
		lane.PinPolicy = DSSPinNone
		if feed := pinpolicy.PublicationFeed(key.schema, key.providerID, key.sourceName); deps.Pins.Allowed(pinpolicy.Publication, feed) && pinnedFeeds[feed] > 0 {
			lane.PinPolicy = DSSPinPin
		}

		// Newest publication.
		pub := newestPub[key]
		if pub != nil {
			lane.FeedHead, lane.LastPublicationCID, lane.LastPNMCID = pub.FeedHead, pub.ManifestCID, pub.PNMCID
			// The latest publication can be the final window of a larger feed.
			// Include the preceding offset instead of counting only that shard.
			lane.TotalRows = uint64(nonNegative(pub.Offset)) + uint64(nonNegative(pub.RecordCount))
		}
		if entry := agg.catalog; entry != nil && (pub == nil || entry.PublishedAt.After(pub.PublishedAt)) {
			lane.LastPublicationCID, lane.LastPNMCID = entry.ManifestCID, entry.PNMCID
			lane.TotalRows = entry.Rows
		}
		if lane.TotalRows > lane.LocalRows {
			lane.DeltaRows = lane.TotalRows - lane.LocalRows
			lane.MissingRows = lane.DeltaRows
		}

		// The source summary already supplies local rows and bytes. Reading
		// raw counts and heads again per publication can scan the full archive
		// many times and block discovery during recovery. Only pin/publication
		// evidence is needed here; detailed replica routes still read records.
		if pub != nil || len(pins) > 0 {
			if stats, err := deps.Store.LocalReplicaLedgerStats(storage.LocalReplicaStatsQuery{
				SchemaName: key.schema, ProviderID: key.providerID, SourceName: key.sourceName,
			}); err == nil {
				for i := range stats {
					stat := &stats[i]
					if strings.TrimSpace(stat.ProviderID) != key.providerID || strings.TrimSpace(stat.SourceName) != key.sourceName {
						continue
					}
					lane.PinnedRows = uint64(nonNegative64(stat.PinnedRows))
					lane.PinnedBytes = uint64(nonNegative64(stat.PinnedBytes))
					lane.SnapshotID, lane.Head, lane.HighWaterMark = stat.SnapshotID, stat.Head, stat.HighWaterMark
					if !stat.LastSyncedAt.IsZero() {
						lane.LastSyncedAt = stat.LastSyncedAt.UTC().Format(time.RFC3339)
					}
					break
				}
			} else {
				log.Debugf("sync lane: replica stats for %s unavailable: %v", key, err)
			}
		}

		// Action state.
		h.mu.Lock()
		if act := h.actions[key]; act != nil {
			lane.Error = act.lastError
			lane.SyncedRows = uint64(nonNegative64(act.syncedRows))
			if !act.startedAt.IsZero() {
				lane.LastSyncStartedAt = uint64(act.startedAt.UnixMilli())
			}
			switch {
			case act.running:
				lane.Status = DSSStateSyncing
			case act.lastError != "":
				lane.Status = DSSStateError
			}
		}
		h.mu.Unlock()
		if lane.Status == DSSStateIdle {
			if lane.LocalRows >= lane.TotalRows && (agg.catalog == nil || lane.LocalRows > 0) {
				lane.Status = DSSStateSynced
			}
		}
		laneFollowStatus(&lane, follows, served)

		lane.Frame = encodeDSS(&lane)
		out = append(out, lane)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Key.schema != out[j].Key.schema {
			return out[i].Key.schema < out[j].Key.schema
		}
		if out[i].Key.providerID != out[j].Key.providerID {
			return out[i].Key.providerID < out[j].Key.providerID
		}
		return out[i].Key.sourceName < out[j].Key.sourceName
	})
	return out, nil
}

func laneMatches(key laneKey, filter SyncFilter) bool {
	if filter.Exact {
		return key.schema == filter.Schema && key.providerID == filter.ProviderID && key.sourceName == filter.SourceName
	}
	if filter.Schema != "" && key.schema != filter.Schema {
		return false
	}
	if filter.ProviderID != "" && key.providerID != filter.ProviderID {
		return false
	}
	if filter.SourceName != "" && key.sourceName != filter.SourceName {
		return false
	}
	return true
}

// encodeDSS serializes one size-prefixed $DSS frame.
func encodeDSS(l *SyncLane) []byte {
	b := flatbuffers.NewBuilder(1024)
	str := func(s string) flatbuffers.UOffsetT {
		if s == "" {
			return 0
		}
		return b.CreateString(s)
	}
	providerPeerID := str(l.ProviderPeerID)
	providerPublicKey := str(l.ProviderPublicKey)
	snapshotID := str(l.SnapshotID)
	head := str(l.Head)
	highWaterMark := str(l.HighWaterMark)
	queryProfile := str(l.QueryProfile)
	syncProtocol := str(l.SyncProtocol)
	lastSyncedAt := str(l.LastSyncedAt)
	errorText := str(l.Error)
	schemaName := str(l.Key.schema)
	providerID := str(l.Key.providerID)
	sourceName := str(l.Key.sourceName)
	datasetID := str(l.DatasetID)
	connectorID := str(l.ConnectorID)
	channelID := str(l.ChannelID)
	topic := str(l.Topic)
	visibility := str(l.Visibility)
	encryption := str(l.Encryption)
	grantState := str(l.GrantState)
	feedHead := str(l.FeedHead)
	lastPublicationCID := str(l.LastPublicationCID)
	lastPNMCID := str(l.LastPNMCID)
	originID := str(l.OriginID)

	DSS.DSSStart(b)
	DSS.DSSAddSTATUS(b, enumOf(DSS.EnumValuesdssSyncState, l.Status))
	DSS.DSSAddSYNCED_ROWS(b, l.SyncedRows)
	DSS.DSSAddTOTAL_ROWS(b, l.TotalRows)
	DSS.DSSAddLOCAL_ROWS(b, l.LocalRows)
	DSS.DSSAddPINNED_ROWS(b, l.PinnedRows)
	DSS.DSSAddMISSING_ROWS(b, l.MissingRows)
	DSS.DSSAddCACHED_BYTES(b, l.CachedBytes)
	DSS.DSSAddPINNED_BYTES(b, l.PinnedBytes)
	if providerPeerID != 0 {
		DSS.DSSAddPROVIDER_PEER_ID(b, providerPeerID)
	}
	if providerPublicKey != 0 {
		DSS.DSSAddPROVIDER_PUBLIC_KEY(b, providerPublicKey)
	}
	if snapshotID != 0 {
		DSS.DSSAddSNAPSHOT_ID(b, snapshotID)
	}
	if head != 0 {
		DSS.DSSAddHEAD(b, head)
	}
	if highWaterMark != 0 {
		DSS.DSSAddHIGH_WATER_MARK(b, highWaterMark)
	}
	if queryProfile != 0 {
		DSS.DSSAddQUERY_PROFILE(b, queryProfile)
	}
	if syncProtocol != 0 {
		DSS.DSSAddSYNC_PROTOCOL(b, syncProtocol)
	}
	if lastSyncedAt != 0 {
		DSS.DSSAddLAST_SYNCED_AT(b, lastSyncedAt)
	}
	if errorText != 0 {
		DSS.DSSAddERROR(b, errorText)
	}
	if schemaName != 0 {
		DSS.DSSAddSCHEMA_NAME(b, schemaName)
	}
	if providerID != 0 {
		DSS.DSSAddPROVIDER_ID(b, providerID)
	}
	if sourceName != 0 {
		DSS.DSSAddSOURCE_NAME(b, sourceName)
	}
	if datasetID != 0 {
		DSS.DSSAddDATASET_ID(b, datasetID)
	}
	if connectorID != 0 {
		DSS.DSSAddCONNECTOR_ID(b, connectorID)
	}
	if channelID != 0 {
		DSS.DSSAddCHANNEL_ID(b, channelID)
	}
	if topic != 0 {
		DSS.DSSAddTOPIC(b, topic)
	}
	DSS.DSSAddSUBSCRIBED(b, l.Subscribed)
	DSS.DSSAddPIN_POLICY(b, enumOf(DSS.EnumValuesdssPinPolicy, l.PinPolicy))
	if l.ForceRetention {
		b.PrependInt8(l.Retention)
		b.Slot(dssRetentionField)
	} else {
		DSS.DSSAddRETENTION(b, enumOf(DSS.EnumValuesdssRetention, l.Retention))
	}
	if visibility != 0 {
		DSS.DSSAddVISIBILITY(b, visibility)
	}
	if encryption != 0 {
		DSS.DSSAddENCRYPTION_STATE(b, encryption)
	}
	if grantState != 0 {
		DSS.DSSAddGRANT_STATE(b, grantState)
	}
	if feedHead != 0 {
		DSS.DSSAddFEED_HEAD(b, feedHead)
	}
	if lastPublicationCID != 0 {
		DSS.DSSAddLAST_PUBLICATION_CID(b, lastPublicationCID)
	}
	if lastPNMCID != 0 {
		DSS.DSSAddLAST_PNM_CID(b, lastPNMCID)
	}
	DSS.DSSAddDELTA_ROWS(b, l.DeltaRows)
	DSS.DSSAddLAST_SYNC_STARTED_AT(b, l.LastSyncStartedAt)
	DSS.DSSAddREQUESTED_ACTION(b, enumOf(DSS.EnumValuesdssAction, l.RequestedAction))
	if originID != 0 {
		DSS.DSSAddORIGIN_ID(b, originID)
	}
	DSS.DSSAddDOWNLOADED_BYTES(b, l.DownloadedBytes)
	DSS.DSSAddDOWNLOAD_SPEED_BYTES_PER_SECOND(b, l.DownloadSpeed)
	DSS.DSSAddNETWORK_TRANSFER_MS(b, l.TransferMs)
	DSS.DSSAddVERIFICATION_MS(b, l.VerifyMs)
	DSS.DSSAddFLATSQL_MATERIALIZATION_MS(b, l.StoreMs)
	DSS.DSSAddSUBSCRIBER_COUNT(b, l.SubscriberCount)
	DSS.DSSAddSERVED_BYTES(b, l.ServedBytes)
	DSS.DSSAddSERVE_SPEED_BYTES_PER_SECOND(b, l.ServeSpeed)
	root := DSS.DSSEnd(b)
	DSS.FinishSizePrefixedDSSBuffer(b, root)
	return b.FinishedBytes()
}

// DecodeDSS reads a size-prefixed $DSS frame.
func DecodeDSS(frame []byte) (*DSS.DSS, error) {
	if len(frame) < frameIdentifierOffset+frameIdentifierLength || !DSS.SizePrefixedDSSBufferHasIdentifier(frame) {
		return nil, fmt.Errorf("frame is not a $DSS buffer (identifier %q)", FrameIdentifier(frame))
	}
	return DSS.GetSizePrefixedRootAsDSS(frame, 0), nil
}

// EncodeDSSAction builds the request frame a client posts to /api/v1/sync.
func EncodeDSSAction(schema, providerID, sourceName string, action int8) []byte {
	lane := SyncLane{Key: newLaneKey(schema, providerID, sourceName), RequestedAction: action}
	return encodeDSS(&lane)
}

// EncodeDSSSubscribe builds a Subscribe request that sets the lane's rule.
func EncodeDSSSubscribe(schema, providerID, sourceName string, retention int8) []byte {
	lane := SyncLane{Key: newLaneKey(schema, providerID, sourceName), RequestedAction: DSSActionSubscribe, Retention: retention, ForceRetention: true}
	return encodeDSS(&lane)
}

// EncodeDSSFollow builds a Subscribe request that follows the lane from a
// producer peer.
func EncodeDSSFollow(schema, providerID, sourceName, producerPeerID string) []byte {
	lane := SyncLane{Key: newLaneKey(schema, providerID, sourceName), RequestedAction: DSSActionSubscribe, ProviderPeerID: producerPeerID}
	return encodeDSS(&lane)
}

// EncodeDSSUnfollow builds an Unsubscribe request: the lane from one
// producer, or from every producer when producerPeerID is empty.
func EncodeDSSUnfollow(schema, providerID, sourceName, producerPeerID string) []byte {
	lane := SyncLane{Key: newLaneKey(schema, providerID, sourceName), RequestedAction: DSSActionUnsubscribe, ProviderPeerID: producerPeerID}
	return encodeDSS(&lane)
}

// EncodeDSSSetRetention builds a SetRetention request: one lane's rule, or,
// with providerID and sourceName empty, the default of the standard. A nil
// retention clears the choice, so the default applies again.
func EncodeDSSSetRetention(schema, providerID, sourceName string, retention *int8) []byte {
	lane := SyncLane{Key: newLaneKey(schema, providerID, sourceName), RequestedAction: DSSActionSetRetention}
	if retention != nil {
		lane.Retention, lane.ForceRetention = *retention, true
	}
	return encodeDSS(&lane)
}

// --- routes -----------------------------------------------------------------

func (h *SyncHandler) handleCollection(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		q := r.URL.Query()
		h.writeLanes(w, SyncFilter{
			Schema:     q.Get("schema"),
			ProviderID: q.Get("provider_id"),
			SourceName: q.Get("source"),
			OriginID:   q.Get("origin"),
		}, http.StatusOK)
	case http.MethodPost:
		h.deps.adminGate(h.handleAction)(w, r)
	default:
		WriteErrorFrame(w, http.StatusMethodNotAllowed, "method_not_allowed", "Use GET to read sync state or POST to request an action.", 0)
	}
}

func (h *SyncHandler) handleLane(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		WriteErrorFrame(w, http.StatusMethodNotAllowed, "method_not_allowed", "Use GET to read one lane's sync state.", 0)
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, SyncPath+"/"), "/")
	if rest == "defaults" {
		h.writeRetentionDefaults(w)
		return
	}
	parts := strings.Split(rest, "/")
	if len(parts) != 3 {
		WriteErrorFrame(w, http.StatusNotFound, "not_found", "A lane is addressed as /api/v1/sync/{schema}/{provider}/{source}.", 0)
		return
	}
	segment := func(raw string) string {
		value, err := url.PathUnescape(raw)
		if err != nil {
			value = raw
		}
		if value == "-" {
			return ""
		}
		return value
	}
	filter := SyncFilter{Schema: segment(parts[0]), ProviderID: segment(parts[1]), SourceName: segment(parts[2]), Exact: true}
	if storeSchemaName(filter.Schema) == "" {
		WriteErrorFrame(w, http.StatusNotFound, "not_found", "That lane is not held on this node.", 0)
		return
	}
	h.writeLanes(w, filter, http.StatusOK)
}

func (h *SyncHandler) writeLanes(w http.ResponseWriter, filter SyncFilter, status int) {
	lanes, err := h.build(filter)
	if err != nil {
		log.Warnf("sync lanes unavailable: %v", err)
		WriteErrorFrame(w, http.StatusServiceUnavailable, "unavailable", "Sync state is not available right now.", 5*time.Second)
		return
	}
	frames := make([][]byte, 0, len(lanes))
	for i := range lanes {
		frames = append(frames, lanes[i].Frame)
	}
	WriteFrameStream(w, status, frames, map[string]string{StreamSchemaHeader: SyncSchemaName})
}

// handleAction runs one $DSS REQUESTED_ACTION and answers with the lane's
// recomputed $DSS.
func (h *SyncHandler) handleAction(w http.ResponseWriter, r *http.Request) {
	frames, err := ReadFrames(r.Body, syncRequestFrameBytes)
	if err != nil || len(frames) != 1 || FrameIdentifier(frames[0]) != DSS.DSSIdentifier {
		WriteErrorFrame(w, http.StatusBadRequest, "bad_request", "The request body must be exactly one $DSS frame.", 0)
		return
	}
	req, err := DecodeDSS(frames[0])
	if err != nil {
		WriteErrorFrame(w, http.StatusBadRequest, "bad_request", "The request body must be exactly one $DSS frame.", 0)
		return
	}
	key := newLaneKey(string(req.SCHEMA_NAME()), string(req.PROVIDER_ID()), string(req.SOURCE_NAME()))
	if key.schema == "" {
		WriteErrorFrame(w, http.StatusBadRequest, "bad_request", "The $DSS frame must name a schema.", 0)
		return
	}
	action := int8(req.REQUESTED_ACTION())
	if action == DSSActionNone {
		WriteErrorFrame(w, http.StatusBadRequest, "bad_request", "The $DSS frame must carry a REQUESTED_ACTION.", 0)
		return
	}
	retentionWord, ok := retentionOrdinalToWord(int8(req.RETENTION()))
	if !ok {
		WriteErrorFrame(w, http.StatusBadRequest, "bad_request", "That retention rule is not one this node understands.", 0)
		return
	}
	table := req.Table()
	if table.Offset(dssRetentionSlot) == 0 {
		retentionWord = "" // the frame names no rule
	}
	if action == DSSActionSetRetention {
		h.setRetention(w, key, retentionWord)
		return
	}
	if running, name := h.runningAction(key); running {
		WriteErrorFrame(w, http.StatusConflict, "busy", "A "+name+" is already running on that source.", 5*time.Second)
		return
	}
	switch action {
	case DSSActionSubscribe, DSSActionUnsubscribe:
		producer := strings.TrimSpace(string(req.PROVIDER_PEER_ID()))
		switch {
		case action == DSSActionSubscribe && producer != "":
			// A subscription that names the producer follows the lane from
			// it: a live stream of the records it stores, once its first
			// read (the producer's current batch, or the lane, by the
			// lane's rule or ?start=) fits this node, or ?force=1.
			if h.deps.SubscribeLane == nil {
				WriteErrorFrame(w, http.StatusBadRequest, "bad_request", "This node cannot follow a lane.", 0)
				return
			}
			// The rule the frame names decides where the first read starts;
			// it is set on the lane (below) only once the subscription is
			// made, so a refused one leaves the lane as it was.
			q := r.URL.Query()
			plan, err := h.deps.SubscribeLane(r.Context(), LaneSubscription{Schema: key.schema, ProviderID: key.providerID, SourceName: key.sourceName,
				Producer: producer, Start: q.Get("start"), Force: q.Get("force") == "1" || q.Get("force") == "true", Retention: retentionWord,
				AcknowledgeUnread: q.Get("acknowledge_unread") == "1" || q.Get("acknowledge_unread") == "true", Publications: q.Get("publications")})
			if err != nil {
				status, code := subscribeErrorStatus(plan)
				WriteErrorFrame(w, status, code, "That lane cannot be followed: "+err.Error(), 0)
				return
			}
		case action == DSSActionUnsubscribe && h.deps.Unfollow != nil:
			// Unsubscribe stops following the lane (from the named
			// producer, or from every producer when none is named); an
			// Unsubscribe of the standard alone stops every followed lane
			// of the standard.
			if err := h.deps.Unfollow(key.schema, key.providerID, key.sourceName, producer); err != nil {
				WriteErrorFrame(w, http.StatusBadRequest, "bad_request", "That lane cannot be unfollowed: "+err.Error(), 0)
				return
			}
		}
		h.toggleSubscription(key, action == DSSActionSubscribe, retentionWord)
	case DSSActionSync:
		WriteErrorFrame(w, http.StatusBadRequest, "bad_request", "A lane is no longer synced on request: a node imports a lane by following it (spacedatanetwork sync subscribe), and a followed lane is always current.", 0)
		return
	case DSSActionPin, DSSActionUnpin:
		WriteErrorFrame(w, http.StatusBadRequest, "bad_request", "Pinning is set by the node pin policy (/api/node/pins).", 0)
		return
	case DSSActionHydrate:
		h.startHydrate(key)
	default:
		WriteErrorFrame(w, http.StatusBadRequest, "bad_request", "That action is not one this node understands.", 0)
		return
	}
	h.writeLanes(w, SyncFilter{Schema: key.schema, ProviderID: key.providerID, SourceName: key.sourceName, Exact: true}, http.StatusAccepted)
}

func (h *SyncHandler) runningAction(key laneKey) (bool, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if act := h.actions[key]; act != nil && act.running {
		return true, act.action
	}
	return false, ""
}

// failLane records a synchronous refusal on the lane (STATUS=ERROR).
func (h *SyncHandler) failLane(key laneKey, action, message string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	act := h.actions[key]
	if act == nil {
		act = &laneAction{}
		h.actions[key] = act
	}
	act.running = false
	act.action = action
	act.lastError = message
	act.finishedAt = time.Now()
}

// beginAction marks the lane busy; the returned finish must be called once.
// It reports false when another action already holds the lane.
func (h *SyncHandler) beginAction(key laneKey, action string) (func(rows int, err error), bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	act := h.actions[key]
	if act == nil {
		act = &laneAction{}
		h.actions[key] = act
	}
	if act.running {
		return nil, false
	}
	act.running = true
	act.action = action
	act.lastError = ""
	act.startedAt = time.Now()
	act.syncedRows = 0
	return func(rows int, err error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		act.running = false
		act.finishedAt = time.Now()
		act.syncedRows = int64(rows)
		if err != nil {
			act.lastError = plainActionError(action, err)
		}
	}, true
}

// StartLaneAction marks a lane busy under a named action for callers outside
// this file (the archive import). The finish func must be called once.
func (h *SyncHandler) StartLaneAction(schema, providerID, sourceName, action string) (func(rows int, err error), bool) {
	return h.beginAction(newLaneKey(schema, providerID, sourceName), action)
}

// plainActionError turns a failure into the sentence the lane shows.
func plainActionError(action string, err error) string {
	msg := strings.TrimSpace(err.Error())
	if msg == "" {
		return "The " + action + " did not complete."
	}
	return "The " + action + " did not complete: " + msg + "."
}

// toggleSubscription flips the lane's channel subscription. On Subscribe a
// retention word, when given, becomes the lane's rule (re-subscribing an
// already subscribed lane only changes the rule); Unsubscribe ignores it.
// The registry writes the subscription file itself.
func (h *SyncHandler) toggleSubscription(key laneKey, subscribe bool, retentionWord string) {
	verb := "subscribe to"
	if !subscribe {
		verb = "unsubscribe from"
	}
	if h.deps.Channels == nil || h.deps.Channels.subscriptions == nil {
		h.failLane(key, "subscription change", "This node cannot "+verb+" that source.")
		return
	}
	sourceID := datasetPublicationSourceID(key.providerID, key.sourceName)
	channelID, err := channels.FormatChannelID(channels.ChannelIDInput{SourceID: sourceID, StandardCode: key.code()})
	if err != nil {
		h.failLane(key, "subscription change", "That source has no channel to "+verb+".")
		return
	}
	parsed, err := channels.ParseChannelID(channelID)
	if err != nil {
		h.failLane(key, "subscription change", "That source has no channel to "+verb+".")
		return
	}
	switch {
	case !subscribe:
		h.deps.Channels.subscriptions.Unsubscribe(parsed)
	case retentionWord != "":
		h.deps.Channels.subscriptions.SubscribeWithRetention(parsed, retentionWord)
		if h.deps.OnRetentionChange != nil {
			h.deps.OnRetentionChange()
		}
	default:
		h.deps.Channels.subscriptions.Subscribe(parsed)
	}
	// A successful toggle clears any earlier refusal on the lane.
	h.mu.Lock()
	if act := h.actions[key]; act != nil && !act.running {
		act.lastError = ""
	}
	h.mu.Unlock()
}

// setRetention answers a SetRetention action: one lane's rule, or, when the
// frame names no provider and no source, the default of the standard. The
// answer is the lane, or every lane of the standard, as it now reads.
func (h *SyncHandler) setRetention(w http.ResponseWriter, key laneKey, word string) {
	if h.deps.Channels == nil || h.deps.Channels.subscriptions == nil {
		WriteErrorFrame(w, http.StatusServiceUnavailable, "unavailable", "This node keeps no retention rules.", 0)
		return
	}
	subscriptions := h.deps.Channels.subscriptions
	switch {
	case key.providerID == "" && key.sourceName == "":
		if _, ok := subscriptions.SetStandardRetention(key.code(), word); !ok {
			WriteErrorFrame(w, http.StatusBadRequest, "bad_request", "That standard cannot take a default rule.", 0)
			return
		}
		if h.deps.OnRetentionChange != nil {
			h.deps.OnRetentionChange()
		}
		h.writeLanes(w, SyncFilter{Schema: key.schema}, http.StatusAccepted)
		return
	}
	// A lane's rule lives on its channel: the provider's lanes of one
	// standard share it.
	channelID, err := channels.FormatChannelID(channels.ChannelIDInput{SourceID: datasetPublicationSourceID(key.providerID, key.sourceName), StandardCode: key.code()})
	if err != nil {
		WriteErrorFrame(w, http.StatusBadRequest, "bad_request", "That source has no channel to set a rule on.", 0)
		return
	}
	parsed, err := channels.ParseChannelID(channelID)
	if err != nil {
		WriteErrorFrame(w, http.StatusBadRequest, "bad_request", "That source has no channel to set a rule on.", 0)
		return
	}
	subscriptions.SetLaneRetention(parsed, word)
	if h.deps.OnRetentionChange != nil {
		h.deps.OnRetentionChange()
	}
	h.writeLanes(w, SyncFilter{Schema: key.schema, ProviderID: key.providerID, SourceName: key.sourceName, Exact: true}, http.StatusAccepted)
}

// writeRetentionDefaults answers GET /api/v1/sync/defaults: one $DSS per
// standard with a default set on this node or built in (SCHEMA_NAME the
// standard code, RETENTION the rule), and one with SCHEMA_NAME "*" for
// every other standard.
func (h *SyncHandler) writeRetentionDefaults(w http.ResponseWriter) {
	var subscriptions *channels.SubscriptionRegistry
	if h.deps.Channels != nil {
		subscriptions = h.deps.Channels.subscriptions
	}
	defaults := subscriptions.StandardRetention()
	codes := make([]string, 0, len(defaults))
	for code := range defaults {
		codes = append(codes, code)
	}
	sort.Strings(codes)
	frames := make([][]byte, 0, len(codes))
	for _, code := range codes {
		schema := channels.NodeDefaultKey
		if code != channels.NodeDefaultKey {
			schema = storeSchemaName(code)
		}
		lane := SyncLane{Key: laneKey{schema: schema}, Retention: retentionWordToOrdinal(defaults[code])}
		frames = append(frames, encodeDSS(&lane))
	}
	WriteFrameStream(w, http.StatusOK, frames, map[string]string{StreamSchemaHeader: SyncSchemaName})
}

func (h *SyncHandler) startHydrate(key laneKey) {
	finish, ok := h.beginAction(key, "hydrate")
	if !ok {
		return
	}
	go func() {
		store := h.deps.Store
		if err := store.RebuildSourceSummaries(); err != nil {
			finish(0, err)
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), syncActionTimeout)
		defer cancel()
		n, err := store.HydrateEngineHotWindowContext(ctx)
		if err != nil {
			finish(n, err)
			return
		}
		finish(n, nil)
	}()
}
