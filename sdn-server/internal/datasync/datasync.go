// Package datasync is the record-scan and manifest logic behind POST
// /api/v1/data/scan and the flatsql-sync 2.0.0 ops. It knows no wire form;
// internal/syncwire encodes its pages as $QRP frames.
package datasync

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/spacedatanetwork/sdn-server/internal/storage"
)

const (
	DefaultLimit        = 100
	MaxQueryLimit       = 1000
	MaxSyncChunkLimit   = 50000
	DefaultQueryProfile = "ordered-offset-v1"
)

// ErrSnapshotChanged: records of a cursor walk's pinned snapshot left it
// before the walk served them, so the walk cannot return the whole snapshot.
// The reader restarts from the first page, which pins the lane's current
// head (stack #1569). A store/supersede between two pages does this: every
// batch but the kept one loses its source tags, the unread part of the old set
// leaves the lane, and the kept set lies above the pinned head. Before this
// error the last page simply came back without NEXT_CURSOR and the walk ended
// as if complete, with part of a set.
var ErrSnapshotChanged = errors.New("snapshot changed under the walk")

// SnapshotChangedCode is ErrSnapshotChanged's stable machine-readable code on
// the wire ($QRP ERROR_CODE).
const SnapshotChangedCode = "snapshot_changed"

// QueryRequest is one record-scan query, decoded from a $QRP request
// (internal/syncwire.ScanQuery) or built by an in-process caller.
type QueryRequest struct {
	Schema            string
	ProviderID        string
	SourceName        string
	BatchID           string
	ProducerPeerID    string
	ProducerPublicKey string
	PeerID            string
	Cursor            string
	ResumeCursor      string // $QRP RESUME_CURSOR (resume_cursor.go)
	SnapshotID        string
	Head              string
	HighWaterMark     string
	QueryProfile      string
	SyncFilter        string
	Search            string
	TotalCount        int64
	Limit             int
	Offset            int
	IncludeData       bool
}

// ScanResponse is the page summary Scan returns to in-process callers.
type ScanResponse struct {
	Schema        string
	Search        string
	TotalCount    int64
	Count         int
	Limit         int
	Cursor        string
	NextCursor    string
	SnapshotID    string
	Head          string
	HighWaterMark string
	ScanHash      string
	ChunkHash     string
	QueryProfile  string
}

// ManifestResponse is one lane's segment plan (the open-manifest op).
type ManifestResponse struct {
	ManifestID        string
	Schema            string
	ProviderID        string
	SourceName        string
	BatchID           string
	ProducerPeerID    string
	ProducerPublicKey string
	TotalCount        int64
	TotalBytes        int64
	SnapshotID        string
	Head              string
	HighWaterMark     string
	QueryProfile      string
	ArtifactBundles   []ArtifactBundle
	Segments          []ManifestSegment
}

type ArtifactBundle struct {
	Role         string
	CID          string
	ByteCount    int64
	SHA256       string
	Format       string
	SegmentStart int
	SegmentCount int
}

type ManifestSegment struct {
	Index        int
	Cursor       string
	NextCursor   string
	RowCount     int
	ByteCount    int64
	ChunkHash    string
	CID          string
	IndexCID     string
	ManifestCID  string
	PNMCID       string
	ShardSHA256  string
	IndexSHA256  string
	QuerySHA256  string
	FeedSequence int64
	PreviousHead string
	FeedHead     string
}

type Snapshot struct {
	SnapshotID    string
	Head          string
	HighWaterMark string
	MaxRowID      int64
}

func NormalizeSchema(req QueryRequest) string {
	return strings.TrimSpace(req.Schema)
}

func NormalizeQueryProfile(value string) string {
	if trimmed := strings.TrimSpace(value); trimmed != "" {
		return trimmed
	}
	return DefaultQueryProfile
}

func FilterFromRequest(req QueryRequest, limit, offset int) storage.RawRecordQuery {
	return storage.RawRecordQuery{
		SchemaName:        NormalizeSchema(req),
		ProviderID:        strings.TrimSpace(req.ProviderID),
		SourceName:        req.SourceName,
		BatchID:           strings.TrimSpace(req.BatchID),
		ProducerPeerID:    strings.TrimSpace(req.ProducerPeerID),
		ProducerPublicKey: strings.TrimSpace(req.ProducerPublicKey),
		PeerID:            strings.TrimSpace(req.PeerID),
		SyncFilter:        req.SyncFilter,
		Search:            strings.TrimSpace(req.Search),
		Limit:             limit,
		Offset:            offset,
	}
}

// Page is one scan page before any wire encoding: the records in row-id
// order, the snapshot they were read against and the cursors around them.
type Page struct {
	Schema        string
	Search        string
	TotalCount    int64
	Limit         int
	Cursor        string
	NextCursor    string
	ResumeCursor  string // last page only: resumes this query after this scan
	SnapshotID    string
	Head          string
	HighWaterMark string
	ChunkHash     string
	QueryProfile  string
}

