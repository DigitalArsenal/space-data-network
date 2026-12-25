package storage

// format4_daemon_reads.go — the node's record reads on store format 4
// (design §5.4, §10; contract §3.5, §3.6, §5.4). Each legacy read is one or
// two engine ops on the read lanes; none takes s.mu or waits on a writer.
//
// SEMANTICS THE CONTRACT CHANGES (C-10, C-12, C-38 (5)):
//   - a datasync page, a tag-filtered count or head, and an epoch coverage
//     with a lane filter carry each record once per feed file (format 1
//     repeated it once per matching tag row, A16, C-10); RowID is the row's
//     seq, which for a migrated record IS format 1's sdn_record_index rowid;
//   - a record held by N source feeds is a row set in each feed's file (no
//     cross-feed identity, C-38 (3)) and answers once per feed in type-wide
//     reads and counts, each row with its own feed's provenance (C-38 (5));
//   - a raw page projects the row's matched tag (§3.6): with a tag filter, an
//     instance of its feed that meets it, else its feed's earliest. A window
//     projects the newest tag of the row's feed, and a ref meets the first
//     tag in format 1's identity order, as format 1 does;
//   - GetRecord returns the engine's first copy (C-12).
// PAGE ORDERS (C-39 E2, E3): the engine's SCAN orders 5-7 are format 1's
// two-part pages: a newest-first raw page is the tagged records by delivery
// time desc then CID, then the untagged ones by ts; QueryRecentRecords is
// delivery time desc then seq; a sync-filtered or searched page off the
// cursor is w asc then CID (format 1's window_at order).
// Everything else is format 1's answer: the stored bytes, CIDs, signatures,
// source URLs, content keys and tag times; counts, windows (window_at DESC
// then CID, or CID order), index pages and epoch rankings.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/spacedatanetwork/sdn-server/internal/flatsqlrt"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage/format2"
	"github.com/spacedatanetwork/sdn-server/internal/storage/format4"
)

// ---- records and filters ---------------------------------------------------------------

// f4CIDStored reports a CID text of the one form the engine stores: the
// canonical text (lower-case base32, zero pad bits) of a CIDv1, raw,
// sha2-256 (bafkrei…). Any other text names no record, and a by-CID read
// answers format 1's "not found" for it, as format 1 does for a CID it does
// not hold (benchset R02: a text whose last character differs only in its
// pad bits decodes to a held CID's bytes, but is not that CID).
func f4CIDStored(text string) bool {
	c, err := cid.Decode(text)
	if err != nil || c.Version() != 1 || c.Type() != cid.Raw {
		return false
	}
	p := c.Prefix()
	return p.MhType == mh.SHA2_256 && p.MhLength == 32 && c.String() == text
}

// f4SourceTags is an engine tag as source tags.
func f4SourceTags(t format4.Tag) SourceTags {
	return SourceTags{ProviderID: t.Provider, SourceName: t.Source, SourceURL: t.SourceURL, BatchID: t.Batch,
		ContentKeyID: t.ContentKeyID, ProducerPeerID: t.ProducerPeer, ProducerPublicKey: t.ProducerPubkey}
}

// f4Record is an engine REC row as a Record: the seq as RowID, the source
// timestamp, the stored length, the matched tag and its time. open decrypts
// sealed fields (the stored bytes stay otherwise).
func (b format4Backend) f4Record(schemaName string, r format4.Rec, open bool) (*Record, error) {
	rec := &Record{CID: r.CID, RowID: r.Seq, PeerID: r.Peer, Timestamp: time.Unix(r.TS, 0).UTC(), RecordLength: r.Len}
	if len(r.Sig) > 0 {
		rec.Signature = append([]byte(nil), r.Sig...)
	}
	if r.Data != nil {
		rec.Data = r.Data
		if open {
			data, err := b.s.openStoredRecordBytes(schemaName, r.Data)
			if err != nil {
				return nil, err
			}
			rec.Data = data
		}
	}
	if r.Tag != nil {
		rec.SourceTags = f4SourceTags(r.Tag.Tag)
		if r.Tag.At > 0 {
			rec.MaterializedAt = time.Unix(r.Tag.At, 0).UTC()
		}
	}
	return rec, nil
}

func (b format4Backend) f4Records(schemaName string, recs []format4.Rec, open bool) ([]*Record, error) {
	out := make([]*Record, 0, len(recs))
	for _, r := range recs {
		rec, err := b.f4Record(schemaName, r, open)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, nil
}

func f4Lane(provider, source, batch, producerPeer, producerKey string) format4.LaneFilter {
	return format4.LaneFilter{Provider: strings.TrimSpace(provider), Source: strings.TrimSpace(source), Batch: strings.TrimSpace(batch),
		ProducerPeer: strings.TrimSpace(producerPeer), ProducerPubkey: strings.TrimSpace(producerKey)}
}

func f4LaneEmpty(l format4.LaneFilter) bool { return l == format4.LaneFilter{} }

// f4LaneMeets reports a lane that meets a lane filter's fields (format 1's
// source summary key: provider, source, batch, producer peer and key).
func f4LaneMeets(l format4.Lane, f format4.LaneFilter) bool {
	for _, p := range [][2]string{{f.Provider, l.Provider}, {f.Source, l.Source}, {f.Batch, l.Batch},
		{f.ProducerPeer, l.ProducerPeer}, {f.ProducerPubkey, l.ProducerPubkey}} {
		if p[0] != "" && p[0] != p[1] {
			return false
		}
	}
	return true
}

// f4Pred is one predicate.
func f4Pred(field format4.Field, op format4.Op, values ...format2.Cell) format4.Pred {
	return format4.Pred{Field: field, Op: op, Values: values}
}

// f4SyncPreds compiles a sync_filter (raw_sync_filter.go's grammar) into
// engine predicates over the record's own fields, which are format 1's index
// columns: EPOCH is the epoch, SOURCE_TIMESTAMP the source timestamp,
// EPOCH_DAY its UTC day, NORAD_CAT_ID COL0, OBJECT_ID/ENTITY_ID/FILE_ID COL1,
// OBJECT_TYPE COL2 and OPS_STATUS_CODE COL3. A field a type does not carry is
// absent, and SQL NULL semantics fail every operator on it, as on format 1's
// NULL column.
func f4SyncPreds(text string) ([]format4.Pred, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, nil
	}
	clauses, err := splitSyncFilterClauses(text)
	if err != nil {
		return nil, err
	}
	out := make([]format4.Pred, 0, len(clauses))
	for _, clause := range clauses {
		p, err := f4SyncPred(clause)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

func f4SyncField(raw string) (format4.Field, rawSyncFilterFieldSpec, error) {
	spec, err := rawSyncFilterField(raw)
	if err != nil {
		return 0, spec, err
	}
	switch spec.column {
	case "idx.epoch_unix":
		return format4.FieldEpoch, spec, nil
	case "idx.source_timestamp":
		return format4.FieldTS, spec, nil
	case "idx.epoch_day":
		return format4.FieldEpochDay, spec, nil
	case "idx.norad_cat_id":
		return format4.FieldCol0, spec, nil
	case "idx.entity_id":
		return format4.FieldCol1, spec, nil
	case "idx.object_type":
		return format4.FieldCol2, spec, nil
	case "idx.ops_status_code":
		return format4.FieldCol3, spec, nil
	}
	return 0, spec, fmt.Errorf("unsupported sync_filter field %q", raw)
}

func f4SyncValue(spec rawSyncFilterFieldSpec, raw string) (format2.Cell, error) {
	v, err := rawSyncFilterValue(spec, raw)
	if err != nil {
		return format2.Cell{}, err
	}
	switch x := v.(type) {
	case int64:
		return format2.Int(x), nil
	case string:
		return format2.Text(x), nil
	}
	return format2.Cell{}, fmt.Errorf("sync_filter value %q", raw)
}

func f4SyncPred(clause string) (format4.Pred, error) {
	if m := syncFilterBetweenPattern.FindStringSubmatch(clause); len(m) == 4 {
		field, spec, err := f4SyncField(m[1])
		if err != nil {
			return format4.Pred{}, err
		}
		lo, err := f4SyncValue(spec, m[2])
		if err != nil {
			return format4.Pred{}, err
		}
		hi, err := f4SyncValue(spec, m[3])
		if err != nil {
			return format4.Pred{}, err
		}
		if spec.kind == "text" || spec.kind == "enum" {
			return format4.Pred{}, fmt.Errorf("sync_filter BETWEEN is not supported for %s", m[1])
		}
		return f4Pred(field, format4.OpBetween, lo, hi), nil
	}
	if m := syncFilterLikePattern.FindStringSubmatch(clause); len(m) == 3 {
		field, spec, err := f4SyncField(m[1])
		if err != nil {
			return format4.Pred{}, err
		}
		if spec.kind != "text" && spec.kind != "enum" && spec.kind != "day" {
			return format4.Pred{}, fmt.Errorf("sync_filter LIKE is not supported for %s", m[1])
		}
		value := unquoteSyncFilterValue(m[2])
		if spec.kind == "enum" {
			value = normalizeIndexEnum(value)
		}
		return f4Pred(field, format4.OpLike, format2.Text(value)), nil
	}
	if m := syncFilterComparePattern.FindStringSubmatch(clause); len(m) == 4 {
		field, spec, err := f4SyncField(m[1])
		if err != nil {
			return format4.Pred{}, err
		}
		op := normalizeSyncFilterOperator(m[2])
		if (spec.kind == "text" || spec.kind == "enum") && op != "=" && op != "!=" {
			return format4.Pred{}, fmt.Errorf("sync_filter operator %s is not supported for %s", op, m[1])
		}
		v, err := f4SyncValue(spec, m[3])
		if err != nil {
			return format4.Pred{}, err
		}
		ops := map[string]format4.Op{"=": format4.OpEq, "!=": format4.OpNe, "<": format4.OpLt, "<=": format4.OpLe, ">": format4.OpGt,
			">=": format4.OpGe}
		return f4Pred(field, ops[op], v), nil
	}
	return format4.Pred{}, fmt.Errorf("unsupported sync_filter clause %q", strings.TrimSpace(clause))
}

// f4RawQuery is a raw-record filter as an engine query (the tag filter, the
// copy's peer, the CID, the sync filter and the search; the cursor when
// asked). nothing reports a filter no record meets.
func f4RawQuery(typ string, filter RawRecordQuery, cursor bool) (q format4.Query, nothing bool, err error) {
	q = format4.Query{Type: typ, Peer: strings.TrimSpace(filter.PeerID),
		Lane: f4Lane(filter.ProviderID, filter.SourceName, filter.BatchID, filter.ProducerPeerID, filter.ProducerPublicKey)}
	if cursor {
		q.SeqAfter = max(filter.AfterRowID, 0)
		if filter.MaxRowID > 0 {
			q.SeqThrough = filter.MaxRowID
		}
	}
	if c := strings.TrimSpace(filter.CID); c != "" {
		if !f4CIDStored(c) {
			return q, true, nil
		}
		q.CID = c
	}
	if q.Preds, err = f4SyncPreds(filter.SyncFilter); err != nil {
		return q, false, err
	}
	if search := strings.TrimSpace(filter.Search); search != "" {
		if q.Search, err = fullTextMatchExpression(search); err != nil {
			return q, false, err
		}
		if filter.MaxRowID > 0 {
			q.SeqThrough = filter.MaxRowID
		}
	}
	return q, false, nil
}

// f4Indexed reports a raw filter format 1 ran over its record index (a sync
// filter or a search): its pages leave local EPMs out.
func f4Indexed(q format4.Query) bool { return len(q.Preds) > 0 || q.Search != "" }

// f4LocalEPMs reports a read local EPMs merge into (EPM.fbs, no index
// filter, a tag filter local EPMs meet).
func f4LocalEPMs(filter RawRecordQuery, q format4.Query) bool {
	return !f4Indexed(q) && filter.SchemaName == "EPM.fbs" && localEPMFilterMatches(filter)
}

// ---- point reads -----------------------------------------------------------------------

// GetRecord is the engine's first copy (C-12), its bytes opened.
func (b format4Backend) GetRecord(schemaName, cid string) (*Record, error) {
	if err := b.closed(); err != nil {
		return nil, err
	}
	typ, err := f4Type(schemaName)
	if err != nil {
		return nil, err
	}
	if !f4CIDStored(cid) {
		return nil, fmt.Errorf("not found: %s", cid)
	}
	recs, err := b.d.api().Get(b.d.ctx, typ, []string{cid}, false, true)
	if err != nil && !errors.Is(err, format4.ErrNoType) {
		return nil, fmt.Errorf("failed to get record: %w", err)
	}
	if len(recs) == 0 {
		return nil, fmt.Errorf("not found: %s", cid)
	}
	r := recs[0]
	rec := &Record{CID: r.CID, PeerID: r.Peer, Timestamp: time.Unix(r.TS, 0), RecordLength: r.Len}
	if len(r.Sig) > 0 {
		rec.Signature = append([]byte(nil), r.Sig...)
	}
	if rec.Data, err = b.s.openStoredRecordBytes(schemaName, r.Data); err != nil {
		return nil, fmt.Errorf("failed to read record data: %w", err)
	}
	return rec, nil
}

// f4TagRows are a set of CIDs' tag rows (one per tag identity, merged over
// copies), newest first per CID.
func (b format4Backend) f4TagRows(schemaName string, cids []string) (map[string][]format4.TagRow, error) {
	return b.f4TagRowsContext(b.d.ctx, schemaName, cids)
}

// f4TagRowsContext is f4TagRows under ctx, an engine context of the store
// (readContext).
func (b format4Backend) f4TagRowsContext(ctx context.Context, schemaName string, cids []string) (map[string][]format4.TagRow, error) {
	typ, err := f4Type(schemaName)
	if err != nil {
		return nil, err
	}
	var stored []string
	for _, c := range dedupeStrings(cids) {
		if f4CIDStored(c) {
			stored = append(stored, c)
		}
	}
	out := make(map[string][]format4.TagRow, len(stored))
	for start := 0; start < len(stored); start += 1024 {
		rows, err := b.d.api().Tags(ctx, typ, stored[start:min(start+1024, len(stored))])
		if errors.Is(err, format4.ErrNoType) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			out[r.CID] = append(out[r.CID], r)
		}
	}
	for c := range out {
		rows := out[c]
		sort.SliceStable(rows, func(i, j int) bool { return rows[i].At > rows[j].At })
	}
	return out, nil
}

// GetSourceTags is the record's newest tag (format 1: ORDER BY created_at
// DESC LIMIT 1).
func (b format4Backend) GetSourceTags(schemaName, cid string) (SourceTags, error) {
	if _, err := f4Type(schemaName); err != nil {
		return SourceTags{}, err
	}
	rows, err := b.f4TagRows(schemaName, []string{cid})
	if err != nil {
		return SourceTags{}, fmt.Errorf("failed to get source tags: %w", err)
	}
	if len(rows[cid]) == 0 {
		return SourceTags{}, fmt.Errorf("source tags not found: %s/%s", schemaName, cid)
	}
	return f4SourceTags(rows[cid][0].Tag), nil
}

// sourceTagsForCIDs is each record's newest tag.
func (b format4Backend) sourceTagsForCIDs(schemaName string, cids []string) (map[string]SourceTags, error) {
	rows, err := b.f4TagRows(schemaName, cids)
	if err != nil {
		return nil, fmt.Errorf("query source tags: %w", err)
	}
	out := make(map[string]SourceTags, len(rows))
	for c, rs := range rows {
		if len(rs) > 0 {
			out[c] = f4SourceTags(rs[0].Tag)
		}
	}
	return out, nil
}

// exportSourceTags is each exported record's newest tag, as format 1's
// export takes it (sourceTagsForCIDs), whatever lane the export selects:
// the newest of the record's own feed (the window row's provider and
// source), since a record held by N feeds is exported once per feed with
// that feed's provenance (C-38 (5)).
func (b format4Backend) exportSourceTags(filter IndexedRecordQuery, records []*Record) ([]SourceTags, error) {
	cids := make([]string, len(records))
	for i, r := range records {
		cids[i] = r.CID
	}
	rows, err := b.f4TagRows(filter.SchemaName, cids)
	if err != nil {
		return nil, fmt.Errorf("query source tags: %w", err)
	}
	out := make([]SourceTags, len(records))
	batch := strings.TrimSpace(filter.BatchID)
	for i, r := range records {
		for _, t := range rows[r.CID] { // newest first
			if t.Provider == r.SourceTags.ProviderID && t.Source == r.SourceTags.SourceName && (batch == "" || t.Batch == batch) {
				out[i] = f4SourceTags(t.Tag)
				break
			}
		}
	}
	return out, nil
}

// QueryRawRecordRefsByRefs resolves scan-bound refs in order: each ref's
// copy (its peer) and a tag row meeting the ref's tag fields. The records
// carry their STORED bytes.
func (b format4Backend) QueryRawRecordRefsByRefs(schemaName string, refs []RawRecordRef) ([]*Record, error) {
	if err := b.closed(); err != nil {
		return nil, err
	}
	schemaName = strings.TrimSpace(schemaName)
	if schemaName == "" {
		return nil, errors.New("schema name is required")
	}
	typ, err := f4Type(schemaName)
	if err != nil {
		return nil, err
	}
	if len(refs) == 0 {
		return nil, nil
	}
	normalized := make([]RawRecordRef, 0, len(refs))
	checked := map[string]bool{}
	var cids []string
	for _, ref := range refs {
		ref = normalizeRawRecordRef(ref)
		if ref.CID == "" {
			return nil, errors.New("record cid is required")
		}
		normalized = append(normalized, ref)
		if !checked[ref.CID] {
			checked[ref.CID] = true
			if f4CIDStored(ref.CID) {
				cids = append(cids, ref.CID)
			}
		}
	}
	// The copies (GET) and their tags (TAGS) are two reads: run them at once.
	var (
		tags    map[string][]format4.TagRow
		tagsErr error
		tagsRan = make(chan struct{})
	)
	go func() {
		defer close(tagsRan)
		tags, tagsErr = b.f4TagRows(schemaName, cids)
	}()
	copies := map[string][]format4.Rec{}
	var getErr error
	for start := 0; start < len(cids) && getErr == nil; start += 1024 {
		got, err := b.d.api().Get(b.d.ctx, typ, cids[start:min(start+1024, len(cids))], true, true)
		if err != nil && !errors.Is(err, format4.ErrNoType) {
			getErr = err
		}
		for _, r := range got {
			copies[r.CID] = append(copies[r.CID], r)
		}
	}
	<-tagsRan
	if err := errors.Join(getErr, tagsErr); err != nil {
		return nil, fmt.Errorf("raw record ref query failed: %w", err)
	}
	// Format 1 meets a ref with the first of the record's tag rows that
	// satisfies it, in its unique tag index's order: (provider, source, batch,
	// content key, producer peer, producer key).
	byIdentity := make(map[string][]format4.TagRow, len(tags))
	for c, rs := range tags {
		rs = slices.Clone(rs)
		sort.SliceStable(rs, func(i, j int) bool { return f4IdentityLess(rs[i].Tag, rs[j].Tag) })
		byIdentity[c] = rs
	}
	// A ref repeated in the request matches the same record: it is matched
	// once, and each repeat gets its own copy.
	ordered := make([]*Record, 0, len(normalized))
	built := make(map[RawRecordRef]*Record, len(cids))
	for _, ref := range normalized {
		if m, ok := built[ref]; ok {
			cp := *m
			ordered = append(ordered, &cp)
			continue
		}
		var matched *Record
		for _, c := range copies[ref.CID] {
			if ref.PeerID != "" && c.Peer != ref.PeerID {
				continue
			}
			rec, err := b.f4Record(schemaName, c, false)
			if err != nil {
				return nil, err
			}
			ts := byIdentity[ref.CID]
			if len(ts) == 0 {
				if rawRecordMatchesRef(rec, ref) {
					matched = rec
				}
				break
			}
			for _, t := range ts {
				// The tag's feed file holds the record under its own seq (C-38
				// (3)): the ref's cursor is that feed's.
				rec.SourceTags, rec.MaterializedAt, rec.RowID = f4SourceTags(t.Tag), time.Unix(t.At, 0).UTC(), t.Seq
				if rawRecordMatchesRef(rec, ref) {
					matched = rec
					break
				}
			}
			if matched != nil {
				break
			}
		}
		if matched == nil && schemaName == "EPM.fbs" {
			b.s.mu.RLock()
			local, err := b.s.queryLocalEPMRecordsLocked(RawRecordQuery{SchemaName: schemaName, CID: ref.CID, ProviderID: ref.ProviderID,
				SourceName: ref.SourceName, BatchID: ref.BatchID, ProducerPeerID: ref.ProducerPeerID,
				ProducerPublicKey: ref.ProducerPublicKey, PeerID: ref.PeerID, Limit: 1}, 1)
			b.s.mu.RUnlock()
			if err == nil && len(local) == 1 {
				matched = local[0]
			}
		}
		if matched == nil {
			return nil, fmt.Errorf("raw record ref not found: %s", ref.CID)
		}
		built[ref] = matched
		ordered = append(ordered, matched)
	}
	return ordered, nil
}

// f4IdentityLess orders tags by their identity (format 1's unique tag index).
func f4IdentityLess(a, c format4.Tag) bool {
	for _, p := range [][2]string{{a.Provider, c.Provider}, {a.Source, c.Source}, {a.Batch, c.Batch}, {a.ContentKeyID, c.ContentKeyID},
		{a.ProducerPeer, c.ProducerPeer}, {a.ProducerPubkey, c.ProducerPubkey}} {
		if p[0] != p[1] {
			return p[0] < p[1]
		}
	}
	return false
}

// ---- raw records (datasync v1, /api/v1/data) -------------------------------------------

func (b format4Backend) queryRawRecords(filter RawRecordQuery, hydrate bool) ([]*Record, error) {
	return b.queryRawRecordsContext(nil, filter, hydrate)
}

// readContext is the engine context of one read for a caller's ctx (nil:
// the store's alone): it ends with the store and with ctx, and an engine
// read whose context ends is canceled in the engine.
func (b format4Backend) readContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		return b.d.ctx, func() {}
	}
	read, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(b.d.ctx, cancel)
	return read, func() { stop(); cancel() }
}

