// Exercise the installed renderer-independent SDK over an isolated libp2p
// WebSocket peer. All element sets and signing identities are ephemeral.
import assert from 'node:assert/strict';
import { createHash, generateKeyPairSync, sign } from 'node:crypto';
import { Builder, ByteBuffer } from 'flatbuffers';
import { createLibp2p } from 'libp2p';
import { noise } from '@libp2p/noise';
import { yamux } from '@libp2p/yamux';
import { webSockets } from '@libp2p/websockets';
import { base32 } from 'multiformats/bases/base32';
import { OMMT } from 'spacedatastandards.org/lib/js/OMM/OMM.js';
import { OCM } from 'spacedatastandards.org/lib/js/OCM/OCM.js';
import { RFMT } from 'spacedatastandards.org/lib/js/OCM/RFM.js';
import { meanElementSource } from 'spacedatastandards.org/lib/js/OCM/meanElementSource.js';
import { PNMT } from 'spacedatastandards.org/lib/js/PNM/PNM.js';
import { QRP, QRPT, QRPColumnT, QRPRowT, QRPValueT } from 'spacedatastandards.org/lib/js/QRP/main.js';
import { qrpKind } from 'spacedatastandards.org/lib/js/QRP/qrpKind.js';
import { qrpValueKind } from 'spacedatastandards.org/lib/js/QRP/qrpValueKind.js';
import { flatSqlSyncProtocolId, pnmSignaturePayload } from '@spacedatanetwork/sdn-js';
import { createSdnAp, createSdnApSnapshotSource, memoryCache, openModuleHost } from '@spacedatanetwork/sdn-js/sdn-ap';
import { ingestOmm } from '@spacedatanetwork/sdn-js/sdn-ap/core';

const sha = bytes => createHash('sha256').update(bytes).digest('hex');
const cid = bytes => base32.encode(Uint8Array.of(1, 85, 18, 32, ...Buffer.from(sha(bytes), 'hex')));
function frame(bytes) {
  const prefix = Buffer.alloc(4);
  prefix.writeUInt32LE(bytes.length);
  return Buffer.concat([prefix, bytes]);
}
function pack(id, message) {
  const b = new Builder(1024);
  b.finish(message.pack(b), id);
  return Buffer.from(b.asUint8Array());
}

const issuer = generateKeyPairSync('ed25519');
const key = issuer.publicKey.export({ format: 'der', type: 'spki' }).subarray(-32);
const publisher = { peerId: '16Uiu2HAmFixturePeer', signingKeyHex: key.toString('hex'), signingKeySHA256: sha(key) };
const profile = 'dataset-publication-offset-v1';

async function elements(time, objects = 2) {
  const gp = [], advanced = [];
  const host = await openModuleHost('ap');
  try {
    for (let i = 0; i < objects; i++) {
      const row = {
        NORAD_CAT_ID: 90100 + i, OBJECT_NAME: 'SDK FIXTURE ' + i, OBJECT_ID: '2026-99' + i + 'A', ORIGINATOR: 'SDN',
        EPOCH: new Date(time - 3600_000).toISOString().replace('Z', '000'), MEAN_MOTION: 14.7 + i * 0.2,
        ECCENTRICITY: 0.001, INCLINATION: 48 + i, RA_OF_ASC_NODE: 140, ARG_OF_PERICENTER: 40, MEAN_ANOMALY: 25,
      };
      gp.push(pack('$OMM', Object.assign(new OMMT(), row, { MEAN_ELEMENT_THEORY: 0, BSTAR: 0.0001 })));
      const mean = pack('$OMM', Object.assign(new OMMT(), row, { MEAN_ELEMENT_THEORY: 1, BTERM: 0.00012, AGOM: 0.01 }));
      const xp = (await ingestOmm(host, frame(mean))).subarray(4);
      const ap = OCM.getRootAsOCM(new ByteBuffer(xp)).unpack();
      ap.MEAN_ELEMENTS.MEAN_ELEMENT_THEORY = meanElementSource.AP;
      ap.TRAJ_REF_FRAME = Object.assign(new RFMT(), { NAME: 'TEMEOFEPOCH' });
      ap.TRAJ_FRAME_EPOCH = ap.MEAN_ELEMENTS.EPOCH;
      Object.assign(ap.PERTURBATIONS, { GRAVITY_MODEL: 'EGM2008', MAXIMUM_ZONAL_DEGREE: 8, MAXIMUM_TESSERAL_DEGREE: 8 });
      advanced.push(xp, pack('$OCM', ap));
    }
  } finally { await host.destroy?.(); }
  return { 'OMM.fbs': gp, 'OCM.fbs': advanced };
}

