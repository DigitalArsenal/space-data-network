package storage

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	dpm "github.com/DigitalArsenal/spacedatastandards.org/lib/go/DPM"
)

const datasetCanonicalOrder = "FlatSQL export order v1"

// DatasetRecordWindow mirrors SDS DPMRecordWindow (spacedatastandards.org
// v1.372.0): 0-based absolute row offset, requested page limit (0 = unbounded),
// and full pre-pagination count of the complete ordered selection.
type DatasetRecordWindow struct {
	RecordOffset     uint64
	RequestedLimit   uint64
	TotalRecordCount uint64
}

// ExpectedRecordCount returns the exact record count this window covers under
// SDS DPMRecordWindow rules, or an error when RecordOffset exceeds
// TotalRecordCount.
func (w DatasetRecordWindow) ExpectedRecordCount() (uint64, error) {
	if w.RecordOffset > w.TotalRecordCount {
		return 0, fmt.Errorf("DPM record window offset %d exceeds total record count %d", w.RecordOffset, w.TotalRecordCount)
	}
	remaining := w.TotalRecordCount - w.RecordOffset
	if w.RequestedLimit == 0 || remaining < w.RequestedLimit {
		return remaining, nil
	}
	return w.RequestedLimit, nil
}

// Clone returns a shallow copy of the record window, or nil when w is nil.
func (w *DatasetRecordWindow) Clone() *DatasetRecordWindow {
	if w == nil {
		return nil
	}
	cp := *w
	return &cp
}

// DPMQuerySelection holds the complete typed FlatSQL selection carried by SDS
// DPMQueryBinding (spacedatastandards.org v1.372.0). Every field maps 1:1 to a
// canonical FlatBuffers slot and participates in deterministic non-JSON
// CANONICAL_QUERY derivation and Ed25519 signature verification.
type DPMQuerySelection struct {
	SchemaNames                []string
	ProviderIDs                []string
	SourceNames                []string
	BatchIDs                   []string
	WindowStart                string
	WindowEnd                  string
	RecordWindow               *DatasetRecordWindow
	PublicationCutoff          uint64
	PublicationSourceCutoff    uint64
	PublicationSourceSequences []uint64
	EpochDay                   string
	HasNoradCatID              bool
	NoradCatID                 uint32
	EntityID                   string
	ObjectType                 string
	OpsStatusCode              string
	ActivePayloads             bool
	CAReadyResidentSet         bool
	AllowLargeResultSet        bool
	OrderByCID                 bool
}

// Clone returns a deep copy of sel.
func (sel DPMQuerySelection) Clone() DPMQuerySelection {
	out := sel
	out.SchemaNames = append([]string(nil), sel.SchemaNames...)
	out.ProviderIDs = append([]string(nil), sel.ProviderIDs...)
	out.SourceNames = append([]string(nil), sel.SourceNames...)
	out.BatchIDs = append([]string(nil), sel.BatchIDs...)
	out.RecordWindow = sel.RecordWindow.Clone()
	out.PublicationSourceSequences = append([]uint64(nil), sel.PublicationSourceSequences...)
	return out
}

