package storage

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	dpm "github.com/DigitalArsenal/spacedatastandards.org/lib/go/DPM"
	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/PNM"
	flatbuffers "github.com/google/flatbuffers/go"

	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/spacedatanetwork/sdn-server/internal/publicationstate"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
)

// DatasetRowWindow binds a page to a complete ordered result. The zero value
// makes no claim about record pagination, as specified by DPMQueryBinding.
type DatasetRowWindow struct {
	Offset, Limit, TotalCount uint64
}

func datasetRowWindow(q *dpm.DPMQueryBinding) DatasetRowWindow {
	if q == nil {
		return DatasetRowWindow{}
	}
	return DatasetRowWindow{Offset: q.ROW_OFFSET(), Limit: q.ROW_LIMIT(), TotalCount: q.TOTAL_COUNT()}
}

func (w DatasetRowWindow) recordCount() uint64 {
	if w.Offset >= w.TotalCount {
		return 0
	}
	if remaining := w.TotalCount - w.Offset; remaining < w.Limit {
		return remaining
	}
	return w.Limit
}

// Both publication paths page one named batch in CID order, with the
// exporter's normal result cap disabled. The signed limit is the request
// size, even when the last page returns fewer records.
func (w DatasetRowWindow) matchesQuery(q IndexedRecordQuery) bool {
	return q.OrderByCID && q.AllowLargeResultSet && q.SchemaName != "" &&
		q.ProviderID != "" && q.SourceName != "" && q.BatchID != "" &&
		q.Offset >= 0 && q.Limit > 0 && uint64(q.Offset) == w.Offset && uint64(q.Limit) == w.Limit
}

// A signed page is a projection of the exact export filter. UPDATE_ID labels
// an announcement (often one part of a series), and SOURCE_SHA256 describes
// the input bytes. Neither identifies the filter's batch.
func (w DatasetRowWindow) validate(export *DatasetExport) (string, error) {
	if w == (DatasetRowWindow{}) {
		return "", nil
	}
	if w.Limit == 0 || w.Offset > w.TotalCount {
		return "", fmt.Errorf("invalid DPM row window")
	}
	q, err := indexedRecordQueryFromCanonicalJSON([]byte(export.CanonicalQuery))
	if err != nil || !w.matchesQuery(q) || q.SchemaName != export.SchemaName ||
		sha256Hex([]byte(export.CanonicalQuery)) != export.QuerySHA256 {
		return "", fmt.Errorf("DPM row window does not match the exported query")
	}
	if export.ShardSHA256 != export.ResultSHA256 || export.ShardBytes <= 0 || export.IndexBytes <= 0 {
		return "", fmt.Errorf("DPM row window does not describe the exported assets")
	}
	for _, digest := range []string{export.ShardSHA256, export.IndexSHA256} {
		if _, err := hex.DecodeString(digest); len(digest) != 2*sha256.Size || err != nil || digest != strings.ToLower(digest) {
			return "", fmt.Errorf("DPM row window requires lowercase SHA-256 asset digests")
		}
	}
	remaining := w.recordCount()
	for _, source := range export.SourceBatches {
		if source.RecordCount > remaining || source.ProviderID != q.ProviderID || source.SourceName != q.SourceName {
			return "", fmt.Errorf("DPM source differs from the claimed row window")
		}
		remaining -= source.RecordCount
	}
	if remaining != 0 {
		return "", fmt.Errorf("DPM source counts leave %d unaccounted records in page", remaining)
	}
	return q.BatchID, nil
}

// DatasetPublicationManifestOptions controls signed SDS DPM generation.
type DatasetPublicationManifestOptions struct {
	Export         *DatasetExport
	DatasetID      string
	UpdateID       string
	FileID         string
	ProviderPeerID string
	ProviderEPMCID string
	PublishedAt    time.Time
	SigningKey     ed25519.PrivateKey
	SchemaHash     string
	// IndexSchemaHash overrides the index asset's schema hash when rebuilding
	// a signed manifest for verification (stack issue 1083): a peer whose
	// PublicationState.fbs differs in any byte still verifies against the hash
	// it actually signed rather than the receiver's own embedded copy.
	IndexSchemaHash string
	QueryEngine     string
	QueryEngineVers string
	// A single-batch page includes the total before pagination. Its offset
	// and limit are the ones used for the actual ordered export.
	RowWindow DatasetRowWindow
	// AuxiliaryAssets are extra OTHER-kind content-addressed DPM assets bound
	// under the provider signature alongside the shard and index (e.g. the
	// archive plane's source feed-head provenance references). They use only
	// existing DPM v1.0.6 DPMAsset fields — no schema extension.
	AuxiliaryAssets []DPMAuxiliaryAsset
}

// DPMAuxiliaryAsset is one extra OTHER-kind, content-addressed asset embedded
// in a signed DPM. All fields map 1:1 onto existing DPMAsset schema fields;
// MULTIFORMAT_ADDRESS is always derived as "/ipfs/"+CID so the unsigned
// manifest can be rebuilt byte-for-byte during signature verification.
type DPMAuxiliaryAsset struct {
	CID        string
	FileName   string
	FileID     string
	DataRoot   string
	SchemaName string
	ByteSHA256 string
	ByteLength int64
}

// DatasetPublicationManifest is the signed DPM artifact for a dataset update.
type DatasetPublicationManifest struct {
	Path                   string
	CID                    string
	FileID                 string
	SHA256                 string
	Bytes                  []byte
	ByteLength             int64
	Signature              []byte
	SignaturePayloadSHA256 [32]byte
}

// DatasetPublicationPNMOptions controls the PNM announcement for a DPM CID.
type DatasetPublicationPNMOptions struct {
	FileName    string
	PublishedAt time.Time
	SigningKey  ed25519.PrivateKey
}

// DatasetPublicationReplayOptions controls replay verification for a PNM/DPM publication.
type DatasetPublicationReplayOptions struct {
	PNM []byte
	// Verified with the algorithm the record DECLARES, so an HD (secp256k1)
	// provider is as valid as a legacy Ed25519 one.
	ProviderPublicKey crypto.PubKey
	// FetchByCID and FetchByCIDToFile fetch a CID reading at most maxBytes
	// (none when negative; the manifest has no stated size): the shard and
	// the index are fetched up to the sizes the signed DPM states, and a
	// larger one is a *CIDLargerThanLimitError (see
	// FetchIPFSBlockByCIDUpTo).
	FetchByCID       func(ctx context.Context, cid string, maxBytes int64) ([]byte, error)
	FetchByCIDToFile func(ctx context.Context, cid, path string, maxBytes int64) error
	FetchRetryDelays []time.Duration
	// FetchBudget, when positive, bounds the manifest, shard and index
	// fetches together. It never bounds the import: see
	// MaterializeDatasetPublication.
	FetchBudget time.Duration
	// WorkDir is the root under which each materialization makes its own
	// directory for the fetched shard and index, removed when it returns.
	WorkDir string
	// LaneAllowed, when set, is asked for every lane (schema, provider,
	// source) the verified DPM names, after the manifest is fetched and
	// before the shard or index is: one "no" ends the replay with
	// ErrDatasetPublicationLaneNotImported and nothing else is fetched.
	LaneAllowed func(schema, providerID, sourceName string) bool
	// Reserve, when set, is asked before the shard is fetched, for the
	// records the signed DPM states and the shard's stated bytes; the
	// release it returns is called when the import returns. An error ends
	// the replay before the fetch.
	Reserve func(records int, bytes int64) (func(), error)
}

// datasetManifestMisstate is nil in every release build. A build with the
// tag sdn_e2e_follow_faults sets it (manifest_faults_e2e.go): it changes the
// sizes a publication's DPM states, as a faulty or hostile producer would,
// before the DPM is signed.
var datasetManifestMisstate func(export *DatasetExport)

// datasetStatedLimit bounds a size a DPM states (records, bytes) as this
// node reads it: a larger statement is read as this, which no reservation
// admits, and no sum or product of such figures overflows an int64.
const datasetStatedLimit = int64(1) << 62

// datasetManifestRecords is the records a DPM's sources state (their sum,
// saturating at datasetStatedLimit; 0 when they state none).
func datasetManifestRecords(manifest *dpm.DPM) int64 {
	total := int64(0)
	for i := 0; i < manifest.SOURCESLength(); i++ {
		var source dpm.DPMSourceBatch
		if manifest.SOURCES(&source, i) {
			total += datasetStatedFigure(source.RECORD_COUNT())
			if total > datasetStatedLimit {
				total = datasetStatedLimit
			}
		}
	}
	return total
}

// datasetStatedFigure is a stated figure, saturating at datasetStatedLimit.
func datasetStatedFigure(v uint64) int64 {
	if v > uint64(datasetStatedLimit) {
		return datasetStatedLimit
	}
	return int64(v)
}

// datasetStatedBytes is an asset's stated bytes, saturating at
// datasetStatedLimit.
func datasetStatedBytes(asset publicationAsset) int64 {
	return datasetStatedFigure(asset.Bytes)
}

// ErrDatasetPublicationMisstated is a publication whose signed DPM states
// sizes its shard, index or records do not keep: a shard or index larger
// than stated (the fetch stops at the stated size), more records than
// stated (none is stored), or no records or bytes at all. The replay ends;
// what the producer signed does not change, so it is not tried again.
var ErrDatasetPublicationMisstated = errors.New("dataset publication misstates its size")

// misstatedFetch reads a fetch error: a CID larger than the stated size is
// ErrDatasetPublicationMisstated naming the asset and both figures.
func misstatedFetch(kind string, err error) error {
	var large *CIDLargerThanLimitError
	if !errors.As(err, &large) {
		return err
	}
	if large.Size >= 0 {
		return fmt.Errorf("%w: its DPM states a %s of %d bytes and the %s (CID %s) holds %d bytes; nothing past the stated size was fetched",
			ErrDatasetPublicationMisstated, kind, large.Limit, kind, large.CID, large.Size)
	}
	return fmt.Errorf("%w: its DPM states a %s of %d bytes and the %s (CID %s) holds more (the fetch stopped at %d bytes)",
		ErrDatasetPublicationMisstated, kind, large.Limit, kind, large.CID, large.Limit+1)
}

// ErrDatasetPublicationLaneNotImported reports a publication whose lane the
// caller's LaneAllowed refused. Nothing was fetched past the manifest.
var ErrDatasetPublicationLaneNotImported = errors.New("dataset publication lane is not imported here")

// DatasetManifestLanes lists the lanes (provider, source) a DPM carries, with
// provider attribution as rebuildUnsignedDatasetManifest has it: the query
// binding's first PROVIDER_ID, else the provider peer id. A manifest without
// sources names one lane with an empty source.
func DatasetManifestLanes(manifest *dpm.DPM) (providerID string, sourceNames []string) {
	if manifest == nil {
		return "", nil
	}
	providerID = strings.TrimSpace(string(manifest.PROVIDER_PEER_ID()))
	if query := manifest.QUERY(nil); query != nil {
		if ids := dpmStringVectorValues(query.PROVIDER_IDSLength(), query.PROVIDER_IDS); len(ids) > 0 {
			providerID = strings.TrimSpace(ids[0])
		}
	}
	seen := map[string]bool{}
	for i := 0; i < manifest.SOURCESLength(); i++ {
		var source dpm.DPMSourceBatch
		if !manifest.SOURCES(&source, i) {
			continue
		}
		name := strings.TrimSpace(string(source.SOURCE_NAME()))
		if !seen[name] {
			seen[name] = true
			sourceNames = append(sourceNames, name)
		}
	}
	if len(sourceNames) == 0 {
		sourceNames = []string{""}
	}
	return providerID, sourceNames
}

// DatasetPublicationReplayResult summarizes a verified publication replay.
type DatasetPublicationReplayResult struct {
	ManifestCID  string
	ShardCID     string
	IndexCID     string
	SchemaName   string
	RecordCount  int
	Imported     int
	QuerySHA256  string
	ResultSHA256 string
	// ProviderID / SourceName / BatchID name the lane and batch the
	// publication carries (from its export index); PublishedAt is the
	// manifest's PUBLISH_TIMESTAMP (zero when absent or unparsable). The
	// subscription retention rule keys on them after an import.
	ProviderID  string
	SourceName  string
	BatchID     string
	PublishedAt time.Time
	// AlreadyImported: the store already recorded this exact shard and index
	// as a replicated dataset shard publication (the feed-head path writes
	// that row only after its import completes), so nothing was fetched past
	// the manifest and nothing was imported.
	AlreadyImported bool
}

// datasetManifestPublishedAt reads the manifest's PUBLISH_TIMESTAMP as a
// time; zero when absent or not RFC 3339.
func datasetManifestPublishedAt(manifest *dpm.DPM) time.Time {
	if manifest == nil {
		return time.Time{}
	}
	raw := strings.TrimSpace(string(manifest.PUBLISH_TIMESTAMP()))
	if raw == "" {
		return time.Time{}
	}
	parsed, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}
	}
	return parsed.UTC()
}

type DatasetPublicationManifestTrustEvidence struct {
	RowWindow      DatasetRowWindow
	page           *dpm.DPM
	ManifestCID    string
	FileID         string
	SignatureType  string
	ProviderPeer   string
	ProviderEPMCID string
	Encrypted      bool
	ContentKeyID   string
	PolicyID       string
}

func VerifySignedDatasetPublicationManifest(manifestBytes []byte, providerPublicKey crypto.PubKey) (DatasetPublicationManifestTrustEvidence, error) {
	manifest, _, err := parseAndVerifyDatasetManifest(manifestBytes, providerPublicKey)
	if err != nil {
		return DatasetPublicationManifestTrustEvidence{}, err
	}
	manifestCID, err := DatasetManifestCID(manifestBytes)
	if err != nil {
		return DatasetPublicationManifestTrustEvidence{}, fmt.Errorf("compute manifest CID: %w", err)
	}
	evidence := DatasetPublicationManifestTrustEvidence{
		ManifestCID:    manifestCID,
		FileID:         strings.TrimSpace(string(manifest.FILE_ID())),
		SignatureType:  strings.TrimSpace(string(manifest.SIGNATURE_TYPE())),
		ProviderPeer:   strings.TrimSpace(string(manifest.PROVIDER_PEER_ID())),
		ProviderEPMCID: strings.TrimSpace(string(manifest.PROVIDER_EPM_CID())),
	}
	if window := datasetRowWindow(manifest.QUERY(nil)); window.Limit != 0 {
		evidence.RowWindow = window
		evidence.page = manifest
	}
	if enc := manifest.ENCRYPTION(nil); enc != nil {
		evidence.Encrypted = enc.ENCRYPTED()
		evidence.ContentKeyID = strings.TrimSpace(string(enc.CONTENT_KEY_ID()))
		evidence.PolicyID = strings.TrimSpace(string(enc.POLICY_ID()))
	}
	return evidence, nil
}

// MatchesPage verifies the listing against the signed page before reusing it.
// The series total is checked separately against the publishing snapshot.
func (e DatasetPublicationManifestTrustEvidence) MatchesPage(pub DatasetShardPublication) bool {
	return e.page != nil && e.ManifestCID == pub.ManifestCID && datasetPageMatches(e.page, pub)
}