// Scan answers one page with its summary (ScanPage plus the record count).
func Scan(store *storage.FlatSQLStore, req QueryRequest, maxLimit int) (*ScanResponse, []*storage.Record, error) {
	page, records, err := ScanPage(store, req, maxLimit)
	if err != nil {
		return nil, nil, err
	}
	return &ScanResponse{
		Schema:        page.Schema,
		Search:        page.Search,
		TotalCount:    page.TotalCount,
		Count:         len(records),
		Limit:         page.Limit,
		Cursor:        page.Cursor,
		NextCursor:    page.NextCursor,
		SnapshotID:    page.SnapshotID,
		Head:          page.Head,
		HighWaterMark: page.HighWaterMark,
		ScanHash:      page.ChunkHash,
		ChunkHash:     page.ChunkHash,
		QueryProfile:  page.QueryProfile,
	}, records, nil
}

// ScanPage reads one page of the rowid-snapshot scan. req.IncludeData
// hydrates the record bytes in the same read; otherwise records are refs.
func ScanPage(store *storage.FlatSQLStore, req QueryRequest, maxLimit int) (*Page, []*storage.Record, error) {
	return ScanPageContext(context.Background(), store, req, maxLimit)
}

// ScanPageContext is ScanPage for a reader that may leave: on a format 5
// store the page's engine reads (its count or head and its records) end when
// ctx ends.
func ScanPageContext(ctx context.Context, store *storage.FlatSQLStore, req QueryRequest, maxLimit int) (*Page, []*storage.Record, error) {
	if store == nil {
		return nil, nil, fmt.Errorf("FlatSQL store is unavailable")
	}
	schemaName := NormalizeSchema(req)
	if schemaName == "" {
		return nil, nil, fmt.Errorf("schema is required")
	}
	limit := req.Limit
	if limit <= 0 {
		limit = DefaultLimit
	}
	if maxLimit <= 0 || maxLimit > MaxSyncChunkLimit {
		maxLimit = MaxSyncChunkLimit
	}
	if limit > maxLimit {
		limit = maxLimit
	}
	hasProvidedSnapshot := req.TotalCount > 0 && strings.TrimSpace(req.SnapshotID) != "" && strings.TrimSpace(req.Head) != ""
	// v1 record sync speaks exactly one cursor: the rowid-snapshot cursor over
	// the global sdn_record_index sequence (WS7.3d). The legacy offset/
	// "ordered-offset-v1" mode and its version negotiation are removed.
	const offset = 0
	var cursor rawRecordCursor
	if strings.TrimSpace(req.Cursor) != "" {
		parsedCursor, ok, err := ParseRawRecordCursor(req.Cursor)
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			return nil, nil, fmt.Errorf("unsupported sync cursor: v1 uses the rowid-snapshot cursor only")
		}
		cursor = parsedCursor
	}

	filter := FilterFromRequest(req, limit, offset)
	queryHash := rawRecordQueryHash(filter, NormalizeQueryProfile(req.QueryProfile))
	if strings.TrimSpace(req.ResumeCursor) != "" {
		if strings.TrimSpace(req.Cursor) != "" {
			return nil, nil, fmt.Errorf("a scan request carries CURSOR or RESUME_CURSOR, not both")
		}
		after, err := openResumeCursor(store.ScanGeneration(), req.ResumeCursor, queryHash)
		if err != nil {
			return nil, nil, err
		}
		cursor = rawRecordCursor{AfterRowID: after, Resume: true}
	}
	if req.Cursor != "" && (cursor.QueryHash != "" || strings.TrimSpace(req.Search) != "" || strings.TrimSpace(req.SyncFilter) != "") && cursor.QueryHash != queryHash {
		return nil, nil, fmt.Errorf("cursor belongs to a different search or data source; restart from the first page")
	}
	if cursor.SnapshotID != "" && req.SnapshotID != "" && cursor.SnapshotID != strings.TrimSpace(req.SnapshotID) {
		return nil, nil, fmt.Errorf("cursor belongs to a different snapshot")
	}
	filter.UseRowIDCursor = true
	filter.AfterRowID = cursor.AfterRowID
	filter.MaxRowID = cursor.MaxRowID
	var totalCount int64
	var snapshot Snapshot
	if cursor.Resume {
		// A resume and its continuations never count: they pin the
		// sequence head and read forward from the issuing scan's boundary,
		// so they cost the records stored since, not the feed. TOTAL_COUNT
		// is 0 (unknown).
		if filter.MaxRowID <= 0 {
			head, err := store.RecordSequenceHead(ctx, filter)
			if err != nil {
				return nil, nil, err
			}
			filter.MaxRowID = max(head, filter.AfterRowID)
		}
		id := FirstNonEmpty(cursor.SnapshotID, resumeSnapshotID(queryHash, filter.AfterRowID, filter.MaxRowID))
		snapshot = Snapshot{SnapshotID: id, Head: id, MaxRowID: filter.MaxRowID}
	} else if strings.TrimSpace(req.Search) != "" {
		// Search continuations validate the entire bounded result, including
		// records served on earlier pages. New arrivals lie past MaxRowID.
		snapshotFilter := filter
		snapshotFilter.AfterRowID = 0
		count, head, err := store.RawRecordSnapshotContext(ctx, snapshotFilter)
		if err != nil {
			return nil, nil, err
		}
		totalCount = count
		snapshot = snapshotFromHead(snapshotFilter, count, NormalizeQueryProfile(req.QueryProfile), head)
		if cursor.SnapshotID != "" && cursor.SnapshotID != snapshot.SnapshotID {
			return nil, nil, fmt.Errorf("search results changed; refresh to start from the first page")
		}
		filter.MaxRowID = snapshot.MaxRowID
	} else if hasProvidedSnapshot {
		totalCount = req.TotalCount
		snapshot = Snapshot{
			SnapshotID:    strings.TrimSpace(req.SnapshotID),
			Head:          strings.TrimSpace(req.Head),
			HighWaterMark: strings.TrimSpace(req.HighWaterMark),
			MaxRowID:      cursor.MaxRowID,
		}
		// A provided snapshot may not carry the rowid boundary (e.g. the
		// open-manifest segment fan-out, or a first read-chunk that reuses
		// snapshot metadata). Derive it live from the global index cursor —
		// a cheap MAX(idx.rowid) — rather than requiring the client to resend
		// it. The reused snapshot's identity metadata is still honored.
		if filter.MaxRowID <= 0 {
			head, err := store.RawRecordHeadContext(ctx, filter)
			if err != nil {
				return nil, nil, err
			}
			filter.MaxRowID = head.MaxRowID
			snapshot.MaxRowID = head.MaxRowID
		}
	} else {
		var err error
		var recordHead storage.RawRecordHead
		totalCount, recordHead, err = store.RawRecordSnapshotContext(ctx, filter)
		if err != nil {
			return nil, nil, err
		}
		snapshot = snapshotFromHead(filter, totalCount, NormalizeQueryProfile(req.QueryProfile), recordHead)
		// A bounded continuation keeps its snapshot identity even when the
		// caller omits the total and we count only the remaining range.
		// The query hash above binds search and source filters to the cursor.
		if cursor.MaxRowID > 0 && cursor.SnapshotID != "" {
			snapshot.SnapshotID = cursor.SnapshotID
			snapshot.Head = FirstNonEmpty(strings.TrimSpace(req.Head), cursor.SnapshotID)
			snapshot.HighWaterMark = strings.TrimSpace(req.HighWaterMark)
		}
		filter.MaxRowID = snapshot.MaxRowID
	}
	// A full walk pins its snapshot and counts it on its first page; its
	// continuations carry that count (walkTotal) and the records served so
	// far, so the last page can refuse to end the walk short (stack #1569).
	walkTotal := cursor.SnapshotTotal
	if strings.TrimSpace(req.Cursor) == "" && !cursor.Resume && !hasProvidedSnapshot && strings.TrimSpace(req.Search) == "" {
		walkTotal = totalCount
	}
	var records []*storage.Record
	var err error
	if req.IncludeData {
		records, err = store.QueryRawRecordsContext(ctx, filter, true)
	} else {
		records, err = store.QueryRawRecordMetadata(ctx, filter)
	}
	if err != nil {
		return nil, nil, err
	}
	served := cursor.Served + int64(len(records))
	encode := func(afterRowID, served int64) string {
		return encodeRawRecordCursor(rawRecordCursor{AfterRowID: afterRowID, MaxRowID: filter.MaxRowID,
			SnapshotID: snapshot.SnapshotID, QueryHash: queryHash, TotalCount: totalCount, Resume: cursor.Resume,
			SnapshotTotal: walkTotal, Served: served})
	}
	nextCursor := ""
	if len(records) > 0 {
		lastRowID := records[len(records)-1].RowID
		if len(records) >= limit && filter.MaxRowID > 0 && lastRowID < filter.MaxRowID {
			nextCursor = encode(lastRowID, served)
		}
	}
	if nextCursor == "" && walkTotal > 0 && served < walkTotal {
		// The pinned snapshot lost records the walk had not served yet (a
		// supersede between two pages): ending here would hand the reader
		// part of a set as if it were all of it.
		return nil, nil, SnapshotChangedError(served, walkTotal)
	}
	resumeCursor := ""
	if nextCursor == "" {
		// Every record through the pinned boundary has been served.
		resumeCursor = issueResumeCursor(store.ScanGeneration(), max(filter.MaxRowID, filter.AfterRowID), queryHash)
	}
	return &Page{
		Schema:        schemaName,
		Search:        strings.TrimSpace(req.Search),
		TotalCount:    totalCount,
		Limit:         limit,
		Cursor:        encode(filter.AfterRowID, cursor.Served),
		NextCursor:    nextCursor,
		ResumeCursor:  resumeCursor,
		SnapshotID:    snapshot.SnapshotID,
		Head:          snapshot.Head,
		HighWaterMark: snapshot.HighWaterMark,
		ChunkHash:     ScanHash(schemaName, records),
		QueryProfile:  NormalizeQueryProfile(req.QueryProfile),
	}, records, nil
}

