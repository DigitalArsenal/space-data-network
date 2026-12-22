package modulert

import (
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	piv "github.com/DigitalArsenal/spacedatastandards.org/lib/go/PIV"
	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/spacedatanetwork/sdn-server/internal/modulert/hostops"
	ingq "github.com/spacedatanetwork/sdn-server/internal/typedfb/ingestrequest"
)

const storageIngestOp = "storage.ingest_with_source"

// StorageIngest carries one batch to the persistence connector. The record
// stream and provider document stay independent of the optional INGQ receipt.
type StorageIngest struct {
	Fields                       map[string]any
	Records, Archive, Provenance []byte
}

// Route the original invocation through the same capability binding as
// every storage operation. Only the selected service unpacks the frames.
func (hb *HostBridge) dispatchTypedIngest(payload []byte) []byte {
	if grant := hostops.Operations[storageIngestOp].Capability; !hb.HasCapability(grant) {
		log.Warnf("capability refused: %s requires the %s capability grant", storageIngestOp, grant)
		return encodeTypedFailure(typedErr("not-authorized", "%s requires the %s capability grant", storageIngestOp, grant))
	}
	handler := hb.capHandlers["storage"]
	if handler == nil {
		return encodeTypedFailure(typedErr("unsupported", "storage ingest service is not configured"))
	}
	reply, err := handler(storageIngestOp, payload)
	if err != nil {
		var he *hostcallError
		if !errors.As(err, &he) {
			err = typedErr(classifyHandlerError(err.Error(), ""), "%s", err)
		}
		log.Warnf("typed hostcall %s failed: %v", storageIngestOp, err)
		return encodeTypedFailure(err)
	}
	if !IsTypedHostcall(reply) || piv.GetRootAsPIV(reply, 0).Response(nil) == nil {
		return encodeTypedFailure(typedErr("failed", "storage ingest service did not return a $PIV response"))
	}
	return reply
}

// AnswerStorageIngest is the service end of the SDK's typed storage call.
// Validate and encode all metadata before any records can reach the store.
func AnswerStorageIngest(payload []byte, store func(StorageIngest) (map[string]any, error)) ([]byte, error) {
	request, err := typedRequest(payload)
	if err != nil {
		return nil, err
	}
	if string(request.MethodId()) != storageIngestOp {
		return nil, typedErr("invalid-params", "expected a %s request", storageIngestOp)
	}
	call, err := decodeTypedCall(request)
	if err != nil {
		return nil, err
	}
	mode := enumName("reconcileKind", call.params["RECONCILE"])
	if _, ok := ingq.EnumValuesreconcileMode[mode]; !ok {
		return nil, typedErr("invalid-params", "unknown reconciliation mode")
	}
	if archive, present := call.raw["archive"]; len(archive) == 0 && (present || call.params["ARCHIVE_NAME"] != nil || call.params["ARCHIVE_SOURCE"] != nil) {
		return nil, typedErr("invalid-params", "archive target requires raw bytes")
	}
	batch := StorageIngest{Fields: make(map[string]any), Records: call.raw["records"], Archive: call.raw["archive"]}
	for field, value := range call.params {
		batch.Fields[strings.ToLower(field)] = value
	}
	batch.Fields["reconcile"] = strings.ToLower(mode)
	// Preserve provenance fields for SourceBatchLicense / $DPM carriage (#2368).
	if prov := call.lists["provenance"]; len(prov) == 1 {
		if v := strings.TrimSpace(str(prov[0]["ETAG"])); v != "" {
			batch.Fields["http_etag"] = v
		}
		if v := strings.TrimSpace(str(prov[0]["LAST_MODIFIED"])); v != "" {
			batch.Fields["http_last_modified"] = v
		}
		if ms := integer(prov[0]["RETRIEVED_MS"]); ms > 0 {
			batch.Fields["retrieved_at"] = time.UnixMilli(ms).UTC().Format(time.RFC3339Nano)
		}
		if v := strings.TrimSpace(str(prov[0]["PARSER_VERSION"])); v != "" {
			batch.Fields["parser_version"] = v
		} else if v := strings.TrimSpace(str(prov[0]["PARSER"])); v != "" {
			batch.Fields["parser_version"] = v
		}
	}
	batch.Provenance, err = ingestReceipt(call, mode)
	if err != nil {
		return nil, err
	}
	result, err := store(batch)
	if err != nil {
		return nil, err
	}
	record := make(map[string]any, len(result))
	for name, value := range result {
		record[strings.ToUpper(name)] = value
	}
	return encodeTypedAnswer(call, &typedAnswer{result: record})
}

