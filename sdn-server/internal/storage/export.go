package storage

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"
)

// DatasetExport describes a deterministic local dataset export.
type DatasetExport struct {
	SchemaName       string
	RecordCount      int
	QuerySelection   DPMQuerySelection
	RecordWindow     *DatasetRecordWindow
	CanonicalQuery   string
	QuerySHA256      string
	ResultSHA256     string
	ShardPath        string
	ShardSHA256      string
	ShardCID         string
	ShardBytes       int64
	IndexPath        string
	IndexSHA256      string
	IndexCID         string
	IndexBytes       int64
	SourceBatches    []DatasetExportSourceBatch
	ContentKeyID     string
	EncryptionPolicy string
	// StaleFiles are existing identical files the export reused whose time it
	// could not refresh (refreshReusedExportFile).
	StaleFiles []string
}

// DatasetExportRecord is one already-materialized FlatBuffer record to include
// in a dataset export without first inserting it into a FlatSQL store.
type DatasetExportRecord struct {
	load       func() ([]byte, error)
	CID        string
	Data       []byte
	SourceTags SourceTags
}

// DatasetExportIndex is the replayable query/index sidecar for a shard.
type DatasetExportIndex struct {
	PublicationCutoff          uint64   `json:"publicationCutoff,omitempty"`
	PublicationSourceCutoff    uint64   `json:"publicationSourceCutoff,omitempty"`
	PublicationSourceSequences []uint64 `json:"publicationSourceSequences,omitempty"`

	Version      int                          `json:"version"`
	SchemaName   string                       `json:"schemaName"`
	ProviderID   string                       `json:"providerId,omitempty"`
	SourceName   string                       `json:"sourceName,omitempty"`
	BatchID      string                       `json:"batchId,omitempty"`
	QuerySHA256  string                       `json:"querySha256"`
	ResultSHA256 string                       `json:"resultSha256"`
	ShardSHA256  string                       `json:"shardSha256"`
	ShardCID     string                       `json:"shardCid"`
	ShardFile    string                       `json:"shardFile"`
	RecordCount  int                          `json:"recordCount"`
	Records      []DatasetExportIndexRecord   `json:"records"`
	Indexes      DatasetExportMaterializedMap `json:"indexes"`
}

// DatasetExportSourceBatch summarizes one source batch used by an export.
//
// License/LicenseURL/Citation map 1:1 onto DPMSourceBatch LICENSE /
// LICENSE_URL / CITATION and are bound under the provider signature. The DPM
// schema has no share-alike field, so ShareAlike is carried here for node-side
// policy and the provenance sidecar only — it is never written into the DPM.
type DatasetExportSourceBatch struct {
	ProviderID       string `json:"providerId,omitempty"`
	SourceName       string `json:"sourceName,omitempty"`
	SourceURL        string `json:"sourceUrl,omitempty"`
	SourceSHA256     string `json:"sourceSha256,omitempty"`
	HTTPETag         string `json:"httpEtag,omitempty"`
	HTTPLastModified string `json:"httpLastModified,omitempty"`
	RetrievedAt      string `json:"retrievedAt,omitempty"`
	ParserVersion    string `json:"parserVersion,omitempty"`
	ContentKeyID     string `json:"contentKeyId,omitempty"`
	RecordCount      uint64 `json:"recordCount"`
	License          string `json:"license,omitempty"`
	LicenseURL       string `json:"licenseUrl,omitempty"`
	Citation         string `json:"citation,omitempty"`
	ShareAlike       bool   `json:"shareAlike,omitempty"`
}

// DatasetExportIndexRecord records byte offsets and indexed fields for one shard entry.
// CID is the store's record ID (the record bytes); FrameCID is the raw CIDv1
// (sha2-256) of the shard frame [4-byte LE length][record], which is the CID
// SDS $CAT RECORD_CID names.
type DatasetExportIndexRecord struct {
	CID           string     `json:"cid"`
	FrameCID      string     `json:"frameCid,omitempty"`
	Offset        int64      `json:"offset"`
	Length        int64      `json:"length"`
	NoradCatID    *uint32    `json:"noradCatId,omitempty"`
	EntityID      string     `json:"entityId,omitempty"`
	ObjectType    string     `json:"objectType,omitempty"`
	OpsStatusCode string     `json:"opsStatusCode,omitempty"`
	EpochUnix     *int64     `json:"epochUnix,omitempty"`
	EpochDay      string     `json:"epochDay,omitempty"`
	SourceTags    SourceTags `json:"sourceTags"`
}

