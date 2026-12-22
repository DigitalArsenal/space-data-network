/**
 * Verifier for a dataset publication manifest's own signature ($DPM), complete
 * typed FlatSQL query selection (`DPMQueryBinding`), and signed row window
 * (`DPMRecordWindow`, spacedatastandards.org v1.372.0).
 *
 * The browser/Node half of the Go node's sdn-server internal/storage/manifest.go
 * VerifySignedDatasetPublicationManifest / parseAndVerifyDatasetManifest /
 * ValidateDPMQueryBinding / VerifyDatasetWindowPlan. The chain a consumer walks
 * for one publication:
 *
 *   1. the announcement ($PNM, or the SIGNATURE of its list-published row)
 *      signs the manifest CID and FILE_ID (verifySignedPnm, pnmSignaturePayload);
 *   2. the manifest bytes fetched by that CID re-address to it;
 *   3. the manifest's typed DPMQueryBinding and DPMRecordWindow reconstruct
 *      CANONICAL_QUERY deterministically (non-JSON), match QUERY_SHA256 and
 *      RESULT_SHA256, bind the shard record count to the signed window, and
 *      the manifest's PROVIDER_SIGNATURE signs SHA-256 of the unsigned manifest
 *      rebuilt with every typed field (this module);
 *   4. the shard and index match the CIDs, lengths and hashes the manifest
 *      states, and multi-window plans cover [0, TOTAL_RECORD_COUNT) contiguously
 *      without gaps, overlaps, reordering, or substitutions.
 */

import * as flatbuffers from 'flatbuffers';
import { sha256 } from '@noble/hashes/sha2.js';
import { bytesToHex } from '@noble/hashes/utils.js';
import { CID } from 'multiformats/cid';
import * as rawCodec from 'multiformats/codecs/raw';
import { sha256 as multiformatsSha256 } from 'multiformats/hashes/sha2';
import { DPM } from 'spacedatastandards.org/lib/js/DPM/DPM.js';
import { DPMAsset } from 'spacedatastandards.org/lib/js/DPM/DPMAsset.js';
import { DPMEncryptionBinding } from 'spacedatastandards.org/lib/js/DPM/DPMEncryptionBinding.js';
import { DPMQueryBinding } from 'spacedatastandards.org/lib/js/DPM/DPMQueryBinding.js';
import { DPMRecordWindow } from 'spacedatastandards.org/lib/js/DPM/DPMRecordWindow.js';
import { DPMSourceBatch } from 'spacedatastandards.org/lib/js/DPM/DPMSourceBatch.js';
import { publicationAssetKind } from 'spacedatastandards.org/lib/js/DPM/publicationAssetKind.js';
import { ed25519Verify as verify, initHDWallet } from './crypto/hd-wallet';

/** SDS DPMRecordWindow (spacedatastandards.org v1.372.0). */
export interface DatasetRecordWindow {
  recordOffset: bigint;
  requestedLimit: bigint;
  totalRecordCount: bigint;
}

/** Complete typed FlatSQL selection carried by SDS DPMQueryBinding (v1.372.0). */
export interface DPMQuerySelection {
  schemaNames: string[];
  providerIds: string[];
  sourceNames: string[];
  batchIds: string[];
  windowStart: string;
  windowEnd: string;
  recordWindow?: DatasetRecordWindow;
  publicationCutoff: bigint;
  publicationSourceCutoff: bigint;
  publicationSourceSequences: bigint[];
  epochDay: string;
  hasNoradCatId: boolean;
  noradCatId: number;
  entityId: string;
  objectType: string;
  opsStatusCode: string;
  activePayloads: boolean;
  caReadyResidentSet: boolean;
  allowLargeResultSet: boolean;
  orderByCid: boolean;
}

/** Asset metadata bound under a verified manifest's provider signature. */
export interface DatasetManifestAssetEvidence {
  cid: string;
  fileName: string;
  sha256: string;
  bytes: bigint;
  schemaName: string;
  dataRoot: string;
}

/** What a verified manifest says about itself (Go DatasetPublicationManifestTrustEvidence). */
export interface DatasetManifestEvidence {
  fileId: string;
  signatureType: string;
  providerPeerId: string;
  providerEpmCid: string;
  encrypted: boolean;
  contentKeyId: string;
  policyId: string;
  recordWindow?: DatasetRecordWindow;
  recordCount: bigint;
  querySelection: DPMQuerySelection;
  canonicalQuery: string;
  querySha256: string;
  resultSha256: string;
  canonicalOrder: string;
  shard: DatasetManifestAssetEvidence;
  index: DatasetManifestAssetEvidence;
}

export interface VerifyDatasetManifestOptions {
  /** Require a signed DPMRecordWindow on the manifest (e.g. desktop mission reads). */
  requireRecordWindow?: boolean;
}

export interface VerifyDatasetWindowPlanOptions {
  /** Optional raw shard bytes corresponding 1:1 with each verified window. */
  shards?: readonly Uint8Array[];
}

export interface VerifiedDatasetWindowPlan {
  totalRecordCount: bigint;
  recordCount: bigint;
  windowCount: number;
  querySelection: DPMQuerySelection;
}

/** Go publicationstate.SchemaName: the schema of a `.index.fb` query index. */
const PUBLICATION_STATE_SCHEMA = 'PublicationState.fbs';
const DATASET_CANONICAL_ORDER = 'FlatSQL export order v1';
const LOWER_SHA256_RE = /^[0-9a-f]{64}$/;
const utf8Encoder = new TextEncoder();

interface ManifestAsset {
  kind: string;
  cid: string;
  file: string;
  sha256: string;
  bytes: bigint;
  schema: string;
  dataRoot: string;
}

interface SourceBatch {
  providerId: string;
  sourceName: string;
  sourceUrl: string;
  sourceSha256: string;
  httpEtag: string;
  httpLastModified: string;
  retrievedAt: string;
  parserVersion: string;
  recordCount: bigint;
  license: string;
  licenseUrl: string;
  citation: string;
}

