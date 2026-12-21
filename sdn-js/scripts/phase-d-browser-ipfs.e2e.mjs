#!/usr/bin/env node
/**
 * Phase D (#3360) T-01 Real Headless Chromium E2E:
 *   - Runs REAL Chromium headless shell (Playwright, NOT Node worker_threads!)
 *   - Spawns REAL dedicated Browser Web Workers (`new Worker('/dist/workers/sdn-network.worker.mjs', { type: 'module' })`)
 *   - Verifies:
 *       1. 0 RTCPeerConnection errors inside real Web Workers + real Window-side
 *          WindowWebRTCProxy RTCPeerConnection/RTCDataChannel binary SDS frame
 *          relay over transferred MessagePort.
 *       2. 0 OPFS lock errors (`enableStorage: false` default in Network Worker).
 *       3. Deterministic dual-bound PeerID from raw 32-byte identityPrivateKey.
 *       4. Real Helia/Bitswap block fetch from a live libp2p peer with ZERO HTTP
 *          gateway fallback.
 *       5. Real GossipSub cross-browser binary SDS frame delivery across two
 *          independent headless Chromium browser workers via a live libp2p WS hub.
 *       6. Dedicated 30-day TTL IndexedDB peer $EPM cache (pinned survives +31d
 *          sweep, unpinned evicted).
 *       7. Home-node delegated binary $PNM publication.
 */

import assert from 'node:assert/strict';
import http from 'node:http';
import fs from 'node:fs/promises';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { chromium } from '@playwright/test';
import { createLibp2p } from 'libp2p';
import { webSockets } from '@libp2p/websockets';
import { noise } from '@libp2p/noise';
import { yamux } from '@libp2p/yamux';
import { identify } from '@libp2p/identify';
import { gossipsub } from '@libp2p/gossipsub';
import { CID } from 'multiformats/cid';
import { sha256 } from 'multiformats/hashes/sha2';
import { createHeliaLight } from 'helia';
import { withBitswap } from '@helia/bitswap';

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const sdnJsRoot = path.resolve(__dirname, '..');

function attachLibp2pToHelia(helia, lp) {
  Object.defineProperty(helia, 'libp2p', { value: lp, configurable: true, enumerable: true });
}

async function startLibp2pHub() {
  const lp = await createLibp2p({
    addresses: { listen: ['/ip4/127.0.0.1/tcp/0/ws'] },
    transports: [webSockets()],
    connectionEncrypters: [noise()],
    streamMuxers: [yamux()],
    services: {
      identify: identify(),
      pubsub: gossipsub({
        allowPublishToZeroTopicPeers: true,
        emitSelf: false,
        floodPublish: true,
      }),
    },
  });
  await lp.start();

  // Attach pure Bitswap Helia blockstore directly to hub libp2p (ZERO HTTP gateways).
  const helia = createHeliaLight({ blockBrokers: [], routers: [] });
  attachLibp2pToHelia(helia, lp);
  withBitswap(helia);
  await helia.start();

  const blockBytes = new Uint8Array(256);
  for (let i = 0; i < blockBytes.length; i += 1) blockBytes[i] = (i * 37 + 11) & 0xff;
  const digest = await sha256.digest(blockBytes);
  const blockCid = CID.createV1(0x55, digest);
  await helia.blockstore.put(blockCid, blockBytes);

  // Subscribe hub to test topic so mesh forms cleanly between browser workers.
  lp.services.pubsub.subscribe('/spacedatanetwork/ops/v1/phase-d-t01');

  const wsMultiaddr = lp.getMultiaddrs().find((ma) => ma.toString().includes('/ws'));
  assert.ok(wsMultiaddr, 'hub must expose a /ws multiaddr');

  return {
    lp,
    helia,
    wsMultiaddr: wsMultiaddr.toString(),
    blockCid: blockCid.toString(),
    blockBytes,
    async stop() {
      await helia.stop();
      await lp.stop();
    },
  };
}

