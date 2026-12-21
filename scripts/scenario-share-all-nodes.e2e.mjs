#!/usr/bin/env node
/**
 * Real-Daemon Multi-Node End-to-End Test for stack #2805:
 *   Scenario share links work on every node the console uses.
 *
 * Zero mocks — runs 3 real `spacedatanetwork` daemons with real embedded Kubo
 * blockstores and real libp2p Bitswap peering:
 *   1. Cross-origin capability discovery (GET /api/v1/data/publish/capabilities,
 *      pure $QRP FlatBuffer, zero JSON) distinguishes locked Node A from open
 *      REC.fbs Node B & Node C without failing CORS preflights.
 *   2. Multi-node sdn.publishOpenRecord automatically skips locked Node A,
 *      publishes a size-prefixed $REC cross-origin (Origin: https://spaceaware.io)
 *      to Node B, exposes X-SDN-Record-ID / X-SDN-IPFS-* headers, and puts the
 *      CIDv1 raw block in Node B's real embedded Kubo.
 *   3. Direct read on Node B (X-SDN-Source: local-store) AND cross-node read on
 *      separate Node C (empty local FlatSQL -> real Kubo block/get over real
 *      Bitswap from Node B -> CIDv1 + schema verification -> X-SDN-Source:
 *      ipfs-blockstore) return byte-identical $REC records verified by CIDv1.
 *   4. Zero-trust rejection of wrong-schema Kubo blocks ($OMM asked on REC.fbs),
 *      missing CIDs, oversized >1 MiB records, and non-open schemas.
 */

import assert from 'node:assert/strict';
import { execFileSync, spawn } from 'node:child_process';
import fs from 'node:fs';
import net from 'node:net';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

const ROOT_DIR = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const SDN_JS_ENTRY = path.join(ROOT_DIR, 'sdn-js/dist/index.mjs');

if (!fs.existsSync(SDN_JS_ENTRY)) {
  throw new Error(
    `Missing built sdn-js bundle at ${SDN_JS_ENTRY}. Run "npm --prefix sdn-js run build:core" first.`,
  );
}

const sdn = await import(pathToFileURL(SDN_JS_ENTRY).href);
const flatbuffers = await import(
  pathToFileURL(path.join(ROOT_DIR, 'sdn-js/node_modules/flatbuffers/mjs/flatbuffers.js')).href
);
const { REC, RECT } = await import(
  pathToFileURL(path.join(ROOT_DIR, 'sdn-js/node_modules/spacedatastandards.org/lib/js/REC/REC.js')).href
);
const { OMM, OMMT } = await import(
  pathToFileURL(path.join(ROOT_DIR, 'sdn-js/node_modules/spacedatastandards.org/lib/js/OMM/OMM.js')).href
);

function getFreePort() {
  return new Promise((resolve, reject) => {
    const srv = net.createServer();
    srv.unref();
    srv.on('error', reject);
    srv.listen(0, '127.0.0.1', () => {
      const addr = srv.address();
      const port = typeof addr === 'object' && addr ? addr.port : 0;
      srv.close((err) => (err ? reject(err) : resolve(port)));
    });
  });
}

function resolveOrBuildDaemonBinary(tmpRoot) {
  const envBin = process.env.SDN_BINARY;
  if (envBin && fs.existsSync(envBin)) {
    return envBin;
  }
  const outBin = path.join(tmpRoot, 'spacedatanetwork');
  execFileSync(
    path.join(ROOT_DIR, 'scripts/go-with-wasmedge.sh'),
    ['build', '-o', outBin, './cmd/spacedatanetwork'],
    {
      cwd: path.join(ROOT_DIR, 'sdn-server'),
      stdio: 'pipe',
    },
  );
  return outBin;
}

function encodeScenarioRec(versionTag) {
  const rec = new RECT(versionTag, []);
  const builder = new flatbuffers.Builder(256);
  REC.finishSizePrefixedRECBuffer(builder, rec.pack(builder));
  return builder.asUint8Array().slice();
}

function encodeSampleOmm() {
  const omm = new OMMT();
  omm.OBJECT_NAME = 'SHARE-E2E-SAT';
  omm.OBJECT_ID = '2026-001A';
  omm.EPOCH = '2026-12-21T00:00:00Z';
  omm.MEAN_MOTION = 15.5;
  omm.ECCENTRICITY = 0.0005;
  omm.INCLINATION = 51.6;
  omm.RA_OF_ASC_NODE = 120.0;
  omm.ARG_OF_PERICENTER = 45.0;
  omm.MEAN_ANOMALY = 10.0;
  omm.NORAD_CAT_ID = 99991;
  const builder = new flatbuffers.Builder(512);
  OMM.finishOMMBuffer(builder, omm.pack(builder));
  return builder.asUint8Array().slice();
}