// recordSequenceHead is a rowid cursor's boundary, RawRecordHead's MaxRowID
// under UseRowIDCursor without its count: the filter's MaxRowID when it
// names one, else the type's newest sequence from the maintained type
// summary (never before AfterRowID). It reads no record; a HEAD of a lane of
// several batches reads every record of the lane (format 1 answered
// MAX(rowid) with one b-tree seek). The engine's read ends when ctx ends
// (nil: the store's lifetime alone).
func (b format4Backend) recordSequenceHead(ctx context.Context, filter RawRecordQuery) (int64, error) {
	if err := b.closed(); err != nil {
		return 0, err
	}
	if err := b.CheckFullTextSearch(filter.SchemaName, filter.Search); err != nil {
		return 0, err
	}
	schemaName := strings.TrimSpace(filter.SchemaName)
	if schemaName == "" {
		return 0, errors.New("schema name is required")
	}
	typ, err := f4Type(schemaName)
	if err != nil {
		return 0, err
	}
	if filter.MaxRowID > 0 {
		return filter.MaxRowID, nil
	}
	h, err := b.f4TypeHeadContext(ctx, typ)
	if err != nil {
		return 0, fmt.Errorf("raw record head failed: %w", err)
	}
	return max(h.MaxSeq, filter.AfterRowID, 0), nil
}

func (b format4Backend) queryRawRecordsContext(ctx context.Context, filter RawRecordQuery, hydrate bool) ([]*Record, error) {
	read, done := b.readContext(ctx)
	defer done()
	if err := b.closed(); err != nil {
		return nil, err
	}
	if err := b.CheckFullTextSearch(filter.SchemaName, filter.Search); err != nil {
		return nil, err
	}
	filter.SchemaName = strings.TrimSpace(filter.SchemaName)
	if filter.SchemaName == "" {
		return nil, errors.New("schema name is required")
	}
	typ, err := f4Type(filter.SchemaName)
	if err != nil {
		return nil, err
	}
	if filter.Limit <= 0 {
		filter.Limit = 100
	}
	if filter.Limit > rawRecordMaxQueryLimit {
		filter.Limit = rawRecordMaxQueryLimit
	}
	if filter.Offset < 0 {
		filter.Offset = 0
	}
	q, nothing, err := f4RawQuery(typ, filter, filter.UseRowIDCursor)
	if err != nil {
		return nil, err
	}
	var records []*Record
	if !nothing {
		var recs []format4.Rec
		q.Hydrate = !filter.metadataOnly
		switch {
		case filter.UseRowIDCursor:
			// The datasync cursor: seq order, each record once (A16).
			q.Order, q.Limit = format4.OrderSeqAsc, int64(filter.Limit)
			recs, err = b.d.api().Scan(read, q)
		case f4Indexed(q):
			// Off the cursor, with a sync filter or a search: format 1's
			// w order (COALESCE(epoch, ts) asc, CID asc), its tagged
			// records then its untagged ones, paged by the engine (C-39 E3).
			q.Order, q.Limit, q.Offset = format4.OrderWAsc, int64(filter.Limit), int64(filter.Offset)
			recs, err = b.d.api().Scan(read, q)
		default:
			// Newest first as format 1: the tagged records by delivery time
			// desc, CID asc, then the untagged ones by ts (C-39 E2).
			q.Order, q.Limit, q.Offset = format4.OrderNewest, int64(filter.Limit), int64(filter.Offset)
			recs, err = b.d.api().Scan(read, q)
		}
		if errors.Is(err, format4.ErrNoType) {
			recs, err = nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("raw record query failed: %w", err)
		}
		if records, err = b.f4Records(filter.SchemaName, recs, hydrate); err != nil {
			return nil, fmt.Errorf("failed reading raw record data: %w", err)
		}
	}
	if f4LocalEPMs(filter, q) && len(records) < filter.Limit {
		b.s.mu.RLock()
		local, err := b.s.queryLocalEPMRecordsLocked(filter, filter.Limit-len(records))
		b.s.mu.RUnlock()
		if err != nil {
			return nil, err
		}
		records = append(records, local...)
	}
	return records, nil
}

// f4Plain reports a query of a whole type: no tag, copy, CID, sync filter,
// search or seq bound.
func f4Plain(q format4.Query) bool {
	return f4LaneEmpty(q.Lane) && q.CID == "" && q.Peer == "" && q.Producer == "" && len(q.Preds) == 0 &&
		q.Search == "" && q.SeqAfter == 0 && q.SeqThrough == 0
}

// f4SourceSummaryHead reports unbounded source-summary metadata: a tag filter
// and nothing else. Cursor snapshots use their bounded HEAD metadata instead.
func f4SourceSummaryHead(q format4.Query) bool {
	return !f4LaneEmpty(q.Lane) && q.CID == "" && q.Peer == "" && len(q.Preds) == 0 && q.Search == ""
}

// f4TypeHead is a whole type's head: the type counters of SUMMARY 1, the
// ones HEAD answers a plain query from.
func (b format4Backend) f4TypeHead(typ string) (format4.Head, error) {
	return b.f4TypeHeadContext(nil, typ)
}

// f4TypeHeadContext is f4TypeHead under a caller's ctx (readContext).
func (b format4Backend) f4TypeHeadContext(ctx context.Context, typ string) (format4.Head, error) {
	types, err := b.f4TypeSummariesContext(ctx)
	if err != nil {
		return format4.Head{}, err
	}
	t := types[typ]
	return format4.Head{N: t.Records, Bytes: t.Bytes, MaxSeq: t.MaxSeq, MaxTS: t.MaxTS, Through: t.Through}, nil
}

// f4Head is a raw filter's HEAD (n, bytes, newest seq, ts and tag time).
// The engine's reads end when ctx ends (nil: the store's lifetime alone).
func (b format4Backend) f4Head(ctx context.Context, filter RawRecordQuery) (format4.Head, format4.Query, bool, error) {
	filter.SchemaName = strings.TrimSpace(filter.SchemaName)
	if filter.SchemaName == "" {
		return format4.Head{}, format4.Query{}, false, errors.New("schema name is required")
	}
	typ, err := f4Type(filter.SchemaName)
	if err != nil {
		return format4.Head{}, format4.Query{}, false, err
	}
	q, nothing, err := f4RawQuery(typ, filter, filter.UseRowIDCursor)
	if err != nil || (nothing && !filter.UseRowIDCursor) {
		return format4.Head{}, q, nothing, err
	}
	if !nothing && f4Plain(q) {
		h, err := b.f4TypeHeadContext(ctx, typ)
		return h, q, false, err
	}
	if filter.UseRowIDCursor {
		if q.SeqThrough <= 0 {
			// Pin the range before counting it. The maintained type summary
			// supplies the boundary without reading any partition records.
			h, err := b.f4TypeHeadContext(ctx, typ)
			if err != nil {
				return format4.Head{}, q, false, err
			}
			q.SeqThrough = max(h.MaxSeq, q.SeqAfter)
		}
		if nothing || q.SeqAfter >= q.SeqThrough {
			return format4.Head{MaxSeq: q.SeqThrough}, q, nothing, nil
		}
	}
	read, done := b.readContext(ctx)
	defer done()
	h, err := b.d.api().Head(read, q)
	if errors.Is(err, format4.ErrNoType) {
		h, err = format4.Head{}, nil
	}
	if filter.UseRowIDCursor {
		// The cursor carries the pinned boundary, including when no record
		// after it matches the filter. HEAD's max is only the last match.
		h.MaxSeq = q.SeqThrough
	}
	return h, q, false, err
}

// CountRawRecords is the filter's records, each once (C-10), plus the local
// EPMs an EPM read merges.
func (b format4Backend) CountRawRecords(filter RawRecordQuery) (int64, error) {
	n, _, err := b.RawRecordSnapshot(filter)
	return n, err
}

func (b format4Backend) RawRecordHead(filter RawRecordQuery) (RawRecordHead, error) {
	_, head, err := b.RawRecordSnapshot(filter)
	return head, err
}

// f4Snapshot is a raw filter's count and head from the engine, before the
// local EPMs.
type f4Snapshot struct {
	n    int64
	head RawRecordHead
	q    format4.Query
}

// f4SnapKey keeps a raw filter's f4Snapshot (f4Keep).
type f4SnapKey RawRecordQuery

// RawRecordSnapshot counts the cursor's remaining range, or the whole filter
// without a cursor. Its boundary comes from maintained counters before HEAD
// reads the range. Without a search it is kept while the counters stand.
func (b format4Backend) RawRecordSnapshot(filter RawRecordQuery) (int64, RawRecordHead, error) {
	return b.rawRecordSnapshot(nil, filter)
}

// rawRecordSnapshot is RawRecordSnapshot whose engine reads end when ctx
// ends (nil: the store's lifetime alone). A read that ends so is not kept.
func (b format4Backend) rawRecordSnapshot(ctx context.Context, filter RawRecordQuery) (int64, RawRecordHead, error) {
	if err := b.closed(); err != nil {
		return 0, RawRecordHead{}, err
	}
	if err := b.CheckFullTextSearch(filter.SchemaName, filter.Search); err != nil {
		return 0, RawRecordHead{}, err
	}
	var snap f4Snapshot
	var err error
	if strings.TrimSpace(filter.Search) == "" {
		snap, err = f4Keep(b.d, f4SnapKey(filter), nil, func() (f4Snapshot, error) { return b.f4Snapshot(ctx, filter) })
	} else {
		snap, err = b.f4Snapshot(ctx, filter)
	}
	if err != nil {
		return 0, RawRecordHead{}, err
	}
	count, head, q := snap.n, snap.head, snap.q
	filter.SchemaName = strings.TrimSpace(filter.SchemaName)
	if f4LocalEPMs(filter, q) {
		b.s.mu.RLock()
		localCount, localBytes, err := b.s.localEPMSummaryLocked()
		b.s.mu.RUnlock()
		if err != nil {
			return 0, RawRecordHead{}, err
		}
		count += localCount
		head.TotalBytes += localBytes
		if localCount > 0 {
			now := time.Now().Unix()
			head.MaxRecordTimestampUnix = max(head.MaxRecordTimestampUnix, now)
			head.MaxCreatedAtUnix = max(head.MaxCreatedAtUnix, now)
		}
	}
	return count, head, nil
}

