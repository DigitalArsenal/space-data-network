package storage

import (
	"context"
	"errors"
	"os"
	"sort"
	"strings"
	"time"
)

// What the node's IPFS repository keeps through garbage collection besides
// its pins (stack #1240).
//
// A follower does not pin the publications it imports (only an archive-all
// lane pins), and bitswap and gateway readers fetch a publication's content
// from the repository, not from the store. So a collection that kept the pins
// alone would remove the publication every reader of the lane is fetching.
// The store names what is still in use:
//
//   - the publications of each lane's current batch, and of every batch
//     newer than it (an import still landing);
//   - each lane's newest complete snapshot, and the windows of any newer
//     snapshot still landing (stack #1539);
//   - any publication whose shard and index files the store has on disk.
//
// A lane's current batch is the newest one, in publication order, that is
// either fully materialized here (MaterializedDatasetBatch) or the batch the
// lane's records are held as (LaneCurrentBatch: on a followed lane the batch
// its stream holds as the producer's current one) with every window of its
// publication listed. The publications of the batches older than it are not
// named: the lane has moved on, and their content is collected unless a pin
// holds it. A lane in which no batch is current by either test keeps at most
// its newest UnservableLaneGCKeepBatches batches (never every batch ever
// recorded for the lane; stack #3250), and a lane with a current batch keeps
// at most UnservableLaneGCKeepBatches newer landing batches ahead of it.
//
// A snapshot is a publication of the whole lane: its rows carry no batch id,
// and a row is keyed by its window's position, so a new snapshot replaces the
// rows of the windows it shares a position with and leaves the others beside
// its own. A lane's newest complete snapshot is the newest revision of the
// whole lane in the series tables: a producer writes one when its publication
// is done, and a follower records one only when the producer states the
// revision complete and this store holds every window of it
// (RecordFollowedDatasetPublicationCompletion). Every content address of that
// revision is kept, whether or not a row still names it: a newer snapshot
// that is still landing may already have replaced some of its rows. A
// snapshot row that is not of that revision is kept only when it was
// published no earlier than it: it belongs to a newer snapshot on its way. An
// older one is not named, so a superseded snapshot is collected once a newer
// one is complete here, and never before. A lane with no complete snapshot
// keeps only rows within UnservableSnapshotGCKeepWindow of its newest
// snapshot row (stack #3250).

const (
	// UnservableLaneGCKeepBatches bounds how many newest unservable/unheld
	// batches a lane keeps through Kubo garbage collection and keep-all file
	// retention when no batch is servable or held, and how many landing
	// batches ahead of a current batch are kept (stack #3250).
	UnservableLaneGCKeepBatches = 2

	// UnservableSnapshotGCKeepWindow bounds how far back from its newest row
	// a snapshot lane with no complete snapshot revision keeps rows through
	// Kubo garbage collection (stack #3250).
	UnservableSnapshotGCKeepWindow = 24 * time.Hour
)