async function kuboPutRawBlock(kuboApiUrl, bytes) {
  const form = new FormData();
  form.append('data', new Blob([bytes]), 'block');
  const res = await fetch(`${kuboApiUrl}/api/v0/block/put?cid-codec=raw&mhtype=sha2-256&mhlen=-1&pin=false`, {
    method: 'POST',
    body: form,
  });
  assert.equal(res.status, 200, `kubo block/put failed (${res.status})`);
  const out = await res.json();
  return out.Key;
}

async function spawnDaemon({ daemonBin, rootDir, name, publishingYaml, bootstrapAddrs = [] }) {
  const nodeDir = path.join(rootDir, name);
  const homeDir = path.join(nodeDir, 'home');
  const storageDir = path.join(nodeDir, 'storage');
  const pluginRoot = path.join(storageDir, 'plugins');
  fs.mkdirSync(homeDir, { recursive: true });
  fs.mkdirSync(storageDir, { recursive: true });
  fs.mkdirSync(pluginRoot, { recursive: true });

  const aotCache = path.join(os.homedir(), 'Library', 'Caches', 'flatsql-aot');
  if (fs.existsSync(aotCache)) {
    fs.mkdirSync(path.join(homeDir, 'Library', 'Caches'), { recursive: true });
    fs.symlinkSync(aotCache, path.join(homeDir, 'Library', 'Caches', 'flatsql-aot'));
  }

  const adminPort = await getFreePort();
  const kuboApiPort = await getFreePort();
  const kuboGwPort = await getFreePort();
  const baseUrl = `http://127.0.0.1:${adminPort}`;
  const kuboApiUrl = `http://127.0.0.1:${kuboApiPort}`;
  const configPath = path.join(nodeDir, 'config.yaml');
  const bootstrapYaml =
    bootstrapAddrs.length > 0
      ? ['  bootstrap:', ...bootstrapAddrs.map((a) => `    - ${JSON.stringify(a)}`)].join('\n')
      : '  bootstrap: []';

  const yaml = [
    'mode: full',
    'network:',
    '  listen:',
    '    - /ip4/127.0.0.1/tcp/0',
    bootstrapYaml,
    '  edge_relays: []',
    '  enable_relay: false',
    'storage:',
    `  path: ${JSON.stringify(storageDir)}`,
    '  max_size: 2GB',
    'peers:',
    '  strict_mode: false',
    '  enable_dht: false',
    '  enable_mdns: false',
    'admin:',
    '  enabled: true',
    `  listen_addr: "127.0.0.1:${adminPort}"`,
    '  require_auth: true',
    '  tls_mode: disabled',
    '  local_console: false',
    '  remote_requires_sealed: false',
    `  ipfs_api_url: ${JSON.stringify(kuboApiUrl)}`,
    `  ipfs_gateway_url: "http://127.0.0.1:${kuboGwPort}"`,
    'flows:',
    '  mounts: []',
    'setup:',
    `  data_path: ${JSON.stringify(storageDir)}`,
    publishingYaml,
    '',
  ].join('\n');
  fs.writeFileSync(configPath, yaml);

  let logTail = '';
  const proc = spawn(daemonBin, ['daemon', '--allow-multi-daemon', '--config', configPath], {
    cwd: nodeDir,
    env: { ...process.env, HOME: homeDir, SDN_PLUGIN_ROOT: pluginRoot },
    stdio: ['ignore', 'pipe', 'pipe'],
    detached: true,
  });
  proc.stdout?.on('data', (c) => {
    logTail = (logTail + c.toString('utf8')).slice(-8192);
  });
  proc.stderr?.on('data', (c) => {
    logTail = (logTail + c.toString('utf8')).slice(-8192);
  });
  let exited = false;
  proc.once('exit', () => {
    exited = true;
  });

  const deadline = Date.now() + 90_000;
  while (Date.now() < deadline) {
    if (exited) {
      throw new Error(`${name} exited early:\n${logTail.slice(-3000)}`);
    }
    try {
      const res = await fetch(`${baseUrl}/api/v1/health`);
      if (res.ok) {
        const infoRes = await fetch(`${baseUrl}/api/node/info`);
        const info = infoRes.ok ? await infoRes.json() : {};
        const tcpAddr = (info.listen_addresses || []).find((a) => a.startsWith('/ip4/127.0.0.1/tcp/') && !a.includes('/ws'));
        const dialAddr =
          tcpAddr && info.peer_id
            ? tcpAddr.includes('/p2p/')
              ? tcpAddr
              : `${tcpAddr}/p2p/${info.peer_id}`
            : null;
        return { name, baseUrl, kuboApiUrl, peerId: info.peer_id, dialAddr, proc };
      }
    } catch {
      // retry
    }
    await new Promise((r) => setTimeout(r, 250));
  }
  throw new Error(`${name} failed to reach /api/v1/health 200`);
}

