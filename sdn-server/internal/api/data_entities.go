package api

// Keyed read of canonical entity records ($EPM Organization profiles) and
// their linked records ($SIT sites via SITParty.ORGANIZATION_ID, child $EPMs
// via PARENT_ORGANIZATION_ID), stack #3229.
//
// Pure generic SDS FlatBuffer connector — zero application-specific domain
// logic and zero JSON:
//
//	GET /api/v1/data/entities[?q=<prefix>&limit=<N>&provider_id=<p>&source_name=<s>]
//	    One $QRP{KIND=Page} frame carrying compact entity metadata rows
//	    (organization_id, cid, dn, legal_name, alternate_names, website,
//	    parent_organization_id, organization_status, provider_id, source_name)
//	    with ZERO logo/photo bytes so prefix typeahead never downloads logos.
//
//	GET /api/v1/data/entities/{organization_id}[?provider_id=<p>&source_name=<s>]
//	    Verbatim $EPM FlatBuffer record (application/x-flatbuffers) for one
//	    entity by ORGANIZATION_ID — full record including PHOTO logo bytes,
//	    served via O(1) index lookup + single keyed GetRawRecord(cid).
//
//	GET /api/v1/data/entities/{organization_id}/records[?schema=SIT.fbs&limit=<N>&provider_id=<p>&source_name=<s>]
//	    Standard SDN $QRP stream ([$QRP{KIND=Page}][N verbatim record frames])
//	    of records linked to organization_id (default SIT.fbs via
//	    SIT.PARTIES[].ORGANIZATION_ID; also EPM.fbs via PARENT_ORGANIZATION_ID),
//	    served via O(1) inverted key index + keyed CID hydration.
//
// Privacy:
//   - EPM.fbs: when configured private (storage.private_schemas), ONLY lanes
//     authorized by storage.public_epm_providers are read; in ALL modes ONLY
//     records whose FlatBuffer parses with ENTITY_TYPE == Organization and a
//     non-empty ORGANIZATION_ID are ever indexed or served. Account, User,
//     Node, and signup EPMs are never exposed.
//   - Linked schemas (e.g. SIT.fbs): refused with 404 if configured private.
//   - GET/HEAD are on the anonymous public read surface (isPublicReadAPIPath)
//     so signed-out browser cards, search bars, and AI lookups use one path.

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	standardsEPM "github.com/DigitalArsenal/spacedatastandards.org/lib/go/EPM"
	standardsSIT "github.com/DigitalArsenal/spacedatastandards.org/lib/go/SIT"
	flatbuffers "github.com/google/flatbuffers/go"

	"github.com/spacedatanetwork/sdn-server/internal/config"
	epmservice "github.com/spacedatanetwork/sdn-server/internal/epm"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
)

const (
	entitiesRoutePrefix   = "/api/v1/data/entities"
	entitiesDefaultLimit  = 50
	entitiesMaxLimit      = 500
	entitiesLinkedMax     = 2000
	entitiesScanPageSize  = 2000
	entitiesCacheControl  = "public, max-age=300"
	entityOrgIDHeader     = "X-SDN-Organization-ID"
	entityAliasSeparator  = ", "
)

type entityIndexEntry struct {
	orgID        string
	orgIDLower   string
	cid          string
	dn           string
	dnLower      string
	legalName    string
	legalLower   string
	aliases      []string
	aliasesLower []string
	aliasesText  string
	website      string
	parentOrgID  string
	parentLower  string
	status       string
	providerID   string
	sourceName   string
	timestamp    time.Time
	rowID        int64
}

type linkedRecordRef struct {
	cid        string
	providerID string
	sourceName string
	rowID      int64
}

type entitySnapshotStamp struct {
	key string
}

type entityEPMSnapshot struct {
	stamp   entitySnapshotStamp
	entries []entityIndexEntry
	// byOrgID maps lowercase organization_id to indices in entries (sorted
	// newest first by timestamp desc, rowID desc).
	byOrgID map[string][]int
	// childrenByParent maps lowercase parent_organization_id to indices in entries.
	childrenByParent map[string][]int
}