func OpenManifest(store *storage.FlatSQLStore, req QueryRequest, maxLimit int) (*ManifestResponse, error) {
	if store == nil {
		return nil, fmt.Errorf("FlatSQL store is unavailable")
	}
	schemaName := NormalizeSchema(req)
	if schemaName == "" {
		return nil, fmt.Errorf("schema is required")
	}
	segmentLimit := req.Limit
	if segmentLimit <= 0 {
		segmentLimit = MaxSyncChunkLimit
	}
	if maxLimit <= 0 || maxLimit > MaxSyncChunkLimit {
		maxLimit = MaxSyncChunkLimit
	}
	if segmentLimit > maxLimit {
		segmentLimit = maxLimit
	}
	queryProfile := NormalizeQueryProfile(req.QueryProfile)
	hasSyncFilter := strings.TrimSpace(req.SyncFilter) != "" || strings.TrimSpace(req.Search) != ""
	if queryProfile == storage.DatasetPublicationQueryProfile && !hasSyncFilter {
		publishedManifest, err := OpenPublishedManifest(store, req, queryProfile, maxLimit)
		if err != nil {
			return nil, err
		}
		if publishedManifest != nil {
			return publishedManifest, nil
		}

		publishedLimit, found, err := store.FindLargestDatasetShardPublicationLimit(storage.DatasetShardPublicationQuery{
			SchemaName:   schemaName,
			ProviderID:   strings.TrimSpace(req.ProviderID),
			SourceName:   req.SourceName,
			BatchID:      strings.TrimSpace(req.BatchID),
			QueryProfile: queryProfile,
		})
		if err != nil {
			return nil, err
		}
		if found && publishedLimit > 0 && publishedLimit <= maxLimit {
			segmentLimit = publishedLimit
		}
	}

	filter := FilterFromRequest(req, segmentLimit, 0)
	totalCount, err := store.CountRawRecords(filter)
	if err != nil {
		return nil, err
	}
	snapshot, err := SnapshotForFilter(store, filter, totalCount, NormalizeQueryProfile(req.QueryProfile))
	if err != nil {
		return nil, err
	}

	segments := make([]ManifestSegment, 0)
	var totalBytes int64
	// Segments chain by the rowid-snapshot cursor (v1 record sync has no offset
	// mode). `offset` is a running record count kept only for matching a
	// published dataset shard to its segment (shard publications are keyed by
	// offset+limit).
	cursor := ""
	for offset, index := 0, 0; ; index++ {
		segmentReq := req
		segmentReq.Limit = segmentLimit
		segmentReq.Offset = 0
		segmentReq.Cursor = cursor
		segmentReq.TotalCount = totalCount
		segmentReq.SnapshotID = snapshot.SnapshotID
		segmentReq.Head = snapshot.Head
		segmentReq.HighWaterMark = snapshot.HighWaterMark
		scan, records, err := Scan(store, segmentReq, maxLimit)
		if err != nil {
			return nil, err
		}
		if len(records) == 0 {
			break
		}
		byteCount := int64(0)
		for _, record := range records {
			byteCount += RecordSizeBytes(record)
		}
		segment := ManifestSegment{
			Index:      index,
			Cursor:     scan.Cursor,
			NextCursor: scan.NextCursor,
			RowCount:   len(records),
			ByteCount:  byteCount,
			ChunkHash:  scan.ChunkHash,
		}
		if !hasSyncFilter {
			if publication, found, err := findDatasetShardPublicationForSegment(store, storage.DatasetShardPublicationQuery{
				SchemaName:   schemaName,
				ProviderID:   strings.TrimSpace(req.ProviderID),
				SourceName:   req.SourceName,
				BatchID:      strings.TrimSpace(req.BatchID),
				QueryProfile: queryProfile,
				Offset:       offset,
				Limit:        segmentLimit,
				RecordCount:  len(records),
			}); err != nil {
				return nil, err
			} else if found {
				segment.CID = publication.ShardCID
				segment.IndexCID = publication.IndexCID
				segment.ManifestCID = publication.ManifestCID
				segment.PNMCID = publication.PNMCID
				segment.ShardSHA256 = publication.ShardSHA256
				segment.IndexSHA256 = publication.IndexSHA256
				segment.QuerySHA256 = publication.QuerySHA256
				if publication.ResultSHA256 != "" {
					segment.ChunkHash = publication.ResultSHA256
				}
				if publication.ByteCount > 0 {
					segment.ByteCount = publication.ByteCount
				}
			}
		}
		totalBytes += segment.ByteCount
		segments = append(segments, segment)
		offset += len(records)
		if scan.NextCursor == "" {
			break
		}
		cursor = scan.NextCursor
	}

	manifest := &ManifestResponse{
		Schema:            schemaName,
		ProviderID:        strings.TrimSpace(req.ProviderID),
		SourceName:        req.SourceName,
		BatchID:           strings.TrimSpace(req.BatchID),
		ProducerPeerID:    strings.TrimSpace(req.ProducerPeerID),
		ProducerPublicKey: strings.TrimSpace(req.ProducerPublicKey),
		TotalCount:        totalCount,
		TotalBytes:        totalBytes,
		SnapshotID:        snapshot.SnapshotID,
		Head:              snapshot.Head,
		HighWaterMark:     snapshot.HighWaterMark,
		QueryProfile:      queryProfile,
		Segments:          segments,
	}
	manifest.ManifestID = ManifestHash(manifest)
	return manifest, nil
}

