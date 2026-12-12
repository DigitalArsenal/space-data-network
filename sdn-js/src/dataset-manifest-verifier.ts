/**
 * Verifier for a dataset publication manifest's own signature ($DPM).
 *
 * The browser half of the Go node's sdn-server internal/storage/manifest.go
 * VerifySignedDatasetPublicationManifest / parseAndVerifyDatasetManifest. The
 * chain a consumer walks for one publication:
 *
 *   1. the announcement ($PNM, or the SIGNATURE of its list-published row)
 *      signs the manifest CID and FILE_ID (verifySignedPnm, pnmSignaturePayload);
 *   2. the manifest bytes fetched by that CID re-address to it;
 *   3. the manifest's PROVIDER_SIGNATURE signs SHA-256 of the manifest rebuilt
 *      without its signature (this module);
 *   4. the shard and index match the CIDs, lengths and hashes the manifest states.
 *
 * Step 3 rebuilds the unsigned manifest exactly as the Go node does
 * (rebuildUnsignedDatasetManifest -> buildDatasetPublicationManifestBytes): the
 * same fields, created and added in the same order, so the FlatBuffers
 * builder writes the same bytes. Any field the Go rebuild does not carry is
 * not covered by the signature there either.
 */

import * as flatbuffers from 'flatbuffers';
import { sha256 } from '@noble/hashes/sha2.js';
import { bytesToHex } from '@noble/hashes/utils.js';
import { DPM } from 'spacedatastandards.org/lib/js/DPM/DPM.js';
import { DPMAsset } from 'spacedatastandards.org/lib/js/DPM/DPMAsset.js';
import { DPMEncryptionBinding } from 'spacedatastandards.org/lib/js/DPM/DPMEncryptionBinding.js';
import { DPMQueryBinding } from 'spacedatastandards.org/lib/js/DPM/DPMQueryBinding.js';
import { DPMSourceBatch } from 'spacedatastandards.org/lib/js/DPM/DPMSourceBatch.js';
import { publicationAssetKind } from 'spacedatastandards.org/lib/js/DPM/publicationAssetKind.js';
import { ed25519Verify as verify, initHDWallet } from './crypto/hd-wallet';

/** What a verified manifest says about itself (Go DatasetPublicationManifestTrustEvidence, less the CID). */
export interface DatasetManifestEvidence {
  fileId: string;
  signatureType: string;
  providerPeerId: string;
  providerEpmCid: string;
  encrypted: boolean;
  contentKeyId: string;
  policyId: string;
  /** Present only for a signed, complete-result page. A per-part update ID
   * is distinct from the producer's batch and the raw source digest. */
  rowWindow?: {
    schemaName: string;
    providerId: string;
    sourceName: string;
    batchId: string;
    offset: bigint;
    limit: bigint;
    totalCount: bigint;
    querySha256: string;
    resultSha256: string;
  };
}

/** Go publicationstate.SchemaName: the schema of a `.index.fb` query index. */
const PUBLICATION_STATE_SCHEMA = 'PublicationState.fbs';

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

function uniqueNonEmpty(sources: SourceBatch[], select: (s: SourceBatch) => string): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const source of sources) {
    const value = select(source).trim();
    if (value === '' || seen.has(value)) continue;
    seen.add(value);
    out.push(value);
  }
  return out;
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
  values: string[],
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

/**
 * The manifest rebuilt without PROVIDER_SIGNATURE and SIGNATURE_TYPE: the
 * bytes whose SHA-256 the provider signed (Go rebuildUnsignedDatasetManifest).
 */
