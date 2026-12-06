#!/usr/bin/env node
// end_to_end: cmd bash -c 'cd sdn-js && npm run test:cursor-walk-restart'
//
// stack #1571: sdn-js's cursor walk (syncFlatSqlSchemaIntoStore) restarts on
// snapshot_changed instead of failing the load. A real node, built from this
// checkout (or SDN_E2E_BINARY), isolated on loopback, holds a lane of 600 $OMM
// records (set A). The walk reads it 100 at a time over POST /api/v1/data/scan
// into a real FlatSQLEngineRecordStore:
//   1. after the walk's first page the loader lands set B and supersedes the
//      lane to it; the next page answers HTTP 409 snapshot_changed; the walk
//      restarts from the first page and ends with all 600 records of set B
//      (restarts = 1);
//   2. on a second lane a new set supersedes the lane after the first page of
//      EVERY walk; the walk makes FLATSQL_SNAPSHOT_RESTARTS restarts, then the
//      FlatSqlSyncError snapshot_changed surfaces.
// Exit 0 = PASS, 1 = FAIL.
import { spawn, spawnSync } from 'node:child_process';
import { randomBytes } from 'node:crypto';
import fs from 'node:fs';
import net from 'node:net';
import os from 'node:os';
import path from 'node:path';
import { createRequire } from 'node:module';
import { fileURLToPath } from 'node:url';

import { generateKeyPair } from '@libp2p/crypto/keys';
import { peerIdFromPrivateKey } from '@libp2p/peer-id';

import { buildOmmFrame, BENCH_EPOCH_BASE } from './lib/d6-bench-common.mjs';
import {
  FlatSQLEngineRecordStore,
  FlatSqlSyncError,
  FLATSQL_SNAPSHOT_CHANGED,
  FLATSQL_SNAPSHOT_RESTARTS,
  decodeFlatSqlSyncChunk,
  encodeFlatSqlReadChunkRequest,
  syncFlatSqlSchemaIntoStore,
} from '../dist/index.mjs';

const SDN = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..', '..');
const STREAM = 'application/vnd.sdn.flatbuffers.stream';
const N = 600;
const LIMIT = 100;

// The $OMM standard as the store compiles it: the published main.fbs and the
// files it includes, by path relative to it.
const require = createRequire(import.meta.url);
function publishedStandard(code) {
  const main = require.resolve(`spacedatastandards.org/schema/${code}/main.fbs`);
  const includes = {};
  const visit = (file) => {
    const source = fs.readFileSync(file, 'utf8');
    for (const match of source.matchAll(/^include\s+"([^"]+)"\s*;/gm)) {
      const target = path.resolve(path.dirname(file), match[1]);
      const key = path.relative(path.dirname(main), target).split(path.sep).join('/');
      if (!(key in includes)) includes[key] = visit(target);
    }
    return source;
  };
  return { standardId: code, tableName: code, fileId: `$${code}`, schema: visit(main), includes };
}
const OMM_STANDARD = publishedStandard('OMM');

const root = fs.mkdtempSync(path.join(os.tmpdir(), 'sdn-js-snapshot-restart-'));
let daemon = null;
let base = '';

class Failure extends Error {}

function fail(message) {
  throw new Failure(message);
}

const freePort = () => new Promise((resolve, reject) => {
  const s = net.createServer();
  s.listen(0, '127.0.0.1', () => { const { port } = s.address(); s.close(() => resolve(port)); });
  s.on('error', reject);
});

function nodeBinary() {
  if (process.env.SDN_E2E_BINARY) return process.env.SDN_E2E_BINARY;
  const binary = path.join(root, 'spacedatanetwork');
  const t0 = Date.now();
  const b = spawnSync('../scripts/go-with-wasmedge.sh', ['build', '-o', binary, './cmd/spacedatanetwork'], {
    cwd: path.join(SDN, 'sdn-server'), encoding: 'utf8', maxBuffer: 64 * 1024 * 1024,
  });
  if (b.status !== 0) fail(`node build failed (exit ${b.status}): ${`${b.stdout}${b.stderr}`.trim().split('\n').slice(-6).join(' | ')}`);
  console.log(`built ${binary} in ${((Date.now() - t0) / 1000).toFixed(1)} s`);
  return binary;
}

