#!/usr/bin/env node
/**
 * Real-Daemon 3-Station Isolated-Network M&S Collaboration E2E (#2797):
 *
 * Proves every M&S platform claim on the SDN / sdn-js layer against a REAL
 * isolated program-owned `spacedatanetwork` daemon (`bootstrap: []`,
 * `enable_dht: false`, `enable_mdns: false` — zero internet):
 *   1. `/ws` binary $DSS subscriptions accept every operational & channel topic
 *      (`chat`, `presence`, `orders`, `signal`, `cot`, `adjudication`).
 *   2. 3 live P2P stations (Instructor, Operator, Observer) running real
 *      `SDNNetworkWorkerClient` (`offlineMode: true`, `enableIdentify: true`)
 *      dial ONLY the isolated program-owned SDN daemon over libp2p WebSocket
 *      and mesh live over real GossipSub via the daemon's dynamic ops relay!
 *   3. Real-time synchronized simulation clock ($PRS, <150ms drift), real-time
 *      ML-DSA-65 signed scenario patches ($ORD SCENARIO_PATCH) converging to
 *      byte-identical CRDT `stateDigest()` across all 3 stations, and Observer
 *      mutation refusal.
 *   4. Instructor exercise injects ($ORD EXERCISE_INJECT) delivered to Operator
 *      and Observer over live GossipSub, while forged Operator injects are
 *      rejected by RBAC on every station.
 *   5. Encrypted 4D chat ($CHT) + live beacons ($COT) + signed session recording
 *      (`exportSessionRecording()`) + tamper rejection + deterministic cold
 *      replay (`replaySessionRecording()`) reproducing the exact CRDT digest,
 *      injects, chat log, and clock epoch.
 */

import assert from 'node:assert/strict';
import crypto from 'node:crypto';
import { execFileSync, spawn } from 'node:child_process';
import fs from 'node:fs';
import net from 'node:net';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { MessageChannel } from 'node:worker_threads';

const ROOT_DIR = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const SDN_INDEX = path.join(ROOT_DIR, 'sdn-js/dist/index.mjs');
const SDN_OPS = path.join(ROOT_DIR, 'sdn-js/dist/ops/index.mjs');

if (!fs.existsSync(SDN_INDEX) || !fs.existsSync(SDN_OPS)) {
  throw new Error('Missing built sdn-js dist bundles. Run "npm --prefix sdn-js run build:core" first.');
}

const sdn = await import(pathToFileURL(SDN_INDEX).href);
const ops = await import(pathToFileURL(SDN_OPS).href);
const flatbuffers = await import(
  pathToFileURL(path.join(ROOT_DIR, 'sdn-js/node_modules/flatbuffers/mjs/flatbuffers.js')).href
);
const { DSS, dssAction } = await import(
  pathToFileURL(path.join(ROOT_DIR, 'sdn-js/node_modules/spacedatastandards.org/lib/js/DSS/main.js')).href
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

function adaptNodePort(port) {
  const map = new Map();
  return {
    postMessage(msg, transfer) {
      port.postMessage(msg, transfer);
    },
    addEventListener(type, listener) {
      if (type !== 'message') return;
      const wrapped = (data) => listener({ data });
      map.set(listener, wrapped);
      port.on('message', wrapped);
    },
    removeEventListener(type, listener) {
      if (type !== 'message') return;
      const wrapped = map.get(listener);
      if (wrapped) {
        port.off('message', wrapped);
        map.delete(listener);
      }
    },
    start() {
      port.start?.();
    },
  };
}

function bytesToHex(bytes) {
  return Buffer.from(bytes).toString('hex');
}

function encodeDssSubscribe(target) {
  const b = new flatbuffers.Builder(128);
  const off = b.createString(target);
  DSS.startDSS(b);
  DSS.addSchemaName(b, off);
  DSS.addRequestedAction(b, dssAction.Subscribe);
  DSS.finishSizePrefixedDSSBuffer(b, DSS.endDSS(b));
  return b.asUint8Array().slice();
}

async function waitFor(label, predicate, timeoutMs = 15_000, intervalMs = 50) {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    if (predicate()) return;
    await new Promise((r) => setTimeout(r, intervalMs));
  }
  throw new Error(`Timed out waiting for: ${label}`);
}

