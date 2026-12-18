// Assembled beside the upstream reader by scripts/build-package-entry.mjs.
// The serving libp2p peer is authenticated by its multiaddr. The catalog
// publisher, independently, must sign every part with the pinned EPM key.
import { Builder, ByteBuffer } from 'flatbuffers';
import { PNM } from 'spacedatastandards.org/lib/js/PNM/PNM.js';
import { PNV, PNVT } from 'spacedatastandards.org/lib/js/PNV/PNV.js';
import { PNVEntryT } from 'spacedatastandards.org/lib/js/PNV/PNVEntry.js';
import { pnvAttribution } from 'spacedatastandards.org/lib/js/PNV/pnvAttribution.js';
import { pnvKeySource } from 'spacedatastandards.org/lib/js/PNV/pnvKeySource.js';
import { catalogLanes } from './src/core.mjs';
import { concat, DAY_MS, sizePrefixed } from './src/frames.mjs';
import { CATALOG_PUBLISHER } from './src/gateway.mjs';
import { sha256Hex } from './src/modules.mjs';
import { verifyPnmSignature, verifyPublication } from './src/publication.mjs';

// Host-01 follows this publisher's signed publication feed.
const RELAY = '/dns4/sdn.spaceaware.io/tcp/443/tls/ws/p2p/16Uiu2HAmNpWvv4aG4U67cex3LfUJpdrXKXbvcxn6Gm33RPM3MTCf';
const SCOPE = Object.freeze({ providerId: 'sdn-ap', sourceName: 'sdn-ap', queryProfile: 'dataset-publication-offset-v1' });
const batchPattern = /^(\d{13})-sha256-([a-f0-9]{64})$/;
const hex = bytes => Array.from(bytes, b => b.toString(16).padStart(2, '0')).join('');

function requireMatch(ok, message) {
  if (!ok) throw new Error('SDN-AP publication: ' + message);
}
const matches = (row, lane) => row.providerId === lane.providerId && row.sourceName === lane.sourceName &&
  row.queryProfile === lane.queryProfile;

// DatasetPublicationSeriesID uses the part ordinal and actual record count,
// as in RecordFollowedDatasetPublicationCompletion. Verify physical offsets
// and window limits separately before computing the producer's revision.
async function revision(lane, batch, rows) {
  const fields = ['sdn-dataset-publication-series-v1', lane.schema, lane.providerId, lane.sourceName, batch];
  const lines = rows.map((r, i) => [i, r.recordCount, r.shardCid, r.indexCid, r.manifestCid].join('\0'));
  return sha256Hex(new TextEncoder().encode([fields.join('\0'), ...lines, ''].join('\n')));
}

async function latest(client, lane, context) {
  let cursor = '', seen = 0, total, issued = 0;
  const rows = [];
  do {
    const page = await client.listFlatSqlPublished({ ...lane, cursor, limit: 1000, includeUnavailable: true });
    total ??= page.totalCount;
    requireMatch(page.schema === lane.schema && page.totalCount === total && Number.isSafeInteger(total) &&
      total > 0 && page.publications.length, 'missing or changing publication list');
    for (const row of page.publications) {
      requireMatch(matches(row, lane) && row.schemaName === lane.schema, 'wrong publication lane');
      const match = batchPattern.exec(row.batchId);
      requireMatch(match, 'invalid catalog batch');
      const time = Number(match[1]);
      if (time > issued) { rows.length = 0; issued = time; }
      if (time === issued) rows.push(row);
    }
    seen += page.publications.length;
    cursor = page.nextCursor;
    requireMatch(cursor ? cursor === String(seen) && seen < total : seen === total, 'incomplete publication list');
  } while (cursor);

  const now = context.now();
  requireMatch(issued <= now && issued >= now - context.cacheDays * DAY_MS, 'expired or future generation');
  rows.sort((a, b) => a.offset - b.offset);
  const first = rows[0];
  let count = 0;
  for (const [i, r] of rows.entries()) {
    requireMatch(r.batchId === first.batchId && r.batchCompletion === 'complete' &&
      r.batchRevision === first.batchRevision && r.batchTotalRecords === first.batchTotalRecords &&
      r.availability === 'available', 'conflicting, unavailable or incomplete revision');
    requireMatch(r.offset === count && Number.isSafeInteger(r.limit) && r.limit > 0 && r.limit <= 50_000 &&
      Number.isSafeInteger(r.recordCount) && r.recordCount > 0 &&
      (i + 1 === rows.length ? r.recordCount < r.limit : r.recordCount === r.limit), 'invalid shard window');
    requireMatch(r.shardCid && r.manifestCid && r.pnmCid && /^[a-f0-9]{64}$/.test(r.shardSha256) &&
      Number.isSafeInteger(r.byteCount) && r.byteCount > 0 && r.byteCount <= 64 * 1024 * 1024, 'invalid shard metadata');
    count += r.recordCount;
  }
  requireMatch(count === first.batchTotalRecords && await revision(lane, first.batchId, rows) === first.batchRevision,
    'published revision disagrees with its windows');
  return { rows, count };
}