// f4Snapshot is RawRecordSnapshot's engine part.
func (b format4Backend) f4Snapshot(ctx context.Context, filter RawRecordQuery) (f4Snapshot, error) {
	if snap, ok, err := b.f4LaneSnapshot(ctx, filter); err != nil || ok {
		return snap, err
	}
	h, q, _, err := b.f4Head(ctx, filter)
	if err != nil {
		return f4Snapshot{}, fmt.Errorf("raw record head failed: %w", err)
	}
	head := RawRecordHead{TotalBytes: h.Bytes, MaxRecordTimestampUnix: h.MaxTS, MaxRowID: h.MaxSeq, MaxCreatedAtUnix: h.MaxTS}
	if !f4LaneEmpty(q.Lane) {
		// A tag filter's times are its tag instances' (format 1's created_at).
		head.MaxCreatedAtUnix, head.MaxSourceUpdatedAtUnix = h.MaxAt, h.MaxAt
	}
	if !filter.UseRowIDCursor && f4SourceSummaryHead(q) {
		// Format 1's source summary has no record timestamp, its times are
		// its lanes' update times (MAX(updated_at): a DELETE or a CAT
		// supersede-on-ingest restamps the lanes it leaves, C-39 E5).
		head.MaxRecordTimestampUnix = 0
		lanes, err := b.f4LanesContext(ctx, q.Type)
		if err != nil {
			return f4Snapshot{}, fmt.Errorf("raw record head failed: %w", err)
		}
		var updated int64
		met := false
		for _, l := range lanes {
			if l.Records > 0 && f4LaneMeets(l, q.Lane) {
				met, updated = true, max(updated, l.Updated)
			}
		}
		if met {
			head.MaxCreatedAtUnix, head.MaxSourceUpdatedAtUnix = updated, updated
		}
	}
	return f4Snapshot{n: h.N, head: head, q: q}, nil
}

// f4LaneSnapshot answers a tag filter and nothing else (no cursor, CID,
// peer, sync filter or search) from the lane counters (SUMMARY kind 3) when
// exactly one live tag instance of the type meets it: every record the
// filter selects holds that one instance once, so the instance's records,
// bytes and newest sequence are the filter's count, bytes and newest
// sequence. A HEAD over the lane reads every record of it (42 s at 1.13
// million records during an import). With several instances meeting the
// filter a record can hold more than one, and the HEAD answers.
//
// A cursor's first page (no cursor position, no boundary) is answered too:
// its boundary is the type's newest sequence read before the counters, or
// the instance's newest sequence when a write landed between the two reads,
// so the count is exactly the records at or before the boundary. Its
// snapshot times are the lane's update time, as the source summary's are
// (the HEAD's record timestamp and tag time need every record read).
func (b format4Backend) f4LaneSnapshot(ctx context.Context, filter RawRecordQuery) (f4Snapshot, bool, error) {
	if filter.UseRowIDCursor && (filter.AfterRowID > 0 || filter.MaxRowID > 0) {
		return f4Snapshot{}, false, nil
	}
	schemaName := strings.TrimSpace(filter.SchemaName)
	if schemaName == "" {
		return f4Snapshot{}, false, nil
	}
	typ, err := f4Type(schemaName)
	if err != nil {
		return f4Snapshot{}, false, nil
	}
	q, nothing, err := f4RawQuery(typ, filter, false)
	if err != nil || nothing || !f4SourceSummaryHead(q) {
		return f4Snapshot{}, false, nil
	}
	var typeHead format4.Head
	if filter.UseRowIDCursor {
		if typeHead, err = b.f4TypeHeadContext(ctx, typ); err != nil {
			return f4Snapshot{}, false, fmt.Errorf("raw record head failed: %w", err)
		}
	}
	lanes, err := b.f4LanesContext(ctx, typ)
	if err != nil {
		return f4Snapshot{}, false, fmt.Errorf("raw record head failed: %w", err)
	}
	var met *format4.Lane
	for i := range lanes {
		if lanes[i].Records > 0 && f4LaneMeets(lanes[i], q.Lane) {
			if met != nil {
				return f4Snapshot{}, false, nil
			}
			met = &lanes[i]
		}
	}
	if met == nil {
		return f4Snapshot{}, false, nil
	}
	// As f4Snapshot: a source summary's times are its lanes' update times
	// and it has no record timestamp.
	head := RawRecordHead{TotalBytes: met.Bytes, MaxRowID: met.MaxSeq, MaxCreatedAtUnix: met.Updated, MaxSourceUpdatedAtUnix: met.Updated}
	if filter.UseRowIDCursor {
		// The cursor carries the pinned boundary, as f4Head's does.
		head.MaxRowID = max(typeHead.MaxSeq, met.MaxSeq)
		q.SeqThrough = head.MaxRowID
	}
	return f4Snapshot{n: met.Records, head: head, q: q}, true, nil
}

// QuerySourceTaggedRecords is the newest tagged records meeting the tag
// filter (any tag when none is given), their bytes opened.
func (b format4Backend) QuerySourceTaggedRecords(query SourceTagQuery) ([]*Record, error) {
	if err := b.closed(); err != nil {
		return nil, err
	}
	typ, err := f4Type(query.SchemaName)
	if err != nil {
		return nil, err
	}
	if query.Limit <= 0 {
		query.Limit = 100
	}
	if query.Limit > 1000 {
		query.Limit = 1000
	}
	q := format4.Query{Type: typ, Lane: f4Lane(query.ProviderID, query.SourceName, query.BatchID, "", ""), Order: format4.OrderSeqDesc,
		Hydrate: true}
	tagged := !f4LaneEmpty(q.Lane)
	var out []*Record
	for offset := int64(0); len(out) < query.Limit; {
		// Untagged records have no tag to meet; skip them when no filter does.
		q.Limit, q.Offset = int64(query.Limit), offset
		recs, err := b.d.api().Scan(b.d.ctx, q)
		if errors.Is(err, format4.ErrNoType) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("failed to query source tagged records: %w", err)
		}
		for _, r := range recs {
			if !tagged && r.Tag == nil {
				continue
			}
			rec, err := b.f4Record(query.SchemaName, r, true)
			if err != nil {
				return nil, err
			}
			// Format 1's row: no tag, no RowID, the local-time timestamp.
			rec.SourceTags, rec.RowID, rec.MaterializedAt, rec.Timestamp = SourceTags{}, 0, time.Time{}, time.Unix(r.TS, 0)
			out = append(out, rec)
			if len(out) == query.Limit {
				break
			}
		}
		if len(recs) < query.Limit {
			break
		}
		offset += int64(len(recs))
	}
	return out, nil
}

// QueryRecentRecords is the newest records first, their bytes opened and
// their tags.
func (b format4Backend) QueryRecentRecords(schemaName string, limit int) ([]*Record, error) {
	if err := b.closed(); err != nil {
		return nil, err
	}
	typ, err := f4Type(schemaName)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 250000 {
		limit = 250000
	}
	// Format 1's order: the tagged records by delivery time desc, seq desc,
	// then the untagged ones by seq desc (C-39 E2).
	recs, err := b.d.api().Scan(b.d.ctx, format4.Query{Type: typ, Order: format4.OrderRecent, Limit: int64(limit), Hydrate: true})
	if errors.Is(err, format4.ErrNoType) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("recent records query failed: %w", err)
	}
	out, err := b.f4Records(schemaName, recs, true)
	if err != nil {
		return nil, err
	}
	for _, r := range out {
		r.RowID = 0
	}
	return out, nil
}

// QueryRecentDatasetPublicationPNMs returns the newest PNM.fbs records whose
// FILE_ID (COL1) identifies a dataset publication ("%.fbs%"), ordered newest
// first across all partitions without tagged-before-untagged bias.
func (b format4Backend) QueryRecentDatasetPublicationPNMs(limit int) ([]*Record, error) {
	if err := b.closed(); err != nil {
		return nil, err
	}
	typ, err := f4Type("PNM.fbs")
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 250000 {
		limit = 250000
	}
	recs, err := b.d.api().Scan(b.d.ctx, format4.Query{
		Type:    typ,
		Order:   format4.OrderSeqDesc,
		Preds:   []format4.Pred{f4Pred(format4.FieldCol1, format4.OpLike, format2.Text("%.fbs%"))},
		Limit:   int64(limit),
		Hydrate: true,
	})
	if errors.Is(err, format4.ErrNoType) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("recent dataset publication PNM query failed: %w", err)
	}
	out, err := b.f4Records("PNM.fbs", recs, true)
	if err != nil {
		return nil, err
	}
	for _, r := range out {
		r.RowID = 0
	}
	return out, nil
}

// f4FullTableCursorKey names the one cursor a format-4 full-table page
// keeps: the seq it continues below (every copy of a type shares one seq).
const f4FullTableCursorKey = "seq"

// FullTablePageWithCursor is newest seqs first, below the cursor, optionally
// one source's records.
func (b format4Backend) FullTablePageWithCursor(query FullTablePageQuery) (FullTablePageResult, error) {
	if err := b.closed(); err != nil {
		return FullTablePageResult{}, err
	}
	typ, err := f4Type(query.SchemaName)
	if err != nil {
		return FullTablePageResult{}, err
	}
	before := query.BeforeRowID
	if v, ok := query.Cursor[f4FullTableCursorKey]; ok && v > 0 {
		before = v
	}
	q := format4.Query{Type: typ, Lane: format4.LaneFilter{Source: strings.TrimSpace(query.SourceName)}, Order: format4.OrderSeqDesc,
		Limit: int64(query.Limit), Offset: int64(query.Offset), Hydrate: !query.metadataOnly}
	var recs []format4.Rec
	switch {
	case before == 1:
		// Nothing lies below the first seq (a SeqThrough of 0 is no bound).
	default:
		if before > 1 {
			q.SeqThrough = before - 1
		}
		recs, err = b.d.api().Scan(b.d.ctx, q)
		if errors.Is(err, format4.ErrNoType) {
			recs, err = nil, nil
		}
		if err != nil {
			return FullTablePageResult{}, fmt.Errorf("full table page failed: %w", err)
		}
	}
	out, err := b.f4Records(query.SchemaName, recs, true)
	if err != nil {
		return FullTablePageResult{}, err
	}
	next := cloneFullTableCursor(query.Cursor)
	if len(out) > 0 {
		next = FullTablePageCursor{f4FullTableCursorKey: out[len(out)-1].RowID}
	}
	for _, r := range out {
		name := r.SourceTags.SourceName
		r.SourceTags, r.MaterializedAt = SourceTags{}, time.Time{}
		switch {
		case strings.TrimSpace(query.SourceName) != "":
			r.SourceTags.SourceName = strings.TrimSpace(query.SourceName)
		case strings.TrimSpace(query.KnownSourceName) != "":
			r.SourceTags.SourceName = strings.TrimSpace(query.KnownSourceName)
		case query.IncludeSource:
			r.SourceTags.SourceName = name
		}
	}
	if out == nil {
		out = []*Record{}
	}
	return FullTablePageResult{Records: out, NextCursor: next}, nil
}

// f4QueryWhere is the engine query of one of the WHERE clauses the store's
// own Query callers pass over format 1's record table (QueryWithPeerID,
// QuerySince); any other SQL WHERE has no equivalent here.
func f4QueryWhere(typ, whereClause string, args []interface{}) (format4.Query, error) {
	q := format4.Query{Type: typ, Order: format4.OrderSeqAsc, Hydrate: true, Bulk: true}
	switch strings.TrimSpace(whereClause) {
	case "":
		return q, nil
	case "peer_id = ?":
		if len(args) == 1 {
			if peer, ok := args[0].(string); ok {
				q.Peer = peer
				return q, nil
			}
		}
	case "timestamp > ?":
		if len(args) == 1 {
			if ts, ok := args[0].(int64); ok {
				q.Preds = []format4.Pred{f4Pred(format4.FieldTS, format4.OpGt, format2.Int(ts))}
				return q, nil
			}
		}
	}
	return q, fmt.Errorf("%w: a SQL WHERE over the legacy record table (%q)", ErrFormat4Unsupported, whereClause)
}

// f4QueryData is the newest records' opened bytes (QueryAll,
// QueryAllBounded), or a Query WHERE's records (f4QueryWhere: format 1
// answers those in no defined order).
func (b format4Backend) f4QueryData(schemaName, whereClause string, args []interface{}, limit, maxTotalBytes int) ([][]byte, error) {
	if err := b.closed(); err != nil {
		return nil, err
	}
	typ, err := f4Type(schemaName)
	if err != nil {
		return nil, err
	}
	q := format4.Query{Type: typ, Order: format4.OrderSeqDesc, Limit: int64(max(limit, 0)), Hydrate: true}
	if strings.TrimSpace(whereClause) != "" {
		if q, err = f4QueryWhere(typ, whereClause, args); err != nil {
			return nil, err
		}
	}
	recs, err := b.d.api().Scan(b.d.ctx, q)
	if errors.Is(err, format4.ErrNoType) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to query: %w", err)
	}
	var out [][]byte
	total := 0
	for _, r := range recs {
		data, err := b.s.openStoredRecordBytes(schemaName, r.Data)
		if err != nil {
			log.Warnf("Failed to open stored record: %v", err)
			continue
		}
		if maxTotalBytes > 0 {
			if len(data) > maxTotalBytes {
				continue
			}
			if total+len(data) > maxTotalBytes {
				break
			}
			total += len(data)
		}
		out = append(out, data)
	}
	return out, nil
}

func (b format4Backend) Query(schemaName, whereClause string, args ...interface{}) ([][]byte, error) {
	return b.f4QueryData(schemaName, whereClause, args, 0, 0)
}

// queryNewest is the newest n records (FlatSQLStore.QueryAll caps n).
func (b format4Backend) queryNewest(schemaName string, n int) ([][]byte, error) {
	return b.f4QueryData(schemaName, "", nil, max(n, 1), 0)
}

func (b format4Backend) QueryAllBounded(schemaName string, limit int, maxTotalBytes int) ([][]byte, error) {
	return b.f4QueryData(schemaName, "", nil, limit, maxTotalBytes)
}

// The routed listings: format 1 listed the rows of its (producer, standard)
// tables, one per stored copy, newest source timestamp first. Format 4
// keeps the copies in the feed files; the engine lists each type's newest
// records (SCAN) and their copies (GET, every copy), a producer's own copies
// by its token (SCAN with the producer filter). Rows are ordered by source
// timestamp, newest first, then standard, newest arrival and producer.

// f4RoutedRow is one copy as a routed row, with its record's seq.
type f4RoutedRow struct {
	RoutedRecord
	seq int64
}

// f4RoutedCopies is every copy of a type's newest limit records (0 = all),
// or, with producer, that producer's copies of them.
func (b format4Backend) f4RoutedCopies(typ, producer string, limit int) ([]f4RoutedRow, error) {
	api, ctx := b.d.api(), b.d.ctx
	recs, err := api.Scan(ctx, format4.Query{Type: typ, Producer: producer, Order: format4.OrderSeqDesc, Limit: int64(max(limit, 0)), Bulk: true})
	if errors.Is(err, format4.ErrNoType) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []f4RoutedRow
	if producer != "" {
		for _, r := range recs {
			out = append(out, f4RoutedRow{RoutedRecord{CID: r.CID, ProducerID: r.Producer, Standard: typ, PeerID: r.Peer, Timestamp: r.TS}, r.Seq})
		}
		return out, nil
	}
	cids := make([]string, len(recs))
	for i, r := range recs {
		cids[i] = r.CID
	}
	for start := 0; start < len(cids); start += 1024 {
		copies, err := api.Get(ctx, typ, cids[start:min(start+1024, len(cids))], true, false)
		if err != nil && !errors.Is(err, format4.ErrNoType) {
			return nil, err
		}
		for _, c := range copies {
			out = append(out, f4RoutedRow{RoutedRecord{CID: c.CID, ProducerID: c.Producer, Standard: typ, PeerID: c.Peer, Timestamp: c.TS}, c.Seq})
		}
	}
	return out, nil
}

// f4Routed orders routed rows and cuts them to limit (0 = all).
func f4Routed(rows []f4RoutedRow, limit int) []RoutedRecord {
	sort.SliceStable(rows, func(i, j int) bool {
		a, c := rows[i], rows[j]
		switch {
		case a.Timestamp != c.Timestamp:
			return a.Timestamp > c.Timestamp
		case a.Standard != c.Standard:
			return a.Standard < c.Standard
		case a.seq != c.seq:
			return a.seq > c.seq
		}
		return a.ProducerID < c.ProducerID
	})
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	if len(rows) == 0 {
		return nil
	}
	out := make([]RoutedRecord, len(rows))
	for i, r := range rows {
		out[i] = r.RoutedRecord
	}
	return out
}

// f4RoutedTypes are the types holding records, by name.
func (b format4Backend) f4RoutedTypes() ([]string, error) {
	types, err := b.f4TypeSummaries()
	if err != nil {
		return nil, err
	}
	var out []string
	for typ, t := range types {
		if t.Records > 0 {
			out = append(out, typ)
		}
	}
	sort.Strings(out)
	return out, nil
}

