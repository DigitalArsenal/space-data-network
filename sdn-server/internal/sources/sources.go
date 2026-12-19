// Package sources is the node's source metadata store (stack #2360, #2365):
// one SDS $DSR for each external source a data_proxy flow serves by
// pass-through.
//
// The owner ruled on 2026-12-14 that external sources are proxied, not
// ingested. The node keeps metadata about a source (its identity, terms,
// served types, upstream revision, freshness, health and limits) and never
// the source's records. A data_proxy flow refreshes its $DSR on a timer
// through the generic storage.write connector; this package is the storage
// side of that write:
//
//   - one $DSR per SOURCE_ID: a newer $DSR for a source supersedes the
//     older ones, which are deleted;
//   - each source is a lane of its own (DSR.fbs, this node's peer ID,
//     SOURCE_ID), whose one batch is its current $DSR, so another node can
//     subscribe to it like to any lane (stack #2585);
//   - a changed $DSR is announced: its lane's publication (a signed $PNM,
//     through the node's existing dataset publication service);
//   - reads for the /api/v1/source routes and the catalog.
//
// A $DSR imported from another node (a subscribed lane) is served beside this
// node's own and never in place of one: it is neither superseded by nor
// compared with this node's probes, and its lane's retention rule decides
// which older ones stay.
//
// A probe stamps its $DSR with when it ran (LAST_CHECKED_AT_MS, and
// LAST_ERROR_AT_MS for a failed one), so every probe yields new bytes (stack
// #2426). A $DSR that differs from the stored one only in those two liveness
// stamps is not a change: it is neither stored nor announced. The node keeps
// it in memory as the source's latest $DSR, which the /api/v1/source routes
// serve, so the time of the latest check stays readable without a signed
// publication per probe.
//
// Nothing here knows what any source is or how it is proxied. That lives in
// the data_proxy module, in WASM.
package sources

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	flatbuffers "github.com/google/flatbuffers/go"
	logging "github.com/ipfs/go-log/v2"

	DSR "github.com/DigitalArsenal/spacedatastandards.org/lib/go/DSR"

	"github.com/spacedatanetwork/sdn-server/internal/modulert/caps"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
)

var log = logging.Logger("sdn-sources")

// Schema is the stored schema of a source's metadata record.
const Schema = caps.DataSourceRecordSchema

// RoutePrefix is the source route class: the node's $DSR set at RoutePrefix,
// one source's $DSR at RoutePrefix/<id>, and that source's pass-through
// records at RoutePrefix/<id>/records, served by its data_proxy flow.
const RoutePrefix = "/api/v1/source"

// IsRoute reports whether path is in the source route class. A flow mounted
// in it is provisioned as a data_proxy: it may write its $DSR and nothing
// else, and never ingest.
func IsRoute(path string) bool {
	return path == RoutePrefix || strings.HasPrefix(path, RoutePrefix+"/")
}

// RecordsRouteID returns the source id of a records route,
// RoutePrefix/<id>/records.
func RecordsRouteID(path string) (string, bool) {
	rest, ok := strings.CutPrefix(path, RoutePrefix+"/")
	if !ok {
		return "", false
	}
	id, tail, found := strings.Cut(rest, "/")
	if !found || id == "" || strings.TrimSuffix(tail, "/") != "records" {
		return "", false
	}
	return id, true
}

// IsMetadataRoute reports whether path is one of the host-served $DSR reads
// (the set, or one source), not a flow-served records route.
func IsMetadataRoute(path string) bool {
	if path == RoutePrefix {
		return true
	}
	rest, ok := strings.CutPrefix(path, RoutePrefix+"/")
	return ok && rest != "" && !strings.Contains(rest, "/")
}

// maxSources bounds one read of the $DSR set. A node proxies a handful of
// sources; this is a guard, not a quota.
const maxSources = 10000

// Source is the current $DSR of one source.
type Source struct {
	ID string
	// CID is the stored $DSR's: the one last announced.
	CID string
	// Record is the source's latest $DSR (unprefixed root, identifier
	// "$DSR"): the stored one, or a later probe's that differs from it only
	// in its liveness stamps.
	Record   []byte
	StoredAt time.Time
	// RefreshCadenceS is the $DSR REFRESH_CADENCE_S: seconds between the
	// proxy's probes of the upstream, 0 = not scheduled.
	RefreshCadenceS uint32
	// Own reports a source this node proxies, not one whose $DSR it imported
	// from another node.
	Own bool
}

