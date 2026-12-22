package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// DatasetPublicationCompletion describes one finished producer revision of the
// requested publication scope, not the size of the underlying source dataset.
// An empty State means no authoritative completion record is known.
type DatasetPublicationCompletion struct {
	State        string
	Revision     string
	TotalRecords int64
}

// DatasetPublicationCompletions binds each row to the newest completed producer
// revision naming its exact assets. Completion does not prove holder availability.
// Existing series/member tables suffice; adopted legacy series remain unknown.
// Each lookup returns at most one row, never materializing a lane's history.
func (s *FlatSQLStore) DatasetPublicationCompletions(rows []DatasetShardPublication) ([]DatasetPublicationCompletion, error) {
	if len(rows) > 1000 {
		return nil, errors.New("publication completion page is too large")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]DatasetPublicationCompletion, len(rows))
	for i, row := range rows {
		if row.QueryProfile != DatasetPublicationQueryProfile {
			continue
		}
		err := s.db.QueryRowContext(ctx, `
			SELECT series.series_id, series.record_count
			FROM sdn_dataset_publication_series AS series
			WHERE series.schema_name = ? AND series.provider_id = ? AND series.source_name = ?
			  AND series.batch_id = ? AND series.series_id != '' AND series.series_id NOT LIKE 'legacy:%'
			  AND series.record_count > 0 AND series.record_count >= ?
			  AND EXISTS (SELECT 1 FROM sdn_dataset_publication_series_cids AS member
			    WHERE member.schema_name = series.schema_name AND member.provider_id = series.provider_id
			      AND member.source_name = series.source_name AND member.series_id = series.series_id
			      AND member.cid = ? AND member.role = 'shard')
			  AND EXISTS (SELECT 1 FROM sdn_dataset_publication_series_cids AS member
			    WHERE member.schema_name = series.schema_name AND member.provider_id = series.provider_id
			      AND member.source_name = series.source_name AND member.series_id = series.series_id
			      AND member.cid = ? AND member.role = 'index')
			  AND (? = '' OR EXISTS (SELECT 1 FROM sdn_dataset_publication_series_cids AS member
			    WHERE member.schema_name = series.schema_name AND member.provider_id = series.provider_id
			      AND member.source_name = series.source_name AND member.series_id = series.series_id
			      AND member.cid = ? AND member.role = 'manifest'))
			ORDER BY series.published_at DESC, series.rowid DESC LIMIT 1`,
			row.SchemaName, row.ProviderID, row.SourceName, row.BatchID, int64(row.Offset)+int64(row.RecordCount),
			row.ShardCID, row.IndexCID, row.ManifestCID, row.ManifestCID,
		).Scan(&out[i].Revision, &out[i].TotalRecords)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read publication completion: %w", err)
		}
		out[i].State = "complete"
	}
	return out, nil
}

// A follower (a node that imported another node's publication) holds the
// publication's rows and none of its completion: the series tables above are
// written by the producer's publish path alone. What a producer signs is one
// window at a time. The $PNM binds a manifest CID to a FILE_ID, and the DPM
// binds that window's query, assets and record count; neither names the
// series the window belongs to, the series' total, or its last window. So a
// follower cannot read a completion out of signed material.
//
// It takes the completion the producer STATES, in the producer's own
// list-published reply (BATCH_COMPLETION, BATCH_REVISION, BATCH_TOTAL_RECORDS),
// and it accepts that statement only as far as it can check it against what
// the producer signed:
//
//   - the revision id is DatasetPublicationSeriesID over the series' windows
//     (position, record count, shard, index and manifest CID of each): a
//     commitment to exactly those windows. The follower recomputes it over
//     the windows the producer lists under that revision, and refuses a
//     statement whose id is not that hash;
//   - every one of those windows must be a publication row of this store with
//     the same position, record count and CIDs, and such a row is written
//     only after the window's signed $PNM and DPM verified and its shard was
//     imported;
//   - the windows must run from offset 0 without a gap, and their records
//     must add up to the stated total.
//
// A revision of several windows is therefore recorded only once this store
// holds every one of them. Nothing is recorded from a guess: a window chain
// that merely looks finished is not a completion until the producer states
// one for it.

// DatasetPublicationStatedWindow is one window of a revision a producer
// states complete: the row it lists, as far as the revision id binds it.
type DatasetPublicationStatedWindow struct {
	Offset      int
	RecordCount int
	ShardCID    string
	IndexCID    string
	ManifestCID string
}

// ErrDatasetPublicationWindowsNotHeld reports a stated revision this store
// does not hold every window of yet. It is the ordinary state of a revision
// still arriving, not a fault of the producer.
var ErrDatasetPublicationWindowsNotHeld = errors.New("not every window of the stated publication revision is held")