func (b format4Backend) QueryRoutedByStandard(schemaName string, limit int) ([]RoutedRecord, error) {
	if err := b.closed(); err != nil {
		return nil, err
	}
	typ, err := f4Type(schemaName)
	if err != nil {
		return nil, err
	}
	rows, err := b.f4RoutedCopies(typ, "", limit)
	if err != nil {
		return nil, err
	}
	return f4Routed(rows, limit), nil
}

func (b format4Backend) QueryRoutedByProducer(producerID string, limit int) ([]RoutedRecord, error) {
	if err := b.closed(); err != nil {
		return nil, err
	}
	producer := sanitizeProducerID(producerID)
	if producer == "" {
		return nil, fmt.Errorf("producer id is required")
	}
	types, err := b.f4RoutedTypes()
	if err != nil {
		return nil, err
	}
	var rows []f4RoutedRow
	for _, typ := range types {
		got, err := b.f4RoutedCopies(typ, producer, limit)
		if err != nil {
			return nil, err
		}
		rows = append(rows, got...)
	}
	return f4Routed(rows, limit), nil
}

func (b format4Backend) QueryRoutedAll(limit int) ([]RoutedRecord, error) {
	if err := b.closed(); err != nil {
		return nil, err
	}
	types, err := b.f4RoutedTypes()
	if err != nil {
		return nil, err
	}
	var rows []f4RoutedRow
	for _, typ := range types {
		got, err := b.f4RoutedCopies(typ, "", limit)
		if err != nil {
			return nil, err
		}
		rows = append(rows, got...)
	}
	return f4Routed(rows, limit), nil
}

// ---- indexed windows (/api/v1/data, exports) --------------------------------------------

// f4CATActiveStatus are the operational states format 1's active-payload
// window admits (its 'UNKNOWN' is a NULL column there, and absent here).
var f4CATActiveStatus = []string{"OPERATIONAL", "PARTIALLY_OPERATIONAL", "BACKUP_STANDBY", "SPARE", "EXTENDED_MISSION"}

// f4WindowQuery is an indexed-record window as an engine WINDOW: format 1's
// index filters as predicates (window_at is w), its tag filters as the lane
// filter (any tag instance), its order and paging.
func f4WindowQuery(typ string, filter IndexedRecordQuery) format4.Query {
	q := format4.Query{Type: typ, Lane: f4Lane(filter.ProviderID, filter.SourceName, filter.BatchID, "", ""), Order: format4.OrderWDesc,
		Limit: int64(filter.Limit), Offset: int64(max(filter.Offset, 0))}
	if filter.OrderByCID {
		q.Order = format4.OrderCID
	}
	if filter.Day != "" {
		q.Preds = append(q.Preds, f4Pred(format4.FieldEpochDay, format4.OpEq, format2.Text(filter.Day)))
	}
	if filter.NoradCatID != nil {
		q.Preds = append(q.Preds, f4Pred(format4.FieldCol0, format4.OpEq, format2.Int(int64(*filter.NoradCatID))))
	}
	if filter.EntityID != "" {
		q.Preds = append(q.Preds, f4Pred(format4.FieldCol1, format4.OpEq, format2.Text(filter.EntityID)))
	}
	objectType := normalizeIndexEnum(filter.ObjectType)
	opsStatus := normalizeIndexEnum(filter.OpsStatusCode)
	if filter.ActivePayloads || filter.CAReadyResidentSet {
		objectType = "PAYLOAD"
	}
	if objectType != "" {
		q.Preds = append(q.Preds, f4Pred(format4.FieldCol2, format4.OpEq, format2.Text(objectType)))
	}
	if opsStatus != "" {
		q.Preds = append(q.Preds, f4Pred(format4.FieldCol3, format4.OpEq, format2.Text(opsStatus)))
	}
	if filter.ActivePayloads || filter.CAReadyResidentSet {
		vals := make([]format2.Cell, len(f4CATActiveStatus))
		for i, v := range f4CATActiveStatus {
			vals[i] = format2.Text(v)
		}
		q.Preds = append(q.Preds, f4Pred(format4.FieldCol3, format4.OpIn, vals...))
	}
	if filter.CAReadyResidentSet {
		q.Preds = append(q.Preds, f4Pred(format4.FieldCol0, format4.OpNotNull))
	}
	if filter.From != nil {
		q.Preds = append(q.Preds, f4Pred(format4.FieldW, format4.OpGe, format2.Int(filter.From.Unix())))
	}
	if filter.To != nil {
		q.Preds = append(q.Preds, f4Pred(format4.FieldW, format4.OpLe, format2.Int(filter.To.Unix())))
	}
	return q
}

func (b format4Backend) QueryIndexedRecords(filter IndexedRecordQuery) ([]*Record, error) {
	if err := b.closed(); err != nil {
		return nil, err
	}
	typ, err := f4Type(filter.SchemaName)
	if err != nil {
		return nil, err
	}
	if filter, err = normalizeIndexedRecordWindow(filter); err != nil {
		return nil, err
	}
	q := f4WindowQuery(typ, filter)
	q.Hydrate = true
	recs, err := b.d.api().Window(b.d.ctx, q)
	if errors.Is(err, format4.ErrNoType) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("indexed query failed: %w", err)
	}
	out, err := b.f4Records(filter.SchemaName, recs, true)
	if err != nil {
		return nil, fmt.Errorf("failed reading indexed record data: %w", err)
	}
	// Format 1's window projects (provider, source, batch) of the record's
	// newest tag (its last written tag row), whatever tag filter chose the
	// window. A row here is the record in one feed file (C-38 (5)): its
	// provider and source are that feed's, and its batch the newest of the
	// feed's instances (TAGS lists every feed file's).
	cids := make([]string, len(out))
	for i, r := range out {
		cids[i] = r.CID
	}
	tags, err := b.f4TagRows(filter.SchemaName, cids)
	if err != nil {
		return nil, fmt.Errorf("indexed query tags: %w", err)
	}
	for i, r := range out {
		var t SourceTags
		if feed := recs[i].Tag; feed != nil {
			for _, row := range tags[r.CID] { // newest first
				if row.Provider == feed.Provider && row.Source == feed.Source {
					t = f4SourceTags(row.Tag)
					break
				}
			}
		}
		r.SourceTags = SourceTags{ProviderID: t.ProviderID, SourceName: t.SourceName, BatchID: t.BatchID}
		r.RowID, r.MaterializedAt = 0, time.Time{}
	}
	return out, nil
}

// ErrPublicationPlanStale is an export by CID that found a planned record
// gone: the lane changed after the plan was taken.
var ErrPublicationPlanStale = errors.New("a planned record is no longer held")

// indexedRecordsByCID is QueryIndexedRecords for a window whose records are
// already known (filter.CIDs, a PublicationPlan window of a provider and
// source lane): the same records, bytes and source tags, read by CID.
func (b format4Backend) indexedRecordsByCID(filter IndexedRecordQuery) ([]*Record, error) {
	if err := b.closed(); err != nil {
		return nil, err
	}
	typ, err := f4Type(filter.SchemaName)
	if err != nil {
		return nil, err
	}
	provider, source := strings.TrimSpace(filter.ProviderID), strings.TrimSpace(filter.SourceName)
	if provider == "" || source == "" {
		return nil, errors.New("an export by CID needs a provider and a source")
	}
	recs, err := b.d.api().Get(b.d.ctx, typ, filter.CIDs, false, true)
	if errors.Is(err, format4.ErrNoType) {
		return nil, ErrPublicationPlanStale
	}
	if err != nil {
		return nil, fmt.Errorf("indexed query failed: %w", err)
	}
	byCID := make(map[string]format4.Rec, len(recs))
	for _, r := range recs {
		if _, seen := byCID[r.CID]; !seen {
			byCID[r.CID] = r
		}
	}
	ordered := make([]format4.Rec, 0, len(filter.CIDs))
	for _, c := range filter.CIDs {
		r, ok := byCID[c]
		if !ok {
			return nil, fmt.Errorf("%w: %s", ErrPublicationPlanStale, c)
		}
		ordered = append(ordered, r)
	}
	out, err := b.f4Records(filter.SchemaName, ordered, true)
	if err != nil {
		return nil, fmt.Errorf("failed reading indexed record data: %w", err)
	}
	// As QueryIndexedRecords: the (provider, source, batch) of the record's
	// newest tag in the lane's feed file (of the window's batch when it names
	// one). A planned record with no such tag left the lane after the plan
	// was read; the same bytes may still be stored under another lane, which
	// GET also finds, so the tag decides, and the plan is stale.
	batch := strings.TrimSpace(filter.BatchID)
	tags, err := b.f4TagRows(filter.SchemaName, filter.CIDs)
	if err != nil {
		return nil, fmt.Errorf("indexed query tags: %w", err)
	}
	for _, r := range out {
		var t SourceTags
		found := false
		for _, row := range tags[r.CID] { // newest first
			if row.Provider == provider && row.Source == source && (batch == "" || row.Batch == batch) {
				t, found = f4SourceTags(row.Tag), true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("%w: %s left the lane", ErrPublicationPlanStale, r.CID)
		}
		r.SourceTags = SourceTags{ProviderID: t.ProviderID, SourceName: t.SourceName, BatchID: t.BatchID}
		r.RowID, r.MaterializedAt = 0, time.Time{}
	}
	return out, nil
}

// IndexedRecordWindowLimitForBytes is the shard byte probe: the longest
// prefix of the window whose frames (stored length plus the size prefix)
// fit maxBytes, always at least one record, and whether the budget cut it.
// The engine's HEAD walks the window with a byte cap over stored lengths
// (contract §3.6: no payload read, nothing in Go memory). The cap knows no
// frame overhead, so each step reserves it: one overhead for an upper bound
// on what fits, then every candidate's for a prefix that surely fits.
func (b format4Backend) IndexedRecordWindowLimitForBytes(filter IndexedRecordQuery, maxBytes int64) (int, bool, error) {
	if err := b.closed(); err != nil {
		return 0, false, err
	}
	typ, err := f4Type(filter.SchemaName)
	if err != nil {
		return 0, false, err
	}
	if filter, err = normalizeIndexedRecordWindow(filter); err != nil {
		return 0, false, err
	}
	n, cut, err := b.f4WindowFit(f4WindowQuery(typ, filter), maxBytes)
	if errors.Is(err, format4.ErrNoType) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("shard byte probe failed: %w", err)
	}
	return int(n), cut, nil
}

// f4WindowFit is IndexedRecordWindowLimitForBytes over the engine window q.
func (b format4Backend) f4WindowFit(q format4.Query, maxBytes int64) (int64, bool, error) {
	const frame = DatasetShardFrameOverheadBytes
	api, ctx := b.d.api(), b.d.ctx
	// head is HEAD over the window's records after the first skip, at most
	// limit of them (0 = to the window's end), their stored lengths capped
	// (0 = no cap).
	head := func(skip, limit, byteCap int64) (format4.Head, error) {
		h := q
		h.Offset, h.Limit, h.ByteCap = q.Offset+skip, limit, byteCap
		if q.Limit > 0 {
			if skip >= q.Limit {
				return format4.Head{}, nil
			}
			if limit == 0 || limit > q.Limit-skip {
				h.Limit = q.Limit - skip
			}
		}
		return api.Head(ctx, h)
	}
	var n, used int64 // records taken, their frame bytes
	for q.Limit == 0 || n < q.Limit {
		budget := maxBytes - used
		if budget <= frame {
			next, err := head(n, 1, 0)
			return b.f4FitAtLeastOne(head, n, next.N > 0, err)
		}
		up, err := head(n, 0, budget-frame)
		if err != nil {
			return 0, false, err
		}
		if up.N == 0 {
			// The next record does not fit (up.More), or none is left.
			return b.f4FitAtLeastOne(head, n, up.More, nil)
		}
		if up.Bytes+up.N*frame <= budget {
			// All fit; the next one's length alone passed budget-frame.
			return n + up.N, up.More, nil
		}
		var fit format4.Head
		if c := budget - up.N*frame; c > 0 {
			if fit, err = head(n, up.N, c); err != nil {
				return 0, false, err
			}
		}
		if fit.N == 0 {
			// The next record alone fits: up.N >= 1.
			if fit, err = head(n, 1, budget-frame); err != nil {
				return 0, false, err
			}
		}
		n, used = n+fit.N, used+fit.Bytes+fit.N*frame
	}
	return n, false, nil
}

// f4FitAtLeastOne ends a byte probe that took n records with a next one
// pending (more) or not: a window whose first record alone passes the budget
// is a one-record shard, cut when a second record follows.
func (b format4Backend) f4FitAtLeastOne(head func(skip, limit, byteCap int64) (format4.Head, error), n int64, more bool, err error) (int64, bool, error) {
	if err != nil || n > 0 || !more {
		return n, more, err
	}
	second, err := head(1, 1, 0)
	if err != nil {
		return 0, false, err
	}
	return 1, second.N > 0, nil
}

// DatasetPublicationSetFingerprint is the sorted text CIDs of the records a
// (provider, source[, batch]) tag selects, hashed as format 1 hashes them.
func (b format4Backend) DatasetPublicationSetFingerprint(schemaName, providerID, sourceName, batchID string) (string, int, error) {
	if err := b.closed(); err != nil {
		return "", 0, err
	}
	typ, err := f4Type(schemaName)
	if err != nil {
		return "", 0, err
	}
	recs, err := b.d.api().Window(b.d.ctx, format4.Query{Type: typ, Lane: f4Lane(providerID, sourceName, batchID, "", ""),
		Order: format4.OrderCID, Bulk: true})
	if err != nil && !errors.Is(err, format4.ErrNoType) {
		return "", 0, fmt.Errorf("fingerprint %s publication set: %w", schemaName, err)
	}
	h := newPublicationSetHash(schemaName, providerID, sourceName, batchID)
	for _, r := range recs {
		h.Write([]byte(r.CID))
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil)), len(recs), nil
}

// QueryLogEntries is a publisher's log after sinceSequence: the log index (a
// control table) in sequence order, each entry's PLOG record from the
// engine; an entry whose record is gone is left out, as format 1's join
// leaves it.
func (b format4Backend) QueryLogEntries(publisherPeerID, schemaType string, sinceSequence uint64, limit int) ([][]byte, error) {
	if err := b.closed(); err != nil {
		return nil, err
	}
	rows, err := b.s.db.Query(`
		SELECT plg_cid FROM sdn_log_index
		WHERE publisher_peer_id = ? AND schema_type = ? AND sequence > ?
		ORDER BY sequence ASC
		LIMIT ?`, publisherPeerID, schemaType, sinceSequence, limit)
	if err != nil {
		return nil, fmt.Errorf("failed to query log entries: %w", err)
	}
	var cids []string
	for rows.Next() {
		var cid string
		if err := rows.Scan(&cid); err != nil {
			rows.Close()
			return nil, fmt.Errorf("failed to query log entries: %w", err)
		}
		cids = append(cids, cid)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, fmt.Errorf("failed to query log entries: %w", err)
	}
	var stored []string
	for _, c := range cids {
		if f4CIDStored(c) {
			stored = append(stored, c)
		}
	}
	recs, err := b.d.api().Get(b.d.ctx, "PLOG", dedupeStrings(stored), false, true)
	if err != nil && !errors.Is(err, format4.ErrNoType) {
		return nil, fmt.Errorf("failed to query log entries: %w", err)
	}
	data := make(map[string][]byte, len(recs))
	for _, r := range recs {
		data[r.CID] = r.Data
	}
	var out [][]byte
	for _, c := range cids {
		d, ok := data[c]
		if !ok {
			continue
		}
		opened, err := b.s.openStoredRecordBytes("PLOG.fbs", d)
		if err != nil {
			log.Warnf("Failed to open log entry record: %v", err)
			continue
		}
		out = append(out, opened)
	}
	return out, nil
}

// ---- counts and index pages --------------------------------------------------------------

// Keys of what the reads derive from the engine's counters (f4Keep).
type f4Key uint8

const (
	f4KeyTypes f4Key = iota + 1
	f4KeyLiveBytes
	f4KeyDateRanges
	f4KeyPeerBytes
	f4KeySourceCounts
	f4KeyBatchProgress
	f4KeyProducerProgress
	f4KeyDataSummary
)