func OpenPublishedManifest(store *storage.FlatSQLStore, req QueryRequest, queryProfile string, maxLimit int) (*ManifestResponse, error) {
	schemaName := NormalizeSchema(req)
	requestedBatchID := strings.TrimSpace(req.BatchID)
	publications, err := store.ListDatasetShardPublications(storage.DatasetShardPublicationQuery{
		SchemaName:   schemaName,
		ProviderID:   strings.TrimSpace(req.ProviderID),
		SourceName:   req.SourceName,
		BatchID:      requestedBatchID,
		QueryProfile: queryProfile,
	})
	if err != nil {
		return nil, err
	}
	publications = publishedManifestPublicationsForRequest(publications, requestedBatchID)
	if len(publications) == 0 {
		return nil, nil
	}
	manifestBatchID := publications[0].BatchID

	var totalCount int64
	var totalBytes int64
	for _, publication := range publications {
		totalCount += int64(publication.RecordCount)
		totalBytes += publication.ByteCount
	}

	segments := make([]ManifestSegment, 0, len(publications))
	for index, publication := range publications {
		chunkHash := publication.ResultSHA256
		if chunkHash == "" {
			chunkHash = publication.ShardSHA256
		}
		nextCursor := ""
		if index+1 < len(publications) {
			nextCursor = EncodeCursor(publications[index+1].Offset)
		}
		segments = append(segments, ManifestSegment{
			Index:        index,
			Cursor:       EncodeCursor(publication.Offset),
			NextCursor:   nextCursor,
			RowCount:     publication.RecordCount,
			ByteCount:    publication.ByteCount,
			ChunkHash:    chunkHash,
			CID:          publication.ShardCID,
			IndexCID:     publication.IndexCID,
			ManifestCID:  publication.ManifestCID,
			PNMCID:       publication.PNMCID,
			ShardSHA256:  publication.ShardSHA256,
			IndexSHA256:  publication.IndexSHA256,
			QuerySHA256:  publication.QuerySHA256,
			FeedSequence: publication.FeedSequence,
			PreviousHead: publication.PreviousHead,
			FeedHead:     publication.FeedHead,
		})
	}

	head := PublishedFeedHead(schemaName, strings.TrimSpace(req.ProviderID), req.SourceName, manifestBatchID, queryProfile, publications)
	highWater := PublishedFeedHighWaterMark(publications, totalCount, totalBytes)
	manifestReq := req
	manifestReq.BatchID = manifestBatchID
	artifactBundles, err := publishedManifestArtifactBundles(store, manifestReq, queryProfile, head, highWater, len(segments), totalCount)
	if err != nil {
		return nil, err
	}
	manifest := &ManifestResponse{
		Schema:            schemaName,
		ProviderID:        strings.TrimSpace(req.ProviderID),
		SourceName:        req.SourceName,
		BatchID:           manifestBatchID,
		ProducerPeerID:    strings.TrimSpace(req.ProducerPeerID),
		ProducerPublicKey: strings.TrimSpace(req.ProducerPublicKey),
		TotalCount:        totalCount,
		TotalBytes:        totalBytes,
		SnapshotID:        head,
		Head:              head,
		HighWaterMark:     highWater,
		QueryProfile:      queryProfile,
		ArtifactBundles:   artifactBundles,
		Segments:          segments,
	}
	manifest.ManifestID = ManifestHash(manifest)
	return manifest, nil
}