interface AuxiliaryAsset {
  cid: string;
  fileName: string;
  fileId: string;
  dataRoot: string;
  schemaName: string;
  byteSha256: string;
  byteLength: bigint;
}

const str = (value: string | null | undefined): string => value ?? '';
const kindName = (kind: number): string => publicationAssetKind[kind] ?? String(kind);

/** Compare two strings in exact UTF-8 byte order (matching Go sort.Strings). */
function compareUtf8Bytes(a: string, b: string): number {
  const ab = utf8Encoder.encode(a);
  const bb = utf8Encoder.encode(b);
  const n = Math.min(ab.length, bb.length);
  for (let i = 0; i < n; i++) {
    if (ab[i] !== bb[i]) return ab[i] - bb[i];
  }
  return ab.length - bb.length;
}

/** URL query escaping matching Go's net/url.QueryEscape byte-for-byte. */
function urlQueryEscape(value: string): string {
  const bytes = utf8Encoder.encode(value);
  let out = '';
  for (let i = 0; i < bytes.length; i++) {
    const b = bytes[i];
    if (
      (b >= 0x41 && b <= 0x5a) || // A-Z
      (b >= 0x61 && b <= 0x7a) || // a-z
      (b >= 0x30 && b <= 0x39) || // 0-9
      b === 0x2d || // -
      b === 0x5f || // _
      b === 0x2e || // .
      b === 0x7e // ~
    ) {
      out += String.fromCharCode(b);
    } else if (b === 0x20) {
      out += '+';
    } else {
      out += `%${b.toString(16).toUpperCase().padStart(2, '0')}`;
    }
  }
  return out;
}

function canonicalStringSet(values: readonly string[]): string[] {
  const filtered: string[] = [];
  for (const raw of values) {
    const v = raw.trim();
    if (v !== '') filtered.push(v);
  }
  filtered.sort(compareUtf8Bytes);
  const out: string[] = [];
  for (const v of filtered) {
    if (out.length === 0 || out[out.length - 1] !== v) out.push(v);
  }
  return out;
}

/**
 * Deterministic 21-key non-JSON canonical query text matching SDS
 * schema/DPM/main.fbs (v1.372.0) and Go FormatCanonicalDPMQuery byte-for-byte.
 */
export function formatCanonicalDPMQuery(selection: DPMQuerySelection): string {
  const pairs: string[] = [];
  const addStr = (k: string, v: string): void => {
    if (v !== '') pairs.push(`${k}=${urlQueryEscape(v)}`);
  };
  const addBool = (k: string, v: boolean): void => {
    if (v) pairs.push(`${k}=true`);
  };
  const addUint = (k: string, v: bigint | number): void => {
    pairs.push(`${k}=${v.toString(10)}`);
  };
  const addSet = (k: string, values: readonly string[]): void => {
    const norm = canonicalStringSet(values);
    if (norm.length > 0) addStr(k, norm.join(','));
  };

  // Strict ascending ASCII key order (1..21 from schema/DPM/main.fbs):
  addBool('activePayloads', selection.activePayloads);
  addBool('allowLargeResultSet', selection.allowLargeResultSet);
  addSet('batchId', selection.batchIds);
  addBool('caReadyResidentSet', selection.caReadyResidentSet);
  addStr('day', selection.epochDay);
  addStr('entityId', selection.entityId);
  addStr('from', selection.windowStart);
  if (selection.recordWindow) addUint('limit', selection.recordWindow.requestedLimit);
  if (selection.hasNoradCatId) addUint('noradCatId', selection.noradCatId >>> 0);
  addStr('objectType', selection.objectType);
  if (selection.recordWindow) addUint('offset', selection.recordWindow.recordOffset);
  addStr('opsStatusCode', selection.opsStatusCode);
  addBool('orderByCid', selection.orderByCid);
  addSet('providerId', selection.providerIds);
  if (selection.publicationCutoff > 0n) addUint('publicationCutoff', selection.publicationCutoff);
  if (selection.publicationSourceCutoff > 0n) addUint('publicationSourceCutoff', selection.publicationSourceCutoff);
  if (selection.publicationSourceSequences.length > 0) {
    addStr('publicationSourceSequences', selection.publicationSourceSequences.map((s) => s.toString(10)).join(','));
  }
  addSet('schemaName', selection.schemaNames);
  addSet('sourceName', selection.sourceNames);
  addStr('to', selection.windowEnd);
  if (selection.recordWindow) addUint('totalRecordCount', selection.recordWindow.totalRecordCount);

  return pairs.join('&');
}

function readStrictCanonicalStringVector(
  field: string,
  length: number,
  read: (index: number) => string | null | undefined,
): string[] {
  const out: string[] = [];
  for (let i = 0; i < length; i++) {
    const raw = str(read(i));
    const trimmed = raw.trim();
    if (trimmed === '' || trimmed !== raw) {
      throw new Error(`DPM query binding ${field}[${i}] must be a non-empty trimmed string`);
    }
    if (out.length > 0 && compareUtf8Bytes(trimmed, out[out.length - 1]) <= 0) {
      throw new Error(`DPM query binding ${field} must contain strictly sorted unique values`);
    }
    out.push(trimmed);
  }
  return out;
}