// warmCounters derives every total and summary, and each type's head, once
// at open, so the first count, head or summary after an open answers from
// memory, as format 2's do from the heads it loads at open. A failure only
// leaves it to the first read.
func (b format4Backend) warmCounters() {
	if types, err := b.f4TypeSummaries(); err == nil {
		for typ, t := range types {
			if t.Records > 0 {
				_, _, _ = b.RawRecordSnapshot(RawRecordQuery{SchemaName: typ + ".fbs"})
			}
		}
	}
	_, _ = b.LiveRecordBytes()
	_, _ = b.SchemaDateRanges()
	_, _ = b.f4PeerBytes()
	_, _ = b.SourceRecordCounts()
	_, _ = b.SourceBatchProgress()
	_, _ = b.ProducerSourceProgress()
	_, _ = b.DataSummary()
	_, _ = b.DiskUsageBytes()
}

// f4TypeSummaries are the engine's per-type summaries by type name, shared:
// callers only read the map.
func (b format4Backend) f4TypeSummaries() (map[string]format4.TypeSummary, error) {
	return b.f4TypeSummariesContext(nil)
}

// f4TypeSummariesContext is f4TypeSummaries whose engine read ends when ctx
// ends (nil: the store's lifetime alone); a read that ends so is not kept.
func (b format4Backend) f4TypeSummariesContext(ctx context.Context) (map[string]format4.TypeSummary, error) {
	return f4Keep(b.d, f4KeyTypes, nil, func() (map[string]format4.TypeSummary, error) {
		read, done := b.readContext(ctx)
		defer done()
		types, err := b.d.api().Types(read)
		if err != nil {
			return nil, err
		}
		out := make(map[string]format4.TypeSummary, len(types))
		for _, t := range types {
			out[t.Type] = t
		}
		return out, nil
	})
}

// f4TypeRecords is a type's records, summed over its feed files (a record
// held by N feeds counts N times, C-38 (5)).
func (b format4Backend) f4TypeRecords(typ string) (int64, error) {
	types, err := b.f4TypeSummaries()
	if err != nil {
		return 0, err
	}
	return types[typ].Records, nil
}

func (b format4Backend) Count(schemaName string) (int64, error) {
	if err := b.closed(); err != nil {
		return 0, err
	}
	typ, err := f4Type(schemaName)
	if err != nil {
		return 0, err
	}
	n, err := b.f4TypeRecords(typ)
	if err != nil {
		return 0, fmt.Errorf("failed to count: %w", err)
	}
	return n, nil
}

func (b format4Backend) EngineRecordCount(schemaName string) (int64, error) {
	return b.Count(schemaName)
}

// RecordIndexPage is the /api/v1/data/index page: newest epoch first (no
// epoch last), then CID; the total over the same filters.
func (b format4Backend) RecordIndexPage(q RecordIndexPageQuery) ([]RecordIndexRow, int64, error) {
	if err := b.closed(); err != nil {
		return nil, 0, err
	}
	typ, err := f4Type(q.SchemaName)
	if err != nil {
		return nil, 0, err
	}
	eq := format4.Query{Type: typ, Lane: f4Lane(q.ProviderID, q.SourceName, q.BatchID, "", ""), Limit: int64(q.Limit),
		Offset: int64(max(q.Offset, 0))}
	if eq.Limit <= 0 {
		eq.Limit = 50
	}
	if q.NoradLike != "" {
		eq.Preds = append(eq.Preds, f4Pred(format4.FieldCol0, format4.OpLike, format2.Text("%"+q.NoradLike+"%")))
	}
	if q.ArrivedBefore != nil {
		// TS is the arrival, unix seconds.
		eq.Preds = append(eq.Preds, f4Pred(format4.FieldTS, format4.OpLt, format2.Int(*q.ArrivedBefore)))
	}
	api, ctx := b.d.api(), b.d.ctx
	// The total (HEAD; a whole type's from the type counters) and the page
	// are two reads: run them at once.
	var (
		head    format4.Head
		headErr error
		counted = make(chan struct{})
	)
	go func() {
		defer close(counted)
		if hq := (format4.Query{Type: eq.Type, Lane: eq.Lane, Preds: eq.Preds}); f4Plain(hq) {
			head, headErr = b.f4TypeHead(typ)
		} else {
			head, headErr = api.Head(ctx, hq)
		}
	}()
	rows, err := api.IndexPage(ctx, eq)
	<-counted
	if errors.Is(headErr, format4.ErrNoType) || errors.Is(err, format4.ErrNoType) {
		return []RecordIndexRow{}, 0, nil
	}
	if headErr != nil {
		return nil, 0, fmt.Errorf("count record index page: %w", headErr)
	}
	if err != nil {
		return nil, 0, fmt.Errorf("query record index page: %w", err)
	}
	out := make([]RecordIndexRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, RecordIndexRow{NoradCatID: r.Col0, EpochUnix: r.Epoch, CID: r.CID})
	}
	return out, head.N, nil
}

// recordIndexSeqPage is RecordIndexSeqPage on format 4: one engine SCAN in
// seq order inside the pinned snapshot, plus the snapshot's HEAD count.
// COL0 is the record key when the type keys on it, else it is extracted
// from the record bytes (the engine INDEX PAGE does the same).
func (b format4Backend) recordIndexSeqPage(q RecordIndexSeqQuery) (RecordIndexSeqPage, error) {
	if err := b.closed(); err != nil {
		return RecordIndexSeqPage{}, err
	}
	typ, err := f4Type(q.SchemaName)
	if err != nil {
		return RecordIndexSeqPage{}, err
	}
	keyed, extracted := format2.TypeIndexCol0(q.SchemaName)
	hasEpoch := format2.TypeHasEpoch(q.SchemaName)
	sq := format4.Query{Type: typ, Lane: f4Lane(q.ProviderID, q.SourceName, q.BatchID, "", "")}
	if q.NoradLike != "" {
		sq.Preds = append(sq.Preds, f4Pred(format4.FieldCol0, format4.OpLike, format2.Text("%"+q.NoradLike+"%")))
	}
	if q.ArrivedBefore != nil {
		sq.Preds = append(sq.Preds, f4Pred(format4.FieldTS, format4.OpLt, format2.Int(*q.ArrivedBefore)))
	}
	sq.SeqThrough = q.ThroughSeq
	if sq.SeqThrough <= 0 {
		h, err := b.f4TypeHead(typ)
		if err != nil {
			return RecordIndexSeqPage{}, err
		}
		sq.SeqThrough = h.MaxSeq
	}
	out := RecordIndexSeqPage{Through: sq.SeqThrough, Rows: []RecordIndexRow{}}
	if sq.SeqThrough <= 0 || q.AfterSeq >= sq.SeqThrough {
		if q.KnownTotal > 0 && q.ThroughSeq > 0 {
			out.Total = q.KnownTotal
		} else if sq.SeqThrough > 0 {
			h, err := b.d.api().Head(b.d.ctx, sq)
			if err != nil && !errors.Is(err, format4.ErrNoType) {
				return RecordIndexSeqPage{}, fmt.Errorf("count record index page: %w", err)
			}
			out.Total = h.N
		}
		return out, nil
	}
	api, ctx := b.d.api(), b.d.ctx
	var (
		head    format4.Head
		headErr error
		counted = make(chan struct{})
	)
	if q.KnownTotal > 0 && q.ThroughSeq > 0 {
		// A continuation of the same snapshot: its count is the first page's.
		head.N = q.KnownTotal
		close(counted)
	} else {
		go func() {
			defer close(counted)
			head, headErr = api.Head(ctx, sq)
		}()
	}
	pq := sq
	pq.SeqAfter, pq.Order, pq.Limit, pq.Offset, pq.Hydrate = max(q.AfterSeq, 0), format4.OrderSeqAsc, int64(q.Limit), int64(q.Offset), extracted
	recs, err := api.Scan(ctx, pq)
	<-counted
	if errors.Is(headErr, format4.ErrNoType) || errors.Is(err, format4.ErrNoType) {
		return out, nil
	}
	if headErr != nil {
		return RecordIndexSeqPage{}, fmt.Errorf("count record index page: %w", headErr)
	}
	if err != nil {
		return RecordIndexSeqPage{}, fmt.Errorf("query record index page: %w", err)
	}
	out.Total = head.N
	for _, r := range recs {
		row := RecordIndexRow{CID: r.CID, Seq: r.Seq}
		switch {
		case keyed && r.Key != "":
			if n, err := strconv.ParseInt(r.Key, 10, 64); err == nil {
				row.NoradCatID = &n
			}
		case extracted && r.Data != nil:
			data, err := b.s.openStoredRecordBytes(q.SchemaName, r.Data)
			if err != nil {
				return RecordIndexSeqPage{}, err
			}
			if f, err := extractIndexedFields(q.SchemaName, data); err == nil && f.noradCatID != nil {
				n := int64(*f.noradCatID)
				row.NoradCatID = &n
			}
		}
		if hasEpoch && r.HasEpoch {
			e := r.Epoch
			row.EpochUnix = &e
		}
		out.Rows = append(out.Rows, row)
	}
	return out, nil
}

// ---- epoch profiles (epoch_profiles.go) ------------------------------------------------

// f4EpochQuery is an epoch profile query's filters as an engine EPOCH op.
func f4EpochQuery(typ string, query EpochRecordQuery) format4.EpochQuery {
	q := format4.EpochQuery{Query: format4.Query{Type: typ, Lane: f4Lane(query.ProviderID, query.SourceName, query.BatchID, "", "")}}
	if query.Day != "" {
		q.Preds = append(q.Preds, f4Pred(format4.FieldEpochDay, format4.OpEq, format2.Text(query.Day)))
	}
	if query.From != nil {
		q.Preds = append(q.Preds, f4Pred(format4.FieldEpoch, format4.OpGe, format2.Int(query.From.UTC().Unix())))
	}
	if query.To != nil {
		q.Preds = append(q.Preds, f4Pred(format4.FieldEpoch, format4.OpLt, format2.Int(query.To.UTC().Unix())))
	}
	if query.NoradCatID != nil {
		q.Preds = append(q.Preds, f4Pred(format4.FieldCol0, format4.OpEq, format2.Int(int64(*query.NoradCatID))))
	}
	if query.EntityID != "" {
		q.Preds = append(q.Preds, f4Pred(format4.FieldCol1, format4.OpEq, format2.Text(query.EntityID)))
	}
	q.At = query.At.UTC().Unix()
	q.MaxDelta = max(query.MaxDeltaSeconds, 0)
	switch query.Profile {
	case EpochProfileAsOf:
		q.Profile = format4.EpochAsOf
	case EpochProfileForward:
		q.Profile = format4.EpochForward
	case EpochProfileNearest:
		q.Profile = format4.EpochNearest
	default:
		q.Profile = format4.EpochWindow
	}
	return q
}

// f4EpochRecord is an epoch row as format 1's epoch record (no tag, no
// RowID; the bytes opened).
func (b format4Backend) f4EpochRecord(schemaName string, r format4.Rec) (*Record, error) {
	rec, err := b.f4Record(schemaName, r, true)
	if err != nil {
		return nil, err
	}
	rec.SourceTags, rec.RowID, rec.MaterializedAt = SourceTags{}, 0, time.Time{}
	return rec, nil
}

// queryEpochIndexedRecords is epoch.window: records with an epoch in the
// window, epoch then CID ascending.
func (b format4Backend) queryEpochIndexedRecords(query EpochRecordQuery) ([]*Record, error) {
	if err := b.closed(); err != nil {
		return nil, err
	}
	typ, err := f4Type(query.SchemaName)
	if err != nil {
		return nil, err
	}
	q := f4EpochQuery(typ, query)
	q.Profile, q.Limit, q.Hydrate = format4.EpochWindow, int64(epochQueryLimit(query)), true
	recs, err := b.d.api().Epoch(b.d.ctx, q)
	if errors.Is(err, format4.ErrNoType) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("epoch indexed query failed: %w", err)
	}
	out := make([]*Record, 0, len(recs))
	for _, r := range recs {
		rec, err := b.f4EpochRecord(query.SchemaName, r)
		if err != nil {
			return nil, fmt.Errorf("hydrate epoch indexed record: %w", err)
		}
		out = append(out, rec)
	}
	return out, nil
}

func (b format4Backend) countEpochIndexedRows(query EpochRecordQuery) (int64, error) {
	if err := b.closed(); err != nil {
		return 0, err
	}
	typ, err := f4Type(query.SchemaName)
	if err != nil {
		return 0, err
	}
	q := f4EpochQuery(typ, query)
	q.Profile = format4.EpochWindow
	n, err := b.d.api().EpochCount(b.d.ctx, q)
	if errors.Is(err, format4.ErrNoType) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("epoch indexed count failed: %w", err)
	}
	return n, nil
}

// queryPointEpochRecords is one record per entity, ranked as format 1 ranks
// (as_of, forward, nearest), ordered by entity key.
func (b format4Backend) queryPointEpochRecords(query EpochRecordQuery) ([]EpochRecordMatch, error) {
	if err := b.closed(); err != nil {
		return nil, err
	}
	typ, err := f4Type(query.SchemaName)
	if err != nil {
		return nil, err
	}
	switch query.Profile {
	case EpochProfileAsOf, EpochProfileForward, EpochProfileNearest:
	default:
		return nil, fmt.Errorf("unsupported point epoch profile %q", query.Profile)
	}
	q := f4EpochQuery(typ, query)
	// Format 1 limits the ranked entities, then drops those past the max
	// delta: the engine filters by the delta first, so the delta is applied
	// here, after the limit.
	q.MaxDelta, q.Limit, q.Hydrate = 0, int64(epochQueryLimit(query)), true
	recs, err := b.d.api().Epoch(b.d.ctx, q)
	if errors.Is(err, format4.ErrNoType) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("epoch point query failed: %w", err)
	}
	var out []EpochRecordMatch
	for _, r := range recs {
		rec, err := b.f4EpochRecord(query.SchemaName, r)
		if err != nil {
			return nil, fmt.Errorf("hydrate epoch record: %w", err)
		}
		matched := time.Unix(r.Epoch, 0).UTC()
		m := EpochRecordMatch{Record: rec, EntityKey: r.Key, RequestedEpoch: query.At.UTC(), MatchedEpoch: matched,
			DeltaSeconds: absInt64(r.Epoch - query.At.UTC().Unix()), MatchType: epochMatchType(query.Profile, query.At.UTC(), matched)}
		if query.MaxDeltaSeconds > 0 && m.DeltaSeconds > query.MaxDeltaSeconds {
			continue
		}
		out = append(out, m)
	}
	return out, nil
}

func (b format4Backend) countPointEpochEntities(query EpochRecordQuery) (int64, error) {
	if err := b.closed(); err != nil {
		return 0, err
	}
	typ, err := f4Type(query.SchemaName)
	if err != nil {
		return 0, err
	}
	switch query.Profile {
	case EpochProfileAsOf, EpochProfileForward, EpochProfileNearest:
	default:
		return 0, fmt.Errorf("unsupported point epoch profile %q", query.Profile)
	}
	n, err := b.d.api().EpochCount(b.d.ctx, f4EpochQuery(typ, query))
	if errors.Is(err, format4.ErrNoType) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("epoch point count failed: %w", err)
	}
	return n, nil
}