// DatasetExportMaterializedMap stores compact query indexes for shard consumers.
type DatasetExportMaterializedMap struct {
	ByNORAD         map[string][]int `json:"byNorad,omitempty"`
	ByEntityID      map[string][]int `json:"byEntityId,omitempty"`
	ByObjectType    map[string][]int `json:"byObjectType,omitempty"`
	ByOpsStatusCode map[string][]int `json:"byOpsStatusCode,omitempty"`
	CAReadyResident []int            `json:"caReadyResident,omitempty"`
	ActivePayloads  []int            `json:"activePayloads,omitempty"`
}

// ExportDatasetWindow writes a native FlatSQL size-prefixed FlatBuffer shard
// and a deterministic materialized index for an indexed FlatSQL query.
func (s *FlatSQLStore) ExportDatasetWindow(outputDir string, filter IndexedRecordQuery) (*DatasetExport, error) {
	if outputDir == "" {
		return nil, fmt.Errorf("output dir is required")
	}
	if filter.SchemaName == "" {
		return nil, fmt.Errorf("schema name is required")
	}
	selection := filter.Selection
	if selection == nil {
		var err error
		selection, err = s.SelectPublication(filter.SchemaName, filter.ProviderID, filter.SourceName, filter.BatchID)
		defer selection.Close()
		if err != nil {
			return nil, err
		}
	}
	if selection != nil {
		filter.Selection = selection
		if filter.TotalRecordCount == nil {
			total := uint64(len(selection.refs))
			filter.TotalRecordCount = &total
		}
		records, err := selection.window(filter)
		if err != nil {
			return nil, err
		}
		ex, err := ExportDatasetRecords(outputDir, filter, records)
		if err != nil {
			return nil, err
		}
		if err = s.attachSourceBatchLicenses(ex); err != nil {
			return nil, err
		}
		return ex, nil
	}
	var records []*Record
	var err error
	if filter.CIDs != nil {
		b, ok := s.rb.(format4Backend)
		if !ok {
			return nil, fmt.Errorf("an export by CID needs a format-4 store")
		}
		records, err = b.indexedRecordsByCID(filter)
	} else {
		records, err = s.QueryIndexedRecords(filter)
	}
	if err != nil {
		return nil, err
	}
	if len(records) == 0 {
		return nil, fmt.Errorf("no records match export query")
	}
	if filter.TotalRecordCount == nil && (filter.Limit > 0 || filter.Offset > 0) {
		if filter.Offset == 0 && (filter.Limit == 0 || len(records) < filter.Limit) {
			total := uint64(len(records))
			filter.TotalRecordCount = &total
		} else if filter.CIDs == nil {
			total, countErr := s.countMatchingExportRecords(filter)
			if countErr != nil {
				return nil, fmt.Errorf("count matching export records: %w", countErr)
			}
			filter.TotalRecordCount = &total
		}
	}

	sourceTags := make([]SourceTags, len(records))
	if s.rb != nil {
		sourceTags, err = s.rb.exportSourceTags(filter, records)
	} else {
		cids := make([]string, 0, len(records))
		for _, record := range records {
			cids = append(cids, record.CID)
		}
		var byCID map[string]SourceTags
		byCID, err = s.sourceTagsForCIDs(filter.SchemaName, cids)
		for i, c := range cids {
			sourceTags[i] = byCID[c]
		}
	}
	if err != nil {
		return nil, fmt.Errorf("load source tags: %w", err)
	}

	exportRecords := make([]DatasetExportRecord, 0, len(records))
	for i, record := range records {
		exportRecords = append(exportRecords, DatasetExportRecord{
			CID:        record.CID,
			Data:       record.Data,
			SourceTags: sourceTags[i],
		})
	}
	export, err := ExportDatasetRecords(outputDir, filter, exportRecords)
	if err != nil {
		return nil, err
	}
	// License is batch-keyed state, not per-record: attach it after the
	// deterministic shard/index bytes are fixed so an unlicensed export is
	// byte-identical to the pre-license behavior.
	if err := s.attachSourceBatchLicenses(export); err != nil {
		return nil, err
	}
	return export, nil
}