export function rebuildUnsignedDatasetManifest(manifest: DPM): Uint8Array {
  const query = manifest.QUERY();
  if (!query) throw new Error('DPM missing query binding');

  const assets = new Map<string, ManifestAsset>();
  for (let i = 0; i < manifest.assetsLength(); i++) {
    const asset = manifest.ASSETS(i);
    if (!asset) continue;
    const kind = kindName(asset.ASSET_KIND());
    const cid = str(asset.CID()).trim();
    if (cid === '') throw new Error(`DPM ${kind} asset missing CID`);
    if (query.ROW_LIMIT() && (kind === 'DATA_SHARD' || kind === 'QUERY_INDEX') && assets.has(kind)) {
      throw new Error('DPM page contains duplicate data or query assets');
    }
    assets.set(kind, {
      kind,
      cid,
      file: str(asset.FILE_NAME()).trim(),
      sha256: str(asset.BYTE_SHA256()).trim(),
      bytes: asset.BYTE_LENGTH(),
      schema: str(asset.SCHEMA_NAME()).trim(),
      dataRoot: str(asset.DATA_ROOT()),
    });
  }
  const shard = assets.get('DATA_SHARD');
  if (!shard) throw new Error('DPM missing DATA_SHARD asset');
  const index = assets.get('QUERY_INDEX');
  if (!index) throw new Error('DPM missing QUERY_INDEX asset');
  const publishedAt = canonicalRfc3339Nano(str(manifest.PUBLISH_TIMESTAMP()));

  const providerIds: string[] = [];
  for (let i = 0; i < query.providerIdsLength(); i++) {
    const value = str(query.PROVIDER_IDS(i)).trim();
    if (value !== '') providerIds.push(value);
  }
  const providerId = providerIds.length > 0 ? providerIds[0] : str(manifest.PROVIDER_PEER_ID());

  const sources: SourceBatch[] = [];
  for (let i = 0; i < manifest.sourcesLength(); i++) {
    const source = manifest.SOURCES(i);
    if (!source) continue;
    sources.push({
      providerId,
      sourceName: str(source.SOURCE_NAME()),
      sourceUrl: str(source.SOURCE_URL()),
      sourceSha256: str(source.SOURCE_SHA256()),
      httpEtag: str(source.HTTP_ETAG()),
      httpLastModified: str(source.HTTP_LAST_MODIFIED()),
      retrievedAt: str(source.RETRIEVED_AT()),
      parserVersion: str(source.PARSER_VERSION()),
      recordCount: source.RECORD_COUNT(),
      license: str(source.LICENSE()),
      licenseUrl: str(source.LICENSE_URL()),
      citation: str(source.CITATION()),
    });
  }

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
  const canonicalQuery = query.CANONICAL_QUERY(flatbuffers.Encoding.UTF8_BYTES);
  if (!(canonicalQuery instanceof Uint8Array)) throw new Error('DPM missing canonical query bytes');
  const querySha256 = str(query.QUERY_SHA256());
  const resultSha256 = str(query.RESULT_SHA256());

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

  // Go buildDPMQueryBinding.
  const canonicalQueryOffset = builder.createString(canonicalQuery);
  const querySha = builder.createString(querySha256);
  const resultSha = builder.createString(resultSha256);
  const queryEngine = builder.createString(str(query.QUERY_ENGINE()));
  const queryEngineVersion = builder.createString(str(query.QUERY_ENGINE_VERSION()));
  const canonicalOrder = builder.createString('FlatSQL export order v1');
  const queryProtocol = builder.createString('');
  const windowStart = builder.createString('');
  const windowEnd = builder.createString('');
  const schemaNames = stringVector(builder, [shard.schema], DPMQueryBinding.startSchemaNamesVector);
  const providerIdVector = stringVector(builder, uniqueNonEmpty(sources, (s) => s.providerId), DPMQueryBinding.startProviderIdsVector);
  const sourceNames = stringVector(builder, uniqueNonEmpty(sources, (s) => s.sourceName), DPMQueryBinding.startSourceNamesVector);
  const offset = query.ROW_OFFSET();
  const limit = query.ROW_LIMIT();
  const total = query.TOTAL_COUNT();
  const batch = str(query.BATCH_IDS(0));
  if (limit === 0n) {
    if (offset !== 0n || total !== 0n) throw new Error('DPM row window has no limit');
  } else {
    // The publisher checks the typed projection against its actual export
    // filter. A reader hashes the opaque canonical bytes and uses only the
    // signed SDS columns to identify the requested page.
    const sourceName = str(query.SOURCE_NAMES(0));
    if (offset > total || !batch || query.batchIdsLength() !== 1 ||
        !shard.schema || query.schemaNamesLength() !== 1 || query.SCHEMA_NAMES(0) !== shard.schema ||
        query.providerIdsLength() !== 1 || !providerId || query.PROVIDER_IDS(0) !== providerId ||
        query.sourceNamesLength() !== 1 || !sourceName || sources.some((s) => s.sourceName !== sourceName) ||
        query.QUERY_ENGINE() !== 'FlatSQL' || query.CANONICAL_ORDER() !== 'FlatSQL export order v1' || query.QUERY_PROTOCOL() ||
        query.WINDOW_START() || query.WINDOW_END()) {
      throw new Error('DPM row window has an invalid scope or order');
    }
    if (!canonicalQuery.length || bytesToHex(sha256(canonicalQuery)) !== querySha256 ||
        shard.dataRoot !== resultSha256 || shard.sha256 !== resultSha256 ||
        [shard, index].some((a) => a.bytes <= 0n || !/^[a-f0-9]{64}$/.test(a.sha256))) {
      throw new Error('DPM row window has inconsistent query or asset digests');
    }
    const count = sources.reduce((n, source) => n + source.recordCount, 0n);
    if (count !== (limit < total - offset ? limit : total - offset)) throw new Error('DPM page count differs');
  }
  const batches = limit === 0n ? uniqueNonEmpty(sources, (s) => s.sourceSha256) : [batch];
  const batchIds = stringVector(builder, batches, DPMQueryBinding.startBatchIdsVector);
  DPMQueryBinding.startDPMQueryBinding(builder);
  DPMQueryBinding.addCanonicalQuery(builder, canonicalQueryOffset);
  DPMQueryBinding.addQuerySha256(builder, querySha);
  DPMQueryBinding.addResultSha256(builder, resultSha);
  DPMQueryBinding.addQueryEngine(builder, queryEngine);
  DPMQueryBinding.addQueryEngineVersion(builder, queryEngineVersion);
  DPMQueryBinding.addCanonicalOrder(builder, canonicalOrder);
  DPMQueryBinding.addQueryProtocol(builder, queryProtocol);
  DPMQueryBinding.addSchemaNames(builder, schemaNames);
  DPMQueryBinding.addProviderIds(builder, providerIdVector);
  DPMQueryBinding.addSourceNames(builder, sourceNames);
  DPMQueryBinding.addBatchIds(builder, batchIds);
  DPMQueryBinding.addWindowStart(builder, windowStart);
  DPMQueryBinding.addWindowEnd(builder, windowEnd);
  DPMQueryBinding.addRowOffset(builder, offset);
  DPMQueryBinding.addRowLimit(builder, limit);
  DPMQueryBinding.addTotalCount(builder, total);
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
 * provider's Ed25519 public key (raw 32 bytes). Throws on a missing or
 * invalid signature; returns what the manifest says about itself.
 */
export async function verifySignedDatasetManifest(
  manifestBytes: Uint8Array,
  providerPublicKey: Uint8Array,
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
  const payloadHash = sha256(rebuildUnsignedDatasetManifest(manifest));
  if (!(await initHDWallet())) throw new Error('HD Wallet WASM crypto module failed to initialize');
  if (!(await verify(providerPublicKey, payloadHash, signature))) throw new Error('invalid Ed25519 signature');
  const encryption = manifest.ENCRYPTION();
  const query = manifest.QUERY()!;
  return {
    ...(query.ROW_LIMIT() === 0n ? {} : {
      rowWindow: {
        schemaName: str(query.SCHEMA_NAMES(0)), providerId: str(query.PROVIDER_IDS(0)),
        sourceName: str(query.SOURCE_NAMES(0)), batchId: str(query.BATCH_IDS(0)),
        offset: query.ROW_OFFSET(), limit: query.ROW_LIMIT(), totalCount: query.TOTAL_COUNT(),
        querySha256: str(query.QUERY_SHA256()), resultSha256: str(query.RESULT_SHA256()),
      },
    }),
    fileId: str(manifest.FILE_ID()).trim(),
    signatureType,
    providerPeerId: str(manifest.PROVIDER_PEER_ID()).trim(),
    providerEpmCid: str(manifest.PROVIDER_EPM_CID()).trim(),
    encrypted: encryption ? encryption.ENCRYPTED() : false,
    contentKeyId: encryption ? str(encryption.CONTENT_KEY_ID()).trim() : '',
    policyId: encryption ? str(encryption.POLICY_ID()).trim() : '',
  };
}