// DPMQuerySelectionFromFilter builds the canonical typed DPMQuerySelection for
// an IndexedRecordQuery and optional DatasetRecordWindow.
func DPMQuerySelectionFromFilter(filter IndexedRecordQuery, window *DatasetRecordWindow) DPMQuerySelection {
	sel := DPMQuerySelection{
		SchemaNames:         canonicalStringSet(singleNonEmptySlice(filter.SchemaName)),
		ProviderIDs:         canonicalStringSet(singleNonEmptySlice(filter.ProviderID)),
		SourceNames:         canonicalStringSet(singleNonEmptySlice(filter.SourceName)),
		BatchIDs:            canonicalStringSet(singleNonEmptySlice(filter.BatchID)),
		RecordWindow:        window.Clone(),
		EpochDay:            strings.TrimSpace(filter.Day),
		EntityID:            strings.TrimSpace(filter.EntityID),
		ObjectType:          strings.TrimSpace(filter.ObjectType),
		OpsStatusCode:       strings.TrimSpace(filter.OpsStatusCode),
		ActivePayloads:      filter.ActivePayloads,
		CAReadyResidentSet:  filter.CAReadyResidentSet,
		AllowLargeResultSet: filter.AllowLargeResultSet,
		OrderByCID:          filter.OrderByCID,
	}
	if filter.From != nil {
		sel.WindowStart = filter.From.UTC().Format(time.RFC3339Nano)
	}
	if filter.To != nil {
		sel.WindowEnd = filter.To.UTC().Format(time.RFC3339Nano)
	}
	if filter.NoradCatID != nil {
		sel.HasNoradCatID = true
		sel.NoradCatID = *filter.NoradCatID
	}
	if filter.Selection != nil {
		sel.PublicationCutoff = filter.Selection.Cutoff
		sel.PublicationSourceCutoff = filter.Selection.SourceCutoff
		if filter.Selection.Batch != "" && len(filter.Selection.SourceSequences) > 0 {
			sel.PublicationSourceSequences = append([]uint64(nil), filter.Selection.SourceSequences...)
		}
	}
	return sel
}

// FormatCanonicalDPMQuery encodes a typed DPMQuerySelection into the exact
// 21-key deterministic non-JSON canonical query string specified by SDS
// schema/DPM/main.fbs (v1.372.0): UTF-8 key=value pairs joined by '&' in
// strictly ascending ASCII key order with URL query-escaped values.
func FormatCanonicalDPMQuery(sel DPMQuerySelection) []byte {
	pairs := make([]string, 0, 21)
	addStr := func(k, v string) {
		if v != "" {
			pairs = append(pairs, k+"="+url.QueryEscape(v))
		}
	}
	addBool := func(k string, v bool) {
		if v {
			pairs = append(pairs, k+"=true")
		}
	}
	addUint64 := func(k string, v uint64) {
		pairs = append(pairs, k+"="+strconv.FormatUint(v, 10))
	}
	addSet := func(k string, values []string) {
		norm := canonicalStringSet(values)
		if len(norm) > 0 {
			addStr(k, strings.Join(norm, ","))
		}
	}

	// Strict ASCII lexicographical key order (1..21 from schema/DPM/main.fbs):
	//  1. activePayloads
	addBool("activePayloads", sel.ActivePayloads)
	//  2. allowLargeResultSet
	addBool("allowLargeResultSet", sel.AllowLargeResultSet)
	//  3. batchId
	addSet("batchId", sel.BatchIDs)
	//  4. caReadyResidentSet
	addBool("caReadyResidentSet", sel.CAReadyResidentSet)
	//  5. day
	addStr("day", sel.EpochDay)
	//  6. entityId
	addStr("entityId", sel.EntityID)
	//  7. from
	addStr("from", sel.WindowStart)
	//  8. limit (iff RECORD_WINDOW is present)
	if sel.RecordWindow != nil {
		addUint64("limit", sel.RecordWindow.RequestedLimit)
	}
	//  9. noradCatId (iff HAS_NORAD_CAT_ID is true)
	if sel.HasNoradCatID {
		addUint64("noradCatId", uint64(sel.NoradCatID))
	}
	// 10. objectType
	addStr("objectType", sel.ObjectType)
	// 11. offset (iff RECORD_WINDOW is present)
	if sel.RecordWindow != nil {
		addUint64("offset", sel.RecordWindow.RecordOffset)
	}
	// 12. opsStatusCode
	addStr("opsStatusCode", sel.OpsStatusCode)
	// 13. orderByCid
	addBool("orderByCid", sel.OrderByCID)
	// 14. providerId
	addSet("providerId", sel.ProviderIDs)
	// 15. publicationCutoff (iff > 0)
	if sel.PublicationCutoff > 0 {
		addUint64("publicationCutoff", sel.PublicationCutoff)
	}
	// 16. publicationSourceCutoff (iff > 0)
	if sel.PublicationSourceCutoff > 0 {
		addUint64("publicationSourceCutoff", sel.PublicationSourceCutoff)
	}
	// 17. publicationSourceSequences (exact sequence order, comma-joined)
	if len(sel.PublicationSourceSequences) > 0 {
		seqs := make([]string, len(sel.PublicationSourceSequences))
		for i, s := range sel.PublicationSourceSequences {
			seqs[i] = strconv.FormatUint(s, 10)
		}
		addStr("publicationSourceSequences", strings.Join(seqs, ","))
	}
	// 18. schemaName
	addSet("schemaName", sel.SchemaNames)
	// 19. sourceName
	addSet("sourceName", sel.SourceNames)
	// 20. to
	addStr("to", sel.WindowEnd)
	// 21. totalRecordCount (iff RECORD_WINDOW is present)
	if sel.RecordWindow != nil {
		addUint64("totalRecordCount", sel.RecordWindow.TotalRecordCount)
	}

	return []byte(strings.Join(pairs, "&"))
}