// Lane is the lane a source's $DSR is published on.
type Lane struct {
	// ProviderID is this node's peer ID.
	ProviderID string
	// SourceName is the SOURCE_ID.
	SourceName string
	// BatchID is the CID of the source's current $DSR.
	BatchID string
}

// Store is the source metadata store over the node's record store.
type Store struct {
	records *storage.FlatSQLStore
	nodeID  string // this node's peer ID: the provider of its sources' lanes

	mu      sync.Mutex
	loaded  bool
	current map[string]held   // SOURCE_ID -> its stored $DSR
	latest  map[string][]byte // SOURCE_ID -> a later probe's $DSR that changed only its liveness stamps (memory only)

	announce func(context.Context, Lane) error
	changed  map[string]bool // SOURCE_ID of each change not announced yet
	wake     chan struct{}
}

// held is the stored $DSR of one source.
type held struct {
	cid     string
	cadence uint32   // REFRESH_CADENCE_S
	content [32]byte // contentDigest
}

// New returns the source store over records of the node nodeID (its peer
// ID). Call Observe from a caps.AddWriteObserver tap.
func New(records *storage.FlatSQLStore, nodeID string) *Store {
	s := &Store{records: records, nodeID: nodeID, current: map[string]held{}, latest: map[string][]byte{}, changed: map[string]bool{}, wake: make(chan struct{}, 1)}
	if records != nil {
		if err := s.loadLocked(""); err != nil {
			log.Warnf("Source metadata store unreadable at start; seeding on the first $DSR write: %v", err)
		}
	}
	return s
}

// Start runs the announcement worker until ctx ends. announce publishes one
// source's current $DSR (a dataset publication of its lane); nil leaves
// changes unannounced. A burst of changes of one source is announced once.
func (s *Store) Start(ctx context.Context, announce func(context.Context, Lane) error) {
	s.mu.Lock()
	s.announce = announce
	if announce != nil && len(s.changed) > 0 { // found at load
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
	s.mu.Unlock()
	if announce == nil {
		return
	}
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-s.wake:
			}
			for _, lane := range s.takeChanged() {
				if err := announce(ctx, lane); err != nil {
					log.Warnf("Source %q: its $DSR changed but the $PNM announcement failed: %v", lane.SourceName, err)
				}
			}
		}
	}()
}

// takeChanged returns the lane of each source changed since the last call,
// ordered by SOURCE_ID.
func (s *Store) takeChanged() []Lane {
	s.mu.Lock()
	defer s.mu.Unlock()
	lanes := make([]Lane, 0, len(s.changed))
	for id := range s.changed {
		lanes = append(lanes, Lane{ProviderID: s.nodeID, SourceName: id, BatchID: s.current[id].cid})
	}
	clear(s.changed)
	sort.Slice(lanes, func(i, j int) bool { return lanes[i].SourceName < lanes[j].SourceName })
	return lanes
}

// ownLane reports a stored $DSR on this node's lane of source id.
func (s *Store) ownLane(record *storage.Record, id string) bool {
	return record.SourceTags.ProviderID == s.nodeID && record.SourceTags.SourceName == id
}

// own reports a stored $DSR this node's probes wrote. One without a lane is
// always that: an import carries the lane it came on.
func (s *Store) own(record *storage.Record) bool {
	return record.SourceTags.ProviderID == s.nodeID || record.SourceTags.ProviderID == ""
}

