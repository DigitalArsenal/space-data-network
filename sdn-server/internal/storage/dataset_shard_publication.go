package storage

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const DatasetPublicationQueryProfile = "dataset-publication-offset-v1"

// DefaultShardGroupCARMaxSourceBytes keeps provider-side CAR staging bounded
// for large historical feeds while preserving a small number of importable
// bundles for normal live publications.
const DefaultShardGroupCARMaxSourceBytes int64 = 512 << 20

// DatasetShardPublication records one immutable FlatSQL/DPM shard pinned to IPFS.
type DatasetShardPublication struct {
	SchemaName   string
	ProviderID   string
	SourceName   string
	BatchID      string
	QueryProfile string
	Offset       int
	Limit        int
	RecordCount  int
	ByteCount    int64
	ShardCID     string
	IndexCID     string
	ManifestCID  string
	PNMCID       string
	ShardSHA256  string
	IndexSHA256  string
	QuerySHA256  string
	ResultSHA256 string
	FeedSequence int64
	PreviousHead string
	FeedHead     string
	PublishedAt  time.Time
	// UnavailableSince is a local observation, never the producer's clock.
	// It is journaled so a restart cannot extend unavailable history forever.
	UnavailableSince int64 `json:",omitempty"`
	// Paired snapshot metadata is persisted in the typed auxiliary record.
	PublicationCutoff       *int64 `json:"-"`
	PublicationSourceCutoff *int64 `json:"-"`
}

// DatasetShardPublicationQuery looks up a published shard for a sync window.
type DatasetShardPublicationQuery struct {
	SchemaName   string
	ProviderID   string
	SourceName   string
	BatchID      string
	QueryProfile string
	Offset       int
	Limit        int
	RecordCount  int
}

// recoverDatasetShardEngineIfPoisoned peeks the engine's poisoned bit
// (EngineRuntime, RLock only — cheap) and, if set, calls
// RecoverPoisonedEngine (its own write-lock cycle; idempotent, a no-op when
// healthy) BEFORE the caller takes s.mu.RLock() for its own query. Without
// this, a trap anywhere in the process poisons the engine for its whole
// remaining lifetime on this read path: unlike the httpmount.go C.7 linked
// -flow path and the one boot-time replay path (node.go), nothing else ever
// calls RecoverPoisonedEngine, and s.db (a flatsqldrv facade over the SAME
// poisonable flatsqlrt.Runtime) refuses every query from then on — the
// host-02 2026-07-29 failure mode (node.go:2038-2046), recurring via this
// unguarded call path (graph/tasks/sdn-dataset-shard-publications-poison-never-recovers.md).
// MUST run before s.mu.RLock(): RecoverPoisonedEngine takes s.mu.Lock(),
// and a same-goroutine RWMutex upgrade deadlocks.
func (s *FlatSQLStore) recoverDatasetShardEngineIfPoisoned() error {
	if engine, _ := s.EngineRuntime(); engine != nil && engine.Poisoned() {
		if _, err := s.RecoverPoisonedEngine(); err != nil {
			return fmt.Errorf("recover poisoned engine: %w", err)
		}
	}
	return nil
}

func DatasetShardPublicationCARGroups(publications []DatasetShardPublication, maxSourceBytes int64) [][]DatasetShardPublication {
	ordered := append([]DatasetShardPublication(nil), publications...)
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].FeedSequence != ordered[j].FeedSequence {
			return ordered[i].FeedSequence < ordered[j].FeedSequence
		}
		return ordered[i].Offset < ordered[j].Offset
	})
	if maxSourceBytes <= 0 {
		if len(ordered) == 0 {
			return nil
		}
		return [][]DatasetShardPublication{ordered}
	}
	groups := make([][]DatasetShardPublication, 0, len(ordered))
	current := make([]DatasetShardPublication, 0)
	var currentBytes int64
	for _, publication := range ordered {
		publicationBytes := publication.ByteCount
		if publicationBytes < 1 {
			publicationBytes = 1
		}
		if len(current) > 0 && currentBytes+publicationBytes > maxSourceBytes {
			groups = append(groups, current)
			current = nil
			currentBytes = 0
		}
		current = append(current, publication)
		currentBytes += publicationBytes
	}
	if len(current) > 0 {
		groups = append(groups, current)
	}
	return groups
}

// ShardGroupCARBundle is one shard-group CAR bundle a scope needs: the
// shards it carries and the segment range of the scope it covers.
type ShardGroupCARBundle struct {
	Publications []DatasetShardPublication
	SegmentStart int
	SegmentCount int
	Rows         int64
}

// PlanShardGroupCARBundles groups a scope's shards (DatasetShardPublicationCARGroups)
// and returns the groups whose CAR adds something: two or more shards, which a
// consumer then fetches and imports in one transfer.
//
// A group of ONE shard gets no CAR. The bundle would be that shard's own DAG
// again, added to kubo as a second copy of its bytes (a UnixFS file of the CAR),
// and a consumer is no better served by it: the shard's CID is one fetch, a
// gateway serves it as a CAR on request (?format=car), and sdn-js hydrates a
// segment no bundle covers from its shard and index CIDs. Measured on host-02:
// single-shard TBS lanes carried 3.0 GB of CAR over 3.0 GB of shards.
//
// Segment indexes count every shard in feed order, so a bundle after a skipped
// single-shard group still names the segments it really covers.
func PlanShardGroupCARBundles(publications []DatasetShardPublication, maxSourceBytes int64) []ShardGroupCARBundle {
	var bundles []ShardGroupCARBundle
	segment := 0
	for _, group := range DatasetShardPublicationCARGroups(publications, maxSourceBytes) {
		start := segment
		segment += len(group)
		if len(group) < 2 {
			continue
		}
		bundle := ShardGroupCARBundle{Publications: group, SegmentStart: start, SegmentCount: len(group)}
		for _, publication := range group {
			bundle.Rows += int64(publication.RecordCount)
		}
		bundles = append(bundles, bundle)
	}
	return bundles
}

// ShardGroupCARCoversOneSegment reports whether a recorded shard-group CAR
// carries a single shard of a scope with segmentCount segments: the bundle
// PlanShardGroupCARBundles no longer builds, because it only duplicates the
// shard's bytes. A legacy entry without a segment range covers the whole
// scope, which is one shard only when the scope has one.
func ShardGroupCARCoversOneSegment(entry PinLedgerEntry, segmentCount int) bool {
	if entry.SegmentCount == 1 {
		return true
	}
	return entry.SegmentCount <= 0 && segmentCount == 1
}