/** Extract every typed selection field from a FlatBuffer DPMQueryBinding. */
export function extractDPMQuerySelection(query: DPMQueryBinding): DPMQuerySelection {
  const schemaNames = readStrictCanonicalStringVector('SCHEMA_NAMES', query.schemaNamesLength(), (i) => query.SCHEMA_NAMES(i));
  const providerIds = readStrictCanonicalStringVector('PROVIDER_IDS', query.providerIdsLength(), (i) => query.PROVIDER_IDS(i));
  const sourceNames = readStrictCanonicalStringVector('SOURCE_NAMES', query.sourceNamesLength(), (i) => query.SOURCE_NAMES(i));
  const batchIds = readStrictCanonicalStringVector('BATCH_IDS', query.batchIdsLength(), (i) => query.BATCH_IDS(i));
  const hasNoradCatId = query.HAS_NORAD_CAT_ID();
  const noradCatId = query.NORAD_CAT_ID();
  if (!hasNoradCatId && noradCatId !== 0) {
    throw new Error('DPM query binding sets NORAD_CAT_ID without HAS_NORAD_CAT_ID');
  }
  const publicationSourceSequences: bigint[] = [];
  for (let i = 0; i < query.publicationSourceSequencesLength(); i++) {
    const seq = query.PUBLICATION_SOURCE_SEQUENCES(i);
    if (seq === null) throw new Error(`DPM query binding PUBLICATION_SOURCE_SEQUENCES[${i}] is null`);
    publicationSourceSequences.push(seq);
  }
  const rw = query.RECORD_WINDOW();
  const recordWindow: DatasetRecordWindow | undefined = rw
    ? {
        recordOffset: rw.RECORD_OFFSET(),
        requestedLimit: rw.REQUESTED_LIMIT(),
        totalRecordCount: rw.TOTAL_RECORD_COUNT(),
      }
    : undefined;
  return {
    schemaNames,
    providerIds,
    sourceNames,
    batchIds,
    windowStart: str(query.WINDOW_START()),
    windowEnd: str(query.WINDOW_END()),
    ...(recordWindow ? { recordWindow } : {}),
    publicationCutoff: query.PUBLICATION_CUTOFF(),
    publicationSourceCutoff: query.PUBLICATION_SOURCE_CUTOFF(),
    publicationSourceSequences,
    epochDay: str(query.EPOCH_DAY()),
    hasNoradCatId,
    noradCatId,
    entityId: str(query.ENTITY_ID()),
    objectType: str(query.OBJECT_TYPE()),
    opsStatusCode: str(query.OPS_STATUS_CODE()),
    activePayloads: query.ACTIVE_PAYLOADS(),
    caReadyResidentSet: query.CA_READY_RESIDENT_SET(),
    allowLargeResultSet: query.ALLOW_LARGE_RESULT_SET(),
    orderByCid: query.ORDER_BY_CID(),
  };
}

function expectedWindowRecordCount(window: DatasetRecordWindow): bigint {
  if (window.recordOffset > window.totalRecordCount) {
    throw new Error(`DPM record window offset ${window.recordOffset} exceeds total record count ${window.totalRecordCount}`);
  }
  const remaining = window.totalRecordCount - window.recordOffset;
  if (window.requestedLimit === 0n || remaining < window.requestedLimit) return remaining;
  return window.requestedLimit;
}

function equalStringArrays(a: readonly string[], b: readonly string[]): boolean {
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) if (a[i] !== b[i]) return false;
  return true;
}

function equalBigIntArrays(a: readonly bigint[], b: readonly bigint[]): boolean {
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) if (a[i] !== b[i]) return false;
  return true;
}

function sameSelectionScope(a: DPMQuerySelection, b: DPMQuerySelection): boolean {
  return (
    equalStringArrays(a.schemaNames, b.schemaNames) &&
    equalStringArrays(a.providerIds, b.providerIds) &&
    equalStringArrays(a.sourceNames, b.sourceNames) &&
    equalStringArrays(a.batchIds, b.batchIds) &&
    a.windowStart === b.windowStart &&
    a.windowEnd === b.windowEnd &&
    a.publicationCutoff === b.publicationCutoff &&
    a.publicationSourceCutoff === b.publicationSourceCutoff &&
    equalBigIntArrays(a.publicationSourceSequences, b.publicationSourceSequences) &&
    a.epochDay === b.epochDay &&
    a.hasNoradCatId === b.hasNoradCatId &&
    a.noradCatId === b.noradCatId &&
    a.entityId === b.entityId &&
    a.objectType === b.objectType &&
    a.opsStatusCode === b.opsStatusCode &&
    a.activePayloads === b.activePayloads &&
    a.caReadyResidentSet === b.caReadyResidentSet &&
    a.allowLargeResultSet === b.allowLargeResultSet &&
    a.orderByCid === b.orderByCid
  );
}

/** Go filepath.Base on a slash-separated path. */
function baseName(p: string): string {
  if (p === '') return '.';
  const trimmed = p.replace(/\/+$/, '');
  if (trimmed === '') return '/';
  return trimmed.slice(trimmed.lastIndexOf('/') + 1);
}

/**
 * Go `time.Parse(time.RFC3339Nano, s)` then `.UTC().Format(time.RFC3339Nano)`:
 * the timestamp in UTC, fractional seconds without trailing zeros.
 */
function canonicalRfc3339Nano(value: string): string {
  const m = /^(\d{4})-(\d{2})-(\d{2})[Tt](\d{2}):(\d{2}):(\d{2})(?:\.(\d{1,9}))?(?:([Zz])|([+-])(\d{2}):(\d{2}))$/.exec(value);
  if (!m) throw new Error(`parse DPM publish timestamp: "${value}" is not RFC 3339`);
  const [, y, mo, d, h, mi, s, frac = '', z, sign, oh, om] = m;
  let ms = Date.UTC(Number(y), Number(mo) - 1, Number(d), Number(h), Number(mi), Number(s));
  if (!z) ms -= (sign === '-' ? -1 : 1) * (Number(oh) * 60 + Number(om)) * 60000;
  const whole = new Date(ms).toISOString().slice(0, 19);
  const fraction = frac.replace(/0+$/, '');
  return `${whole}${fraction ? `.${fraction}` : ''}Z`;
}

function offsetVector(
  builder: flatbuffers.Builder,
  offsets: flatbuffers.Offset[],
  start: (b: flatbuffers.Builder, n: number) => void,
): flatbuffers.Offset {
  start(builder, offsets.length);
  for (let i = offsets.length - 1; i >= 0; i--) builder.addOffset(offsets[i]);
  return builder.endVector();
}

