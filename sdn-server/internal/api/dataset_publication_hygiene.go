package api

// dataset_publication_hygiene.go — what happens after a dataset publication
// succeeds (graph: sdn-publication-hygiene-20260928):
//
//   - the publication is recorded as a SERIES of its lane (schema, provider,
//     source) together with the set fingerprint it exported, which is how
//     auto-publish recognizes an unchanged set and does nothing;
//   - retention keeps the newest publishing.retention.keep_series series of the
//     lane and releases the rest (storage/dataset_publication_series.go): kubo
//     unpins, advertised rows, shard/index/DPM files, staged CAR bundles;
//   - a lane named in publishing.ipns_pointers gets an IPNS record pointing at
//     its current DPM, published through the Kubo RPC (name/publish) — Kubo
//     itself is untouched, this is the SDN layer calling its API.
//
// The series record is the durable completion marker. Its failure is returned
// to the publisher even though individual shards may already be announced.
// Retention and pointer maintenance remain independent of that marker.

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/config"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
)

// publicationFileSweepMargin covers file-system timestamp granularity: a file
// is kept when written up to this long before the sweep's cutoff.
const publicationFileSweepMargin = 2 * time.Second

// datastorePublicationsDir is the directory under the publication output
// directory that holds each registered datastore's publications, one
// subdirectory per datastore key: their rows live in that datastore, so a
// sweep of the node's own schema directories, which reads the node store's
// rows, never sees them.
const datastorePublicationsDir = "datastores"

// sweepPublicationFiles removes the schema's shard, index and staged CAR
// files that no publication row names (the files of publications that never
// completed, cut, failed or stopped with the process, and of retired ones),
// and the temporary files of writes that never completed. It keeps every
// file written since the oldest other running publication started, whatever
// its schema (a full-catalog CAT publication writes OCM files; a datastore
// publication's schema is known only once it runs), and since the sweep
// began: they may belong to a publication whose row is not written yet. An
// export reusing an existing file refreshes its time (storage
// touchReusedExportFile), and a sweep never runs while an export writes
// (publicationRuns.files), so a reused file is never taken for an old one.
//
// wait false skips the sweep when an export is writing (the next completed
// publication sweeps); the sweep at start waits.
func (s *ConcreteDatasetPublicationService) sweepPublicationFiles(schema string, self *publicationRun, wait bool) {
	if s == nil || s.store == nil || s.outputDir == "" {
		return
	}
	if s.runs != nil {
		if wait {
			s.runs.files.Lock()
		} else if !s.runs.files.TryLock() {
			log.Infof("publication files %s: not swept, an export is writing", schema)
			return
		}
		defer s.runs.files.Unlock()
	}
	now := s.now()
	cutoff := now
	if oldest := s.runs.oldestStart(self); !oldest.IsZero() && oldest.Before(cutoff) {
		cutoff = oldest
	}
	sweep, err := s.store.SweepDatasetPublicationFiles(s.outputDir, schema, now.Sub(cutoff)+publicationFileSweepMargin, now, s.runs.keptFiles())
	if err != nil {
		log.Warnf("sweep %s publication files: %v", schema, err)
		return
	}
	if sweep.NoRows {
		log.Warnf("publication files %s: the store has no publication row of the schema; its shard and index files are kept", schema)
	}
	if sweep.FilesRemoved > 0 {
		log.Infof("publication files %s: removed %d unreferenced file(s), %d bytes", schema, sweep.FilesRemoved, sweep.BytesRemoved)
	}
}

// SweepPublicationFiles runs sweepPublicationFiles over every schema
// directory under the publication output directory and sweeps duplicate staged
// manifests: at start, it removes what publications that did not complete
// before the process stopped left and reclaims any local shard/index/manifest
// copies already held in full by Kubo (stack #3251).
func (s *ConcreteDatasetPublicationService) SweepPublicationFiles() {
	if s == nil || s.outputDir == "" {
		return
	}
	entries, err := os.ReadDir(s.outputDir)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Warnf("sweep publication files: %v", err)
		}
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() || entry.Name() == datastorePublicationsDir {
			continue
		}
		schema := entry.Name() + ".fbs"
		if sds.ValidateSchemaName(schema) != nil || safeDatasetPathComponent(schema) != entry.Name() {
			continue
		}
		s.sweepPublicationFiles(schema, nil, true)
	}
	s.sweepPublicationManifestFiles(nil, true)
}

func (s *ConcreteDatasetPublicationService) sweepPublicationManifestFiles(self *publicationRun, wait bool) {
	if s == nil || s.store == nil || s.outputDir == "" {
		return
	}
	if s.runs != nil {
		if wait {
			s.runs.files.Lock()
		} else if !s.runs.files.TryLock() {
			return
		}
		defer s.runs.files.Unlock()
	}
	now := s.now()
	cutoff := now
	if oldest := s.runs.oldestStart(self); !oldest.IsZero() && oldest.Before(cutoff) {
		cutoff = oldest
	}
	sweep, err := s.store.SweepDatasetPublicationManifestFiles(s.outputDir, now.Sub(cutoff)+publicationFileSweepMargin, now, s.runs.keptFiles())
	if err != nil {
		log.Warnf("sweep publication manifest files: %v", err)
		return
	}
	if sweep.FilesRemoved > 0 {
		log.Infof("publication files manifests: removed %d staged file(s), %d bytes", sweep.FilesRemoved, sweep.BytesRemoved)
	}
}

// ipnsPointerPublishTimeout bounds one pointer publish: the name/publish call
// when no delegated publisher is configured (an online Kubo puts the record
// into the DHT before it answers), else reading the signed record back and
// sending it to the publishers.
const ipnsPointerPublishTimeout = 3 * time.Minute

// ipnsPointerDHTTimeout bounds Kubo's own DHT put when delegated publishers
// carry the record: it runs on after the pointer is published, and only its
// outcome is logged.
const ipnsPointerDHTTimeout = 15 * time.Minute

// ipnsLocalRecordPoll is how often the node looks for the record Kubo signed.
const ipnsLocalRecordPoll = 250 * time.Millisecond

type publicationHygiene struct {
	mu        sync.Mutex
	lanes     map[string]chan struct{}
	retention config.PublicationRetentionConfig
	pointers  []config.IPNSPointerConfig
	ipns      *ipnsPointerWorker
}