// read-chunk returns records keyed by the CID of the bytes actually read.
// Keep the original signed envelope, including its exact publisher FILE_ID.
async function notices(client, target, lane, publisher, rows, now) {
  requireMatch(publisher?.peerId && /^[a-f0-9]{64}$/.test(publisher.signingKeyHex), 'missing pinned Ed25519 publisher');
  const raw = Uint8Array.from(publisher.signingKeyHex.match(/../g), s => parseInt(s, 16));
  requireMatch(await sha256Hex(raw) === publisher.signingKeySHA256, 'wrong publisher key fingerprint');
  const entries = [];
  for (let start = 0; start < rows.length; start += 512) {
    const window = rows.slice(start, start + 512);
    const chunk = await client.readFlatSqlRecordsByCid({ ...target, schema: 'PNM.fbs', cids: window.map(r => r.pnmCid) });
    const records = new Map(chunk.header.results.map((result, i) => [result.cid, chunk.records[i]]));
    requireMatch(chunk.header.schema === 'PNM.fbs' && records.size === window.length, 'missing publication notice');
    for (const row of window) {
      const frame = records.get(row.pnmCid);
      requireMatch(frame?.length >= 12 && new DataView(frame.buffer, frame.byteOffset).getUint32(0, true) === frame.length - 4 &&
        PNM.bufferHasIdentifier(new ByteBuffer(frame.subarray(4))), 'invalid $PNM or notice CID');
      const message = PNM.getSizePrefixedRootAsPNM(new ByteBuffer(frame));
      const fileId = 'sdn-ap:' + lane.schema + ':' + row.batchId + ':part-' + String(entries.length + 1).padStart(6, '0');
      requireMatch(message.FILE_ID() === fileId && message.CID() === row.manifestCid &&
        row.signatureType === 'Ed25519' && row.signature?.length === 64 &&
        message.SIGNATURE_TYPE() === row.signatureType && message.SIGNATURE() === hex(row.signature),
        'signed notice disagrees with its listed shard');
      await verifyPnmSignature(fileId, row.manifestCid, row.signature, raw);
      entries.push(Object.assign(new PNVEntryT(), {
        PUBLISHER_PEER_ID: publisher.peerId, STANDARD: lane.schema.split('.')[0], SCHEMA_NAME: lane.schema,
        FILE_ID: fileId, CID: row.manifestCid, PUBLISHED_AT_MS: BigInt(row.publishedAtMs),
        ATTRIBUTION: pnvAttribution.Relayed, KEY_SOURCE: pnvKeySource.OperatorTrust,
        SIGNATURE: row.signature, SIGNATURE_TYPE: row.signatureType, SIGNATURE_VERIFIED: true,
        PUBLISHER_KEY: Uint8Array.of(8, 1, 18, 32, ...raw), PNM_BYTES: frame,
      }));
    }
  }
  const b = new Builder(1024);
  const result = Object.assign(new PNVT(), { VERIFIER_PEER_ID: client.peerId, GENERATED_AT_MS: BigInt(now), ENTRIES: entries });
  PNV.finishPNVBuffer(b, result.pack(b));
  return b.asUint8Array();
}