function stringVector(
  builder: flatbuffers.Builder,
  values: readonly string[],
  start: (b: flatbuffers.Builder, n: number) => void,
): flatbuffers.Offset {
  return offsetVector(builder, values.map((v) => builder.createString(v)), start);
}

function buildAsset(
  builder: flatbuffers.Builder,
  kind: 'data' | 'index' | 'other',
  cid: string,
  fileName: string,
  fileId: string,
  byteLength: bigint,
  byteSha256: string,
  dataRoot: string,
  schemaName: string,
  schemaHash: string,
  contentKeyId: string,
): flatbuffers.Offset {
  const cidOffset = builder.createString(cid);
  const multiaddr = builder.createString(`/ipfs/${cid}`);
  const fileNameOffset = builder.createString(fileName);
  const fileIdOffset = builder.createString(fileId);
  const shaOffset = builder.createString(byteSha256);
  const dataRootOffset = builder.createString(dataRoot);
  const schemaNameOffset = builder.createString(schemaName);
  const schemaHashOffset = builder.createString(schemaHash);
  const contentKeyOffset = builder.createString(contentKeyId);
  DPMAsset.startDPMAsset(builder);
  DPMAsset.addAssetKind(builder, kind === 'data' ? 0 : kind === 'index' ? 1 : 3);
  DPMAsset.addTransportKind(builder, 0);
  DPMAsset.addCid(builder, cidOffset);
  DPMAsset.addMultiformatAddress(builder, multiaddr);
  DPMAsset.addFileName(builder, fileNameOffset);
  DPMAsset.addFileId(builder, fileIdOffset);
  if (byteLength > 0n) DPMAsset.addByteLength(builder, byteLength);
  DPMAsset.addByteSha256(builder, shaOffset);
  DPMAsset.addDataRoot(builder, dataRootOffset);
  DPMAsset.addSchemaName(builder, schemaNameOffset);
  DPMAsset.addSchemaHash(builder, schemaHashOffset);
  DPMAsset.addContentKeyId(builder, contentKeyOffset);
  return DPMAsset.endDPMAsset(builder);
}

function buildSourceBatch(builder: flatbuffers.Builder, source: SourceBatch): flatbuffers.Offset {
  const sourceName = builder.createString(source.sourceName);
  const sourceUrl = builder.createString(source.sourceUrl);
  const sourceSha = builder.createString(source.sourceSha256);
  const httpEtag = builder.createString(source.httpEtag);
  const httpLastModified = builder.createString(source.httpLastModified);
  const retrievedAt = builder.createString(source.retrievedAt);
  const parserVersion = builder.createString(source.parserVersion);
  // License fields are written only when the batch declared them (Go buildDPMSourceBatch).
  const license = source.license.trim() !== '' ? builder.createString(source.license) : 0;
  const licenseUrl = source.licenseUrl.trim() !== '' ? builder.createString(source.licenseUrl) : 0;
  const citation = source.citation.trim() !== '' ? builder.createString(source.citation) : 0;
  DPMSourceBatch.startDPMSourceBatch(builder);
  DPMSourceBatch.addSourceName(builder, sourceName);
  DPMSourceBatch.addSourceUrl(builder, sourceUrl);
  DPMSourceBatch.addSourceSha256(builder, sourceSha);
  DPMSourceBatch.addHttpEtag(builder, httpEtag);
  DPMSourceBatch.addHttpLastModified(builder, httpLastModified);
  DPMSourceBatch.addRetrievedAt(builder, retrievedAt);
  DPMSourceBatch.addParserVersion(builder, parserVersion);
  DPMSourceBatch.addRecordCount(builder, source.recordCount);
  if (license !== 0) DPMSourceBatch.addLicense(builder, license);
  if (licenseUrl !== 0) DPMSourceBatch.addLicenseUrl(builder, licenseUrl);
  if (citation !== 0) DPMSourceBatch.addCitation(builder, citation);
  return DPMSourceBatch.endDPMSourceBatch(builder);
}

interface ValidatedManifestBindings {
  selection: DPMQuerySelection;
  canonicalQuery: string;
  querySha256: string;
  resultSha256: string;
  canonicalOrder: string;
  shard: ManifestAsset;
  index: ManifestAsset;
  recordCount: bigint;
  sources: SourceBatch[];
}