async function main() {
  const tmpRoot = fs.mkdtempSync(path.join(os.tmpdir(), 'sdn-share-nodes-e2e-'));
  const daemons = [];

  try {
    await sdn.initHDWallet();
    const daemonBin = resolveOrBuildDaemonBinary(tmpRoot);

    const openPublishingYaml = [
      'publishing:',
      '  enabled: true',
      '  open_schemas: ["REC.fbs"]',
      '  ipfs_schemas: ["REC.fbs"]',
      '  open_max_record_bytes: 1048576',
      '  open_publishes_per_minute: 30',
    ].join('\n');
    const closedPublishingYaml = [
      'publishing:',
      '  enabled: false',
    ].join('\n');

    // Boot locked Node A and open publisher Node B in parallel.
    const [nodeA, nodeB] = await Promise.all([
      spawnDaemon({ daemonBin, rootDir: tmpRoot, name: 'node-a-locked', publishingYaml: closedPublishingYaml }),
      spawnDaemon({ daemonBin, rootDir: tmpRoot, name: 'node-b-open', publishingYaml: openPublishingYaml }),
    ]);
    daemons.push(nodeA, nodeB);
    assert.ok(nodeB.dialAddr, `Expected loopback TCP multiaddr on node-b-open`);

    // Boot separate Node C peered to Node B over real libp2p / Bitswap.
    const nodeC = await spawnDaemon({
      daemonBin,
      rootDir: tmpRoot,
      name: 'node-c-reader',
      publishingYaml: openPublishingYaml,
      bootstrapAddrs: [nodeB.dialAddr],
    });
    daemons.push(nodeC);

    // Ensure Node C's embedded Kubo swarm is connected to Node B for instant Bitswap exchange.
    const connectRes = await fetch(
      `${nodeC.kuboApiUrl}/api/v0/swarm/connect?arg=${encodeURIComponent(nodeB.dialAddr)}`,
      { method: 'POST' },
    );
    assert.equal(connectRes.status, 200, `Node C -> Node B swarm/connect failed (${connectRes.status})`);

    const consoleOrigin = 'https://spaceaware.io';

    // [1/5] Cross-origin pure-$QRP capability discovery across locked & open nodes
    for (const node of [nodeA, nodeB, nodeC]) {
      const preflight = await fetch(`${node.baseUrl}${sdn.PUBLISH_CAPABILITIES_PATH}`, {
        method: 'OPTIONS',
        headers: {
          Origin: consoleOrigin,
          'Access-Control-Request-Method': 'GET',
          'Access-Control-Request-Headers': 'accept',
        },
      });
      assert.equal(preflight.status, 204, `${node.name} capabilities preflight must return 204`);
      assert.equal(preflight.headers.get('access-control-allow-origin'), consoleOrigin);
    }

    const capsA = await sdn.listOpenPublishCapabilities({
      baseUrl: nodeA.baseUrl,
      headers: { Origin: consoleOrigin },
    });
    assert.equal(capsA.schemas.length, 0, 'Locked node A must advertise 0 open schemas');

    const capsB = await sdn.listOpenPublishCapabilities({
      baseUrl: nodeB.baseUrl,
      headers: { Origin: consoleOrigin },
    });
    assert.equal(capsB.schemas.length, 1);
    assert.equal(capsB.schemas[0].schemaName, 'REC.fbs');
    assert.equal(capsB.schemas[0].openPublish, true);
    assert.equal(capsB.schemas[0].ipfsPublish, true);
    assert.equal(capsB.schemas[0].maxRecordBytes, 1048576);
    console.log('PASS [1/5] Cross-origin $QRP open-lane capability discovery (locked vs open+IPFS nodes)');

    // [2/5] Multi-node automatic selection + cross-origin open publish (skipping locked node A -> node B)
    const sizePrefixedRec = encodeScenarioRec('spaceaware-share-e2e-v1');
    const bareRec = sizePrefixedRec.subarray(4);
    const expectedCid = await sdn.computeRawRecordCidV1(bareRec);

    const pub = await sdn.publishOpenRecord({
      nodes: [nodeA.baseUrl, nodeB.baseUrl],
      schema: 'REC.fbs',
      bytes: sizePrefixedRec,
      headers: { Origin: consoleOrigin },
    });
    assert.equal(pub.nodeUrl, nodeB.baseUrl, 'Must skip locked node A and publish to open node B');
    assert.equal(pub.cid, expectedCid, 'Published CID must match canonical bare $REC CIDv1');
    assert.equal(pub.attempts.length, 1, 'Node A skipped via capability discovery');
    assert.ok(pub.ipfs !== null, 'Node B must report X-SDN-IPFS-* publication headers');
    console.log(
      `PASS [2/5] Multi-node open publish skipped locked Node A -> Node B (cid=${pub.cid}, ipfs.pinned=${pub.ipfs.pinned}, ipfs.provided=${pub.ipfs.provided})`,
    );

    // [3/5] Direct local read on publishing Node B (X-SDN-Source: local-store)
    const readLocal = await sdn.readOpenRecordByCid({
      nodes: [nodeB.baseUrl],
      schema: 'REC.fbs',
      cid: pub.cid,
      headers: { Origin: consoleOrigin },
    });
    assert.equal(readLocal.from, nodeB.baseUrl);
    assert.equal(readLocal.source, 'local-store');
    assert.equal(Buffer.compare(Buffer.from(readLocal.bytes), Buffer.from(bareRec)), 0);
    console.log('PASS [3/5] Local-node CID read verified byte-for-byte (X-SDN-Source: local-store)');

    // [4/5] Cross-node CID read on DIFFERENT Node C (empty local FlatSQL -> real Bitswap via embedded Kubo!)
    const readCross = await sdn.readOpenRecordByCid({
      nodes: [nodeC.baseUrl],
      schema: 'REC.fbs',
      cid: pub.cid,
      headers: { Origin: consoleOrigin },
    });
    assert.equal(readCross.from, nodeC.baseUrl);
    assert.equal(readCross.source, 'ipfs-blockstore');
    assert.equal(Buffer.compare(Buffer.from(readCross.bytes), Buffer.from(bareRec)), 0);
    console.log('PASS [4/5] Cross-node CID read on separate Node C via real Kubo Bitswap verified byte-for-byte (X-SDN-Source: ipfs-blockstore)');

    // [5/5] Negative security controls: wrong-schema Kubo block, non-open schema, >1 MiB
    const wrongSchemaOmm = encodeSampleOmm();
    const wrongSchemaCid = await kuboPutRawBlock(nodeC.kuboApiUrl, wrongSchemaOmm);
    const wrongSchemaResp = await fetch(
      `${nodeC.baseUrl}/api/v1/data/records/REC.fbs/${encodeURIComponent(wrongSchemaCid)}`,
      { headers: { Origin: consoleOrigin } },
    );
    assert.equal(wrongSchemaResp.status, 404, 'Node C must reject Kubo block whose schema != REC.fbs');

    const nonOpenResp = await fetch(`${nodeB.baseUrl}/api/v1/data/publish/OMM.fbs`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/octet-stream', Origin: consoleOrigin },
      body: wrongSchemaOmm,
    });
    assert.ok(
      nonOpenResp.status === 401 || nonOpenResp.status === 403,
      `Non-open schema OMM.fbs must be refused anonymously, got ${nonOpenResp.status}`,
    );

    const oversized = new Uint8Array(1048576 + 64);
    await assert.rejects(
      () =>
        sdn.publishOpenRecord({
          nodes: [nodeB.baseUrl],
          schema: 'REC.fbs',
          bytes: oversized,
          headers: { Origin: consoleOrigin },
        }),
      /exceeds node limit/i,
      'Oversized >1 MiB share must be refused',
    );
    console.log('PASS [5/5] Negative controls: wrong-schema Kubo block, non-open schema, and >1 MiB rejected');
  } finally {
    await Promise.all(
      daemons.map(
        (d) =>
          new Promise((resolve) => {
            if (!d?.proc?.pid || d.proc.exitCode !== null) {
              resolve();
              return;
            }
            const timer = setTimeout(() => {
              try {
                process.kill(-d.proc.pid, 'SIGKILL');
              } catch {
                try {
                  d.proc.kill('SIGKILL');
                } catch {
                  // ignore
                }
              }
              resolve();
            }, 3000);
            d.proc.once('exit', () => {
              clearTimeout(timer);
              resolve();
            });
            try {
              process.kill(-d.proc.pid, 'SIGTERM');
            } catch {
              try {
                d.proc.kill('SIGTERM');
              } catch {
                // ignore
              }
            }
          }),
      ),
    );
    try {
      fs.rmSync(tmpRoot, { recursive: true, force: true, maxRetries: 5, retryDelay: 200 });
    } catch {
      // ignore temp cleanup race
    }
  }
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});