// queryEpochRawStream is QueryEpochRawStream (R18: an epoch profile of one
// source as a record stream) answered by the engine's EPOCH op with the source
// filter. It ranks by the type's epoch rule, as every other epoch read does
// and as format 1's EPOCH API answers (ruling 2026-10-02 ~10:00; format 1's
// statement ranked by USER_DEFINED_EPOCH_TIMESTAMP: an intended difference).
// The source "local" is format 1's "local" partition (C-43 B2): the type's
// untagged records (its local file) and any feed whose source is "local",
// as the "<TYPE>@local" relation reads. One record per object in object
// order, framed [u32le size][stored bytes].
func (b format4Backend) queryEpochRawStream(schemaName, sourceName, profile string, epochUnix float64, limit int) (*flatsqlrt.RawStream, error) {
	if err := b.closed(); err != nil {
		return nil, err
	}
	typ, err := f4Type(schemaName)
	if err != nil {
		return nil, err
	}
	source := strings.TrimSpace(sourceName)
	q := format4.EpochQuery{Query: format4.Query{Type: typ, Lane: f4Lane("", source, "", "", ""), Hydrate: true}}
	if source == engineDefaultSource {
		q.Part = format4.PartLocalLane
	}
	// The engine's epochs are whole seconds: as_of takes e <= at, forward
	// e >= at.
	switch strings.TrimPrefix(strings.TrimSpace(profile), "epoch.") {
	case "nearest":
		q.Profile, q.At = format4.EpochNearest, int64(math.Round(epochUnix))
	case "as_of":
		q.Profile, q.At = format4.EpochAsOf, int64(math.Floor(epochUnix))
	case "forward":
		q.Profile, q.At = format4.EpochForward, int64(math.Ceil(epochUnix))
	default:
		return nil, fmt.Errorf("unsupported engine epoch profile %q (want nearest, as_of, or forward)", profile)
	}
	if limit > 0 {
		q.Limit = int64(limit)
	}
	recs, err := b.d.api().Epoch(b.d.ctx, q)
	if errors.Is(err, format4.ErrNoType) {
		return &flatsqlrt.RawStream{Bytes: []byte{}}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("epoch stream query failed: %w", err)
	}
	size := 0
	for _, r := range recs {
		size += 4 + len(r.Data)
	}
	payload, frames := make([]byte, 0, size), 0
	for _, r := range recs {
		payload = binary.LittleEndian.AppendUint32(payload, uint32(len(r.Data)))
		payload = append(payload, r.Data...)
		if len(r.Data) > 0 {
			frames++
		}
	}
	return &flatsqlrt.RawStream{Bytes: payload, Rows: len(recs), Columns: 1, FNV1a64: flatsqlrt.FNV1a64WordFolded(payload),
		FrameCount: frames}, nil
}

func (b format4Backend) QueryEpochCoverage(query EpochRecordQuery) ([]EpochCoverageBucket, error) {
	if err := b.closed(); err != nil {
		return nil, err
	}
	typ, err := f4Type(query.SchemaName)
	if err != nil {
		return nil, err
	}
	q := f4EpochQuery(typ, query)
	q.Profile = format4.EpochCoverage
	buckets, err := b.d.api().Coverage(b.d.ctx, q)
	if errors.Is(err, format4.ErrNoType) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("epoch coverage query failed: %w", err)
	}
	var out []EpochCoverageBucket
	for _, c := range buckets {
		out = append(out, EpochCoverageBucket{Day: c.Day, Count: c.N, OldestEpoch: time.Unix(c.MinEpoch, 0).UTC(),
			NewestEpoch: time.Unix(c.MaxEpoch, 0).UTC()})
	}
	return out, nil
}

// ---- summaries and counters --------------------------------------------------------------

// f4Lanes are the live lanes of every type (or one).
func (b format4Backend) f4Lanes(typ string) ([]format4.Lane, error) {
	return b.f4LanesContext(nil, typ)
}

// f4LanesContext is f4Lanes whose engine read ends when ctx ends (nil: the
// store's lifetime alone).
func (b format4Backend) f4LanesContext(ctx context.Context, typ string) ([]format4.Lane, error) {
	read, done := b.readContext(ctx)
	defer done()
	lanes, err := b.d.api().Lanes(read, typ)
	if errors.Is(err, format4.ErrNoType) {
		return nil, nil
	}
	return lanes, err
}

// DataSummary is format 1's: per schema from its lanes (the source summary)
// when it has any, else from its records; per lane tuple (provider, source,
// batch, producer peer and key); plus the local EPMs.
func (b format4Backend) DataSummary() (*DataSummary, error) {
	if err := b.closed(); err != nil {
		return nil, err
	}
	kept, err := f4Keep(b.d, f4KeyDataSummary, nil, b.f4DataSummary)
	if err != nil {
		return nil, err
	}
	summary := *kept
	summary.Schemas, summary.Sources = slices.Clone(kept.Schemas), slices.Clone(kept.Sources)
	b.s.mu.RLock()
	localCount, localBytes, err := b.s.localEPMSummaryLocked()
	b.s.mu.RUnlock()
	if err != nil {
		return nil, err
	}
	if localCount > 0 {
		summary.Schemas = appendOrAddSchemaSummary(summary.Schemas, DataSchemaSummary{SchemaName: "EPM.fbs", Count: localCount, TotalBytes: localBytes})
		summary.Sources = append(summary.Sources, DataSourceSummary{SchemaName: "EPM.fbs", ProviderID: "local-node", SourceName: "local-epm",
			BatchID: "local", ProducerPeerID: "local-node", ProducerPublicKey: "local-node", Count: localCount, TotalBytes: localBytes})
		summary.TotalRecords += localCount
		summary.TotalBytes += localBytes
	}
	return &summary, nil
}

// f4DataSummary is DataSummary's engine part (no local EPMs).
func (b format4Backend) f4DataSummary() (*DataSummary, error) {
	summary := &DataSummary{Schemas: make([]DataSchemaSummary, 0), Sources: make([]DataSourceSummary, 0)}
	lanes, err := b.f4Lanes("")
	if err != nil {
		return nil, fmt.Errorf("summarize source-backed producers: %w", err)
	}
	laneSchemas := map[string]*DataSchemaSummary{}
	sources := map[DataSourceSummary]*DataSourceSummary{}
	var sourceKeys []DataSourceSummary
	for _, l := range lanes {
		schema := l.Type + ".fbs"
		ls := laneSchemas[schema]
		if ls == nil {
			ls = &DataSchemaSummary{SchemaName: schema}
			laneSchemas[schema] = ls
		}
		ls.Count += l.Records
		ls.TotalBytes += l.Bytes
		k := DataSourceSummary{SchemaName: schema, ProviderID: l.Provider, SourceName: l.Source, BatchID: l.Batch,
			ProducerPeerID: l.ProducerPeer, ProducerPublicKey: l.ProducerPubkey}
		if sources[k] == nil {
			c := k
			sources[k] = &c
			sourceKeys = append(sourceKeys, k)
		}
		sources[k].Count += l.Records
		sources[k].TotalBytes += l.Bytes
	}
	types, err := b.f4TypeSummaries()
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(types))
	seen := map[string]bool{}
	for n := range laneSchemas {
		names, seen[n] = append(names, n), true
	}
	for t := range types {
		if n := t + ".fbs"; !seen[n] {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	for _, n := range names {
		src := laneSchemas[n]
		if src == nil || src.Count <= 0 {
			t := types[strings.TrimSuffix(n, ".fbs")]
			src = &DataSchemaSummary{SchemaName: n, Count: t.Records, TotalBytes: t.CopyBytes}
		}
		if src.Count <= 0 {
			continue
		}
		summary.Schemas = append(summary.Schemas, *src)
		summary.TotalRecords += src.Count
		summary.TotalBytes += src.TotalBytes
	}
	sort.Slice(sourceKeys, func(i, j int) bool {
		a, c := sourceKeys[i], sourceKeys[j]
		for _, p := range [][2]string{{a.SchemaName, c.SchemaName}, {a.ProviderID, c.ProviderID}, {a.SourceName, c.SourceName},
			{a.BatchID, c.BatchID}, {a.ProducerPeerID, c.ProducerPeerID}, {a.ProducerPublicKey, c.ProducerPublicKey}} {
			if p[0] != p[1] {
				return p[0] < p[1]
			}
		}
		return false
	})
	for _, k := range sourceKeys {
		if sources[k].Count > 0 {
			summary.Sources = append(summary.Sources, *sources[k])
		}
	}
	return summary, nil
}

func (b format4Backend) SourceBatchProgress() ([]SourceBatchProgress, error) {
	if err := b.closed(); err != nil {
		return nil, err
	}
	return f4Keep(b.d, f4KeyBatchProgress, slices.Clone, b.f4SourceBatchProgress)
}

func (b format4Backend) f4SourceBatchProgress() ([]SourceBatchProgress, error) {
	lanes, err := b.f4Lanes("")
	if err != nil {
		return nil, fmt.Errorf("query source batch progress: %w", err)
	}
	type key struct{ schema, provider, source, batch string }
	agg := map[key]*SourceBatchProgress{}
	var keys []key
	for _, l := range lanes {
		k := key{l.Type + ".fbs", l.Provider, l.Source, l.Batch}
		p := agg[k]
		if p == nil {
			p = &SourceBatchProgress{SchemaName: k.schema, ProviderID: k.provider, SourceName: k.source, BatchID: k.batch}
			agg[k] = p
			keys = append(keys, k)
		}
		p.Count += l.Records
		p.TotalBytes += l.Bytes
		if l.First > 0 && (p.FirstSeenUnix == 0 || l.First < p.FirstSeenUnix) {
			p.FirstSeenUnix = l.First
		}
		p.UpdatedAtUnix = max(p.UpdatedAtUnix, l.Updated)
		p.LastSeenUnix = p.UpdatedAtUnix
	}
	sort.Slice(keys, func(i, j int) bool {
		a, c := keys[i], keys[j]
		if a.schema != c.schema {
			return a.schema < c.schema
		}
		if a.provider != c.provider {
			return a.provider < c.provider
		}
		if a.source != c.source {
			return a.source < c.source
		}
		return a.batch < c.batch
	})
	out := make([]SourceBatchProgress, 0, len(keys))
	for _, k := range keys {
		if agg[k].Count > 0 {
			out = append(out, *agg[k])
		}
	}
	return out, nil
}

func (b format4Backend) ProducerSourceProgress() ([]ProducerSourceProgress, error) {
	if err := b.closed(); err != nil {
		return nil, err
	}
	return f4Keep(b.d, f4KeyProducerProgress, slices.Clone, b.f4ProducerSourceProgress)
}

func (b format4Backend) f4ProducerSourceProgress() ([]ProducerSourceProgress, error) {
	lanes, err := b.f4Lanes("")
	if err != nil {
		return nil, fmt.Errorf("query producer source progress: %w", err)
	}
	type key struct{ peer, schema, provider, source string }
	type batchAt struct{ written, maxSeq int64 }
	type acc struct {
		p        ProducerSourceProgress
		batches  map[string]batchAt // batch -> when it was last written, and its newest seq
		batchCnt map[string]int64
	}
	agg := map[key]*acc{}
	for _, l := range lanes {
		k := key{l.ProducerPeer, l.Type + ".fbs", l.Provider, l.Source}
		a := agg[k]
		if a == nil {
			a = &acc{p: ProducerSourceProgress{ProducerPeerID: k.peer, SchemaName: k.schema, ProviderID: k.provider, SourceName: k.source},
				batches: map[string]batchAt{}, batchCnt: map[string]int64{}}
			agg[k] = a
		}
		a.p.Count += l.Records
		a.p.TotalBytes += l.Bytes
		if l.First > 0 && (a.p.FirstSeenUnix == 0 || l.First < a.p.FirstSeenUnix) {
			a.p.FirstSeenUnix = l.First
		}
		a.p.UpdatedAtUnix = max(a.p.UpdatedAtUnix, l.Updated)
		a.p.LastSeenUnix = a.p.UpdatedAtUnix
		b := a.batches[l.Batch]
		written := l.First
		if written <= 0 {
			written = l.Updated
		}
		a.batches[l.Batch] = batchAt{max(b.written, written), max(b.maxSeq, l.MaxSeq)}
		a.batchCnt[l.Batch] += l.Records
	}
	out := make([]ProducerSourceProgress, 0, len(agg))
	for _, a := range agg {
		if a.p.Count <= 0 {
			continue
		}
		// The last batch is the newest pull: the batch whose lanes took a
		// record most recently (their first-seen, not `updated`, which an
		// edition superseding old records stamps on the old batch as it
		// removes them), then the newest seq, then the name. That is format
		// 1's answer (ORDER BY updated_at DESC, max_rowid DESC: there a
		// removal never moves updated_at).
		var best string
		bestAt := batchAt{-1, -1}
		for batch, at := range a.batches {
			if a.batchCnt[batch] <= 0 {
				continue
			}
			a.p.BatchCount++
			newer := at.written > bestAt.written || (at.written == bestAt.written && (at.maxSeq > bestAt.maxSeq ||
				(at.maxSeq == bestAt.maxSeq && batch > best)))
			if newer {
				best, bestAt = batch, at
			}
		}
		a.p.LastBatchID = best
		out = append(out, a.p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].UpdatedAtUnix != out[j].UpdatedAtUnix {
			return out[i].UpdatedAtUnix > out[j].UpdatedAtUnix
		}
		if out[i].ProducerPeerID != out[j].ProducerPeerID {
			return out[i].ProducerPeerID < out[j].ProducerPeerID
		}
		return out[i].SchemaName < out[j].SchemaName
	})
	return out, nil
}

func (b format4Backend) SourceRecordCounts() (map[string]int64, error) {
	if err := b.closed(); err != nil {
		return nil, err
	}
	return f4Keep(b.d, f4KeySourceCounts, maps.Clone, b.f4SourceRecordCounts)
}

func (b format4Backend) f4SourceRecordCounts() (map[string]int64, error) {
	lanes, err := b.f4Lanes("")
	if err != nil {
		return nil, fmt.Errorf("count records per source: %w", err)
	}
	counts := map[string]int64{}
	for _, l := range lanes {
		if l.Records <= 0 {
			continue
		}
		if key := sourceCountKey(l.Provider, l.Source); key != "" {
			counts[key] += l.Records
		}
	}
	return counts, nil
}

// f4LaneBatches are the live batches of a (provider, source) lane.
func (b format4Backend) f4LaneBatches(schemaName, providerID, sourceName string) ([]string, error) {
	typ, err := f4Type(schemaName)
	if err != nil {
		return nil, err
	}
	lanes, err := b.f4Lanes(typ)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, l := range lanes {
		if l.Records > 0 && l.Provider == providerID && l.Source == sourceName {
			out = append(out, l.Batch)
		}
	}
	out = dedupeStrings(out)
	sort.Strings(out)
	return out, nil
}

func (b format4Backend) laneBatchHoldsRecords(lane DatasetPublicationLane, batchID string) (bool, error) {
	batches, err := b.f4LaneBatches(lane.SchemaName, lane.ProviderID, lane.SourceName)
	if err != nil {
		return false, fmt.Errorf("probe %s batch %s: %w", lane.SchemaName, batchID, err)
	}
	for _, id := range batches {
		if id == strings.TrimSpace(batchID) {
			return true, nil
		}
	}
	return false, nil
}

func (b format4Backend) laneHasOtherUnledgeredBatch(schemaName, providerID, sourceName string, known map[string]bool) (bool, error) {
	batches, err := b.f4LaneBatches(strings.TrimSpace(schemaName), strings.TrimSpace(providerID), strings.TrimSpace(sourceName))
	if err != nil {
		return false, fmt.Errorf("list lane batches: %w", err)
	}
	for _, id := range batches {
		if !known[strings.TrimSpace(id)] {
			return true, nil
		}
	}
	return false, nil
}

// LiveRecordBytes is the stored bytes of every copy (format 1's partition
// counters).
func (b format4Backend) LiveRecordBytes() (int64, error) {
	if err := b.closed(); err != nil {
		return 0, err
	}
	return f4Keep(b.d, f4KeyLiveBytes, nil, func() (int64, error) {
		types, err := b.f4TypeSummaries()
		if err != nil {
			return 0, err
		}
		var total int64
		for _, t := range types {
			total += t.CopyBytes
		}
		return total, nil
	})
}

// liveRecordBytesReconciled: the counters are the writer's from the first
// append.
func (b format4Backend) liveRecordBytesReconciled() bool { return true }

// SchemaDateRanges is per schema with records: its records, epoch range and
// the stored bytes of its copies.
func (b format4Backend) SchemaDateRanges() ([]SchemaDateRange, error) {
	if err := b.closed(); err != nil {
		return nil, err
	}
	return f4Keep(b.d, f4KeyDateRanges, slices.Clone, b.f4SchemaDateRanges)
}

func (b format4Backend) f4SchemaDateRanges() ([]SchemaDateRange, error) {
	types, err := b.f4TypeSummaries()
	if err != nil {
		return nil, err
	}
	var out []SchemaDateRange
	for typ, t := range types {
		if t.Records <= 0 {
			continue
		}
		r := SchemaDateRange{Schema: typ + ".fbs", RecordCount: t.Records, TotalBytes: t.CopyBytes}
		if t.MinEpoch != nil && *t.MinEpoch > 0 {
			v := time.Unix(*t.MinEpoch, 0).UTC()
			r.OldestEpoch = &v
		}
		if t.MaxEpoch != nil && *t.MaxEpoch > 0 {
			v := time.Unix(*t.MaxEpoch, 0).UTC()
			r.NewestEpoch = &v
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Schema < out[j].Schema })
	return out, nil
}

