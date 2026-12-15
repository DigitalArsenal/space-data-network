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
//   - a changed $DSR is announced (a signed $PNM, through the node's
//     existing dataset publication service);
//   - reads for the /api/v1/source routes and the catalog.
//
// Nothing here knows what any source is or how it is proxied. That lives in
// the data_proxy module, in WASM.
package sources

import (
	"context"
	"encoding/binary"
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
	ID       string
	CID      string
	Record   []byte // the $DSR as stored (unprefixed root, identifier "$DSR")
	StoredAt time.Time
	// RefreshCadenceS is the $DSR REFRESH_CADENCE_S: seconds between the
	// proxy's probes of the upstream, 0 = not scheduled.
	RefreshCadenceS uint32
}

// Store is the source metadata store over the node's record store.
type Store struct {
	records *storage.FlatSQLStore

	mu      sync.Mutex
	loaded  bool
	current map[string]string // SOURCE_ID -> CID of its current $DSR
	cadence map[string]uint32 // SOURCE_ID -> REFRESH_CADENCE_S of its current $DSR

	announce func(context.Context) error
	wake     chan struct{}
}

// New returns the source store over records. Call Observe from a
// caps.AddWriteObserver tap.
func New(records *storage.FlatSQLStore) *Store {
	s := &Store{records: records, current: map[string]string{}, cadence: map[string]uint32{}, wake: make(chan struct{}, 1)}
	if records != nil {
		if err := s.loadLocked(""); err != nil {
			log.Warnf("Source metadata store unreadable at start; seeding on the first $DSR write: %v", err)
		}
	}
	return s
}

// Start runs the announcement worker until ctx ends. announce publishes the
// $DSR set (a dataset publication of Schema); nil leaves changes
// unannounced. A burst of changes is announced once.
func (s *Store) Start(ctx context.Context, announce func(context.Context) error) {
	s.mu.Lock()
	s.announce = announce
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
			if err := announce(ctx); err != nil {
				log.Warnf("Source metadata changed but its $PNM announcement failed: %v", err)
			}
		}
	}()
}

// Observe handles one storage.write. A $DSR keeps its source to one record
// and, when it differs from the source's current one, wakes the announcer.
func (s *Store) Observe(obs caps.WriteObservation) {
	if obs.Schema != Schema || s == nil || s.records == nil {
		return
	}
	id, cadence, ok := parse(obs.Data)
	if !ok || id == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(obs.CID); err != nil {
		log.Warnf("Source metadata store unreadable: %v", err)
		return
	}
	previous := s.current[id]
	if previous == obs.CID {
		return
	}
	held, err := s.records.QueryRecentRecords(Schema, maxSources)
	if err != nil {
		log.Warnf("Source %q: cannot read its stored $DSR records: %v", id, err)
		return
	}
	for _, record := range held {
		if record == nil || record.CID == obs.CID {
			continue
		}
		if other, _, ok := parse(record.Data); ok && other == id {
			if err := s.records.Delete(Schema, record.CID); err != nil {
				log.Warnf("Source %q: superseded $DSR %s not deleted: %v", id, record.CID, err)
			}
		}
	}
	s.current[id] = obs.CID
	s.cadence[id] = cadence
	if s.announce != nil {
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
}

// loadLocked seeds current from the store once, so a restart does not
// announce a $DSR the node already held. New seeds it before any flow can
// write; seeded late, from inside Observe, the record just written (written)
// is not yet current, or the first $DSR after a boot would never be
// superseded or announced.
func (s *Store) loadLocked(written string) error {
	if s.loaded {
		return nil
	}
	held, err := s.records.QueryRecentRecords(Schema, maxSources)
	if err != nil {
		return err
	}
	for i := len(held) - 1; i >= 0; i-- { // oldest first: the newest per source wins
		record := held[i]
		if record == nil || record.CID == written {
			continue
		}
		if id, cadence, ok := parse(record.Data); ok && id != "" {
			s.current[id] = record.CID
			s.cadence[id] = cadence
		}
	}
	s.loaded = true
	return nil
}

// CacheSeconds returns the REFRESH_CADENCE_S of a source's current $DSR, 0
// when the node holds none or it states none.
func (s *Store) CacheSeconds(id string) uint32 {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cadence[id]
}

// List returns the current $DSR of every source, ordered by SOURCE_ID.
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

// list reads the stored $DSR set. Should two records name one source (a
// write the supersede has not reached yet), the newest stored wins.
func (s *Store) list() ([]Source, error) {
	held, err := s.records.QueryRecentRecords(Schema, maxSources)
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
		if existing, seen := byID[id]; seen && !record.Timestamp.After(existing.StoredAt) {
			continue
		}
		byID[id] = Source{ID: id, CID: record.CID, Record: unprefixed(record.Data), StoredAt: record.Timestamp, RefreshCadenceS: cadence}
	}
	out := make([]Source, 0, len(byID))
	for _, source := range byID {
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

// StoreProbeRecord keeps the $DSR a data_proxy probe flow egressed (on
// egress.source, the SDK data_proxy contract) for the source the flow is
// bound to: stored as a storage.write of DSR.fbs would store it and told to
// the same write observers, so the source store supersedes the older one and
// announces a change. A frame that is not a $DSR is not a source record
// (stored false, no error). A $DSR naming any other source is refused.
func StoreProbeRecord(records *storage.FlatSQLStore, sourceID, producerID string, frame []byte) (bool, error) {
	root := unprefixed(frame)
	if root == nil {
		return false, nil
	}
	if records == nil {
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
	cid, err := records.Store(Schema, data, producerID, nil)
	if err != nil {
		return false, err
	}
	caps.NotifyWrite(caps.WriteObservation{ProducerID: producerID, Schema: Schema, CID: cid, Data: data})
	return true, nil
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