type entitySITSnapshot struct {
	stamp entitySnapshotStamp
	// byOrgID maps lowercase organization_id to linked SIT record refs.
	byOrgID map[string][]linkedRecordRef
}

type entityIndexState struct {
	mu  sync.Mutex
	epm *entityEPMSnapshot
	sit *entitySITSnapshot
}

// SetStoragePrivacy configures storage.private_schemas and
// storage.public_epm_providers for the keyed entity read surface.
func (h *DataQueryHandler) SetStoragePrivacy(cfg config.StorageConfig) {
	if h == nil {
		return
	}
	h.privacy = cfg
	h.hasPrivacy = true
}

func (h *DataQueryHandler) handleEntities(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		WriteErrorFrame(w, http.StatusMethodNotAllowed, "method_not_allowed", "entities takes GET or HEAD", 0)
		return
	}
	if !h.ensureStore(w) {
		return
	}

	rawPath := r.URL.Path
	if rawPath == entitiesRoutePrefix || rawPath == entitiesRoutePrefix+"/" {
		h.handleEntitiesSearch(w, r)
		return
	}
	suffix := strings.TrimPrefix(rawPath, entitiesRoutePrefix+"/")
	parts := strings.Split(suffix, "/")
	if len(parts) == 1 && strings.TrimSpace(parts[0]) != "" {
		orgID, err := url.PathUnescape(parts[0])
		if err != nil || strings.TrimSpace(orgID) == "" {
			WriteErrorFrame(w, http.StatusBadRequest, "bad_request", "invalid organization_id", 0)
			return
		}
		h.handleEntityByID(w, r, strings.TrimSpace(orgID))
		return
	}
	if len(parts) == 2 && strings.TrimSpace(parts[0]) != "" && parts[1] == "records" {
		orgID, err := url.PathUnescape(parts[0])
		if err != nil || strings.TrimSpace(orgID) == "" {
			WriteErrorFrame(w, http.StatusBadRequest, "bad_request", "invalid organization_id", 0)
			return
		}
		h.handleEntityLinkedRecords(w, r, strings.TrimSpace(orgID))
		return
	}
	WriteErrorFrame(w, http.StatusNotFound, "not_found", "unknown entities path", 0)
}

