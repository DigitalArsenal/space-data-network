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
//   - any publication whose shard and index files the store has on disk.
//
// A lane's current batch is the newest one, in publication order, that is
// either fully materialized here (MaterializedDatasetBatch) or the batch the
// lane's records are held as (LaneCurrentBatch: on a followed lane the batch
// its stream holds as the producer's current one) with every window of its
// publication listed. The publications of the batches older than it are not
// named: the lane has moved on, and their content is collected unless a pin
// holds it. A lane in which no batch is current by either test keeps all of
// its publications.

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
	for _, pub := range publications {
		if s.publicationFilesOnDisk(pub) {
			keep(pub)
		}
		key := laneKey{strings.TrimSpace(pub.SchemaName), strings.TrimSpace(pub.ProviderID), strings.TrimSpace(pub.SourceName)}
		id := strings.TrimSpace(pub.BatchID)
		if key.schema == "" || key.provider == "" || key.source == "" || id == "" {
			// Not a lane whose current batch can be named: kept.
			keep(pub)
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
		for _, b := range batches {
			for _, pub := range b.pubs {
				keep(pub)
			}
			if held != "" && b.id == held && publicationWindowsComplete(b.pubs) {
				// The lane's current batch: every batch after it is older.
				break
			}
			_, servable, err := s.MaterializedDatasetBatch(key.schema, b.id, DatasetBatchOptions{ProviderID: key.provider, SourceName: key.source})
			if err != nil {
				return nil, err
			}
			if servable {
				break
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