function publish(schema, records, time, provider = 'sdn-ap', subject = provider) {
  const sorted = [...records].sort((a, b) => sha(a).localeCompare(sha(b))).map(frame);
  const batch = time + '-sha256-' + sha(Buffer.concat(sorted));
  const rows = [];
  for (let offset = 0; offset < sorted.length; offset += 3) {
    const part = sorted.slice(offset, offset + 3), data = Buffer.concat(part);
    const manifest = cid('manifest/' + provider + '/' + schema + '/' + time + '/' + offset);
    const file = [subject, schema, batch, 'part-' + String(rows.length + 1).padStart(6, '0')].join(':');
    const signature = sign(null, pnmSignaturePayload(manifest, file), issuer.privateKey);
    const pnm = frame(pack('$PNM', Object.assign(new PNMT(), {
      CID: manifest, FILE_ID: file, PUBLISH_TIMESTAMP: new Date(time).toISOString(),
      SIGNATURE_TYPE: 'Ed25519', SIGNATURE: signature.toString('hex'),
    })));
    const row = {
      SCHEMA_NAME: schema, PROVIDER_ID: provider, SOURCE_NAME: provider, QUERY_PROFILE: profile, BATCH_ID: batch,
      OFFSET: offset, LIMIT: 3, RECORD_COUNT: part.length, BYTE_COUNT: data.length,
      SHARD_CID: cid(data), INDEX_CID: cid('index/' + manifest), MANIFEST_CID: manifest,
      SHARD_SHA256: sha(data), PNM_CID: cid(pnm), PUBLISHED_AT_MS: time, SIGNATURE: signature, SIGNATURE_TYPE: 'Ed25519',
      AVAILABILITY: 'available', BATCH_COMPLETION: 'complete', BATCH_TOTAL_RECORDS: sorted.length,
    };
    rows.push({ row, pnm, data });
  }
  const id = sha(['sdn-dataset-publication-series-v1', schema, provider, provider, batch].join('\0') + '\n' +
    rows.map(({ row: r }, i) => [i, r.RECORD_COUNT, r.SHARD_CID, r.INDEX_CID, r.MANIFEST_CID].join('\0') + '\n').join(''));
  for (const { row } of rows) row.BATCH_REVISION = id;
  return rows;
}

function page(schema, records, fields) {
  const names = Object.keys(records[0] ?? {});
  const value = v => Object.assign(new QRPValueT(), typeof v === 'string' ? { KIND: qrpValueKind.Text, TEXT_VALUE: v } :
    typeof v === 'number' ? { KIND: qrpValueKind.Int, INT_VALUE: BigInt(v) } : { KIND: qrpValueKind.Bytes, BYTES_VALUE: v });
  return frame(pack('$QRP', Object.assign(new QRPT(), {
    KIND: qrpKind.Page, SCHEMA_NAME: schema, STATUS: 0, RECORD_COUNT: records.length,
    COLUMNS: names.map(NAME => Object.assign(new QRPColumnT(), { NAME })),
    ROWS: records.map(record => Object.assign(new QRPRowT(), { CELLS: names.map(k => value(record[k])) })),
    ...fields,
  })));
}