func (h *DataQueryHandler) handleEntitiesSearch(w http.ResponseWriter, r *http.Request) {
	snap, err := h.loadEPMSnapshot(r.Context())
	if err != nil {
		writeDataReadError(w, err)
		return
	}
	q := r.URL.Query()
	prefix := strings.ToLower(strings.TrimSpace(firstNonEmptyDataString(q.Get("q"), q.Get("prefix"), q.Get("search"))))
	providerFilter := strings.TrimSpace(firstNonEmptyDataString(q.Get("provider_id"), q.Get("providerId")))
	sourceFilter := strings.TrimSpace(firstNonEmptyDataString(q.Get("source_name"), q.Get("sourceName")))
	limit := parsePositiveIntParam(q.Get("limit"), entitiesDefaultLimit)
	if limit > entitiesMaxLimit {
		limit = entitiesMaxLimit
	}

	type rankedMatch struct {
		rank  int
		entry entityIndexEntry
	}
	// Deduplicate by canonical lowercase organization_id (newest entry wins)
	// within the requested provider/source scope.
	seenOrg := make(map[string]bool)
	matches := make([]rankedMatch, 0, min(len(snap.entries), limit))
	for _, entry := range snap.entries {
		if providerFilter != "" && entry.providerID != providerFilter {
			continue
		}
		if sourceFilter != "" && entry.sourceName != sourceFilter {
			continue
		}
		if seenOrg[entry.orgIDLower] {
			continue
		}
		rank := matchEntityPrefix(entry, prefix)
		if rank < 0 {
			continue
		}
		seenOrg[entry.orgIDLower] = true
		matches = append(matches, rankedMatch{rank: rank, entry: entry})
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].rank != matches[j].rank {
			return matches[i].rank < matches[j].rank
		}
		if matches[i].entry.dnLower != matches[j].entry.dnLower {
			return matches[i].entry.dnLower < matches[j].entry.dnLower
		}
		if matches[i].entry.legalLower != matches[j].entry.legalLower {
			return matches[i].entry.legalLower < matches[j].entry.legalLower
		}
		return matches[i].entry.orgIDLower < matches[j].entry.orgIDLower
	})

	total := len(matches)
	if len(matches) > limit {
		matches = matches[:limit]
	}

	sum := sha256.New()
	sum.Write([]byte("entities\x00" + prefix + "\x00" + providerFilter + "\x00" + sourceFilter + "\x00" + strconv.Itoa(limit)))
	rows := make([][]QRPCell, 0, len(matches))
	for _, m := range matches {
		e := m.entry
		sum.Write([]byte("\x00" + e.orgID + "\x00" + e.cid))
		rows = append(rows, []QRPCell{
			{IsText: true, Text: e.orgID},
			{IsText: true, Text: e.cid},
			{IsText: true, Text: e.dn},
			{IsText: true, Text: e.legalName},
			{IsText: true, Text: e.aliasesText},
			{IsText: true, Text: e.website},
			{IsText: true, Text: e.parentOrgID},
			{IsText: true, Text: e.status},
			{IsText: true, Text: e.providerID},
			{IsText: true, Text: e.sourceName},
		})
	}
	etag := `"` + hex.EncodeToString(sum.Sum(nil)[:16]) + `"`
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", entitiesCacheControl)
	w.Header().Set("Access-Control-Expose-Headers", "ETag, X-SDN-Schema")
	if ifNoneMatchEquals(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	frame := BuildQRP(QRPFields{
		Kind:          QRPKindPage,
		Status:        QRPStatusOk,
		SchemaName:    "EPM.fbs",
		Search:        prefix,
		Limit:         uint32(limit),
		RecordCount:   uint32(len(rows)),
		TotalCount:    uint64(total),
		GeneratedAtMs: time.Now().UnixMilli(),
		Columns: []QRPColumnField{
			{Name: "organization_id", Type: colString},
			{Name: "cid", Type: colString},
			{Name: "dn", Type: colString},
			{Name: "legal_name", Type: colString},
			{Name: "alternate_names", Type: colString},
			{Name: "website", Type: colString},
			{Name: "parent_organization_id", Type: colString},
			{Name: "organization_status", Type: colString},
			{Name: "provider_id", Type: colString},
			{Name: "source_name", Type: colString},
		},
		Rows: rows,
	})
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Type", StreamContentType)
		w.Header().Set(StreamSchemaHeader, "EPM.fbs")
		w.WriteHeader(http.StatusOK)
		return
	}
	WriteFrameStream(w, http.StatusOK, [][]byte{frame}, map[string]string{
		StreamSchemaHeader: "EPM.fbs",
	})
}

func (h *DataQueryHandler) handleEntityByID(w http.ResponseWriter, r *http.Request, orgID string) {
	snap, err := h.loadEPMSnapshot(r.Context())
	if err != nil {
		writeDataReadError(w, err)
		return
	}
	q := r.URL.Query()
	providerFilter := strings.TrimSpace(firstNonEmptyDataString(q.Get("provider_id"), q.Get("providerId")))
	sourceFilter := strings.TrimSpace(firstNonEmptyDataString(q.Get("source_name"), q.Get("sourceName")))

	idxs := snap.byOrgID[strings.ToLower(orgID)]
	var chosen *entityIndexEntry
	for _, idx := range idxs {
		e := &snap.entries[idx]
		if providerFilter != "" && e.providerID != providerFilter {
			continue
		}
		if sourceFilter != "" && e.sourceName != sourceFilter {
			continue
		}
		chosen = e
		break
	}
	if chosen == nil {
		WriteErrorFrame(w, http.StatusNotFound, "not_found", "organization entity not found", 0)
		return
	}

	etag := `"` + chosen.cid + `"`
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", entitiesCacheControl)
	w.Header().Set("X-SDN-Schema", "EPM.fbs")
	w.Header().Set("X-SDN-Record-ID", chosen.cid)
	w.Header().Set(entityOrgIDHeader, chosen.orgID)
	w.Header().Set("Access-Control-Expose-Headers", "X-SDN-Schema, X-SDN-Record-ID, X-SDN-Organization-ID, ETag")
	if ifNoneMatchEquals(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	record, err := h.store.GetRawRecord("EPM.fbs", chosen.cid)
	if err != nil || record == nil {
		WriteErrorFrame(w, http.StatusNotFound, "not_found", "organization entity record not found", 0)
		return
	}
	// Defense in depth: verify the fetched bytes are still an Organization $EPM.
	if err := organizationEPM(record.Data); err != nil {
		WriteErrorFrame(w, http.StatusNotFound, "not_found", "organization entity not found", 0)
		return
	}
	payload, ok := stripOptionalSizePrefix(record.Data, "$EPM")
	if !ok {
		WriteErrorFrame(w, http.StatusNotFound, "not_found", "organization entity not found", 0)
		return
	}
	w.Header().Set("Content-Type", "application/x-flatbuffers")
	w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(payload)
	}
}