// ExtractDPMQuerySelection reads every typed selection field from a FlatBuffer
// DPMQueryBinding without parsing JSON or trusting CANONICAL_QUERY text.
func ExtractDPMQuerySelection(query *dpm.DPMQueryBinding) (DPMQuerySelection, error) {
	if query == nil {
		return DPMQuerySelection{}, fmt.Errorf("DPM missing query binding")
	}
	schemaNames, err := readStrictCanonicalStringVector("SCHEMA_NAMES", query.SCHEMA_NAMESLength(), query.SCHEMA_NAMES)
	if err != nil {
		return DPMQuerySelection{}, err
	}
	providerIDs, err := readStrictCanonicalStringVector("PROVIDER_IDS", query.PROVIDER_IDSLength(), query.PROVIDER_IDS)
	if err != nil {
		return DPMQuerySelection{}, err
	}
	sourceNames, err := readStrictCanonicalStringVector("SOURCE_NAMES", query.SOURCE_NAMESLength(), query.SOURCE_NAMES)
	if err != nil {
		return DPMQuerySelection{}, err
	}
	batchIDs, err := readStrictCanonicalStringVector("BATCH_IDS", query.BATCH_IDSLength(), query.BATCH_IDS)
	if err != nil {
		return DPMQuerySelection{}, err
	}
	if !query.HAS_NORAD_CAT_ID() && query.NORAD_CAT_ID() != 0 {
		return DPMQuerySelection{}, fmt.Errorf("DPM query binding sets NORAD_CAT_ID without HAS_NORAD_CAT_ID")
	}
	sel := DPMQuerySelection{
		SchemaNames:             schemaNames,
		ProviderIDs:             providerIDs,
		SourceNames:             sourceNames,
		BatchIDs:                batchIDs,
		WindowStart:             string(query.WINDOW_START()),
		WindowEnd:               string(query.WINDOW_END()),
		PublicationCutoff:       query.PUBLICATION_CUTOFF(),
		PublicationSourceCutoff: query.PUBLICATION_SOURCE_CUTOFF(),
		EpochDay:                string(query.EPOCH_DAY()),
		HasNoradCatID:           query.HAS_NORAD_CAT_ID(),
		NoradCatID:              query.NORAD_CAT_ID(),
		EntityID:                string(query.ENTITY_ID()),
		ObjectType:              string(query.OBJECT_TYPE()),
		OpsStatusCode:           string(query.OPS_STATUS_CODE()),
		ActivePayloads:          query.ACTIVE_PAYLOADS(),
		CAReadyResidentSet:      query.CA_READY_RESIDENT_SET(),
		AllowLargeResultSet:     query.ALLOW_LARGE_RESULT_SET(),
		OrderByCID:              query.ORDER_BY_CID(),
	}
	if seqLen := query.PUBLICATION_SOURCE_SEQUENCESLength(); seqLen > 0 {
		sel.PublicationSourceSequences = make([]uint64, seqLen)
		for i := 0; i < seqLen; i++ {
			sel.PublicationSourceSequences[i] = query.PUBLICATION_SOURCE_SEQUENCES(i)
		}
	}
	if rw := query.RECORD_WINDOW(nil); rw != nil {
		sel.RecordWindow = &DatasetRecordWindow{
			RecordOffset:     rw.RECORD_OFFSET(),
			RequestedLimit:   rw.REQUESTED_LIMIT(),
			TotalRecordCount: rw.TOTAL_RECORD_COUNT(),
		}
	}
	return sel, nil
}