// Observe handles one storage.write. A $DSR keeps its source to one record
// and, when it differs from the source's current one in more than its
// liveness stamps, wakes the announcer. One that differs only in them is not
// kept: the write is undone and the $DSR becomes the source's latest.
func (s *Store) Observe(obs caps.WriteObservation) {
	if obs.Schema != Schema || s == nil || s.records == nil {
		return
	}
	root := unprefixed(obs.Data)
	id, cadence, ok := parse(root)
	if !ok || id == "" {
		return
	}
	content := contentDigest(root)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(obs.CID); err != nil {
		log.Warnf("Source metadata store unreadable: %v", err)
		return
	}
	previous, known := s.current[id]
	if previous.cid == obs.CID {
		return
	}
	if known && previous.content == content {
		if err := s.records.Delete(Schema, obs.CID); err != nil {
			log.Warnf("Source %q: $DSR %s changed only its liveness stamps and was not deleted: %v", id, obs.CID, err)
		}
		s.latest[id] = append([]byte(nil), root...)
		return
	}
	// Tagged before the older one goes, so the lane's current batch is never
	// empty in between.
	if err := s.putOnLane(id, obs.CID); err != nil {
		log.Warnf("Source %q: $DSR %s not put on its lane, so it is not announced: %v", id, obs.CID, err)
		return
	}
	if known {
		s.drop(id, previous.cid)
	}
	s.current[id] = held{cid: obs.CID, cadence: cadence, content: content}
	delete(s.latest, id)
	if s.announce != nil {
		s.changed[id] = true
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
}

// drop deletes a $DSR of this node that a newer one of its source replaced.
func (s *Store) drop(id, cid string) {
	if err := s.records.Delete(Schema, cid); err != nil {
		log.Warnf("Source %q: superseded $DSR %s not deleted: %v", id, cid, err)
	}
}

// loadLocked seeds current from the store once, so a restart does not
// announce a $DSR the node already held. New seeds it before any flow can
// write; seeded late, from inside Observe, the record just written (written)
// is not yet current, or the first $DSR after a boot would never be
// superseded or announced. Only a $DSR on this node's own lane is current; one
// another node published is not this node's. It also finishes what a stop
// interrupted: a superseded $DSR still held is deleted, and one written but
// not put on its source's lane, which then holds nothing, is put there and
// announced.
func (s *Store) loadLocked(written string) error {
	if s.loaded {
		return nil
	}
	lanes, err := s.newest()
	if err != nil {
		return err
	}
	for _, record := range lanes {
		if id, cadence, ok := parse(record.Data); ok && id != "" && record.CID != written && s.ownLane(record, id) && s.current[id].cid == "" {
			s.current[id] = held{cid: record.CID, cadence: cadence, content: contentDigest(unprefixed(record.Data))}
		}
	}
	recent, err := s.records.QueryRecentRecords(Schema, maxSources) // newest first, those on a lane before the others
	if err != nil {
		return err
	}
	for _, record := range recent {
		if record == nil || record.CID == written || !s.own(record) {
			continue
		}
		id, cadence, ok := parse(record.Data)
		if !ok || id == "" || s.current[id].cid == record.CID {
			continue
		}
		if s.current[id].cid != "" {
			s.drop(id, record.CID)
			continue
		}
		if err := s.putOnLane(id, record.CID); err != nil {
			log.Warnf("Source %q: $DSR %s not put on its lane: %v", id, record.CID, err)
			continue
		}
		s.current[id] = held{cid: record.CID, cadence: cadence, content: contentDigest(unprefixed(record.Data))}
		s.changed[id] = true
	}
	s.loaded = true
	return nil
}

// putOnLane makes a stored $DSR of this node the one batch of its source's
// lane.
func (s *Store) putOnLane(id, cid string) error {
	return s.records.UpsertSourceTags(Schema, cid, storage.SourceTags{ProviderID: s.nodeID, SourceName: id, BatchID: cid, ProducerPeerID: s.nodeID})
}

// newest reads the current $DSR of every lane. A store format that states no
// lane's batches gives the newest records instead.
func (s *Store) newest() ([]*storage.Record, error) {
	records, err := s.records.CurrentLaneRecords(context.Background(), Schema, maxSources)
	if errors.Is(err, storage.ErrFollowLaneUnsupported) {
		return s.records.QueryRecentRecords(Schema, maxSources)
	}
	return records, err
}

// CacheSeconds returns the REFRESH_CADENCE_S of a source's current $DSR, 0
// when the node holds none or it states none.
func (s *Store) CacheSeconds(id string) uint32 {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current[id].cadence
}

// List returns the current $DSR of every source, ordered by SOURCE_ID: this
// node's own, and those it imported from other nodes.
func (s *Store) List() ([]Source, error) {
	if s == nil || s.records == nil {
		return nil, nil
	}
	return s.list()
}

// Get returns the current $DSR of one source.
func (s *Store) Get(id string) (Source, bool, error) {
	all, err := s.List()
	if err != nil {
		return Source{}, false, err
	}
	for _, source := range all {
		if source.ID == id {
			return source, true, nil
		}
	}
	return Source{}, false, nil
}

// list reads the current $DSR of every lane. Should two name one source, this
// node's own wins over an imported one, then the newest stored.
func (s *Store) list() ([]Source, error) {
	// Held over the read: a supersede between a lane's batch and its record
	// would leave the source out.
	s.mu.Lock()
	defer s.mu.Unlock()
	held, err := s.newest()
	if err != nil {
		return nil, err
	}
	byID := map[string]Source{}
	for _, record := range held {
		if record == nil {
			continue
		}
		id, cadence, ok := parse(record.Data)
		if !ok || id == "" {
			continue
		}
		own := s.own(record)
		if existing, seen := byID[id]; seen && (existing.Own && !own || existing.Own == own && !record.Timestamp.After(existing.StoredAt)) {
			continue
		}
		byID[id] = Source{ID: id, CID: record.CID, Record: unprefixed(record.Data), StoredAt: record.Timestamp, RefreshCadenceS: cadence, Own: own}
	}
	out := make([]Source, 0, len(byID))
	for id, source := range byID {
		if latest, ok := s.latest[id]; ok && s.current[id].cid == source.CID {
			source.Record = latest
		}
		out = append(out, source)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// unprefixed returns the $DSR root buffer whether it was stored bare or
// size-prefixed.
func unprefixed(data []byte) []byte {
	if len(data) >= 8 && string(data[4:8]) == "$DSR" {
		return data
	}
	if len(data) >= 12 && string(data[8:12]) == "$DSR" && int(binary.LittleEndian.Uint32(data)) == len(data)-4 {
		return data[4:]
	}
	return nil
}

// KeepProbeRecord keeps the $DSR a data_proxy probe flow egressed (on
// egress.source, the SDK data_proxy contract) for the source the flow is
// bound to, and reports whether it was stored. One that differs from the
// stored $DSR only in its liveness stamps becomes the source's latest and is
// neither stored nor announced (stored false, no error). Any other is stored
// as a storage.write of DSR.fbs would store it and told to the same write
// observers, so this store supersedes the older one and announces the change.
// A frame that is not a $DSR is not a source record (stored false, no error).
// A $DSR naming any other source is refused.
func (s *Store) KeepProbeRecord(sourceID, producerID string, frame []byte) (bool, error) {
	root := unprefixed(frame)
	if root == nil {
		return false, nil
	}
	if s == nil || s.records == nil {
		return false, fmt.Errorf("no record store")
	}
	id, _, ok := parse(root)
	if !ok {
		return false, fmt.Errorf("the egressed $DSR does not decode")
	}
	if id != sourceID {
		return false, fmt.Errorf("the egressed $DSR names source %q; this flow keeps %q", id, sourceID)
	}
	data := append([]byte(nil), root...)
	s.mu.Lock()
	if err := s.loadLocked(""); err != nil {
		s.mu.Unlock()
		return false, err
	}
	if current, known := s.current[id]; known && current.content == contentDigest(data) {
		s.latest[id] = data
		s.mu.Unlock()
		return false, nil
	}
	s.mu.Unlock()
	cid, err := s.records.Store(Schema, data, producerID, nil)
	if err != nil {
		return false, err
	}
	caps.NotifyWrite(caps.WriteObservation{ProducerID: producerID, Schema: Schema, CID: cid, Data: data})
	return true, nil
}

// contentDigest is the SHA-256 of a $DSR root with its liveness stamps,
// LAST_CHECKED_AT_MS and LAST_ERROR_AT_MS, set to zero: equal for two $DSR
// whose bytes differ only in when their probes ran. The stamps are fixed-width
// scalars, so zeroing them in place keeps the layout the module built.
func contentDigest(root []byte) [32]byte {
	masked := bytes.Clone(root)
	func() {
		defer func() { _ = recover() }()
		record := DSR.GetRootAsDSR(masked, flatbuffers.UOffsetT(0))
		record.MutateLAST_CHECKED_AT_MS(0)
		record.MutateLAST_ERROR_AT_MS(0)
	}()
	return sha256.Sum256(masked)
}

// parse reads SOURCE_ID and REFRESH_CADENCE_S. A buffer that is not a $DSR,
// or does not decode, is not a source.
func parse(data []byte) (id string, cadence uint32, ok bool) {
	root := unprefixed(data)
	if root == nil {
		return "", 0, false
	}
	defer func() {
		if recover() != nil {
			id, cadence, ok = "", 0, false
		}
	}()
	record := DSR.GetRootAsDSR(root, flatbuffers.UOffsetT(0))
	return strings.TrimSpace(string(record.SOURCE_ID())), record.REFRESH_CADENCE_S(), true
}