func (h *DataQueryHandler) handleEntityLinkedRecords(w http.ResponseWriter, r *http.Request, orgID string) {
	q := r.URL.Query()
	schema := normalizeRecordIndexSchema(firstNonEmptyDataString(q.Get("schema"), q.Get("schema_name"), q.Get("schemaName")))
	if schema == "" {
		schema = "SIT.fbs"
	}
	providerFilter := strings.TrimSpace(firstNonEmptyDataString(q.Get("provider_id"), q.Get("providerId")))
	sourceFilter := strings.TrimSpace(firstNonEmptyDataString(q.Get("source_name"), q.Get("sourceName")))
	limit := parsePositiveIntParam(q.Get("limit"), entitiesLinkedMax)
	if limit > entitiesLinkedMax {
		limit = entitiesLinkedMax
	}

	orgLower := strings.ToLower(orgID)
	var refs []linkedRecordRef
	var fileIdentifier string

	switch schema {
	case "SIT.fbs":
		if h.store.IsPrivateSchema("SIT.fbs") {
			WriteErrorFrame(w, http.StatusNotFound, "not_found", "schema not found", 0)
			return
		}
		fileIdentifier = "$SIT"
		snap, err := h.loadSITSnapshot(r.Context())
		if err != nil {
			writeDataReadError(w, err)
			return
		}
		for _, ref := range snap.byOrgID[orgLower] {
			if providerFilter != "" && ref.providerID != providerFilter {
				continue
			}
			if sourceFilter != "" && ref.sourceName != sourceFilter {
				continue
			}
			refs = append(refs, ref)
		}
	case "EPM.fbs":
		fileIdentifier = "$EPM"
		snap, err := h.loadEPMSnapshot(r.Context())
		if err != nil {
			writeDataReadError(w, err)
			return
		}
		seenChild := make(map[string]bool)
		for _, idx := range snap.childrenByParent[orgLower] {
			e := snap.entries[idx]
			if providerFilter != "" && e.providerID != providerFilter {
				continue
			}
			if sourceFilter != "" && e.sourceName != sourceFilter {
				continue
			}
			if seenChild[e.orgIDLower] {
				continue
			}
			seenChild[e.orgIDLower] = true
			refs = append(refs, linkedRecordRef{
				cid:        e.cid,
				providerID: e.providerID,
				sourceName: e.sourceName,
				rowID:      e.rowID,
			})
		}
	default:
		if h.store.IsPrivateSchema(schema) {
			WriteErrorFrame(w, http.StatusNotFound, "not_found", "schema not found", 0)
			return
		}
		WriteErrorFrame(w, http.StatusBadRequest, "bad_request", "linked entity records support SIT.fbs or EPM.fbs", 0)
		return
	}

	total := len(refs)
	if len(refs) > limit {
		refs = refs[:limit]
	}

	sum := sha256.New()
	sum.Write([]byte("entity-records\x00" + schema + "\x00" + orgLower + "\x00" + providerFilter + "\x00" + sourceFilter))
	for _, ref := range refs {
		sum.Write([]byte("\x00" + ref.cid))
	}
	etag := `"` + hex.EncodeToString(sum.Sum(nil)[:16]) + `"`
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", entitiesCacheControl)
	w.Header().Set("Content-Type", StreamContentType)
	w.Header().Set(StreamSchemaHeader, schema)
	w.Header().Set(entityOrgIDHeader, orgID)
	w.Header().Set("Access-Control-Expose-Headers", "X-SDN-Schema, X-SDN-Organization-ID, ETag")
	if ifNoneMatchEquals(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}

	records := make([]*storage.Record, 0, len(refs))
	for _, ref := range refs {
		rec, err := h.store.GetRawRecord(schema, ref.cid)
		if err != nil || rec == nil {
			continue
		}
		if schema == "EPM.fbs" && organizationEPM(rec.Data) != nil {
			continue
		}
		records = append(records, rec)
	}
	w.WriteHeader(http.StatusOK)
	out := bufio.NewWriterSize(w, scanWriteBuffer)
	defer out.Flush()
	generated := time.Now().UnixMilli()
	if len(records) == 0 {
		_, _ = out.Write(buildRunHeader(runHeader{
			schemaName:     schema,
			fileIdentifier: fileIdentifier,
			search:         orgID,
			page:           1,
			limit:          uint32(limit),
			recordCount:    0,
			totalCount:     uint64(total),
			generatedAtMs:  generated,
		}))
		return
	}
	for start := 0; start < len(records); {
		lane := laneOf(records[start])
		end := start + 1
		for end < len(records) && laneOf(records[end]) == lane {
			end++
		}
		if _, err := out.Write(buildRunHeader(runHeader{
			lane:           lane,
			schemaName:     schema,
			fileIdentifier: fileIdentifier,
			search:         orgID,
			page:           1,
			limit:          uint32(limit),
			recordCount:    uint32(end - start),
			totalCount:     uint64(total),
			generatedAtMs:  generated,
		})); err != nil {
			return
		}
		if err := h.store.WriteRawRecordFrames(out, records[start:end]); err != nil {
			return
		}
		start = end
	}
}

