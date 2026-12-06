#!/usr/bin/env node
// end_to_end: cmd bash -c 'cd sdn-js && npm run test:publication-signature-verify'
//
// stack #654 items 5 and 6: a consumer verifies ONE listed publication from its
// list-published row and its manifest, without walking the announcement lane.
//
// A publisher node (built from this checkout, or SDN_E2E_BINARY; loopback,
// no bootstrap, DHT and mDNS off) lands 40 $OMM records and signs them into a
// dataset publication. A second node bootstraps to it and relays list-published
// (POST /api/v1/data/remote/{publisher}/list-published), as the dashboard does.
// The chain, checked with sdn-js only:
//   1. the publication's row carries SIGNATURE (64 bytes) and SIGNATURE_TYPE
//      Ed25519, and the signature verifies under the publisher's dataset
//      publication key (its EPM) over pnmSignaturePayload(MANIFEST_CID, FILE_ID);
//   2. the manifest bytes fetched by MANIFEST_CID re-address to it (CIDv1 raw sha2-256);
//   3. verifySignedDatasetManifest accepts the manifest under that key and
//      names the same FILE_ID; it refuses a manifest with one byte of a signed
//      string changed, a changed signature byte, and another key;
//   4. the shard fetched by the manifest's DATA_SHARD CID has the length and
//      sha256 the manifest states;
//   5. stack #1705: the row's stored $PNM, read by its PNM_CID in one keyed
//      read-chunk (encodeFlatSqlRecordsByCidRequest, relayed like the listing),
//      is one record whose CID is PNM_CID; verifySignedPnm accepts it under the
//      same key and it names MANIFEST_CID and FILE_ID; it is refused under
//      another key.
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
import { publicationAssetKind } from 'spacedatastandards.org/lib/js/DPM/publicationAssetKind.js';
import { buildOmmFrame, BENCH_EPOCH_BASE } from './lib/d6-bench-common.mjs';
import {
  decodeFlatSqlPublishedList,
  decodeFlatSqlSyncChunk,
  encodeFlatSqlPublishedListRequest,
  encodeFlatSqlRecordsByCidRequest,
  pnmSignaturePayload,
  verifySignedDatasetManifest,
  verifySignedPnm,
} from '../dist/index.mjs';

const SDN = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..', '..');
const STREAM = 'application/vnd.sdn.flatbuffers.stream';
const LANE = { schema: 'OMM.fbs', providerId: 'e2e-provider', sourceName: 'pnm-row-lane', batchId: 'pnm-row-batch-1' };
const N = 40;
const root = fs.mkdtempSync(path.join(os.tmpdir(), 'sdn-js-publication-signature-'));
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

// Loopback only: no DHT or mDNS; bootstrap empty (the publisher) or the publisher (the relay).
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

/** The node's dataset publication key: the Ed25519 signing key its EPM advertises. */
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

/** The manifest with one byte of its first DATA_SHARD FILE_NAME string changed: still a DPM, a signed field altered. */
function tamperSignedString(manifest) {
  const dpm = DPM.getRootAsDPM(new flatbuffers.ByteBuffer(manifest));
  for (let i = 0; i < dpm.assetsLength(); i++) {
    const asset = dpm.ASSETS(i);
    if (publicationAssetKind[asset.ASSET_KIND()] !== 'DATA_SHARD') continue;
    const name = asset.FILE_NAME();
    const at = Buffer.from(manifest).indexOf(Buffer.from(name, 'utf8'));
    if (at < 0) break;
    const out = manifest.slice();
    out[at] = out[at] === 0x61 ? 0x62 : 0x61;
    return out;
  }
  throw new Error('no DATA_SHARD FILE_NAME to change');
}

async function refused(what, run) {
  try {
    await run();
    return check(false, `${what}: accepted`);
  } catch (error) {
    return check(true, `${what}: refused (${error.message})`);
  }
}