const now = Date.now(), before = now - 3600_000;
const generation = async time => Object.entries(await elements(time)).flatMap(([schema, records]) => publish(schema, records, time));
const first = await generation(before), next = await generation(now - 1000);
const subjects = (await elements(now))['OCM.fbs'];
const unrelated = publish('OCM.fbs', subjects, now, 'other-catalog');
const mislabeled = publish('OCM.fbs', subjects, now, 'sdn-ap', 'other-catalog');
let store = first, fault = '';
let lists = 0, byCid = 0, shards = 0;
const filter = (q, field) => q.FILTERS.find(f => f.FIELD === field)?.VALUE;
function answer(op, q) {
  if (op === 'read-chunk') {
    assert.equal(q.SCHEMA_NAME, 'PNM.fbs');
    const cids = filter(q, 'CID').split(',');
    const messages = store.filter(({ row }) => cids.includes(row.PNM_CID)).map(r => r.pnm).reverse();
    if (fault === 'absent notice') messages.pop();
    byCid += messages.length;
    return Buffer.concat([page('PNM.fbs', [], { RECORD_COUNT: messages.length, TOTAL_COUNT: BigInt(messages.length) }), ...messages.map(frame)]);
  }
  assert.equal(q.PROVIDER_ID, 'sdn-ap');
  assert.equal(q.SOURCE_NAME, 'sdn-ap');
  assert.equal(filter(q, 'QUERY_PROFILE'), profile);
  assert(['OMM.fbs', 'OCM.fbs'].includes(q.SCHEMA_NAME));
  const scoped = store.filter(({ row }) => row.SCHEMA_NAME === q.SCHEMA_NAME && row.PROVIDER_ID === q.PROVIDER_ID &&
    row.SOURCE_NAME === q.SOURCE_NAME);
  if (op === 'list-published') {
    lists++;
    const index = Number(q.CURSOR || 0);
    const row = { ...scoped[index].row };
    if (q.SCHEMA_NAME === 'OCM.fbs') {
      if (fault === 'cross-dataset') Object.assign(row, unrelated[0].row);
      if (fault === 'forged summary') row.BATCH_REVISION = '0'.repeat(64);
      if (fault === 'short window') row.BATCH_TOTAL_RECORDS++;
      if (fault === 'unavailable') row.AVAILABILITY = 'unavailable';
      if (fault === 'forged notice') row.SIGNATURE = Buffer.alloc(64);
      if (fault === 'rewritten digest') row.SHARD_SHA256 = sha(changed(scoped[index].data));
    }
    return page(q.SCHEMA_NAME, [row], { TOTAL_COUNT: BigInt(scoped.length), LIMIT: 1, CURSOR: String(index),
      NEXT_CURSOR: index + 1 < scoped.length ? String(index + 1) : '' });
  }
  const match = scoped.find(({ row }) => row.SHARD_CID === q.CID && row.BATCH_ID === q.BATCH_ID);
  assert(match, 'must address the exact scoped shard');
  shards++;
  const data = ['altered body', 'rewritten digest'].includes(fault) && q.SCHEMA_NAME === 'OCM.fbs' ?
    changed(match.data) : match.data;
  const header = { ...match.row, ROLE: 'shard', BYTE_LENGTH: data.length, BYTE_OFFSET: 0 };
  if (fault === 'rewritten digest') header.SHARD_SHA256 = sha(data);
  return Buffer.concat([page(q.SCHEMA_NAME, [header]), data]);
}

function changed(bytes) {
  const data = Buffer.from(bytes);
  data[data.length - 1] ^= 1;
  return data;
}

const server = await createLibp2p({
  addresses: { listen: ['/ip4/127.0.0.1/tcp/0/ws'] }, transports: [webSockets()],
  connectionEncrypters: [noise()], streamMuxers: [yamux()], peerDiscovery: [],
});
const errors = [];
for (const op of ['list-published', 'read-chunk', 'read-shard']) {
  await server.handle(flatSqlSyncProtocolId(op), async stream => {
    try {
      let bytes = Buffer.alloc(0);
      for await (const data of stream) {
        bytes = Buffer.concat([bytes, data.subarray()]);
        if (bytes.length >= 4 && bytes.length >= 4 + bytes.readUInt32LE(0)) break;
      }
      const q = QRP.getSizePrefixedRootAsQRP(new ByteBuffer(bytes)).unpack();
      stream.send(answer(op, q));
      await stream.close();
    } catch (e) { errors.push(e); stream.abort(e); }
  });
}

