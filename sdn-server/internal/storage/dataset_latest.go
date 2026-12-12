package storage

// dataset_latest.go — the provider-scoped "latest dataset" read surface
// (gateway loop G.4, docs/gateway-api.md §10).
//
// Serve the exact aligned size-prefixed FlatBuffer stream the producer
// published. Exporters keep deterministic files. Followers can hold the
// same shards solely in their local content repository.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/flatsqlrt"
)

// DatasetBatchPart is one publication window of a served batch.
type DatasetBatchPart struct {
	Offset      int
	Limit       int
	RecordCount int
	ByteCount   int64
	ShardCID    string
	PublishedAt time.Time
}

// DatasetBatchContent is one publication batch materialized for serving.
type DatasetBatchContent struct {
	SchemaName  string
	ProviderID  string
	SourceName  string
	BatchID     string
	RecordCount int
	// Bytes is the concatenated aligned size-prefixed record stream of the
	// batch's shard files in window order (nil when materialized with
	// IncludeBytes=false).
	Bytes []byte
	// FNV1a64 is the word-folded FNV-1a 64 content hash of Bytes (the
	// gateway entity-tag identity; only set when bytes were read).
	FNV1a64 uint64
	Parts   []DatasetBatchPart
	// PublishedAt is the newest part's publication timestamp.
	PublishedAt time.Time
}

// DatasetBatchOptions tunes MaterializedDatasetBatch.
type DatasetBatchOptions struct {
	// IncludeBytes reads, hashes and concatenates the shards. A metadata
	// probe checks revision coverage, local availability and sizes only.
	IncludeBytes bool
	// ProviderID and SourceName scope the batch to one lane. A batch id is
	// the digest of the fetched payload, so two lanes fed from one payload
	// share it; unscoped, such a batch spans both lanes and is refused.
	ProviderID string
	SourceName string
}

// MaterializedDatasetBatch serves one lane's batch in record order. Signed
// windows must reconstruct the latest completed revision exactly. Returns
// ok=false when the listing or its local content cannot prove readiness.
func (s *FlatSQLStore) MaterializedDatasetBatch(schemaName, batchID string, opts DatasetBatchOptions) (*DatasetBatchContent, bool, error) {
	if s == nil {
		return nil, false, errors.New("store is required")
	}
	schemaName = strings.TrimSpace(schemaName)
	batchID = strings.TrimSpace(batchID)
	if schemaName == "" {
		return nil, false, errors.New("schema name is required")
	}
	if batchID == "" {
		return nil, false, errors.New("batch id is required")
	}

	publications, err := s.ListDatasetShardPublications(DatasetShardPublicationQuery{
		SchemaName:   schemaName,
		ProviderID:   strings.TrimSpace(opts.ProviderID),
		SourceName:   strings.TrimSpace(opts.SourceName),
		BatchID:      batchID,
		QueryProfile: DatasetPublicationQueryProfile,
	})
	if err != nil {
		return nil, false, err
	}
	if len(publications) == 0 {
		return nil, false, nil
	}

	// One batch = one (provider, source) publication group.
	providerID := publications[0].ProviderID
	sourceName := publications[0].SourceName
	for _, pub := range publications {
		if pub.ProviderID != providerID || pub.SourceName != sourceName {
			return nil, false, fmt.Errorf("dataset batch %s %s spans multiple provider/source groups", schemaName, batchID)
		}
	}

	if _, ready, err := s.completedBatchWindows(publications); err != nil || !ready {
		return nil, false, err
	}

	content := &DatasetBatchContent{
		SchemaName: schemaName,
		ProviderID: providerID,
		SourceName: sourceName,
		BatchID:    batchID,
	}
	if opts.IncludeBytes && len(publications) > 1 {
		var total int64
		for _, pub := range publications {
			if pub.ByteCount > math.MaxInt-total {
				return nil, false, nil
			}
			total += pub.ByteCount
		}
		content.Bytes = make([]byte, 0, total)
	}
	for _, pub := range publications {
		data, ok, err := s.localBatchShard(pub, opts.IncludeBytes)
		if err != nil || !ok {
			return nil, false, err
		}
		if len(publications) == 1 {
			content.Bytes = data
		} else {
			content.Bytes = append(content.Bytes, data...)
		}
		content.RecordCount += pub.RecordCount
		content.Parts = append(content.Parts, DatasetBatchPart{
			Offset:      pub.Offset,
			Limit:       pub.Limit,
			RecordCount: pub.RecordCount,
			ByteCount:   pub.ByteCount,
			ShardCID:    pub.ShardCID,
			PublishedAt: pub.PublishedAt,
		})
		if pub.PublishedAt.After(content.PublishedAt) {
			content.PublishedAt = pub.PublishedAt
		}
	}
	if opts.IncludeBytes {
		content.FNV1a64 = flatsqlrt.FNV1a64WordFolded(content.Bytes)
	}
	return content, true, nil
}