// allowedPublicEPMProviders returns the providers whose EPM.fbs lanes are
// admitted to the keyed entity surface. When EPM.fbs is private and no
// public_epm_providers are configured, allowed is false (fail-closed).
func (h *DataQueryHandler) allowedPublicEPMProviders() (providers []string, restrict bool, allowed bool) {
	if !h.store.IsPrivateSchema("EPM.fbs") {
		return nil, false, true
	}
	if !h.hasPrivacy {
		return nil, true, false
	}
	seen := map[string]bool{}
	for _, raw := range h.privacy.PublicEPMProviders {
		p := strings.TrimSpace(raw)
		if p != "" && !seen[p] && h.privacy.IsPublicOrganizationEPMLane("EPM.fbs", p) {
			seen[p] = true
			providers = append(providers, p)
		}
	}
	sort.Strings(providers)
	return providers, true, len(providers) > 0
}

func (h *DataQueryHandler) epmSnapshotStamp(providers []string, restrict bool) (entitySnapshotStamp, error) {
	var b strings.Builder
	writeHead := func(prefix string, count int64, head storage.RawRecordHead) {
		b.WriteString(prefix)
		b.WriteByte(':')
		b.WriteString(strconv.FormatInt(count, 10))
		b.WriteByte('|')
		b.WriteString(strconv.FormatInt(head.TotalBytes, 10))
		b.WriteByte('|')
		b.WriteString(strconv.FormatInt(head.MaxRowID, 10))
		b.WriteByte('|')
		b.WriteString(strconv.FormatInt(head.MaxRecordTimestampUnix, 10))
		b.WriteByte('|')
		b.WriteString(strconv.FormatInt(head.MaxSourceUpdatedAtUnix, 10))
		b.WriteByte(';')
	}
	if !restrict {
		count, head, err := h.store.RawRecordSnapshot(storage.RawRecordQuery{SchemaName: "EPM.fbs"})
		if err != nil {
			return entitySnapshotStamp{}, err
		}
		writeHead("all", count, head)
		return entitySnapshotStamp{key: b.String()}, nil
	}
	for _, p := range providers {
		count, head, err := h.store.RawRecordSnapshot(storage.RawRecordQuery{SchemaName: "EPM.fbs", ProviderID: p})
		if err != nil {
			return entitySnapshotStamp{}, err
		}
		writeHead(p, count, head)
	}
	return entitySnapshotStamp{key: b.String()}, nil
}