// Loopback only: no DHT or mDNS, and a bootstrap list holding one parked
// loopback peer nothing listens for (an empty list falls back to public peers).
async function startNode(binary) {
  const home = path.join(root, 'home');
  const store = path.join(root, 'store');
  fs.mkdirSync(home, { recursive: true });
  const [admin, kubo, gateway, parked] = [await freePort(), await freePort(), await freePort(), await freePort()];
  const parkedId = peerIdFromPrivateKey(await generateKeyPair('Ed25519')).toString();
  const config = path.join(root, 'config.yaml');
  fs.writeFileSync(config, [
    'mode: full',
    'network:', '  listen:', '    - /ip4/127.0.0.1/tcp/0', '  bootstrap:', `    - "/ip4/127.0.0.1/tcp/${parked}/p2p/${parkedId}"`, '  edge_relays: []', '  enable_relay: false',
    'storage:', `  path: "${store}"`, '  max_size: 4GB',
    'peers:', '  strict_mode: false', '  enable_dht: false', '  enable_mdns: false',
    'admin:', '  enabled: true', `  listen_addr: "127.0.0.1:${admin}"`, '  require_auth: true', '  local_console: true', '  remote_requires_sealed: false', '  tls_mode: disabled',
    `  ipfs_api_url: "http://127.0.0.1:${kubo}"`, `  ipfs_gateway_url: "http://127.0.0.1:${gateway}"`,
    'setup:', `  data_path: "${store}"`,
    'update:', '  enabled: false', '',
  ].join('\n'), { mode: 0o600 });
  const passwordFile = path.join(root, 'key-password');
  fs.writeFileSync(passwordFile, randomBytes(32).toString('hex'), { mode: 0o400 });
  const env = Object.fromEntries(Object.entries(process.env).filter(([k]) => !['SDN_CONFIG', 'SDN_KEY_PASSWORD', 'XDG_CACHE_HOME'].includes(k)));
  Object.assign(env, { HOME: home, SDN_STORE_FORMAT: '5', SDN_KEY_PASSWORD_FILE: passwordFile });
  const log = fs.openSync(path.join(root, 'node.log'), 'a');
  daemon = spawn(binary, ['daemon', '--allow-multi-daemon', '--config', config], { cwd: root, env, stdio: ['ignore', log, log] });
  base = `http://127.0.0.1:${admin}`;
  const deadline = Date.now() + 300_000;
  while (Date.now() < deadline) {
    if (daemon.exitCode !== null) fail(`node exited ${daemon.exitCode} at boot; log ${path.join(root, 'node.log')}`);
    try { if ((await fetch(`${base}/api/v1/health`, { signal: AbortSignal.timeout(2000) })).ok) break; } catch { /* booting */ }
    await new Promise((r) => setTimeout(r, 1000));
  }
  console.log(`node pid ${daemon.pid} at ${base}`);
}

async function stopNode() {
  if (!daemon || daemon.exitCode !== null) return;
  const exited = new Promise((resolve) => daemon.once('exit', resolve));
  daemon.kill('SIGINT');
  const timer = setTimeout(() => daemon.kill('SIGKILL'), 60_000);
  await exited;
  clearTimeout(timer);
}

// One set: the same N objects in every set, content (so CIDs) different by set.
async function landSet(source, batch, setIndex) {
  const frames = Array.from({ length: N }, (_, i) => buildOmmFrame({ norad: 81000 + i, epochUnix: BENCH_EPOCH_BASE + setIndex * 3600 }));
  const body = Buffer.concat(frames);
  const q = new URLSearchParams({ provider_id: 'loader', source_name: source, batch_id: batch });
  const res = await fetch(`${base}/api/v1/data/publish/batch/OMM.fbs?${q}`, { method: 'POST', headers: { 'content-type': STREAM }, body });
  if (res.status !== 201) fail(`ingest ${source}/${batch}: HTTP ${res.status} ${await res.text()}`);
}

async function supersede(source, keep) {
  const res = await fetch(`${base}/api/v1/admin/store/supersede`, {
    method: 'POST', headers: { 'content-type': 'application/json' },
    body: JSON.stringify({ schema: 'OMM.fbs', provider_id: 'loader', source_name: source, keep_batch: keep }),
  });
  if (!res.ok) fail(`supersede ${source} keep ${keep}: HTTP ${res.status} ${await res.text()}`);
}