func publishedManifestPublicationsForRequest(publications []storage.DatasetShardPublication, requestedBatchID string) []storage.DatasetShardPublication {
	if strings.TrimSpace(requestedBatchID) != "" || len(publications) == 0 {
		return publications
	}
	latestBatchID := publications[0].BatchID
	latestPublishedAt := publications[0].PublishedAt
	latestSequence := publications[0].FeedSequence
	for _, publication := range publications[1:] {
		if publication.PublishedAt.After(latestPublishedAt) ||
			(publication.PublishedAt.Equal(latestPublishedAt) && publication.FeedSequence > latestSequence) {
			latestBatchID = publication.BatchID
			latestPublishedAt = publication.PublishedAt
			latestSequence = publication.FeedSequence
		}
	}
	selected := publications[:0]
	for _, publication := range publications {
		if publication.BatchID == latestBatchID {
			selected = append(selected, publication)
		}
	}
	return selected
}

func publishedManifestArtifactBundles(store *storage.FlatSQLStore, req QueryRequest, queryProfile, feedHead, highWaterMark string, segmentCount int, totalCount int64) ([]ArtifactBundle, error) {
	requestedBatchID := strings.TrimSpace(req.BatchID)
	entries, err := store.ListPinLedgerEntries(storage.PinLedgerQuery{
		SchemaName:        NormalizeSchema(req),
		ProviderID:        strings.TrimSpace(req.ProviderID),
		SourceName:        req.SourceName,
		BatchID:           requestedBatchID,
		QueryProfile:      queryProfile,
		Role:              "shard-group-car",
		VerificationState: "verified",
	})
	if err != nil {
		return nil, fmt.Errorf("list published shard CAR bundles: %w", err)
	}
	seen := map[string]bool{}
	bundles := make([]ArtifactBundle, 0, len(entries))
	for _, entry := range entries {
		cidValue := strings.TrimSpace(entry.CID)
		if cidValue == "" || seen[cidValue] {
			continue
		}
		if feedHead != "" && entry.Head != feedHead && entry.SnapshotID != feedHead &&
			(entry.SegmentCount <= 0 || entry.HighWaterMark == "" || entry.HighWaterMark != highWaterMark) {
			continue
		}
		segmentStart := entry.SegmentStart
		bundleSegmentCount := entry.SegmentCount
		if bundleSegmentCount <= 0 {
			if totalCount <= 0 || entry.RowCount < totalCount {
				continue
			}
			segmentStart = 0
			bundleSegmentCount = segmentCount
		}
		if segmentStart < 0 || segmentStart >= segmentCount || bundleSegmentCount <= 0 {
			continue
		}
		if segmentStart+bundleSegmentCount > segmentCount {
			bundleSegmentCount = segmentCount - segmentStart
		}
		seen[cidValue] = true
		bundles = append(bundles, ArtifactBundle{
			Role:         "shard-group-car",
			CID:          cidValue,
			ByteCount:    entry.ByteCount,
			SHA256:       entry.ByteHash,
			Format:       "car-v1",
			SegmentStart: segmentStart,
			SegmentCount: bundleSegmentCount,
		})
	}
	sort.Slice(bundles, func(i, j int) bool {
		if bundles[i].SegmentStart != bundles[j].SegmentStart {
			return bundles[i].SegmentStart < bundles[j].SegmentStart
		}
		return bundles[i].CID < bundles[j].CID
	})
	return bundles, nil
}

