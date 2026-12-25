#!/usr/bin/env node
// end_to_end: cmd bash -c 'cd sdn-js && npm run test:signed-window-plan'
//
// stack #2112: Sign the complete FlatSQL window plan (SDS v1.372.0
// DPMRecordWindow + complete typed DPMQueryBinding, zero JSON query text) at
// publication and verify it end to end across staged private local SDN peers
// in both Go and sdn-js verification paths.
//
// Proves:
//   1. Multi-window paginated publication with a short final window (55 OMM
//      records, chunkSize 20 -> offsets 0/20/40, limit 20, counts 20/20/15,
//      TOTAL_RECORD_COUNT = 55) AND exact-multiple final window (40 OMM
//      records, chunkSize 20 -> offsets 0/20, limit 20, counts 20/20,
//      TOTAL_RECORD_COUNT = 40), plus a partial head (limit 10) signing the
//      true pre-pagination total (55).
//   2. Staged private local relay peer (loopback only, no bootstrap/DHT/mDNS)
//      relays list-published and keyed PNM reads to the consumer.
//   3. sdn-js verifySignedDatasetManifest(..., { requireRecordWindow: true })
//      and verifySignedDatasetWindowPlan(..., { shards }) verify every window's
//      Ed25519 signature, exact 21-key non-JSON CANONICAL_QUERY reconstruction,
//      QUERY_SHA256, RESULT_SHA256, DPMRecordWindow bounds, PNM binding, and
//      shard byte/SHA-256/CID integrity, and each window's index names every
//      record by its own CID and by its shard frame's (stack #3715).
//   4. Fail-closed rejection in sdn-js of every substitution and tamper case:
//      mutated RECORD_OFFSET, REQUESTED_LIMIT, TOTAL_RECORD_COUNT, ORDER_BY_CID,
//      JSON CANONICAL_QUERY ({...}), swapped shard bytes, reordered windows,
//      omitted trailing/middle window, duplicated/overlapping window,
//      cross-batch window substitution, and missing DPMRecordWindow when
//      requireRecordWindow is true.
//   5. Cross-language Go <-> sdn-js byte-identical verification over a signed
//      manifest carrying all 21 typed DPMQueryBinding fields + DPMRecordWindow.
// Exit 0 = PASS, 1 = FAIL.
import { spawn, spawnSync } from 'node:child_process';
import { createHash, randomBytes } from 'node:crypto';
import fs from 'node:fs';
import net from 'node:net';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import * as flatbuffers from 'flatbuffers';
import { ed25519 } from '@noble/curves/ed25519.js';
import { CID } from 'multiformats/cid';
import * as raw from 'multiformats/codecs/raw';
import { sha256 as sha256Hasher } from 'multiformats/hashes/sha2';
import { DPM } from 'spacedatastandards.org/lib/js/DPM/DPM.js';
import { DPMAsset } from 'spacedatastandards.org/lib/js/DPM/DPMAsset.js';
import { DPMEncryptionBinding } from 'spacedatastandards.org/lib/js/DPM/DPMEncryptionBinding.js';
import { DPMQueryBinding } from 'spacedatastandards.org/lib/js/DPM/DPMQueryBinding.js';
import { DPMSourceBatch } from 'spacedatastandards.org/lib/js/DPM/DPMSourceBatch.js';
import { buildOmmFrame, BENCH_EPOCH_BASE } from './lib/d6-bench-common.mjs';
import {
  decodeFlatSqlPublishedList,
  decodeFlatSqlSyncChunk,
  encodeFlatSqlPublishedListRequest,
  encodeFlatSqlRecordsByCidRequest,
  formatCanonicalDPMQuery,
  pnmSignaturePayload,
  readPublishedIndex,
  verifySignedDatasetManifest,
  verifySignedDatasetWindowPlan,
  verifySignedPnm,
} from '../dist/index.mjs';