// completedBatchWindows orders a single batch's rows in place. Return the
// latest completion even when a replacement has already overwritten some
// rows: GC must still keep the previous revision's members in that case.
func (s *FlatSQLStore) completedBatchWindows(pubs []DatasetShardPublication) (DatasetPublicationSeries, bool, error) {
	if len(pubs) == 0 {
		return DatasetPublicationSeries{}, false, nil
	}
	first := pubs[0]
	lane := DatasetPublicationLane{SchemaName: first.SchemaName, ProviderID: first.ProviderID, SourceName: first.SourceName}
	series, completed, err := s.latestDatasetPublicationSeries(context.Background(), lane, first.BatchID, true)
	if err != nil {
		return series, false, err
	}
	sort.Slice(pubs, func(i, j int) bool { return pubs[i].Offset < pubs[j].Offset })
	next := 0
	for i, pub := range pubs {
		if pub.Offset != next || pub.Limit <= 0 || pub.RecordCount <= 0 || pub.RecordCount > pub.Limit ||
			pub.RecordCount > math.MaxInt-next || pub.ByteCount <= 0 {
			return series, false, nil
		}
		if completed {
			if pub.ManifestCID == "" || pub.RecordCount != min(pub.Limit, series.RecordCount-next) {
				return series, false, nil
			}
		} else {
			// Unsigned local file imports have no publication statement. Only
			// that path uses a short final window as its end marker.
			if pub.ManifestCID != "" || pub.PNMCID != "" || (pub.RecordCount < pub.Limit) != (i == len(pubs)-1) {
				return series, false, nil
			}
		}
		next += pub.RecordCount
	}
	if !completed {
		return series, true, nil
	}
	if next != series.RecordCount {
		return series, false, nil
	}
	// The producer and follower recorded this completion against signed
	// pages. BindWindows uses ordinals and actual counts in its digest.
	bound := series
	bound.BindWindows(pubs)
	if bound.SeriesID != series.SeriesID {
		return series, false, nil
	}
	members := make(map[DatasetPublicationSeriesMember]bool, len(series.Members))
	for _, member := range series.Members {
		members[member] = true
	}
	for _, member := range bound.Members {
		if !members[member] {
			return series, false, nil
		}
	}
	return series, true, nil
}

// Only an absent file permits a signed shard to come from the local
// repository. A malformed, unreadable or corrupt file fails closed.
func (s *FlatSQLStore) localBatchShard(pub DatasetShardPublication, read bool) ([]byte, bool, error) {
	path, err := s.DatasetPublicationShardPath(pub)
	if err != nil {
		return nil, false, nil
	}
	var data []byte
	info, err := os.Lstat(path)
	if os.IsNotExist(err) && pub.ManifestCID != "" {
		if !read {
			size, held := s.PublicationContentHeld(pub.ShardCID)
			return nil, held && size == pub.ByteCount, nil
		}
		var held bool
		data, held, err = readLocalPublicationContent(s, pub.ShardCID, pub.ByteCount)
		if err != nil || !held {
			return nil, false, err
		}
	} else {
		if err != nil || !info.Mode().IsRegular() || info.Size() != pub.ByteCount {
			return nil, false, nil
		}
		if !read {
			return nil, true, nil
		}
		data, err = os.ReadFile(path)
		if err != nil {
			return nil, false, fmt.Errorf("read dataset shard %s: %w", path, err)
		}
	}
	if int64(len(data)) != pub.ByteCount || sha256Hex(data) != pub.ShardSHA256 {
		return nil, false, nil
	}
	return data, true, nil
}