// RepairDatasetPublicationIndexFromShard recreates a missing deterministic
// index sidecar from an existing immutable FlatSQL shard file without scanning
// the source table or querying the upstream producer.
func (s *FlatSQLStore) RepairDatasetPublicationIndexFromShard(outputDir string, publication DatasetShardPublication) (*DatasetExport, error) {
	if s == nil {
		return nil, fmt.Errorf("store is required")
	}
	if outputDir == "" {
		return nil, fmt.Errorf("output dir is required")
	}
	publication = normalizeDatasetShardPublication(publication)
	if publication.SchemaName == "" {
		return nil, fmt.Errorf("schema name is required")
	}
	if publication.RecordCount <= 0 {
		return nil, fmt.Errorf("record count is required")
	}
	shardPath, pathErr := s.datasetPublicationShardPathForRepair(publication)
	var records []DatasetExportRecord
	if pathErr == nil {
		shardSHA, _, err := verifyFileCIDAndHash("shard", shardPath, publication.ShardCID, publication.ShardSHA256)
		if err != nil {
			return nil, err
		}
		if publication.ResultSHA256 != "" && shardSHA != publication.ResultSHA256 {
			return nil, fmt.Errorf("shard result SHA-256 does not match publication")
		}
		records, err = s.datasetExportRecordsFromShardFile(publication.SchemaName, shardPath)
		if err != nil {
			return nil, err
		}
	} else {
		shardBytes, err := s.ReadDatasetPublicationShard(publication)
		if err != nil {
			return nil, fmt.Errorf("%v (IPFS repository fallback: %w)", pathErr, err)
		}
		if err := verifyBytesCIDAndHash("shard", shardBytes, publication.ShardCID, publication.ShardSHA256); err != nil {
			return nil, err
		}
		if publication.ResultSHA256 != "" && sha256Hex(shardBytes) != publication.ResultSHA256 {
			return nil, fmt.Errorf("shard result SHA-256 does not match publication")
		}
		records, err = s.datasetExportRecordsFromShardReader(publication.SchemaName, bytes.NewReader(shardBytes))
		if err != nil {
			return nil, err
		}
	}
	if len(records) != publication.RecordCount {
		return nil, fmt.Errorf("shard record count = %d, want %d", len(records), publication.RecordCount)
	}
	export, err := ExportDatasetRecords(outputDir, IndexedRecordQuery{
		SchemaName:          publication.SchemaName,
		ProviderID:          publication.ProviderID,
		SourceName:          publication.SourceName,
		BatchID:             publication.BatchID,
		Limit:               publication.Limit,
		Offset:              publication.Offset,
		AllowLargeResultSet: true,
		OrderByCID:          true,
	}, records)
	if err != nil {
		return nil, err
	}
	if export.ShardSHA256 != publication.ShardSHA256 || export.ResultSHA256 != publication.ResultSHA256 {
		return nil, fmt.Errorf("repaired shard identity changed")
	}
	// A repaired publication is republished from this export, so it must carry
	// the same license terms the original DPM bound.
	if err := s.attachSourceBatchLicenses(export); err != nil {
		return nil, err
	}
	return export, nil
}

func (s *FlatSQLStore) datasetPublicationShardPathForRepair(publication DatasetShardPublication) (string, error) {
	canonicalPath, err := s.DatasetPublicationShardPath(publication)
	if err != nil {
		return "", err
	}
	if info, err := os.Stat(canonicalPath); err == nil && !info.IsDir() {
		return canonicalPath, nil
	} else if err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("stat deterministic shard file: %w", err)
	}

	if len(publication.ShardSHA256) < 16 {
		return "", fmt.Errorf("deterministic shard file is missing and shard SHA-256 is not repairable")
	}
	shardDir := filepath.Join(s.DatasetPublicationOutputDir(), datasetPublicationPathComponent(publication.SchemaName), "shards")
	matches, err := filepath.Glob(filepath.Join(shardDir, "*-"+publication.ShardSHA256[:16]+".fbshard"))
	if err != nil {
		return "", fmt.Errorf("find legacy shard files: %w", err)
	}
	sort.Strings(matches)
	var lastErr error
	for _, candidate := range matches {
		if info, err := os.Stat(candidate); err != nil || info.IsDir() {
			if err != nil {
				lastErr = err
			}
			continue
		}
		if _, _, err := verifyFileCIDAndHash("legacy shard", candidate, publication.ShardCID, publication.ShardSHA256); err != nil {
			lastErr = err
			continue
		}
		return candidate, nil
	}
	if lastErr != nil {
		return "", fmt.Errorf("deterministic shard file is missing at %s and no legacy shard matched %s: %w", canonicalPath, publication.ShardSHA256[:16], lastErr)
	}
	return "", fmt.Errorf("deterministic shard file is missing at %s and no legacy shard matched %s", canonicalPath, publication.ShardSHA256[:16])
}