async function createStationWorker(wsDialAddr) {
  const channel = new MessageChannel();
  const runtime = ops.attachSDNNetworkWorker(adaptNodePort(channel.port1));
  const workerClient = new ops.SDNNetworkWorkerClient(adaptNodePort(channel.port2));
  const peerId = await workerClient.init({
    offlineMode: true,
    enableIdentify: true,
    enableStorage: false,
    enableBitswap: false,
    bootstrap: [],
    edgeRelays: [],
  });
  await workerClient.dial(wsDialAddr);
  return {
    peerId,
    workerClient,
    async close() {
      await workerClient.stop();
      await runtime.dispose();
      channel.port1.close();
      channel.port2.close();
    },
  };
}

async function main() {
  const tmpRoot = fs.mkdtempSync(path.join(os.tmpdir(), 'sdn-ms-collab-e2e-'));
  let daemon = null;
  const stations = [];
  const clients = [];

  try {
    await sdn.initHDWallet();
    const daemonBin = resolveOrBuildDaemonBinary(tmpRoot);

    const homeDir = path.join(tmpRoot, 'home');
    const storageDir = path.join(tmpRoot, 'storage');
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
    const configPath = path.join(tmpRoot, 'config.yaml');
    const yaml = [
      'mode: full',
      'network:',
      '  listen:',
      '    - /ip4/127.0.0.1/tcp/0',
      '    - /ip4/127.0.0.1/tcp/0/ws',
      '  bootstrap: []',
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
      '  require_auth: false',
      '  tls_mode: disabled',
      '  local_console: false',
      '  remote_requires_sealed: false',
      `  ipfs_api_url: "http://127.0.0.1:${kuboApiPort}"`,
      `  ipfs_gateway_url: "http://127.0.0.1:${kuboGwPort}"`,
      'publishing:',
      '  enabled: true',
      '  open_schemas: ["REC.fbs"]',
      'flows:',
      '  mounts: []',
      'setup:',
      `  data_path: ${JSON.stringify(storageDir)}`,
      '',
    ].join('\n');
    fs.writeFileSync(configPath, yaml);

    let logTail = '';
    daemon = spawn(daemonBin, ['daemon', '--allow-multi-daemon', '--config', configPath], {
      cwd: tmpRoot,
      env: { ...process.env, HOME: homeDir, SDN_PLUGIN_ROOT: pluginRoot },
      stdio: ['ignore', 'pipe', 'pipe'],
      detached: true,
    });
    daemon.stdout?.on('data', (c) => {
      logTail = (logTail + c.toString('utf8')).slice(-8192);
    });
    daemon.stderr?.on('data', (c) => {
      logTail = (logTail + c.toString('utf8')).slice(-8192);
    });
    let exited = false;
    daemon.once('exit', () => {
      exited = true;
    });

    const deadline = Date.now() + 90_000;
    let healthy = false;
    while (Date.now() < deadline) {
      if (exited) {
        throw new Error(`Isolated daemon exited early:\n${logTail.slice(-3000)}`);
      }
      try {
        const res = await fetch(`${baseUrl}/api/v1/health`);
        if (res.ok) {
          healthy = true;
          break;
        }
      } catch {
        // retry
      }
      await new Promise((r) => setTimeout(r, 250));
    }
    assert.ok(healthy, 'Isolated program-owned SDN daemon did not become healthy');

    const nodeInfo = await (await fetch(`${baseUrl}/api/node/info`)).json();
    const wsListen = (nodeInfo.listen_addresses || []).find((a) => a.includes('/ws'));
    assert.ok(nodeInfo.peer_id && wsListen, 'Expected peer_id and /ws listen multiaddr');
    const wsDialAddr = wsListen.includes('/p2p/') ? wsListen : `${wsListen}/p2p/${nodeInfo.peer_id}`;

    // [1/5] Verify /ws binary $DSS accepts ALL ops/channel topics (incl. signal, cot, adjudication)
    const sessionId = 'ms-exercise-2797';
    const roomId = 'ms-room-2797';
    const wsTopics = [
      sdn.channelChatTopic(roomId),
      sdn.channelPresenceTopic(roomId),
      sdn.opsTopic(sessionId, 'orders'),
      sdn.opsTopic(sessionId, 'signal'),
      sdn.opsTopic(sessionId, 'cot'),
      sdn.opsTopic(sessionId, 'adjudication'),
    ];
    await new Promise((resolve, reject) => {
      const ws = new WebSocket(`ws://127.0.0.1:${adminPort}/ws`);
      ws.binaryType = 'arraybuffer';
      let ackIdx = 0;
      ws.addEventListener('error', (err) => reject(new Error(`WS error: ${err?.message || 'failed'}`)));
      ws.addEventListener('open', () => {
        for (const t of wsTopics) {
          ws.send(encodeDssSubscribe(t));
        }
      });
      ws.addEventListener('message', (ev) => {
        const bytes = new Uint8Array(ev.data);
        const bb = new flatbuffers.ByteBuffer(bytes);
        const dss = DSS.getSizePrefixedRootAsDSS(bb);
        try {
          assert.equal(dss.SCHEMA_NAME(), wsTopics[ackIdx], `Expected ACK for ${wsTopics[ackIdx]}`);
          assert.equal(dss.SUBSCRIBED(), true);
          ackIdx += 1;
          if (ackIdx === wsTopics.length) {
            ws.close();
            resolve();
          }
        } catch (err) {
          ws.close();
          reject(err);
        }
      });
    });
    console.log(`PASS [1/5] Isolated daemon /ws $DSS accepted all ${wsTopics.length} ops/channel topics (incl. signal, cot, adjudication)`);

    // [2/5] Connect 3 offline-mode P2P stations (Instructor, Operator, Observer) ONLY to the isolated daemon
    const [instStation, opStation, obsStation] = await Promise.all([
      createStationWorker(wsDialAddr),
      createStationWorker(wsDialAddr),
      createStationWorker(wsDialAddr),
    ]);
    stations.push(instStation, opStation, obsStation);

    const makeIdentity = async () => {
      const signSeed = sdn.randomBytes(32);
      const signPub = await ops.mlDsa65PublicKey(signSeed);
      const edSeed = sdn.randomBytes(32);
      const enc = await ops.generateHybrid();
      return {
        signSeed,
        pubHex: bytesToHex(signPub),
        edSeed,
        enc,
      };
    };
    const [instructor, operator, observer] = await Promise.all([
      makeIdentity(),
      makeIdentity(),
      makeIdentity(),
    ]);

    const roomKeys = await sdn.ChannelKeys.create(roomId);
    roomKeys.addMember({ id: 'instructor', publicKey: instructor.enc.publicKey, keyExchange: sdn.EciesKeyExchange.X25519_MLKEM768 });
    roomKeys.addMember({ id: 'operator', publicKey: operator.enc.publicKey, keyExchange: sdn.EciesKeyExchange.X25519_MLKEM768 });
    roomKeys.addMember({ id: 'observer', publicKey: observer.enc.publicKey, keyExchange: sdn.EciesKeyExchange.X25519_MLKEM768 });

    const opEvents = { clocks: [], orders: [], injects: [], chats: [], cots: [] };
    const obsEvents = { clocks: [], orders: [], injects: [], chats: [], cots: [] };
    const instEvents = { orders: [], injects: [] };

    const instructorClient = new ops.SDNOpsSessionClient(
      {
        sessionId,
        roomId,
        transport: instStation.workerClient,
        channelKeys: roomKeys,
        signer: { algorithm: 'ml-dsa-65', publicKeyHex: instructor.pubHex, privateSeed: instructor.signSeed },
        channelEd25519Seed: instructor.edSeed,
        clockAuthorityPubkey: instructor.pubHex,
      },
      {
        onOrder: (o, r) => instEvents.orders.push({ o, r }),
        onInject: (o, r) => instEvents.injects.push({ o, r }),
      },
    );
    const operatorClient = new ops.SDNOpsSessionClient(
      {
        sessionId,
        roomId,
        transport: opStation.workerClient,
        channelKeys: roomKeys,
        signer: { algorithm: 'ml-dsa-65', publicKeyHex: operator.pubHex, privateSeed: operator.signSeed },
        channelEd25519Seed: operator.edSeed,
        clockAuthorityPubkey: instructor.pubHex,
      },
      {
        onClock: (s) => opEvents.clocks.push(s),
        onOrder: (o, r) => opEvents.orders.push({ o, r }),
        onInject: (o, r) => opEvents.injects.push({ o, r }),
        onChat: (m) => opEvents.chats.push(m),
        onCot: (c) => opEvents.cots.push(c),
      },
    );
    const observerClient = new ops.SDNOpsSessionClient(
      {
        sessionId,
        roomId,
        transport: obsStation.workerClient,
        channelKeys: roomKeys,
        signer: { algorithm: 'ml-dsa-65', publicKeyHex: observer.pubHex, privateSeed: observer.signSeed },
        channelEd25519Seed: observer.edSeed,
        clockAuthorityPubkey: instructor.pubHex,
      },
      {
        onClock: (s) => obsEvents.clocks.push(s),
        onOrder: (o, r) => obsEvents.orders.push({ o, r }),
        onInject: (o, r) => obsEvents.injects.push({ o, r }),
        onChat: (m) => obsEvents.chats.push(m),
        onCot: (c) => obsEvents.cots.push(c),
      },
    );
    clients.push(instructorClient, operatorClient, observerClient);

    for (const c of clients) {
      c.setMemberRole(instructor.pubHex, 'INSTRUCTOR');
      c.setMemberRole(operator.pubHex, 'OPERATOR');
      c.setMemberRole(observer.pubHex, 'OBSERVER');
      await c.start();
    }

    // Wait briefly for GossipSub heartbeat to graft all 3 stations into the daemon's dynamic ops relay mesh.
    await new Promise((r) => setTimeout(r, 1500));
    const opPeerInfo = await opStation.workerClient.peerInfo();
    assert.equal(opPeerInfo.peers.length, 1, 'Offline-mode station must connect ONLY to the isolated program-owned daemon');
    assert.equal(opPeerInfo.peers[0], nodeInfo.peer_id);
    console.log('PASS [2/5] 3 isolated offline-mode stations meshed over real libp2p GossipSub via isolated SDN daemon');

    // [3/5] Live clock sync ($PRS) + live ML-DSA-65 scenario patches ($ORD) + RBAC observer block
    const simEpochMs = 1797811200000n; // 2026-12-21T00:00:00Z
    await instructorClient.publishClockHeartbeat({
      clockSeq: 1n,
      simEpochTaiMs: simEpochMs,
      simSpeed: 10,
      animating: true,
      driftBoundMs: 50,
    });
    await waitFor('Operator and Observer clock sync', () => opEvents.clocks.length >= 1 && obsEvents.clocks.length >= 1);
    assert.equal(opEvents.clocks[0].playbackRate, 10);
    assert.equal(obsEvents.clocks[0].playbackRate, 10);
    assert.ok(Math.abs(opEvents.clocks[0].simEpochTaiMs - obsEvents.clocks[0].simEpochTaiMs) < 150);

    await instructorClient.publishScenarioPatch({
      orderId: 'ord-inst-1',
      targetEntityId: 'SAT-25544',
      patchScope: ops.ordPatchScope.MANEUVER,
      fieldPath: 'burns.0.dv_mps',
      payloadStandard: 'MNV.fbs',
      payloadBytes: new TextEncoder().encode('1.50'),
    });
    await operatorClient.publishScenarioPatch({
      orderId: 'ord-op-1',
      targetEntityId: 'SITE-SVALBARD',
      patchScope: ops.ordPatchScope.SENSOR,
      fieldPath: 'sensors.0.min_el_deg',
      payloadStandard: 'SNR.fbs',
      payloadBytes: new TextEncoder().encode('10.0'),
    });
    // Observer attempts to mutate scenario — must be rejected by RBAC on every station!
    await observerClient.publishScenarioPatch({
      orderId: 'ord-obs-denied',
      targetEntityId: 'SAT-25544',
      patchScope: ops.ordPatchScope.MANEUVER,
      fieldPath: 'burns.0.dv_mps',
      payloadStandard: 'MNV.fbs',
      payloadBytes: new TextEncoder().encode('999.0'),
    });

    await waitFor(
      '3-station CRDT patch convergence',
      () =>
        instructorClient.crdt.compactedEntries().length === 2 &&
        operatorClient.crdt.compactedEntries().length === 2 &&
        observerClient.crdt.compactedEntries().length === 2,
    );
    const [dInst, dOp, dObs] = await Promise.all([
      instructorClient.crdt.stateDigest(),
      operatorClient.crdt.stateDigest(),
      observerClient.crdt.stateDigest(),
    ]);
    assert.equal(bytesToHex(dInst), bytesToHex(dOp), 'Instructor and Operator CRDT digests must match');
    assert.equal(bytesToHex(dOp), bytesToHex(dObs), 'Operator and Observer CRDT digests must match');
    const dvEntry = operatorClient.crdt.compactedEntries().find((e) => e.fieldPath === 'burns.0.dv_mps');
    assert.equal(new TextDecoder().decode(dvEntry.payloadBytes), '1.50', 'Observer mutation must never overwrite scenario');
    console.log(`PASS [3/5] Live 3-station clock sync (<150ms) + CRDT convergence (digest=${bytesToHex(dInst).slice(0, 16)}...) + Observer RBAC refusal`);

    // [4/5] Instructor exercise injects ($ORD EXERCISE_INJECT) + Operator inject refusal + $CHT + $COT
    await instructorClient.publishExerciseInject({
      orderId: 'inject-jammer-1',
      targetEntityId: 'SITE-SVALBARD',
      effectiveEpochTaiMs: simEpochMs + 60_000n,
      payloadStandard: 'THP.fbs',
      payloadBytes: new TextEncoder().encode('sband-jammer-on'),
      note: 'Instructor inject: S-band uplink interference at T+60s',
    });
    // Operator attempts to issue an EXERCISE_INJECT — must be refused by RBAC!
    await operatorClient.publishExerciseInject({
      orderId: 'inject-op-forged',
      targetEntityId: 'SAT-25544',
      note: 'Unauthorized operator inject',
    });
    await instructorClient.sendChatMessage('chat-2797-1', 'Exercise inject active: respond per SOP.');
    await operatorClient.publishLiveCOT({
      uid: 'OP-SITE-1',
      type: 'a-f-G-U-C',
      how: 'm-g',
      latDeg: 78.229,
      lonDeg: 15.407,
      haeM: 450,
      disclosureMode: ops.cotDisclosureMode.EXACT,
      privateRoomE2EE: true,
      timeMs: BigInt(Date.now()),
      staleMs: BigInt(Date.now() + 60_000),
    });

    await waitFor(
      'Inject, chat, and CoT delivery across stations',
      () =>
        opEvents.injects.some((x) => x.o.orderId === 'inject-jammer-1' && x.r.applied) &&
        obsEvents.injects.some((x) => x.o.orderId === 'inject-jammer-1' && x.r.applied) &&
        opEvents.chats.some((c) => c.messageId === 'chat-2797-1') &&
        obsEvents.chats.some((c) => c.messageId === 'chat-2797-1') &&
        obsEvents.cots.some((c) => c.uid === 'OP-SITE-1'),
    );
    assert.equal(operatorClient.getAppliedInjects().length, 1, 'Only instructor inject applied; operator inject refused');
    assert.equal(observerClient.getAppliedInjects().length, 1);
    assert.equal(instructorClient.getAppliedInjects().length, 1);
    console.log('PASS [4/5] Instructor exercise inject delivered + forged Operator inject refused + $CHT & $COT live');

    // [5/5] Signed session recording export, tamper detection, and deterministic cold replay
    const recording = observerClient.exportSessionRecording();
    assert.ok(recording.byteLength > 100, 'Exported binary recording must be non-empty');

    // Negative control: flip one byte inside the last recorded payload -> replay must reject tampered frame!
    const tampered = recording.slice();
    tampered[tampered.byteLength - 5] ^= 0xff;
    const noopTransport = {
      async subscribeTopic() {
        return async () => {};
      },
      async publishTopic() {},
    };
    const tamperReplayClient = new ops.SDNOpsSessionClient({
      sessionId,
      roomId,
      transport: noopTransport,
      channelKeys: roomKeys,
      signer: { algorithm: 'ml-dsa-65', publicKeyHex: observer.pubHex, privateSeed: observer.signSeed },
      channelEd25519Seed: observer.edSeed,
      clockAuthorityPubkey: instructor.pubHex,
      recordSession: false,
    });
    tamperReplayClient.setMemberRole(instructor.pubHex, 'INSTRUCTOR');
    tamperReplayClient.setMemberRole(operator.pubHex, 'OPERATOR');
    tamperReplayClient.setMemberRole(observer.pubHex, 'OBSERVER');
    const tamperSummary = await tamperReplayClient.replaySessionRecording(tampered);
    assert.ok(tamperSummary.rejectedFrames >= 1, 'Tampered frame in session recording must be rejected on replay');

    // Positive control: cold replay of authentic recording reproduces exact CRDT digest, injects, chat, clock
    const replayedChats = [];
    const replayedClocks = [];
    const replayedInjects = [];
    const coldReplayClient = new ops.SDNOpsSessionClient(
      {
        sessionId,
        roomId,
        transport: noopTransport,
        channelKeys: roomKeys,
        signer: { algorithm: 'ml-dsa-65', publicKeyHex: observer.pubHex, privateSeed: observer.signSeed },
        channelEd25519Seed: observer.edSeed,
        clockAuthorityPubkey: instructor.pubHex,
        recordSession: false,
      },
      {
        onChat: (m) => replayedChats.push(m),
        onClock: (s) => replayedClocks.push(s),
        onInject: (o, r) => {
          if (r.applied) replayedInjects.push(o);
        },
      },
    );
    coldReplayClient.setMemberRole(instructor.pubHex, 'INSTRUCTOR');
    coldReplayClient.setMemberRole(operator.pubHex, 'OPERATOR');
    coldReplayClient.setMemberRole(observer.pubHex, 'OBSERVER');
    const replaySummary = await coldReplayClient.replaySessionRecording(recording);
    assert.equal(replaySummary.rejectedFrames, 0, 'Authentic session recording must replay with 0 rejections');
    assert.equal(replaySummary.orders, 3, '2 scenario patches + 1 instructor inject replayed');
    assert.equal(replaySummary.injects, 1);
    assert.equal(replaySummary.chats, 1);
    assert.equal(replaySummary.clocks, 1);
    assert.equal(replaySummary.cots, 1);
    const replayDigest = await coldReplayClient.crdt.stateDigest();
    assert.equal(bytesToHex(replayDigest), bytesToHex(dInst), 'Cold replay CRDT digest must be bit-identical');
    assert.equal(replayedInjects[0].orderId, 'inject-jammer-1');
    assert.equal(replayedChats[0].text, 'Exercise inject active: respond per SOP.');
    assert.equal(replayedClocks[0].playbackRate, 10);
    console.log(
      `PASS [5/5] Signed session recording (${recording.byteLength} B) + tamper rejection + cold replay bit-identical (digest=${bytesToHex(replayDigest).slice(0, 16)}...)`,
    );
  } finally {
    for (const c of clients) {
      try {
        await c.stop();
      } catch {
        // ignore
      }
    }
    for (const s of stations) {
      try {
        await s.close();
      } catch {
        // ignore
      }
    }
    if (daemon?.pid && daemon.exitCode === null) {
      await new Promise((resolve) => {
        const timer = setTimeout(() => {
          try {
            process.kill(-daemon.pid, 'SIGKILL');
          } catch {
            // ignore
          }
          resolve();
        }, 3000);
        daemon.once('exit', () => {
          clearTimeout(timer);
          resolve();
        });
        try {
          process.kill(-daemon.pid, 'SIGTERM');
        } catch {
          resolve();
        }
      });
    }
    try {
      fs.rmSync(tmpRoot, { recursive: true, force: true, maxRetries: 5, retryDelay: 200 });
    } catch {
      // ignore
    }
  }
}

main()
  .then(() => {
    process.exit(0);
  })
  .catch((err) => {
    console.error(err);
    process.exit(1);
  });