// ToIndexedRecordQuery projects a single-scope typed DPMQuerySelection back
// into an IndexedRecordQuery for local FlatSQL replay.
func (sel DPMQuerySelection) ToIndexedRecordQuery() (IndexedRecordQuery, error) {
	if len(sel.SchemaNames) != 1 {
		return IndexedRecordQuery{}, fmt.Errorf("DPM query binding requires exactly 1 schema name, got %d", len(sel.SchemaNames))
	}
	if len(sel.ProviderIDs) > 1 {
		return IndexedRecordQuery{}, fmt.Errorf("DPM query binding carries %d provider IDs; single-provider replay required", len(sel.ProviderIDs))
	}
	if len(sel.SourceNames) > 1 {
		return IndexedRecordQuery{}, fmt.Errorf("DPM query binding carries %d source names; single-source replay required", len(sel.SourceNames))
	}
	if len(sel.BatchIDs) > 1 {
		return IndexedRecordQuery{}, fmt.Errorf("DPM query binding carries %d batch IDs; single-batch replay required", len(sel.BatchIDs))
	}
	filter := IndexedRecordQuery{
		SchemaName:          sel.SchemaNames[0],
		Day:                 sel.EpochDay,
		EntityID:            sel.EntityID,
		ObjectType:          sel.ObjectType,
		OpsStatusCode:       sel.OpsStatusCode,
		ActivePayloads:      sel.ActivePayloads,
		CAReadyResidentSet:  sel.CAReadyResidentSet,
		AllowLargeResultSet: sel.AllowLargeResultSet,
		OrderByCID:          sel.OrderByCID,
	}
	if len(sel.ProviderIDs) == 1 {
		filter.ProviderID = sel.ProviderIDs[0]
	}
	if len(sel.SourceNames) == 1 {
		filter.SourceName = sel.SourceNames[0]
	}
	if len(sel.BatchIDs) == 1 {
		filter.BatchID = sel.BatchIDs[0]
	}
	if sel.HasNoradCatID {
		n := sel.NoradCatID
		filter.NoradCatID = &n
	}
	if sel.WindowStart != "" {
		t, err := time.Parse(time.RFC3339Nano, sel.WindowStart)
		if err != nil {
			return IndexedRecordQuery{}, fmt.Errorf("parse DPM WINDOW_START: %w", err)
		}
		utc := t.UTC()
		filter.From = &utc
	}
	if sel.WindowEnd != "" {
		t, err := time.Parse(time.RFC3339Nano, sel.WindowEnd)
		if err != nil {
			return IndexedRecordQuery{}, fmt.Errorf("parse DPM WINDOW_END: %w", err)
		}
		utc := t.UTC()
		filter.To = &utc
	}
	if sel.RecordWindow != nil {
		if sel.RecordWindow.RecordOffset > uint64(unlimitedInt()) || sel.RecordWindow.RequestedLimit > uint64(unlimitedInt()) {
			return IndexedRecordQuery{}, fmt.Errorf("DPM record window offset/limit exceeds platform int range")
		}
		filter.Offset = int(sel.RecordWindow.RecordOffset)
		filter.Limit = int(sel.RecordWindow.RequestedLimit)
		total := sel.RecordWindow.TotalRecordCount
		filter.TotalRecordCount = &total
	}
	return filter, nil
}