func (h *DataQueryHandler) loadEPMSnapshot(ctx context.Context) (*entityEPMSnapshot, error) {
	providers, restrict, allowed := h.allowedPublicEPMProviders()
	if !allowed {
		return &entityEPMSnapshot{
			byOrgID:          map[string][]int{},
			childrenByParent: map[string][]int{},
		}, nil
	}
	stamp, err := h.epmSnapshotStamp(providers, restrict)
	if err != nil {
		return nil, err
	}
	h.entities.mu.Lock()
	if h.entities.epm != nil && h.entities.epm.stamp == stamp {
		snap := h.entities.epm
		h.entities.mu.Unlock()
		return snap, nil
	}
	h.entities.mu.Unlock()

	var rawRecords []*storage.Record
	scanScope := func(provider string) error {
		for offset := 0; ; offset += entitiesScanPageSize {
			if err := ctx.Err(); err != nil {
				return err
			}
			page, err := h.store.QueryRawRecords(storage.RawRecordQuery{
				SchemaName: "EPM.fbs",
				ProviderID: provider,
				Limit:      entitiesScanPageSize,
				Offset:     offset,
			})
			if err != nil {
				return err
			}
			rawRecords = append(rawRecords, page...)
			if len(page) < entitiesScanPageSize {
				break
			}
		}
		return nil
	}
	if !restrict {
		if err := scanScope(""); err != nil {
			return nil, err
		}
	} else {
		for _, p := range providers {
			if err := scanScope(p); err != nil {
				return nil, err
			}
		}
	}

	// Keep the newest record per (orgIDLower, providerID, sourceName).
	type entryKey struct{ orgIDLower, providerID, sourceName string }
	bestByKey := make(map[entryKey]entityIndexEntry)
	for _, rec := range rawRecords {
		if rec == nil || len(rec.Data) == 0 {
			continue
		}
		entry, ok := parseOrganizationEPMEntry(rec)
		if !ok {
			continue
		}
		key := entryKey{entry.orgIDLower, entry.providerID, entry.sourceName}
		if prev, exists := bestByKey[key]; exists {
			if !entryNewerThan(entry, prev) {
				continue
			}
		}
		bestByKey[key] = entry
	}
	entries := make([]entityIndexEntry, 0, len(bestByKey))
	for _, e := range bestByKey {
		entries = append(entries, e)
	}
	// Order newest first so the first entry matching an orgID is authoritative.
	sort.Slice(entries, func(i, j int) bool {
		if !entries[i].timestamp.Equal(entries[j].timestamp) {
			return entries[i].timestamp.After(entries[j].timestamp)
		}
		if entries[i].rowID != entries[j].rowID {
			return entries[i].rowID > entries[j].rowID
		}
		if entries[i].orgIDLower != entries[j].orgIDLower {
			return entries[i].orgIDLower < entries[j].orgIDLower
		}
		return entries[i].cid < entries[j].cid
	})
	byOrgID := make(map[string][]int, len(entries))
	childrenByParent := make(map[string][]int)
	for i, e := range entries {
		byOrgID[e.orgIDLower] = append(byOrgID[e.orgIDLower], i)
		if e.parentLower != "" {
			childrenByParent[e.parentLower] = append(childrenByParent[e.parentLower], i)
		}
	}
	snap := &entityEPMSnapshot{
		stamp:            stamp,
		entries:          entries,
		byOrgID:          byOrgID,
		childrenByParent: childrenByParent,
	}
	h.entities.mu.Lock()
	h.entities.epm = snap
	h.entities.mu.Unlock()
	return snap, nil
}