func datasetPageMatches(manifest *dpm.DPM, pub DatasetShardPublication) bool {
	query := manifest.QUERY(nil)
	window := datasetRowWindow(query)
	if window.Limit == 0 || pub.RecordCount <= 0 || window.recordCount() != uint64(pub.RecordCount) {
		return false
	}
	assets, err := manifestAssetMap(manifest)
	if err != nil {
		return false
	}
	q, err := indexedRecordQueryFromCanonicalJSON(query.CANONICAL_QUERY())
	shard, index := assets["DATA_SHARD"], assets["QUERY_INDEX"]
	return err == nil && window.matchesQuery(q) && pub.SchemaName == q.SchemaName && pub.ProviderID == q.ProviderID &&
		pub.SourceName == q.SourceName && pub.BatchID == q.BatchID && pub.Offset == q.Offset && pub.Limit == q.Limit &&
		int64(pub.RecordCount) == datasetManifestRecords(manifest) && uint64(pub.ByteCount) == shard.Bytes &&
		pub.ShardCID == shard.CID && pub.IndexCID == index.CID && pub.ShardSHA256 == shard.SHA256 &&
		pub.IndexSHA256 == index.SHA256 && pub.QuerySHA256 == string(query.QUERY_SHA256()) &&
		pub.ResultSHA256 == string(query.RESULT_SHA256())
}

// RestorePageIndex repairs a signed page without creating a replacement
// revision. A reconstruction from the shard alone can lose the cutoffs and
// provenance in the original index.
func (e DatasetPublicationManifestTrustEvidence) RestorePageIndex(ctx context.Context, store *FlatSQLStore, pub DatasetShardPublication, ipfsAPIURL string) error {
	if !e.MatchesPage(pub) {
		return fmt.Errorf("publication does not match the signed DPM page")
	}
	assets, err := manifestAssetMap(e.page)
	if err != nil {
		return err
	}
	asset := assets["QUERY_INDEX"]
	data, err := FetchIPFSBlockByCIDUpTo(ctx, ipfsAPIURL, asset.CID, datasetStatedBytes(asset))
	if err != nil {
		return err
	}
	if err := verifyBytesCIDAndHash("index", data, asset.CID, asset.SHA256); err != nil {
		return err
	}
	index, err := parseDatasetExportIndexBytes(data)
	if err != nil {
		return err
	}
	if err := validateDatasetImportIndex(e.page, index, pub.ByteCount, int64(len(data))); err != nil {
		return err
	}
	path, err := store.DatasetPublicationIndexPath(pub)
	if err != nil {
		return err
	}
	if asset.Schema == publicationstate.SchemaName {
		path = strings.TrimSuffix(path, ".json") + ".fb"
	}
	return writeImmutableExportFile(path, data)
}

// BuildDatasetPublicationPNM creates one PNM announcing a signed DPM manifest CID.
func BuildDatasetPublicationPNM(manifest *DatasetPublicationManifest, opts DatasetPublicationPNMOptions) ([]byte, error) {
	if manifest == nil {
		return nil, fmt.Errorf("dataset publication manifest is required")
	}
	if strings.TrimSpace(manifest.CID) == "" {
		return nil, fmt.Errorf("manifest CID is required")
	}
	if opts.PublishedAt.IsZero() {
		opts.PublishedAt = time.Now().UTC()
	}
	if strings.TrimSpace(opts.FileName) == "" {
		opts.FileName = filepath.Base(manifest.Path)
	}
	fileIDValue := strings.TrimSpace(manifest.FileID)
	if fileIDValue == "" {
		return nil, fmt.Errorf("manifest file id is required")
	}
	builder := flatbuffers.NewBuilder(256)
	addr := builder.CreateString("/ipfs/" + manifest.CID)
	publishedAt := builder.CreateString(opts.PublishedAt.UTC().Format(time.RFC3339))
	cidOffset := builder.CreateString(manifest.CID)
	fileName := builder.CreateString(opts.FileName)
	fileID := builder.CreateString(fileIDValue)
	signatureBytes := manifest.Signature
	if len(opts.SigningKey) == ed25519.PrivateKeySize {
		signatureBytes = ed25519.Sign(opts.SigningKey, datasetPublicationPNMSignaturePayload(manifest.CID, fileIDValue))
	}
	signature := builder.CreateString(hex.EncodeToString(signatureBytes))
	signatureType := builder.CreateString("Ed25519")

	PNM.PNMStart(builder)
	PNM.PNMAddMULTIFORMAT_ADDRESS(builder, addr)
	PNM.PNMAddPUBLISH_TIMESTAMP(builder, publishedAt)
	PNM.PNMAddCID(builder, cidOffset)
	PNM.PNMAddFILE_NAME(builder, fileName)
	PNM.PNMAddFILE_ID(builder, fileID)
	PNM.PNMAddSIGNATURE(builder, signature)
	PNM.PNMAddSIGNATURE_TYPE(builder, signatureType)
	pnm := PNM.PNMEnd(builder)
	PNM.FinishSizePrefixedPNMBuffer(builder, pnm)
	return append([]byte(nil), builder.FinishedBytes()...), nil
}

func datasetPublicationPNMSignaturePayload(manifestCID, fileID string) []byte {
	payload := make([]byte, 0, len(manifestCID)+len(fileID)+18)
	payload = append(payload, []byte("SDN-DPM-PNM\x00")...)
	payload = append(payload, fileID...)
	payload = append(payload, 0)
	payload = append(payload, manifestCID...)
	return payload
}

// VerifyDatasetPublicationReplay verifies a signed PNM/DPM publication, resolves
// the referenced immutable bytes, replays the canonical FlatSQL query, and
// byte-compares the advertised result shard.
func VerifyDatasetPublicationReplay(ctx context.Context, store *FlatSQLStore, opts DatasetPublicationReplayOptions) (*DatasetPublicationReplayResult, error) {
	if store == nil {
		return nil, fmt.Errorf("store is required")
	}
	if len(opts.PNM) == 0 {
		return nil, fmt.Errorf("PNM bytes are required")
	}
	if opts.ProviderPublicKey == nil {
		return nil, fmt.Errorf("provider public key is required")
	}
	if opts.FetchByCID == nil {
		return nil, fmt.Errorf("CID fetcher is required")
	}
	if strings.TrimSpace(opts.WorkDir) == "" {
		return nil, fmt.Errorf("work dir is required")
	}
	if !PNM.SizePrefixedPNMBufferHasIdentifier(opts.PNM) {
		return nil, fmt.Errorf("PNM buffer missing identifier")
	}

	pnm := PNM.GetSizePrefixedRootAsPNM(opts.PNM, 0)
	manifestCID := strings.TrimSpace(string(pnm.CID()))
	fileID := strings.TrimSpace(string(pnm.FILE_ID()))
	if manifestCID == "" {
		return nil, fmt.Errorf("PNM missing manifest CID")
	}
	if fileID == "" {
		return nil, fmt.Errorf("PNM missing FILE_ID")
	}
	pnmSignature, err := hex.DecodeString(strings.TrimSpace(string(pnm.SIGNATURE())))
	if err != nil {
		return nil, fmt.Errorf("decode PNM signature: %w", err)
	}
	if err := sds.VerifySDSSignature(
		strings.TrimSpace(string(pnm.SIGNATURE_TYPE())),
		opts.ProviderPublicKey,
		datasetPublicationPNMSignaturePayload(manifestCID, fileID),
		pnmSignature,
	); err != nil {
		return nil, err
	}

	manifestBytes, err := fetchDatasetPublicationCID(ctx, opts.FetchByCID, opts.FetchRetryDelays, manifestCID, -1)
	if err != nil {
		return nil, fmt.Errorf("fetch manifest CID %s: %w", manifestCID, err)
	}
	if err := verifyDatasetManifestCID(manifestBytes, manifestCID); err != nil {
		return nil, err
	}
	manifest, unsignedManifest, err := parseAndVerifyDatasetManifest(manifestBytes, opts.ProviderPublicKey)
	if err != nil {
		return nil, err
	}
	_ = unsignedManifest
	if dpmFileID := strings.TrimSpace(string(manifest.FILE_ID())); dpmFileID != fileID {
		return nil, fmt.Errorf("PNM FILE_ID %q does not match DPM FILE_ID %q", fileID, dpmFileID)
	}

	assetMap, err := manifestAssetMap(manifest)
	if err != nil {
		return nil, err
	}
	shardAsset, ok := assetMap["DATA_SHARD"]
	if !ok {
		return nil, fmt.Errorf("DPM missing DATA_SHARD asset")
	}
	indexAsset, ok := assetMap["QUERY_INDEX"]
	if !ok {
		return nil, fmt.Errorf("DPM missing QUERY_INDEX asset")
	}
	shardBytes, err := fetchDatasetPublicationCID(ctx, opts.FetchByCID, opts.FetchRetryDelays, shardAsset.CID, datasetStatedBytes(shardAsset))
	if err != nil {
		return nil, fmt.Errorf("fetch shard CID %s: %w", shardAsset.CID, misstatedFetch("shard", err))
	}
	if err := verifyBytesCIDAndHash("shard", shardBytes, shardAsset.CID, shardAsset.SHA256); err != nil {
		return nil, err
	}
	indexBytes, err := fetchDatasetPublicationCID(ctx, opts.FetchByCID, opts.FetchRetryDelays, indexAsset.CID, datasetStatedBytes(indexAsset))
	if err != nil {
		return nil, fmt.Errorf("fetch index CID %s: %w", indexAsset.CID, misstatedFetch("index", err))
	}
	if err := verifyBytesCIDAndHash("index", indexBytes, indexAsset.CID, indexAsset.SHA256); err != nil {
		return nil, err
	}

	query := manifest.QUERY(nil)
	if query == nil {
		return nil, fmt.Errorf("DPM missing query binding")
	}
	filter, err := indexedRecordQueryFromCanonicalJSON(query.CANONICAL_QUERY())
	if err != nil {
		return nil, fmt.Errorf("parse canonical query: %w", err)
	}
	window := datasetRowWindow(query)
	if window.Limit != 0 {
		index, err := parseDatasetExportIndexBytes(indexBytes)
		if err != nil {
			return nil, err
		}
		if err := validateDatasetImportIndex(manifest, index, int64(len(shardBytes)), int64(len(indexBytes))); err != nil {
			return nil, err
		}
		// Retained batches must replay at the signed journal cutoff even
		// when the source has admitted more records since publication.
		if index.PublicationCutoff != 0 {
			view := store.publicationView()
			defer view.publicationRelease()
			selection, err := view.retainedSelectionLocked(filter.SchemaName, filter.ProviderID, filter.SourceName, filter.BatchID, index.PublicationCutoff)
			if err != nil {
				return nil, fmt.Errorf("replay publication selection: %w", err)
			}
			if uint64(len(selection.refs)) != window.TotalCount {
				return nil, fmt.Errorf("retained selection differs from DPM total %d", window.TotalCount)
			}
			filter.Selection = selection
		} else {
			count, err := store.CountRawRecords(RawRecordQuery{
				SchemaName: filter.SchemaName, ProviderID: filter.ProviderID, SourceName: filter.SourceName, BatchID: filter.BatchID,
			})
			if err != nil {
				return nil, fmt.Errorf("count replay batch: %w", err)
			}
			if uint64(count) != window.TotalCount {
				return nil, fmt.Errorf("replay batch contains %d records, signed DPM states %d", count, window.TotalCount)
			}
		}
	}
	replayed, err := store.ExportDatasetWindow(opts.WorkDir, filter)
	if err != nil {
		return nil, fmt.Errorf("replay export: %w", err)
	}
	if window.Limit != 0 && (replayed.QuerySHA256 != string(query.QUERY_SHA256()) ||
		int64(replayed.RecordCount) != datasetManifestRecords(manifest) || replayed.IndexSHA256 != indexAsset.SHA256) {
		return nil, fmt.Errorf("replayed selection, count or index differs from the signed DPM page")
	}
	replayedBytes, err := os.ReadFile(replayed.ShardPath)
	if err != nil {
		return nil, fmt.Errorf("read replay shard: %w", err)
	}
	if !bytes.Equal(replayedBytes, shardBytes) {
		return nil, fmt.Errorf("replayed result bytes do not match advertised shard")
	}
	if replayed.ResultSHA256 != string(query.RESULT_SHA256()) {
		return nil, fmt.Errorf("replayed result hash %s does not match DPM %s", replayed.ResultSHA256, string(query.RESULT_SHA256()))
	}
	return &DatasetPublicationReplayResult{
		ManifestCID:  manifestCID,
		ShardCID:     shardAsset.CID,
		IndexCID:     indexAsset.CID,
		SchemaName:   replayed.SchemaName,
		RecordCount:  replayed.RecordCount,
		QuerySHA256:  replayed.QuerySHA256,
		ResultSHA256: replayed.ResultSHA256,
		ProviderID:   filter.ProviderID,
		SourceName:   filter.SourceName,
		BatchID:      filter.BatchID,
		PublishedAt:  datasetManifestPublishedAt(manifest),
	}, nil
}