func newPublicationHygiene() *publicationHygiene {
	return &publicationHygiene{
		lanes:     make(map[string]chan struct{}),
		retention: config.PublicationRetentionConfig{KeepSeries: config.DefaultPublicationRetentionKeepSeries},
		ipns:      newIPNSPointerWorker(),
	}
}

// SetPublicationPolicy installs publishing.retention and
// publishing.ipns_pointers. Without it the service keeps the default series
// count and publishes no IPNS pointer.
func (s *ConcreteDatasetPublicationService) SetPublicationPolicy(retention config.PublicationRetentionConfig, pointers []config.IPNSPointerConfig) {
	if s == nil || s.hygiene == nil {
		return
	}
	s.hygiene.mu.Lock()
	defer s.hygiene.mu.Unlock()
	s.hygiene.retention = retention
	s.hygiene.pointers = append([]config.IPNSPointerConfig(nil), pointers...)
}

// lockLane waits until no other publication of the lane holds it, then holds
// it until the returned func is called. It gives up when ctx ends or after
// storage.DatasetPublicationLaneWait.
func (h *publicationHygiene) lockLane(ctx context.Context, schema, providerID, sourceName string) (func(), error) {
	if h == nil {
		return func() {}, nil
	}
	key := strings.Join([]string{normalizeDatasetPublicationSchema(schema), strings.TrimSpace(providerID), strings.TrimSpace(sourceName)}, "\x00")
	h.mu.Lock()
	lane := h.lanes[key]
	if lane == nil {
		lane = make(chan struct{}, 1)
		h.lanes[key] = lane
	}
	h.mu.Unlock()
	release := func() { <-lane }
	select {
	case lane <- struct{}{}:
		return release, nil
	default:
	}
	wait := time.NewTimer(storage.DatasetPublicationLaneWait)
	defer wait.Stop()
	select {
	case lane <- struct{}{}:
		return release, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("waiting for the running publication of lane %s %s/%s: %w", schema, providerID, sourceName, context.Cause(ctx))
	case <-wait.C:
		return nil, fmt.Errorf("the running publication of lane %s %s/%s held it for more than %s", schema, providerID, sourceName, storage.DatasetPublicationLaneWait)
	}
}

// holdLane is lockLane for a publication: once it holds the lane, the
// returned context ends after deadline. The returned func releases both.
func (h *publicationHygiene) holdLane(ctx context.Context, deadline time.Duration, schema, providerID, sourceName string) (context.Context, func(), error) {
	unlock, err := h.lockLane(ctx, schema, providerID, sourceName)
	if err != nil {
		return ctx, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, deadline)
	return ctx, func() {
		cancel()
		unlock()
	}, nil
}