// The walk's transport: one read-chunk page over POST /api/v1/data/scan. A
// 409 answer carries the $QRP Error frame, which the decoder throws as
// FlatSqlSyncError. afterFirstPage runs once a walk's first page is read.
function scanTransport(afterFirstPage) {
  const log = { walks: 0, pages: 0, statuses: [], batches: [] };
  return {
    log,
    async readFlatSqlSyncChunk(query) {
      const first = !query.cursor;
      if (first) { log.walks += 1; log.batches = []; }
      const res = await fetch(`${base}/api/v1/data/scan`, {
        method: 'POST', headers: { 'content-type': STREAM, accept: STREAM }, body: encodeFlatSqlReadChunkRequest(query),
      });
      log.pages += 1;
      log.statuses.push(res.status);
      const chunk = await decodeFlatSqlSyncChunk(new Uint8Array(await res.arrayBuffer()));
      for (const ref of chunk.header.results) log.batches.push(ref.batchId);
      if (first) await afterFirstPage(log.walks);
      return chunk;
    },
  };
}

async function main() {
  const binary = nodeBinary();
  await startNode(binary);

  // 1. One supersede mid-walk: the walk restarts once and reads set B whole.
  await landSet('set', 'A', 0);
  const once = scanTransport(async (walk) => {
    if (walk !== 1) return;
    await landSet('set', 'B', 1);
    await supersede('set', 'B');
  });
  const store = await FlatSQLEngineRecordStore.open({ schemas: [OMM_STANDARD] });
  const summary = await syncFlatSqlSchemaIntoStore(once, store,
    { targetPeerId: '', schema: 'OMM.fbs', providerId: 'loader', sourceName: 'set', limit: LIMIT }, { maxChunks: 64 });
  console.log(`walk 1: ${JSON.stringify({ ...summary, sources: summary.sources })}; HTTP ${once.log.statuses.join(',')}`);
  if (!once.log.statuses.includes(409)) fail('the walk never met snapshot_changed (HTTP 409): the supersede did not land mid-walk');
  if (summary.restarts !== 1 || !summary.complete || summary.totalRecords !== N || summary.chunks !== N / LIMIT) {
    fail(`walk 1 did not restart once and read ${N} records whole: ${JSON.stringify(summary)}`);
  }
  const lastBatches = new Set(once.log.batches);
  if (once.log.batches.length !== N || lastBatches.size !== 1 || !lastBatches.has('B')) {
    fail(`the restarted walk is not all of set B: ${once.log.batches.length} records from batches ${[...lastBatches]}`);
  }
  await store.close();

  // 2. A lane that changes under every walk: bounded restarts, then the error.
  await landSet('churn', 'c0', 10);
  let set = 0;
  const always = scanTransport(async () => {
    set += 1;
    await landSet('churn', `c${set}`, 10 + set);
    await supersede('churn', `c${set}`);
  });
  const store2 = await FlatSQLEngineRecordStore.open({ schemas: [OMM_STANDARD] });
  let surfaced = null;
  try {
    await syncFlatSqlSchemaIntoStore(always, store2,
      { targetPeerId: '', schema: 'OMM.fbs', providerId: 'loader', sourceName: 'churn', limit: LIMIT }, { maxChunks: 64 });
  } catch (error) {
    surfaced = error;
  }
  await store2.close();
  console.log(`walk 2: ${always.log.walks} walks, HTTP ${always.log.statuses.join(',')}; surfaced ${surfaced?.name} ${surfaced?.code}: ${surfaced?.message}`);
  if (!(surfaced instanceof FlatSqlSyncError) || surfaced.code !== FLATSQL_SNAPSHOT_CHANGED || surfaced.httpStatus !== 409) {
    fail(`walk 2 did not surface FlatSqlSyncError snapshot_changed: ${surfaced}`);
  }
  if (always.log.walks !== FLATSQL_SNAPSHOT_RESTARTS + 1) {
    fail(`walk 2 made ${always.log.walks} walks; want ${FLATSQL_SNAPSHOT_RESTARTS + 1} (the first and ${FLATSQL_SNAPSHOT_RESTARTS} restarts)`);
  }
  console.log(`PASS cursor walk restarts on snapshot_changed: one supersede -> restarts=1 and ${N} records of set B; a lane changing under every walk -> ${FLATSQL_SNAPSHOT_RESTARTS} restarts, then FlatSqlSyncError ${FLATSQL_SNAPSHOT_CHANGED} (HTTP 409)`);
}

try {
  await main();
} catch (error) {
  console.error(`FAIL ${error instanceof Failure ? error.message : error?.stack ?? error}`);
  process.exitCode = 1;
} finally {
  await stopNode();
  if (process.exitCode) console.error(`node log kept: ${path.join(root, 'node.log')}`);
  else fs.rmSync(root, { recursive: true, force: true });
}