function validateManifestBindings(manifest: DPM): ValidatedManifestBindings {
  const query = manifest.QUERY();
  if (!query) throw new Error('DPM missing query binding');

  const rawCanonicalBytes = query.CANONICAL_QUERY(flatbuffers.Encoding.UTF8_BYTES);
  if (!(rawCanonicalBytes instanceof Uint8Array) || rawCanonicalBytes.length === 0) {
    throw new Error('DPM CANONICAL_QUERY is required');
  }
  const canonicalQuery = str(query.CANONICAL_QUERY());
  const trimmedCanonical = canonicalQuery.trim();
  if (trimmedCanonical === '') throw new Error('DPM CANONICAL_QUERY is required');
  if (trimmedCanonical.startsWith('{') || trimmedCanonical.startsWith('[')) {
    throw new Error('DPM CANONICAL_QUERY must be canonical non-JSON query text, not JSON');
  }

  const selection = extractDPMQuerySelection(query);
  const expectedCanonical = formatCanonicalDPMQuery(selection);
  if (canonicalQuery !== expectedCanonical) {
    throw new Error(`DPM CANONICAL_QUERY "${canonicalQuery}" does not match typed selection "${expectedCanonical}"`);
  }
  const querySha256 = str(query.QUERY_SHA256());
  const expectedQuerySha = bytesToHex(sha256(utf8Encoder.encode(expectedCanonical)));
  if (!LOWER_SHA256_RE.test(querySha256) || querySha256 !== expectedQuerySha) {
    throw new Error(`DPM QUERY_SHA256 "${querySha256}" does not match canonical query digest`);
  }
  const resultSha256 = str(query.RESULT_SHA256());
  if (!LOWER_SHA256_RE.test(resultSha256)) {
    throw new Error(`DPM RESULT_SHA256 "${resultSha256}" must be lowercase 64-hex SHA-256`);
  }

  const rejectDuplicates = selection.recordWindow !== undefined;
  const assets = new Map<string, ManifestAsset>();
  for (let i = 0; i < manifest.assetsLength(); i++) {
    const asset = manifest.ASSETS(i);
    if (!asset) continue;
    const kind = kindName(asset.ASSET_KIND());
    const cid = str(asset.CID()).trim();
    if (cid === '') throw new Error(`DPM ${kind} asset missing CID`);
    if (rejectDuplicates && (kind === 'DATA_SHARD' || kind === 'QUERY_INDEX') && assets.has(kind)) {
      throw new Error(`DPM record window has duplicate ${kind} assets`);
    }
    assets.set(kind, {
      kind,
      cid,
      file: str(asset.FILE_NAME()).trim(),
      sha256: str(asset.BYTE_SHA256()).trim(),
      bytes: asset.BYTE_LENGTH(),
      schema: str(asset.SCHEMA_NAME()).trim(),
      dataRoot: str(asset.DATA_ROOT()).trim(),
    });
  }
  const shard = assets.get('DATA_SHARD');
  if (!shard) throw new Error('DPM missing DATA_SHARD asset');
  const index = assets.get('QUERY_INDEX');
  if (!index) throw new Error('DPM missing QUERY_INDEX asset');

  if (shard.sha256 !== resultSha256 || shard.dataRoot !== resultSha256) {
    throw new Error('DPM DATA_SHARD digest/root disagrees with QUERY.RESULT_SHA256');
  }
  if (selection.schemaNames.length === 1 && shard.schema !== '' && selection.schemaNames[0] !== shard.schema) {
    throw new Error(`DPM query schema "${selection.schemaNames[0]}" disagrees with DATA_SHARD schema "${shard.schema}"`);
  }

  const providerId = selection.providerIds.length > 0 ? selection.providerIds[0] : '';
  const sources: SourceBatch[] = [];
  let recordCount = 0n;
  for (let i = 0; i < manifest.sourcesLength(); i++) {
    const source = manifest.SOURCES(i);
    if (!source) continue;
    const count = source.RECORD_COUNT();
    recordCount += count;
    sources.push({
      providerId,
      sourceName: str(source.SOURCE_NAME()),
      sourceUrl: str(source.SOURCE_URL()),
      sourceSha256: str(source.SOURCE_SHA256()),
      httpEtag: str(source.HTTP_ETAG()),
      httpLastModified: str(source.HTTP_LAST_MODIFIED()),
      retrievedAt: str(source.RETRIEVED_AT()),
      parserVersion: str(source.PARSER_VERSION()),
      recordCount: count,
      license: str(source.LICENSE()),
      licenseUrl: str(source.LICENSE_URL()),
      citation: str(source.CITATION()),
    });
  }

  if (selection.recordWindow) {
    if (shard.bytes <= 0n || index.bytes <= 0n || !LOWER_SHA256_RE.test(shard.sha256) || !LOWER_SHA256_RE.test(index.sha256)) {
      throw new Error('DPM record window requires positive asset lengths and lowercase SHA-256 digests');
    }
    const expectedCount = expectedWindowRecordCount(selection.recordWindow);
    if (recordCount !== expectedCount) {
      throw new Error(
        `DPM source batch count ${recordCount} differs from signed record window expectation ${expectedCount} ` +
          `(offset=${selection.recordWindow.recordOffset} limit=${selection.recordWindow.requestedLimit} total=${selection.recordWindow.totalRecordCount})`,
      );
    }
    if (selection.sourceNames.length === 1) {
      for (const s of sources) {
        if (s.sourceName !== selection.sourceNames[0]) {
          throw new Error(`DPM source batch "${s.sourceName}" differs from signed query source "${selection.sourceNames[0]}"`);
        }
      }
    }
  }

  return {
    selection,
    canonicalQuery,
    querySha256,
    resultSha256,
    canonicalOrder: str(query.CANONICAL_ORDER()) || DATASET_CANONICAL_ORDER,
    shard,
    index,
    recordCount,
    sources,
  };
}

/**
 * The manifest rebuilt without PROVIDER_SIGNATURE and SIGNATURE_TYPE: the
 * bytes whose SHA-256 the provider signed (Go rebuildUnsignedDatasetManifest).
 * Validates all typed DPMQueryBinding and DPMRecordWindow invariants first.
 */