// SameSelectionScope reports whether two DPMQuerySelections describe the exact
// same pre-pagination FlatSQL selection and snapshot binding (all fields except
// RECORD_WINDOW).
func SameSelectionScope(a, b DPMQuerySelection) bool {
	return slices.Equal(a.SchemaNames, b.SchemaNames) &&
		slices.Equal(a.ProviderIDs, b.ProviderIDs) &&
		slices.Equal(a.SourceNames, b.SourceNames) &&
		slices.Equal(a.BatchIDs, b.BatchIDs) &&
		a.WindowStart == b.WindowStart &&
		a.WindowEnd == b.WindowEnd &&
		a.PublicationCutoff == b.PublicationCutoff &&
		a.PublicationSourceCutoff == b.PublicationSourceCutoff &&
		slices.Equal(a.PublicationSourceSequences, b.PublicationSourceSequences) &&
		a.EpochDay == b.EpochDay &&
		a.HasNoradCatID == b.HasNoradCatID &&
		a.NoradCatID == b.NoradCatID &&
		a.EntityID == b.EntityID &&
		a.ObjectType == b.ObjectType &&
		a.OpsStatusCode == b.OpsStatusCode &&
		a.ActivePayloads == b.ActivePayloads &&
		a.CAReadyResidentSet == b.CAReadyResidentSet &&
		a.AllowLargeResultSet == b.AllowLargeResultSet &&
		a.OrderByCID == b.OrderByCID
}

// ValidateDPMQueryBinding checks that a manifest's DPMQueryBinding obeys SDS
// v1.372.0: non-JSON CANONICAL_QUERY matching the reconstructed typed fields,
// exact lowercase 64-hex QUERY_SHA256 & RESULT_SHA256 matching DATA_SHARD, and
// consistent DPMRecordWindow / source record counts.
func ValidateDPMQueryBinding(manifest *dpm.DPM) (DPMQuerySelection, uint64, error) {
	if manifest == nil {
		return DPMQuerySelection{}, 0, fmt.Errorf("DPM manifest is required")
	}
	query := manifest.QUERY(nil)
	if query == nil {
		return DPMQuerySelection{}, 0, fmt.Errorf("DPM missing query binding")
	}
	rawCanonical := query.CANONICAL_QUERY()
	trimmedCanonical := bytes.TrimSpace(rawCanonical)
	if len(trimmedCanonical) == 0 {
		return DPMQuerySelection{}, 0, fmt.Errorf("DPM CANONICAL_QUERY is required")
	}
	if trimmedCanonical[0] == '{' || trimmedCanonical[0] == '[' {
		return DPMQuerySelection{}, 0, fmt.Errorf("DPM CANONICAL_QUERY must be canonical non-JSON query text, not JSON")
	}
	sel, err := ExtractDPMQuerySelection(query)
	if err != nil {
		return DPMQuerySelection{}, 0, err
	}
	expectedCanonical := FormatCanonicalDPMQuery(sel)
	if !bytes.Equal(rawCanonical, expectedCanonical) {
		return DPMQuerySelection{}, 0, fmt.Errorf("DPM CANONICAL_QUERY %q does not match typed selection %q", string(rawCanonical), string(expectedCanonical))
	}
	querySHA := string(query.QUERY_SHA256())
	if !isLowerHexSHA256(querySHA) || querySHA != sha256Hex(expectedCanonical) {
		return DPMQuerySelection{}, 0, fmt.Errorf("DPM QUERY_SHA256 %q does not match canonical query digest", querySHA)
	}
	resultSHA := string(query.RESULT_SHA256())
	if !isLowerHexSHA256(resultSHA) {
		return DPMQuerySelection{}, 0, fmt.Errorf("DPM RESULT_SHA256 %q must be lowercase 64-hex SHA-256", resultSHA)
	}

	assets, err := manifestAssetMapStrict(manifest, sel.RecordWindow != nil)
	if err != nil {
		return DPMQuerySelection{}, 0, err
	}
	shard, ok := assets["DATA_SHARD"]
	if !ok {
		return DPMQuerySelection{}, 0, fmt.Errorf("DPM missing DATA_SHARD asset")
	}
	index, ok := assets["QUERY_INDEX"]
	if !ok {
		return DPMQuerySelection{}, 0, fmt.Errorf("DPM missing QUERY_INDEX asset")
	}
	if shard.SHA256 != resultSHA || shard.DataRoot != resultSHA {
		return DPMQuerySelection{}, 0, fmt.Errorf("DPM DATA_SHARD digest/root disagrees with QUERY.RESULT_SHA256")
	}
	if len(sel.SchemaNames) == 1 && shard.Schema != "" && sel.SchemaNames[0] != shard.Schema {
		return DPMQuerySelection{}, 0, fmt.Errorf("DPM query schema %q disagrees with DATA_SHARD schema %q", sel.SchemaNames[0], shard.Schema)
	}

	var sourceRecords uint64
	for i := 0; i < manifest.SOURCESLength(); i++ {
		var src dpm.DPMSourceBatch
		if !manifest.SOURCES(&src, i) {
			continue
		}
		count := src.RECORD_COUNT()
		if count > ^uint64(0)-sourceRecords {
			return DPMQuerySelection{}, 0, fmt.Errorf("%w: DPM source batch record count overflows uint64", ErrDatasetPublicationMisstated)
		}
		sourceRecords += count
	}

	if sel.RecordWindow != nil {
		if shard.Bytes == 0 || index.Bytes == 0 || !isLowerHexSHA256(shard.SHA256) || !isLowerHexSHA256(index.SHA256) {
			return DPMQuerySelection{}, 0, fmt.Errorf("%w: DPM record window requires positive asset lengths and lowercase SHA-256 digests", ErrDatasetPublicationMisstated)
		}
		expectedCount, err := sel.RecordWindow.ExpectedRecordCount()
		if err != nil {
			return DPMQuerySelection{}, 0, fmt.Errorf("%w: %v", ErrDatasetPublicationMisstated, err)
		}
		if sourceRecords != expectedCount {
			return DPMQuerySelection{}, 0, fmt.Errorf("%w: DPM source batch count %d differs from signed record window expectation %d (offset=%d limit=%d total=%d)",
				ErrDatasetPublicationMisstated, sourceRecords, expectedCount, sel.RecordWindow.RecordOffset, sel.RecordWindow.RequestedLimit, sel.RecordWindow.TotalRecordCount)
		}
		if len(sel.SourceNames) == 1 {
			for i := 0; i < manifest.SOURCESLength(); i++ {
				var src dpm.DPMSourceBatch
				if manifest.SOURCES(&src, i) && string(src.SOURCE_NAME()) != sel.SourceNames[0] {
					return DPMQuerySelection{}, 0, fmt.Errorf("DPM source batch %q differs from signed query source %q", string(src.SOURCE_NAME()), sel.SourceNames[0])
				}
			}
		}
	}
	return sel, sourceRecords, nil
}