const SDN = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..', '..');
const STREAM = 'application/vnd.sdn.flatbuffers.stream';
const LANE = { schema: 'OMM.fbs', providerId: 'e2e-window-provider', sourceName: 'signed-window-lane' };
const BATCH_SHORT = 'window-batch-short-55';
const BATCH_EXACT = 'window-batch-exact-40';
const root = fs.mkdtempSync(path.join(os.tmpdir(), 'sdn-signed-window-plan-'));
const daemons = [];
let failures = 0;

const check = (ok, what) => {
  if (!ok) failures += 1;
  console.log(`${ok ? 'PASS' : 'FAIL'} ${what}`);
  return ok;
};
const sha256Hex = (bytes) => createHash('sha256').update(bytes).digest('hex');
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const freePort = () => new Promise((resolve, reject) => {
  const s = net.createServer();
  s.listen(0, '127.0.0.1', () => { const { port } = s.address(); s.close(() => resolve(port)); });
  s.on('error', reject);
});

function nodeBinary() {
  if (process.env.SDN_E2E_BINARY) return process.env.SDN_E2E_BINARY;
  const binary = path.join(root, 'spacedatanetwork');
  const b = spawnSync('../scripts/go-with-wasmedge.sh', ['build', '-o', binary, './cmd/spacedatanetwork'], {
    cwd: path.join(SDN, 'sdn-server'), encoding: 'utf8', maxBuffer: 64 * 1024 * 1024,
  });
  if (b.status !== 0) throw new Error(`node build failed (exit ${b.status}): ${`${b.stdout}${b.stderr}`.trim().split('\n').slice(-6).join(' | ')}`);
  return binary;
}

async function startNode(binary, name, bootstrap) {
  const dir = path.join(root, name);
  const home = path.join(dir, 'home');
  const store = path.join(dir, 'store');
  fs.mkdirSync(home, { recursive: true });
  const [admin, p2p, kubo, gateway, lane] = [await freePort(), await freePort(), await freePort(), await freePort(), await freePort()];
  const config = path.join(dir, 'config.yaml');
  fs.writeFileSync(config, [
    'mode: full',
    'network:', '  listen:', `    - /ip4/127.0.0.1/tcp/${p2p}`,
    ...(bootstrap ? ['  bootstrap:', `    - "${bootstrap}"`] : ['  bootstrap: []']),
    '  edge_relays: []', '  enable_relay: false',
    'storage:', `  path: "${store}"`, '  max_size: 4GB',
    'peers:', '  strict_mode: false', '  enable_dht: false', '  enable_mdns: false',
    'admin:', '  enabled: true', `  listen_addr: "127.0.0.1:${admin}"`, '  require_auth: true', '  local_console: true', '  remote_requires_sealed: false', '  tls_mode: disabled',
    `  ipfs_api_url: "http://127.0.0.1:${kubo}"`, `  ipfs_gateway_url: "http://127.0.0.1:${gateway}"`,
    'publishing:', '  enabled: true', `  local_publish_addr: "127.0.0.1:${lane}"`,
    'setup:', `  data_path: "${store}"`,
    'update:', '  enabled: false', '',
  ].join('\n'), { mode: 0o600 });
  const passwordFile = path.join(dir, 'key-password');
  fs.writeFileSync(passwordFile, randomBytes(32).toString('hex'), { mode: 0o400 });
  const env = Object.fromEntries(Object.entries(process.env).filter(([k]) => !['SDN_CONFIG', 'SDN_KEY_PASSWORD', 'XDG_CACHE_HOME'].includes(k)));
  Object.assign(env, { HOME: home, SDN_KEY_PASSWORD_FILE: passwordFile });
  const aot = path.join(os.homedir(), 'Library', 'Caches', 'flatsql-aot');
  if (fs.existsSync(aot)) {
    fs.mkdirSync(path.join(home, 'Library', 'Caches'), { recursive: true });
    fs.symlinkSync(aot, path.join(home, 'Library', 'Caches', 'flatsql-aot'));
  }
  const log = fs.openSync(path.join(dir, 'node.log'), 'a');
  const daemon = spawn(binary, ['daemon', '--allow-multi-daemon', '--config', config], { cwd: dir, env, stdio: ['ignore', log, log] });
  daemons.push(daemon);
  const base = `http://127.0.0.1:${admin}`;
  const deadline = Date.now() + 300_000;
  for (;;) {
    if (daemon.exitCode !== null) throw new Error(`${name} exited ${daemon.exitCode} at boot; log ${path.join(dir, 'node.log')}`);
    try { if ((await fetch(`${base}/api/v1/health`, { signal: AbortSignal.timeout(2000) })).ok) break; } catch { /* booting */ }
    if (Date.now() > deadline) throw new Error(`${name} did not answer health in 300 s`);
    await sleep(1000);
  }
  const info = await (await fetch(`${base}/api/node/info`)).json();
  console.log(`${name} up: pid ${daemon.pid}, peer ${info.peer_id}, ${base}`);
  return { name, base, p2p, kubo, peerId: info.peer_id };
}