func (s *FlatSQLStore) initDatasetShardPublicationTable() error {
	existed, err := s.tableExists("sdn_dataset_shard_publications")
	if err != nil {
		return err
	}
	if _, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS sdn_dataset_shard_publications (
			schema_name TEXT NOT NULL,
			provider_id TEXT NOT NULL DEFAULT '',
			source_name TEXT NOT NULL DEFAULT '',
			batch_id TEXT NOT NULL DEFAULT '',
			query_profile TEXT NOT NULL DEFAULT '',
			window_offset INTEGER NOT NULL,
			window_limit INTEGER NOT NULL,
			record_count INTEGER NOT NULL,
			byte_count INTEGER NOT NULL,
			shard_cid TEXT NOT NULL,
			index_cid TEXT NOT NULL,
			manifest_cid TEXT NOT NULL DEFAULT '',
			pnm_cid TEXT NOT NULL DEFAULT '',
			shard_sha256 TEXT NOT NULL DEFAULT '',
			index_sha256 TEXT NOT NULL DEFAULT '',
			query_sha256 TEXT NOT NULL DEFAULT '',
			result_sha256 TEXT NOT NULL DEFAULT '',
			feed_sequence INTEGER NOT NULL DEFAULT 0,
			previous_head TEXT NOT NULL DEFAULT '',
			feed_head TEXT NOT NULL DEFAULT '',
			published_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL DEFAULT (strftime('%s', 'now')),
			publication_cutoff INTEGER,
			publication_source_cutoff INTEGER,
			PRIMARY KEY (
				schema_name, provider_id, source_name, batch_id,
				query_profile, window_offset, window_limit
			)
		)
	`); err != nil {
		return fmt.Errorf("failed to create dataset shard publication table: %w", err)
	}
	for _, column := range []struct {
		name string
		typ  string
	}{
		{"feed_sequence", "INTEGER NOT NULL DEFAULT 0"},
		{"previous_head", "TEXT NOT NULL DEFAULT ''"},
		{"feed_head", "TEXT NOT NULL DEFAULT ''"},
		{"unavailable_since", "INTEGER NOT NULL DEFAULT 0"},
		{"publication_cutoff", "INTEGER"},
		{"publication_source_cutoff", "INTEGER"},
	} {
		if err := s.ensureColumn("sdn_dataset_shard_publications", column.name, column.typ); err != nil {
			return err
		}
	}
	if err := s.createStartupIndex("sdn_dataset_shard_publications", "idx_sdn_dataset_shards_lookup", existed, `
		CREATE INDEX IF NOT EXISTS idx_sdn_dataset_shards_lookup
		ON sdn_dataset_shard_publications (
			schema_name, query_profile, provider_id, source_name, batch_id, window_offset
		)
	`); err != nil {
		return err
	}
	return s.createStartupIndex("sdn_dataset_shard_publications", "idx_sdn_dataset_shards_feed", existed, `
		CREATE INDEX IF NOT EXISTS idx_sdn_dataset_shards_feed
		ON sdn_dataset_shard_publications (
			schema_name, query_profile, provider_id, source_name, batch_id, feed_sequence
		)
	`)
}

func (s *FlatSQLStore) UpsertDatasetShardPublication(pub DatasetShardPublication) error {
	return s.upsertDatasetShardPublication(pub, nil)
}

// UpsertUnfinishedDatasetShardPublication is UpsertDatasetShardPublication
// of a window of a publication of lane that has not completed: in the same
// transaction as the row it marks the window's shard CID unfinished (the
// mark RecordDatasetPublicationSeries removes when the publication
// completes), so no crash leaves a row without its mark or a mark without
// its row.
func (s *FlatSQLStore) UpsertUnfinishedDatasetShardPublication(lane DatasetPublicationLane, pub DatasetShardPublication) error {
	lane = lane.normalized()
	if lane.SchemaName == "" {
		return errors.New("the lane's schema is required")
	}
	return s.upsertDatasetShardPublication(pub, &lane)
}

func (s *FlatSQLStore) upsertDatasetShardPublication(pub DatasetShardPublication, unfinished *DatasetPublicationLane) error {
	if (pub.PublicationCutoff == nil) != (pub.PublicationSourceCutoff == nil) {
		return fmt.Errorf("publication cutoffs must both be present or absent")
	}
	if pub.PublicationCutoff != nil && (*pub.PublicationCutoff < 0 || *pub.PublicationSourceCutoff < 0) {
		return fmt.Errorf("publication cutoffs must be nonnegative")
	}
	if err := s.requireWritable("upsert dataset shard publication"); err != nil {
		return err
	}
	pub = normalizeDatasetShardPublication(pub)
	if pub.SchemaName == "" {
		return errors.New("schema name is required")
	}
	if pub.QueryProfile == "" {
		return errors.New("query profile is required")
	}
	if pub.QueryProfile == ArchiveQueryProfile {
		// The archive plane is pin-ledger-only (graph task pin-archive-plane):
		// registering an archive here would expose it to supersede eviction
		// and feed catch-up — structurally refused.
		return errors.New("archive-plane exports are pin-ledger-only and are never registered as dataset shard publications")
	}
	if pub.Offset < 0 {
		return errors.New("offset must be non-negative")
	}
	if pub.Limit <= 0 {
		return errors.New("limit must be positive")
	}
	if pub.RecordCount <= 0 {
		return errors.New("record count must be positive")
	}
	if pub.ByteCount < 0 {
		return errors.New("byte count must be non-negative")
	}
	if pub.ShardCID == "" {
		return errors.New("shard CID is required")
	}
	if pub.IndexCID == "" {
		return errors.New("index CID is required")
	}
	if pub.PublishedAt.IsZero() {
		pub.PublishedAt = time.Now().UTC()
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.datasetShardPublicationSupersededLocked(pub); err != nil {
		return err
	}
	if err := s.populateDatasetShardPublicationFeedMetadataLocked(&pub); err != nil {
		return err
	}
	if unfinished == nil {
		if err := s.applyDatasetShardPublicationUpsert(pub); err != nil {
			return err
		}
	} else if err := s.upsertMarkedDatasetShardPublicationLocked(*unfinished, pub); err != nil {
		return err
	}
	if err := s.appendAuxiliaryMetadata(auxiliaryMetadataEvent{
		Kind:                    auxiliaryEventDatasetShardPublicationUpsert,
		DatasetShardPublication: &pub,
	}); err != nil {
		return fmt.Errorf("append dataset shard publication metadata: %w", err)
	}
	return nil
}

// ErrDatasetPublicationSuperseded reports a publication of a window whose
// row this store holds for a newer publication. A window is its lane, batch,
// query profile, offset and limit, and its row holds the newest publication
// of it. A producer that publishes a batch again, as a later revision,
// publishes its windows again. An older publication that reaches the store
// after the newer one (a follower's stored-$PNM catch-up replays a batch's
// windows newest first) is not written over it (stack #3101): when it was,
// the follower listed the first window of the old revision and the rest of
// the new one, and no reader could assemble either revision whole.
var ErrDatasetPublicationSuperseded = errors.New("a newer publication of the window is held")

// DatasetShardPublicationSuperseded answers ErrDatasetPublicationSuperseded,
// naming both publications, when this store holds a newer publication of
// pub's window than pub. It answers nil when pub may be written.
func (s *FlatSQLStore) DatasetShardPublicationSuperseded(pub DatasetShardPublication) error {
	if err := s.recoverDatasetShardEngineIfPoisoned(); err != nil {
		return fmt.Errorf("check dataset shard publication supersede: %w", err)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.datasetShardPublicationSupersededLocked(normalizeDatasetShardPublication(pub))
}

// datasetShardPublicationSupersededLocked is DatasetShardPublicationSuperseded
// with s.mu held. The window matches exactly: an empty batch is the
// publication of the whole lane, not any batch.
func (s *FlatSQLStore) datasetShardPublicationSupersededLocked(pub DatasetShardPublication) error {
	if pub.PublishedAt.IsZero() {
		return nil
	}
	var publishedAt int64
	var manifestCID string
	err := s.db.QueryRow(`
		SELECT published_at, manifest_cid FROM sdn_dataset_shard_publications
		WHERE schema_name = ? AND provider_id = ? AND source_name = ? AND batch_id = ?
		  AND query_profile = ? AND window_offset = ? AND window_limit = ?`,
		pub.SchemaName, pub.ProviderID, pub.SourceName, pub.BatchID, pub.QueryProfile, pub.Offset, pub.Limit,
	).Scan(&publishedAt, &manifestCID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the publication of window %d+%d: %w", pub.Offset, pub.Limit, err)
	}
	if publishedAt <= pub.PublishedAt.Unix() {
		return nil
	}
	return fmt.Errorf("%w: manifest %s of %s %s/%s batch %q, window %d+%d, published %s; the store holds manifest %s, published %s",
		ErrDatasetPublicationSuperseded, pub.ManifestCID, pub.SchemaName, pub.ProviderID, pub.SourceName, pub.BatchID, pub.Offset, pub.Limit,
		pub.PublishedAt.UTC().Format(time.RFC3339), manifestCID, time.Unix(publishedAt, 0).UTC().Format(time.RFC3339))
}

// upsertMarkedDatasetShardPublicationLocked writes the unfinished mark of
// pub's shard CID in lane and pub's row in one transaction. s.mu is held.
func (s *FlatSQLStore) upsertMarkedDatasetShardPublicationLocked(lane DatasetPublicationLane, pub DatasetShardPublication) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin upsert of an unfinished dataset shard publication: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if _, err := tx.Exec(`
		INSERT OR IGNORE INTO sdn_dataset_publication_unfinished_windows (schema_name, provider_id, source_name, shard_cid)
		VALUES (?, ?, ?, ?)`, lane.SchemaName, lane.ProviderID, lane.SourceName, pub.ShardCID); err != nil {
		return fmt.Errorf("mark dataset publication window %s unfinished: %w", pub.ShardCID, err)
	}
	if err := applyDatasetShardPublicationUpsertWith(tx, pub); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit upsert of an unfinished dataset shard publication: %w", err)
	}
	committed = true
	return nil
}

func (s *FlatSQLStore) applyDatasetShardPublicationUpsert(pub DatasetShardPublication) error {
	return applyDatasetShardPublicationUpsertWith(s.auxWrite(), pub)
}

func applyDatasetShardPublicationUpsertWith(w auxWriter, pub DatasetShardPublication) error {
	_, err := w.Exec(`
		INSERT INTO sdn_dataset_shard_publications (
			schema_name, provider_id, source_name, batch_id, query_profile,
			window_offset, window_limit, record_count, byte_count,
			shard_cid, index_cid, manifest_cid, pnm_cid,
			shard_sha256, index_sha256, query_sha256, result_sha256,
			feed_sequence, previous_head, feed_head, published_at, unavailable_since, updated_at,
			publication_cutoff, publication_source_cutoff
		)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, strftime('%s', 'now'), ?, ?)
		ON CONFLICT(schema_name, provider_id, source_name, batch_id, query_profile, window_offset, window_limit)
		DO UPDATE SET
			record_count = excluded.record_count,
			byte_count = excluded.byte_count,
			shard_cid = excluded.shard_cid,
			index_cid = excluded.index_cid,
			manifest_cid = excluded.manifest_cid,
			pnm_cid = excluded.pnm_cid,
			shard_sha256 = excluded.shard_sha256,
			index_sha256 = excluded.index_sha256,
			query_sha256 = excluded.query_sha256,
			result_sha256 = excluded.result_sha256,
			feed_sequence = excluded.feed_sequence,
			previous_head = excluded.previous_head,
			feed_head = excluded.feed_head,
			published_at = excluded.published_at,
			unavailable_since = excluded.unavailable_since,
			publication_cutoff = excluded.publication_cutoff,
			publication_source_cutoff = excluded.publication_source_cutoff,
			updated_at = excluded.updated_at
	`, pub.SchemaName, pub.ProviderID, pub.SourceName, pub.BatchID, pub.QueryProfile,
		pub.Offset, pub.Limit, pub.RecordCount, pub.ByteCount,
		pub.ShardCID, pub.IndexCID, pub.ManifestCID, pub.PNMCID,
		pub.ShardSHA256, pub.IndexSHA256, pub.QuerySHA256, pub.ResultSHA256,
		pub.FeedSequence, pub.PreviousHead, pub.FeedHead,
		pub.PublishedAt.Unix(), pub.UnavailableSince, pub.PublicationCutoff, pub.PublicationSourceCutoff)
	if err != nil {
		return fmt.Errorf("upsert dataset shard publication: %w", err)
	}
	return nil
}

func (s *FlatSQLStore) FindDatasetShardPublication(query DatasetShardPublicationQuery) (DatasetShardPublication, bool, error) {
	query = normalizeDatasetShardPublicationQuery(query)
	if query.SchemaName == "" {
		return DatasetShardPublication{}, false, errors.New("schema name is required")
	}
	if query.QueryProfile == "" {
		return DatasetShardPublication{}, false, errors.New("query profile is required")
	}
	if query.Offset < 0 {
		return DatasetShardPublication{}, false, errors.New("offset must be non-negative")
	}
	if query.Limit <= 0 {
		return DatasetShardPublication{}, false, errors.New("limit must be positive")
	}

	if err := s.recoverDatasetShardEngineIfPoisoned(); err != nil {
		return DatasetShardPublication{}, false, fmt.Errorf("find dataset shard publication: %w", err)
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	pub, err := s.findDatasetShardPublicationLocked(query)
	if errors.Is(err, sql.ErrNoRows) {
		return DatasetShardPublication{}, false, nil
	}
	if err != nil {
		return DatasetShardPublication{}, false, err
	}
	return pub, true, nil
}

func (s *FlatSQLStore) FindDatasetShardPublicationByCID(query DatasetShardPublicationQuery, shardCID string) (DatasetShardPublication, bool, error) {
	query = normalizeDatasetShardPublicationQuery(query)
	shardCID = strings.TrimSpace(shardCID)
	if query.SchemaName == "" {
		return DatasetShardPublication{}, false, errors.New("schema name is required")
	}
	if query.QueryProfile == "" {
		return DatasetShardPublication{}, false, errors.New("query profile is required")
	}
	if shardCID == "" {
		return DatasetShardPublication{}, false, errors.New("shard cid is required")
	}

	if err := s.recoverDatasetShardEngineIfPoisoned(); err != nil {
		return DatasetShardPublication{}, false, fmt.Errorf("find dataset shard publication by cid: %w", err)
	}

	where := []string{`schema_name = ?`, `query_profile = ?`, `shard_cid = ?`}
	args := []interface{}{query.SchemaName, query.QueryProfile, shardCID}
	if query.ProviderID != "" {
		where = append(where, `provider_id = ?`)
		args = append(args, query.ProviderID)
	}
	if query.SourceName != "" {
		where = append(where, `source_name = ?`)
		args = append(args, query.SourceName)
	}
	if query.BatchID != "" {
		where = append(where, `batch_id = ?`)
		args = append(args, query.BatchID)
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	row := s.db.QueryRow(`
		SELECT schema_name, provider_id, source_name, batch_id, query_profile,
		       window_offset, window_limit, record_count, byte_count,
		       shard_cid, index_cid, manifest_cid, pnm_cid,
		       shard_sha256, index_sha256, query_sha256, result_sha256,
		       feed_sequence, previous_head, feed_head, published_at, unavailable_since, publication_cutoff, publication_source_cutoff
		FROM sdn_dataset_shard_publications
		WHERE `+strings.Join(where, " AND ")+`
		ORDER BY feed_sequence ASC, window_offset ASC, published_at DESC
		LIMIT 1
	`, args...)
	pub, err := scanDatasetShardPublication(row)
	if errors.Is(err, sql.ErrNoRows) {
		return DatasetShardPublication{}, false, nil
	}
	if err != nil {
		return DatasetShardPublication{}, false, fmt.Errorf("find dataset shard publication by cid: %w", err)
	}
	return pub, true, nil
}

// HasDatasetShardPublicationByManifestCID reports whether sdn_dataset_shard_publications
// already holds a row for manifestCID under the standard publication query profile.
func (s *FlatSQLStore) HasDatasetShardPublicationByManifestCID(schemaName, manifestCID string) (bool, error) {
	schemaName = strings.TrimSpace(schemaName)
	manifestCID = strings.TrimSpace(manifestCID)
	if schemaName == "" || manifestCID == "" {
		return false, nil
	}
	if err := s.recoverDatasetShardEngineIfPoisoned(); err != nil {
		return false, fmt.Errorf("check dataset shard publication by manifest cid: %w", err)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var found int
	err := s.db.QueryRow(`
		SELECT 1
		FROM sdn_dataset_shard_publications
		WHERE schema_name = ? AND query_profile = ? AND manifest_cid = ?
		LIMIT 1
	`, schemaName, DatasetPublicationQueryProfile, manifestCID).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check dataset shard publication by manifest cid: %w", err)
	}
	return true, nil
}

// datasetShardPublicationLaneByManifestCID resolves (providerID, sourceName)
// from sdn_dataset_shard_publications without touching IPFS or the network,
// so stored-$PNM catch-up still identifies previously materialized lanes after
// Kubo garbage collection removes older manifest blocks (stack #1240).
func (s *FlatSQLStore) datasetShardPublicationLaneByManifestCID(manifestCID string) (string, string) {
	if s == nil || s.db == nil {
		return "", ""
	}
	manifestCID = strings.TrimSpace(manifestCID)
	if manifestCID == "" {
		return "", ""
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var providerID, sourceName string
	err := s.db.QueryRow(`
		SELECT provider_id, source_name
		FROM sdn_dataset_shard_publications
		WHERE query_profile = ? AND manifest_cid = ? AND provider_id != '' AND source_name != ''
		ORDER BY published_at DESC
		LIMIT 1
	`, DatasetPublicationQueryProfile, manifestCID).Scan(&providerID, &sourceName)
	if err != nil {
		return "", ""
	}
	return strings.TrimSpace(providerID), strings.TrimSpace(sourceName)
}

func (s *FlatSQLStore) DatasetPublicationShardPath(pub DatasetShardPublication) (string, error) {
	if s == nil {
		return "", errors.New("FlatSQL store is unavailable")
	}
	pub = normalizeDatasetShardPublication(pub)
	if pub.SchemaName == "" {
		return "", errors.New("schema name is required")
	}
	if len(pub.QuerySHA256) < 16 {
		return "", errors.New("query sha256 is required")
	}
	if len(pub.ShardSHA256) < 16 {
		return "", errors.New("shard sha256 is required")
	}
	fileName := fmt.Sprintf("%s-%s.fbshard", pub.QuerySHA256[:16], pub.ShardSHA256[:16])
	return filepath.Join(s.DatasetPublicationOutputDir(), datasetPublicationPathComponent(pub.SchemaName), "shards", fileName), nil
}

func (s *FlatSQLStore) DatasetPublicationIndexPath(pub DatasetShardPublication) (string, error) {
	if s == nil {
		return "", errors.New("FlatSQL store is unavailable")
	}
	pub = normalizeDatasetShardPublication(pub)
	if pub.SchemaName == "" {
		return "", errors.New("schema name is required")
	}
	if len(pub.QuerySHA256) < 16 {
		return "", errors.New("query sha256 is required")
	}
	if len(pub.IndexSHA256) < 16 {
		return "", errors.New("index sha256 is required")
	}
	fileName := fmt.Sprintf("%s-%s.index.json", pub.QuerySHA256[:16], pub.IndexSHA256[:16])
	legacy := filepath.Join(s.DatasetPublicationOutputDir(), datasetPublicationPathComponent(pub.SchemaName), "indexes", fileName)
	binary := strings.TrimSuffix(legacy, ".json") + ".fb"
	if _, err := os.Stat(binary); err == nil {
		return binary, nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	return legacy, nil
}

func (s *FlatSQLStore) DatasetPublicationOutputDir() string {
	if s == nil {
		return ""
	}
	return filepath.Join(filepath.Dir(s.basePath), "dataset-publications")
}

func (s *FlatSQLStore) ListDatasetShardPublications(query DatasetShardPublicationQuery) ([]DatasetShardPublication, error) {
	publications, _, err := s.listDatasetShardPublications(query, 0, 0)
	return publications, err
}

// ListDatasetShardPublicationsPage bounds the public listing's materialized rows.
// The count and page are read under the same store lock, in the existing order.
func (s *FlatSQLStore) ListDatasetShardPublicationsPage(query DatasetShardPublicationQuery, offset, limit int) ([]DatasetShardPublication, int, error) {
	if offset < 0 || limit <= 0 || limit > 1000 {
		return nil, 0, errors.New("invalid publication page bounds")
	}
	return s.listDatasetShardPublications(query, offset, limit)
}

func (s *FlatSQLStore) listDatasetShardPublications(query DatasetShardPublicationQuery, pageOffset, pageLimit int) ([]DatasetShardPublication, int, error) {
	query = normalizeDatasetShardPublicationQuery(query)
	if query.SchemaName == "" {
		return nil, 0, errors.New("schema name is required")
	}
	if query.QueryProfile == "" {
		return nil, 0, errors.New("query profile is required")
	}

	where := []string{`schema_name = ?`, `query_profile = ?`}
	args := []interface{}{query.SchemaName, query.QueryProfile}
	if query.ProviderID != "" {
		where = append(where, `provider_id = ?`)
		args = append(args, query.ProviderID)
	}
	if query.SourceName != "" {
		where = append(where, `source_name = ?`)
		args = append(args, query.SourceName)
	}
	if query.BatchID != "" {
		where = append(where, `batch_id = ?`)
		args = append(args, query.BatchID)
	}
	if query.Limit > 0 {
		where = append(where, `window_limit = ?`)
		args = append(args, query.Limit)
	}
	if query.RecordCount > 0 {
		where = append(where, `record_count = ?`)
		args = append(args, query.RecordCount)
	}

	if err := s.recoverDatasetShardEngineIfPoisoned(); err != nil {
		return nil, 0, fmt.Errorf("list dataset shard publications: %w", err)
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	total := 0
	pageSQL := ""
	if pageLimit > 0 {
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM sdn_dataset_shard_publications WHERE `+strings.Join(where, " AND "), args...).Scan(&total); err != nil {
			return nil, 0, fmt.Errorf("count dataset shard publications: %w", err)
		}
		pageSQL = ` LIMIT ? OFFSET ?`
		args = append(args, pageLimit, min(pageOffset, total))
	}
	rows, err := s.db.Query(`
		SELECT schema_name, provider_id, source_name, batch_id, query_profile,
		       window_offset, window_limit, record_count, byte_count,
		       shard_cid, index_cid, manifest_cid, pnm_cid,
		       shard_sha256, index_sha256, query_sha256, result_sha256,
		       feed_sequence, previous_head, feed_head, published_at, unavailable_since, publication_cutoff, publication_source_cutoff
		FROM sdn_dataset_shard_publications
		WHERE `+strings.Join(where, " AND ")+`
		ORDER BY feed_sequence ASC, window_offset ASC, published_at DESC
	`+pageSQL, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("list dataset shard publications: %w", err)
	}
	defer rows.Close()

	var publications []DatasetShardPublication
	for rows.Next() {
		pub, err := scanDatasetShardPublication(rows)
		if err != nil {
			return nil, 0, err
		}
		publications = append(publications, pub)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("list dataset shard publications rows: %w", err)
	}
	return publications, total, nil
}