// VerifyDatasetWindowPlan verifies a complete, ordered multi-window series of
// verified DPM manifests against SDS DPMRecordWindow contiguity, total-count,
// and snapshot-binding rules. Windows MUST arrive in strictly ascending offset
// order starting at 0; reordered, overlapping, omitted, duplicated,
// out-of-range, or substituted pages are rejected.
func VerifyDatasetWindowPlan(windows []DatasetPublicationManifestTrustEvidence) error {
	if len(windows) == 0 {
		return fmt.Errorf("window plan requires at least one verified manifest")
	}
	first := windows[0]
	if first.RecordWindow == nil {
		return fmt.Errorf("window 0 (%s) missing signed DPMRecordWindow", first.ManifestCID)
	}
	total := first.RecordWindow.TotalRecordCount
	seenManifests := make(map[string]bool, len(windows))
	seenShards := make(map[string]bool, len(windows))
	var expectedOffset uint64
	for i, w := range windows {
		if w.RecordWindow == nil {
			return fmt.Errorf("window %d (%s) missing signed DPMRecordWindow", i, w.ManifestCID)
		}
		rw := *w.RecordWindow
		if w.ManifestCID != "" {
			if seenManifests[w.ManifestCID] {
				return fmt.Errorf("window %d duplicates manifest CID %s", i, w.ManifestCID)
			}
			seenManifests[w.ManifestCID] = true
		}
		if w.ShardCID != "" {
			if seenShards[w.ShardCID] {
				return fmt.Errorf("window %d duplicates shard CID %s", i, w.ShardCID)
			}
			seenShards[w.ShardCID] = true
		}
		if i > 0 {
			if w.ProviderPeer != first.ProviderPeer {
				return fmt.Errorf("window %d provider %q disagrees with window 0 provider %q", i, w.ProviderPeer, first.ProviderPeer)
			}
			if w.CanonicalOrder != first.CanonicalOrder {
				return fmt.Errorf("window %d canonical order %q disagrees with window 0 %q", i, w.CanonicalOrder, first.CanonicalOrder)
			}
			if rw.TotalRecordCount != total {
				return fmt.Errorf("window %d total record count %d disagrees with window 0 total %d", i, rw.TotalRecordCount, total)
			}
			if !SameSelectionScope(w.QuerySelection, first.QuerySelection) {
				return fmt.Errorf("window %d selection scope or snapshot cutoff disagrees with window 0", i)
			}
		}
		if rw.RecordOffset != expectedOffset {
			return fmt.Errorf("window %d starts at offset %d, want contiguous offset %d", i, rw.RecordOffset, expectedOffset)
		}
		expectedCount, err := rw.ExpectedRecordCount()
		if err != nil {
			return fmt.Errorf("window %d: %w", i, err)
		}
		if w.RecordCount != expectedCount {
			return fmt.Errorf("window %d carries %d records, signed window requires %d", i, w.RecordCount, expectedCount)
		}
		if total > 0 && w.RecordCount == 0 {
			return fmt.Errorf("window %d carries 0 records for non-empty total %d", i, total)
		}
		isFinal := i == len(windows)-1
		if rw.RequestedLimit > 0 {
			if w.RecordCount > rw.RequestedLimit {
				return fmt.Errorf("window %d record count %d exceeds requested limit %d", i, w.RecordCount, rw.RequestedLimit)
			}
			if !isFinal && w.RecordCount != rw.RequestedLimit {
				return fmt.Errorf("non-final window %d record count %d is short of requested limit %d", i, w.RecordCount, rw.RequestedLimit)
			}
		}
		if w.RecordCount > total-expectedOffset {
			return fmt.Errorf("window %d overflows total record count %d", i, total)
		}
		expectedOffset += w.RecordCount
	}
	if expectedOffset != total {
		return fmt.Errorf("window plan covers %d of %d total records", expectedOffset, total)
	}
	return nil
}