async function main() {
  const binary = nodeBinary();
  const publisher = await startNode(binary, 'publisher', null);

  // Land the records and sign them into one dataset publication.
  const body = Buffer.concat(Array.from({ length: N }, (_, i) => buildOmmFrame({ norad: 82000 + i, epochUnix: BENCH_EPOCH_BASE })));
  const q = new URLSearchParams({ provider_id: LANE.providerId, source_name: LANE.sourceName, batch_id: LANE.batchId });
  const put = await fetch(`${publisher.base}/api/v1/data/publish/batch/${LANE.schema}?${q}`, { method: 'POST', headers: { 'content-type': STREAM }, body });
  if (put.status !== 201) throw new Error(`ingest: HTTP ${put.status} ${await put.text()}`);
  const signed = await fetch(`${publisher.base}/api/v1/admin/dataset-updates/publish`, {
    method: 'POST', headers: { 'content-type': 'application/json' },
    body: JSON.stringify({ schema: LANE.schema, providerId: LANE.providerId, sourceName: LANE.sourceName, batchId: LANE.batchId }),
  });
  const signedText = await signed.text();
  if (signed.status !== 202) throw new Error(`dataset-updates/publish: HTTP ${signed.status} ${signedText}`);
  const { manifestCid } = JSON.parse(signedText);
  console.log(`published ${N} records: manifest ${manifestCid}`);

  const epm = await (await fetch(`${publisher.base}/api/node/epm/json`)).json();
  const keys = ed25519SigningKeys(epm);
  if (keys.length === 0) throw new Error(`the publisher's EPM advertises no Ed25519 key: ${JSON.stringify(epm).slice(0, 400)}`);

  // The relay node bootstraps to the publisher and relays list-published to it.
  const relay = await startNode(binary, 'relay', `/ip4/127.0.0.1/tcp/${publisher.p2p}/p2p/${publisher.peerId}`);
  let list;
  for (const t0 = Date.now(); ; await sleep(1000)) {
    const res = await fetch(`${relay.base}/api/v1/data/remote/${publisher.peerId}/list-published`, {
      method: 'POST', headers: { 'content-type': STREAM, accept: STREAM },
      body: encodeFlatSqlPublishedListRequest({ schema: LANE.schema, providerId: LANE.providerId, sourceName: LANE.sourceName, limit: 100 }),
    });
    const bytes = new Uint8Array(await res.arrayBuffer());
    if (res.ok) { list = decodeFlatSqlPublishedList(bytes); break; }
    if (Date.now() - t0 > 60_000) throw new Error(`list-published via the relay: HTTP ${res.status}`);
  }
  const row = list.publications.find((p) => p.manifestCid === manifestCid);
  if (!check(Boolean(row), `list-published names the publication (${list.publications.length} row(s))`)) return;

  // 1. the row's signature.
  const signature = row.signature ?? new Uint8Array();
  check(signature.length === 64 && row.signatureType === 'Ed25519', `the row carries SIGNATURE (${signature.length} bytes) and SIGNATURE_TYPE "${row.signatureType ?? ''}"`);

  // 2. the manifest re-addresses to its CID.
  const manifest = await kuboCat(publisher, manifestCid);
  const readdressed = CID.createV1(raw.code, await sha256Hasher.digest(manifest)).toString();
  check(readdressed === manifestCid, `the manifest bytes (${manifest.length}) re-address to ${readdressed}`);

  // 3. the manifest's own signature, and the row's over (MANIFEST_CID, FILE_ID).
  let key = null;
  let evidence = null;
  for (const candidate of keys) {
    try { evidence = await verifySignedDatasetManifest(manifest, candidate); key = candidate; break; } catch (error) { console.log(`     key ${Buffer.from(candidate).toString('hex').slice(0, 16)}...: ${error.message}`); }
  }
  if (!check(Boolean(evidence), `verifySignedDatasetManifest accepts the manifest under the publisher's EPM key (FILE_ID ${evidence?.fileId})`)) return;
  check(signature.length === 64 && ed25519.verify(signature, pnmSignaturePayload(manifestCid, evidence.fileId), key),
    'the row signature verifies under the same key over pnmSignaturePayload(MANIFEST_CID, FILE_ID)');
  await refused('a manifest with one byte of its DATA_SHARD FILE_NAME changed', () => verifySignedDatasetManifest(tamperSignedString(manifest), key));
  const badSignature = manifest.slice();
  const sigAt = Buffer.from(manifest).indexOf(Buffer.from(DPM.getRootAsDPM(new flatbuffers.ByteBuffer(manifest)).providerSignatureArray()));
  badSignature[sigAt] ^= 0x01;
  await refused('a manifest with one signature byte changed', () => verifySignedDatasetManifest(badSignature, key));
  await refused('the manifest under another Ed25519 key', () => verifySignedDatasetManifest(manifest, ed25519.getPublicKey(ed25519.utils.randomSecretKey())));

  // 4. the shard the manifest signs for.
  const dpm = DPM.getRootAsDPM(new flatbuffers.ByteBuffer(manifest));
  for (let i = 0; i < dpm.assetsLength(); i++) {
    const asset = dpm.ASSETS(i);
    if (publicationAssetKind[asset.ASSET_KIND()] !== 'DATA_SHARD') continue;
    const shard = await kuboCat(publisher, asset.CID());
    check(BigInt(shard.length) === asset.BYTE_LENGTH() && sha256Hex(shard) === asset.BYTE_SHA256(),
      `the shard ${asset.CID()} has the manifest's length ${asset.BYTE_LENGTH()} and sha256 ${asset.BYTE_SHA256().slice(0, 16)}...`);
  }

  // 5. the row's $PNM by its PNM_CID: one keyed read, not a walk of the PNM.fbs lane (stack #1705).
  if (!check(Boolean(row.pnmCid), `the row names PNM_CID ${row.pnmCid ?? ''}`)) return;
  const res = await fetch(`${relay.base}/api/v1/data/remote/${publisher.peerId}/read-chunk`, {
    method: 'POST', headers: { 'content-type': STREAM, accept: STREAM },
    body: encodeFlatSqlRecordsByCidRequest({ schema: 'PNM.fbs', cids: [row.pnmCid] }),
  });
  const chunk = await decodeFlatSqlSyncChunk(new Uint8Array(await res.arrayBuffer()));
  if (!check(res.ok && chunk.records.length === 1, `read-chunk PNM.fbs by CID answers HTTP ${res.status} with ${chunk.records.length} record(s), want 1`)) return;
  const pnm = chunk.records[0];
  const pnmCid = CID.createV1(raw.code, await sha256Hasher.digest(pnm)).toString();
  check(pnmCid === row.pnmCid, `the record re-addresses to PNM_CID (${pnmCid})`);
  let announced = null;
  try { announced = await verifySignedPnm(pnm, key); } catch (error) { console.log(`     verifySignedPnm: ${error.message}`); }
  check(announced?.cid === manifestCid && announced?.fileId === evidence.fileId,
    `verifySignedPnm accepts it under the publisher's key; it names MANIFEST_CID ${announced?.cid} and FILE_ID ${announced?.fileId}`);
  await refused('the $PNM under another Ed25519 key', () => verifySignedPnm(pnm, ed25519.getPublicKey(ed25519.utils.randomSecretKey())));
}

try {
  await main();
} catch (error) {
  failures += 1;
  console.log(`FAIL ${error.message}`);
} finally {
  await stopAll();
  if (failures === 0) fs.rmSync(root, { recursive: true, force: true });
  else console.log(`logs kept in ${root}`);
}
console.log(failures === 0 ? 'PUBLICATION-SIGNATURE-VERIFY-E2E PASS' : `PUBLICATION-SIGNATURE-VERIFY-E2E FAIL (${failures})`);
process.exit(failures === 0 ? 0 : 1);