// PeerStorageBytes is the stored bytes of the peer's partitions (the engine
// derives a partition's token from the peer as format 1 named its tables).
func (b format4Backend) PeerStorageBytes(peerID string) (int64, error) {
	if err := b.closed(); err != nil {
		return 0, err
	}
	peers, err := b.f4PeerBytes()
	if err != nil {
		return 0, err
	}
	return peers[sanitizeProducerID(routedProducerID(peerID))], nil
}

// f4PeerBytes is the stored bytes per partition producer token, shared:
// callers only read the map.
func (b format4Backend) f4PeerBytes() (map[string]int64, error) {
	return f4Keep(b.d, f4KeyPeerBytes, nil, func() (map[string]int64, error) {
		parts, err := b.d.api().Partitions(b.d.ctx)
		if err != nil {
			return nil, err
		}
		out := map[string]int64{}
		for _, p := range parts {
			out[p.Producer] += p.Bytes
		}
		return out, nil
	})
}

// DiskUsageBytes is the engine's files plus the control instance's and the
// auxiliary journal.
func (b format4Backend) DiskUsageBytes() (int64, error) {
	if err := b.closed(); err != nil {
		return 0, err
	}
	disk, err := b.d.api().Disk(b.d.ctx)
	if err != nil {
		return 0, err
	}
	var total int64
	for _, d := range disk {
		total += d.DBBytes + d.WALBytes + d.JournalBytes + d.IndexBytes + d.FTSBytes
	}
	for _, path := range []string{b.s.controlDBPath, b.s.controlDBPath + "-journal", filepath.Join(b.s.basePath, auxiliaryMetadataFileName)} {
		if n, err := statSize(path); err == nil {
			total += n
		}
	}
	return total, nil
}

// ---- full-text search --------------------------------------------------------------------

// f4FTSStates are the engine's full-text states by type.
func (b format4Backend) f4FTSStates() (map[string]format4.FTSState, error) {
	states, err := b.d.api().FTS(b.d.ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]format4.FTSState, len(states))
	for _, st := range states {
		out[st.Type] = st
	}
	return out, nil
}

// CheckFullTextSearch answers ErrSearchIndexBuilding until the engine's
// index of the type is ready (the engine builds it in the background).
func (b format4Backend) CheckFullTextSearch(schema, search string) error {
	if strings.TrimSpace(search) == "" {
		return nil
	}
	if _, err := fullTextMatchExpression(search); err != nil {
		return err
	}
	schema = normalizeSchemaNameForEpoch(schema)
	if _, _, _, ok := EngineRelationSchemaText(schema); !ok {
		return errors.New("Full-text search is unavailable for this schema")
	}
	if _, ok := sds.SearchSchema(schema); !ok {
		return errors.New("Complete search schema is unavailable")
	}
	if err := b.closed(); err != nil {
		return errors.New("Record store is closing")
	}
	states, err := b.f4FTSStates()
	if err != nil {
		return fmt.Errorf("Search index unavailable: %w", err)
	}
	switch states[strings.TrimSuffix(schema, ".fbs")].State {
	case "ready":
		return nil
	case "building":
		return ErrSearchIndexBuilding
	}
	return errors.New("Full-text search is unavailable for this schema")
}

// FullTextIndexState is the engine's state of the type's index; a type with
// no records has none to build ("cold", as format 1 answers a schema nothing
// has requested).
func (b format4Backend) FullTextIndexState(schema string) string {
	states, err := b.f4FTSStates()
	if err != nil {
		return "unavailable"
	}
	typ := strings.TrimSuffix(normalizeSchemaNameForEpoch(schema), ".fbs")
	if n, err := b.f4TypeRecords(typ); err == nil && n == 0 {
		return "cold"
	}
	switch st := states[typ].State; st {
	case "ready", "building":
		return st
	}
	return "cold"
}

// WarmFullTextIndexes: the engine builds every type's index itself; this
// reports which schemas holding records it covers.
func (b format4Backend) WarmFullTextIndexes() (scheduled, skipped []string, err error) {
	types, err := b.f4TypeSummaries()
	if err != nil {
		return nil, nil, err
	}
	states, err := b.f4FTSStates()
	if err != nil {
		return nil, nil, err
	}
	var schemas []string
	for typ, t := range types {
		if t.Records > 0 {
			schemas = append(schemas, typ+".fbs")
		}
	}
	sort.Strings(schemas)
	for _, schema := range schemas {
		if _, ok := sds.SearchSchema(schema); !ok {
			skipped = append(skipped, schema)
			continue
		}
		switch states[strings.TrimSuffix(schema, ".fbs")].State {
		case "ready", "building":
			scheduled = append(scheduled, schema)
		default:
			skipped = append(skipped, schema+": full-text search is off for this schema")
		}
	}
	return scheduled, skipped, nil
}

// ---- module and public SQL (engine_query.go, sandbox_select.go) ------------------------
//
// Trusted module SQL (storage.flatsql_query_stream) runs on the interactive
// lanes; untrusted SQL (/api/v1/query, the table API, the public query flow)
// runs under the sandbox flag on the sandbox lanes (the authorizer, one
// SELECT, the work budget and the lane heap cap). The record relations keep
// format 1's names (<TYPE>, <TYPE>@<source>; _source, _rowid, _offset,
// _data, C-9) and the result framing is the legacy engine's.

// f4SQL runs one statement and hands each row to onRow (cells valid during
// the call only); it returns the column names.
func (b format4Backend) f4SQL(ctx context.Context, req format4.SQLRequest, onRow func([]format2.Cell) error) ([]string, error) {
	dec := format4.QRPDecoder{OnRow: onRow}
	_, err := b.d.api().SQL(ctx, req, func(chunk []byte) error { return dec.Feed(chunk) })
	if err == nil {
		err = dec.Finish()
	}
	return dec.Names, err
}

// f4SandboxError maps a sandboxed statement's failure to the legacy typed
// rejection (the flows map its code to an HTTP status).
func f4SandboxError(err error) error {
	var se *format4.StatusError
	if !errors.As(err, &se) {
		if errors.Is(err, context.DeadlineExceeded) {
			return &flatsqlrt.SandboxError{Code: flatsqlrt.SandboxCodeTimeout, Message: "sandbox: timeout: statement exceeded its deadline"}
		}
		return err
	}
	if strings.HasPrefix(se.Msg, "sandbox: ") {
		code := ""
		rest := strings.TrimPrefix(se.Msg, "sandbox: ")
		if i := strings.IndexByte(rest, ':'); i > 0 {
			code = strings.TrimSpace(rest[:i])
		}
		return &flatsqlrt.SandboxError{Code: code, Message: se.Msg}
	}
	code := ""
	switch se.Status {
	case format4.StatusCanceled:
		code = flatsqlrt.SandboxCodeTimeout
	case format4.StatusBudget:
		code = flatsqlrt.SandboxCodeByteCap
	case format4.StatusCacheBudget:
		return fmt.Errorf("SQL row cache admission budget exhausted: %w", se)
	}
	if strings.Contains(se.Msg, "not authorized") {
		code = flatsqlrt.SandboxCodeNotAuthorized
	}
	if code != "" {
		return &flatsqlrt.SandboxError{Code: code, Message: "sandbox: " + code + ": " + se.Msg}
	}
	return fmt.Errorf("SQL error: %s", se.Msg)
}

// f4SandboxErr is f4SandboxError with format 1's answer to a statement that
// names one of the node's own tables (a control table, or a table of format
// 1's record catalog: the sdn_ and sds_ namespaces): format 1's sandbox
// refuses it as outside the public query surface. Format 4's SQL surface
// holds the record relations only, so its engine knows no such table.
func (b format4Backend) f4SandboxErr(err error) error {
	var se *format4.StatusError
	if errors.As(err, &se) {
		if name, ok := f4NoSuchTable(se.Msg); ok && (strings.HasPrefix(name, "sdn_") || strings.HasPrefix(name, "sds_") || b.f4ControlTable(name)) {
			return &flatsqlrt.SandboxError{Code: flatsqlrt.SandboxCodeNotAuthorized,
				Message: fmt.Sprintf("sandbox: not-authorized: table %q is outside the public query surface", name)}
		}
	}
	return f4SandboxError(err)
}

// f4NoSuchTable is the table a SQLite "no such table" error names.
func f4NoSuchTable(msg string) (string, bool) {
	_, rest, ok := strings.Cut(msg, "no such table: ")
	if !ok {
		return "", false
	}
	name := strings.TrimSpace(rest)
	if i := strings.IndexAny(name, " \t\n"); i >= 0 {
		name = name[:i]
	}
	if _, after, found := strings.Cut(name, "."); found {
		name = after
	}
	return name, name != ""
}

// f4ControlTable reports a table or view of the control instance.
func (b format4Backend) f4ControlTable(name string) bool {
	var one int
	err := b.s.db.QueryRow(`SELECT 1 FROM sqlite_master WHERE type IN ('table', 'view') AND name = ?`, name).Scan(&one)
	return err == nil
}

var errF4NotStream = &flatsqlrt.SandboxError{Code: flatsqlrt.SandboxCodeNotRecordStream,
	Message: "sandbox: not-a-record-stream: raw response stream queries must return only BLOB cells (projection results are JSON-only — request format=json)"}

// f4Stream runs a statement whose every cell is a BLOB and frames it
// ([u32le size][bytes] per cell, the legacy engine's record stream).
func (b format4Backend) f4Stream(ctx context.Context, req format4.SQLRequest) (*flatsqlrt.RawStream, error) {
	payload := []byte{}
	rows, frames := 0, 0
	names, err := b.f4SQL(ctx, req, func(row []format2.Cell) error {
		for _, c := range row {
			if c.Type != format2.CellBlob {
				return errF4NotStream
			}
			payload = binary.LittleEndian.AppendUint32(payload, uint32(len(c.B)))
			payload = append(payload, c.B...)
			if len(c.B) > 0 {
				frames++
			}
		}
		rows++
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &flatsqlrt.RawStream{Bytes: payload, Rows: rows, Columns: len(names), FNV1a64: flatsqlrt.FNV1a64WordFolded(payload),
		FrameCount: frames}, nil
}

// QueryRawStream is trusted module SQL as a record stream.
func (b format4Backend) QueryRawStream(sql string, params ...interface{}) (*flatsqlrt.RawStream, error) {
	if err := b.closed(); err != nil {
		return nil, err
	}
	cells, err := f2Cells(params)
	if err != nil {
		return nil, err
	}
	st, err := b.f4Stream(b.d.ctx, format4.SQLRequest{SQL: sql, Params: cells, Class: format4.ClassInteractive})
	if err != nil {
		// Every standard registered with a schema has its relation from the
		// start, records or none (an empty type answers an empty stream).
		// "No such table" is an unknown standard, or one stored CID-only or
		// field-sealed: an error, never an empty answer a caller would take
		// for "no records" (stack #651 review; #848).
		var se *format4.StatusError
		if errors.As(err, &se) {
			if name, ok := f4NoSuchTable(se.Msg); ok {
				return nil, fmt.Errorf("%w: %s (not a standard this node registers, or one stored CID-only or field-sealed, read by CID): %v",
					ErrNoSQLRelation, name, err)
			}
		}
		return nil, err
	}
	return st, nil
}

// ErrNoSQLRelation is a SQL statement naming a relation the stream store
// does not have.
var ErrNoSQLRelation = errors.New("no SQL relation")

// f4SandboxRequest is untrusted SQL's request: the sandbox flag, the caps
// (one row past the row cap detects it: reject, never truncate) and the
// deadline.
func (b format4Backend) f4SandboxRequest(sql string, caps flatsqlrt.SandboxCaps, params []interface{}) (context.Context, context.CancelFunc, format4.SQLRequest, error) {
	cells, err := f2Cells(params)
	if err != nil {
		return nil, nil, format4.SQLRequest{}, err
	}
	req := format4.SQLRequest{SQL: sql, Params: cells, Class: format4.ClassSandbox, Sandbox: true,
		Caps: format4.Caps{MaxResultBytes: caps.MaxBytes}}
	if caps.MaxRows > 0 {
		req.Caps.MaxResultRows = caps.MaxRows + 1
	}
	ctx, cancel := b.d.ctx, context.CancelFunc(func() {})
	if caps.Timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, caps.Timeout)
	}
	return ctx, cancel, req, nil
}

func (b format4Backend) QuerySandboxedStream(sql string, caps flatsqlrt.SandboxCaps, params ...interface{}) (*flatsqlrt.RawStream, error) {
	if err := b.closed(); err != nil {
		return nil, err
	}
	ctx, cancel, req, err := b.f4SandboxRequest(sql, caps, params)
	if err != nil {
		return nil, err
	}
	defer cancel()
	st, err := b.f4Stream(ctx, req)
	if errors.Is(err, errF4NotStream) {
		return nil, errF4NotStream
	}
	if err != nil {
		return nil, b.f4SandboxErr(err)
	}
	if caps.MaxRows > 0 && uint64(st.Rows) > caps.MaxRows {
		return nil, &flatsqlrt.SandboxError{Code: flatsqlrt.SandboxCodeRowCap, Message: fmt.Sprintf("sandbox: row-cap: result exceeds %d rows", caps.MaxRows)}
	}
	if caps.MaxBytes > 0 && uint64(len(st.Bytes)) > caps.MaxBytes {
		return nil, &flatsqlrt.SandboxError{Code: flatsqlrt.SandboxCodeByteCap, Message: fmt.Sprintf("sandbox: byte-cap: result exceeds %d bytes", caps.MaxBytes)}
	}
	return st, nil
}

// QuerySandboxedJSON is the rows as the legacy engine's bare JSON array of
// {"<column>": value} objects.
func (b format4Backend) QuerySandboxedJSON(sql string, caps flatsqlrt.SandboxCaps, params ...interface{}) ([]byte, int, int, error) {
	if err := b.closed(); err != nil {
		return nil, 0, 0, err
	}
	ctx, cancel, req, err := b.f4SandboxRequest(sql, caps, params)
	if err != nil {
		return nil, 0, 0, err
	}
	defer cancel()
	out := []byte{'['}
	var keys [][]byte
	rows := 0
	errByteCap := &flatsqlrt.SandboxError{Code: flatsqlrt.SandboxCodeByteCap, Message: fmt.Sprintf("sandbox: byte-cap: result exceeds %d bytes", caps.MaxBytes)}
	var dec format4.QRPDecoder
	dec.OnRow = func(row []format2.Cell) error {
		if keys == nil {
			keys = make([][]byte, len(dec.Names))
			for i, n := range dec.Names {
				k := []byte{','}
				if i == 0 {
					k[0] = '{'
				}
				k = append(k, '"')
				k = f2JSONEscape(k, []byte(n))
				keys[i] = append(k, '"', ':')
			}
		}
		if rows > 0 {
			out = append(out, ',')
		}
		rows++
		for i, c := range row {
			out = append(out, keys[i]...)
			switch c.Type {
			case format2.CellInt:
				out = strconv.AppendInt(out, c.I, 10)
			case format2.CellReal:
				if math.IsNaN(c.F) || math.IsInf(c.F, 0) {
					out = append(out, "null"...)
				} else {
					out = strconv.AppendFloat(out, c.F, 'g', 17, 64)
				}
			case format2.CellText:
				out = append(out, '"')
				out = f2JSONEscape(out, c.B)
				out = append(out, '"')
			case format2.CellBlob:
				out = append(out, '"')
				out = append(out, base64.StdEncoding.EncodeToString(c.B)...)
				out = append(out, '"')
			default:
				out = append(out, "null"...)
			}
		}
		if len(row) > 0 {
			out = append(out, '}')
		}
		if caps.MaxBytes > 0 && uint64(len(out)) > caps.MaxBytes {
			return errByteCap
		}
		return nil
	}
	_, err = b.d.api().SQL(ctx, req, func(chunk []byte) error { return dec.Feed(chunk) })
	if err == nil {
		err = dec.Finish()
	}
	cols := len(dec.Names)
	if errors.Is(err, errByteCap) {
		return nil, rows, cols, errByteCap
	}
	if err != nil {
		return nil, rows, cols, b.f4SandboxErr(err)
	}
	if caps.MaxRows > 0 && uint64(rows) > caps.MaxRows {
		return nil, rows, cols, &flatsqlrt.SandboxError{Code: flatsqlrt.SandboxCodeRowCap, Message: fmt.Sprintf("sandbox: row-cap: result exceeds %d rows", caps.MaxRows)}
	}
	out = append(out, ']')
	return validUTF8JSON(out), rows, cols, nil
}