func (s *FlatSQLStore) datasetExportRecordsFromShardFile(schemaName string, shardPath string) ([]DatasetExportRecord, error) {
	file, err := os.Open(shardPath)
	if err != nil {
		return nil, fmt.Errorf("open shard file: %w", err)
	}
	defer file.Close()
	return s.datasetExportRecordsFromShardReader(schemaName, file)
}

func (s *FlatSQLStore) datasetExportRecordsFromShardReader(schemaName string, r io.Reader) ([]DatasetExportRecord, error) {
	records := make([]DatasetExportRecord, 0)
	cids := make([]string, 0)
	for {
		var header [4]byte
		_, err := io.ReadFull(r, header[:])
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read shard frame length: %w", err)
		}
		length := binary.LittleEndian.Uint32(header[:])
		data := make([]byte, int(length))
		if _, err := io.ReadFull(r, data); err != nil {
			return nil, fmt.Errorf("read shard frame payload: %w", err)
		}
		recordCID := computeCID(data)
		cids = append(cids, recordCID)
		records = append(records, DatasetExportRecord{
			CID:  recordCID,
			Data: data,
		})
	}
	tagsByCID, err := s.sourceTagsForCIDs(schemaName, cids)
	if err != nil {
		return nil, err
	}
	for i := range records {
		records[i].SourceTags = tagsByCID[records[i].CID]
	}
	return records, nil
}