const cache = memoryCache();
const address = server.getMultiaddrs()[0].toString();
const open = (store = cache) => createSdnAp({ cache: store, catalogRelay: address, publisher, now: () => now });
async function fly(h) {
  const request = { startMs: now, horizonHours: 1, stepSeconds: 600 };
  const full = await h.propagate(request);
  const catalog = await h.propagateCatalog(request);
  assert.deepEqual(catalog.refusals, []);
  assert.deepEqual(catalog.ephemerides, full);
  return full;
}
const client = await open();
try {
  await client.restore();
  assert.deepEqual([lists, byCid, shards], [0, 0, 0]);
  const one = await client.sync();
  assert.deepEqual(errors, []);
  assert.equal(one.source, 'peer', one.offline);
  assert.equal(one.issued, before);
  assert.equal(one.partial, false);
  assert.deepEqual([lists, byCid, shards], [3, 3, 3]);
  const original = await fly(client);
  assert.equal(original.length, 6);
  store = [...unrelated, ...first];
  assert.equal((await client.sync()).issued, before);
  assert.deepEqual(await fly(client), original);
  const saved = await cache.read();
  store = [...unrelated, ...next];
  for (const [name, message] of [
    ['cross-dataset', /wrong publication lane/], ['forged summary', /revision disagrees/],
    ['short window', /revision disagrees/], ['unavailable', /unavailable/], ['absent notice', /missing publication notice/],
    ['forged notice', /signed notice disagrees/], ['altered body', /wrong shard identity/],
    ['rewritten digest', /no matching signed publication/],
  ]) {
    fault = name;
    const failed = await client.sync();
    assert(failed.refused && failed.partial, fault);
    assert.match(failed.offline, message, fault);
    assert.equal(failed.source, 'cache');
    assert.deepEqual(await cache.read(), saved);
    assert.deepEqual(await fly(client), original);
  }
  fault = '';
  store = [...next.filter(r => r.row.SCHEMA_NAME === 'OMM.fbs'), ...mislabeled];
  assert.match((await client.sync()).offline, /signed notice disagrees/);
  assert.deepEqual(await cache.read(), saved);
  store = [...next.filter(r => r.row.SCHEMA_NAME === 'OMM.fbs'), ...first.filter(r => r.row.SCHEMA_NAME === 'OCM.fbs')];
  assert.match((await client.sync()).offline, /inconsistent/);
  assert.deepEqual(await cache.read(), saved);
  store = [...unrelated, ...next, ...first];
  const two = await client.sync();
  assert.equal(two.issued, now - 1000, two.offline);
  const latest = await fly(client);
  assert.equal(latest.length, 6);
  assert.notDeepEqual(latest, original);
  store = first;
  assert.match((await client.sync()).offline, /older catalog/);
  assert.deepEqual(await fly(client), latest);
  const exact = memoryCache();
  const snapshots = createSdnApSnapshotSource({ cache: exact, catalogRelay: address, publisher, now: () => now });
  const wire = (rows, schema) => Uint8Array.from(Buffer.concat(rows.filter(x => x.row.SCHEMA_NAME === schema).map(x => x.data)));
  function checkEdition(snapshot, rows, issued, objects) {
    assert.equal(snapshot.issued, issued);
    assert.equal(snapshot.peerId, publisher.peerId);
    assert.equal(snapshot.objects, objects);
    assert.equal(snapshot.validUntil, issued - 3600_000 + 7 * 86400_000);
    assert.deepEqual(snapshot.omm, wire(rows, 'OMM.fbs'));
    assert.deepEqual(snapshot.ocm, wire(rows, 'OCM.fbs'));
  }
  try {
    assert.equal(await snapshots.restore(), null);
    store = first;
    const loaded = await snapshots.sync();
    checkEdition(loaded, first, before, 2);
    loaded.ocm.fill(0);
    checkEdition(await snapshots.restore(), first, before, 2);
    store = [...next.filter(r => r.row.SCHEMA_NAME === 'OMM.fbs'), ...first.filter(r => r.row.SCHEMA_NAME === 'OCM.fbs')];
    await assert.rejects(snapshots.sync(), /inconsistent/);
    checkEdition(await snapshots.restore(), first, before, 2);
    store = [...unrelated, ...next, ...first];
    checkEdition(await snapshots.sync(), next, now - 1000, 2);
    store = first;
    await assert.rejects(snapshots.sync(), /older catalog/);
    const final = await elements(now);
    const oneGp = final['OMM.fbs'].slice(0, 1), pair = final['OCM.fbs'].slice(0, 2);
    const edition = records => [...publish('OMM.fbs', oneGp, now), ...publish('OCM.fbs', records, now)];
    store = edition([pair[0], pair[0]]);
    await assert.rejects(snapshots.sync(), /duplicate advanced member/);
    store = edition([pair[0]]);
    await assert.rejects(snapshots.sync(), /incomplete GP/);
    checkEdition(await snapshots.restore(), next, now - 1000, 2);
    store = edition(pair);
    checkEdition(await snapshots.sync(), store, now, 1);
  } finally { await snapshots.close(); }
  const last = store;

  // A new issue of 10 objects lands window by window: 4 GP windows, 7 advanced
  // ones. A serving node lists the windows it holds without a completion
  // until the last one is there.
  const issued = now - 500;
  const large = Object.entries(await elements(issued, 10)).flatMap(([schema, records]) => publish(schema, records, issued));
  const lane = (rows, schema) => rows.filter(r => r.row.SCHEMA_NAME === schema);
  const landing = (schema, windows, at) => lane(large, schema).slice(0, windows).map(r => {
    const row = { ...r.row, BATCH_COMPLETION: '', BATCH_REVISION: '', BATCH_TOTAL_RECORDS: 0, PUBLISHED_AT_MS: at };
    return { ...r, row };
  });
  const gp = lane(large, 'OMM.fbs'), advanced = lane(large, 'OCM.fbs');
  assert.deepEqual([gp.length, advanced.length], [4, 7]);
  const arriving = memoryCache();
  const following = createSdnApSnapshotSource({ cache: arriving, catalogRelay: address, publisher, now: () => now });
  const reader = await open(memoryCache());
  try {
    for (const [name, at, state, rows, gpLane] of [
      ['GP landing', issued, 'arriving', landing('OMM.fbs', 2, issued), { windows: 2, complete: false }],
      ['4 of 7 windows', issued, 'arriving', [...gp, ...landing('OCM.fbs', 4, issued)], { windows: 4, complete: true }],
    ]) {
      store = [...rows, ...first];
      const newer = { issued, state, lastWindowAt: at,
        lanes: { omm: gpLane, ocm: { windows: rows.length - gpLane.windows, complete: false } } };
      const kept = await following.sync();
      checkEdition(kept, first, before, 2);
      assert.deepEqual(kept.newer, newer, name);
      const synced = await reader.sync();
      assert.deepEqual([synced.source, synced.issued, synced.offline], ['peer', before, null], name);
      assert.deepEqual(synced.newer, newer, name);
      assert.deepEqual(reader.status().newer, newer, name);
    }
    // The same 4 windows, and no other for an hour: broken off.
    const later = createSdnApSnapshotSource({ cache: memoryCache(), catalogRelay: address, publisher, now: () => now + 3600_000 });
    try {
      const kept = await later.sync();
      checkEdition(kept, first, before, 2);
      assert.equal(kept.newer.state, 'stopped');
    } finally { await later.close(); }
    // The relay retired the old GP set: neither issue is complete in both lanes.
    const image = await arriving.read();
    store = [...gp, ...landing('OCM.fbs', 4, issued), ...lane(first, 'OCM.fbs')];
    await assert.rejects(following.sync(), /no issue is complete in both lanes; the newest is still arriving \(OMM 4 windows, complete; OCM 4 windows, incomplete\)/);
    assert.deepEqual(await arriving.read(), image);
    checkEdition(await following.restore(), first, before, 2);
    // The last windows land: the new issue is read, whole.
    store = [...large, ...first];
    const replaced = await following.sync();
    checkEdition(replaced, large, issued, 10);
    assert.equal(replaced.newer, null);
    const synced = await reader.sync();
    assert.deepEqual([synced.source, synced.issued, synced.offline, synced.newer], ['peer', issued, null, null]);
  } finally {
    await reader.close();
    await following.close();
  }
  store = last;
  assert.deepEqual(errors, []);
  await server.stop();
  const offline = createSdnApSnapshotSource({ cache: exact, publisher, now: () => now });
  try {
    checkEdition(await offline.restore(), store, now, 1);
    const image = await exact.read();
    const changedWire = { ...image, ocm: changed(image.ocm) };
    await exact.write(changedWire);
    await assert.rejects(offline.restore(), /no matching signed publication/);
    await exact.write(image);
    const old = createSdnApSnapshotSource({ cache: exact, publisher, now: () => now + 7 * 86400_000 });
    try { await assert.rejects(old.restore(), /element outside/); }
    finally { await old.close(); }
  } finally { await offline.close(); }
  const empty = await open(memoryCache());
  try {
    const unavailable = await empty.sync();
    assert.equal(unavailable.source, 'none');
    assert(unavailable.refused && unavailable.partial && unavailable.offline);
    assert.equal(empty.status().epochStoreLoaded, false);
  } finally { await empty.close(); }
  const restored = await createSdnAp({ cache, transport: null, now: () => now });
  try { await restored.restore(); assert.deepEqual(await fly(restored), latest); }
  finally { await restored.close(); }
  console.log('PASS scoped signed batches, an issue still landing or broken off, interleaved publisher datasets, failed replacements, replay and offline restart');
} finally {
  await client.close();
  await server.stop();
}