// sandboxedSelect is SandboxedSelect's statement on the sandbox path; the
// caller validated it and resolved the caps. A `SELECT * FROM <relation>`
// renders as format 1's full-scan fast path does (f4FullScan, C-47).
func (b format4Backend) sandboxedSelect(ctx context.Context, stmt string, maxRows, maxBytes int, timeout time.Duration) (*SandboxSelectResult, error) {
	if err := b.closed(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out := &SandboxSelectResult{Columns: []string{}}
	bytesUsed := 0
	errDone := errors.New("format4: sandboxed select is full")
	scan, fast := f4FullScanOf(stmt)
	var render func(i int, c format2.Cell) string
	var dec format4.QRPDecoder
	dec.OnRow = func(r []format2.Cell) error {
		if len(out.Rows) >= maxRows {
			out.Truncated = true
			return errDone
		}
		if render == nil {
			render = scan.renderer(dec.Names, fast)
		}
		row := make([]string, len(r))
		for i, c := range r {
			cell := render(i, c)
			bytesUsed += len(cell)
			row[i] = cell
		}
		if bytesUsed > maxBytes {
			out.Truncated = true
			return errDone
		}
		out.Rows = append(out.Rows, row)
		return nil
	}
	_, err := b.d.api().SQL(ctx, format4.SQLRequest{SQL: stmt, Class: format4.ClassSandbox, Sandbox: true,
		Caps: format4.Caps{MaxResultRows: uint64(maxRows) + 1}}, func(chunk []byte) error { return dec.Feed(chunk) })
	if err == nil {
		err = dec.Finish()
	}
	if dec.Names != nil {
		out.Columns = dec.Names
	}
	if err != nil && !errors.Is(err, errDone) {
		return nil, fmt.Errorf("sandboxed select: %w", b.f4SandboxErr(err))
	}
	return out, nil
}

// f4SelectCell is a SandboxedSelect cell as format 1 renders a SQLite value:
// NULL empty, a BLOB its size, numbers in Go's formatting, text as is.
func f4SelectCell(c format2.Cell) string {
	switch c.Type {
	case format2.CellNull:
		return ""
	case format2.CellBlob:
		return fmt.Sprintf("<%d bytes>", len(c.B))
	case format2.CellInt:
		return strconv.FormatInt(c.I, 10)
	case format2.CellReal:
		return fmt.Sprint(c.F)
	default:
		return string(c.B)
	}
}

// f4FullScan is format 1's SandboxedSelect full-scan fast path (contract
// C-47). Format 1's SandboxedSelect runs its statement through the engine's
// execute (SQLiteEngine::tryFastPath), which answers a statement that,
// normalized as its normalizeSQL does (ASCII whitespace runs to one space,
// ASCII lower case), reads `select * from <name>` with no " where " after
// it (trailing spaces and semicolons and one pair of double quotes stripped
// from <name>) from the relation's records with the type's extractor instead
// of through SQLite, when <name> is a type relation with no (encrypted)
// column. Its rows differ from SQLite's (and from QuerySandboxedJSON, which
// format 1 runs without the fast path and format 4 equals) in four ways:
//   - _source is the relation's registered name: the type's for `<TYPE>`
//     (SQLite's view names each row's "<TYPE>@<source>"), the source table's
//     own for `"<TYPE>@<source>"` (as SQLite's);
//   - _data is NULL (SQLite: the record);
//   - a bool column reads true or false (SQLite: 1 or 0);
//   - a uint32 column reads unsigned (SQLite: the value as a signed int32).
//
// _rowid and _offset stay format 4's (C-9). Left alone: format 1 renders
// every integer through a double on every path; its fast path answers a
// `"<TYPE>@<source>"` relation from the type's whole record list (each row
// named <TYPE>@<source>), where format 4 answers the source's records
// (C-48 (a)); format 1 cuts a text at a NUL byte, format 4 keeps it whole
// (C-48 (b)); a NaN in a float column reads NaN there, NULL through SQLite
// (as an absent field does on both).
type f4FullScan struct {
	base  bool            // `<TYPE>`, not `"<TYPE>@<source>"`
	kinds map[string]int8 // the type's root fields: reflection base types
	enc   map[string]bool // root fields with the (encrypted) attribute
}

// f4FullScanOf parses stmt as format 1's fast path does; ok when it takes
// the fast path's shape and names a type with an embedded binary schema.
func f4FullScanOf(stmt string) (f4FullScan, bool) {
	const prefix = "select * from "
	n := format1NormalizeSQL(stmt)
	if !strings.HasPrefix(n, prefix) || strings.Contains(n[len(prefix):], " where ") {
		return f4FullScan{}, false
	}
	name := strings.TrimRight(n[len(prefix):], " ;")
	if len(name) >= 2 && name[0] == '"' && name[len(name)-1] == '"' {
		name = name[1 : len(name)-1]
	}
	typ, _, shadow := strings.Cut(name, "@")
	fields, ok := format2.RootFields(typ)
	if !ok {
		return f4FullScan{}, false
	}
	scan := f4FullScan{base: !shadow, kinds: map[string]int8{}, enc: map[string]bool{}}
	for _, f := range fields {
		scan.kinds[f.Name] = f.BaseType
		if f.Encrypted {
			scan.enc[f.Name] = true
		}
	}
	return scan, true
}

// format1NormalizeSQL is flatsql's normalizeSQL (sqlite_engine.cpp): ASCII
// whitespace runs become one space (none leading or trailing), ASCII letters
// lower case.
func format1NormalizeSQL(sql string) string {
	out := make([]byte, 0, len(sql))
	space := true
	for i := 0; i < len(sql); i++ {
		c := sql[i]
		switch c {
		case ' ', '\t', '\n', '\v', '\f', '\r':
			if !space && len(out) > 0 {
				out = append(out, ' ')
				space = true
			}
		default:
			if 'A' <= c && c <= 'Z' {
				c += 'a' - 'A'
			}
			out = append(out, c)
			space = false
		}
	}
	if len(out) > 0 && out[len(out)-1] == ' ' {
		out = out[:len(out)-1]
	}
	return string(out)
}

// renderer is how a result's cells render: f4SelectCell, or, when the
// statement took the fast path's shape and the result is a type relation's
// (format 1's meta columns last, no (encrypted) column), the fast path's.
func (s f4FullScan) renderer(names []string, fast bool) func(i int, c format2.Cell) string {
	plain := func(_ int, c format2.Cell) string { return f4SelectCell(c) }
	if !fast || len(names) < 4 || strings.Join(names[len(names)-4:], ",") != "_source,_rowid,_offset,_data" {
		return plain
	}
	for _, n := range names {
		if s.enc[n] {
			return plain
		}
	}
	src, data := len(names)-4, len(names)-1
	return func(i int, c format2.Cell) string {
		switch {
		case i == data:
			return ""
		case i == src && s.base && c.Type == format2.CellText:
			typ, _, _ := strings.Cut(string(c.B), "@")
			return typ
		case i >= src:
			return f4SelectCell(c)
		}
		switch k := s.kinds[names[i]]; {
		case k == format2.BaseBool && c.Type == format2.CellInt:
			return strconv.FormatBool(c.I != 0)
		case k == format2.BaseUInt && c.Type == format2.CellInt && c.I < 0:
			return strconv.FormatInt(c.I+1<<32, 10)
		}
		return f4SelectCell(c)
	}
}

// PublicQuerySurface is the engine's SQL surface (SURFACE: the relations,
// their columns and placeholder columns, as format 1 lists them), each with
// the records it serves: its type's or source's records, at most its A18
// bound.
func (b format4Backend) PublicQuerySurface() ([]QuerySurfaceTable, error) {
	if err := b.closed(); err != nil {
		return nil, err
	}
	rels, err := b.d.api().Surface(b.d.ctx)
	if err != nil {
		return nil, err
	}
	types, err := b.f4TypeSummaries()
	if err != nil {
		return nil, err
	}
	lanes, err := b.f4Lanes("")
	if err != nil {
		return nil, err
	}
	sources := map[[2]string]int64{}
	for _, l := range lanes {
		if l.Records > 0 {
			sources[[2]string{l.Type, l.Source}] += l.Records
		}
	}
	surface := make([]QuerySurfaceTable, 0, len(rels))
	for _, r := range rels {
		typ, _, _ := strings.Cut(r.Name, "@")
		records := types[typ].Records
		if r.Source != "" {
			records = sources[[2]string{typ, r.Source}]
		}
		if r.Bound > 0 && records > r.Bound {
			records = r.Bound
		}
		surface = append(surface, QuerySurfaceTable{Name: r.Name, Kind: r.Kind, Source: r.Source, Columns: r.Columns,
			PlaceholderColumns: r.Placeholder, Records: records})
	}
	return surface, nil
}

// SandboxCellKind is a typed sandbox cell's SQLite storage class.
type SandboxCellKind uint8

const (
	SandboxNull SandboxCellKind = iota
	SandboxInt
	SandboxReal
	SandboxText
	SandboxBlob
)

// SandboxCell is one typed cell: Int, Real, or Bytes (Text and Blob).
type SandboxCell struct {
	Kind  SandboxCellKind
	Int   int64
	Real  float64
	Bytes []byte
}

// SandboxRows is one sandboxed SELECT as typed rows. A BLOB keeps its bytes;
// nothing is rendered as JSON or text. Truncated marks a row or byte cap hit.
type SandboxRows struct {
	Columns   []string
	Rows      [][]SandboxCell
	Truncated bool
}

func sandboxCellOf(c format2.Cell) SandboxCell {
	switch c.Type {
	case format2.CellInt:
		return SandboxCell{Kind: SandboxInt, Int: c.I}
	case format2.CellReal:
		return SandboxCell{Kind: SandboxReal, Real: c.F}
	case format2.CellText:
		return SandboxCell{Kind: SandboxText, Bytes: bytes.Clone(c.B)}
	case format2.CellBlob:
		return SandboxCell{Kind: SandboxBlob, Bytes: bytes.Clone(c.B)}
	default:
		return SandboxCell{Kind: SandboxNull}
	}
}

// sandboxRowCollector keeps rows up to the caps; more rows or bytes mark the
// answer truncated and stop the read.
type sandboxRowCollector struct {
	out             SandboxRows
	maxRows         int
	maxBytes, bytes uint64
}

var errSandboxRowsFull = errors.New("sandbox rows: caps reached")

func (c *sandboxRowCollector) add(row []format2.Cell) error {
	if len(c.out.Rows) >= c.maxRows {
		c.out.Truncated = true
		return errSandboxRowsFull
	}
	cells := make([]SandboxCell, len(row))
	for i, cell := range row {
		cells[i] = sandboxCellOf(cell)
		c.bytes += uint64(len(cells[i].Bytes)) + 8
	}
	if c.bytes > c.maxBytes {
		c.out.Truncated = true
		return errSandboxRowsFull
	}
	c.out.Rows = append(c.out.Rows, cells)
	return nil
}

// QuerySandboxedRows runs one untrusted read-only SELECT on the sandbox path
// and answers typed rows. caps.MaxRows (default 1000) and caps.MaxBytes
// (default 4 MiB) truncate; caps.Timeout (default 5 s) bounds the statement.
func (s *FlatSQLStore) QuerySandboxedRows(sql string, caps flatsqlrt.SandboxCaps, params ...interface{}) (*SandboxRows, error) {
	return s.querySandboxedRows(nil, sql, caps, params...)
}

// querySandboxedRows is QuerySandboxedRows with the caller's own reader keys:
// records encrypted for one of them read as if they were in the clear.
func (s *FlatSQLStore) querySandboxedRows(readerKeys [][]byte, sql string, caps flatsqlrt.SandboxCaps, params ...interface{}) (*SandboxRows, error) {
	if err := s.checkSandboxedSQLPrivate(sql, params...); err != nil {
		return nil, err
	}
	if caps.MaxRows == 0 || caps.MaxRows > 1000 {
		caps.MaxRows = 1000
	}
	if caps.MaxBytes == 0 {
		caps.MaxBytes = 4 << 20
	}
	if caps.Timeout <= 0 {
		caps.Timeout = 5 * time.Second
	}
	col := &sandboxRowCollector{maxRows: int(caps.MaxRows), maxBytes: caps.MaxBytes}
	col.out.Columns = []string{}
	switch b := s.rb.(type) {
	case format4Backend:
		if err := b.closed(); err != nil {
			return nil, err
		}
		// The collector enforces the byte cap by truncation, not rejection.
		ctx, cancel, req, err := b.f4SandboxRequest(sql, flatsqlrt.SandboxCaps{MaxRows: caps.MaxRows, Timeout: caps.Timeout}, params)
		if err != nil {
			return nil, err
		}
		defer cancel()
		req.ReaderKeys = readerKeys
		var dec format4.QRPDecoder
		dec.OnRow = col.add
		_, err = b.d.api().SQL(ctx, req, func(chunk []byte) error { return dec.Feed(chunk) })
		if err == nil {
			err = dec.Finish()
		}
		if dec.Names != nil {
			col.out.Columns = dec.Names
		}
		if err != nil && !errors.Is(err, errSandboxRowsFull) {
			return nil, b.f4SandboxErr(err)
		}
	case format2Backend:
		if err := s.f2Closed(); err != nil {
			return nil, err
		}
		ctx, cancel, req, err := f2SandboxRequest(s.f2ctx(), sql, flatsqlrt.SandboxCaps{MaxRows: caps.MaxRows, Timeout: caps.Timeout}, params)
		if err != nil {
			return nil, err
		}
		defer cancel()
		res, err := s.ps.SandboxQuery(ctx, req)
		if err != nil {
			return nil, f2SandboxError(err)
		}
		if res.Names != nil {
			col.out.Columns = res.Names
		}
		for _, row := range res.Rows {
			if col.add(row) != nil {
				break
			}
		}
	default:
		if err := s.legacySandboxRows(sql, caps, col, params); err != nil {
			return nil, err
		}
	}
	return &col.out, nil
}

// legacySandboxRows is QuerySandboxedRows on a format 1 store: the
// statement passes SandboxedSelect's checks, then runs read-locked under the
// timeout.
func (s *FlatSQLStore) legacySandboxRows(sql string, caps flatsqlrt.SandboxCaps, col *sandboxRowCollector, params []interface{}) error {
	stmt := strings.TrimSuffix(strings.TrimSpace(sql), ";")
	upper := strings.ToUpper(stmt)
	switch {
	case stmt == "":
		return &flatsqlrt.SandboxError{Code: flatsqlrt.SandboxCodeEmptyStatement, Message: "sandbox: empty statement"}
	case strings.Contains(stmt, ";"):
		return &flatsqlrt.SandboxError{Code: flatsqlrt.SandboxCodeMultiStatement, Message: "sandbox: one statement only"}
	case !strings.HasPrefix(upper, "SELECT") && !strings.HasPrefix(upper, "WITH"):
		return &flatsqlrt.SandboxError{Code: flatsqlrt.SandboxCodeNotSelect, Message: "sandbox: SELECT statements only"}
	}
	if m := sandboxForbidden.FindString(stmt); m != "" {
		return &flatsqlrt.SandboxError{Code: flatsqlrt.SandboxCodeNotAuthorized, Message: fmt.Sprintf("sandbox: %q is not allowed", strings.ToLower(m))}
	}
	if s.db == nil {
		return errors.New("sandboxed select: store is not open")
	}
	ctx, cancel := context.WithTimeout(context.Background(), caps.Timeout)
	defer cancel()
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.QueryContext(ctx, stmt, params...)
	if err != nil {
		return fmt.Errorf("sandboxed select: %w", err)
	}
	defer rows.Close()
	names, err := rows.Columns()
	if err != nil {
		return fmt.Errorf("sandboxed select: columns: %w", err)
	}
	col.out.Columns = names
	values := make([]any, len(names))
	ptrs := make([]any, len(names))
	for i := range values {
		ptrs[i] = &values[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return fmt.Errorf("sandboxed select: scan: %w", err)
		}
		row := make([]format2.Cell, len(values))
		for i, v := range values {
			switch t := v.(type) {
			case nil:
				row[i] = format2.Null()
			case int64:
				row[i] = format2.Int(t)
			case float64:
				row[i] = format2.Real(t)
			case bool:
				row[i] = format2.Int(map[bool]int64{true: 1}[t])
			case string:
				row[i] = format2.Text(t)
			case []byte:
				row[i] = format2.Blob(t)
			default:
				row[i] = format2.Text(fmt.Sprint(t))
			}
		}
		if col.add(row) != nil {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("sandboxed select: %w", err)
	}
	return nil
}