// MaterializeDatasetPublication verifies a signed PNM/DPM publication, resolves
// the advertised shard/index bytes, and imports the shard into the local store.
//
// THE FETCH BUDGET BOUNDS THE FETCH, NOT THE IMPORT. opts.FetchBudget covers
// the manifest, shard and index fetches; the import runs under ctx alone.
// When one budget covered both (d988d443d made the import honor it), a
// shard that took longer to import than the budget left never landed: the
// import stopped at the deadline, the retry started again at record 0, and
// on host-01 (70-250 records/s) no 25-43K-record shard ever finished while
// the store write lock was held about 90% of the time (2026-09-28). The
// import still honors ctx (checked before every chunk, a stalled chunk
// abandoned at once), so canceling ctx still stops it promptly.
//
// A shard the store already recorded as a replicated publication (the
// feed-head path writes that row only after its import completes) is not
// fetched or imported again: see AlreadyImported.
func MaterializeDatasetPublication(ctx context.Context, store *FlatSQLStore, opts DatasetPublicationReplayOptions) (*DatasetPublicationReplayResult, error) {
	if store == nil {
		return nil, fmt.Errorf("store is required")
	}
	if opts.FetchByCID == nil {
		return nil, fmt.Errorf("CID fetcher is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	manifestCID, fileID, err := verifyDatasetPublicationPNM(opts.PNM, opts.ProviderPublicKey)
	if err != nil {
		return nil, err
	}
	fetchCtx, stopFetchBudget := ctx, context.CancelFunc(func() {})
	if opts.FetchBudget > 0 {
		fetchCtx, stopFetchBudget = context.WithTimeout(ctx, opts.FetchBudget)
	}
	defer stopFetchBudget()
	manifestBytes, err := fetchDatasetPublicationCID(fetchCtx, opts.FetchByCID, opts.FetchRetryDelays, manifestCID, -1)
	if err != nil {
		return nil, fmt.Errorf("fetch manifest CID %s: %w", manifestCID, err)
	}
	if err := verifyDatasetManifestCID(manifestBytes, manifestCID); err != nil {
		return nil, err
	}
	manifest, _, err := parseAndVerifyDatasetManifest(manifestBytes, opts.ProviderPublicKey)
	if err != nil {
		return nil, err
	}
	if dpmFileID := strings.TrimSpace(string(manifest.FILE_ID())); dpmFileID != fileID {
		return nil, fmt.Errorf("PNM FILE_ID %q does not match DPM FILE_ID %q", fileID, dpmFileID)
	}
	assetMap, err := manifestAssetMap(manifest)
	if err != nil {
		return nil, err
	}
	shardAsset, ok := assetMap["DATA_SHARD"]
	if !ok {
		return nil, fmt.Errorf("DPM missing DATA_SHARD asset")
	}
	indexAsset, ok := assetMap["QUERY_INDEX"]
	if !ok {
		return nil, fmt.Errorf("DPM missing QUERY_INDEX asset")
	}
	if opts.LaneAllowed != nil {
		schema := strings.TrimSpace(shardAsset.Schema)
		if schema == "" {
			schema = datasetFileIDSchema(fileID)
		}
		providerID, sourceNames := DatasetManifestLanes(manifest)
		for _, sourceName := range sourceNames {
			if !opts.LaneAllowed(schema, providerID, sourceName) {
				return nil, fmt.Errorf("%w: %s %s/%s", ErrDatasetPublicationLaneNotImported, schema, providerID, sourceName)
			}
		}
	}
	if pub, ok := store.replicatedDatasetShardPublication(shardAsset, indexAsset); ok &&
		(datasetRowWindow(manifest.QUERY(nil)).Limit == 0 || pub.ManifestCID == manifestCID && datasetPageMatches(manifest, pub)) {
		if err := recordManifestSourceBatchLicenses(store, manifest, pub.SchemaName); err != nil {
			return nil, err
		}
		return &DatasetPublicationReplayResult{
			ManifestCID:     manifestCID,
			ShardCID:        shardAsset.CID,
			IndexCID:        indexAsset.CID,
			SchemaName:      pub.SchemaName,
			RecordCount:     pub.RecordCount,
			QuerySHA256:     pub.QuerySHA256,
			ResultSHA256:    pub.ResultSHA256,
			ProviderID:      pub.ProviderID,
			SourceName:      pub.SourceName,
			BatchID:         pub.BatchID,
			PublishedAt:     datasetManifestPublishedAt(manifest),
			AlreadyImported: true,
		}, nil
	}
	// The signed DPM's figures bound the replay: the reservation is made
	// for them, the shard and index are fetched up to their stated bytes,
	// and an index listing more records than stated stores none. A
	// publication stating no records or no bytes has nothing to bound it.
	statedRecords := datasetManifestRecords(manifest)
	switch {
	case statedRecords == 0:
		return nil, fmt.Errorf("%w: its DPM states no records", ErrDatasetPublicationMisstated)
	case shardAsset.Bytes == 0:
		return nil, fmt.Errorf("%w: its DPM states a shard of 0 bytes", ErrDatasetPublicationMisstated)
	case indexAsset.Bytes == 0:
		return nil, fmt.Errorf("%w: its DPM states an index of 0 bytes", ErrDatasetPublicationMisstated)
	}
	if opts.Reserve != nil {
		release, err := opts.Reserve(int(statedRecords), datasetStatedBytes(shardAsset))
		if err != nil {
			return nil, err
		}
		defer release()
	}
	if opts.FetchByCIDToFile != nil {
		return materializeDatasetPublicationFromFiles(ctx, fetchCtx, store, opts, manifest, manifestCID, shardAsset, indexAsset)
	}
	return materializeDatasetPublicationFromBytes(ctx, fetchCtx, store, opts, manifest, manifestCID, shardAsset, indexAsset)
}

// replicatedDatasetShardPublication finds the store's publication row for
// exactly this shard and index: same schema, shard CID and index CID, and the
// same SHA-256s wherever both sides carry one. The feed-head path writes that
// row only after its import of the shard completed, so the records are here.
// A failed lookup answers "not recorded": the full path is always correct,
// because the import is CID-idempotent.
func (s *FlatSQLStore) replicatedDatasetShardPublication(shardAsset, indexAsset publicationAsset) (DatasetShardPublication, bool) {
	schema := strings.TrimSpace(shardAsset.Schema)
	shardCID := strings.TrimSpace(shardAsset.CID)
	indexCID := strings.TrimSpace(indexAsset.CID)
	if schema == "" || shardCID == "" || indexCID == "" {
		return DatasetShardPublication{}, false
	}
	pub, found, err := s.FindDatasetShardPublicationByCID(DatasetShardPublicationQuery{
		SchemaName:   schema,
		QueryProfile: DatasetPublicationQueryProfile,
	}, shardCID)
	if err != nil {
		log.Warnf("Dataset publication replay: look up shard %s on %s: %v (fetching it)", shardCID, schema, err)
		return DatasetShardPublication{}, false
	}
	if !found || pub.IndexCID != indexCID || pub.RecordCount <= 0 {
		return DatasetShardPublication{}, false
	}
	if !sameSHA256IfBothKnown(shardAsset.SHA256, pub.ShardSHA256) || !sameSHA256IfBothKnown(indexAsset.SHA256, pub.IndexSHA256) {
		return DatasetShardPublication{}, false
	}
	return pub, true
}

func sameSHA256IfBothKnown(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	return a == "" || b == "" || strings.EqualFold(a, b)
}

// materializeDatasetPublicationFromBytes fetches under fetchCtx and imports
// under ctx.
func materializeDatasetPublicationFromBytes(ctx, fetchCtx context.Context, store *FlatSQLStore, opts DatasetPublicationReplayOptions, manifest *dpm.DPM, manifestCID string, shardAsset, indexAsset publicationAsset) (*DatasetPublicationReplayResult, error) {
	shardBytes, err := fetchDatasetPublicationCID(fetchCtx, opts.FetchByCID, opts.FetchRetryDelays, shardAsset.CID, datasetStatedBytes(shardAsset))
	if err != nil {
		return nil, fmt.Errorf("fetch shard CID %s: %w", shardAsset.CID, misstatedFetch("shard", err))
	}
	if err := verifyBytesCIDAndHash("shard", shardBytes, shardAsset.CID, shardAsset.SHA256); err != nil {
		return nil, err
	}
	indexBytes, err := fetchDatasetPublicationCID(fetchCtx, opts.FetchByCID, opts.FetchRetryDelays, indexAsset.CID, datasetStatedBytes(indexAsset))
	if err != nil {
		return nil, fmt.Errorf("fetch index CID %s: %w", indexAsset.CID, misstatedFetch("index", err))
	}
	if err := verifyBytesCIDAndHash("index", indexBytes, indexAsset.CID, indexAsset.SHA256); err != nil {
		return nil, err
	}
	imported, index, err := store.importDatasetShardBytes(ctx, shardBytes, indexBytes, string(manifest.PROVIDER_PEER_ID()), manifest)
	if err != nil {
		return nil, err
	}
	if err := recordManifestSourceBatchLicenses(store, manifest, index.SchemaName); err != nil {
		return nil, err
	}
	if err := upsertMaterializedDatasetShardPublication(store, opts.PNM, manifest, manifestCID, shardAsset, indexAsset, int64(len(shardBytes)), sha256Hex(shardBytes), sha256Hex(indexBytes), index); err != nil {
		return nil, err
	}
	return &DatasetPublicationReplayResult{
		ManifestCID:  manifestCID,
		ShardCID:     shardAsset.CID,
		IndexCID:     indexAsset.CID,
		SchemaName:   index.SchemaName,
		RecordCount:  index.RecordCount,
		Imported:     imported,
		QuerySHA256:  index.QuerySHA256,
		ResultSHA256: index.ResultSHA256,
		ProviderID:   index.ProviderID,
		SourceName:   index.SourceName,
		BatchID:      index.BatchID,
		PublishedAt:  datasetManifestPublishedAt(manifest),
	}, nil
}

// materializeDatasetPublicationFromFiles fetches under fetchCtx and imports
// under ctx, in a work directory of its own that it removes on return.
func materializeDatasetPublicationFromFiles(ctx, fetchCtx context.Context, store *FlatSQLStore, opts DatasetPublicationReplayOptions, manifest *dpm.DPM, manifestCID string, shardAsset, indexAsset publicationAsset) (*DatasetPublicationReplayResult, error) {
	workDir, cleanup, err := datasetPublicationMaterializationWorkDir(opts.WorkDir)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	shardPath := filepath.Join(workDir, datasetPublicationPathComponent(shardAsset.CID)+".fbshard")
	indexPath := filepath.Join(workDir, datasetPublicationPathComponent(indexAsset.CID)+".index.json")
	if indexAsset.Schema == publicationstate.SchemaName {
		indexPath = strings.TrimSuffix(indexPath, ".json") + ".fb"
	}
	if err := fetchDatasetPublicationCIDToFile(fetchCtx, opts.FetchByCIDToFile, opts.FetchRetryDelays, shardAsset.CID, shardPath, datasetStatedBytes(shardAsset)); err != nil {
		return nil, fmt.Errorf("fetch shard CID %s: %w", shardAsset.CID, misstatedFetch("shard", err))
	}
	shardSHA, shardSize, err := verifyFileCIDAndHash("shard", shardPath, shardAsset.CID, shardAsset.SHA256)
	if err != nil {
		return nil, err
	}
	if err := fetchDatasetPublicationCIDToFile(fetchCtx, opts.FetchByCIDToFile, opts.FetchRetryDelays, indexAsset.CID, indexPath, datasetStatedBytes(indexAsset)); err != nil {
		return nil, fmt.Errorf("fetch index CID %s: %w", indexAsset.CID, misstatedFetch("index", err))
	}
	indexSHA, _, err := verifyFileCIDAndHash("index", indexPath, indexAsset.CID, indexAsset.SHA256)
	if err != nil {
		return nil, err
	}
	imported, index, err := store.importDatasetShardFiles(ctx, shardPath, indexPath, string(manifest.PROVIDER_PEER_ID()), manifest)
	if err != nil {
		return nil, err
	}
	if err := recordManifestSourceBatchLicenses(store, manifest, index.SchemaName); err != nil {
		return nil, err
	}
	if err := upsertMaterializedDatasetShardPublication(store, opts.PNM, manifest, manifestCID, shardAsset, indexAsset, shardSize, shardSHA, indexSHA, index); err != nil {
		return nil, err
	}
	return &DatasetPublicationReplayResult{
		ManifestCID:  manifestCID,
		ShardCID:     shardAsset.CID,
		IndexCID:     indexAsset.CID,
		SchemaName:   index.SchemaName,
		RecordCount:  index.RecordCount,
		Imported:     imported,
		QuerySHA256:  index.QuerySHA256,
		ResultSHA256: index.ResultSHA256,
		ProviderID:   index.ProviderID,
		SourceName:   index.SourceName,
		BatchID:      index.BatchID,
		PublishedAt:  datasetManifestPublishedAt(manifest),
	}, nil
}

// RegisterMaterializedDatasetPublication registers the publication listing row
// for a signed PNM/DPM that was already materialized into this store without
// recording its sdn_dataset_shard_publications entry (for example across an
// upgrade from builds prior to follower listing registration). It reads only
// content already held in the local IPFS repository and never imports records
// or hits the network. Returns (nil, nil) when the publication's blocks are
// not held locally or the publication was already retired.
func RegisterMaterializedDatasetPublication(ctx context.Context, store *FlatSQLStore, opts DatasetPublicationReplayOptions) (*DatasetPublicationReplayResult, error) {
	if store == nil {
		return nil, fmt.Errorf("store is required")
	}
	manifestCID, fileID, err := verifyDatasetPublicationPNM(opts.PNM, opts.ProviderPublicKey)
	if err != nil {
		return nil, err
	}
	manifestBytes, ok, err := readLocalPublicationContent(store, manifestCID, -1)
	if err != nil || !ok {
		return nil, err
	}
	if err := verifyDatasetManifestCID(manifestBytes, manifestCID); err != nil {
		return nil, err
	}
	manifest, _, err := parseAndVerifyDatasetManifest(manifestBytes, opts.ProviderPublicKey)
	if err != nil {
		return nil, err
	}
	if dpmFileID := strings.TrimSpace(string(manifest.FILE_ID())); dpmFileID != fileID {
		return nil, fmt.Errorf("PNM FILE_ID %q does not match DPM FILE_ID %q", fileID, dpmFileID)
	}
	assetMap, err := manifestAssetMap(manifest)
	if err != nil {
		return nil, err
	}
	shardAsset, ok := assetMap["DATA_SHARD"]
	if !ok {
		return nil, fmt.Errorf("DPM missing DATA_SHARD asset")
	}
	indexAsset, ok := assetMap["QUERY_INDEX"]
	if !ok {
		return nil, fmt.Errorf("DPM missing QUERY_INDEX asset")
	}
	if opts.LaneAllowed != nil {
		schema := strings.TrimSpace(shardAsset.Schema)
		if schema == "" {
			schema = datasetFileIDSchema(fileID)
		}
		providerID, sourceNames := DatasetManifestLanes(manifest)
		for _, sourceName := range sourceNames {
			if !opts.LaneAllowed(schema, providerID, sourceName) {
				return nil, fmt.Errorf("%w: %s %s/%s", ErrDatasetPublicationLaneNotImported, schema, providerID, sourceName)
			}
		}
	}
	shardSize, shardHeld := store.PublicationContentHeld(shardAsset.CID)
	if !shardHeld || (shardAsset.Bytes > 0 && shardSize != int64(shardAsset.Bytes)) {
		return nil, nil
	}
	indexSize, indexHeld := store.PublicationContentHeld(indexAsset.CID)
	if !indexHeld || (indexAsset.Bytes > 0 && indexSize != int64(indexAsset.Bytes)) {
		return nil, nil
	}
	var filter IndexedRecordQuery
	if query := manifest.QUERY(nil); query != nil && len(query.CANONICAL_QUERY()) > 0 {
		if parsed, parseErr := indexedRecordQueryFromCanonicalJSON(query.CANONICAL_QUERY()); parseErr == nil {
			filter = parsed
		}
	}
	var index *DatasetExportIndex
	// Paired source snapshots need their cutoffs. A signed page also needs
	// its held index to agree with its selection before entering the listing.
	if datasetRowWindow(manifest.QUERY(nil)).Limit != 0 || filter.BatchID == "" || datasetManifestRecords(manifest) <= 0 {
		indexBytes, held, readErr := readLocalPublicationContent(store, indexAsset.CID, datasetStatedBytes(indexAsset))
		if readErr != nil || !held {
			return nil, readErr
		}
		if err := verifyBytesCIDAndHash("index", indexBytes, indexAsset.CID, indexAsset.SHA256); err != nil {
			return nil, err
		}
		parsed, parseErr := parseDatasetExportIndexBytes(indexBytes)
		if parseErr != nil {
			return nil, parseErr
		}
		if err := validateDatasetImportIndex(manifest, parsed, shardSize, indexSize); err != nil {
			return nil, err
		}
		index = parsed
	}
	pub := datasetShardPublicationFromMaterialized(opts.PNM, manifest, manifestCID, shardAsset, indexAsset, shardSize, shardAsset.SHA256, indexAsset.SHA256, index)
	if pub.SchemaName == "" || pub.RecordCount <= 0 || pub.Limit <= 0 || pub.ShardCID == "" || pub.IndexCID == "" {
		return nil, nil
	}
	retirement, retired, err := store.DatasetPublicationReplayState(DatasetPublicationRetirementKey(pub))
	if err != nil {
		return nil, fmt.Errorf("read publication retirement: %w", err)
	}
	if retired && retirement.State == "retired" {
		return nil, nil
	}
	if err := store.UpsertDatasetShardPublication(pub); err != nil {
		return nil, fmt.Errorf("record materialized dataset shard publication: %w", err)
	}
	return &DatasetPublicationReplayResult{
		ManifestCID:     manifestCID,
		ShardCID:        pub.ShardCID,
		IndexCID:        pub.IndexCID,
		SchemaName:      pub.SchemaName,
		RecordCount:     pub.RecordCount,
		QuerySHA256:     pub.QuerySHA256,
		ResultSHA256:    pub.ResultSHA256,
		ProviderID:      pub.ProviderID,
		SourceName:      pub.SourceName,
		BatchID:         pub.BatchID,
		PublishedAt:     pub.PublishedAt,
		AlreadyImported: true,
	}, nil
}

// Materialization verified the PNM and DPM signatures before registering
// this row. Reopen exactly that manifest by CID to bind a later completion
// statement to the signed page, without consulting a live source or index.
func (s *FlatSQLStore) verifyFollowedBatchPage(pub DatasetShardPublication, total int64) error {
	if pub.ManifestCID == "" {
		return fmt.Errorf("%w: batch %s has no manifest at offset %d", ErrDatasetPublicationCompletionMisstated, pub.BatchID, pub.Offset)
	}
	data, held, err := readLocalPublicationContent(s, pub.ManifestCID, -1)
	if err != nil {
		return fmt.Errorf("read local manifest %s: %w", pub.ManifestCID, err)
	}
	if !held {
		return fmt.Errorf("%w: manifest %s is unavailable", ErrDatasetPublicationWindowsNotHeld, pub.ManifestCID)
	}
	if err := verifyDatasetManifestCID(data, pub.ManifestCID); err != nil {
		return err
	}
	if len(data) < 8 || !dpm.DPMBufferHasIdentifier(data) {
		return fmt.Errorf("%w: manifest %s is not a DPM", ErrDatasetPublicationCompletionMisstated, pub.ManifestCID)
	}
	manifest := dpm.GetRootAsDPM(data, 0)
	if !datasetPageMatches(manifest, pub) {
		return fmt.Errorf("%w: manifest %s does not bind the listed batch page at offset %d", ErrDatasetPublicationCompletionMisstated, pub.ManifestCID, pub.Offset)
	}
	if signed := datasetRowWindow(manifest.QUERY(nil)).TotalCount; signed != uint64(total) {
		return fmt.Errorf("%w: manifest %s states %d records, completion states %d", ErrDatasetPublicationCompletionMisstated, pub.ManifestCID, signed, total)
	}
	return nil
}

// DatasetManifestLaneFromLocalContent returns the (providerID, sourceName) of
// manifestCID when its bytes are already held in the local IPFS repository.
// It performs no network I/O and returns ("", "") if not held locally.
func DatasetManifestLaneFromLocalContent(store *FlatSQLStore, manifestCID string) (string, string) {
	if store == nil || strings.TrimSpace(manifestCID) == "" {
		return "", ""
	}
	data, ok, err := readLocalPublicationContent(store, strings.TrimSpace(manifestCID), 1<<20)
	if err != nil || !ok || len(data) < 8 || !dpm.DPMBufferHasIdentifier(data) {
		return "", ""
	}
	manifest := dpm.GetRootAsDPM(data, 0)
	providerID, sources := DatasetManifestLanes(manifest)
	sourceName := ""
	if len(sources) > 0 {
		sourceName = sources[0]
	}
	return strings.TrimSpace(providerID), strings.TrimSpace(sourceName)
}

func readLocalPublicationContent(store *FlatSQLStore, cid string, maxBytes int64) ([]byte, bool, error) {
	size, held := store.PublicationContentHeld(cid)
	if !held {
		return nil, false, nil
	}
	if maxBytes >= 0 && size > maxBytes {
		return nil, false, nil
	}
	reader, _, err := store.OpenPublicationContent(cid)
	if err != nil {
		return nil, false, nil
	}
	defer reader.Close()
	if maxBytes >= 0 {
		data, err := io.ReadAll(io.LimitReader(reader, maxBytes+1))
		if err != nil {
			return nil, false, err
		}
		if int64(len(data)) > maxBytes {
			return nil, false, nil
		}
		return data, true, nil
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}

func datasetShardPublicationFromMaterialized(pnmBytes []byte, manifest *dpm.DPM, manifestCID string, shardAsset, indexAsset publicationAsset, shardByteCount int64, shardSHA256, indexSHA256 string, index *DatasetExportIndex) DatasetShardPublication {
	var filter IndexedRecordQuery
	var querySHA256, resultSHA256 string
	if manifest != nil {
		if query := manifest.QUERY(nil); query != nil {
			querySHA256 = strings.TrimSpace(string(query.QUERY_SHA256()))
			resultSHA256 = strings.TrimSpace(string(query.RESULT_SHA256()))
			if len(query.CANONICAL_QUERY()) > 0 {
				if parsed, err := indexedRecordQueryFromCanonicalJSON(query.CANONICAL_QUERY()); err == nil {
					filter = parsed
				}
			}
		}
	}
	manifestProvider, manifestSources := DatasetManifestLanes(manifest)
	manifestSource := ""
	if len(manifestSources) > 0 {
		manifestSource = manifestSources[0]
	}
	pub := DatasetShardPublication{
		SchemaName:   strings.TrimSpace(shardAsset.Schema),
		ProviderID:   strings.TrimSpace(filter.ProviderID),
		SourceName:   strings.TrimSpace(filter.SourceName),
		BatchID:      strings.TrimSpace(filter.BatchID),
		QueryProfile: DatasetPublicationQueryProfile,
		Offset:       filter.Offset,
		Limit:        filter.Limit,
		ByteCount:    shardByteCount,
		ShardCID:     strings.TrimSpace(shardAsset.CID),
		IndexCID:     strings.TrimSpace(indexAsset.CID),
		ManifestCID:  strings.TrimSpace(manifestCID),
		ShardSHA256:  strings.TrimSpace(shardAsset.SHA256),
		IndexSHA256:  strings.TrimSpace(indexAsset.SHA256),
		QuerySHA256:  querySHA256,
		ResultSHA256: resultSHA256,
		PublishedAt:  datasetManifestPublishedAt(manifest),
	}
	if len(pnmBytes) > 0 {
		pub.PNMCID = computeCID(pnmBytes)
	}
	if index != nil {
		if strings.TrimSpace(index.SchemaName) != "" {
			pub.SchemaName = strings.TrimSpace(index.SchemaName)
		}
		if strings.TrimSpace(index.ProviderID) != "" {
			pub.ProviderID = strings.TrimSpace(index.ProviderID)
		}
		if strings.TrimSpace(index.SourceName) != "" {
			pub.SourceName = strings.TrimSpace(index.SourceName)
		}
		if strings.TrimSpace(index.BatchID) != "" {
			pub.BatchID = strings.TrimSpace(index.BatchID)
		}
		if index.RecordCount > 0 {
			pub.RecordCount = index.RecordCount
		}
		if strings.TrimSpace(index.ShardSHA256) != "" && pub.ShardSHA256 == "" {
			pub.ShardSHA256 = strings.TrimSpace(index.ShardSHA256)
		}
		if strings.TrimSpace(index.QuerySHA256) != "" {
			pub.QuerySHA256 = strings.TrimSpace(index.QuerySHA256)
		}
		if strings.TrimSpace(index.ResultSHA256) != "" {
			pub.ResultSHA256 = strings.TrimSpace(index.ResultSHA256)
		}
		if index.PublicationCutoff > 0 || index.PublicationSourceCutoff > 0 {
			cutoff := int64(index.PublicationCutoff)
			sourceCutoff := int64(index.PublicationSourceCutoff)
			pub.PublicationCutoff = &cutoff
			pub.PublicationSourceCutoff = &sourceCutoff
		}
	}
	if pub.SchemaName == "" {
		pub.SchemaName = strings.TrimSpace(filter.SchemaName)
	}
	if pub.ProviderID == "" {
		pub.ProviderID = strings.TrimSpace(manifestProvider)
	}
	if pub.SourceName == "" {
		pub.SourceName = strings.TrimSpace(manifestSource)
	}
	if pub.RecordCount <= 0 {
		if stated := datasetManifestRecords(manifest); stated > 0 {
			pub.RecordCount = int(stated)
		}
	}
	if pub.Offset < 0 {
		pub.Offset = 0
	}
	if pub.Limit <= 0 {
		pub.Limit = pub.RecordCount
	}
	if pub.ByteCount <= 0 && shardAsset.Bytes > 0 {
		pub.ByteCount = int64(shardAsset.Bytes)
	}
	if pub.ShardSHA256 == "" {
		pub.ShardSHA256 = strings.TrimSpace(shardSHA256)
	}
	if pub.IndexSHA256 == "" {
		pub.IndexSHA256 = strings.TrimSpace(indexSHA256)
	}
	if pub.ResultSHA256 == "" {
		pub.ResultSHA256 = pub.ShardSHA256
	}
	return pub
}

func upsertMaterializedDatasetShardPublication(store *FlatSQLStore, pnmBytes []byte, manifest *dpm.DPM, manifestCID string, shardAsset, indexAsset publicationAsset, shardByteCount int64, shardSHA256, indexSHA256 string, index *DatasetExportIndex) error {
	pub := datasetShardPublicationFromMaterialized(pnmBytes, manifest, manifestCID, shardAsset, indexAsset, shardByteCount, shardSHA256, indexSHA256, index)
	if pub.SchemaName == "" || pub.RecordCount <= 0 || pub.Limit <= 0 || pub.ShardCID == "" || pub.IndexCID == "" {
		return nil
	}
	if err := store.UpsertDatasetShardPublication(pub); err != nil {
		return fmt.Errorf("record materialized dataset shard publication: %w", err)
	}
	return nil
}

// recordManifestSourceBatchLicenses copies the license terms a verified DPM
// binds into the importing node's own batch-license table, so that a
// subscriber that later republishes these records carries the same terms. The
// schema's own words: "share-alike terms propagate from this batch to every
// derived record" — that propagation has to survive the hop, or the second
// publisher strips the license off data it did not originate.
//
// DPMSourceBatch carries no provider id of its own, so provider attribution
// follows the same rule the signature round-trip uses (rebuildUnsignedDataset
// Manifest): the query binding's first PROVIDER_ID, else the provider peer id.
func recordManifestSourceBatchLicenses(store *FlatSQLStore, manifest *dpm.DPM, schemaName string) error {
	if store == nil || manifest == nil || strings.TrimSpace(schemaName) == "" {
		return nil
	}
	providerID := strings.TrimSpace(string(manifest.PROVIDER_PEER_ID()))
	batchID := ""
	if query := manifest.QUERY(nil); query != nil {
		if query.ROW_LIMIT() != 0 {
			batchID = string(query.BATCH_IDS(0))
		}
		if providerIDs := dpmStringVectorValues(query.PROVIDER_IDSLength(), query.PROVIDER_IDS); len(providerIDs) > 0 {
			providerID = providerIDs[0]
		}
	}
	for i := 0; i < manifest.SOURCESLength(); i++ {
		var source dpm.DPMSourceBatch
		if !manifest.SOURCES(&source, i) {
			continue
		}
		license := SourceBatchLicense{
			SchemaName: schemaName,
			ProviderID: providerID,
			SourceName: string(source.SOURCE_NAME()),
			BatchID:    string(source.SOURCE_SHA256()),
			License:    string(source.LICENSE()),
			LicenseURL: string(source.LICENSE_URL()),
			Citation:   string(source.CITATION()),
		}
		if batchID != "" {
			license.BatchID = batchID
		}
		if license.IsEmpty() {
			continue
		}
		if err := store.UpsertSourceBatchLicense(license); err != nil {
			return fmt.Errorf("record imported source batch license: %w", err)
		}
	}
	return nil
}

// datasetPublicationMaterializationWorkDir makes one attempt's work directory
// and returns the cleanup that removes it. Under a configured root it is a
// fresh subdirectory, never the root itself: the files used to land directly
// in the root under their CIDs with a no-op cleanup, so every attempt's shard
// stayed behind (host-01: 581 files, 12 GB in dataset-publication-replay by
// 2026-09-28), and two attempts on one shard shared a path.
func datasetPublicationMaterializationWorkDir(configured string) (string, func(), error) {
	configured = strings.TrimSpace(configured)
	if configured != "" {
		if err := os.MkdirAll(configured, 0o700); err != nil {
			return "", func() {}, fmt.Errorf("create dataset publication work dir: %w", err)
		}
		attemptDir, err := os.MkdirTemp(configured, "attempt-*")
		if err != nil {
			return "", func() {}, fmt.Errorf("create dataset publication attempt dir: %w", err)
		}
		return attemptDir, func() { _ = os.RemoveAll(attemptDir) }, nil
	}
	tmpDir, err := os.MkdirTemp("", "sdn-dataset-publication-*")
	if err != nil {
		return "", func() {}, fmt.Errorf("create dataset publication temp dir: %w", err)
	}
	return tmpDir, func() { _ = os.RemoveAll(tmpDir) }, nil
}

// PruneStaleDatasetPublicationWork removes every top-level entry of a
// dataset-publication work root (the replay root, the feed-head sync root)
// last modified before cutoff, and reports how many entries and file bytes it
// removed. Each attempt removes its own work when it returns, so what is
// older than this process was left by an earlier one: the shards the replay
// kept before it cleaned up after itself, and the directories of attempts a
// restart interrupted. Called at boot with the boot time as cutoff, it
// cannot touch an attempt of this process. The root itself is kept; a
// missing root is not an error.
func PruneStaleDatasetPublicationWork(root string, cutoff time.Time) (int, int64, error) {
	root = strings.TrimSpace(root)
	if root == "" {
		return 0, 0, nil
	}
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, fmt.Errorf("read dataset publication work root %s: %w", root, err)
	}
	removed := 0
	var removedBytes int64
	var errs []error
	for _, entry := range entries {
		path := filepath.Join(root, entry.Name())
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !info.ModTime().Before(cutoff) {
			continue
		}
		size := datasetPublicationWorkBytes(path, info)
		if err := os.RemoveAll(path); err != nil {
			errs = append(errs, fmt.Errorf("remove stale dataset publication work %s: %w", path, err))
			continue
		}
		removed++
		removedBytes += size
	}
	return removed, removedBytes, errors.Join(errs...)
}

// datasetPublicationWorkBytes sums the regular files at or under path
// without following links.
func datasetPublicationWorkBytes(path string, info os.FileInfo) int64 {
	if info.Mode().IsRegular() {
		return info.Size()
	}
	if !info.IsDir() {
		return 0
	}
	var total int64
	_ = filepath.WalkDir(path, func(_ string, d os.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil
		}
		if fi, err := d.Info(); err == nil {
			total += fi.Size()
		}
		return nil
	})
	return total
}

// fetchDatasetPublicationCID fetches cidValue up to maxBytes (none when
// negative), retrying after retryDelays; content larger than maxBytes is
// not fetched again.
func fetchDatasetPublicationCID(ctx context.Context, fetch func(context.Context, string, int64) ([]byte, error), retryDelays []time.Duration, cidValue string, maxBytes int64) ([]byte, error) {
	var lastErr error
	for attempt := 0; ; attempt++ {
		data, err := fetch(ctx, cidValue, maxBytes)
		if err == nil {
			if maxBytes >= 0 && int64(len(data)) > maxBytes {
				return nil, &CIDLargerThanLimitError{CID: cidValue, Limit: maxBytes, Size: int64(len(data))}
			}
			return data, nil
		}
		var large *CIDLargerThanLimitError
		if errors.As(err, &large) {
			return nil, err
		}
		lastErr = err
		if attempt >= len(retryDelays) {
			return nil, lastErr
		}
		delay := retryDelays[attempt]
		if delay <= 0 {
			continue
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// fetchDatasetPublicationCIDToFile is fetchDatasetPublicationCID to a file:
// a file larger than maxBytes is removed and not fetched again.
func fetchDatasetPublicationCIDToFile(ctx context.Context, fetch func(context.Context, string, string, int64) error, retryDelays []time.Duration, cidValue, path string, maxBytes int64) error {
	var lastErr error
	for attempt := 0; ; attempt++ {
		err := fetch(ctx, cidValue, path, maxBytes)
		if err == nil {
			info, statErr := os.Stat(path)
			if statErr == nil && maxBytes >= 0 && info.Size() > maxBytes {
				_ = os.Remove(path)
				return &CIDLargerThanLimitError{CID: cidValue, Limit: maxBytes, Size: info.Size()}
			}
			return nil
		}
		_ = os.Remove(path)
		var large *CIDLargerThanLimitError
		if errors.As(err, &large) {
			return err
		}
		lastErr = err
		if attempt >= len(retryDelays) {
			return lastErr
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(retryDelays[attempt]):
		}
	}
}

func verifyDatasetPublicationPNM(pnmBytes []byte, providerPublicKey crypto.PubKey) (string, string, error) {
	if len(pnmBytes) == 0 {
		return "", "", fmt.Errorf("PNM bytes are required")
	}
	if providerPublicKey == nil {
		return "", "", fmt.Errorf("provider public key is required")
	}
	if !PNM.SizePrefixedPNMBufferHasIdentifier(pnmBytes) {
		return "", "", fmt.Errorf("PNM buffer missing identifier")
	}
	pnm := PNM.GetSizePrefixedRootAsPNM(pnmBytes, 0)
	manifestCID := strings.TrimSpace(string(pnm.CID()))
	fileID := strings.TrimSpace(string(pnm.FILE_ID()))
	if manifestCID == "" {
		return "", "", fmt.Errorf("PNM missing manifest CID")
	}
	if fileID == "" {
		return "", "", fmt.Errorf("PNM missing FILE_ID")
	}
	pnmSignature, err := hex.DecodeString(strings.TrimSpace(string(pnm.SIGNATURE())))
	if err != nil {
		return "", "", fmt.Errorf("decode PNM signature: %w", err)
	}
	if err := sds.VerifySDSSignature(
		strings.TrimSpace(string(pnm.SIGNATURE_TYPE())),
		providerPublicKey,
		datasetPublicationPNMSignaturePayload(manifestCID, fileID),
		pnmSignature,
	); err != nil {
		return "", "", err
	}
	return manifestCID, fileID, nil
}

// ImportDatasetShard imports a native FlatSQL size-prefixed dataset shard using
// its materialized export index. It is idempotent because records are content
// addressed in the underlying FlatSQL tables.
func (s *FlatSQLStore) ImportDatasetShard(shardBytes, indexBytes []byte, providerPeerID string) (int, *DatasetExportIndex, error) {
	return s.ImportDatasetShardContext(context.Background(), shardBytes, indexBytes, providerPeerID)
}

// ImportDatasetShardContext is ImportDatasetShard under ctx: see
// importDatasetShardRecords for how the deadline holds.
func (s *FlatSQLStore) ImportDatasetShardContext(ctx context.Context, shardBytes, indexBytes []byte, providerPeerID string) (int, *DatasetExportIndex, error) {
	return s.importDatasetShardBytes(ctx, shardBytes, indexBytes, providerPeerID, nil)
}

// validateDatasetImportIndex checks the complete sidecar before the first
// record is stored. Unpaged publications retain their stated upper bound.
// For a signed page the index must describe the exact same selection, bytes
// and count. Its shard CID can be a raw CID even when IPFS serves a UnixFS
// root, so compare the signed byte digest across those representations.
func validateDatasetImportIndex(manifest *dpm.DPM, index *DatasetExportIndex, shardSize, indexSize int64) error {
	if manifest == nil {
		return nil
	}
	stated := datasetManifestRecords(manifest)
	if int64(index.RecordCount) > stated {
		return fmt.Errorf("%w: its DPM states %d records and its index lists %d; none was stored", ErrDatasetPublicationMisstated, stated, index.RecordCount)
	}
	query := manifest.QUERY(nil)
	if query == nil || query.ROW_LIMIT() == 0 {
		return nil
	}
	assets, err := manifestAssetMap(manifest)
	if err != nil {
		return err
	}
	if int64(index.RecordCount) != stated || uint64(shardSize) != assets["DATA_SHARD"].Bytes || uint64(indexSize) != assets["QUERY_INDEX"].Bytes {
		return fmt.Errorf("%w: signed DPM page does not match its index count or asset sizes", ErrDatasetPublicationMisstated)
	}
	filter, err := indexedRecordQueryFromCanonicalJSON(query.CANONICAL_QUERY())
	if err != nil || index.SchemaName != filter.SchemaName || index.ProviderID != filter.ProviderID ||
		index.SourceName != filter.SourceName || index.BatchID != filter.BatchID ||
		index.QuerySHA256 != string(query.QUERY_SHA256()) || index.ResultSHA256 != string(query.RESULT_SHA256()) ||
		index.ShardSHA256 != index.ResultSHA256 {
		return fmt.Errorf("index differs from the DPM row window scope or digests")
	}
	// Use the exporter's serializer for the selection metadata. No records
	// are read through this projection.
	filter.Selection = &PublicationSelection{
		Batch: index.BatchID, Cutoff: index.PublicationCutoff, SourceCutoff: index.PublicationSourceCutoff,
		SourceSequences: index.PublicationSourceSequences,
	}
	canonical, err := canonicalQueryJSON(filter)
	if err != nil || !bytes.Equal(canonical, query.CANONICAL_QUERY()) {
		return fmt.Errorf("index differs from the signed publication selection")
	}
	var offset int64
	for _, record := range index.Records {
		tags := record.SourceTags
		if tags.ProviderID != filter.ProviderID || tags.SourceName != filter.SourceName || tags.BatchID != filter.BatchID {
			return fmt.Errorf("index record %s differs from the signed batch", record.CID)
		}
		if record.Offset != offset || record.Length <= 0 || record.Length > shardSize-offset-4 {
			return fmt.Errorf("%w: index record %s does not cover the next shard frame", ErrDatasetPublicationMisstated, record.CID)
		}
		offset += 4 + record.Length
	}
	if offset != shardSize {
		return fmt.Errorf("%w: index does not cover the complete shard", ErrDatasetPublicationMisstated)
	}
	return nil
}

func (s *FlatSQLStore) importDatasetShardBytes(ctx context.Context, shardBytes, indexBytes []byte, providerPeerID string, manifest *dpm.DPM) (int, *DatasetExportIndex, error) {
	if s == nil {
		return 0, nil, fmt.Errorf("store is required")
	}
	index, err := parseDatasetExportIndexBytes(indexBytes)
	if err != nil {
		return 0, nil, err
	}
	if err := validateDatasetImportIndex(manifest, index, int64(len(shardBytes)), int64(len(indexBytes))); err != nil {
		return 0, nil, err
	}
	if err := verifyBytesCIDAndHash("shard", shardBytes, index.ShardCID, index.ShardSHA256); err != nil {
		return 0, nil, err
	}
	if index.ResultSHA256 != "" && sha256Hex(shardBytes) != index.ResultSHA256 {
		return 0, nil, fmt.Errorf("shard result SHA-256 does not match index")
	}
	imported, importedIndex, err := s.importDatasetShardRecords(ctx, index, providerPeerID, func(record DatasetExportIndexRecord) ([]byte, error) {
		if record.Offset < 0 || record.Length < 0 || record.Offset+4+record.Length > int64(len(shardBytes)) {
			return nil, fmt.Errorf("record %s offset/length outside shard", record.CID)
		}
		frame := shardBytes[record.Offset:]
		length := int64(binary.LittleEndian.Uint32(frame[:4]))
		if length != record.Length {
			return nil, fmt.Errorf("record %s frame length = %d, want %d", record.CID, length, record.Length)
		}
		return frame[4 : 4+length], nil
	})
	if err != nil {
		return imported, nil, err
	}
	return imported, importedIndex, nil
}

// ImportDatasetShardFromFiles imports a native FlatSQL size-prefixed dataset
// shard from disk using its materialized export index. The shard payload is
// verified from the file and records are read one at a time, avoiding whole
// shard hydration in memory.
func (s *FlatSQLStore) ImportDatasetShardFromFiles(shardPath, indexPath, providerPeerID string) (int, *DatasetExportIndex, error) {
	return s.ImportDatasetShardFromFilesContext(context.Background(), shardPath, indexPath, providerPeerID)
}

// ImportDatasetShardFromFilesContext is ImportDatasetShardFromFiles under ctx:
// see importDatasetShardRecords for how the deadline holds.
func (s *FlatSQLStore) ImportDatasetShardFromFilesContext(ctx context.Context, shardPath, indexPath, providerPeerID string) (int, *DatasetExportIndex, error) {
	return s.importDatasetShardFiles(ctx, shardPath, indexPath, providerPeerID, nil)
}

func (s *FlatSQLStore) importDatasetShardFiles(ctx context.Context, shardPath, indexPath, providerPeerID string, manifest *dpm.DPM) (int, *DatasetExportIndex, error) {
	if s == nil {
		return 0, nil, fmt.Errorf("store is required")
	}
	shardPath = strings.TrimSpace(shardPath)
	indexPath = strings.TrimSpace(indexPath)
	if shardPath == "" {
		return 0, nil, fmt.Errorf("shard path is required")
	}
	if indexPath == "" {
		return 0, nil, fmt.Errorf("index path is required")
	}
	indexBytes, err := os.ReadFile(indexPath)
	if err != nil {
		return 0, nil, fmt.Errorf("read dataset export index: %w", err)
	}
	index, err := parseDatasetExportIndexBytes(indexBytes)
	if err != nil {
		return 0, nil, err
	}
	shardSHA, shardSize, err := verifyFileCIDAndHash("shard", shardPath, index.ShardCID, index.ShardSHA256)
	if err != nil {
		return 0, nil, err
	}
	if err := validateDatasetImportIndex(manifest, index, shardSize, int64(len(indexBytes))); err != nil {
		return 0, nil, err
	}
	if index.ResultSHA256 != "" && shardSHA != index.ResultSHA256 {
		return 0, nil, fmt.Errorf("shard result SHA-256 does not match index")
	}
	shardFile, err := os.Open(shardPath)
	if err != nil {
		return 0, nil, fmt.Errorf("open dataset shard: %w", err)
	}
	defer shardFile.Close()

	imported, importedIndex, err := s.importDatasetShardRecords(ctx, index, providerPeerID, func(record DatasetExportIndexRecord) ([]byte, error) {
		if record.Offset < 0 || record.Length < 0 || record.Offset+4+record.Length > shardSize {
			return nil, fmt.Errorf("record %s offset/length outside shard", record.CID)
		}
		var frameLength [4]byte
		if _, err := shardFile.ReadAt(frameLength[:], record.Offset); err != nil {
			return nil, fmt.Errorf("read record %s frame length: %w", record.CID, err)
		}
		length := int64(binary.LittleEndian.Uint32(frameLength[:]))
		if length != record.Length {
			return nil, fmt.Errorf("record %s frame length = %d, want %d", record.CID, length, record.Length)
		}
		if record.Length > int64(^uint(0)>>1) {
			return nil, fmt.Errorf("record %s length exceeds addressable memory", record.CID)
		}
		data := make([]byte, int(record.Length))
		if _, err := shardFile.ReadAt(data, record.Offset+4); err != nil {
			return nil, fmt.Errorf("read record %s payload: %w", record.CID, err)
		}
		return data, nil
	})
	if err != nil {
		return imported, nil, err
	}
	return imported, importedIndex, nil
}

type datasetShardRecordReader func(record DatasetExportIndexRecord) ([]byte, error)

func parseDatasetExportIndexBytes(indexBytes []byte) (*DatasetExportIndex, error) {
	var index DatasetExportIndex
	if len(indexBytes) < 12 || string(indexBytes[8:12]) != "$PST" {
		// Released export indexes retain their original compatibility reader.
		if err := json.Unmarshal(indexBytes, &index); err != nil {
			return nil, fmt.Errorf("parse dataset export index: %w", err)
		}
	} else if err := unmarshalPublication(indexBytes, &index); err != nil {
		return nil, fmt.Errorf("parse dataset export index: %w", err)
	}
	if index.Version != 1 {
		return nil, fmt.Errorf("dataset export index version = %d, want 1", index.Version)
	}
	if strings.TrimSpace(index.SchemaName) == "" {
		return nil, fmt.Errorf("dataset export index missing schema name")
	}
	if index.RecordCount != len(index.Records) {
		return nil, fmt.Errorf("dataset export index record count = %d, want %d records", index.RecordCount, len(index.Records))
	}
	return &index, nil
}

// importDatasetShardRecords imports a shard chunk by chunk.
//
// THE CALLER'S DEADLINE HOLDS. The import took no context, so a replication
// whose COMMIT stalled in the engine ran on past its caller's deadline — one
// run sat 11 minutes inside the commit against a 2-minute deadline (stress
// campaign 2026-09-27). ctx is checked before every chunk, and a chunk that is
// still running when ctx ends is left to finish in the background (its
// commit cannot be interrupted from Go; the engine's per-call budget bounds
// it) while the caller gets ctx's error at once. No chunk starts after the
// deadline; the import is CID-idempotent, so a retry converges.
//
// A retry converges only if it can finish, so no caller gives the import a
// deadline sized for something else: the publication replay bounds its fetch
// and imports under the node context, as the feed-head path does, and that
// context's cancellation at shutdown is what this check cuts short.
func (s *FlatSQLStore) importDatasetShardRecords(ctx context.Context, index *DatasetExportIndex, providerPeerID string, readRecord datasetShardRecordReader) (int, *DatasetExportIndex, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if index == nil {
		return 0, nil, fmt.Errorf("dataset export index is required")
	}
	if _, err := sds.SchemaNameToTable(index.SchemaName); err != nil {
		return 0, nil, fmt.Errorf("invalid schema name: %w", err)
	}

	// Chunked lock windows (importChunkEnd: storeWriteChunkSize records per
	// store write-lock hold + transaction; one engine PUT of up to
	// format4PutChunk records on format 5). The pre-chunking shape — ONE lock hold + ONE tx
	// spanning the entire shard — blacked out the whole data API for the
	// import duration when a peer announced a full-catalog dataset
	// (2026-07-06: readers waited >11 min on s.mu.RLock behind a 31.8K-record
	// import). Each chunk commits atomically; the import is CID-idempotent
	// (existing CIDs are mirrored, not duplicated), so a mid-shard failure
	// followed by the announcement retry converges — the same consistency
	// readers already observe from the record-by-record datasync path.
	imported := 0
	records := index.Records
	for start, end := 0, 0; start < len(records); start = end {
		end = s.importChunkEnd(records, start)
		if err := ctx.Err(); err != nil {
			return imported, nil, fmt.Errorf("dataset shard import of %s stopped before record %d of %d: %w", index.SchemaName, start, len(records), err)
		}
		n, err := s.importDatasetShardChunkWithin(ctx, index, providerPeerID, records[start:end], readRecord)
		imported += n
		if err != nil {
			return imported, nil, err
		}
	}
	return imported, index, nil
}

// format5ImportChunkBytes bounds the record bytes one format-5 import chunk
// reads into memory; format4PutChunk bounds its record count. The engine
// takes a PUT of that size in one call and splits it to its write slot.
const format5ImportChunkBytes = 8 << 20

// importChunkEnd is the end of the import chunk that starts at start. A
// format-5 store takes up to format4PutChunk records or
// format5ImportChunkBytes of record bytes per chunk (at least one record);
// the store-lock window of the other formats stays storeWriteChunkSize.
func (s *FlatSQLStore) importChunkEnd(records []DatasetExportIndexRecord, start int) int {
	if _, format5 := s.rb.(format4Backend); !format5 {
		return min(start+storeWriteChunkSize, len(records))
	}
	end := start
	var size int64
	for end < len(records) && end-start < format4PutChunk {
		if end > start && size+records[end].Length > format5ImportChunkBytes {
			break
		}
		size += records[end].Length
		end++
	}
	return end
}

// importDatasetShardChunkHook runs inside each chunk's lock hold (tests: a
// chunk that stalls the way a slow COMMIT does).
var importDatasetShardChunkHook atomic.Pointer[func()]

// importDatasetShardChunkWithin runs one chunk and waits for it no longer than
// ctx allows.
func (s *FlatSQLStore) importDatasetShardChunkWithin(ctx context.Context, index *DatasetExportIndex, providerPeerID string, records []DatasetExportIndexRecord, readRecord datasetShardRecordReader) (int, error) {
	if ctx.Done() == nil {
		return s.importDatasetShardChunk(index, providerPeerID, records, readRecord)
	}
	type chunkResult struct {
		n   int
		err error
	}
	done := make(chan chunkResult, 1)
	started := time.Now()
	go func() {
		n, err := s.importDatasetShardChunk(index, providerPeerID, records, readRecord)
		done <- chunkResult{n, err}
	}()
	select {
	case r := <-done:
		return r.n, r.err
	case <-ctx.Done():
		go func() {
			r := <-done
			log.Warnf("Dataset shard import of %s: a %d-record chunk the caller abandoned at its deadline finished %s later (%d imported, err=%v)",
				index.SchemaName, len(records), time.Since(started).Round(time.Millisecond), r.n, r.err)
		}()
		return 0, fmt.Errorf("dataset shard import of %s: a %d-record chunk was still running at the deadline after %s (it finishes in the background; no further chunk starts): %w",
			index.SchemaName, len(records), time.Since(started).Round(time.Millisecond), ctx.Err())
	}
}

// importDatasetShardChunk imports one chunk of shard records under one store
// lock and one control transaction (the pre-chunking
// importDatasetShardRecords body).
func (s *FlatSQLStore) importDatasetShardChunk(index *DatasetExportIndex, providerPeerID string, records []DatasetExportIndexRecord, readRecord datasetShardRecordReader) (int, error) {
	if s.rb != nil {
		return s.rb.importDatasetShardChunk(index, providerPeerID, records, readRecord)
	}
	defer s.lockWriteForMirror("importDatasetShardChunk", datasetShardFrameBytes(records))()
	if hook := importDatasetShardChunkHook.Load(); hook != nil {
		(*hook)()
	}
	if err := s.closedErr(); err != nil {
		return 0, err
	}

	// WS7.3d routed-only writes: imported rows land in the provider's
	// (producer, standard) table (pre-created outside the tx — no DDL inside).
	routedTable, err := s.ensureProducerStandardTable(routedProducerID(providerPeerID), index.SchemaName)
	if err != nil {
		return 0, fmt.Errorf("ensure (producer, standard) table: %w", err)
	}
	// FILTERED read source: upsertSourceTagsTx below looks each record up BY CID
	// once per imported row, inside the store write lock. An outer-only predicate
	// full-scans every (producer, standard) table per row — see
	// recordReadSourceFiltered.
	readSource, err := s.recordReadSourceFiltered(index.SchemaName, "cid = ?1")
	if err != nil {
		return 0, fmt.Errorf("record read source: %w", err)
	}

	tx, err := s.db.Begin()
	if err != nil {
		return 0, fmt.Errorf("begin dataset shard import: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	imported := 0
	now := time.Now().Unix()
	// Records of a ROUTED schema are mirrored into the engine record vtabs
	// after the chunk commits, exactly as StoreWithSourceTags does on the
	// local write path. Without this, a materialized dataset shard was
	// durable but INVISIBLE to every flow that reads through
	// storage.flatsql_query_stream -> QueryRawStream until the next process
	// boot rebuilt the hot window — which is precisely the cellular cache
	// lane's failure mode: host-01 materializes host-02's $TBS feed head and
	// the aggregate cache still answers empty
	// (sdn-tbs-feed-sync-for-cache-lane).
	var enginePending []engineIngest
	var superseded []string
	engineRouted := s.engineRoutesSchema(index.SchemaName)
	for _, record := range records {
		data, err := readRecord(record)
		if err != nil {
			return imported, err
		}
		// Accept either the current CIDv1 (raw codec, sha2-256 multihash) or
		// the legacy bare SHA-256 hex digest computeCID emitted before loop
		// A4: dataset shard bundles exported by an older build carry
		// bare-hex CIDs in their index JSON, and those bundles must remain
		// importable. Either way the record keeps the identity it already
		// carries in the (trusted, signed) index — importing never rewrites
		// record.CID to the new format.
		if computeCID(data) != record.CID && sha256Hex(data) != record.CID {
			return imported, fmt.Errorf("record CID mismatch for indexed record %s", record.CID)
		}
		tags := record.SourceTags
		if strings.TrimSpace(tags.ProviderID) == "" {
			tags.ProviderID = strings.TrimSpace(providerPeerID)
		}
		// The peer that served this shard IS the producer of record for these
		// rows, and it is the one fact this node knows first-hand. Two shapes
		// arrive without one: an empty tag, and normalizeSourceTags' back-fill
		// of the PROVIDER name — which the producer feed correctly refuses to
		// report as a peer, because a provider name is not an identity. Either
		// way the shard would fill this store while the board showed an idle
		// node. A tag that names a DIFFERENT peer is left alone: that is a
		// relayed record and its origin is not ours to rewrite.
		if producer := strings.TrimSpace(tags.ProducerPeerID); producer == "" || producer == strings.TrimSpace(tags.ProviderID) {
			tags.ProducerPeerID = strings.TrimSpace(providerPeerID)
		}

		var existing int
		err = tx.QueryRow(`SELECT 1 FROM sdn_record_index WHERE schema_name = ? AND cid = ?`, index.SchemaName, record.CID).Scan(&existing)
		switch {
		case err == nil:
			// Repeat CID: record it under this provider's table too.
			gone := s.mirrorRoutedRecordFromExisting(tx, index.SchemaName, record.CID, strings.TrimSpace(providerPeerID), nil, strings.TrimSpace(tags.SourceName))
			superseded = append(superseded, gone...)
		case errors.Is(err, sql.ErrNoRows):
			stored, err := s.storableRecordBytes(index.SchemaName, data)
			if err != nil {
				return imported, err
			}
			keys := recordSupersedeKeys(index.SchemaName, data, strings.TrimSpace(tags.SourceName))
			gone, err := s.supersedeInProducerTableTx(tx, index.SchemaName, routedTable, keys, record.CID)
			if err != nil {
				return imported, err
			}
			superseded = append(superseded, gone...)
			rowID, err := insertSchemaMetadataReturningRowID(tx, routedTable, storedRecord{cid: record.CID, peerID: strings.TrimSpace(providerPeerID), timestamp: now, data: stored, createdAt: now, supersedeKey: keys.stored})
			if err != nil {
				return imported, fmt.Errorf("store imported %s record %s: %w", index.SchemaName, record.CID, err)
			}
			if err := upsertRecordIndexExec(tx, index.SchemaName, record.CID, now, data, s.fullTextState(index.SchemaName)); err != nil {
				log.Warnf("Failed to index imported %s record %s: %v", index.SchemaName, record.CID[:16]+"...", err)
			}
			if engineRouted {
				enginePending = append(enginePending, engineIngest{cid: record.CID, data: data, source: engineSourceName(&tags)})
			}
			imported++
			if strings.TrimSpace(tags.ProviderID) != "" && strings.TrimSpace(tags.SourceName) != "" {
				if err := insertNewSourceTagsTx(tx, index.SchemaName, record.CID, tags, int64(len(stored)), rowID); err != nil {
					return imported, err
				}
			}
		default:
			return imported, fmt.Errorf("check imported %s record %s: %w", index.SchemaName, record.CID, err)
		}

		if err == nil && strings.TrimSpace(tags.ProviderID) != "" && strings.TrimSpace(tags.SourceName) != "" {
			if err := upsertSourceTagsTx(tx, readSource, index.SchemaName, record.CID, tags, record.Length); err != nil {
				return imported, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return imported, fmt.Errorf("commit dataset shard import: %w", err)
	}
	committed = true
	if len(superseded) > 0 {
		if _, err := s.tombstoneEngineRecordsLocked(index.SchemaName, superseded, nil); err != nil {
			return imported, err
		}
	}
	if len(enginePending) > 0 {
		// The engine vtab is a cache over the durable substrate committed
		// above, so a mirroring failure never unwinds the import; only a
		// poisoned (trapped) runtime is returned.
		if _, err := s.ingestEngineRecords(index.SchemaName, enginePending, nil); err != nil {
			return imported, fmt.Errorf("mirror imported %s records into the engine: %w", index.SchemaName, err)
		}
	}
	return imported, nil
}

// BuildSignedDatasetPublicationManifest writes a signed SDS DPM manifest that
// binds an exported shard, its materialized query index, source batches, and the
// canonical replay query.
func BuildSignedDatasetPublicationManifest(outputDir string, opts DatasetPublicationManifestOptions) (*DatasetPublicationManifest, error) {
	if strings.TrimSpace(outputDir) == "" {
		return nil, fmt.Errorf("output dir is required")
	}
	if opts.Export == nil {
		return nil, fmt.Errorf("dataset export is required")
	}
	if strings.TrimSpace(opts.DatasetID) == "" {
		return nil, fmt.Errorf("dataset id is required")
	}
	if strings.TrimSpace(opts.UpdateID) == "" {
		return nil, fmt.Errorf("update id is required")
	}
	if strings.TrimSpace(opts.FileID) == "" {
		opts.FileID = datasetPublicationFileID(opts)
	}
	if strings.TrimSpace(opts.ProviderPeerID) == "" {
		return nil, fmt.Errorf("provider peer id is required")
	}
	if len(opts.SigningKey) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("ed25519 signing key is required")
	}
	if opts.PublishedAt.IsZero() {
		opts.PublishedAt = time.Now().UTC()
	}
	if opts.QueryEngine == "" {
		opts.QueryEngine = "FlatSQL"
	}
	if opts.QueryEngineVers == "" {
		opts.QueryEngineVers = "sdn-index-v1"
	}

	if datasetManifestMisstate != nil && opts.Export != nil {
		export := *opts.Export
		export.SourceBatches = append([]DatasetExportSourceBatch(nil), opts.Export.SourceBatches...)
		datasetManifestMisstate(&export)
		opts.Export = &export
	}
	if w := opts.RowWindow; w.Limit != 0 && (w.Offset > w.TotalCount || uint64(opts.Export.RecordCount) != w.recordCount()) {
		return nil, fmt.Errorf("exported %d records outside signed DPM window offset=%d limit=%d total=%d", opts.Export.RecordCount, w.Offset, w.Limit, w.TotalCount)
	}
	unsigned, err := buildDatasetPublicationManifestBytes(opts, nil, "")
	if err != nil {
		return nil, err
	}
	payloadHash := sha256.Sum256(unsigned)
	signature := ed25519.Sign(opts.SigningKey, payloadHash[:])
	signed, err := buildDatasetPublicationManifestBytes(opts, signature, "Ed25519")
	if err != nil {
		return nil, err
	}
	manifestSHA := sha256Hex(signed)
	manifestCID, err := DatasetManifestCID(signed)
	if err != nil {
		return nil, fmt.Errorf("compute manifest CID: %w", err)
	}
	manifestPath := filepath.Join(outputDir, "manifests", fmt.Sprintf("%s-%s.dpm", opts.DatasetID, manifestSHA[:16]))
	if err := writeImmutableExportFile(manifestPath, signed); err != nil {
		return nil, err
	}
	return &DatasetPublicationManifest{
		Path:                   manifestPath,
		CID:                    manifestCID,
		FileID:                 strings.TrimSpace(opts.FileID),
		SHA256:                 manifestSHA,
		Bytes:                  signed,
		ByteLength:             int64(len(signed)),
		Signature:              signature,
		SignaturePayloadSHA256: payloadHash,
	}, nil
}

func buildDatasetPublicationManifestBytes(opts DatasetPublicationManifestOptions, signature []byte, signatureType string) ([]byte, error) {
	export := opts.Export
	if opts.RowWindow.Limit != 0 && opts.QueryEngine != "FlatSQL" {
		return nil, fmt.Errorf("DPM row windows require a FlatSQL query")
	}
	batchID, err := opts.RowWindow.validate(export)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(export.ShardCID) == "" || strings.TrimSpace(export.IndexCID) == "" {
		return nil, fmt.Errorf("export shard and index CIDs are required")
	}
	if strings.TrimSpace(export.QuerySHA256) == "" || strings.TrimSpace(export.ResultSHA256) == "" {
		return nil, fmt.Errorf("export query and result hashes are required")
	}

	builder := flatbuffers.NewBuilder(1024)
	version := builder.CreateString("1.0.0")
	datasetID := builder.CreateString(opts.DatasetID)
	updateID := builder.CreateString(opts.UpdateID)
	fileIDValue := strings.TrimSpace(opts.FileID)
	if fileIDValue == "" {
		fileIDValue = datasetPublicationFileID(opts)
	}
	fileID := builder.CreateString(fileIDValue)
	providerPeerID := builder.CreateString(opts.ProviderPeerID)
	providerEPMCID := builder.CreateString(opts.ProviderEPMCID)
	publishedAt := builder.CreateString(opts.PublishedAt.UTC().Format(time.RFC3339Nano))
	signatureTypeOffset := builder.CreateString(signatureType)
	indexSchema, indexSchemaHash := "DPM.index.json", opts.SchemaHash
	if strings.HasSuffix(export.IndexPath, ".index.fb") {
		indexSchema, indexSchemaHash = publicationstate.SchemaName, strings.TrimSpace(opts.IndexSchemaHash)
		if indexSchemaHash == "" {
			indexSchemaHash = publicationstate.SchemaSHA256()
		}
	}

	assetOffsets := []flatbuffers.UOffsetT{
		buildDPMAsset(builder, "data", export.ShardCID, "/ipfs/"+export.ShardCID, filepath.Base(export.ShardPath), fileIDValue, export.ShardBytes, export.ShardSHA256, export.ResultSHA256, export.SchemaName, opts.SchemaHash, export.ContentKeyID),
		buildDPMAsset(builder, "index", export.IndexCID, "/ipfs/"+export.IndexCID, filepath.Base(export.IndexPath), fileIDValue, export.IndexBytes, export.IndexSHA256, "", indexSchema, indexSchemaHash, export.ContentKeyID),
	}
	for _, aux := range opts.AuxiliaryAssets {
		if strings.TrimSpace(aux.CID) == "" {
			return nil, fmt.Errorf("auxiliary DPM asset requires a CID")
		}
		assetOffsets = append(assetOffsets, buildDPMAsset(builder, "other", aux.CID, "/ipfs/"+aux.CID, aux.FileName, aux.FileID, aux.ByteLength, aux.ByteSHA256, aux.DataRoot, aux.SchemaName, "", ""))
	}
	assetsVector := buildOffsetVector(builder, assetOffsets, dpm.DPMStartASSETSVector)

	sourceOffsets := make([]flatbuffers.UOffsetT, 0, len(export.SourceBatches))
	for _, source := range export.SourceBatches {
		sourceOffsets = append(sourceOffsets, buildDPMSourceBatch(builder, source))
	}
	sourcesVector := buildOffsetVector(builder, sourceOffsets, dpm.DPMStartSOURCESVector)
	queryOffset := buildDPMQueryBinding(builder, export, opts, batchID)
	encryptionOffset := buildDPMEncryptionBinding(builder, export)
	signatureOffset := flatbuffers.UOffsetT(0)
	if len(signature) > 0 {
		signatureOffset = builder.CreateByteVector(signature)
	}

	dpm.DPMStart(builder)
	dpm.DPMAddVERSION(builder, version)
	dpm.DPMAddDATASET_ID(builder, datasetID)
	dpm.DPMAddUPDATE_ID(builder, updateID)
	dpm.DPMAddFILE_ID(builder, fileID)
	dpm.DPMAddPROVIDER_PEER_ID(builder, providerPeerID)
	dpm.DPMAddPROVIDER_EPM_CID(builder, providerEPMCID)
	dpm.DPMAddPUBLISH_TIMESTAMP(builder, publishedAt)
	dpm.DPMAddASSETS(builder, assetsVector)
	dpm.DPMAddSOURCES(builder, sourcesVector)
	dpm.DPMAddQUERY(builder, queryOffset)
	dpm.DPMAddENCRYPTION(builder, encryptionOffset)
	if signatureOffset != 0 {
		dpm.DPMAddPROVIDER_SIGNATURE(builder, signatureOffset)
		dpm.DPMAddSIGNATURE_TYPE(builder, signatureTypeOffset)
	}
	root := dpm.DPMEnd(builder)
	dpm.FinishDPMBuffer(builder, root)
	return append([]byte(nil), builder.FinishedBytes()...), nil
}

func buildDPMAsset(builder *flatbuffers.Builder, kind, cidValue, multiaddr, fileName, fileID string, byteLength int64, byteSHA256, dataRoot, schemaName, schemaHash, contentKeyID string) flatbuffers.UOffsetT {
	cidOffset := builder.CreateString(cidValue)
	multiaddrOffset := builder.CreateString(multiaddr)
	fileNameOffset := builder.CreateString(fileName)
	fileIDOffset := builder.CreateString(fileID)
	byteSHAOffset := builder.CreateString(byteSHA256)
	dataRootOffset := builder.CreateString(dataRoot)
	schemaNameOffset := builder.CreateString(schemaName)
	schemaHashOffset := builder.CreateString(schemaHash)
	contentKeyOffset := builder.CreateString(contentKeyID)
	dpm.DPMAssetStart(builder)
	switch kind {
	case "data":
		dpm.DPMAssetAddASSET_KIND(builder, 0)
	case "index":
		dpm.DPMAssetAddASSET_KIND(builder, 1)
	case "manifest":
		dpm.DPMAssetAddASSET_KIND(builder, 2)
	default:
		dpm.DPMAssetAddASSET_KIND(builder, 3)
	}
	dpm.DPMAssetAddTRANSPORT_KIND(builder, 0)
	dpm.DPMAssetAddCID(builder, cidOffset)
	dpm.DPMAssetAddMULTIFORMAT_ADDRESS(builder, multiaddrOffset)
	dpm.DPMAssetAddFILE_NAME(builder, fileNameOffset)
	dpm.DPMAssetAddFILE_ID(builder, fileIDOffset)
	if byteLength > 0 {
		dpm.DPMAssetAddBYTE_LENGTH(builder, uint64(byteLength))
	}
	dpm.DPMAssetAddBYTE_SHA256(builder, byteSHAOffset)
	dpm.DPMAssetAddDATA_ROOT(builder, dataRootOffset)
	dpm.DPMAssetAddSCHEMA_NAME(builder, schemaNameOffset)
	dpm.DPMAssetAddSCHEMA_HASH(builder, schemaHashOffset)
	dpm.DPMAssetAddCONTENT_KEY_ID(builder, contentKeyOffset)
	return dpm.DPMAssetEnd(builder)
}

func buildDPMSourceBatch(builder *flatbuffers.Builder, source DatasetExportSourceBatch) flatbuffers.UOffsetT {
	sourceName := builder.CreateString(source.SourceName)
	sourceURL := builder.CreateString(source.SourceURL)
	sourceSHA := builder.CreateString(source.SourceSHA256)
	httpETag := builder.CreateString(source.HTTPETag)
	httpLastModified := builder.CreateString(source.HTTPLastModified)
	retrievedAt := builder.CreateString(source.RetrievedAt)
	parserVersion := builder.CreateString(source.ParserVersion)
	// License fields are written ONLY when the batch declared them. A batch
	// with no license metadata must produce the exact bytes this node produced
	// before license carriage existed: an unset FlatBuffers slot leaves the
	// vtable — and therefore the manifest CID and the provider signature —
	// unchanged. The share-alike flag has no DPM field; it stays node-side
	// (SourceBatchLicense) and in the wasm-authored provenance sidecar.
	var license, licenseURL, citation flatbuffers.UOffsetT
	if strings.TrimSpace(source.License) != "" {
		license = builder.CreateString(source.License)
	}
	if strings.TrimSpace(source.LicenseURL) != "" {
		licenseURL = builder.CreateString(source.LicenseURL)
	}
	if strings.TrimSpace(source.Citation) != "" {
		citation = builder.CreateString(source.Citation)
	}
	dpm.DPMSourceBatchStart(builder)
	dpm.DPMSourceBatchAddSOURCE_NAME(builder, sourceName)
	dpm.DPMSourceBatchAddSOURCE_URL(builder, sourceURL)
	dpm.DPMSourceBatchAddSOURCE_SHA256(builder, sourceSHA)
	dpm.DPMSourceBatchAddHTTP_ETAG(builder, httpETag)
	dpm.DPMSourceBatchAddHTTP_LAST_MODIFIED(builder, httpLastModified)
	dpm.DPMSourceBatchAddRETRIEVED_AT(builder, retrievedAt)
	dpm.DPMSourceBatchAddPARSER_VERSION(builder, parserVersion)
	dpm.DPMSourceBatchAddRECORD_COUNT(builder, source.RecordCount)
	if license != 0 {
		dpm.DPMSourceBatchAddLICENSE(builder, license)
	}
	if licenseURL != 0 {
		dpm.DPMSourceBatchAddLICENSE_URL(builder, licenseURL)
	}
	if citation != 0 {
		dpm.DPMSourceBatchAddCITATION(builder, citation)
	}
	return dpm.DPMSourceBatchEnd(builder)
}

const datasetCanonicalOrder = "FlatSQL export order v1"

func buildDPMQueryBinding(builder *flatbuffers.Builder, export *DatasetExport, opts DatasetPublicationManifestOptions, batchID string) flatbuffers.UOffsetT {
	canonicalQuery := builder.CreateString(export.CanonicalQuery)
	querySHA := builder.CreateString(export.QuerySHA256)
	resultSHA := builder.CreateString(export.ResultSHA256)
	queryEngine := builder.CreateString(opts.QueryEngine)
	queryEngineVersion := builder.CreateString(opts.QueryEngineVers)
	canonicalOrder := builder.CreateString(datasetCanonicalOrder)
	queryProtocol := builder.CreateString("")
	windowStart, windowEnd := queryWindowFromCanonical(export.CanonicalQuery)
	windowStartOffset := builder.CreateString(windowStart)
	windowEndOffset := builder.CreateString(windowEnd)
	schemaNames := buildStringVector(builder, []string{export.SchemaName}, dpm.DPMQueryBindingStartSCHEMA_NAMESVector)
	providerIDs := buildStringVector(builder, uniqueNonEmptySourceField(export.SourceBatches, func(s DatasetExportSourceBatch) string { return s.ProviderID }), dpm.DPMQueryBindingStartPROVIDER_IDSVector)
	sourceNames := buildStringVector(builder, uniqueNonEmptySourceField(export.SourceBatches, func(s DatasetExportSourceBatch) string { return s.SourceName }), dpm.DPMQueryBindingStartSOURCE_NAMESVector)
	var batches []string
	if opts.RowWindow.Limit != 0 {
		batches = []string{batchID}
	} else {
		batches = uniqueNonEmptySourceField(export.SourceBatches, func(s DatasetExportSourceBatch) string { return s.SourceSHA256 })
	}
	batchIDs := buildStringVector(builder, batches, dpm.DPMQueryBindingStartBATCH_IDSVector)

	dpm.DPMQueryBindingStart(builder)
	dpm.DPMQueryBindingAddCANONICAL_QUERY(builder, canonicalQuery)
	dpm.DPMQueryBindingAddQUERY_SHA256(builder, querySHA)
	dpm.DPMQueryBindingAddRESULT_SHA256(builder, resultSHA)
	dpm.DPMQueryBindingAddQUERY_ENGINE(builder, queryEngine)
	dpm.DPMQueryBindingAddQUERY_ENGINE_VERSION(builder, queryEngineVersion)
	dpm.DPMQueryBindingAddCANONICAL_ORDER(builder, canonicalOrder)
	dpm.DPMQueryBindingAddQUERY_PROTOCOL(builder, queryProtocol)
	dpm.DPMQueryBindingAddSCHEMA_NAMES(builder, schemaNames)
	dpm.DPMQueryBindingAddPROVIDER_IDS(builder, providerIDs)
	dpm.DPMQueryBindingAddSOURCE_NAMES(builder, sourceNames)
	dpm.DPMQueryBindingAddBATCH_IDS(builder, batchIDs)
	dpm.DPMQueryBindingAddWINDOW_START(builder, windowStartOffset)
	dpm.DPMQueryBindingAddWINDOW_END(builder, windowEndOffset)
	dpm.DPMQueryBindingAddROW_OFFSET(builder, opts.RowWindow.Offset)
	dpm.DPMQueryBindingAddROW_LIMIT(builder, opts.RowWindow.Limit)
	dpm.DPMQueryBindingAddTOTAL_COUNT(builder, opts.RowWindow.TotalCount)
	return dpm.DPMQueryBindingEnd(builder)
}

func buildDPMEncryptionBinding(builder *flatbuffers.Builder, export *DatasetExport) flatbuffers.UOffsetT {
	contentKey := builder.CreateString(export.ContentKeyID)
	policy := builder.CreateString(export.EncryptionPolicy)
	algorithm := builder.CreateString("")
	dpm.DPMEncryptionBindingStart(builder)
	dpm.DPMEncryptionBindingAddENCRYPTED(builder, export.ContentKeyID != "" && export.ContentKeyID != "public")
	dpm.DPMEncryptionBindingAddALGORITHM(builder, algorithm)
	dpm.DPMEncryptionBindingAddCONTENT_KEY_ID(builder, contentKey)
	dpm.DPMEncryptionBindingAddPOLICY_ID(builder, policy)
	return dpm.DPMEncryptionBindingEnd(builder)
}

func buildOffsetVector(builder *flatbuffers.Builder, offsets []flatbuffers.UOffsetT, start func(*flatbuffers.Builder, int) flatbuffers.UOffsetT) flatbuffers.UOffsetT {
	start(builder, len(offsets))
	for i := len(offsets) - 1; i >= 0; i-- {
		builder.PrependUOffsetT(offsets[i])
	}
	return builder.EndVector(len(offsets))
}

func buildStringVector(builder *flatbuffers.Builder, values []string, start func(*flatbuffers.Builder, int) flatbuffers.UOffsetT) flatbuffers.UOffsetT {
	offsets := make([]flatbuffers.UOffsetT, 0, len(values))
	for _, value := range values {
		offsets = append(offsets, builder.CreateString(value))
	}
	return buildOffsetVector(builder, offsets, start)
}

func uniqueNonEmptySourceField(sources []DatasetExportSourceBatch, selectValue func(DatasetExportSourceBatch) string) []string {
	seen := map[string]bool{}
	values := make([]string, 0, len(sources))
	for _, source := range sources {
		value := strings.TrimSpace(selectValue(source))
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		values = append(values, value)
	}
	return values
}

func queryWindowFromCanonical(canonical string) (string, string) {
	// The canonical query JSON already carries the full replay filter. These
	// fields are optional DPM conveniences, so leave them empty here rather than
	// parsing the canonical document a second time.
	return "", ""
}

// datasetFileIDSchema is the "<name>.fbs" part of a publication FILE_ID.
func datasetFileIDSchema(fileID string) string {
	for _, part := range strings.Split(fileID, ":") {
		if part = strings.TrimSpace(part); strings.HasSuffix(part, ".fbs") {
			return part
		}
	}
	return ""
}

func datasetPublicationFileID(opts DatasetPublicationManifestOptions) string {
	parts := []string{strings.TrimSpace(opts.DatasetID), strings.TrimSpace(opts.Export.SchemaName), strings.TrimSpace(opts.UpdateID)}
	nonEmpty := make([]string, 0, len(parts))
	for _, part := range parts {
		if part != "" {
			nonEmpty = append(nonEmpty, part)
		}
	}
	return strings.Join(nonEmpty, ":")
}

type publicationAsset struct {
	DataRoot string
	Kind     string
	CID      string
	File     string
	SHA256   string
	Bytes    uint64
	Schema   string
}

func parseAndVerifyDatasetManifest(manifestBytes []byte, providerPublicKey crypto.PubKey) (*dpm.DPM, []byte, error) {
	if !dpm.DPMBufferHasIdentifier(manifestBytes) {
		return nil, nil, fmt.Errorf("DPM buffer missing identifier")
	}
	manifest := dpm.GetRootAsDPM(manifestBytes, 0)

	signature := manifest.PROVIDER_SIGNATUREBytes()
	if len(signature) == 0 {
		return nil, nil, fmt.Errorf("DPM provider signature is required")
	}
	unsigned, err := rebuildUnsignedDatasetManifest(manifest)
	if err != nil {
		return nil, nil, err
	}
	payloadHash := sha256.Sum256(unsigned)
	if err := sds.VerifySDSSignature(
		strings.TrimSpace(string(manifest.SIGNATURE_TYPE())),
		providerPublicKey,
		payloadHash[:],
		signature,
	); err != nil {
		return nil, nil, err
	}
	if false {
		return nil, nil, fmt.Errorf("invalid DPM provider signature")
	}
	return manifest, unsigned, nil
}

func rebuildUnsignedDatasetManifest(manifest *dpm.DPM) ([]byte, error) {
	query := manifest.QUERY(nil)
	if query == nil {
		return nil, fmt.Errorf("DPM missing query binding")
	}
	assetMap, err := manifestAssetMap(manifest)
	if err != nil {
		return nil, err
	}
	shard, ok := assetMap["DATA_SHARD"]
	if !ok {
		return nil, fmt.Errorf("DPM missing DATA_SHARD asset")
	}
	index, ok := assetMap["QUERY_INDEX"]
	if !ok {
		return nil, fmt.Errorf("DPM missing QUERY_INDEX asset")
	}
	publishedAt, err := time.Parse(time.RFC3339Nano, string(manifest.PUBLISH_TIMESTAMP()))
	if err != nil {
		return nil, fmt.Errorf("parse DPM publish timestamp: %w", err)
	}
	providerIDs := dpmStringVectorValues(query.PROVIDER_IDSLength(), query.PROVIDER_IDS)
	providerID := string(manifest.PROVIDER_PEER_ID())
	if len(providerIDs) > 0 {
		providerID = providerIDs[0]
	}
	sourceBatches := make([]DatasetExportSourceBatch, 0, manifest.SOURCESLength())
	for i := 0; i < manifest.SOURCESLength(); i++ {
		var source dpm.DPMSourceBatch
		if !manifest.SOURCES(&source, i) {
			continue
		}
		sourceBatches = append(sourceBatches, DatasetExportSourceBatch{
			ProviderID:       providerID,
			SourceName:       string(source.SOURCE_NAME()),
			SourceURL:        string(source.SOURCE_URL()),
			SourceSHA256:     string(source.SOURCE_SHA256()),
			HTTPETag:         string(source.HTTP_ETAG()),
			HTTPLastModified: string(source.HTTP_LAST_MODIFIED()),
			RetrievedAt:      string(source.RETRIEVED_AT()),
			ParserVersion:    string(source.PARSER_VERSION()),
			RecordCount:      source.RECORD_COUNT(),
			// License terms are part of the signed bytes: a manifest that
			// carries them must be rebuilt with them or its own signature
			// stops verifying.
			License:    string(source.LICENSE()),
			LicenseURL: string(source.LICENSE_URL()),
			Citation:   string(source.CITATION()),
		})
	}
	export := &DatasetExport{
		SchemaName:     shard.Schema,
		CanonicalQuery: string(query.CANONICAL_QUERY()),
		QuerySHA256:    string(query.QUERY_SHA256()),
		ResultSHA256:   string(query.RESULT_SHA256()),
		ShardPath:      shard.File,
		ShardSHA256:    shard.SHA256,
		ShardCID:       shard.CID,
		ShardBytes:     int64(shard.Bytes),
		IndexPath:      index.File,
		IndexSHA256:    index.SHA256,
		IndexCID:       index.CID,
		IndexBytes:     int64(index.Bytes),
		SourceBatches:  sourceBatches,
	}
	if enc := manifest.ENCRYPTION(nil); enc != nil {
		export.ContentKeyID = string(enc.CONTENT_KEY_ID())
		export.EncryptionPolicy = string(enc.POLICY_ID())
	}
	// OTHER-kind auxiliary assets (e.g. archive-plane source feed-head
	// references) are part of the signed manifest bytes; rebuild them in
	// vector order or signature verification of any manifest carrying them
	// would fail.
	var auxiliaryAssets []DPMAuxiliaryAsset
	for i := 0; i < manifest.ASSETSLength(); i++ {
		var asset dpm.DPMAsset
		if !manifest.ASSETS(&asset, i) {
			continue
		}
		if asset.ASSET_KIND().String() != "OTHER" {
			continue
		}
		auxiliaryAssets = append(auxiliaryAssets, DPMAuxiliaryAsset{
			CID:        string(asset.CID()),
			FileName:   string(asset.FILE_NAME()),
			FileID:     string(asset.FILE_ID()),
			DataRoot:   string(asset.DATA_ROOT()),
			SchemaName: string(asset.SCHEMA_NAME()),
			ByteSHA256: string(asset.BYTE_SHA256()),
			ByteLength: int64(asset.BYTE_LENGTH()),
		})
	}
	window := datasetRowWindow(query)
	if window.Limit != 0 {
		// These projected fields are regenerated below. Refuse a different
		// projection in the received manifest before a reader can use it.
		q, err := indexedRecordQueryFromCanonicalJSON(query.CANONICAL_QUERY())
		if err != nil || query.BATCH_IDSLength() != 1 || string(query.BATCH_IDS(0)) != q.BatchID ||
			query.SCHEMA_NAMESLength() != 1 || string(query.SCHEMA_NAMES(0)) != q.SchemaName ||
			query.PROVIDER_IDSLength() != 1 || string(query.PROVIDER_IDS(0)) != q.ProviderID ||
			query.SOURCE_NAMESLength() != 1 || string(query.SOURCE_NAMES(0)) != q.SourceName ||
			string(query.CANONICAL_ORDER()) != datasetCanonicalOrder || len(query.QUERY_PROTOCOL()) != 0 ||
			len(query.WINDOW_START()) != 0 || len(query.WINDOW_END()) != 0 || shard.DataRoot != export.ResultSHA256 {
			return nil, fmt.Errorf("DPM row window scope or order differs from its canonical query")
		}
	}
	return buildDatasetPublicationManifestBytes(DatasetPublicationManifestOptions{
		RowWindow:       window,
		Export:          export,
		DatasetID:       string(manifest.DATASET_ID()),
		UpdateID:        string(manifest.UPDATE_ID()),
		FileID:          string(manifest.FILE_ID()),
		ProviderPeerID:  string(manifest.PROVIDER_PEER_ID()),
		ProviderEPMCID:  string(manifest.PROVIDER_EPM_CID()),
		PublishedAt:     publishedAt,
		SchemaHash:      shardSchemaHash(manifest, shard.Kind),
		IndexSchemaHash: shardSchemaHash(manifest, index.Kind),
		QueryEngine:     string(query.QUERY_ENGINE()),
		QueryEngineVers: string(query.QUERY_ENGINE_VERSION()),
		AuxiliaryAssets: auxiliaryAssets,
	}, nil, "")
}

func dpmStringVectorValues(length int, read func(int) []byte) []string {
	values := make([]string, 0, length)
	for i := 0; i < length; i++ {
		value := strings.TrimSpace(string(read(i)))
		if value != "" {
			values = append(values, value)
		}
	}
	return values
}

func shardSchemaHash(manifest *dpm.DPM, kind string) string {
	for i := 0; i < manifest.ASSETSLength(); i++ {
		var asset dpm.DPMAsset
		if manifest.ASSETS(&asset, i) && asset.ASSET_KIND().String() == kind {
			return string(asset.SCHEMA_HASH())
		}
	}
	return ""
}

func manifestAssetMap(manifest *dpm.DPM) (map[string]publicationAsset, error) {
	assets := make(map[string]publicationAsset, manifest.ASSETSLength())
	for i := 0; i < manifest.ASSETSLength(); i++ {
		var asset dpm.DPMAsset
		if !manifest.ASSETS(&asset, i) {
			continue
		}
		kind := asset.ASSET_KIND().String()
		cidValue := strings.TrimSpace(string(asset.CID()))
		if cidValue == "" {
			return nil, fmt.Errorf("DPM %s asset missing CID", kind)
		}
		if _, present := assets[kind]; present && (kind == "DATA_SHARD" || kind == "QUERY_INDEX") && datasetRowWindow(manifest.QUERY(nil)).Limit != 0 {
			return nil, fmt.Errorf("DPM row window has multiple %s assets", kind)
		}
		assets[kind] = publicationAsset{
			DataRoot: string(asset.DATA_ROOT()),
			Kind:     kind,
			CID:      cidValue,
			File:     strings.TrimSpace(string(asset.FILE_NAME())),
			SHA256:   strings.TrimSpace(string(asset.BYTE_SHA256())),
			Bytes:    asset.BYTE_LENGTH(),
			Schema:   strings.TrimSpace(string(asset.SCHEMA_NAME())),
		}
	}
	return assets, nil
}

// The PNM commits to the published DPM address. DatasetManifestCID applies
// the publisher's raw SHA-256 or UnixFS addressing rule to the entire file.
func verifyDatasetManifestCID(data []byte, expectedCID string) error {
	localCID, err := DatasetManifestCID(data)
	if err != nil {
		return fmt.Errorf("compute manifest CID: %w", err)
	}
	if localCID != expectedCID {
		return fmt.Errorf("manifest CID %s does not match expected CID %s", localCID, expectedCID)
	}
	return nil
}

func verifyBytesCIDAndHash(label string, data []byte, expectedCID, expectedSHA string) error {
	localCID, err := cidV1RawSHA256(data)
	if err != nil {
		return fmt.Errorf("compute %s CID: %w", label, err)
	}
	if localCID == expectedCID {
		if expectedSHA != "" && sha256Hex(data) != expectedSHA {
			return fmt.Errorf("%s SHA-256 does not match expected hash", label)
		}
		return nil
	}
	if expectedSHA == "" {
		return fmt.Errorf("%s CID %s does not match expected CID %s", label, localCID, expectedCID)
	}
	if sha256Hex(data) != expectedSHA {
		return fmt.Errorf("%s SHA-256 does not match expected hash", label)
	}
	return nil
}

func verifyFileCIDAndHash(label, path, expectedCID, expectedSHA string) (string, int64, error) {
	localCID, err := cidV1RawSHA256File(path)
	if err != nil {
		return "", 0, fmt.Errorf("compute %s CID: %w", label, err)
	}
	localSHA, byteCount, err := sha256HexFile(path)
	if err != nil {
		return "", 0, err
	}
	if localCID == expectedCID {
		if expectedSHA != "" && localSHA != expectedSHA {
			return "", 0, fmt.Errorf("%s SHA-256 does not match expected hash", label)
		}
		return localSHA, byteCount, nil
	}
	if expectedSHA == "" {
		return "", 0, fmt.Errorf("%s CID %s does not match expected CID %s", label, localCID, expectedCID)
	}
	if localSHA != expectedSHA {
		return "", 0, fmt.Errorf("%s SHA-256 does not match expected hash", label)
	}
	return localSHA, byteCount, nil
}

func indexedRecordQueryFromCanonicalJSON(data []byte) (IndexedRecordQuery, error) {
	var payload struct {
		SchemaName          string  `json:"schemaName"`
		Day                 string  `json:"day,omitempty"`
		NoradCatID          *uint32 `json:"noradCatId,omitempty"`
		EntityID            string  `json:"entityId,omitempty"`
		ObjectType          string  `json:"objectType,omitempty"`
		OpsStatusCode       string  `json:"opsStatusCode,omitempty"`
		ActivePayloads      bool    `json:"activePayloads,omitempty"`
		CAReadyResidentSet  bool    `json:"caReadyResidentSet,omitempty"`
		From                string  `json:"from,omitempty"`
		To                  string  `json:"to,omitempty"`
		ProviderID          string  `json:"providerId,omitempty"`
		SourceName          string  `json:"sourceName,omitempty"`
		BatchID             string  `json:"batchId,omitempty"`
		Limit               int     `json:"limit,omitempty"`
		Offset              int     `json:"offset,omitempty"`
		AllowLargeResultSet bool    `json:"allowLargeResultSet,omitempty"`
		OrderByCID          bool    `json:"orderByCid,omitempty"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return IndexedRecordQuery{}, err
	}
	filter := IndexedRecordQuery{
		SchemaName:          payload.SchemaName,
		Day:                 payload.Day,
		NoradCatID:          payload.NoradCatID,
		EntityID:            payload.EntityID,
		ObjectType:          payload.ObjectType,
		OpsStatusCode:       payload.OpsStatusCode,
		ActivePayloads:      payload.ActivePayloads,
		CAReadyResidentSet:  payload.CAReadyResidentSet,
		ProviderID:          payload.ProviderID,
		SourceName:          payload.SourceName,
		BatchID:             payload.BatchID,
		Limit:               payload.Limit,
		Offset:              payload.Offset,
		AllowLargeResultSet: payload.AllowLargeResultSet,
		OrderByCID:          payload.OrderByCID,
	}
	if payload.From != "" {
		from, err := time.Parse(time.RFC3339Nano, payload.From)
		if err != nil {
			return IndexedRecordQuery{}, fmt.Errorf("parse from: %w", err)
		}
		filter.From = &from
	}
	if payload.To != "" {
		to, err := time.Parse(time.RFC3339Nano, payload.To)
		if err != nil {
			return IndexedRecordQuery{}, fmt.Errorf("parse to: %w", err)
		}
		filter.To = &to
	}
	return filter, nil
}

func readManifestBytes(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read manifest %s: %w", path, err)
	}
	return data, nil
}