// ExportDatasetRecords writes a native FlatSQL size-prefixed FlatBuffer shard
// and deterministic materialized index from records supplied by an SDN-owned
// source such as a legacy SQLite archive. It does not insert the records into
// the provider's FlatSQL store.
func ExportDatasetRecords(outputDir string, filter IndexedRecordQuery, records []DatasetExportRecord) (*DatasetExport, error) {
	if filter.Selection == nil {
		return exportOrdinaryDatasetRecords(outputDir, filter, records)
	}
	if outputDir == "" {
		return nil, fmt.Errorf("output dir is required")
	}
	if filter.SchemaName == "" {
		return nil, fmt.Errorf("schema name is required")
	}
	if len(records) == 0 {
		return nil, fmt.Errorf("no records match export query")
	}

	recordWindow := exportRecordWindowForFilter(filter, len(records))
	querySelection := DPMQuerySelectionFromFilter(filter, recordWindow)
	queryText := FormatCanonicalDPMQuery(querySelection)
	querySHA := sha256Hex(queryText)

	if err := os.MkdirAll(filepath.Join(outputDir, "shards"), 0700); err != nil {
		return nil, err
	}
	shardFile, err := os.CreateTemp(filepath.Join(outputDir, "shards"), ".export-")
	if err != nil {
		return nil, err
	}
	defer os.Remove(shardFile.Name())
	defer shardFile.Close()
	shardHash := sha256.New()
	shard := io.MultiWriter(shardFile, shardHash)
	shardSize := int64(0)
	indexRecords := make([]DatasetExportIndexRecord, 0, len(records))
	var indexMetadataBytes int64
	for _, record := range records {
		if record.load != nil {
			record.Data, err = record.load()
			if err != nil {
				return nil, err
			}
		}
		if len(record.Data) > int(^uint32(0)) {
			return nil, fmt.Errorf("record %s exceeds uint32 shard frame length", record.CID)
		}
		recordCID := strings.TrimSpace(record.CID)
		if recordCID == "" {
			recordCID = computeCID(record.Data)
		}
		offset := shardSize
		shardSize += 4 + int64(len(record.Data))
		if err := binary.Write(shard, binary.LittleEndian, uint32(len(record.Data))); err != nil {
			return nil, fmt.Errorf("write shard length: %w", err)
		}
		if _, err := shard.Write(record.Data); err != nil {
			return nil, fmt.Errorf("write shard record: %w", err)
		}
		frameCID, err := datasetShardFrameCID(record.Data)
		if err != nil {
			return nil, fmt.Errorf("compute frame CID for %s: %w", recordCID, err)
		}

		fields, err := extractIndexedFields(filter.SchemaName, record.Data)
		if err != nil {
			if filter.Selection != nil {
				err = publicationContentError(err)
			}
			return nil, fmt.Errorf("extract index fields for %s: %w", record.CID, err)
		}
		indexMetadataBytes += int64(512+len(recordCID)+len(frameCID)+len(fields.entityID)+len(fields.objectType)+len(fields.opsStatusCode)+len(fields.epochDay)) + publicationSourceTagsBytes(record.SourceTags)
		if filter.Selection != nil && indexMetadataBytes > 64<<20 {
			return nil, fmt.Errorf("publication shard index exceeds 64 MiB; reduce max_shard_bytes")
		}
		indexRecords = append(indexRecords, DatasetExportIndexRecord{
			CID:           recordCID,
			FrameCID:      frameCID,
			Offset:        offset,
			Length:        int64(len(record.Data)),
			NoradCatID:    fields.noradCatID,
			EntityID:      fields.entityID,
			ObjectType:    fields.objectType,
			OpsStatusCode: fields.opsStatusCode,
			EpochUnix:     fields.epochUnix,
			EpochDay:      fields.epochDay,
			SourceTags:    record.SourceTags,
		})
	}

	shardSHA := hex.EncodeToString(shardHash.Sum(nil))
	encoded, err := mh.Encode(shardHash.Sum(nil), mh.SHA2_256)
	if err != nil {
		return nil, err
	}
	shardCID := cid.NewCidV1(cid.Raw, encoded).String()
	index := DatasetExportIndex{
		Version:      1,
		SchemaName:   filter.SchemaName,
		ProviderID:   filter.ProviderID,
		SourceName:   filter.SourceName,
		BatchID:      filter.BatchID,
		QuerySHA256:  querySHA,
		ResultSHA256: shardSHA,
		ShardSHA256:  shardSHA,
		ShardCID:     shardCID,
		ShardFile:    fmt.Sprintf("%s-%s.fbshard", querySHA[:16], shardSHA[:16]),
		RecordCount:  len(indexRecords),
		Records:      indexRecords,
		Indexes:      buildDatasetExportIndexes(indexRecords),
	}
	if filter.Selection != nil {
		index.PublicationCutoff = filter.Selection.Cutoff
		index.PublicationSourceCutoff = filter.Selection.SourceCutoff
		if filter.Selection.Batch != "" {
			index.PublicationSourceSequences = filter.Selection.SourceSequences
		}
	}
	indexBytes, err := json.MarshalIndent(index, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal dataset export index: %w", err)
	}
	indexBytes = append(indexBytes, '\n')
	indexSHA := sha256Hex(indexBytes)
	indexCID, err := cidV1RawSHA256(indexBytes)
	if err != nil {
		return nil, fmt.Errorf("compute index CID: %w", err)
	}

	shardPath := filepath.Join(outputDir, "shards", index.ShardFile)
	indexPath := filepath.Join(outputDir, "indexes", fmt.Sprintf("%s-%s.index.json", querySHA[:16], indexSHA[:16]))
	if err := shardFile.Sync(); err != nil {
		return nil, err
	}
	if err := shardFile.Close(); err != nil {
		return nil, err
	}
	var stale []string
	if err := installPublicationShard(shardFile.Name(), shardPath); err != nil {
		if !os.IsExist(err) {
			return nil, err
		}
		existing, err := os.Open(shardPath)
		if err != nil {
			return nil, err
		}
		hash := sha256.New()
		size, readErr := io.Copy(hash, existing)
		closeErr := existing.Close()
		if readErr != nil {
			return nil, readErr
		}
		if closeErr != nil {
			return nil, closeErr
		}
		if size != shardSize || hex.EncodeToString(hash.Sum(nil)) != shardSHA {
			return nil, fmt.Errorf("refusing to overwrite immutable export file %s with different bytes", shardPath)
		}
		if !refreshReusedExportFile(shardPath) {
			stale = append(stale, shardPath)
		}
	}
	if indexStale, err := writeImmutableExportFileReused(indexPath, indexBytes); err != nil {
		return nil, err
	} else if indexStale {
		stale = append(stale, indexPath)
	}

	return &DatasetExport{
		SchemaName:     filter.SchemaName,
		RecordCount:    len(records),
		QuerySelection: querySelection,
		RecordWindow:   recordWindow.Clone(),
		CanonicalQuery: string(queryText),
		QuerySHA256:    querySHA,
		ResultSHA256:   shardSHA,
		ShardPath:      shardPath,
		ShardSHA256:    shardSHA,
		ShardCID:       shardCID,
		ShardBytes:     shardSize,
		IndexPath:      indexPath,
		IndexSHA256:    indexSHA,
		IndexCID:       indexCID,
		IndexBytes:     int64(len(indexBytes)),
		SourceBatches:  summarizeExportSourceBatches(indexRecords),
		StaleFiles:     stale,
	}, nil
}