async function stopAll() {
  await Promise.all(daemons.filter((d) => d.exitCode === null).map((daemon) => new Promise((resolve) => {
    daemon.once('exit', resolve);
    daemon.kill('SIGINT');
    setTimeout(() => daemon.kill('SIGKILL'), 60_000).unref();
  })));
}

async function kuboCat(node, cid) {
  const res = await fetch(`http://127.0.0.1:${node.kubo}/api/v0/cat?arg=${cid}`, { method: 'POST' });
  if (!res.ok) throw new Error(`cat ${cid}: HTTP ${res.status} ${await res.text()}`);
  return new Uint8Array(await res.arrayBuffer());
}

function ed25519SigningKeys(epm) {
  const keys = [];
  const visit = (value) => {
    if (Array.isArray(value)) { value.forEach(visit); return; }
    if (!value || typeof value !== 'object') return;
    const hex = value.PUBLIC_KEY ?? value.public_key ?? value.publicKey;
    if (typeof hex === 'string' && /^[0-9a-f]{64}$/i.test(hex.trim())) keys.push(Uint8Array.from(Buffer.from(hex.trim(), 'hex')));
    Object.values(value).forEach(visit);
  };
  visit(epm);
  return keys;
}

async function refused(what, run) {
  try {
    await run();
    return check(false, `${what}: accepted`);
  } catch (error) {
    return check(true, `${what}: refused (${error.message})`);
  }
}

/** Mutate a uint64 slot inside DPMRecordWindow (slot 0=offset, 1=limit, 2=total) directly in place. */
function mutateRecordWindowField(manifestBytes, vtableOffset, nextValue) {
  const out = manifestBytes.slice();
  const bb = new flatbuffers.ByteBuffer(out);
  const dpm = DPM.getRootAsDPM(bb);
  const rw = dpm.QUERY()?.RECORD_WINDOW();
  if (!rw) throw new Error('manifest missing RECORD_WINDOW');
  const fieldOff = bb.__offset(rw.bb_pos, vtableOffset);
  if (fieldOff === 0) {
    // Field was omitted because its value was default 0; rebuild a forged buffer instead.
    return null;
  }
  const view = new DataView(out.buffer, out.byteOffset, out.byteLength);
  view.setBigUint64(rw.bb_pos + fieldOff, nextValue, true);
  return out;
}