// The sidecar records exactly the metadata exposed by HostOps. A parser's
// original INGQ can also carry schema counts and warnings outside this call.
func ingestReceipt(call *typedCall, mode string) ([]byte, error) {
	records, attrs := call.lists["provenance"], call.lists["provenance_attributes"]
	if len(records) > 1 {
		return nil, typedErr("invalid-params", "%s: expected at most one provenance record", storageIngestOp)
	}
	b := flatbuffers.NewBuilder(1024)
	// A missing string has no offset. A present empty string has a real one.
	stringsOf := func(fields map[string]any) (map[string]flatbuffers.UOffsetT, error) {
		out := make(map[string]flatbuffers.UOffsetT)
		for _, name := range sortedKeys(fields) {
			if value, ok := fields[name].(string); ok {
				if !utf8.ValidString(value) {
					return nil, typedErr("invalid-params", "%s: invalid UTF-8 in %s", storageIngestOp, name)
				}
				out[name] = b.CreateString(value)
			}
		}
		return out, nil
	}
	fields, err := stringsOf(call.params)
	if err != nil || len(records) == 0 && len(attrs) == 0 {
		return nil, err
	}
	if fields["SCHEMA"] == 0 {
		return nil, typedErr("invalid-params", "missing schema")
	}
	ingq.SourceTagsStart(b)
	ingq.SourceTagsAddProviderId(b, fields["PROVIDER_ID"])
	ingq.SourceTagsAddSourceName(b, fields["SOURCE_NAME"])
	ingq.SourceTagsAddBatchId(b, fields["BATCH_ID"])
	ingq.SourceTagsAddSourceUrl(b, fields["SOURCE_URL"])
	ingq.SourceTagsAddContentKeyId(b, fields["CONTENT_KEY_ID"])
	ingq.SourceTagsAddSourcePeer(b, fields["SOURCE_PEER"])
	ingq.SourceTagsAddLicense(b, fields["LICENSE"])
	ingq.SourceTagsAddLicenseUrl(b, fields["LICENSE_URL"])
	ingq.SourceTagsAddCitation(b, fields["CITATION"])
	ingq.SourceTagsAddShareAlike(b, call.params["SHARE_ALIKE"] == true)
	tags := ingq.SourceTagsEnd(b)
	var archive, attributes flatbuffers.UOffsetT
	if _, present := call.raw["archive"]; present {
		ingq.ArchiveTargetStart(b)
		ingq.ArchiveTargetAddSource(b, fields["ARCHIVE_SOURCE"])
		ingq.ArchiveTargetAddName(b, fields["ARCHIVE_NAME"])
		archive = ingq.ArchiveTargetEnd(b)
	}
	if len(attrs) > 0 {
		offsets := make([]flatbuffers.UOffsetT, len(attrs))
		for i, attr := range attrs {
			pair, err := stringsOf(attr)
			if err != nil {
				return nil, err
			}
			if pair["NAME"] == 0 {
				return nil, typedErr("invalid-params", "missing provenance attribute name at index %d", i)
			}
			ingq.HeaderStart(b)
			ingq.HeaderAddName(b, pair["NAME"])
			ingq.HeaderAddValue(b, pair["VALUE"])
			offsets[i] = ingq.HeaderEnd(b)
		}
		// Provenance.ATTRIBUTES preserves order and repeated names.
		ingq.ProvenanceStartAttributesVector(b, len(offsets))
		for i := len(offsets) - 1; i >= 0; i-- {
			b.PrependUOffsetT(offsets[i])
		}
		attributes = b.EndVector(len(offsets))
	}
	var p map[string]any
	if len(records) == 1 {
		p = records[0]
	}
	metadata, err := stringsOf(p)
	if err != nil {
		return nil, err
	}
	ingq.ProvenanceStart(b)
	ingq.ProvenanceAddSourceUrl(b, metadata["SOURCE_URL"])
	ingq.ProvenanceAddEtag(b, metadata["ETAG"])
	ingq.ProvenanceAddLastModified(b, metadata["LAST_MODIFIED"])
	ingq.ProvenanceAddContentType(b, metadata["CONTENT_TYPE"])
	ingq.ProvenanceAddParser(b, metadata["PARSER"])
	ingq.ProvenanceAddParserVersion(b, metadata["PARSER_VERSION"])
	ingq.ProvenanceAddSourceSha256(b, metadata["SOURCE_SHA256"])
	ingq.ProvenanceAddNormalizedSha256(b, metadata["NORMALIZED_SHA256"])
	if p != nil {
		ingq.ProvenanceAddHttpStatus(b, p["HTTP_STATUS"].(int32))
		ingq.ProvenanceAddRetrievedMs(b, p["RETRIEVED_MS"].(uint64))
		ingq.ProvenanceAddNormalizedCount(b, p["NORMALIZED_COUNT"].(uint64))
		ingq.ProvenanceAddFromCache(b, p["FROM_CACHE"].(bool))
	}
	ingq.ProvenanceAddAttributes(b, attributes)
	provenance := ingq.ProvenanceEnd(b)
	ingq.IngestRequestStart(b)
	ingq.IngestRequestAddSchema(b, fields["SCHEMA"])
	ingq.IngestRequestAddTags(b, tags)
	ingq.IngestRequestAddReconcile(b, ingq.EnumValuesreconcileMode[mode])
	ingq.IngestRequestAddArchive(b, archive)
	ingq.IngestRequestAddProvenance(b, provenance)
	ingq.FinishIngestRequestBuffer(b, ingq.IngestRequestEnd(b))
	return b.FinishedBytes(), nil
}