func (s *FlatSQLStore) countMatchingExportRecords(filter IndexedRecordQuery) (uint64, error) {
	if filter.Day == "" && filter.NoradCatID == nil && filter.EntityID == "" &&
		filter.ObjectType == "" && filter.OpsStatusCode == "" &&
		!filter.ActivePayloads && !filter.CAReadyResidentSet &&
		filter.From == nil && filter.To == nil {
		count, err := s.CountRawRecords(RawRecordQuery{
			SchemaName: filter.SchemaName,
			ProviderID: filter.ProviderID,
			SourceName: filter.SourceName,
			BatchID:    filter.BatchID,
		})
		if err != nil {
			return 0, err
		}
		if count < 0 {
			return 0, fmt.Errorf("negative matching record count %d", count)
		}
		return uint64(count), nil
	}
	full := filter
	full.Offset = 0
	full.Limit = 0
	full.TotalRecordCount = nil
	full.AllowLargeResultSet = true
	all, err := s.QueryIndexedRecords(full)
	if err != nil {
		return 0, err
	}
	return uint64(len(all)), nil
}

func exportRecordWindowForFilter(filter IndexedRecordQuery, recordCount int) *DatasetRecordWindow {
	if filter.TotalRecordCount != nil {
		return &DatasetRecordWindow{
			RecordOffset:     uint64(max(0, filter.Offset)),
			RequestedLimit:   uint64(max(0, filter.Limit)),
			TotalRecordCount: *filter.TotalRecordCount,
		}
	}
	if filter.Offset > 0 || filter.Limit > 0 {
		offset := uint64(max(0, filter.Offset))
		return &DatasetRecordWindow{
			RecordOffset:     offset,
			RequestedLimit:   uint64(max(0, filter.Limit)),
			TotalRecordCount: offset + uint64(max(0, recordCount)),
		}
	}
	return nil
}

func summarizeExportSourceBatches(records []DatasetExportIndexRecord) []DatasetExportSourceBatch {
	type key struct {
		providerID string
		sourceName string
		sourceURL  string
		batchID    string
		contentKey string
	}
	ordered := make([]key, 0)
	counts := map[key]uint64{}
	for _, record := range records {
		k := key{
			providerID: record.SourceTags.ProviderID,
			sourceName: record.SourceTags.SourceName,
			sourceURL:  record.SourceTags.SourceURL,
			batchID:    record.SourceTags.BatchID,
			contentKey: record.SourceTags.ContentKeyID,
		}
		if _, ok := counts[k]; !ok {
			ordered = append(ordered, k)
		}
		counts[k]++
	}
	batches := make([]DatasetExportSourceBatch, 0, len(ordered))
	for _, k := range ordered {
		batches = append(batches, DatasetExportSourceBatch{
			ProviderID:   k.providerID,
			SourceName:   k.sourceName,
			SourceURL:    k.sourceURL,
			SourceSHA256: k.batchID,
			ContentKeyID: k.contentKey,
			RecordCount:  counts[k],
		})
	}
	return batches
}

func buildDatasetExportIndexes(records []DatasetExportIndexRecord) DatasetExportMaterializedMap {
	indexes := DatasetExportMaterializedMap{
		ByNORAD:         map[string][]int{},
		ByEntityID:      map[string][]int{},
		ByObjectType:    map[string][]int{},
		ByOpsStatusCode: map[string][]int{},
	}
	for i, record := range records {
		if record.NoradCatID != nil {
			key := fmt.Sprintf("%d", *record.NoradCatID)
			indexes.ByNORAD[key] = append(indexes.ByNORAD[key], i)
		}
		if record.EntityID != "" {
			indexes.ByEntityID[record.EntityID] = append(indexes.ByEntityID[record.EntityID], i)
		}
		if record.ObjectType != "" {
			indexes.ByObjectType[record.ObjectType] = append(indexes.ByObjectType[record.ObjectType], i)
		}
		if record.OpsStatusCode != "" {
			indexes.ByOpsStatusCode[record.OpsStatusCode] = append(indexes.ByOpsStatusCode[record.OpsStatusCode], i)
		}
		if record.NoradCatID != nil && record.ObjectType == "PAYLOAD" {
			indexes.CAReadyResident = append(indexes.CAReadyResident, i)
		}
		if record.ObjectType == "PAYLOAD" && isActiveCatalogOpsStatus(record.OpsStatusCode) {
			indexes.ActivePayloads = append(indexes.ActivePayloads, i)
		}
	}
	return indexes
}

func isActiveCatalogOpsStatus(status string) bool {
	switch status {
	case "OPERATIONAL", "PARTIALLY_OPERATIONAL", "BACKUP_STANDBY", "SPARE", "EXTENDED_MISSION", "UNKNOWN", "":
		return true
	default:
		return false
	}
}