// PublicationContentInUse lists the content addresses (shard, index, manifest
// and announcement) the repository keeps through garbage collection.
func (s *FlatSQLStore) PublicationContentInUse() ([]string, error) {
	if s == nil {
		return nil, nil
	}
	publications, err := s.ListDatasetShardPublicationsForProfile(DatasetPublicationQueryProfile, "")
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []string
	keep := func(pub DatasetShardPublication) {
		for _, cid := range []string{pub.ShardCID, pub.IndexCID, pub.ManifestCID, pub.PNMCID} {
			if cid = strings.TrimSpace(cid); cid != "" && !seen[cid] {
				seen[cid] = true
				out = append(out, cid)
			}
		}
	}

	type batch struct {
		id          string
		sequence    int64
		publishedAt time.Time
		pubs        []DatasetShardPublication
	}
	type laneKey struct{ schema, provider, source string }
	lanes := map[laneKey]map[string]*batch{}
	snapshots := map[laneKey][]DatasetShardPublication{}
	for _, pub := range publications {
		if s.publicationFilesOnDisk(pub) {
			keep(pub)
		}
		key := laneKey{strings.TrimSpace(pub.SchemaName), strings.TrimSpace(pub.ProviderID), strings.TrimSpace(pub.SourceName)}
		id := strings.TrimSpace(pub.BatchID)
		if key.schema == "" || key.provider == "" || key.source == "" {
			// Not a lane whose current batch or snapshot can be named: kept.
			keep(pub)
			continue
		}
		if id == "" {
			snapshots[key] = append(snapshots[key], pub)
			continue
		}
		if lanes[key] == nil {
			lanes[key] = map[string]*batch{}
		}
		b := lanes[key][id]
		if b == nil {
			b = &batch{id: id, sequence: pub.FeedSequence, publishedAt: pub.PublishedAt}
			lanes[key][id] = b
		}
		if pub.FeedSequence > b.sequence {
			b.sequence = pub.FeedSequence
		}
		if pub.PublishedAt.After(b.publishedAt) {
			b.publishedAt = pub.PublishedAt
		}
		b.pubs = append(b.pubs, pub)
	}
	for key, byID := range lanes {
		batches := make([]*batch, 0, len(byID))
		for _, b := range byID {
			batches = append(batches, b)
		}
		// Newest first, in laneBatchStates' order.
		sort.Slice(batches, func(i, j int) bool {
			if batches[i].sequence != batches[j].sequence {
				return batches[i].sequence > batches[j].sequence
			}
			if !batches[i].publishedAt.Equal(batches[j].publishedAt) {
				return batches[i].publishedAt.After(batches[j].publishedAt)
			}
			return batches[i].id > batches[j].id
		})
		held, _, err := s.LaneCurrentBatch(context.Background(), key.schema, key.provider, key.source)
		if err != nil && !errors.Is(err, ErrFollowLaneUnsupported) {
			return nil, err
		}
		currentIdx := -1
		for i, b := range batches {
			if held != "" && b.id == held && publicationWindowsComplete(b.pubs) {
				// The lane's current batch: every batch after it is older.
				currentIdx = i
				break
			}
			_, servable, err := s.MaterializedDatasetBatch(key.schema, b.id, DatasetBatchOptions{ProviderID: key.provider, SourceName: key.source})
			if err != nil {
				return nil, err
			}
			if servable {
				currentIdx = i
				break
			}
		}
		if currentIdx >= 0 {
			for _, pub := range batches[currentIdx].pubs {
				keep(pub)
			}
			ahead := min(currentIdx, UnservableLaneGCKeepBatches)
			for _, b := range batches[:ahead] {
				for _, pub := range b.pubs {
					keep(pub)
				}
			}
		} else {
			limit := min(len(batches), UnservableLaneGCKeepBatches)
			for _, b := range batches[:limit] {
				for _, pub := range b.pubs {
					keep(pub)
				}
			}
		}
	}
	for key, rows := range snapshots {
		series, err := s.ListDatasetPublicationSeries(DatasetPublicationLane{SchemaName: key.schema, ProviderID: key.provider, SourceName: key.source})
		if err != nil {
			return nil, err
		}
		// The list is newest first: the first revision of the whole lane is
		// the lane's newest complete snapshot. An adopted ("legacy:") series is
		// no statement of a completion.
		var newest *DatasetPublicationSeries
		for i := range series {
			if strings.TrimSpace(series[i].BatchID) != "" || series[i].SeriesID == "" || strings.HasPrefix(series[i].SeriesID, "legacy:") {
				continue
			}
			// A revision that names no shard names no window: it cannot say
			// which rows are its own.
			for _, member := range series[i].Members {
				if member.Role == PinLedgerRoleShard && strings.TrimSpace(member.CID) != "" {
					newest = &series[i]
					break
				}
			}
			if newest != nil {
				break
			}
		}
		if newest == nil {
			var latest time.Time
			for _, pub := range rows {
				if pub.PublishedAt.After(latest) {
					latest = pub.PublishedAt
				}
			}
			cutoff := latest.Add(-UnservableSnapshotGCKeepWindow)
			for _, pub := range rows {
				if latest.IsZero() || !pub.PublishedAt.Before(cutoff) {
					keep(pub)
				}
			}
			continue
		}
		shards := map[string]bool{}
		for _, member := range newest.Members {
			cid := strings.TrimSpace(member.CID)
			if member.Role == PinLedgerRoleShard {
				shards[cid] = true
			}
			if cid != "" && !seen[cid] {
				seen[cid] = true
				out = append(out, cid)
			}
		}
		for _, pub := range rows {
			// By the second: a row's time is stored in whole seconds, and a
			// producer's own revision is timed to the nanosecond.
			if shards[strings.TrimSpace(pub.ShardCID)] || pub.PublishedAt.Unix() >= newest.PublishedAt.Unix() {
				keep(pub)
			}
		}
	}
	return out, nil
}

// publicationWindowsComplete reports a batch whose listed publications are
// its whole series: windows from offset 0, each starting where the one before
// ended, the last one short of its limit (the publisher ends a series on a
// short window; a last window that fills its limit may have a successor still
// to come).
func publicationWindowsComplete(pubs []DatasetShardPublication) bool {
	if len(pubs) == 0 {
		return false
	}
	windows := append([]DatasetShardPublication(nil), pubs...)
	sort.Slice(windows, func(i, j int) bool { return windows[i].Offset < windows[j].Offset })
	next := 0
	for i, w := range windows {
		if w.Offset != next || w.Limit <= 0 {
			return false
		}
		if i == len(windows)-1 {
			return w.RecordCount < w.Limit
		}
		if w.RecordCount != w.Limit {
			return false
		}
		next = w.Offset + w.Limit
	}
	return false
}

// publicationFilesOnDisk reports a publication whose shard and index files
// are in the store's publication folder.
func (s *FlatSQLStore) publicationFilesOnDisk(pub DatasetShardPublication) bool {
	for _, path := range []func(DatasetShardPublication) (string, error){s.DatasetPublicationShardPath, s.DatasetPublicationIndexPath} {
		file, err := path(pub)
		if err != nil {
			return false
		}
		if info, err := os.Stat(file); err != nil || !info.Mode().IsRegular() {
			return false
		}
	}
	return true
}