// ErrDatasetPublicationCompletionMisstated reports a completion statement
// that does not agree with itself: the revision id is not the hash of the
// windows listed under it, the windows leave a gap, or their records do not
// add up to the stated total. Nothing is recorded.
var ErrDatasetPublicationCompletionMisstated = errors.New("the producer's completion statement does not match the windows it lists")

// RecordFollowedDatasetPublicationCompletion records the completion a
// producer states for one revision of a lane's batch (batchID is "" for a
// publication of the whole lane), after checking it as described above. It
// reports whether the revision was already recorded. Completions recorded
// here earlier for the lane that no publication row of this store names any
// more (the subscription's retention dropped their rows) are removed with it.
func (s *FlatSQLStore) RecordFollowedDatasetPublicationCompletion(lane DatasetPublicationLane, batchID, revision string, totalRecords int64, windows []DatasetPublicationStatedWindow) (alreadyRecorded bool, err error) {
	if err := s.requireWritable("record followed dataset publication completion"); err != nil {
		return false, err
	}
	lane = lane.normalized()
	batchID, revision = strings.TrimSpace(batchID), strings.TrimSpace(revision)
	if lane.SchemaName == "" {
		return false, errors.New("the lane's schema is required")
	}
	if revision == "" || strings.HasPrefix(revision, "legacy:") || totalRecords <= 0 || len(windows) == 0 {
		return false, fmt.Errorf("%w: revision %q of %d records in %d window(s)", ErrDatasetPublicationCompletionMisstated, revision, totalRecords, len(windows))
	}
	ordered := append([]DatasetPublicationStatedWindow(nil), windows...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Offset < ordered[j].Offset })
	parts := make([]DatasetShardPublication, len(ordered))
	next, sum := 0, int64(0)
	for i, window := range ordered {
		if window.Offset != next || window.RecordCount <= 0 {
			return false, fmt.Errorf("%w: window %d of revision %s starts at record %d with %d record(s), after %d record(s)",
				ErrDatasetPublicationCompletionMisstated, i+1, revision, window.Offset, window.RecordCount, next)
		}
		next += window.RecordCount
		sum += int64(window.RecordCount)
		parts[i] = DatasetShardPublication{
			Offset: i, Limit: window.RecordCount,
			ShardCID: strings.TrimSpace(window.ShardCID), IndexCID: strings.TrimSpace(window.IndexCID), ManifestCID: strings.TrimSpace(window.ManifestCID),
		}
	}
	if sum != totalRecords {
		return false, fmt.Errorf("%w: the %d window(s) of revision %s hold %d record(s) and the statement says %d",
			ErrDatasetPublicationCompletionMisstated, len(ordered), revision, sum, totalRecords)
	}
	if computed := DatasetPublicationSeriesID(lane, batchID, parts); computed != revision {
		return false, fmt.Errorf("%w: its %d window(s) make revision %s, not the stated %s",
			ErrDatasetPublicationCompletionMisstated, len(ordered), computed, revision)
	}

	held, err := s.ListDatasetShardPublications(DatasetShardPublicationQuery{
		SchemaName:   lane.SchemaName,
		ProviderID:   lane.ProviderID,
		SourceName:   lane.SourceName,
		QueryProfile: DatasetPublicationQueryProfile,
	})
	if err != nil {
		return false, err
	}
	type windowKey struct {
		offset, records        int
		shard, index, manifest string
	}
	heldWindows := map[windowKey]*DatasetShardPublication{}
	heldShards := map[string]bool{}
	for i := range held {
		row := &held[i]
		// The filter matches the lane exactly: an empty provider or source in
		// the query is "any", and the lane may be the one with none.
		if row.ProviderID != lane.ProviderID || row.SourceName != lane.SourceName {
			continue
		}
		heldShards[row.ShardCID] = true
		if row.BatchID != batchID {
			continue
		}
		heldWindows[windowKey{row.Offset, row.RecordCount, row.ShardCID, row.IndexCID, row.ManifestCID}] = row
	}
	matched := make([]*DatasetShardPublication, 0, len(ordered))
	for i, window := range ordered {
		key := windowKey{window.Offset, window.RecordCount, parts[i].ShardCID, parts[i].IndexCID, parts[i].ManifestCID}
		if row := heldWindows[key]; row != nil {
			matched = append(matched, row)
		}
	}
	if missing := len(ordered) - len(matched); missing > 0 {
		return false, fmt.Errorf("%w: %d of the %d window(s) of revision %s", ErrDatasetPublicationWindowsNotHeld, missing, len(ordered), revision)
	}
	series := DatasetPublicationSeries{
		SchemaName: lane.SchemaName, ProviderID: lane.ProviderID, SourceName: lane.SourceName,
		SeriesID: revision, BatchID: batchID, RecordCount: int(totalRecords), ManifestCID: parts[0].ManifestCID,
	}
	verifiedPages := make([]DatasetPublicationManifestTrustEvidence, 0, len(matched))
	for _, row := range matched {
		if row.ManifestCID != "" {
			pageEvidence, err := s.verifyFollowedBatchPage(*row, totalRecords)
			if err != nil {
				return false, fmt.Errorf("revision %s: %w", revision, err)
			}
			verifiedPages = append(verifiedPages, pageEvidence)
		}
		// The newest window's signed publish time orders this lane's
		// revisions, as the producer's start time orders them on its side.
		if row.PublishedAt.After(series.PublishedAt) {
			series.PublishedAt = row.PublishedAt
		}
		series.Members = append(series.Members,
			DatasetPublicationSeriesMember{CID: row.ShardCID, Role: PinLedgerRoleShard},
			DatasetPublicationSeriesMember{CID: row.IndexCID, Role: PinLedgerRoleIndex},
			DatasetPublicationSeriesMember{CID: row.ManifestCID, Role: PinLedgerRoleManifest})
	}
	if len(verifiedPages) > 0 {
		if len(verifiedPages) != len(matched) {
			return false, fmt.Errorf("%w: revision %s mixes signed and unsigned windows", ErrDatasetPublicationCompletionMisstated, revision)
		}
		if err := VerifyDatasetWindowPlan(verifiedPages); err != nil {
			return false, fmt.Errorf("%w: revision %s signed window plan invalid: %v", ErrDatasetPublicationCompletionMisstated, revision, err)
		}
	}
	if series.PublishedAt.IsZero() {
		series.PublishedAt = time.Now().UTC()
	}

	existing, err := s.ListDatasetPublicationSeries(lane)
	if err != nil {
		return false, err
	}
	// The lane's newest complete snapshot (a revision of the whole lane) stays
	// recorded until a newer one is, whatever the rows say: a newer snapshot
	// that is still landing may have replaced every one of its rows, and the
	// node's IPFS repository keeps the newest complete snapshot by this
	// record (PublicationContentInUse, stack #1539). Recording a batch's
	// completion, or an older snapshot's, must not remove it.
	var newestWhole time.Time
	if batchID == "" {
		newestWhole = series.PublishedAt
	}
	for _, each := range existing {
		if each.BatchID == "" && !strings.HasPrefix(each.SeriesID, "legacy:") && each.PublishedAt.After(newestWhole) {
			newestWhole = each.PublishedAt
		}
	}
	var orphaned []string
	for _, each := range existing {
		if each.SeriesID == revision {
			alreadyRecorded = true
			continue
		}
		if each.BatchID == "" && !each.PublishedAt.Before(newestWhole) {
			continue
		}
		// Only what this function recorded: a series the node's own publish
		// path wrote carries the fingerprint of the set it exported, and an
		// adopted one is named "legacy:".
		if each.Fingerprint != "" || strings.HasPrefix(each.SeriesID, "legacy:") {
			continue
		}
		named := false
		for _, member := range each.Members {
			if member.Role == PinLedgerRoleShard && heldShards[member.CID] {
				named = true
				break
			}
		}
		if !named {
			orphaned = append(orphaned, each.SeriesID)
		}
	}
	if alreadyRecorded && len(orphaned) == 0 {
		return true, nil
	}
	if !alreadyRecorded {
		if err := s.writeDatasetPublicationSeries(lane, []DatasetPublicationSeries{series}); err != nil {
			return false, err
		}
	}
	if len(orphaned) > 0 {
		defer s.lockWrite("RecordFollowedDatasetPublicationCompletion")()
		for _, seriesID := range orphaned {
			if _, err := s.db.Exec(`DELETE FROM sdn_dataset_publication_series_cids WHERE schema_name = ? AND provider_id = ? AND source_name = ? AND series_id = ?`,
				lane.SchemaName, lane.ProviderID, lane.SourceName, seriesID); err != nil {
				return alreadyRecorded, fmt.Errorf("delete the members of a series no row names: %w", err)
			}
			if _, err := s.db.Exec(`DELETE FROM sdn_dataset_publication_series WHERE schema_name = ? AND provider_id = ? AND source_name = ? AND series_id = ?`,
				lane.SchemaName, lane.ProviderID, lane.SourceName, seriesID); err != nil {
				return alreadyRecorded, fmt.Errorf("delete a series no row names: %w", err)
			}
		}
	}
	return alreadyRecorded, nil
}