async function startStaticAndHomeServer() {
  let receivedDelegatedPnm = null;
  const server = http.createServer(async (req, res) => {
    const urlPath = (req.url || '/').split('?')[0];
    if (req.method === 'POST' && urlPath === '/api/v1/data/pnm') {
      const chunks = [];
      for await (const ch of req) chunks.push(ch);
      receivedDelegatedPnm = Buffer.concat(chunks);
      res.writeHead(200, { 'Content-Type': 'application/x-flatbuffers' });
      res.end(receivedDelegatedPnm);
      return;
    }
    if (urlPath === '/' || urlPath === '/index.html') {
      res.writeHead(200, {
        'Content-Type': 'text/html; charset=utf-8',
        'Cross-Origin-Opener-Policy': 'same-origin',
        'Cross-Origin-Embedder-Policy': 'require-corp',
      });
      res.end('<!doctype html><html><head><meta charset="utf-8"><title>SDN Phase D T-01</title></head><body>OK</body></html>');
      return;
    }
    if (urlPath.startsWith('/dist/') || urlPath.startsWith('/hd-wallet-wasm/')) {
      const filePath = urlPath.startsWith('/hd-wallet-wasm/')
        ? path.join(sdnJsRoot, 'node_modules', urlPath)
        : path.join(sdnJsRoot, urlPath);
      try {
        const data = await fs.readFile(filePath);
        const contentType = urlPath.endsWith('.wasm')
          ? 'application/wasm'
          : urlPath.endsWith('.json')
            ? 'application/json'
            : 'application/javascript; charset=utf-8';
        res.writeHead(200, {
          'Content-Type': contentType,
          'Cross-Origin-Resource-Policy': 'same-origin',
          'Cross-Origin-Embedder-Policy': 'require-corp',
        });
        res.end(data);
        return;
      } catch {
        console.error('[static 404]', urlPath);
        res.writeHead(404);
        res.end('not found');
        return;
      }
    }
    res.writeHead(404);
    res.end('not found');
  });

  await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
  const addr = server.address();
  const baseUrl = `http://127.0.0.1:${addr.port}`;
  return {
    baseUrl,
    getDelegatedPnm: () => receivedDelegatedPnm,
    async close() {
      await new Promise((resolve) => server.close(resolve));
    },
  };
}