func (h *DataQueryHandler) loadSITSnapshot(ctx context.Context) (*entitySITSnapshot, error) {
	count, head, err := h.store.RawRecordSnapshot(storage.RawRecordQuery{SchemaName: "SIT.fbs"})
	if err != nil {
		return nil, err
	}
	stamp := entitySnapshotStamp{
		key: strconv.FormatInt(count, 10) + "|" +
			strconv.FormatInt(head.TotalBytes, 10) + "|" +
			strconv.FormatInt(head.MaxRowID, 10) + "|" +
			strconv.FormatInt(head.MaxRecordTimestampUnix, 10) + "|" +
			strconv.FormatInt(head.MaxSourceUpdatedAtUnix, 10),
	}
	h.entities.mu.Lock()
	if h.entities.sit != nil && h.entities.sit.stamp == stamp {
		snap := h.entities.sit
		h.entities.mu.Unlock()
		return snap, nil
	}
	h.entities.mu.Unlock()

	byOrgID := make(map[string][]linkedRecordRef)
	seen := make(map[string]map[string]bool) // orgLower -> cid -> true
	for offset := 0; ; offset += entitiesScanPageSize {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		page, err := h.store.QueryRawRecords(storage.RawRecordQuery{
			SchemaName: "SIT.fbs",
			Limit:      entitiesScanPageSize,
			Offset:     offset,
		})
		if err != nil {
			return nil, err
		}
		for _, rec := range page {
			if rec == nil || len(rec.Data) == 0 {
				continue
			}
			orgIDs := extractSITPartyOrgIDs(rec.Data)
			for _, orgID := range orgIDs {
				orgLower := strings.ToLower(orgID)
				if seen[orgLower] == nil {
					seen[orgLower] = map[string]bool{}
				}
				if seen[orgLower][rec.CID] {
					continue
				}
				seen[orgLower][rec.CID] = true
				byOrgID[orgLower] = append(byOrgID[orgLower], linkedRecordRef{
					cid:        rec.CID,
					providerID: rec.SourceTags.ProviderID,
					sourceName: rec.SourceTags.SourceName,
					rowID:      rec.RowID,
				})
			}
		}
		if len(page) < entitiesScanPageSize {
			break
		}
	}
	for orgLower := range byOrgID {
		refs := byOrgID[orgLower]
		sort.Slice(refs, func(i, j int) bool {
			if refs[i].rowID != refs[j].rowID {
				return refs[i].rowID < refs[j].rowID
			}
			return refs[i].cid < refs[j].cid
		})
		byOrgID[orgLower] = refs
	}
	snap := &entitySITSnapshot{stamp: stamp, byOrgID: byOrgID}
	h.entities.mu.Lock()
	h.entities.sit = snap
	h.entities.mu.Unlock()
	return snap, nil
}

func entryNewerThan(a, b entityIndexEntry) bool {
	if !a.timestamp.Equal(b.timestamp) {
		return a.timestamp.After(b.timestamp)
	}
	if a.rowID != b.rowID {
		return a.rowID > b.rowID
	}
	return a.cid > b.cid
}

func stripOptionalSizePrefix(data []byte, ident string) ([]byte, bool) {
	body := data
	if len(body) >= 12 && int(binary.LittleEndian.Uint32(body[:4])) == len(body)-4 && string(body[8:12]) == ident {
		body = body[4:]
	}
	if len(body) < 8 || !flatbuffers.BufferHasIdentifier(body, ident) {
		return nil, false
	}
	return body, true
}