async function readShard(client, lane, row) {
  const { header: h, streamBytes } = await client.readFlatSqlPublishedShard({
    ...lane, batchId: row.batchId, cid: row.shardCid,
  });
  requireMatch(h.role === 'shard' && matches(h, lane) && h.schema === lane.schema && h.batchId === row.batchId &&
    h.cid === row.shardCid && h.manifestCid === row.manifestCid && h.pnmCid === row.pnmCid &&
    h.shardSha256 === row.shardSha256 && h.rowCount === row.recordCount && h.byteOffset === 0 &&
    h.byteCount === row.byteCount && h.byteLength === row.byteCount && streamBytes.length === row.byteCount &&
    await sha256Hex(streamBytes) === row.shardSha256, 'wrong shard identity or content');
  const id = '$' + lane.schema.slice(0, -4);
  let size = 0, records = 0;
  for (const record of sizePrefixed(streamBytes)) {
    requireMatch(record.length % 4 === 0 && String.fromCharCode(...record.subarray(4, 8)) === id, 'wrong record schema');
    size += record.length + 4;
    records++;
  }
  requireMatch(size === streamBytes.length && records === row.recordCount, 'wrong record count or framing');
  return streamBytes;
}

function publishedLane(client, target, publisher, standard) {
  const lane = { ...target, ...SCOPE, schema: standard + '.fbs' };
  return { async pull(context) {
    const { rows, count } = await latest(client, lane, context);
    const notice = await notices(client, target, lane, publisher, rows, context.now());
    const parts = [];
    for (const row of rows) parts.push(await readShard(client, lane, row));
    const wire = parts.length === 1 ? parts[0] : concat(parts);
    const publication = await verifyPublication({ wire, notice, standard, publisher, peerId: publisher.peerId,
      nowMs: context.now(), cacheDays: context.cacheDays, cached: context.cached });
    const seed = standard === 'OMM' ? { ...publication, wire, count } : null;
    return { [standard.toLowerCase()]: wire, notice: publication.notice, issued: publication.issued, peerId: publication.peerId, seed };
  } };
}

export function publishedCatalogTransport({ catalogRelay = RELAY, catalogClient, publisher = CATALOG_PUBLISHER }, loadClient) {
  const peer = /\/p2p\/([1-9A-HJ-NP-Za-km-z]+)$/.exec(catalogRelay)?.[1];
  requireMatch(peer, 'the catalog relay must identify a libp2p peer');
  const target = { targetPeerId: peer, candidateAddrs: [catalogRelay] };
  let session;
  function connect() {
    session ??= loadClient().then(sdk => sdk.createDefaultLibp2pFlatSqlSyncClient(target.candidateAddrs))
      .catch(error => { session = null; throw error; });
    return session;
  }
  return { kind: 'published', async pull(context) {
    const client = catalogClient ?? await connect();
    return catalogLanes({
      omm: publishedLane(client, target, publisher, 'OMM'),
      ocm: publishedLane(client, target, publisher, 'OCM'),
    }).pull(context);
  }, async close() {
    if (!session) return;
    const client = await session.catch(() => null);
    session = null;
    await client?.stop();
  } };
}

export function bindCatalog(createReader, loadClient) {
  return async function createSdnAp(options = {}) {
    if (options.transport !== undefined || options.gateways !== undefined) return createReader(options);
    const transport = publishedCatalogTransport(options, loadClient);
    const reader = await createReader({ ...options, transport });
    return { ...reader, async close() {
      try { await reader.close(); } finally { await transport.close(); }
    } };
  };
}