// ListDatasetShardPublicationsForProfile lists EVERY publication row in a query
// profile in ONE read, ordered so that callers keep the per-schema ordering
// contract of ListDatasetShardPublications (feed_sequence, then window offset,
// newest publication first within a window).
//
// schemaName is optional: empty means every schema.
//
// This exists because channel DISCOVERY needs the whole table, and asking for it
// one schema at a time meant 206 engine round trips (one per supported schema)
// against a table that holds 28 rows in total on prod. Engine calls serialize on
// a single-threaded runtime, so that fan-out — not the row count and not the
// pin-ledger probe — is what made GET /api/v1/channels exceed 240 s
// (sdn-pin-ledger-probe-costs-76-seconds). One query answers the same question.
func (s *FlatSQLStore) ListDatasetShardPublicationsForProfile(queryProfile, schemaName string) ([]DatasetShardPublication, error) {
	if err := s.recoverDatasetShardEngineIfPoisoned(); err != nil {
		return nil, fmt.Errorf("list dataset shard publications for profile: %w", err)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.listDatasetShardPublicationsForProfileLocked(queryProfile, schemaName)
}

func (s *FlatSQLStore) listDatasetShardPublicationsForProfileLocked(queryProfile, schemaName string) ([]DatasetShardPublication, error) {
	queryProfile = strings.TrimSpace(queryProfile)
	if queryProfile == "" {
		return nil, errors.New("query profile is required")
	}
	where := []string{`query_profile = ?`}
	args := []interface{}{queryProfile}
	if schemaName = strings.TrimSpace(schemaName); schemaName != "" {
		where = append(where, `schema_name = ?`)
		args = append(args, schemaName)
	}

	rows, err := s.db.Query(`
		SELECT schema_name, provider_id, source_name, batch_id, query_profile,
		       window_offset, window_limit, record_count, byte_count,
		       shard_cid, index_cid, manifest_cid, pnm_cid,
		       shard_sha256, index_sha256, query_sha256, result_sha256,
		       feed_sequence, previous_head, feed_head, published_at, unavailable_since, publication_cutoff, publication_source_cutoff
		FROM sdn_dataset_shard_publications
		WHERE `+strings.Join(where, " AND ")+`
		ORDER BY schema_name ASC, feed_sequence ASC, window_offset ASC, published_at DESC
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("list dataset shard publications for profile: %w", err)
	}
	defer rows.Close()

	var publications []DatasetShardPublication
	for rows.Next() {
		pub, err := scanDatasetShardPublication(rows)
		if err != nil {
			return nil, err
		}
		publications = append(publications, pub)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list dataset shard publications for profile rows: %w", err)
	}
	return publications, nil
}

func (s *FlatSQLStore) DeleteDatasetShardPublicationsAtOrAfterOffset(query DatasetShardPublicationQuery, offset int) (int64, error) {
	if err := s.requireWritable("delete stale dataset shard publications"); err != nil {
		return 0, err
	}
	query = normalizeDatasetShardPublicationQuery(query)
	if query.SchemaName == "" {
		return 0, errors.New("schema name is required")
	}
	if query.QueryProfile == "" {
		return 0, errors.New("query profile is required")
	}
	if offset < 0 {
		return 0, errors.New("offset must be non-negative")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	deleted, err := s.applyDatasetShardPublicationDelete(query, offset)
	if err != nil {
		return 0, err
	}
	if deleted > 0 {
		deleteEvent := auxiliaryDatasetShardPublicationDelete{
			Query:  query,
			Offset: offset,
		}
		if err := s.appendAuxiliaryMetadata(auxiliaryMetadataEvent{
			Kind:                          auxiliaryEventDatasetShardPublicationDelete,
			DatasetShardPublicationDelete: &deleteEvent,
		}); err != nil {
			return deleted, fmt.Errorf("append dataset shard publication delete metadata: %w", err)
		}
	}
	return deleted, nil
}

func (s *FlatSQLStore) applyDatasetShardPublicationDelete(query DatasetShardPublicationQuery, offset int) (int64, error) {
	where := []string{`schema_name = ?`, `query_profile = ?`, `window_offset >= ?`}
	args := []interface{}{query.SchemaName, query.QueryProfile, offset}
	if query.ProviderID != "" {
		where = append(where, `provider_id = ?`)
		args = append(args, query.ProviderID)
	}
	if query.SourceName != "" {
		where = append(where, `source_name = ?`)
		args = append(args, query.SourceName)
	}
	if query.BatchID != "" {
		where = append(where, `batch_id = ?`)
		args = append(args, query.BatchID)
	}
	if query.Limit > 0 {
		where = append(where, `window_limit = ?`)
		args = append(args, query.Limit)
	}

	result, err := s.auxWrite().Exec(`
		DELETE FROM sdn_dataset_shard_publications
		WHERE `+strings.Join(where, " AND "), args...)
	if err != nil {
		return 0, fmt.Errorf("delete stale dataset shard publications: %w", err)
	}
	deleted, _ := result.RowsAffected()
	return deleted, nil
}

// DeleteDatasetShardPublication deletes ONE publication row, matched by its
// full key (schema, profile, provider, source, batch, offset, limit). Empty
// provider/source/batch match only rows stored with them empty. Publication
// retention uses it to stop advertising a window whose content it unpins.
func (s *FlatSQLStore) DeleteDatasetShardPublication(pub DatasetShardPublication) (bool, error) {
	if err := s.requireWritable("delete dataset shard publication"); err != nil {
		return false, err
	}
	pub = normalizeDatasetShardPublication(pub)
	if pub.SchemaName == "" {
		return false, errors.New("schema name is required")
	}
	if pub.QueryProfile == "" {
		return false, errors.New("query profile is required")
	}
	if pub.Offset < 0 || pub.Limit <= 0 {
		return false, errors.New("a positive window is required")
	}
	query := DatasetShardPublicationQuery{
		SchemaName:   pub.SchemaName,
		ProviderID:   pub.ProviderID,
		SourceName:   pub.SourceName,
		BatchID:      pub.BatchID,
		QueryProfile: pub.QueryProfile,
		Limit:        pub.Limit,
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	deleted, err := s.applyDatasetShardPublicationDeleteExact(query, pub.Offset)
	if err != nil {
		return false, err
	}
	if deleted == 0 {
		return false, nil
	}
	if err := s.appendAuxiliaryMetadata(auxiliaryMetadataEvent{
		Kind: auxiliaryEventDatasetShardPublicationDelete,
		DatasetShardPublicationDelete: &auxiliaryDatasetShardPublicationDelete{
			Query:  query,
			Offset: pub.Offset,
			Exact:  true,
		},
	}); err != nil {
		return true, fmt.Errorf("append dataset shard publication delete metadata: %w", err)
	}
	return true, nil
}

// retireDatasetShardPublication is DeleteDatasetShardPublication for
// publication retention: in the same transaction it removes the lane's
// unfinished mark of the row's shard CID (UpsertUnfinishedDatasetShardPublication)
// when no row of the lane with that shard CID is left, so a mark never
// outlives the rows it marks and never keeps a later row with the same
// shard CID from being adopted.
func (s *FlatSQLStore) retireDatasetShardPublication(lane DatasetPublicationLane, pub DatasetShardPublication) (bool, error) {
	if err := s.requireWritable("delete dataset shard publication"); err != nil {
		return false, err
	}
	lane = lane.normalized()
	pub = normalizeDatasetShardPublication(pub)
	if pub.SchemaName == "" {
		return false, errors.New("schema name is required")
	}
	if pub.QueryProfile == "" {
		return false, errors.New("query profile is required")
	}
	if pub.Offset < 0 || pub.Limit <= 0 {
		return false, errors.New("a positive window is required")
	}
	query := DatasetShardPublicationQuery{
		SchemaName:   pub.SchemaName,
		ProviderID:   pub.ProviderID,
		SourceName:   pub.SourceName,
		BatchID:      pub.BatchID,
		QueryProfile: pub.QueryProfile,
		Limit:        pub.Limit,
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return false, fmt.Errorf("begin retire dataset shard publication: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	deleted, err := applyDatasetShardPublicationDeleteExactWith(tx, query, pub.Offset)
	if err != nil {
		return false, err
	}
	if deleted == 0 {
		return false, nil
	}
	if shard := strings.TrimSpace(pub.ShardCID); shard != "" {
		if _, err := tx.Exec(`
			DELETE FROM sdn_dataset_publication_unfinished_windows
			WHERE schema_name = ? AND provider_id = ? AND source_name = ? AND shard_cid = ?
			  AND NOT EXISTS (
				SELECT 1 FROM sdn_dataset_shard_publications
				WHERE schema_name = ? AND provider_id = ? AND source_name = ? AND shard_cid = ?)`,
			lane.SchemaName, lane.ProviderID, lane.SourceName, shard,
			lane.SchemaName, lane.ProviderID, lane.SourceName, shard); err != nil {
			return false, fmt.Errorf("clear unfinished publication window %s: %w", shard, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit retire dataset shard publication: %w", err)
	}
	committed = true
	if err := s.appendAuxiliaryMetadata(auxiliaryMetadataEvent{
		Kind: auxiliaryEventDatasetShardPublicationDelete,
		DatasetShardPublicationDelete: &auxiliaryDatasetShardPublicationDelete{
			Query:  query,
			Offset: pub.Offset,
			Exact:  true,
		},
	}); err != nil {
		return true, fmt.Errorf("append dataset shard publication delete metadata: %w", err)
	}
	return true, nil
}

func (s *FlatSQLStore) applyDatasetShardPublicationDeleteExact(query DatasetShardPublicationQuery, offset int) (int64, error) {
	return applyDatasetShardPublicationDeleteExactWith(s.auxWrite(), query, offset)
}

func applyDatasetShardPublicationDeleteExactWith(w auxWriter, query DatasetShardPublicationQuery, offset int) (int64, error) {
	result, err := w.Exec(`
		DELETE FROM sdn_dataset_shard_publications
		WHERE schema_name = ? AND query_profile = ? AND provider_id = ? AND source_name = ?
		  AND batch_id = ? AND window_offset = ? AND window_limit = ?`,
		query.SchemaName, query.QueryProfile, query.ProviderID, query.SourceName,
		query.BatchID, offset, query.Limit)
	if err != nil {
		return 0, fmt.Errorf("delete dataset shard publication: %w", err)
	}
	deleted, _ := result.RowsAffected()
	return deleted, nil
}

// FindLargestDatasetShardPublicationLimit returns the largest published shard
// window for a dataset query. Manifest readers use this to follow the actual
// provider artifact layout instead of the caller's UI page size.
func (s *FlatSQLStore) FindLargestDatasetShardPublicationLimit(query DatasetShardPublicationQuery) (int, bool, error) {
	query = normalizeDatasetShardPublicationQuery(query)
	if query.SchemaName == "" {
		return 0, false, errors.New("schema name is required")
	}
	if query.QueryProfile == "" {
		return 0, false, errors.New("query profile is required")
	}

	where := []string{`schema_name = ?`, `query_profile = ?`}
	args := []interface{}{query.SchemaName, query.QueryProfile}
	if query.ProviderID != "" {
		where = append(where, `provider_id = ?`)
		args = append(args, query.ProviderID)
	}
	if query.SourceName != "" {
		where = append(where, `source_name = ?`)
		args = append(args, query.SourceName)
	}
	if query.BatchID != "" {
		where = append(where, `batch_id = ?`)
		args = append(args, query.BatchID)
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	var limit int
	err := s.db.QueryRow(`
		SELECT window_limit
		FROM sdn_dataset_shard_publications
		WHERE `+strings.Join(where, " AND ")+`
		ORDER BY window_limit DESC, published_at DESC
		LIMIT 1
	`, args...).Scan(&limit)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("find largest dataset shard publication limit: %w", err)
	}
	return limit, true, nil
}

func (s *FlatSQLStore) findDatasetShardPublicationLocked(query DatasetShardPublicationQuery) (DatasetShardPublication, error) {
	where := []string{`schema_name = ?`, `query_profile = ?`, `window_offset = ?`, `window_limit = ?`}
	args := []interface{}{query.SchemaName, query.QueryProfile, query.Offset, query.Limit}
	if query.ProviderID != "" {
		where = append(where, `provider_id = ?`)
		args = append(args, query.ProviderID)
	}
	if query.SourceName != "" {
		where = append(where, `source_name = ?`)
		args = append(args, query.SourceName)
	}
	if query.BatchID != "" {
		where = append(where, `batch_id = ?`)
		args = append(args, query.BatchID)
	}
	if query.RecordCount > 0 {
		where = append(where, `record_count = ?`)
		args = append(args, query.RecordCount)
	}

	row := s.db.QueryRow(`
		SELECT schema_name, provider_id, source_name, batch_id, query_profile,
		       window_offset, window_limit, record_count, byte_count,
		       shard_cid, index_cid, manifest_cid, pnm_cid,
		       shard_sha256, index_sha256, query_sha256, result_sha256,
		       feed_sequence, previous_head, feed_head, published_at, unavailable_since, publication_cutoff, publication_source_cutoff
		FROM sdn_dataset_shard_publications
		WHERE `+strings.Join(where, " AND ")+`
		ORDER BY published_at DESC
		LIMIT 1
	`, args...)
	return scanDatasetShardPublication(row)
}

func (s *FlatSQLStore) populateDatasetShardPublicationFeedMetadataLocked(pub *DatasetShardPublication) error {
	if pub == nil {
		return errors.New("dataset shard publication is required")
	}
	existing, err := s.findDatasetShardPublicationLocked(DatasetShardPublicationQuery{
		SchemaName:   pub.SchemaName,
		ProviderID:   pub.ProviderID,
		SourceName:   pub.SourceName,
		BatchID:      pub.BatchID,
		QueryProfile: pub.QueryProfile,
		Offset:       pub.Offset,
		Limit:        pub.Limit,
	})
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if pub.FeedSequence <= 0 && err == nil && existing.FeedSequence > 0 {
		pub.FeedSequence = existing.FeedSequence
	}
	if pub.PreviousHead == "" && err == nil && existing.PreviousHead != "" {
		pub.PreviousHead = existing.PreviousHead
	}
	if pub.FeedSequence <= 0 {
		previousSequence, previousHead, err := s.latestDatasetShardPublicationFeedLinkLocked(*pub)
		if err != nil {
			return err
		}
		pub.FeedSequence = previousSequence + 1
		if pub.PreviousHead == "" {
			pub.PreviousHead = previousHead
		}
	}
	pub.FeedHead = DatasetShardPublicationFeedHead(*pub)
	return nil
}

func (s *FlatSQLStore) latestDatasetShardPublicationFeedLinkLocked(pub DatasetShardPublication) (int64, string, error) {
	var sequence int64
	var head string
	err := s.db.QueryRow(`
		SELECT feed_sequence, feed_head
		FROM sdn_dataset_shard_publications
		WHERE schema_name = ?
		  AND provider_id = ?
		  AND source_name = ?
		  AND batch_id = ?
		  AND query_profile = ?
		  AND NOT (window_offset = ? AND window_limit = ?)
		ORDER BY feed_sequence DESC, window_offset DESC, published_at DESC
		LIMIT 1
	`, pub.SchemaName, pub.ProviderID, pub.SourceName, pub.BatchID, pub.QueryProfile, pub.Offset, pub.Limit).Scan(&sequence, &head)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", nil
	}
	if err != nil {
		return 0, "", fmt.Errorf("find previous dataset shard feed link: %w", err)
	}
	return sequence, head, nil
}

func DatasetShardPublicationFeedHead(pub DatasetShardPublication) string {
	hash := sha256.New()
	_, _ = fmt.Fprintf(
		hash,
		"sdn-dataset-feed-entry-v1\x00%s\x00%s\x00%s\x00%s\x00%s\x00%d\x00%s\n",
		pub.SchemaName,
		pub.ProviderID,
		pub.SourceName,
		pub.BatchID,
		pub.QueryProfile,
		pub.FeedSequence,
		pub.PreviousHead,
	)
	_, _ = fmt.Fprintf(
		hash,
		"%d\x00%d\x00%d\x00%d\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%d\n",
		pub.Offset,
		pub.Limit,
		pub.RecordCount,
		pub.ByteCount,
		pub.ShardCID,
		pub.IndexCID,
		pub.ManifestCID,
		pub.PNMCID,
		pub.ShardSHA256,
		pub.IndexSHA256,
		pub.QuerySHA256,
		pub.ResultSHA256,
		pub.PublishedAt.UTC().Unix(),
	)
	return hex.EncodeToString(hash.Sum(nil))
}

type datasetShardPublicationScanner interface {
	Scan(dest ...interface{}) error
}

func scanDatasetShardPublication(scanner datasetShardPublicationScanner) (DatasetShardPublication, error) {
	var pub DatasetShardPublication
	var publishedAt int64
	if err := scanner.Scan(
		&pub.SchemaName,
		&pub.ProviderID,
		&pub.SourceName,
		&pub.BatchID,
		&pub.QueryProfile,
		&pub.Offset,
		&pub.Limit,
		&pub.RecordCount,
		&pub.ByteCount,
		&pub.ShardCID,
		&pub.IndexCID,
		&pub.ManifestCID,
		&pub.PNMCID,
		&pub.ShardSHA256,
		&pub.IndexSHA256,
		&pub.QuerySHA256,
		&pub.ResultSHA256,
		&pub.FeedSequence,
		&pub.PreviousHead,
		&pub.FeedHead,
		&publishedAt,
		&pub.UnavailableSince,
		&pub.PublicationCutoff,
		&pub.PublicationSourceCutoff,
	); err != nil {
		return DatasetShardPublication{}, err
	}
	pub.PublishedAt = time.Unix(publishedAt, 0).UTC()
	return pub, nil
}

func normalizeDatasetShardPublication(pub DatasetShardPublication) DatasetShardPublication {
	pub.SchemaName = strings.TrimSpace(pub.SchemaName)
	pub.ProviderID = strings.TrimSpace(pub.ProviderID)
	pub.SourceName = strings.TrimSpace(pub.SourceName)
	pub.BatchID = strings.TrimSpace(pub.BatchID)
	pub.QueryProfile = strings.TrimSpace(pub.QueryProfile)
	pub.ShardCID = strings.TrimSpace(pub.ShardCID)
	pub.IndexCID = strings.TrimSpace(pub.IndexCID)
	pub.ManifestCID = strings.TrimSpace(pub.ManifestCID)
	pub.PNMCID = strings.TrimSpace(pub.PNMCID)
	pub.ShardSHA256 = strings.TrimSpace(pub.ShardSHA256)
	pub.IndexSHA256 = strings.TrimSpace(pub.IndexSHA256)
	pub.QuerySHA256 = strings.TrimSpace(pub.QuerySHA256)
	pub.ResultSHA256 = strings.TrimSpace(pub.ResultSHA256)
	pub.PreviousHead = strings.TrimSpace(pub.PreviousHead)
	pub.FeedHead = strings.TrimSpace(pub.FeedHead)
	return pub
}

func normalizeDatasetShardPublicationQuery(query DatasetShardPublicationQuery) DatasetShardPublicationQuery {
	query.SchemaName = strings.TrimSpace(query.SchemaName)
	query.ProviderID = strings.TrimSpace(query.ProviderID)
	query.SourceName = strings.TrimSpace(query.SourceName)
	query.BatchID = strings.TrimSpace(query.BatchID)
	query.QueryProfile = strings.TrimSpace(query.QueryProfile)
	return query
}

func datasetPublicationPathComponent(value string) string {
	value = strings.TrimSpace(value)
	value = strings.TrimSuffix(value, ".fbs")
	replacer := strings.NewReplacer("/", "-", "\\", "-", ":", "-", " ", "-")
	value = replacer.Replace(value)
	if value == "" {
		return "dataset"
	}
	return value
}