func parseOrganizationEPMEntry(rec *storage.Record) (entry entityIndexEntry, ok bool) {
	body, valid := stripOptionalSizePrefix(rec.Data, "$EPM")
	if !valid {
		return entityIndexEntry{}, false
	}
	defer func() {
		if recover() != nil {
			entry, ok = entityIndexEntry{}, false
		}
	}()
	epm := standardsEPM.GetRootAsEPM(body, 0)
	if epm.ENTITY_TYPE() != epmEntityTypeOrganization {
		return entityIndexEntry{}, false
	}
	orgID := strings.TrimSpace(string(epm.ORGANIZATION_ID()))
	if orgID == "" {
		return entityIndexEntry{}, false
	}
	dn := strings.TrimSpace(string(epm.DN()))
	legal := strings.TrimSpace(string(epm.LEGAL_NAME()))
	website := strings.TrimSpace(string(epm.WEBSITE()))
	parent := strings.TrimSpace(string(epm.PARENT_ORGANIZATION_ID()))
	status := standardsEPM.EnumNamesepmOrganizationStatus[epm.ORGANIZATION_STATUS()]

	nAliases := epm.ALTERNATE_NAMESLength()
	aliases := make([]string, 0, nAliases)
	aliasesLower := make([]string, 0, nAliases)
	aliasBytes := 0
	for i := 0; i < nAliases; i++ {
		// Many entries may name one long string.
		if aliasBytes += len(epm.ALTERNATE_NAMES(i)); aliasBytes > epmservice.MaxEPMExpansion*len(body) {
			return entityIndexEntry{}, false
		}
		if a := strings.TrimSpace(string(epm.ALTERNATE_NAMES(i))); a != "" {
			aliases = append(aliases, a)
			aliasesLower = append(aliasesLower, strings.ToLower(a))
		}
	}
	return entityIndexEntry{
		orgID:        orgID,
		orgIDLower:   strings.ToLower(orgID),
		cid:          rec.CID,
		dn:           dn,
		dnLower:      strings.ToLower(dn),
		legalName:    legal,
		legalLower:   strings.ToLower(legal),
		aliases:      aliases,
		aliasesLower: aliasesLower,
		aliasesText:  strings.Join(aliases, entityAliasSeparator),
		website:      website,
		parentOrgID:  parent,
		parentLower:  strings.ToLower(parent),
		status:       status,
		providerID:   rec.SourceTags.ProviderID,
		sourceName:   rec.SourceTags.SourceName,
		timestamp:    rec.Timestamp,
		rowID:        rec.RowID,
	}, true
}

func extractSITPartyOrgIDs(data []byte) (out []string) {
	body, valid := stripOptionalSizePrefix(data, "$SIT")
	if !valid {
		return nil
	}
	defer func() {
		if recover() != nil {
			out = nil
		}
	}()
	sit := standardsSIT.GetRootAsSIT(body, 0)
	n := sit.PARTIESLength()
	if n == 0 {
		return nil
	}
	var party standardsSIT.SITParty
	for i := 0; i < n; i++ {
		if !sit.PARTIES(&party, i) {
			continue
		}
		if orgID := strings.TrimSpace(string(party.ORGANIZATION_ID())); orgID != "" {
			out = append(out, orgID)
		}
	}
	return out
}

func matchEntityPrefix(e entityIndexEntry, prefix string) int {
	if prefix == "" {
		return 0
	}
	if e.orgIDLower == prefix {
		return 0
	}
	if strings.HasPrefix(e.orgIDLower, prefix) {
		return 1
	}
	if strings.HasPrefix(e.dnLower, prefix) || strings.HasPrefix(e.legalLower, prefix) {
		return 2
	}
	for _, a := range e.aliasesLower {
		if strings.HasPrefix(a, prefix) {
			return 3
		}
	}
	if hasWordPrefix(e.dnLower, prefix) || hasWordPrefix(e.legalLower, prefix) || hasWordPrefix(e.orgIDLower, prefix) {
		return 4
	}
	for _, a := range e.aliasesLower {
		if hasWordPrefix(a, prefix) {
			return 4
		}
	}
	return -1
}

func hasWordPrefix(text, prefix string) bool {
	if text == "" || prefix == "" {
		return false
	}
	atWordStart := true
	for i, r := range text {
		if unicode.IsSpace(r) || r == '-' || r == '_' || r == '/' || r == '.' || r == ',' || r == '(' || r == ')' {
			atWordStart = true
			continue
		}
		if atWordStart {
			if strings.HasPrefix(text[i:], prefix) {
				return true
			}
			atWordStart = false
		}
	}
	return false
}

func ifNoneMatchEquals(headerVal, etag string) bool {
	if strings.TrimSpace(headerVal) == "" {
		return false
	}
	for _, part := range strings.Split(headerVal, ",") {
		tag := strings.TrimSpace(part)
		tag = strings.TrimPrefix(tag, "W/")
		if tag == "*" || tag == etag {
			return true
		}
	}
	return false
}