func isLowerHexSHA256(value string) bool {
	if len(value) != 2*sha256.Size || value != strings.ToLower(value) {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func singleNonEmptySlice(v string) []string {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil
	}
	return []string{v}
}

func canonicalStringSet(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	out := make([]string, 0, len(values))
	for _, raw := range values {
		v := strings.TrimSpace(raw)
		if v != "" {
			out = append(out, v)
		}
	}
	if len(out) == 0 {
		return nil
	}
	sort.Strings(out)
	dedup := out[:0]
	for _, v := range out {
		if len(dedup) == 0 || dedup[len(dedup)-1] != v {
			dedup = append(dedup, v)
		}
	}
	return dedup
}

func readStrictCanonicalStringVector(field string, length int, read func(int) []byte) ([]string, error) {
	if length == 0 {
		return nil, nil
	}
	values := make([]string, 0, length)
	for i := 0; i < length; i++ {
		raw := string(read(i))
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || trimmed != raw {
			return nil, fmt.Errorf("DPM query binding %s[%d] must be non-empty trimmed string", field, i)
		}
		if len(values) > 0 && trimmed <= values[len(values)-1] {
			return nil, fmt.Errorf("DPM query binding %s must contain strictly sorted unique values", field)
		}
		values = append(values, trimmed)
	}
	return values, nil
}

func unlimitedInt() int {
	return int(^uint(0) >> 1)
}