func findDatasetShardPublicationForSegment(store *storage.FlatSQLStore, query storage.DatasetShardPublicationQuery) (storage.DatasetShardPublication, bool, error) {
	limits := []int{query.Limit}
	if query.RecordCount > 0 && query.RecordCount < query.Limit {
		limits = append(limits, query.RecordCount)
	}
	for _, limit := range limits {
		nextQuery := query
		nextQuery.Limit = limit
		publication, found, err := store.FindDatasetShardPublication(nextQuery)
		if err != nil || found {
			return publication, found, err
		}
	}
	return storage.DatasetShardPublication{}, false, nil
}

func SnapshotForFilter(store *storage.FlatSQLStore, filter storage.RawRecordQuery, totalCount int64, queryProfile string) (Snapshot, error) {
	head, err := store.RawRecordHead(filter)
	if err != nil {
		return Snapshot{}, err
	}
	return snapshotFromHead(filter, totalCount, queryProfile, head), nil
}

func snapshotFromHead(filter storage.RawRecordQuery, totalCount int64, queryProfile string, head storage.RawRecordHead) Snapshot {
	queryProfile = NormalizeQueryProfile(queryProfile)
	highWater := fmt.Sprintf("%d:%d:%d:%d", head.MaxRecordTimestampUnix, head.MaxSourceUpdatedAtUnix, head.MaxCreatedAtUnix, totalCount)
	hash := sha256.New()
	_, _ = fmt.Fprintf(
		hash,
		"%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%d\x00%d\x00%d\x00%d\x00%d\x00%d",
		filter.SchemaName,
		filter.ProviderID,
		filter.SourceName,
		filter.BatchID,
		filter.ProducerPeerID,
		filter.ProducerPublicKey,
		filter.PeerID,
		rawRecordQueryHash(filter, queryProfile),
		totalCount,
		head.TotalBytes,
		head.MaxRecordTimestampUnix,
		head.MaxSourceUpdatedAtUnix,
		head.MaxCreatedAtUnix,
		head.MaxRowID,
	)
	id := hex.EncodeToString(hash.Sum(nil))
	return Snapshot{
		SnapshotID:    id,
		Head:          id,
		HighWaterMark: highWater,
		MaxRowID:      head.MaxRowID,
	}
}

