#!/usr/bin/env node
// A node configured with `network.bootstrap: []`, `peers.enable_dht: false`
// and `peers.enable_mdns: false` stays on its own machine (stack #654 item 4).
// Before, the empty list fell back to the built-in production and public IPFS
// bootstrap peers, and the node dialed host-01 and the public network within
// seconds.
//
// Boots a node with exactly that configuration on a throwaway HOME (loopback
// listeners only, admin API on loopback) and watches its connected peers for
// WATCH_SEC seconds: any connection is a failure.
//
//   node scripts/local-bootstrap-e2e.mjs --binary <node>
//   node scripts/local-bootstrap-e2e.mjs            (builds this checkout's node)
import { spawn, spawnSync } from 'node:child_process';
import fs from 'node:fs';
import net from 'node:net';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const WATCH_SEC = 45;
const BOOT_SEC = 300;
const argv = process.argv.slice(2);
const arg = (name) => { const i = argv.indexOf(name); return i < 0 ? undefined : argv[i + 1]; };
const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const home = fs.mkdtempSync(path.join(os.tmpdir(), 'local-bootstrap-e2e-'));
const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

function freePort() {
  return new Promise((resolve, reject) => {
    const server = net.createServer();
    server.once('error', reject);
    server.listen(0, '127.0.0.1', () => { const { port } = server.address(); server.close(() => resolve(port)); });
  });
}

let binary = arg('--binary');
if (!binary) {
  binary = path.join(home, 'spacedatanetwork');
  const b = spawnSync('./scripts/go-with-wasmedge.sh', ['build', '-o', binary, './cmd/spacedatanetwork'], { cwd: root, stdio: 'inherit' });
  if (b.status !== 0) { console.log('LOCAL-BOOTSTRAP-E2E FAIL: build failed'); process.exit(1); }
}

const [api, kubo, gateway] = [await freePort(), await freePort(), await freePort()];
const data = path.join(home, 'data');
const config = path.join(home, 'config.yaml');
fs.writeFileSync(config, [
  'mode: full',
  'network:', '  listen:', '    - /ip4/127.0.0.1/tcp/0', '  bootstrap: []', '  edge_relays: []', '  enable_relay: false',
  'storage:', `  path: "${data}"`, '  max_size: 1GB',
  'peers:', '  strict_mode: false', '  enable_dht: false', '  enable_mdns: false',
  'admin:', '  enabled: true', `  listen_addr: "127.0.0.1:${api}"`, '  require_auth: false', '  tls_mode: disabled',
  `  ipfs_api_url: "http://127.0.0.1:${kubo}"`, `  ipfs_gateway_url: "http://127.0.0.1:${gateway}"`,
  'setup:', `  data_path: "${data}"`, '',
].join('\n'));
// The compiled FlatSQL engine is cached per host; share it so a throwaway HOME does not recompile it.
const aot = path.join(os.homedir(), 'Library', 'Caches', 'flatsql-aot');
if (fs.existsSync(aot)) {
  fs.mkdirSync(path.join(home, 'Library', 'Caches'), { recursive: true });
  fs.symlinkSync(aot, path.join(home, 'Library', 'Caches', 'flatsql-aot'));
}

const log = path.join(home, 'daemon.log');
const child = spawn(binary, ['daemon', '--allow-multi-daemon', '--config', config], {
  cwd: home, detached: true, stdio: ['ignore', fs.openSync(log, 'w'), fs.openSync(log, 'a')], env: { ...process.env, HOME: home },
});
let exited = null;
child.on('exit', (code, signal) => { exited = signal || code; });

const base = `http://127.0.0.1:${api}`;
let fault = '';
try {
  const t0 = Date.now();
  let up = false;
  while (!up && exited === null && Date.now() - t0 < BOOT_SEC * 1000) {
    try { up = (await fetch(`${base}/api/v1/health`, { signal: AbortSignal.timeout(2000) })).status === 200; } catch { /* not yet */ }
    if (!up) await sleep(500);
  }
  if (!up) throw new Error(`no health 200 (exited ${exited}): ${fs.readFileSync(log, 'utf8').trim().split('\n').slice(-5).join(' | ')}`);
  console.log(`PASS boot: /api/v1/health 200 after ${((Date.now() - t0) / 1000).toFixed(1)} s`);

  const seen = new Map();
  const w0 = Date.now();
  while (Date.now() - w0 < WATCH_SEC * 1000) {
    const response = await fetch(`${base}/api/v1/peers`, { signal: AbortSignal.timeout(10000) });
    if (response.status !== 200) throw new Error(`GET /api/v1/peers: ${response.status}`);
    for (const peer of (await response.json()).peers ?? []) seen.set(peer.peer_id, peer.addrs);
    await sleep(1000);
  }
  for (const [id, addrs] of seen) console.log(`     connected ${id} ${addrs.slice(0, 3).join(' ')}`);
  if (seen.size > 0) throw new Error(`the node connected to ${seen.size} peer(s) in ${WATCH_SEC} s`);
  console.log(`PASS no peer connected in ${WATCH_SEC} s (empty bootstrap, DHT and mDNS off)`);
  const fellBack = fs.readFileSync(log, 'utf8').includes('falling back to built-in defaults');
  if (fellBack) throw new Error('the log says the node fell back to the built-in bootstrap peers');
  console.log('PASS the log names no fallback to the built-in bootstrap peers');
} catch (error) {
  fault = error.message;
} finally {
  // Stop exactly the process group this script started.
  try { process.kill(-child.pid, 'SIGTERM'); } catch { /* already gone */ }
  for (let i = 0; i < 60 && exited === null; i++) await sleep(500);
  if (exited === null) { try { process.kill(-child.pid, 'SIGKILL'); } catch { /* already gone */ } }
  fs.rmSync(home, { recursive: true, force: true });
}
console.log(fault ? `LOCAL-BOOTSTRAP-E2E FAIL: ${fault}` : 'LOCAL-BOOTSTRAP-E2E PASS');
process.exit(fault ? 1 : 0);