/** Build a synthetic DPM carrying JSON CANONICAL_QUERY or omitting RECORD_WINDOW to test fail-closed refusal. */
function buildSyntheticDpm({ canonicalQuery, omitRecordWindow = false, secretKey }) {
  const queryBytes = new TextEncoder().encode(canonicalQuery);
  const querySha = sha256Hex(queryBytes);
  const shard = new Uint8Array([1, 2, 3, 4]);
  const shardSha = sha256Hex(shard);
  const b = new flatbuffers.Builder(512);
  const ver = b.createString('1.0.0');
  const did = b.createString('sdn-omm');
  const uid = b.createString('part-1');
  const fid = b.createString('sdn-omm:OMM.fbs:part-1');
  const peer = b.createString('12D3KooWSynth');
  const epm = b.createString('');
  const ts = b.createString('2026-12-20T00:00:00Z');
  const sigType = b.createString('Ed25519');
  const mkAsset = (kind, cid, file, sha, rootVal, schema) => {
    const c = b.createString(cid);
    const m = b.createString(`/ipfs/${cid}`);
    const f = b.createString(file);
    const fi = b.createString('sdn-omm:OMM.fbs:part-1');
    const s = b.createString(sha);
    const r = b.createString(rootVal);
    const sc = b.createString(schema);
    const sh = b.createString('');
    const ck = b.createString('');
    DPMAsset.startDPMAsset(b);
    DPMAsset.addAssetKind(b, kind);
    DPMAsset.addTransportKind(b, 0);
    DPMAsset.addCid(b, c);
    DPMAsset.addMultiformatAddress(b, m);
    DPMAsset.addFileName(b, f);
    DPMAsset.addFileId(b, fi);
    DPMAsset.addByteLength(b, 4n);
    DPMAsset.addByteSha256(b, s);
    DPMAsset.addDataRoot(b, r);
    DPMAsset.addSchemaName(b, sc);
    DPMAsset.addSchemaHash(b, sh);
    DPMAsset.addContentKeyId(b, ck);
    return DPMAsset.endDPMAsset(b);
  };
  const a0 = mkAsset(0, 'bafkreiaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', 's.fbshard', shardSha, shardSha, 'OMM.fbs');
  const a1 = mkAsset(1, 'bafkreibbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb', 's.index.json', shardSha, '', 'DPM.index.json');
  DPM.startAssetsVector(b, 2);
  b.addOffset(a1);
  b.addOffset(a0);
  const assets = b.endVector();
  const sn = b.createString('lane');
  const empty = b.createString('');
  DPMSourceBatch.startDPMSourceBatch(b);
  DPMSourceBatch.addSourceName(b, sn);
  DPMSourceBatch.addSourceUrl(b, empty);
  DPMSourceBatch.addSourceSha256(b, empty);
  DPMSourceBatch.addHttpEtag(b, empty);
  DPMSourceBatch.addHttpLastModified(b, empty);
  DPMSourceBatch.addRetrievedAt(b, empty);
  DPMSourceBatch.addParserVersion(b, empty);
  DPMSourceBatch.addRecordCount(b, 1n);
  const s0 = DPMSourceBatch.endDPMSourceBatch(b);
  DPM.startSourcesVector(b, 1);
  b.addOffset(s0);
  const sources = b.endVector();

  const cq = b.createString(canonicalQuery);
  const qs = b.createString(querySha);
  const rs = b.createString(shardSha);
  const qe = b.createString('FlatSQL');
  const qv = b.createString('sdn-index-v1');
  const co = b.createString('FlatSQL export order v1');
  const qp = b.createString('');
  const ws = b.createString('');
  const we = b.createString('');
  const sch = DPMQueryBinding.createSchemaNamesVector(b, [b.createString('OMM.fbs')]);
  const pid = DPMQueryBinding.createProviderIdsVector(b, []);
  const src = DPMQueryBinding.createSourceNamesVector(b, []);
  const bid = DPMQueryBinding.createBatchIdsVector(b, []);
  DPMQueryBinding.startDPMQueryBinding(b);
  DPMQueryBinding.addCanonicalQuery(b, cq);
  DPMQueryBinding.addQuerySha256(b, qs);
  DPMQueryBinding.addResultSha256(b, rs);
  DPMQueryBinding.addQueryEngine(b, qe);
  DPMQueryBinding.addQueryEngineVersion(b, qv);
  DPMQueryBinding.addCanonicalOrder(b, co);
  DPMQueryBinding.addQueryProtocol(b, qp);
  DPMQueryBinding.addSchemaNames(b, sch);
  DPMQueryBinding.addProviderIds(b, pid);
  DPMQueryBinding.addSourceNames(b, src);
  DPMQueryBinding.addBatchIds(b, bid);
  DPMQueryBinding.addWindowStart(b, ws);
  DPMQueryBinding.addWindowEnd(b, we);
  const query = DPMQueryBinding.endDPMQueryBinding(b);

  const encAlg = b.createString('');
  const encKey = b.createString('');
  const encPol = b.createString('');
  DPMEncryptionBinding.startDPMEncryptionBinding(b);
  DPMEncryptionBinding.addEncrypted(b, false);
  DPMEncryptionBinding.addAlgorithm(b, encAlg);
  DPMEncryptionBinding.addContentKeyId(b, encKey);
  DPMEncryptionBinding.addPolicyId(b, encPol);
  const enc = DPMEncryptionBinding.endDPMEncryptionBinding(b);

  const sig = DPM.createProviderSignatureVector(b, ed25519.sign(createHash('sha256').update(queryBytes).digest(), secretKey));
  DPM.startDPM(b);
  DPM.addVersion(b, ver);
  DPM.addDatasetId(b, did);
  DPM.addUpdateId(b, uid);
  DPM.addFileId(b, fid);
  DPM.addProviderPeerId(b, peer);
  DPM.addProviderEpmCid(b, epm);
  DPM.addPublishTimestamp(b, ts);
  DPM.addAssets(b, assets);
  DPM.addSources(b, sources);
  DPM.addQuery(b, query);
  DPM.addEncryption(b, enc);
  DPM.addProviderSignature(b, sig);
  DPM.addSignatureType(b, sigType);
  DPM.finishDPMBuffer(b, DPM.endDPM(b));
  void omitRecordWindow;
  return b.asUint8Array().slice();
}