func (h *publicationHygiene) policy() (config.PublicationRetentionConfig, []config.IPNSPointerConfig) {
	if h == nil {
		return config.PublicationRetentionConfig{}, nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.retention, h.pointers
}

// snapshotGuardRefusal is the snapshot guard (publishing.retention.lanes[]
// .min_record_ratio, .min_records, .max_record_ratio): it refuses a batch of
// a snapshot lane that holds fewer records than the floor (min_records or
// min_record_ratio x the newest published series from another batch) or more
// records than the ceiling (max_record_ratio x the newest published series of
// the lane, including an earlier publication of the same batch_id). Nil when
// the lane has no guard, has no earlier series for ratio checks, or the batch
// is within bounds. Refused batches record no series, so the comparison is
// always against the last batch that WAS published.
func (s *ConcreteDatasetPublicationService) snapshotGuardRefusal(ctx context.Context, store *storage.FlatSQLStore, schema string, req DatasetPublicationRequest) error {
	retention, _ := s.hygiene.policy()
	minRatio, maxRatio, minRecords := retention.SnapshotBoundsFor(schema, req.ProviderID, req.SourceName)
	if (minRatio <= 0 && maxRatio <= 0 && minRecords <= 0) || store == nil {
		return nil
	}
	// The batch's size: the journal selection's count when the store keeps
	// a publication journal for the lane, else the batch's tagged records,
	// read a page at a time from the batch's newest record down. One window
	// over the lane walked every batch's rows of its feed file: host-02's
	// celestrak-gp guard examined 17 million rows for 33,071 records and held
	// the engine 6 minutes (stack #3148).
	var count int
	var err error
	if s.selection != nil {
		_, count = s.selection.Fingerprint()
	} else if _, count, err = store.PagedDatasetPublicationSetFingerprintContext(ctx, schema, req.ProviderID, req.SourceName, req.BatchID); err != nil {
		log.Warnf("snapshot guard %s %s/%s batch %q: cannot count the batch (%v); guard skipped", schema, req.ProviderID, req.SourceName, req.BatchID, err)
		return nil
	}
	var series []storage.DatasetPublicationSeries
	if minRatio > 0 || maxRatio > 0 {
		lane := storage.DatasetPublicationLane{SchemaName: schema, ProviderID: req.ProviderID, SourceName: req.SourceName}
		series, err = store.ListDatasetPublicationSeries(lane)
		if err != nil {
			// The ratios cannot be measured on a read error: publish as before
			// (or hold to min_records) rather than stall the lane, and say so.
			log.Warnf("snapshot guard %s %s/%s batch %q: cannot read published series (%v); ratios skipped", schema, req.ProviderID, req.SourceName, req.BatchID, err)
		}
	}
	// The floor: min_records, raised to min_record_ratio x the newest series
	// the lane published from another batch when that is higher.
	floor := minRecords
	basis := fmt.Sprintf("min_records %d", minRecords)
	keeps := "the lane keeps advertising the series it had"
	if minRatio > 0 {
		for _, previous := range series { // newest first
			if previous.BatchID == req.BatchID || previous.RecordCount <= 0 {
				continue
			}
			if byRatio := int(float64(previous.RecordCount)*minRatio + 0.999999); byRatio > floor {
				floor = byRatio
				basis = fmt.Sprintf("%.2f x %d, the series published %s from batch %q", minRatio, previous.RecordCount, previous.PublishedAt.Format(time.RFC3339), previous.BatchID)
				keeps = "the lane keeps advertising that series"
			}
			break
		}
	}
	if count < floor {
		refusal := fmt.Errorf("snapshot batch %q of %s %s/%s holds %d records, under %d (%s): REFUSED, %s; if the source really shrank, lower or remove min_record_ratio / min_records for this lane",
			req.BatchID, schema, req.ProviderID, req.SourceName, count, floor, basis, keeps)
		log.Warnf("snapshot guard: %v", refusal)
		return refusal
	}
	// The ceiling: max_record_ratio x the newest published series of the lane
	// (including an earlier publication of the same batch_id, so a parser
	// upgrade or re-ingest doubling an existing batch under the same batch_id
	// is refused even when keep_series is 1).
	if maxRatio > 0 {
		for _, previous := range series { // newest first
			if previous.RecordCount <= 0 {
				continue
			}
			ceiling := int(float64(previous.RecordCount)*maxRatio + 1e-9)
			if count > ceiling {
				refusal := fmt.Errorf("snapshot batch %q of %s %s/%s holds %d records, over %d (%.2f x %d, the series published %s from batch %q): REFUSED, the lane keeps advertising that series; if the source really grew, raise or remove max_record_ratio for this lane",
					req.BatchID, schema, req.ProviderID, req.SourceName, count, ceiling, maxRatio, previous.RecordCount, previous.PublishedAt.Format(time.RFC3339), previous.BatchID)
				log.Warnf("snapshot guard: %v", refusal)
				return refusal
			}
			break
		}
	}
	return nil
}

// publicationFingerprint is the set the request would export, taken before
// the export starts; "" when the request is not scoped to one lane.
func (s *ConcreteDatasetPublicationService) publicationFingerprint(req DatasetPublicationRequest, schema string) string {
	if s == nil || s.store == nil || strings.TrimSpace(req.DatastoreKey) != "" || req.Limit > 0 {
		return ""
	}
	if strings.TrimSpace(req.ProviderID) == "" || strings.TrimSpace(req.SourceName) == "" {
		return ""
	}
	if s.selection != nil {
		h, _ := s.selection.Fingerprint()
		return h
	}
	started := time.Now()
	fingerprint, count, err := s.store.PagedDatasetPublicationSetFingerprint(schema, req.ProviderID, req.SourceName, req.BatchID)
	if err != nil {
		log.Warnf("publication fingerprint %s %s/%s: %v", schema, req.ProviderID, req.SourceName, err)
		return ""
	}
	log.Infof("publication fingerprint %s %s/%s/%s: %s over %d records in %s", schema, req.ProviderID, req.SourceName, req.BatchID,
		fingerprint, count, time.Since(started).Round(time.Millisecond))
	return fingerprint
}

// planAndFingerprintPublication is publicationFingerprint that also captures
// the exact pre-pagination selectionTotal (and, on a format-4 store, keeps the
// lane's publication plan s.plan for the series to read its windows from).
func (s *ConcreteDatasetPublicationService) planAndFingerprintPublication(ctx context.Context, req DatasetPublicationRequest, schema string) string {
	if s == nil || s.store == nil || strings.TrimSpace(req.DatastoreKey) != "" {
		return s.publicationFingerprint(req, schema)
	}
	if s.selection != nil {
		h, count := s.selection.Fingerprint()
		s.selectionTotal = count
		s.selectionTotalSet = true
		if req.Limit > 0 {
			return ""
		}
		return h
	}
	if strings.TrimSpace(req.ProviderID) == "" || strings.TrimSpace(req.SourceName) == "" {
		return s.publicationFingerprint(req, schema)
	}
	started := time.Now()
	if req.Limit <= 0 {
		plan, err := s.store.PlanDatasetPublication(ctx, schema, req.ProviderID, req.SourceName, req.BatchID)
		if err != nil {
			log.Warnf("publication fingerprint %s %s/%s: %v", schema, req.ProviderID, req.SourceName, err)
			return ""
		}
		if plan != nil {
			s.plan = plan
			fingerprint, count := plan.Fingerprint()
			s.selectionTotal = count
			s.selectionTotalSet = true
			log.Infof("publication fingerprint %s %s/%s/%s: %s over %d records in %s", schema, req.ProviderID, req.SourceName, req.BatchID,
				fingerprint, count, time.Since(started).Round(time.Millisecond))
			return fingerprint
		}
	}
	fingerprint, count, err := s.store.PagedDatasetPublicationSetFingerprintContext(ctx, schema, req.ProviderID, req.SourceName, req.BatchID)
	if err != nil {
		log.Warnf("publication fingerprint %s %s/%s: %v", schema, req.ProviderID, req.SourceName, err)
		return ""
	}
	s.selectionTotal = count
	s.selectionTotalSet = true
	log.Infof("publication fingerprint %s %s/%s/%s: %s over %d records in %s", schema, req.ProviderID, req.SourceName, req.BatchID,
		fingerprint, count, time.Since(started).Round(time.Millisecond))
	if req.Limit > 0 {
		return ""
	}
	return fingerprint
}

// DatasetPublicationUnchanged reports whether the set a request would export
// is exactly the set its lane's newest publication of the same scope already
// exported. Auto-publish skips such a request: republishing it would export,
// pin and announce what the network already has.
func (s *ConcreteDatasetPublicationService) DatasetPublicationUnchanged(ctx context.Context, req DatasetPublicationRequest) (bool, error) {
	if s == nil || s.store == nil {
		return false, nil
	}
	schema := normalizeDatasetPublicationSchema(req.Schema)
	if s.store.PublicationBatchComplete(schema, req.ProviderID, req.SourceName, req.BatchID) {
		return true, nil
	}
	selection, selectErr := s.store.SelectPublication(schema, req.ProviderID, req.SourceName, req.BatchID)
	defer selection.Close()
	if selectErr != nil {
		return false, selectErr
	}
	current := ""
	if selection != nil {
		current, _ = selection.Fingerprint()
	} else {
		current = s.publicationFingerprint(req, schema)
	}
	if current == "" {
		return false, nil
	}
	latest, ok, err := s.store.LatestDatasetPublicationSeries(storage.DatasetPublicationLane{
		SchemaName: schema,
		ProviderID: req.ProviderID,
		SourceName: req.SourceName,
	}, req.BatchID)
	if err != nil || !ok {
		return false, err
	}
	unchanged := latest.Fingerprint != "" && latest.Fingerprint == current
	if unchanged && selection != nil {
		if err := s.store.CompletePublication(selection); err != nil {
			return false, err
		}
	}
	return unchanged, nil
}

// afterPublication records the series, applies retention and queues the IPNS
// pointer. The publication is complete only once its series record is durable.
func (s *ConcreteDatasetPublicationService) afterPublication(ctx context.Context, req DatasetPublicationRequest, schema string, result *DatasetPublicationResult, carCIDs []string, fingerprint string, startedAt time.Time) error {
	if s == nil || s.store == nil || result == nil {
		return fmt.Errorf("cannot record publication completion without a store and result")
	}
	// A partial head request (explicit Limit smaller than the full selection)
	// stays published as its own signed page with the true total count, without
	// falsely marking the full batch series complete or retiring prior series.
	if req.Limit > 0 && s.selectionTotalSet && result.RecordCount < s.selectionTotal {
		return nil
	}
	retention, pointers := s.hygiene.policy()
	lane := storage.DatasetPublicationLane{SchemaName: schema, ProviderID: req.ProviderID, SourceName: req.SourceName}

	parts := result.Publications
	if len(parts) == 0 {
		parts = []DatasetPublicationResult{*result}
	}
	series := storage.DatasetPublicationSeries{
		SchemaName:  schema,
		ProviderID:  req.ProviderID,
		SourceName:  req.SourceName,
		BatchID:     req.BatchID,
		RecordCount: result.RecordCount,
		ManifestCID: result.ManifestCID,
		Fingerprint: fingerprint,
		PublishedAt: startedAt,
	}
	windows := make([]storage.DatasetShardPublication, len(parts))
	for i, part := range parts {
		windows[i] = storage.DatasetShardPublication{RecordCount: part.RecordCount, ShardCID: part.ShardCID, IndexCID: part.IndexCID, ManifestCID: part.ManifestCID}
	}
	series.BindWindows(windows)
	for _, carCID := range carCIDs {
		series.Members = append(series.Members, storage.DatasetPublicationSeriesMember{CID: carCID, Role: storage.PinLedgerRoleShardGroupCAR})
	}

	if err := s.store.RecordDatasetPublicationSeries(series, s.providerPeerID); err != nil {
		return fmt.Errorf("record publication completion: %w", err)
	} else if keep, snapshots := retention.PolicyFor(schema, req.ProviderID, req.SourceName); keep > 0 {
		policy := storage.DatasetPublicationRetentionPolicy{KeepSeries: keep, SnapshotBatches: snapshots}
		if _, err := s.applyPublicationRetention(ctx, lane, policy); err != nil {
			log.Warnf("publication retention %s %s/%s: %v", schema, req.ProviderID, req.SourceName, err)
		}
	}
	if err := s.store.CompletePublication(s.selection); err != nil {
		return fmt.Errorf("retain publication completion: %w", err)
	}
	s.releaseRedundantShardGroupCARs(ctx, lane)
	s.sweepPublicationFiles(schema, runOf(ctx), false)
	s.sweepPublicationManifestFiles(runOf(ctx), false)

	for _, pointer := range pointers {
		if !config.PublishingLaneMatches(pointer.Schema, pointer.ProviderID, pointer.SourceName, schema, req.ProviderID, req.SourceName) {
			continue
		}
		if strings.TrimSpace(result.ManifestCID) == "" || s.ipfsAPIURL == "" {
			continue
		}
		s.hygiene.ipns.enqueue(ipnsPointerJob{
			APIURL:         s.ipfsAPIURL,
			Key:            strings.TrimSpace(pointer.Key),
			Path:           "/ipfs/" + strings.TrimSpace(result.ManifestCID),
			Lifetime:       pointer.Lifetime,
			TTL:            pointer.TTL,
			Lane:           schema + " " + req.ProviderID + "/" + req.SourceName,
			Publishers:     append([]string(nil), pointer.DelegatedPublishers...),
			RepublishEvery: pointer.RepublishEvery,
		})
	}
	return nil
}

// redundantShardGroupCARs lists a lane's verified one-shard CAR bundles in
// every batch. recordShardGroupCARBundle releases those of the scope it
// publishes, but a lane whose batches are parts (TBS chunks) never republishes
// an old part, so its bundles are found here.
func (s *ConcreteDatasetPublicationService) redundantShardGroupCARs(lane storage.DatasetPublicationLane) ([]storage.PinLedgerEntry, error) {
	entries, err := s.store.ListPinLedgerEntries(storage.PinLedgerQuery{
		SchemaName:        lane.SchemaName,
		ProviderPeerID:    s.providerPeerID,
		ProviderID:        lane.ProviderID,
		SourceName:        lane.SourceName,
		Role:              storage.PinLedgerRoleShardGroupCAR,
		VerificationState: "verified",
	})
	if err != nil {
		return nil, fmt.Errorf("list shard-group CAR bundles: %w", err)
	}
	// A bundle recorded without a segment range covers its whole scope; it is
	// one shard only when the scope advertises one window.
	scopeSegments := map[string]int{}
	segmentsOf := func(entry storage.PinLedgerEntry) (int, error) {
		key := strings.Join([]string{entry.ProviderID, entry.SourceName, entry.BatchID, entry.QueryProfile}, "\x00")
		if count, ok := scopeSegments[key]; ok {
			return count, nil
		}
		rows, err := s.store.ListDatasetShardPublications(storage.DatasetShardPublicationQuery{
			SchemaName:   entry.SchemaName,
			ProviderID:   entry.ProviderID,
			SourceName:   entry.SourceName,
			BatchID:      entry.BatchID,
			QueryProfile: entry.QueryProfile,
		})
		if err != nil {
			return 0, err
		}
		count := 0
		for _, row := range rows {
			// The listing narrows by non-empty fields only; the scope is exact.
			if row.ProviderID == entry.ProviderID && row.SourceName == entry.SourceName && row.BatchID == entry.BatchID {
				count++
			}
		}
		scopeSegments[key] = count
		return count, nil
	}
	var redundant []storage.PinLedgerEntry
	for _, entry := range entries {
		if entry.CID == "" || entry.SegmentCount > 1 {
			continue
		}
		segments := 1
		if entry.SegmentCount <= 0 {
			if segments, err = segmentsOf(entry); err != nil {
				return nil, fmt.Errorf("count scope windows of CAR bundle %s: %w", entry.CID, err)
			}
		}
		if storage.ShardGroupCARCoversOneSegment(entry, segments) {
			redundant = append(redundant, entry)
		}
	}
	return redundant, nil
}

// releaseRedundantShardGroupCARs releases every one-shard CAR bundle of a
// lane. It never fails a publication; what it could not release is retried
// after the lane's next one.
func (s *ConcreteDatasetPublicationService) releaseRedundantShardGroupCARs(ctx context.Context, lane storage.DatasetPublicationLane) (released int, bytes int64) {
	if s == nil || s.store == nil || s.ipfsAPIURL == "" {
		return 0, 0
	}
	redundant, err := s.redundantShardGroupCARs(lane)
	if err != nil {
		log.Warnf("one-shard CAR bundles %s %s/%s: %v", lane.SchemaName, lane.ProviderID, lane.SourceName, err)
		return 0, 0
	}
	for _, entry := range redundant {
		freed, err := s.releaseRedundantShardGroupCAR(ctx, entry)
		if err != nil {
			log.Warnf("%v (retried after the lane's next publication)", err)
			continue
		}
		released++
		bytes += freed
	}
	if released > 0 {
		log.Infof("one-shard CAR bundles %s %s/%s: released %d (%d bytes)", lane.SchemaName, lane.ProviderID, lane.SourceName, released, bytes)
	}
	return released, bytes
}

// applyPublicationRetention runs one retention pass over a lane of this node's
// own publications.
func (s *ConcreteDatasetPublicationService) applyPublicationRetention(ctx context.Context, lane storage.DatasetPublicationLane, policy storage.DatasetPublicationRetentionPolicy) (storage.DatasetPublicationRetentionResult, error) {
	plan, err := s.store.PlanDatasetPublicationRetention(lane, s.providerPeerID, policy)
	if err != nil {
		return storage.DatasetPublicationRetentionResult{}, err
	}
	return s.executePublicationRetention(ctx, lane, plan)
}

// executePublicationRetention unpins a plan's CIDs and records the outcome.
func (s *ConcreteDatasetPublicationService) executePublicationRetention(ctx context.Context, lane storage.DatasetPublicationLane, plan storage.DatasetPublicationRetentionPlan) (storage.DatasetPublicationRetentionResult, error) {
	if len(plan.Unpin) == 0 && len(plan.Shared) == 0 && len(plan.RetireRows) == 0 && len(plan.RetiredSeries) == 0 {
		return storage.DatasetPublicationRetentionResult{Lane: plan.Lane, KeptSeries: len(plan.KeptSeries)}, nil
	}
	unpinned := make(map[string]bool, len(plan.Unpin))
	for _, entry := range plan.Unpin {
		if err := s.lanePins(entry.SchemaName, entry.ProviderID, entry.SourceName).Unpin(ctx, entry.CID); err != nil {
			log.Warnf("publication retention %s: unpin %s %s: %v (retried next pass)", lane.SchemaName, entry.Role, entry.CID, err)
			continue
		}
		unpinned[entry.CID] = true
	}
	result, err := s.store.ApplyDatasetPublicationRetention(plan, s.providerPeerID, unpinned, s.outputDir, s.now())
	if err != nil {
		return result, err
	}
	log.Infof("publication retention %s %s/%s: kept %d series, retired %d; unpinned %d CIDs (%d bytes, %d failed, %d shared kept pinned); %d rows retired; %d files removed (%d bytes)",
		lane.SchemaName, lane.ProviderID, lane.SourceName, result.KeptSeries, result.RetiredSeries,
		result.Unpinned, result.UnpinnedBytes, result.UnpinFailed, result.SharedRetained, result.RowsDeleted,
		result.FilesRemoved, result.BytesRemoved)
	return result, nil
}

// DatasetPublicationRetentionRequest is the body of the loopback admin route
// POST /api/v1/admin/dataset-updates/retention: one lane of this node's own
// publications, dry run unless Apply. KeepSeries/SnapshotBatches override the
// configured policy for this pass only.
type DatasetPublicationRetentionRequest struct {
	Schema          string `json:"schema"`
	ProviderID      string `json:"providerId"`
	SourceName      string `json:"sourceName"`
	KeepSeries      *int   `json:"keepSeries,omitempty"`
	SnapshotBatches *bool  `json:"snapshotBatches,omitempty"`
	Apply           bool   `json:"apply,omitempty"`
}

// DatasetPublicationRetentionPin is one CID a pass releases.
type DatasetPublicationRetentionPin struct {
	CID     string `json:"cid"`
	Role    string `json:"role"`
	BatchID string `json:"batchId"`
	Bytes   int64  `json:"bytes"`
}

// DatasetPublicationRetentionRow is one advertised window a pass retires.
type DatasetPublicationRetentionRow struct {
	BatchID  string `json:"batchId"`
	Offset   int    `json:"offset"`
	Limit    int    `json:"limit"`
	Records  int    `json:"records"`
	ShardCID string `json:"shardCid"`
}

// DatasetPublicationRetentionReport is the plan (and, applied, the outcome).
type DatasetPublicationRetentionReport struct {
	Schema          string                                     `json:"schema"`
	ProviderID      string                                     `json:"providerId"`
	SourceName      string                                     `json:"sourceName"`
	KeepSeries      int                                        `json:"keepSeries"`
	SnapshotBatches bool                                       `json:"snapshotBatches"`
	Applied         bool                                       `json:"applied"`
	AdoptedSeries   int                                        `json:"adoptedSeries"`
	KeptSeries      []string                                   `json:"keptSeries"`
	RetiredSeries   []string                                   `json:"retiredSeries"`
	Unpin           []DatasetPublicationRetentionPin           `json:"unpin"`
	UnpinBytes      int64                                      `json:"unpinBytes"`
	SharedKept      []DatasetPublicationRetentionPin           `json:"sharedKeptPinned"`
	RetireRows      []DatasetPublicationRetentionRow           `json:"retireRows"`
	Result          *storage.DatasetPublicationRetentionResult `json:"result,omitempty"`
	// RedundantCARs are the lane's one-shard CAR bundles: a second copy of a
	// shard's bytes, released whatever the series policy keeps.
	RedundantCARs         []DatasetPublicationRetentionPin `json:"redundantCars"`
	RedundantCARBytes     int64                            `json:"redundantCarBytes"`
	RedundantCARsReleased int                              `json:"redundantCarsReleased,omitempty"`
}

// DatasetPublicationRetentionRunner runs one retention pass on demand.
type DatasetPublicationRetentionRunner interface {
	RunPublicationRetention(ctx context.Context, req DatasetPublicationRetentionRequest) (*DatasetPublicationRetentionReport, error)
}

// RunPublicationRetention plans (and with Apply runs) one retention pass over
// a lane without publishing: the lane's unrecorded rows are adopted as legacy
// series first, so a lane that has not published since series existed can be
// cleaned too. The dry run reports every CID the pass would unpin.
func (s *ConcreteDatasetPublicationService) RunPublicationRetention(ctx context.Context, req DatasetPublicationRetentionRequest) (*DatasetPublicationRetentionReport, error) {
	if s == nil || s.store == nil {
		return nil, fmt.Errorf("dataset store is unavailable")
	}
	schema := normalizeDatasetPublicationSchema(req.Schema)
	if err := sds.ValidateSchemaName(schema); err != nil {
		return nil, fmt.Errorf("invalid schema: %w", err)
	}
	lane := storage.DatasetPublicationLane{SchemaName: schema, ProviderID: strings.TrimSpace(req.ProviderID), SourceName: strings.TrimSpace(req.SourceName)}
	retention, _ := s.hygiene.policy()
	keep, snapshots := retention.PolicyFor(schema, lane.ProviderID, lane.SourceName)
	if req.KeepSeries != nil {
		keep = *req.KeepSeries
	}
	if req.SnapshotBatches != nil {
		snapshots = *req.SnapshotBatches
	}
	if keep <= 0 {
		return nil, fmt.Errorf("keepSeries must be at least 1 for a retention pass (0 keeps everything)")
	}
	policy := storage.DatasetPublicationRetentionPolicy{KeepSeries: keep, SnapshotBatches: snapshots}

	unlock, err := s.hygiene.lockLane(ctx, schema, lane.ProviderID, lane.SourceName)
	if err != nil {
		return nil, err
	}
	defer unlock()
	report := &DatasetPublicationRetentionReport{Schema: schema, ProviderID: lane.ProviderID, SourceName: lane.SourceName, KeepSeries: keep, SnapshotBatches: snapshots}
	if req.Apply {
		adopted, err := s.store.AdoptDatasetPublicationSeries(lane, s.providerPeerID)
		if err != nil {
			return nil, err
		}
		report.AdoptedSeries = adopted
	}
	plan, err := s.planPublicationRetention(lane, policy, !req.Apply)
	if err != nil {
		return nil, err
	}
	report.KeptSeries, report.RetiredSeries = plan.KeptSeries, plan.RetiredSeries
	for _, entry := range plan.Unpin {
		report.Unpin = append(report.Unpin, DatasetPublicationRetentionPin{CID: entry.CID, Role: entry.Role, BatchID: entry.BatchID, Bytes: entry.ByteCount})
		report.UnpinBytes += entry.ByteCount
	}
	for _, entry := range plan.Shared {
		report.SharedKept = append(report.SharedKept, DatasetPublicationRetentionPin{CID: entry.CID, Role: entry.Role, BatchID: entry.BatchID, Bytes: entry.ByteCount})
	}
	for _, row := range plan.RetireRows {
		report.RetireRows = append(report.RetireRows, DatasetPublicationRetentionRow{BatchID: row.BatchID, Offset: row.Offset, Limit: row.Limit, Records: row.RecordCount, ShardCID: row.ShardCID})
	}
	redundant, err := s.redundantShardGroupCARs(lane)
	if err != nil {
		return nil, err
	}
	for _, entry := range redundant {
		report.RedundantCARs = append(report.RedundantCARs, DatasetPublicationRetentionPin{CID: entry.CID, Role: entry.Role, BatchID: entry.BatchID, Bytes: entry.ByteCount})
		report.RedundantCARBytes += entry.ByteCount
	}
	if !req.Apply {
		return report, nil
	}
	result, err := s.executePublicationRetention(ctx, lane, plan)
	if err != nil {
		return report, err
	}
	report.Applied = true
	report.Result = &result
	report.RedundantCARsReleased, _ = s.releaseRedundantShardGroupCARs(ctx, lane)
	return report, nil
}

// planPublicationRetention plans a pass. A dry run on a lane with no series
// yet plans against the legacy series adoption WOULD write, without writing.
func (s *ConcreteDatasetPublicationService) planPublicationRetention(lane storage.DatasetPublicationLane, policy storage.DatasetPublicationRetentionPolicy, dryRun bool) (storage.DatasetPublicationRetentionPlan, error) {
	if dryRun {
		return s.store.PlanDatasetPublicationRetentionWithAdoption(lane, s.providerPeerID, policy)
	}
	return s.store.PlanDatasetPublicationRetention(lane, s.providerPeerID, policy)
}

// pruneDatasetShardPublicationsOutsideSeries stops advertising every window of
// the request's scope that the series just published did not produce, and
// removes the files of those windows and of every window the series
// overwrote with new content, when no remaining row serves them. Their pins
// are retention's to release. before is the scope's rows as the series began.
func (s *ConcreteDatasetPublicationService) pruneDatasetShardPublicationsOutsideSeries(req DatasetPublicationRequest, schema string, windows []storage.DatasetShardPublication, before []storage.DatasetShardPublication) error {
	scope := datasetPublicationSourceIdentityFromRequest(req)
	rows, err := s.store.ListDatasetShardPublications(storage.DatasetShardPublicationQuery{
		SchemaName:   schema,
		ProviderID:   scope.ProviderID,
		SourceName:   scope.SourceName,
		BatchID:      scope.BatchID,
		QueryProfile: storage.DatasetPublicationQueryProfile,
	})
	if err != nil {
		return err
	}
	inScope := func(row storage.DatasetShardPublication) bool {
		// The listing narrows by non-empty fields only; the scope is exact.
		return row.ProviderID == scope.ProviderID && row.SourceName == scope.SourceName && row.BatchID == scope.BatchID
	}
	current := make(map[[2]int]bool, len(windows))
	for _, window := range windows {
		current[[2]int{window.Offset, window.Limit}] = true
	}
	now := make(map[[2]int]storage.DatasetShardPublication, len(rows))
	var gone []storage.DatasetShardPublication
	pruned := 0
	for _, row := range rows {
		if !inScope(row) {
			continue
		}
		key := [2]int{row.Offset, row.Limit}
		if current[key] {
			now[key] = row
			continue
		}
		if _, err := s.store.DeleteDatasetShardPublication(row); err != nil {
			return err
		}
		gone = append(gone, row)
		pruned++
	}
	// Every window the scope advertised before the series that it no longer
	// advertises with the same content: pruned here, pruned by the
	// full-catalog tail prune, or overwritten in place.
	for _, row := range before {
		if !inScope(row) {
			continue
		}
		replaced, ok := now[[2]int{row.Offset, row.Limit}]
		if ok && replaced.ShardSHA256 == row.ShardSHA256 && replaced.IndexSHA256 == row.IndexSHA256 {
			continue
		}
		if !current[[2]int{row.Offset, row.Limit}] && pruned > 0 && containsWindow(gone, row) {
			continue
		}
		gone = append(gone, row)
	}
	if len(gone) == 0 {
		return nil
	}
	removed, bytes, err := s.store.RemoveDatasetPublicationRowFiles(s.outputDir, schema, gone)
	if err != nil {
		log.Warnf("remove superseded %s window files: %v", schema, err)
	}
	log.Infof("publication %s %s/%s batch %q: %d stale window(s) no longer advertised, %d superseded window file(s) removed (%d bytes)",
		schema, scope.ProviderID, scope.SourceName, scope.BatchID, pruned, removed, bytes)
	return nil
}

func containsWindow(rows []storage.DatasetShardPublication, row storage.DatasetShardPublication) bool {
	for _, each := range rows {
		if each.Offset == row.Offset && each.Limit == row.Limit && each.ShardSHA256 == row.ShardSHA256 {
			return true
		}
	}
	return false
}

// ipnsPointerJob is one pointer to (re)publish.
type ipnsPointerJob struct {
	APIURL   string
	Key      string
	Path     string
	Lifetime time.Duration
	TTL      time.Duration
	Lane     string
	// Publishers are Routing V1 HTTP publishers that receive the signed
	// record (publishing.ipns_pointers[].delegated_publishers).
	Publishers []string
	// RepublishEvery re-sends the pointer while it is still the newest.
	RepublishEvery time.Duration
}

// publishIPNSPointer publishes one pointer. Without delegated publishers it
// is Kubo's name/publish, DHT put included. With them, Kubo signs and stores
// the record, the node reads it back from Kubo's own datastore and PUTs it to
// every publisher, and Kubo's DHT put runs on in the background (its outcome
// is only logged): on a host where the DHT put outlasts the deadline the name
// still moves.
func publishIPNSPointer(ctx context.Context, job ipnsPointerJob) (string, error) {
	if len(job.Publishers) == 0 {
		name, _, err := storage.PublishIPNSName(ctx, job.APIURL, job.Key, job.Path, job.Lifetime, job.TTL)
		return name, err
	}
	name, err := storage.KuboKeyIPNSName(ctx, job.APIURL, job.Key)
	if err != nil {
		return "", err
	}
	previous, held, err := storage.ReadLocalIPNSRecord(ctx, job.APIURL, name)
	if err != nil {
		return name, err
	}
	if !held {
		previous = storage.LocalIPNSRecord{}
	}
	published := make(chan error, 1)
	go func() {
		dhtCtx, cancel := context.WithTimeout(context.Background(), ipnsPointerDHTTimeout)
		defer cancel()
		_, _, err := storage.PublishIPNSName(dhtCtx, job.APIURL, job.Key, job.Path, job.Lifetime, job.TTL)
		published <- err
		if err != nil {
			log.Infof("IPNS pointer %s (key %s) -> %s: Kubo's own name/publish (DHT put) ended: %v", job.Lane, job.Key, job.Path, err)
		}
	}()
	record, err := waitForSignedIPNSRecord(ctx, job, name, previous, published)
	if err != nil {
		return name, err
	}
	var failures []string
	for _, publisher := range job.Publishers {
		if err := storage.PutIPNSRecordToPublisher(ctx, publisher, name, record.Raw); err != nil {
			failures = append(failures, err.Error())
		}
	}
	if len(failures) == len(job.Publishers) {
		return name, fmt.Errorf("no delegated publisher accepted sequence %d: %s", record.Sequence, strings.Join(failures, "; "))
	}
	if len(failures) > 0 {
		log.Warnf("IPNS pointer %s (key %s) sequence %d: %s", job.Lane, job.Key, record.Sequence, strings.Join(failures, "; "))
	}
	log.Infof("IPNS pointer %s: /ipns/%s sequence %d valid until %s sent to %d of %d delegated publishers", job.Lane, name, record.Sequence, record.Validity.UTC().Format(time.RFC3339), len(job.Publishers)-len(failures), len(job.Publishers))
	return name, nil
}

// waitForSignedIPNSRecord waits until Kubo's datastore holds a record for
// name that names job.Path and is newer than previous (the record Kubo held
// before this publish; zero when it held none). Kubo stores the record before
// its DHT put, so this does not wait on the DHT.
//
// Newer is the IPNS order: a higher sequence, or the same sequence with a
// later validity. boxo's publisher raises the sequence only when the value
// changes, so re-sending the same pointer (republish_every, the resume after
// boot) gives the same sequence with a later end of life; on host-02 on
// 2026-11-21 the resume waited for sequence 194 while Kubo had re-signed 193.
func waitForSignedIPNSRecord(ctx context.Context, job ipnsPointerJob, name string, previous storage.LocalIPNSRecord, published <-chan error) (storage.LocalIPNSRecord, error) {
	ticker := time.NewTicker(ipnsLocalRecordPoll)
	defer ticker.Stop()
	answered := false
	var publishErr error
	newer := func(record storage.LocalIPNSRecord) bool {
		if record.Sequence != previous.Sequence {
			return record.Sequence > previous.Sequence
		}
		return record.Validity.After(previous.Validity)
	}
	for {
		record, held, err := storage.ReadLocalIPNSRecord(ctx, job.APIURL, name)
		if err == nil && held && record.Value == job.Path && newer(record) {
			return record, nil
		}
		if answered {
			if publishErr != nil {
				return storage.LocalIPNSRecord{}, fmt.Errorf("post IPFS name/publish: %w", publishErr)
			}
			if err != nil {
				return storage.LocalIPNSRecord{}, err
			}
			return storage.LocalIPNSRecord{}, fmt.Errorf("Kubo answered name/publish but holds no record for /ipns/%s naming %s newer than sequence %d valid until %s", name, job.Path, previous.Sequence, previous.Validity.UTC().Format(time.RFC3339Nano))
		}
		select {
		case <-ctx.Done():
			return storage.LocalIPNSRecord{}, fmt.Errorf("Kubo stored no record for /ipns/%s naming %s before the deadline: %w", name, job.Path, ctx.Err())
		case publishErr = <-published:
			answered = true
		case <-ticker.C:
		}
	}
}

// ipnsPointerStatus is the outcome of the last publish under one key.
type ipnsPointerStatus struct {
	Path  string
	Name  string
	Err   error
	At    time.Time
	Count int
}

// ipnsPointerWorker publishes pointers off the publication's goroutine: an
// online Kubo answers name/publish only after the DHT put, and a publication
// request (the CelesTrak flow's POST) must not wait on that. Per key only the
// LATEST path is kept, so a burst of series publishes the newest DPM once and
// the pointer can never end on an older one.
type ipnsPointerWorker struct {
	mu      sync.Mutex
	idle    *sync.Cond
	pending map[string]ipnsPointerJob
	order   []string
	running bool
	status  map[string]ipnsPointerStatus
	// generation counts publishes per key; only the republish timer of the
	// newest publish of a key may fire.
	generation map[string]uint64
	stopped    bool
	publish    func(ctx context.Context, job ipnsPointerJob) (string, error)
}

func newIPNSPointerWorker() *ipnsPointerWorker {
	w := &ipnsPointerWorker{
		pending:    make(map[string]ipnsPointerJob),
		status:     make(map[string]ipnsPointerStatus),
		generation: make(map[string]uint64),
		publish:    publishIPNSPointer,
	}
	w.idle = sync.NewCond(&w.mu)
	return w
}

// scheduleRepublish re-enqueues job after its RepublishEvery unless a newer
// publish of the key happened meanwhile (whatever this one's outcome, so a
// failed republish is retried at the next interval).
func (w *ipnsPointerWorker) scheduleRepublish(job ipnsPointerJob, generation uint64) {
	if job.RepublishEvery <= 0 {
		return
	}
	time.AfterFunc(job.RepublishEvery, func() {
		w.mu.Lock()
		current := !w.stopped && w.generation[job.Key] == generation
		w.mu.Unlock()
		if current {
			w.enqueue(job)
		}
	})
}

// ResumeIPNSPointers re-sends, after delay, the pointer each key with
// republish_every already holds in Kubo: the signed record Kubo keeps names
// the last series this node pointed at. Without it a restart followed by no
// new series (an upstream outage, or every batch refused by the snapshot
// guard) would leave the name to lapse from the DHT. A key that published in
// this process before the delay ran is left alone; republish_every repeats
// the resumed pointer from then on.
func (s *ConcreteDatasetPublicationService) ResumeIPNSPointers(delay time.Duration) {
	if s == nil || s.hygiene == nil || s.hygiene.ipns == nil || strings.TrimSpace(s.ipfsAPIURL) == "" {
		return
	}
	_, pointers := s.hygiene.policy()
	for _, pointer := range pointers {
		if pointer.RepublishEvery <= 0 || strings.TrimSpace(pointer.Key) == "" {
			continue
		}
		pointer := pointer
		time.AfterFunc(delay, func() { s.resumeIPNSPointer(pointer) })
	}
}

func (s *ConcreteDatasetPublicationService) resumeIPNSPointer(pointer config.IPNSPointerConfig) {
	key := strings.TrimSpace(pointer.Key)
	lane := strings.TrimSpace(pointer.Schema + " " + pointer.ProviderID + "/" + pointer.SourceName)
	if !s.hygiene.ipns.untouched(key) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	name, err := storage.KuboKeyIPNSName(ctx, s.ipfsAPIURL, key)
	if err != nil {
		log.Warnf("IPNS pointer %s (key %s): not resumed: %v", lane, key, err)
		return
	}
	record, held, err := storage.ReadLocalIPNSRecord(ctx, s.ipfsAPIURL, name)
	if err != nil || !held {
		log.Warnf("IPNS pointer %s (key %s): not resumed: Kubo holds no signed record for /ipns/%s (%v)", lane, key, name, err)
		return
	}
	if !strings.HasPrefix(record.Value, "/ipfs/") || !record.Validity.After(time.Now()) {
		log.Warnf("IPNS pointer %s (key %s): not resumed: the record Kubo holds names %s and was valid until %s", lane, key, record.Value, record.Validity.UTC().Format(time.RFC3339))
		return
	}
	log.Infof("IPNS pointer %s (key %s): resuming /ipns/%s -> %s (sequence %d)", lane, key, name, record.Value, record.Sequence)
	s.hygiene.ipns.enqueue(ipnsPointerJob{
		APIURL:         s.ipfsAPIURL,
		Key:            key,
		Path:           record.Value,
		Lifetime:       pointer.Lifetime,
		TTL:            pointer.TTL,
		Lane:           lane,
		Publishers:     append([]string(nil), pointer.DelegatedPublishers...),
		RepublishEvery: pointer.RepublishEvery,
	})
}

// untouched reports whether nothing was published or queued under key in
// this process yet.
func (w *ipnsPointerWorker) untouched(key string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, queued := w.pending[key]
	return !queued && w.generation[key] == 0 && !w.stopped
}

// stop ends republishing (shutdown, tests).
func (w *ipnsPointerWorker) stop() {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.stopped = true
	w.mu.Unlock()
}

func (w *ipnsPointerWorker) enqueue(job ipnsPointerJob) {
	if w == nil || job.Key == "" || job.Path == "" {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, queued := w.pending[job.Key]; !queued {
		w.order = append(w.order, job.Key)
	}
	w.pending[job.Key] = job
	if !w.running {
		w.running = true
		go w.run()
	}
}

func (w *ipnsPointerWorker) run() {
	for {
		w.mu.Lock()
		if len(w.order) == 0 {
			w.running = false
			w.idle.Broadcast()
			w.mu.Unlock()
			return
		}
		key := w.order[0]
		w.order = w.order[1:]
		job := w.pending[key]
		delete(w.pending, key)
		w.generation[key]++
		generation := w.generation[key]
		w.mu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), ipnsPointerPublishTimeout)
		name, err := w.publish(ctx, job)
		cancel()
		w.scheduleRepublish(job, generation)
		if err != nil {
			log.Warnf("IPNS pointer %s (key %s) -> %s failed: %v", job.Lane, job.Key, job.Path, err)
		} else {
			log.Infof("IPNS pointer %s: /ipns/%s -> %s (key %s)", job.Lane, name, job.Path, job.Key)
		}

		w.mu.Lock()
		status := w.status[job.Key]
		status.Path, status.Name, status.Err, status.At = job.Path, name, err, time.Now().UTC()
		status.Count++
		w.status[job.Key] = status
		w.mu.Unlock()
	}
}

// wait blocks until no pointer is queued or publishing (tests, shutdown).
func (w *ipnsPointerWorker) wait() {
	if w == nil {
		return
	}
	w.mu.Lock()
	for w.running {
		w.idle.Wait()
	}
	w.mu.Unlock()
}

func (w *ipnsPointerWorker) lastStatus(key string) (ipnsPointerStatus, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	status, ok := w.status[key]
	return status, ok
}