func ScanHash(schemaName string, records []*storage.Record) string {
	hash := sha256.New()
	for _, rec := range records {
		_, _ = fmt.Fprintf(
			hash,
			"%s\x00%s\x00%s\x00%d\x00%s\x00%s\x00%s\x00%s\x00%s\n",
			schemaName,
			rec.CID,
			rec.PeerID,
			RecordSizeBytes(rec),
			rec.SourceTags.ProviderID,
			rec.SourceTags.SourceName,
			rec.SourceTags.BatchID,
			rec.SourceTags.ProducerPeerID,
			rec.SourceTags.ProducerPublicKey,
		)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func ManifestHash(manifest *ManifestResponse) string {
	hash := sha256.New()
	if manifest == nil {
		return hex.EncodeToString(hash.Sum(nil))
	}
	_, _ = fmt.Fprintf(
		hash,
		"%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%d\x00%d\x00%s\x00%s\x00%s\n",
		manifest.Schema,
		manifest.ProviderID,
		manifest.SourceName,
		manifest.BatchID,
		manifest.ProducerPeerID,
		manifest.ProducerPublicKey,
		manifest.QueryProfile,
		manifest.TotalCount,
		manifest.TotalBytes,
		manifest.SnapshotID,
		manifest.Head,
		manifest.HighWaterMark,
	)
	for _, segment := range manifest.Segments {
		_, _ = fmt.Fprintf(
			hash,
			"%d\x00%s\x00%s\x00%d\x00%d\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s\n",
			segment.Index,
			segment.Cursor,
			segment.NextCursor,
			segment.RowCount,
			segment.ByteCount,
			segment.ChunkHash,
			segment.CID,
			segment.IndexCID,
			segment.ManifestCID,
			segment.PNMCID,
			segment.ShardSHA256,
			segment.IndexSHA256,
			segment.QuerySHA256,
		)
	}
	for _, bundle := range manifest.ArtifactBundles {
		_, _ = fmt.Fprintf(
			hash,
			"%s\x00%s\x00%d\x00%s\x00%s\x00%d\x00%d\n",
			bundle.Role,
			bundle.CID,
			bundle.ByteCount,
			bundle.SHA256,
			bundle.Format,
			bundle.SegmentStart,
			bundle.SegmentCount,
		)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func PublishedFeedHead(schemaName, providerID, sourceName, batchID, queryProfile string, publications []storage.DatasetShardPublication) string {
	if len(publications) > 0 {
		if head := strings.TrimSpace(publications[len(publications)-1].FeedHead); head != "" {
			return head
		}
	}
	hash := sha256.New()
	_, _ = fmt.Fprintf(hash, "sdn-dataset-feed-log-v1\x00%s\x00%s\x00%s\x00%s\x00%s\x00%d\n", schemaName, providerID, sourceName, batchID, queryProfile, len(publications))
	for _, publication := range publications {
		_, _ = fmt.Fprintf(
			hash,
			"%d\x00%d\x00%d\x00%d\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%d\x00%s\x00%s\x00%d\n",
			publication.Offset,
			publication.Limit,
			publication.RecordCount,
			publication.ByteCount,
			publication.ShardCID,
			publication.IndexCID,
			publication.ManifestCID,
			publication.PNMCID,
			publication.ShardSHA256,
			publication.IndexSHA256,
			publication.QuerySHA256,
			publication.ResultSHA256,
			publication.PublishedAt.UTC().Unix(),
			publication.PreviousHead,
			publication.FeedHead,
			publication.FeedSequence,
		)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func PublishedFeedHighWaterMark(publications []storage.DatasetShardPublication, totalCount, totalBytes int64) string {
	var newest int64
	for _, publication := range publications {
		if ts := publication.PublishedAt.UTC().Unix(); ts > newest {
			newest = ts
		}
	}
	return fmt.Sprintf("published-feed-v1:%d:%d:%d:%d", newest, len(publications), totalCount, totalBytes)
}

func RecordSizeBytes(rec *storage.Record) int64 {
	if len(rec.Data) > 0 {
		return int64(len(rec.Data))
	}
	if rec.RecordLength > 0 {
		return rec.RecordLength
	}
	return 0
}

func EncodeCursor(offset int) string {
	if offset < 0 {
		offset = 0
	}
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.Itoa(offset)))
}

type rawRecordCursor struct {
	Version    int    `json:"v"`
	Mode       string `json:"mode"`
	AfterRowID int64  `json:"after_row_id"`
	MaxRowID   int64  `json:"max_row_id"`
	SnapshotID string `json:"snapshot_id,omitempty"`
	QueryHash  string `json:"query_hash,omitempty"`
	// TotalCount is the snapshot's match count, carried so a continuation
	// page does not count again.
	TotalCount int64 `json:"total_count,omitempty"`
	// Resume marks a page of a scan resumed from a RESUME_CURSOR: it never
	// counts (ScanPage).
	Resume bool `json:"resume,omitempty"`
	// SnapshotTotal is the match count of the snapshot a full walk pinned on
	// its first page, and Served how many records the walk has served
	// through the page that issued this cursor: the walk's last page checks
	// one against the other (ErrSnapshotChanged). A walk that starts from a
	// reused snapshot (a manifest segment, a resume, a search) carries no
	// SnapshotTotal and is not checked.
	SnapshotTotal int64 `json:"snapshot_total,omitempty"`
	Served        int64 `json:"served,omitempty"`
}

func rawRecordQueryHash(filter storage.RawRecordQuery, profile string) string {
	// JSON framing avoids ambiguous delimiters in source identifiers or text.
	raw, _ := json.Marshal([]string{filter.SchemaName, filter.CID,
		filter.ProviderID, filter.SourceName, filter.BatchID, filter.ProducerPeerID,
		filter.ProducerPublicKey, filter.PeerID, strings.TrimSpace(filter.SyncFilter),
		strings.TrimSpace(filter.Search), NormalizeQueryProfile(profile)})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func EncodeRawRecordCursor(afterRowID, maxRowID int64, snapshotID string, queryHash ...string) string {
	cursor := rawRecordCursor{AfterRowID: afterRowID, MaxRowID: maxRowID, SnapshotID: snapshotID}
	if len(queryHash) > 0 {
		cursor.QueryHash = queryHash[0]
	}
	return encodeRawRecordCursor(cursor)
}

// EncodeRawRecordCursorTotal is EncodeRawRecordCursor carrying the snapshot's
// match count, so a continuation page reads it instead of counting again.
func EncodeRawRecordCursorTotal(afterRowID, maxRowID, totalCount int64, snapshotID, queryHash string) string {
	return encodeRawRecordCursor(rawRecordCursor{AfterRowID: afterRowID, MaxRowID: maxRowID, SnapshotID: snapshotID,
		QueryHash: queryHash, TotalCount: max(totalCount, 0)})
}

// EncodeRawRecordCursorWalk is EncodeRawRecordCursorTotal for a full walk: it
// also carries the snapshot's count from the walk's first page and the records
// served so far, so the walk's last page can refuse to end short
// (ErrSnapshotChanged; storage.index_page uses it).
func EncodeRawRecordCursorWalk(afterRowID, maxRowID, totalCount int64, snapshotID, queryHash string, snapshotTotal, served int64) string {
	return encodeRawRecordCursor(rawRecordCursor{AfterRowID: afterRowID, MaxRowID: maxRowID, SnapshotID: snapshotID,
		QueryHash: queryHash, TotalCount: max(totalCount, 0), SnapshotTotal: max(snapshotTotal, 0), Served: max(served, 0)})
}

// SnapshotChangedError is ErrSnapshotChanged with the walk's counts. Its text
// starts with SnapshotChangedCode, so a reader that only sees a message (a
// module's host call) can still tell "restart the walk" from "the read
// failed".
func SnapshotChangedError(found, total int64) error {
	return fmt.Errorf("%s: %w: the walk found %d of the snapshot's %d records; restart from the first page",
		SnapshotChangedCode, ErrSnapshotChanged, found, total)
}

func encodeRawRecordCursor(cursor rawRecordCursor) string {
	if cursor.AfterRowID < 0 {
		cursor.AfterRowID = 0
	}
	cursor.Version, cursor.Mode = 1, "rowid-snapshot"
	cursor.SnapshotID = strings.TrimSpace(cursor.SnapshotID)
	raw, err := json.Marshal(cursor)
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

// CursorSnapshot returns the snapshot identity and match count a cursor
// carries, so a caller can resume a paged scan without counting again.
// ok is false for an empty or foreign cursor.
func CursorSnapshot(cursor string) (snapshotID string, totalCount int64, ok bool) {
	parsed, found, err := ParseRawRecordCursor(cursor)
	if err != nil || !found || parsed.SnapshotID == "" || parsed.TotalCount <= 0 {
		return "", 0, false
	}
	return parsed.SnapshotID, parsed.TotalCount, true
}

func ParseRawRecordCursor(cursor string) (rawRecordCursor, bool, error) {
	trimmed := strings.TrimSpace(cursor)
	if trimmed == "" {
		return rawRecordCursor{}, false, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(trimmed)
	if err != nil {
		return rawRecordCursor{}, false, nil
	}
	if len(raw) == 0 || raw[0] != '{' {
		return rawRecordCursor{}, false, nil
	}
	var parsed rawRecordCursor
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return rawRecordCursor{}, false, fmt.Errorf("invalid cursor")
	}
	if parsed.Version != 1 || parsed.Mode != "rowid-snapshot" || parsed.AfterRowID < 0 || parsed.MaxRowID < 0 {
		return rawRecordCursor{}, false, fmt.Errorf("invalid cursor")
	}
	if parsed.MaxRowID > 0 && parsed.AfterRowID > parsed.MaxRowID {
		return rawRecordCursor{}, false, fmt.Errorf("invalid cursor")
	}
	return parsed, true, nil
}

func ParseCursor(cursor string) (int, error) {
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(cursor))
	if err != nil {
		return 0, fmt.Errorf("invalid cursor")
	}
	offset, err := strconv.Atoi(string(raw))
	if err != nil || offset < 0 {
		return 0, fmt.Errorf("invalid cursor")
	}
	return offset, nil
}

func FirstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