// canonicalExportQuery encodes an IndexedRecordQuery as deterministic
// non-JSON canonical query text (key=value pairs in fixed alphabetical order,
// URL-percent-encoded, omitting empty/zero fields) for DPM.QUERY.CANONICAL_QUERY
// (SDS DPMQueryBinding canonical query text, v1.372.0 / stack #2112, #2368).
func canonicalExportQuery(filter IndexedRecordQuery) []byte {
	var window *DatasetRecordWindow
	if filter.TotalRecordCount != nil {
		window = &DatasetRecordWindow{
			RecordOffset:     uint64(max(0, filter.Offset)),
			RequestedLimit:   uint64(max(0, filter.Limit)),
			TotalRecordCount: *filter.TotalRecordCount,
		}
	} else if filter.Offset > 0 || filter.Limit > 0 {
		window = &DatasetRecordWindow{
			RecordOffset:   uint64(max(0, filter.Offset)),
			RequestedLimit: uint64(max(0, filter.Limit)),
		}
	}
	return FormatCanonicalDPMQuery(DPMQuerySelectionFromFilter(filter, window))
}

// ParseCanonicalExportQuery parses canonical query text produced by
// FormatCanonicalDPMQuery / canonicalExportQuery back into an
// IndexedRecordQuery. JSON text is refused (zero backward compatibility;
// stack #2112, #2368).
func ParseCanonicalExportQuery(data []byte) (IndexedRecordQuery, error) {
	raw := strings.TrimSpace(string(data))
	if raw == "" {
		return IndexedRecordQuery{}, fmt.Errorf("canonical query is empty")
	}
	if strings.HasPrefix(raw, "{") || strings.HasPrefix(raw, "[") {
		return IndexedRecordQuery{}, fmt.Errorf("canonical query must be canonical query text, not JSON")
	}
	values, err := url.ParseQuery(raw)
	if err != nil {
		return IndexedRecordQuery{}, fmt.Errorf("parse canonical query: %w", err)
	}
	var filter IndexedRecordQuery
	for k, vals := range values {
		if len(vals) == 0 {
			continue
		}
		v := vals[0]
		switch k {
		case "schemaName":
			filter.SchemaName = v
		case "day":
			filter.Day = v
		case "noradCatId":
			n, err := strconv.ParseUint(v, 10, 32)
			if err != nil {
				return IndexedRecordQuery{}, fmt.Errorf("parse noradCatId: %w", err)
			}
			u := uint32(n)
			filter.NoradCatID = &u
		case "entityId":
			filter.EntityID = v
		case "objectType":
			filter.ObjectType = v
		case "opsStatusCode":
			filter.OpsStatusCode = v
		case "activePayloads":
			b, err := strconv.ParseBool(v)
			if err != nil {
				return IndexedRecordQuery{}, fmt.Errorf("parse activePayloads: %w", err)
			}
			filter.ActivePayloads = b
		case "caReadyResidentSet":
			b, err := strconv.ParseBool(v)
			if err != nil {
				return IndexedRecordQuery{}, fmt.Errorf("parse caReadyResidentSet: %w", err)
			}
			filter.CAReadyResidentSet = b
		case "from":
			t, err := time.Parse(time.RFC3339Nano, v)
			if err != nil {
				return IndexedRecordQuery{}, fmt.Errorf("parse from: %w", err)
			}
			filter.From = &t
		case "to":
			t, err := time.Parse(time.RFC3339Nano, v)
			if err != nil {
				return IndexedRecordQuery{}, fmt.Errorf("parse to: %w", err)
			}
			filter.To = &t
		case "providerId":
			filter.ProviderID = v
		case "sourceName":
			filter.SourceName = v
		case "batchId":
			filter.BatchID = v
		case "limit":
			n, err := strconv.Atoi(v)
			if err != nil {
				return IndexedRecordQuery{}, fmt.Errorf("parse limit: %w", err)
			}
			filter.Limit = n
		case "offset":
			n, err := strconv.Atoi(v)
			if err != nil {
				return IndexedRecordQuery{}, fmt.Errorf("parse offset: %w", err)
			}
			filter.Offset = n
		case "totalRecordCount":
			n, err := strconv.ParseUint(v, 10, 64)
			if err != nil {
				return IndexedRecordQuery{}, fmt.Errorf("parse totalRecordCount: %w", err)
			}
			filter.TotalRecordCount = &n
		case "allowLargeResultSet":
			b, err := strconv.ParseBool(v)
			if err != nil {
				return IndexedRecordQuery{}, fmt.Errorf("parse allowLargeResultSet: %w", err)
			}
			filter.AllowLargeResultSet = b
		case "orderByCid":
			b, err := strconv.ParseBool(v)
			if err != nil {
				return IndexedRecordQuery{}, fmt.Errorf("parse orderByCid: %w", err)
			}
			filter.OrderByCID = b
		case "publicationCutoff", "publicationSourceCutoff", "publicationSourceSequences":
			// Publication selection cutoffs are binding metadata, not replay query filters.
		default:
			return IndexedRecordQuery{}, fmt.Errorf("unknown canonical query parameter %q", k)
		}
	}
	return filter, nil
}