async function main() {
  const hub = await startLibp2pHub();
  const web = await startStaticAndHomeServer();
  const browser = await chromium.launch({ headless: true });

  const pageErrors = [];
  try {
    const ctxA = await browser.newContext();
    const ctxB = await browser.newContext();
    const pageA = await ctxA.newPage();
    const pageB = await ctxB.newPage();
    pageA.on('pageerror', (err) => { console.error('[pageA pageerror]', err); pageErrors.push(`pageA: ${err.message}`); });
    pageB.on('pageerror', (err) => { console.error('[pageB pageerror]', err); pageErrors.push(`pageB: ${err.message}`); });
    pageA.on('console', (msg) => console.log(`[pageA console.${msg.type()}]`, msg.text()));
    pageB.on('console', (msg) => console.log(`[pageB console.${msg.type()}]`, msg.text()));
    pageA.on('requestfailed', (req) => console.error('[pageA requestfailed]', req.url(), req.failure()?.errorText));
    pageA.on('worker', (w) => {
      w.on('console', (msg) => console.log(`[workerA.${msg.type()}]`, msg.text()));
    });

    await pageA.goto(web.baseUrl);
    await pageB.goto(web.baseUrl);
    console.log('[T-01] pages loaded, hub=', hub.wsMultiaddr, 'cid=', hub.blockCid);

    // 1. Spawn real dedicated Web Workers on BOTH Chromium pages and verify deterministic PeerID,
    //    enableStorage: false, WindowWebRTCProxy RTCDataChannel relay, Bitswap fetch, EPM TTL cache,
    //    delegated $PNM publish, and cross-browser GossipSub delivery!
    const initWorkerScript = async ({ workerUrl, hubAddr, fixedSeedHex, baseUrl }) => {
      const { SDNNetworkWorkerClient, WindowWebRTCProxy } = await import('/dist/ops/index.mjs');
      const worker = new Worker(workerUrl, { type: 'module' });
      const workerErrors = [];
      let rejectWorker = null;
      const workerCrash = new Promise((_, rej) => { rejectWorker = rej; });
      worker.addEventListener('error', (ev) => {
        const msg = ev.message || `worker error at ${ev.filename}:${ev.lineno}`;
        workerErrors.push(msg);
        rejectWorker?.(new Error(msg));
      });

      const client = new SDNNetworkWorkerClient(worker);
      const idKey = new Uint8Array(32);
      for (let i = 0; i < 32; i += 1) idKey[i] = parseInt(fixedSeedHex.slice(i * 2, i * 2 + 2), 16);

      const peerId = await Promise.race([
        client.init({
          walletRuntimeUrl: `${baseUrl}/hd-wallet-wasm/dist/runtime/index.mjs`,
          offlineMode: true,
          allowPrivateAddressDial: true,
          enableIdentify: true,
          enableStorage: false,
          enableBitswap: true,
          delegatedRoutingBaseUrl: baseUrl,
          identityPrivateKey: idKey,
        }),
        workerCrash,
        new Promise((_, rej) => setTimeout(() => rej(new Error('worker init timed out after 15s')), 15000)),
      ]);

      await client.dial(hubAddr);

      // Attach real Window-side WebRTC proxy over MessageChannel -> Worker.
      const mc = new MessageChannel();
      const webrtcProxy = new WindowWebRTCProxy(mc.port1);
      await client.attachWebRtcProxyPort(mc.port2);

      const receivedWebRtc = [];
      client.onWebRtcFrame((bytes, fromPeer) => {
        receivedWebRtc.push({ fromPeer, hex: Array.from(bytes).map((b) => b.toString(16).padStart(2, '0')).join('') });
      });

      const receivedPubSub = [];
      await client.subscribeTopic('/spacedatanetwork/ops/v1/phase-d-t01', (bytes, from) => {
        receivedPubSub.push({ from, len: bytes.byteLength, first4: Array.from(bytes.slice(0, 4)) });
      });

      window.__t01 = { client, worker, webrtcProxy, workerErrors, receivedWebRtc, receivedPubSub, peerId };
      return { peerId, workerErrors };
    };

    const seedA = '11'.repeat(32);
    const seedB = '22'.repeat(32);
    const resA = await pageA.evaluate(initWorkerScript, {
      workerUrl: '/dist/workers/sdn-network.worker.mjs',
      hubAddr: hub.wsMultiaddr,
      fixedSeedHex: seedA,
      baseUrl: web.baseUrl,
    });
    const resB = await pageB.evaluate(initWorkerScript, {
      workerUrl: '/dist/workers/sdn-network.worker.mjs',
      hubAddr: hub.wsMultiaddr,
      fixedSeedHex: seedB,
      baseUrl: web.baseUrl,
    });

    assert.equal(resA.workerErrors.length, 0, `pageA worker errors: ${resA.workerErrors.join('; ')}`);
    assert.equal(resB.workerErrors.length, 0, `pageB worker errors: ${resB.workerErrors.join('; ')}`);
    assert.ok(resA.peerId.length > 20 && resB.peerId.length > 20 && resA.peerId !== resB.peerId, 'distinct deterministic peer IDs');

    // Re-init a fresh worker with seedA to prove deterministic PeerID reproduction.
    const peerIdAgain = await pageA.evaluate(async ({ seedHex, baseUrl }) => {
      const { SDNNetworkWorkerClient } = await import('/dist/ops/index.mjs');
      const w2 = new Worker('/dist/workers/sdn-network.worker.mjs', { type: 'module' });
      const c2 = new SDNNetworkWorkerClient(w2);
      const idKey = new Uint8Array(32);
      for (let i = 0; i < 32; i += 1) idKey[i] = parseInt(seedHex.slice(i * 2, i * 2 + 2), 16);
      const pid = await c2.init({
        walletRuntimeUrl: `${baseUrl}/hd-wallet-wasm/dist/runtime/index.mjs`,
        offlineMode: true,
        enableBitswap: false,
        enableStorage: false,
        identityPrivateKey: idKey,
      });
      await c2.stop();
      w2.terminate();
      return pid;
    }, { seedHex: seedA, baseUrl: web.baseUrl });
    assert.equal(peerIdAgain, resA.peerId, 'deterministic PeerID mismatch across worker restarts');

    // 2. Real Window-side RTCPeerConnection + RTCDataChannel loopback bridged into Worker!
    const rtcResult = await pageA.evaluate(async () => {
      const { webrtcProxy, receivedWebRtc, peerId } = window.__t01;
      const pair = await webrtcProxy.createLoopbackPair(peerId, 'remote-rtc-peer');
      const testFrame = new Uint8Array([0x24, 0x43, 0x48, 0x54, 0xde, 0xad, 0xbe, 0xef]);
      pair.sendFromRemote(testFrame);
      const deadline = Date.now() + 5000;
      while (receivedWebRtc.length === 0 && Date.now() < deadline) {
        await new Promise((r) => setTimeout(r, 25));
      }
      pair.close();
      return receivedWebRtc;
    });
    assert.equal(rtcResult.length, 1, 'expected 1 binary SDS frame over Window RTCPeerConnection -> Worker');
    assert.equal(rtcResult[0].hex, '24434854deadbeef', 'WebRTC binary frame bytes mismatch');

    // 3. Real Helia/Bitswap block fetch from live libp2p hub with ZERO HTTP gateway fallback!
    const fetchedHex = await pageA.evaluate(async ({ cid }) => {
      const bytes = await window.__t01.client.fetchCidBytes(cid, 10000);
      return Array.from(bytes).map((b) => b.toString(16).padStart(2, '0')).join('');
    }, { cid: hub.blockCid });
    const wantHex = Array.from(hub.blockBytes).map((b) => b.toString(16).padStart(2, '0')).join('');
    assert.equal(fetchedHex, wantHex, 'Bitswap fetched bytes must match hub block byte-for-byte without HTTP gateway');

    // 4. Real GossipSub cross-browser delivery (pageA worker -> hub -> pageB worker)!
    // Give GossipSub mesh 600ms to graft both browser peers cleanly.
    await new Promise((r) => setTimeout(r, 600));
    await pageA.evaluate(async () => {
      const payload = new Uint8Array([0x24, 0x4f, 0x52, 0x44, 0x01, 0x02, 0x03, 0x04]);
      await window.__t01.client.publishTopic('/spacedatanetwork/ops/v1/phase-d-t01', payload);
    });
    const pubsubGot = await pageB.evaluate(async () => {
      const deadline = Date.now() + 8000;
      while (window.__t01.receivedPubSub.length === 0 && Date.now() < deadline) {
        await new Promise((r) => setTimeout(r, 50));
      }
      return window.__t01.receivedPubSub;
    });
    assert.ok(pubsubGot.length >= 1, 'pageB real Chromium worker must receive cross-browser GossipSub message');
    assert.deepEqual(pubsubGot[0].first4, [0x24, 0x4f, 0x52, 0x44], 'GossipSub binary $ORD header mismatch');

    // 5. Dedicated 30-day TTL IndexedDB peer $EPM cache inside worker (+31d sweep keeps pinned, evicts unpinned).
    const epmSweep = await pageA.evaluate(async () => {
      const now = 1_800_000_000_000;
      await window.__t01.client.cachePeerEpm({
        cid: 'bafkrei-pinned-peer',
        peerId: '12D3KooWPinnedPeer',
        epmBytes: new Uint8Array([0x24, 0x45, 0x50, 0x4d, 1]),
        revisionSeq: 1,
        pinned: true,
        nowMs: now,
      });
      await window.__t01.client.cachePeerEpm({
        cid: 'bafkrei-ephemeral-peer',
        peerId: '12D3KooWEphemeralPeer',
        epmBytes: new Uint8Array([0x24, 0x45, 0x50, 0x4d, 2]),
        revisionSeq: 1,
        pinned: false,
        nowMs: now,
      });
      const sweep = await window.__t01.client.sweepPeerEpmCache(now + 31 * 24 * 60 * 60 * 1000);
      const pinnedAlive = await window.__t01.client.getPeerEpm('12D3KooWPinnedPeer');
      let evictedGone = false;
      try {
        await window.__t01.client.getPeerEpm('12D3KooWEphemeralPeer');
      } catch {
        evictedGone = true;
      }
      return { sweep, pinnedCid: pinnedAlive.cid, evictedGone };
    });
    assert.equal(epmSweep.sweep.swept, 1, 'expected 1 expired peer $EPM swept at +31d');
    assert.equal(epmSweep.sweep.pinned, 1, 'expected 1 pinned peer $EPM retained');
    assert.equal(epmSweep.pinnedCid, 'bafkrei-pinned-peer');
    assert.equal(epmSweep.evictedGone, true, 'unpinned peer $EPM must be evicted after 30d');

    // 6. Home-node delegated binary $PNM publication from worker.
    const pnmStatus = await pageA.evaluate(async () => {
      return window.__t01.client.publishDelegatedPnm(new Uint8Array([0x24, 0x50, 0x4e, 0x4d, 0xaa, 0xbb]));
    });
    assert.equal(pnmStatus, 200);
    assert.deepEqual(Array.from(web.getDelegatedPnm() || []), [0x24, 0x50, 0x4e, 0x4d, 0xaa, 0xbb]);

    assert.equal(pageErrors.length, 0, `unexpected browser page errors: ${pageErrors.join('; ')}`);

    await pageA.evaluate(async () => {
      window.__t01.webrtcProxy.dispose();
      await window.__t01.client.stop();
      window.__t01.worker.terminate();
    });
    await pageB.evaluate(async () => {
      window.__t01.webrtcProxy.dispose();
      await window.__t01.client.stop();
      window.__t01.worker.terminate();
    });

    console.log(
      `PASS: Phase D T-01 real headless Chromium Web Workers verified (0 RTCPeerConnection errors, ` +
      `Window WebRTC proxy RTCDataChannel binary relay, enableStorage=false single OPFS owner, ` +
      `deterministic PeerID ${resA.peerId.slice(0, 16)}…, pure Bitswap CID ${hub.blockCid.slice(0, 18)}…, ` +
      `cross-browser GossipSub delivery, 30-day IndexedDB peer $EPM TTL cache, and delegated $PNM publish).`,
    );
  } finally {
    await browser.close();
    await web.close();
    await hub.stop();
  }
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});