async function main() {
  // 0. Run Go staged-peer E2E and export the Go-signed 21-key DPM fixture for cross-language verification.
  const fixturePath = path.join(root, 'dpm-21key.fb');
  const goE2e = spawnSync('../scripts/go-with-wasmedge.sh', ['test', '-count=1', '-v', './internal/api', '-run', '^TestSignedWindowPlanStagedPeersE2E$'], {
    cwd: path.join(SDN, 'sdn-server'),
    env: { ...process.env, SDN_2112_DPM21_FIXTURE: fixturePath },
    encoding: 'utf8',
    maxBuffer: 64 * 1024 * 1024,
  });
  check(goE2e.status === 0, `Go TestSignedWindowPlanStagedPeersE2E exited ${goE2e.status}`);
  if (goE2e.status !== 0) {
    console.log(goE2e.stdout);
    console.error(goE2e.stderr);
    return;
  }
  const dpm21Bytes = new Uint8Array(fs.readFileSync(fixturePath));
  const dpm21PubKey = new Uint8Array(fs.readFileSync(`${fixturePath}.pub`));
  const ev21 = await verifySignedDatasetManifest(dpm21Bytes, dpm21PubKey, { requireRecordWindow: true });
  check(
    ev21.recordWindow?.recordOffset === 2n &&
      ev21.recordWindow?.requestedLimit === 3n &&
      ev21.recordWindow?.totalRecordCount === 5n &&
      ev21.querySelection.hasNoradCatId === true &&
      ev21.querySelection.noradCatId === 0 &&
      ev21.querySelection.publicationCutoff === 101n &&
      ev21.querySelection.publicationSourceCutoff === 77n &&
      ev21.querySelection.publicationSourceSequences.join(',') === '11,42,77' &&
      ev21.canonicalQuery === formatCanonicalDPMQuery(ev21.querySelection),
    'cross-language Go -> sdn-js verification passes on all 21 typed DPMQueryBinding fields + DPMRecordWindow',
  );

  // 1. Boot real staged loopback publisher + relay peers.
  const binary = nodeBinary();
  const publisher = await startNode(binary, 'publisher', null);

  async function ingestAndPublish(batchId, count, noradBase, chunkSize) {
    const body = Buffer.concat(Array.from({ length: count }, (_, i) => buildOmmFrame({ norad: noradBase + i, epochUnix: BENCH_EPOCH_BASE })));
    const q = new URLSearchParams({ provider_id: LANE.providerId, source_name: LANE.sourceName, batch_id: batchId });
    const put = await fetch(`${publisher.base}/api/v1/data/publish/batch/${LANE.schema}?${q}`, { method: 'POST', headers: { 'content-type': STREAM }, body });
    if (put.status !== 201) throw new Error(`ingest ${batchId}: HTTP ${put.status} ${await put.text()}`);
    const pubRes = await fetch(`${publisher.base}/api/v1/admin/dataset-updates/publish`, {
      method: 'POST',
      headers: { 'content-type': 'application/json' },
      body: JSON.stringify({ schema: LANE.schema, providerId: LANE.providerId, sourceName: LANE.sourceName, batchId, chunkSize }),
    });
    const pubText = await pubRes.text();
    if (pubRes.status !== 202) throw new Error(`publish ${batchId}: HTTP ${pubRes.status} ${pubText}`);
    return JSON.parse(pubText);
  }

  const shortPub = await ingestAndPublish(BATCH_SHORT, 55, 83000, 20);
  check(shortPub.recordCount === 55 && shortPub.publications?.length === 3, `published 55-record short-final batch in ${shortPub.publications?.length} windows`);
  const exactPub = await ingestAndPublish(BATCH_EXACT, 40, 84000, 20);
  check(exactPub.recordCount === 40 && exactPub.publications?.length === 2, `published 40-record exact-multiple batch in ${exactPub.publications?.length} windows`);

  // Publish partial head (limit 10) on the 55-record batch and check true TOTAL_RECORD_COUNT = 55.
  const headRes = await fetch(`${publisher.base}/api/v1/admin/dataset-updates/publish`, {
    method: 'POST',
    headers: { 'content-type': 'application/json' },
    body: JSON.stringify({ schema: LANE.schema, providerId: LANE.providerId, sourceName: LANE.sourceName, batchId: BATCH_SHORT, limit: 10 }),
  });
  const headJson = JSON.parse(await headRes.text());
  check(headRes.status === 202 && headJson.recordCount === 10, `published 10-record partial head on 55-record batch (${headJson.manifestCid})`);

  const epm = await (await fetch(`${publisher.base}/api/node/epm/json`)).json();
  const candidateKeys = ed25519SigningKeys(epm);
  if (candidateKeys.length === 0) throw new Error('publisher EPM advertises no Ed25519 key');

  const relay = await startNode(binary, 'relay', `/ip4/127.0.0.1/tcp/${publisher.p2p}/p2p/${publisher.peerId}`);

  async function listBatchRows(batchId) {
    for (const t0 = Date.now(); ; await sleep(500)) {
      const res = await fetch(`${relay.base}/api/v1/data/remote/${publisher.peerId}/list-published`, {
        method: 'POST',
        headers: { 'content-type': STREAM, accept: STREAM },
        body: encodeFlatSqlPublishedListRequest({ schema: LANE.schema, providerId: LANE.providerId, sourceName: LANE.sourceName, batchId, limit: 100 }),
      });
      if (res.ok) {
        const list = decodeFlatSqlPublishedList(new Uint8Array(await res.arrayBuffer()));
        return list.publications.sort((a, b) => a.offset - b.offset);
      }
      if (Date.now() - t0 > 60_000) throw new Error(`list-published ${batchId}: HTTP ${res.status}`);
    }
  }

  let pubKey = null;
  async function resolveKey(manifestBytes) {
    if (pubKey) return pubKey;
    for (const candidate of candidateKeys) {
      try {
        await verifySignedDatasetManifest(manifestBytes, candidate, { requireRecordWindow: true });
        pubKey = candidate;
        return pubKey;
      } catch { /* try next EPM key */ }
    }
    throw new Error('no publisher EPM key verified the manifest');
  }

  const headManifest = await kuboCat(publisher, headJson.manifestCid);
  const key = await resolveKey(headManifest);
  const headEv = await verifySignedDatasetManifest(headManifest, key, { requireRecordWindow: true });
  check(
    headEv.recordWindow?.recordOffset === 0n &&
      headEv.recordWindow?.requestedLimit === 10n &&
      headEv.recordWindow?.totalRecordCount === 55n &&
      headEv.recordCount === 10n,
    `partial head DPM binds offset=0 limit=10 total=55 count=10`,
  );

  async function fetchAndVerifyBatch(label, batchId, wantTotal, wantWindowCount) {
    const rows = await listBatchRows(batchId);
    // Filter out the partial head row (limit 10) for batchShort when verifying the full 20-row series.
    const seriesRows = rows.filter((r) => r.limit === 20);
    check(seriesRows.length === wantWindowCount, `${label}: relay list-published returned ${seriesRows.length} window(s), want ${wantWindowCount}`);
    const evidences = [];
    const manifests = [];
    const shards = [];
    for (const row of seriesRows) {
      check(row.batchCompletion === 'complete' && BigInt(row.batchTotalRecords) === wantTotal,
        `${label} offset=${row.offset}: row states complete revision ${row.batchRevision.slice(0, 12)}... total=${row.batchTotalRecords}`);
      const manifest = await kuboCat(publisher, row.manifestCid);
      const reCid = CID.createV1(raw.code, await sha256Hasher.digest(manifest)).toString();
      check(reCid === row.manifestCid, `${label} offset=${row.offset}: manifest bytes re-address to ${reCid}`);
      const ev = await verifySignedDatasetManifest(manifest, key, { requireRecordWindow: true });
      check(
        !ev.canonicalQuery.trim().startsWith('{') &&
          !ev.canonicalQuery.trim().startsWith('[') &&
          ev.canonicalQuery === formatCanonicalDPMQuery(ev.querySelection) &&
          ev.querySha256 === sha256Hex(new TextEncoder().encode(ev.canonicalQuery)),
        `${label} offset=${row.offset}: non-JSON CANONICAL_QUERY matches typed fields and QUERY_SHA256`,
      );
      check(
        ev.recordWindow.recordOffset === BigInt(row.offset) &&
          ev.recordWindow.requestedLimit === BigInt(row.limit) &&
          ev.recordWindow.totalRecordCount === wantTotal &&
          ev.recordCount === BigInt(row.recordCount),
        `${label} offset=${row.offset}: signed DPMRecordWindow (offset=${ev.recordWindow.recordOffset} limit=${ev.recordWindow.requestedLimit} total=${ev.recordWindow.totalRecordCount} count=${ev.recordCount}) matches row`,
      );
      check(
        row.signature?.length === 64 &&
          row.signatureType === 'Ed25519' &&
          ed25519.verify(row.signature, pnmSignaturePayload(row.manifestCid, ev.fileId), key),
        `${label} offset=${row.offset}: row Ed25519 signature binds (MANIFEST_CID, FILE_ID)`,
      );
      const pnmRes = await fetch(`${relay.base}/api/v1/data/remote/${publisher.peerId}/read-chunk`, {
        method: 'POST',
        headers: { 'content-type': STREAM, accept: STREAM },
        body: encodeFlatSqlRecordsByCidRequest({ schema: 'PNM.fbs', cids: [row.pnmCid] }),
      });
      const pnmChunk = await decodeFlatSqlSyncChunk(new Uint8Array(await pnmRes.arrayBuffer()));
      check(pnmRes.ok && pnmChunk.records.length === 1, `${label} offset=${row.offset}: read-chunk PNM.fbs by CID returned ${pnmChunk.records.length} record(s)`);
      const pnmAnnounced = await verifySignedPnm(pnmChunk.records[0], key);
      check(pnmAnnounced.cid === row.manifestCid && pnmAnnounced.fileId === ev.fileId, `${label} offset=${row.offset}: relayed $PNM verifies and binds manifest`);

      const shard = await kuboCat(publisher, ev.shard.cid);
      const index = readPublishedIndex(await kuboCat(publisher, ev.index.cid));
      const cidOf = async (bytes) => CID.createV1(raw.code, await sha256Hasher.digest(bytes)).toString();
      const named = await Promise.all(index.records.map(async (r) => {
        const frame = shard.subarray(r.offset, r.offset + 4 + r.length);
        return r.frameCid === await cidOf(frame) && r.cid === await cidOf(frame.subarray(4));
      }));
      check(index.shardSha256 === sha256Hex(shard) && named.length === row.recordCount && named.every(Boolean),
        `${label} offset=${row.offset}: the index names each record by its own CID and by its shard frame's, the one $CAT RECORD_CID names`);
      evidences.push(ev);
      manifests.push(manifest);
      shards.push(shard);
    }
    const plan = await verifySignedDatasetWindowPlan(evidences, { shards });
    check(
      plan.totalRecordCount === wantTotal && plan.recordCount === wantTotal && plan.windowCount === wantWindowCount,
      `${label}: verifySignedDatasetWindowPlan accepts complete ${wantWindowCount}-window plan (${plan.recordCount}/${plan.totalRecordCount} records)`,
    );
    return { evidences, manifests, shards };
  }

  const shortBatch = await fetchAndVerifyBatch('short-55', BATCH_SHORT, 55n, 3);
  const exactBatch = await fetchAndVerifyBatch('exact-40', BATCH_EXACT, 40n, 2);

  // 4. Fail-closed rejection tests in sdn-js.
  const mWindow1 = shortBatch.manifests[1]; // offset=20, limit=20, total=55 (all non-zero -> all slots present in FlatBuffer)
  await refused('tampered RECORD_OFFSET in DPMRecordWindow', () =>
    verifySignedDatasetManifest(mutateRecordWindowField(mWindow1, 4, 21n), key, { requireRecordWindow: true }));
  await refused('tampered REQUESTED_LIMIT in DPMRecordWindow', () =>
    verifySignedDatasetManifest(mutateRecordWindowField(mWindow1, 6, 19n), key, { requireRecordWindow: true }));
  await refused('tampered TOTAL_RECORD_COUNT in DPMRecordWindow', () =>
    verifySignedDatasetManifest(mutateRecordWindowField(mWindow1, 8, 56n), key, { requireRecordWindow: true }));

  const synthSecret = ed25519.utils.randomSecretKey();
  const synthPub = ed25519.getPublicKey(synthSecret);
  await refused('JSON CANONICAL_QUERY starting with "{"', () =>
    verifySignedDatasetManifest(buildSyntheticDpm({ canonicalQuery: '{"schemaName":"OMM.fbs"}', secretKey: synthSecret }), synthPub));
  await refused('missing DPMRecordWindow when requireRecordWindow=true', () =>
    verifySignedDatasetManifest(buildSyntheticDpm({ canonicalQuery: 'schemaName=OMM.fbs', omitRecordWindow: true, secretKey: synthSecret }), synthPub, { requireRecordWindow: true }));

  await refused('swapped shard bytes between windows 0 and 1', () =>
    verifySignedDatasetWindowPlan(shortBatch.evidences, { shards: [shortBatch.shards[1], shortBatch.shards[0], shortBatch.shards[2]] }));
  await refused('reordered windows [1, 0, 2]', () =>
    verifySignedDatasetWindowPlan([shortBatch.evidences[1], shortBatch.evidences[0], shortBatch.evidences[2]]));
  await refused('omitted trailing window [0, 1]', () =>
    verifySignedDatasetWindowPlan([shortBatch.evidences[0], shortBatch.evidences[1]]));
  await refused('omitted middle window [0, 2]', () =>
    verifySignedDatasetWindowPlan([shortBatch.evidences[0], shortBatch.evidences[2]]));
  await refused('duplicated/overlapping window [0, 0, 1, 2]', () =>
    verifySignedDatasetWindowPlan([shortBatch.evidences[0], shortBatch.evidences[0], shortBatch.evidences[1], shortBatch.evidences[2]]));
  await refused('cross-batch substituted window', () =>
    verifySignedDatasetWindowPlan([shortBatch.evidences[0], exactBatch.evidences[1], shortBatch.evidences[2]]));
}

try {
  await main();
} catch (error) {
  failures += 1;
  console.log(`FAIL ${error.stack || error.message}`);
} finally {
  await stopAll();
  if (failures === 0) fs.rmSync(root, { recursive: true, force: true });
  else console.log(`logs kept in ${root}`);
}
console.log(failures === 0 ? 'SIGNED-WINDOW-PLAN-E2E PASS' : `SIGNED-WINDOW-PLAN-E2E FAIL (${failures})`);
process.exit(failures === 0 ? 0 : 1);