export function rebuildUnsignedDatasetManifest(manifest: DPM): Uint8Array {
  const validated = validateManifestBindings(manifest);
  const query = manifest.QUERY()!;
  const { selection, canonicalQuery, querySha256, resultSha256, canonicalOrder, shard, index, sources } = validated;
  const publishedAt = canonicalRfc3339Nano(str(manifest.PUBLISH_TIMESTAMP()));

  const encryption = manifest.ENCRYPTION();
  const contentKeyId = encryption ? str(encryption.CONTENT_KEY_ID()) : '';
  const encryptionPolicy = encryption ? str(encryption.POLICY_ID()) : '';

  const auxiliary: AuxiliaryAsset[] = [];
  for (let i = 0; i < manifest.assetsLength(); i++) {
    const asset = manifest.ASSETS(i);
    if (!asset || kindName(asset.ASSET_KIND()) !== 'OTHER') continue;
    auxiliary.push({
      cid: str(asset.CID()),
      fileName: str(asset.FILE_NAME()),
      fileId: str(asset.FILE_ID()),
      dataRoot: str(asset.DATA_ROOT()),
      schemaName: str(asset.SCHEMA_NAME()),
      byteSha256: str(asset.BYTE_SHA256()),
      byteLength: asset.BYTE_LENGTH(),
    });
  }
  const schemaHashOf = (kind: string): string => {
    for (let i = 0; i < manifest.assetsLength(); i++) {
      const asset = manifest.ASSETS(i);
      if (asset && kindName(asset.ASSET_KIND()) === kind) return str(asset.SCHEMA_HASH());
    }
    return '';
  };
  const schemaHash = schemaHashOf(shard.kind);
  const indexSchemaHashValue = schemaHashOf(index.kind);

  // Go buildDatasetPublicationManifestBytes(opts, nil, "").
  if (shard.cid.trim() === '' || index.cid.trim() === '') throw new Error('export shard and index CIDs are required');
  if (querySha256.trim() === '' || resultSha256.trim() === '') throw new Error('export query and result hashes are required');
  const datasetIdValue = str(manifest.DATASET_ID());
  const updateIdValue = str(manifest.UPDATE_ID());
  let fileIdValue = str(manifest.FILE_ID()).trim();
  if (fileIdValue === '') {
    fileIdValue = [datasetIdValue.trim(), shard.schema.trim(), updateIdValue.trim()].filter((p) => p !== '').join(':');
  }

  const builder = new flatbuffers.Builder(1024);
  const version = builder.createString('1.0.0');
  const datasetId = builder.createString(datasetIdValue);
  const updateId = builder.createString(updateIdValue);
  const fileId = builder.createString(fileIdValue);
  const providerPeerId = builder.createString(str(manifest.PROVIDER_PEER_ID()));
  const providerEpmCid = builder.createString(str(manifest.PROVIDER_EPM_CID()));
  const publishTimestamp = builder.createString(publishedAt);
  builder.createString(''); // the SIGNATURE_TYPE string, created and left unreferenced when unsigned
  let indexSchema = 'DPM.index.json';
  let indexSchemaHash = schemaHash;
  if (index.file.endsWith('.index.fb')) {
    indexSchema = PUBLICATION_STATE_SCHEMA;
    indexSchemaHash = indexSchemaHashValue.trim();
    if (indexSchemaHash === '') {
      throw new Error('DPM QUERY_INDEX asset carries no SCHEMA_HASH; the node fills in its embedded schema hash, which this verifier cannot reproduce');
    }
  }

  const assetOffsets = [
    buildAsset(builder, 'data', shard.cid, baseName(shard.file), fileIdValue, shard.bytes, shard.sha256, resultSha256, shard.schema, schemaHash, contentKeyId),
    buildAsset(builder, 'index', index.cid, baseName(index.file), fileIdValue, index.bytes, index.sha256, '', indexSchema, indexSchemaHash, contentKeyId),
  ];
  for (const aux of auxiliary) {
    if (aux.cid.trim() === '') throw new Error('auxiliary DPM asset requires a CID');
    assetOffsets.push(buildAsset(builder, 'other', aux.cid, aux.fileName, aux.fileId, aux.byteLength, aux.byteSha256, aux.dataRoot, aux.schemaName, '', ''));
  }
  const assetsVector = offsetVector(builder, assetOffsets, DPM.startAssetsVector);
  const sourcesVector = offsetVector(builder, sources.map((s) => buildSourceBatch(builder, s)), DPM.startSourcesVector);

  // Go buildDPMQueryBinding (exact allocation & slot order).
  const canonicalQueryOffset = builder.createString(canonicalQuery);
  const querySha = builder.createString(querySha256);
  const resultSha = builder.createString(resultSha256);
  const queryEngine = builder.createString(str(query.QUERY_ENGINE()));
  const queryEngineVersion = builder.createString(str(query.QUERY_ENGINE_VERSION()));
  const canonicalOrderOffset = builder.createString(canonicalOrder);
  const queryProtocol = builder.createString(str(query.QUERY_PROTOCOL()));
  const windowStart = builder.createString(selection.windowStart);
  const windowEnd = builder.createString(selection.windowEnd);
  const schemaNames = stringVector(builder, selection.schemaNames, DPMQueryBinding.startSchemaNamesVector);
  const providerIdVector = stringVector(builder, selection.providerIds, DPMQueryBinding.startProviderIdsVector);
  const sourceNames = stringVector(builder, selection.sourceNames, DPMQueryBinding.startSourceNamesVector);
  const batchIds = stringVector(builder, selection.batchIds, DPMQueryBinding.startBatchIdsVector);

  let recordWindowOffset = 0;
  if (selection.recordWindow) {
    DPMRecordWindow.startDPMRecordWindow(builder);
    DPMRecordWindow.addRecordOffset(builder, selection.recordWindow.recordOffset);
    DPMRecordWindow.addRequestedLimit(builder, selection.recordWindow.requestedLimit);
    DPMRecordWindow.addTotalRecordCount(builder, selection.recordWindow.totalRecordCount);
    recordWindowOffset = DPMRecordWindow.endDPMRecordWindow(builder);
  }
  let pubSourceSeqsOffset = 0;
  if (selection.publicationSourceSequences.length > 0) {
    DPMQueryBinding.startPublicationSourceSequencesVector(builder, selection.publicationSourceSequences.length);
    for (let i = selection.publicationSourceSequences.length - 1; i >= 0; i--) {
      builder.addInt64(selection.publicationSourceSequences[i]);
    }
    pubSourceSeqsOffset = builder.endVector();
  }
  const epochDayOffset = selection.epochDay !== '' ? builder.createString(selection.epochDay) : 0;
  const entityIdOffset = selection.entityId !== '' ? builder.createString(selection.entityId) : 0;
  const objectTypeOffset = selection.objectType !== '' ? builder.createString(selection.objectType) : 0;
  const opsStatusCodeOffset = selection.opsStatusCode !== '' ? builder.createString(selection.opsStatusCode) : 0;

  DPMQueryBinding.startDPMQueryBinding(builder);
  DPMQueryBinding.addCanonicalQuery(builder, canonicalQueryOffset);
  DPMQueryBinding.addQuerySha256(builder, querySha);
  DPMQueryBinding.addResultSha256(builder, resultSha);
  DPMQueryBinding.addQueryEngine(builder, queryEngine);
  DPMQueryBinding.addQueryEngineVersion(builder, queryEngineVersion);
  DPMQueryBinding.addCanonicalOrder(builder, canonicalOrderOffset);
  DPMQueryBinding.addQueryProtocol(builder, queryProtocol);
  DPMQueryBinding.addSchemaNames(builder, schemaNames);
  DPMQueryBinding.addProviderIds(builder, providerIdVector);
  DPMQueryBinding.addSourceNames(builder, sourceNames);
  DPMQueryBinding.addBatchIds(builder, batchIds);
  DPMQueryBinding.addWindowStart(builder, windowStart);
  DPMQueryBinding.addWindowEnd(builder, windowEnd);
  if (recordWindowOffset !== 0) DPMQueryBinding.addRecordWindow(builder, recordWindowOffset);
  if (selection.publicationCutoff !== 0n) DPMQueryBinding.addPublicationCutoff(builder, selection.publicationCutoff);
  if (selection.publicationSourceCutoff !== 0n) DPMQueryBinding.addPublicationSourceCutoff(builder, selection.publicationSourceCutoff);
  if (pubSourceSeqsOffset !== 0) DPMQueryBinding.addPublicationSourceSequences(builder, pubSourceSeqsOffset);
  if (epochDayOffset !== 0) DPMQueryBinding.addEpochDay(builder, epochDayOffset);
  if (selection.hasNoradCatId) {
    DPMQueryBinding.addHasNoradCatId(builder, true);
    DPMQueryBinding.addNoradCatId(builder, selection.noradCatId);
  }
  if (entityIdOffset !== 0) DPMQueryBinding.addEntityId(builder, entityIdOffset);
  if (objectTypeOffset !== 0) DPMQueryBinding.addObjectType(builder, objectTypeOffset);
  if (opsStatusCodeOffset !== 0) DPMQueryBinding.addOpsStatusCode(builder, opsStatusCodeOffset);
  if (selection.activePayloads) DPMQueryBinding.addActivePayloads(builder, true);
  if (selection.caReadyResidentSet) DPMQueryBinding.addCaReadyResidentSet(builder, true);
  if (selection.allowLargeResultSet) DPMQueryBinding.addAllowLargeResultSet(builder, true);
  if (selection.orderByCid) DPMQueryBinding.addOrderByCid(builder, true);
  const queryOffset = DPMQueryBinding.endDPMQueryBinding(builder);

  // Go buildDPMEncryptionBinding.
  const contentKey = builder.createString(contentKeyId);
  const policy = builder.createString(encryptionPolicy);
  const algorithm = builder.createString('');
  DPMEncryptionBinding.startDPMEncryptionBinding(builder);
  DPMEncryptionBinding.addEncrypted(builder, contentKeyId !== '' && contentKeyId !== 'public');
  DPMEncryptionBinding.addAlgorithm(builder, algorithm);
  DPMEncryptionBinding.addContentKeyId(builder, contentKey);
  DPMEncryptionBinding.addPolicyId(builder, policy);
  const encryptionOffset = DPMEncryptionBinding.endDPMEncryptionBinding(builder);

  DPM.startDPM(builder);
  DPM.addVersion(builder, version);
  DPM.addDatasetId(builder, datasetId);
  DPM.addUpdateId(builder, updateId);
  DPM.addFileId(builder, fileId);
  DPM.addProviderPeerId(builder, providerPeerId);
  DPM.addProviderEpmCid(builder, providerEpmCid);
  DPM.addPublishTimestamp(builder, publishTimestamp);
  DPM.addAssets(builder, assetsVector);
  DPM.addSources(builder, sourcesVector);
  DPM.addQuery(builder, queryOffset);
  DPM.addEncryption(builder, encryptionOffset);
  DPM.finishDPMBuffer(builder, DPM.endDPM(builder));
  return builder.asUint8Array().slice();
}

