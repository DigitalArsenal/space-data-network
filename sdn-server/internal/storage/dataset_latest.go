package storage

// dataset_latest.go — the provider-scoped "latest dataset" read surface
// (gateway loop G.4, docs/gateway-api.md §10).
//
// "The latest published dataset" is defined BATCH-SCOPED and honestly: the
// shard content of one publication batch, exactly the aligned size-prefixed
// FlatBuffer stream the provider exported, pinned to IPFS, and signed — NOT
// whatever rows happen to sit in the store's tables. The store keeps the
// deterministic shard files for every publication it recorded (its own
// exports and the CID/SHA-verified replicas cached by the feed-head
// materialization path), so serving = reading the batch's part files in
// window order and splicing them. Content is re-verified against the
// recorded SHA-256 at every materialization: what leaves this function is
// provably the published bytes.

import (
	"errors"
	"fmt"
	"os"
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
	// IncludeBytes reads and concatenates the shard files (serving). When
	// false only servability is checked (supersede evaluation): part rows
	// contiguous from offset 0 and every shard file present with the
	// recorded size.
	IncludeBytes bool
	// ProviderID and SourceName scope the batch to one lane. A batch id is
	// the digest of the fetched payload, so two lanes fed from one payload
	// share it; unscoped, such a batch spans both lanes and is refused.
	ProviderID string
	SourceName string
}

// MaterializedDatasetBatch resolves one publication batch to locally
// materialized dataset content. Returns ok=false (with a nil error) when the
// batch is not servable here: no publication rows, a non-contiguous part
// chain, a possibly-truncated tail (see below), or missing/corrupt shard
// files.
//
// Servability rules (honesty over availability):
//   - all rows of (schema, batch) must belong to ONE (provider, source);
//   - the window chain must be contiguous from offset 0
//     (offset[i+1] == offset[i] + limit[i]);
//   - the final part must carry record_count < window_limit. A batch whose
//     last known part exactly fills its window is indistinguishable from a
//     mid-import batch (the publisher only stops the series on a short
//     window), so it is NOT served rather than risking a silently truncated
//     dataset. Production full-catalog publications (~32K records vs 50K
//     windows) always end short.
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

	// Contiguous window chain from offset 0, short final window.
	expectedOffset := 0
	for i, pub := range publications {
		if pub.Offset != expectedOffset {
			log.Debugf("dataset batch %s %s not servable: window %d offset=%d, want %d", schemaName, batchID, i, pub.Offset, expectedOffset)
			return nil, false, nil
		}
		if pub.Limit <= 0 || pub.RecordCount <= 0 || pub.RecordCount > pub.Limit {
			return nil, false, nil
		}
		expectedOffset += pub.Limit
	}
	if last := publications[len(publications)-1]; last.RecordCount >= last.Limit {
		complete, err := s.datasetBatchCompleted(publications)
		if err != nil {
			return nil, false, err
		}
		if !complete {
			log.Debugf("dataset batch %s %s not servable: final window is full (%d/%d) — possibly mid-import", schemaName, batchID, last.RecordCount, last.Limit)
			return nil, false, nil
		}
	}

	content := &DatasetBatchContent{
		SchemaName: schemaName,
		ProviderID: providerID,
		SourceName: sourceName,
		BatchID:    batchID,
	}
	var stream []byte
	if opts.IncludeBytes {
		var total int64
		for _, pub := range publications {
			total += pub.ByteCount
		}
		if total > 0 {
			stream = make([]byte, 0, total)
		}
	}
	for _, pub := range publications {
		var shardSize int64
		var fromKubo bool
		shardPath, pathErr := s.DatasetPublicationShardPath(pub)
		if pathErr == nil {
			info, statErr := os.Stat(shardPath)
			if statErr == nil && !info.IsDir() {
				shardSize = info.Size()
			} else if statErr != nil && os.IsNotExist(statErr) {
				fromKubo = true
			} else {
				log.Debugf("dataset batch %s %s not servable: shard file unavailable (offset %d): %v", schemaName, batchID, pub.Offset, statErr)
				return nil, false, nil
			}
		} else {
			fromKubo = true
		}
		if fromKubo {
			size, held := s.PublicationContentHeld(pub.ShardCID)
			if !held {
				log.Debugf("dataset batch %s %s not servable: shard missing on disk and in IPFS repository (offset %d)", schemaName, batchID, pub.Offset)
				return nil, false, nil
			}
			shardSize = size
		}
		if pub.ByteCount > 0 && shardSize != pub.ByteCount {
			log.Warnf("dataset batch %s %s: shard size %d != recorded %d (offset %d) — refusing to serve", schemaName, batchID, shardSize, pub.ByteCount, pub.Offset)
			return nil, false, nil
		}
		if opts.IncludeBytes {
			var data []byte
			var readErr error
			if fromKubo {
				data, readErr = s.readHeldPublicationContent(pub.ShardCID, pub.ByteCount)
			} else {
				data, readErr = os.ReadFile(shardPath)
			}
			if readErr != nil {
				return nil, false, fmt.Errorf("read dataset shard %s: %w", pub.ShardCID, readErr)
			}
			if pub.ByteCount > 0 && int64(len(data)) != pub.ByteCount {
				log.Warnf("dataset batch %s %s: shard bytes %d != recorded %d (offset %d) — refusing to serve", schemaName, batchID, len(data), pub.ByteCount, pub.Offset)
				return nil, false, nil
			}
			if pub.ShardSHA256 != "" && sha256Hex(data) != pub.ShardSHA256 {
				log.Warnf("dataset batch %s %s: shard SHA-256 mismatch (offset %d) — refusing to serve", schemaName, batchID, pub.Offset)
				return nil, false, nil
			}
			stream = append(stream, data...)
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
		content.Bytes = stream
		content.FNV1a64 = flatsqlrt.FNV1a64WordFolded(stream)
	}
	return content, true, nil
}

// datasetBatchCompleted reports whether every window in publications belongs
// to the same recorded complete series revision whose total record count
// equals the sum of the windows' records. Used when the final window fills its
// limit (an exact multiple of the chunk size or a byte-budget-cut tail) so a
// verified complete batch is servable while a mid-import batch stays pending.
func (s *FlatSQLStore) datasetBatchCompleted(publications []DatasetShardPublication) (bool, error) {
	if len(publications) == 0 {
		return false, nil
	}
	var revision string
	var total, sum int64
	for start := 0; start < len(publications); start += 1000 {
		page := publications[start:min(start+1000, len(publications))]
		completions, err := s.DatasetPublicationCompletions(page)
		if err != nil {
			return false, err
		}
		for i, c := range completions {
			if c.State != "complete" || c.Revision == "" || c.TotalRecords <= 0 {
				return false, nil
			}
			if revision == "" {
				revision = c.Revision
				total = c.TotalRecords
			} else if c.Revision != revision || c.TotalRecords != total {
				return false, nil
			}
			sum += int64(page[i].RecordCount)
		}
	}
	return revision != "" && sum == total, nil
}