func hashCanonicalQuery(filter IndexedRecordQuery) (string, error) {
	return sha256Hex(canonicalExportQuery(filter)), nil
}

func writeImmutableExportFile(path string, data []byte) error {
	_, err := writeImmutableExportFileReused(path, data)
	return err
}

// writeImmutableExportFileReused is writeImmutableExportFile that reports
// an existing identical file whose time could not be refreshed
// (refreshReusedExportFile): the caller keeps it from the sweep by name.
func writeImmutableExportFileReused(path string, data []byte) (stale bool, err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return false, fmt.Errorf("create export directory: %w", err)
	}
	if existing, err := os.ReadFile(path); err == nil {
		if bytes.Equal(existing, data) {
			return !refreshReusedExportFile(path), nil
		}
		return false, fmt.Errorf("refusing to overwrite immutable export file %s with different bytes", path)
	} else if !os.IsNotExist(err) {
		return false, fmt.Errorf("read existing export file %s: %w", path, err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return false, fmt.Errorf("create export temp file: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return false, fmt.Errorf("write export temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return false, fmt.Errorf("close export temp file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return false, fmt.Errorf("commit export file: %w", err)
	}
	return false, nil
}

// reusedExportFileRefresh refreshes the time of an existing file an export
// reuses (refreshFileTimeNow; SetReusedExportFileRefresh replaces it).
var reusedExportFileRefresh = refreshFileTimeNow

// SetReusedExportFileRefresh replaces how an export refreshes the time of a
// file it reuses and returns what restores the default. Tests use it to make
// the refresh fail.
func SetReusedExportFileRefresh(refresh func(path string) error) (restore func()) {
	saved := reusedExportFileRefresh
	reusedExportFileRefresh = refresh
	return func() { reusedExportFileRefresh = saved }
}

// refreshReusedExportFile sets the time of an existing file an export reuses
// to now, and reports whether it did: the publication-file sweep keeps the
// files written since the oldest running publication started, and a reused
// file is one of the running publication's files. A file whose time cannot
// be refreshed is still reused (the export does not fail); the export names
// it in DatasetExport.StaleFiles and the publication keeps it from the sweep
// by name.
func refreshReusedExportFile(path string) bool {
	if err := reusedExportFileRefresh(path); err != nil {
		log.Warnf("export reuses %s but cannot refresh its time (%v): the running publication keeps it from the publication-file sweep by name", path, err)
		return false
	}
	return true
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// datasetShardFrameCID hashes the size-prefixed shard frame without copying
// the record: the 4-byte little-endian length, then the record bytes.
func datasetShardFrameCID(data []byte) (string, error) {
	var prefix [4]byte
	binary.LittleEndian.PutUint32(prefix[:], uint32(len(data)))
	h := sha256.New()
	h.Write(prefix[:])
	h.Write(data)
	encoded, err := mh.Encode(h.Sum(nil), mh.SHA2_256)
	if err != nil {
		return "", err
	}
	return cid.NewCidV1(cid.Raw, encoded).String(), nil
}

func cidV1RawSHA256(data []byte) (string, error) {
	hash, err := mh.Sum(data, mh.SHA2_256, -1)
	if err != nil {
		return "", err
	}
	return cid.NewCidV1(cid.Raw, hash).String(), nil
}

// A filesystem without hard links uses exclusive creation and a streamed copy.
func installPublicationShard(from, to string) error {
	return installPublicationShardWith(from, to, os.Link)
}
func installPublicationShardWith(from, to string, link func(string, string) error) error {
	err := link(from, to)
	if err == nil || os.IsExist(err) {
		return err
	}
	input, err := os.Open(from)
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = io.Copy(output, input)
	if err == nil {
		err = output.Sync()
	}
	closeErr := output.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(to)
	}
	return err
}