/**
 * Verify a dataset publication manifest's PROVIDER_SIGNATURE against the
 * provider's Ed25519 public key (raw 32 bytes), along with its complete typed
 * DPMQueryBinding and DPMRecordWindow invariants. Throws on a missing or
 * invalid signature, mismatched canonical query/digest, JSON query text, or
 * invalid row window.
 */
export async function verifySignedDatasetManifest(
  manifestBytes: Uint8Array,
  providerPublicKey: Uint8Array,
  options: VerifyDatasetManifestOptions = {},
): Promise<DatasetManifestEvidence> {
  if (!manifestBytes || manifestBytes.length < 8) throw new Error('DPM bytes are required');
  if (!providerPublicKey || providerPublicKey.length !== 32) throw new Error('provider Ed25519 public key (32 bytes) is required');
  const bb = new flatbuffers.ByteBuffer(manifestBytes);
  if (!DPM.bufferHasIdentifier(bb)) throw new Error('DPM buffer missing identifier');
  const manifest = DPM.getRootAsDPM(bb);
  const signature = manifest.providerSignatureArray();
  if (!signature || signature.length === 0) throw new Error('DPM provider signature is required');
  const signatureType = str(manifest.SIGNATURE_TYPE()).trim();
  if (signatureType !== 'Ed25519') {
    throw new Error(`SIGNATURE_TYPE "${signatureType}" does not match the provider's Ed25519 key`);
  }
  const validated = validateManifestBindings(manifest);
  if (options.requireRecordWindow && !validated.selection.recordWindow) {
    throw new Error('DPM missing required signed DPMRecordWindow');
  }
  const payloadHash = sha256(rebuildUnsignedDatasetManifest(manifest));
  if (!(await initHDWallet())) throw new Error('HD Wallet WASM crypto module failed to initialize');
  if (!(await verify(providerPublicKey, payloadHash, signature))) throw new Error('invalid Ed25519 signature');
  const encryption = manifest.ENCRYPTION();
  return {
    fileId: str(manifest.FILE_ID()).trim(),
    signatureType,
    providerPeerId: str(manifest.PROVIDER_PEER_ID()).trim(),
    providerEpmCid: str(manifest.PROVIDER_EPM_CID()).trim(),
    encrypted: encryption ? encryption.ENCRYPTED() : false,
    contentKeyId: encryption ? str(encryption.CONTENT_KEY_ID()).trim() : '',
    policyId: encryption ? str(encryption.POLICY_ID()).trim() : '',
    ...(validated.selection.recordWindow ? { recordWindow: { ...validated.selection.recordWindow } } : {}),
    recordCount: validated.recordCount,
    querySelection: validated.selection,
    canonicalQuery: validated.canonicalQuery,
    querySha256: validated.querySha256,
    resultSha256: validated.resultSha256,
    canonicalOrder: validated.canonicalOrder,
    shard: {
      cid: validated.shard.cid,
      fileName: validated.shard.file,
      sha256: validated.shard.sha256,
      bytes: validated.shard.bytes,
      schemaName: validated.shard.schema,
      dataRoot: validated.shard.dataRoot,
    },
    index: {
      cid: validated.index.cid,
      fileName: validated.index.file,
      sha256: validated.index.sha256,
      bytes: validated.index.bytes,
      schemaName: validated.index.schema,
      dataRoot: validated.index.dataRoot,
    },
  };
}

/**
 * Verify a complete, ordered multi-window series of verified DPM manifests
 * against SDS DPMRecordWindow contiguity, total-count, snapshot-binding, and
 * optional shard-byte integrity rules. Rejects reordered, overlapping,
 * omitted, duplicated, out-of-range, or substituted windows/shards.
 */
export async function verifySignedDatasetWindowPlan(
  windows: readonly DatasetManifestEvidence[],
  options: VerifyDatasetWindowPlanOptions = {},
): Promise<VerifiedDatasetWindowPlan> {
  if (!windows || windows.length === 0) {
    throw new Error('window plan requires at least one verified manifest');
  }
  if (options.shards !== undefined && options.shards.length !== windows.length) {
    throw new Error(`shard count ${options.shards.length} differs from window count ${windows.length}`);
  }
  const first = windows[0];
  if (!first.recordWindow) {
    throw new Error('window 0 missing signed DPMRecordWindow');
  }
  const total = first.recordWindow.totalRecordCount;
  const seenShards = new Set<string>();
  let expectedOffset = 0n;

  for (let i = 0; i < windows.length; i++) {
    const w = windows[i];
    if (!w.recordWindow) {
      throw new Error(`window ${i} missing signed DPMRecordWindow`);
    }
    const rw = w.recordWindow;
    if (seenShards.has(w.shard.cid)) {
      throw new Error(`window ${i} duplicates shard CID ${w.shard.cid}`);
    }
    seenShards.add(w.shard.cid);

    if (i > 0) {
      if (w.providerPeerId !== first.providerPeerId) {
        throw new Error(`window ${i} provider "${w.providerPeerId}" disagrees with window 0 provider "${first.providerPeerId}"`);
      }
      if (w.canonicalOrder !== first.canonicalOrder) {
        throw new Error(`window ${i} canonical order "${w.canonicalOrder}" disagrees with window 0 "${first.canonicalOrder}"`);
      }
      if (rw.totalRecordCount !== total) {
        throw new Error(`window ${i} total record count ${rw.totalRecordCount} disagrees with window 0 total ${total}`);
      }
      if (!sameSelectionScope(w.querySelection, first.querySelection)) {
        throw new Error(`window ${i} selection scope or snapshot cutoff disagrees with window 0`);
      }
    }

    if (rw.recordOffset !== expectedOffset) {
      throw new Error(`window ${i} starts at offset ${rw.recordOffset}, want contiguous offset ${expectedOffset}`);
    }
    const expectedCount = expectedWindowRecordCount(rw);
    if (w.recordCount !== expectedCount) {
      throw new Error(`window ${i} carries ${w.recordCount} records, signed window requires ${expectedCount}`);
    }
    if (total > 0n && w.recordCount === 0n) {
      throw new Error(`window ${i} carries 0 records for non-empty total ${total}`);
    }
    const isFinal = i === windows.length - 1;
    if (rw.requestedLimit > 0n) {
      if (w.recordCount > rw.requestedLimit) {
        throw new Error(`window ${i} record count ${w.recordCount} exceeds requested limit ${rw.requestedLimit}`);
      }
      if (!isFinal && w.recordCount !== rw.requestedLimit) {
        throw new Error(`non-final window ${i} record count ${w.recordCount} is short of requested limit ${rw.requestedLimit}`);
      }
    }
    if (w.recordCount > total - expectedOffset) {
      throw new Error(`window ${i} overflows total record count ${total}`);
    }

    if (options.shards) {
      const shardBytes = options.shards[i];
      if (!shardBytes || BigInt(shardBytes.byteLength) !== w.shard.bytes) {
        throw new Error(`window ${i} shard length ${shardBytes?.byteLength ?? 0} disagrees with signed DPM byte length ${w.shard.bytes}`);
      }
      const actualSha = bytesToHex(sha256(shardBytes));
      if (actualSha !== w.shard.sha256 || actualSha !== w.resultSha256) {
        throw new Error(`window ${i} shard SHA-256 ${actualSha} disagrees with signed DPM digest ${w.resultSha256}`);
      }
      const parsedCid = CID.parse(w.shard.cid);
      if (parsedCid.code === rawCodec.code) {
        const computedCid = CID.createV1(rawCodec.code, await multiformatsSha256.digest(shardBytes)).toString();
        if (computedCid !== w.shard.cid) {
          throw new Error(`window ${i} shard CID ${computedCid} disagrees with signed DPM CID ${w.shard.cid}`);
        }
      }
    }

    expectedOffset += w.recordCount;
  }

  if (expectedOffset !== total) {
    throw new Error(`window plan covers ${expectedOffset} of ${total} total records`);
  }

  return {
    totalRecordCount: total,
    recordCount: expectedOffset,
    windowCount: windows.length,
    querySelection: first.querySelection,
  };
}
