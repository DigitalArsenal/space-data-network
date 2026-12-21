/**
 * Dedicated Browser Network Web Worker hosting libp2p (enableIdentify: true,
 * webSockets(), webTransport(), circuitRelayTransport() — pairing with Window-
 * side WindowWebRTCProxy for RTCPeerConnection), pure Helia/Bitswap block
 * exchange, dedicated 30-day TTL IndexedDB peer `$EPM` cache, home-node
 * delegated IPNS/$PNM publication, and zero-OPFS-contention networking
 * (`enableStorage: false` by default) (#3321 / #3360, T-01 & T-12).
 *
 * Zero JSON.parse / JSON.stringify; binary Transferable ArrayBuffers only.
 */

import { CID } from 'multiformats/cid';
import { sha256 } from 'multiformats/hashes/sha2';
import type { Helia } from 'helia';
import { SDNNode } from '../node';
import { createHeliaFromLibp2p } from '../helia';
import { configureHDWalletRuntime } from '../crypto/hd-wallet';
import { BrowserPeerEPMCache } from '../ops/peer-epm-cache';
import type { SchemaName } from '../schemas';
import {
  buildWorkerSDNConfig,
  type SDNNetworkWorkerEvent,
  type SDNNetworkWorkerInitConfig,
  type SDNNetworkWorkerRequest,
  type SDNNetworkWorkerResponse,
  type WorkerPortLike,
} from './sdn-network-protocol';
import type { WebRTCProxyOutboundMessage } from './webrtc-window-proxy';

const RAW_CODEC = 0x55;

export interface SDNNetworkWorkerRuntime {
  dispose(): Promise<void>;
}

/**
 * Attach the SDN Network Worker request/event handler to any Worker global
 * scope or MessagePort (enabling identical execution inside a real browser
 * Web Worker and an in-process MessageChannel test harness).
 */
export function attachSDNNetworkWorker(port: WorkerPortLike): SDNNetworkWorkerRuntime {
  let node: SDNNode | null = null;
  let helia: Helia | null = null;
  let activeConfig: SDNNetworkWorkerInitConfig | null = null;
  let webrtcPort: MessagePort | null = null;
  const peerEpmCache = new BrowserPeerEPMCache();

  const postEvent = (ev: SDNNetworkWorkerEvent, transfer?: Transferable[]) => {
    port.postMessage(ev, transfer);
  };

  const postResp = (resp: SDNNetworkWorkerResponse, transfer?: Transferable[]) => {
    port.postMessage(resp, transfer);
  };

  const onWebRtcMessage = (ev: MessageEvent) => {
    const msg = ev.data as WebRTCProxyOutboundMessage;
    if (!msg || typeof msg !== 'object') return;
    if (msg.kind === 'webrtc-data' && msg.data instanceof Uint8Array) {
      const copy = msg.data.slice();
      postEvent({ event: 'webrtc-data', peerId: msg.peerId, data: copy }, [copy.buffer]);
    }
  };

  const cleanupNode = async () => {
    if (helia) {
      try {
        await helia.stop();
      } catch {
        // ignore
      }
      helia = null;
    }
    if (node) {
      try {
        await node.stop();
      } catch {
        // ignore
      }
      node = null;
    }
  };

  const onMessage = async (ev: MessageEvent) => {
    const req = ev.data as SDNNetworkWorkerRequest;
    if (!req || typeof req !== 'object' || typeof req.id !== 'number') return;

    try {
      switch (req.kind) {
        case 'init': {
          await cleanupNode();
          activeConfig = req.config;
          if (req.config.walletRuntimeUrl) configureHDWalletRuntime({ url: req.config.walletRuntimeUrl });
          const sdnConfig = buildWorkerSDNConfig(req.config);
          node = await SDNNode.create(sdnConfig, {
            onPeerConnected: (peerId: string) => postEvent({ event: 'peer-connect', peerId }),
            onPeerDisconnected: (peerId: string) => postEvent({ event: 'peer-disconnect', peerId }),
          });
          const enableBitswap = req.config.enableBitswap !== false;
          if (enableBitswap) {
            const lp = node.getLibp2p();
            if (lp) {
              // Pure Bitswap over libp2p (zero HTTP trustless gateways!).
              helia = await createHeliaFromLibp2p(lp, { ipfsTrustlessGateways: [] });
            }
          }
          const peerId = node.peerId;
          postEvent({
            event: 'ready',
            peerId,
            offlineMode: sdnConfig.offlineMode === true,
            enableIdentify: sdnConfig.enableIdentify === true,
            enableStorage: sdnConfig.enableStorage === true,
            enableBitswap: helia !== null,
          });
          postResp({ id: req.id, ok: true, peerId });
          return;
        }
        case 'stop': {
          await cleanupNode();
          postResp({ id: req.id, ok: true });
          return;
        }
        case 'peerInfo': {
          if (!node) throw new Error('network worker not initialized');
          postResp({
            id: req.id,
            ok: true,
            peerId: node.peerId,
            peers: node.peers,
            topics: node.listSubscribedTopics(),
          });
          return;
        }
        case 'dial': {
          if (!node) throw new Error('network worker not initialized');
          await node.dial(req.multiaddr);
          postResp({ id: req.id, ok: true });
          return;
        }
        case 'subscribeTopic': {
          if (!node) throw new Error('network worker not initialized');
          await node.subscribeTopic(req.topic, (bytes, from) => {
            const copy = bytes.slice();
            postEvent({ event: 'pubsub', topic: req.topic, from, data: copy }, [copy.buffer]);
          });
          postResp({ id: req.id, ok: true });
          return;
        }
        case 'unsubscribeTopic': {
          if (!node) throw new Error('network worker not initialized');
          await node.unsubscribeTopic(req.topic);
          postResp({ id: req.id, ok: true });
          return;
        }
        case 'publishTopic': {
          if (!node) throw new Error('network worker not initialized');
          await node.publishTopic(req.topic, req.data);
          postResp({ id: req.id, ok: true });
          return;
        }
        case 'publishSchema': {
          if (!node) throw new Error('network worker not initialized');
          const cid = await node.publish(req.schema as SchemaName, req.data);
          postResp({ id: req.id, ok: true, cid });
          return;
        }
        case 'subscribeSchema': {
          if (!node) throw new Error('network worker not initialized');
          await node.subscribeRaw(req.schema, (bytes, from) => {
            const copy = bytes.slice();
            postEvent({ event: 'schema', schema: req.schema, from, data: copy }, [copy.buffer]);
          });
          postResp({ id: req.id, ok: true });
          return;
        }
        case 'unsubscribeSchema': {
          if (!node) throw new Error('network worker not initialized');
          await node.unsubscribeRaw(req.schema);
          postResp({ id: req.id, ok: true });
          return;
        }
        case 'putCidBytes': {
          if (!helia) throw new Error('Helia/Bitswap not enabled in network worker');
          const digest = await sha256.digest(req.bytes);
          const cid = CID.createV1(RAW_CODEC, digest);
          await helia.blockstore.put(cid, req.bytes);
          postResp({ id: req.id, ok: true, cid: cid.toString() });
          return;
        }
        case 'fetchCidBytes': {
          if (!node) throw new Error('network worker not initialized');
          if (helia) {
            const parsed = CID.parse(req.cid);
            const timeoutMs = req.timeoutMs && req.timeoutMs > 0 ? req.timeoutMs : 15000;
            const ctrl = new AbortController();
            const timer = setTimeout(() => ctrl.abort(), timeoutMs);
            try {
              const rawOrIter = await helia.blockstore.get(parsed, { signal: ctrl.signal });
              let copy: Uint8Array;
              if (rawOrIter instanceof Uint8Array) {
                copy = rawOrIter.slice();
              } else {
                const chunks: Uint8Array[] = [];
                let total = 0;
                for await (const ch of rawOrIter) {
                  chunks.push(ch);
                  total += ch.byteLength;
                }
                copy = new Uint8Array(total);
                let off = 0;
                for (const ch of chunks) {
                  copy.set(ch, off);
                  off += ch.byteLength;
                }
              }
              postResp({ id: req.id, ok: true, bytes: copy }, [copy.buffer]);
              return;
            } finally {
              clearTimeout(timer);
            }
          }
          const bytes = (await node.fetchCIDBytes(req.cid)).slice();
          postResp({ id: req.id, ok: true, bytes }, [bytes.buffer]);
          return;
        }
        case 'cachePeerEpm': {
          const rec = await peerEpmCache.put({
            cid: req.cid,
            peerId: req.peerId,
            epmBytes: req.epmBytes,
            revisionSeq: req.revisionSeq,
            pinned: req.pinned,
            nowMs: req.nowMs,
          });
          postResp({ id: req.id, ok: true, cid: rec.cid, peerId: rec.peerId });
          return;
        }
        case 'getPeerEpm': {
          const rec = await peerEpmCache.getByPeer(req.peerId);
          if (!rec) {
            postResp({ id: req.id, ok: false, error: `peer EPM not cached: ${req.peerId}` });
            return;
          }
          const copy = rec.epmBytes.slice();
          postResp({ id: req.id, ok: true, cid: rec.cid, peerId: rec.peerId, bytes: copy }, [copy.buffer]);
          return;
        }
        case 'sweepPeerEpmCache': {
          const summary = await peerEpmCache.sweepExpired(req.nowMs);
          postResp({
            id: req.id,
            ok: true,
            swept: summary.swept,
            remaining: summary.remaining,
            pinned: summary.pinned,
          });
          return;
        }
        case 'publishDelegatedPnm': {
          // Home-node delegated IPNS/$PNM publication (browser sends signed binary
          // $PNM to its home full node instead of running heavy DHT announces).
          const base = (req.homeNodeUrl ?? activeConfig?.delegatedRoutingBaseUrl ?? '').replace(/\/+$/, '');
          if (!base) {
            throw new Error('delegated IPNS/$PNM publish requires homeNodeUrl or delegatedRoutingBaseUrl');
          }
          const res = await fetch(`${base}/api/v1/data/pnm`, {
            method: 'POST',
            headers: { 'Content-Type': 'application/x-flatbuffers' },
            body: req.pnmBytes.slice(),
          });
          if (!res.ok) {
            throw new Error(`home-node delegated $PNM publish failed: HTTP ${res.status}`);
          }
          postResp({ id: req.id, ok: true, statusCode: res.status });
          return;
        }
        case 'attachWebRtcProxy': {
          if (webrtcPort) {
            webrtcPort.removeEventListener('message', onWebRtcMessage);
            try {
              webrtcPort.close();
            } catch {
              // ignore
            }
          }
          webrtcPort = req.port;
          webrtcPort.addEventListener('message', onWebRtcMessage);
          webrtcPort.start?.();
          postResp({ id: req.id, ok: true });
          return;
        }
        case 'sendWebRtcFrame': {
          if (!webrtcPort) throw new Error('Window WebRTC proxy port not attached');
          const copy = req.data.slice();
          webrtcPort.postMessage({ kind: 'webrtc-send', peerId: req.peerId, data: copy }, [copy.buffer]);
          postResp({ id: req.id, ok: true });
          return;
        }
        case 'fetchRecordByCid': {
          // Binary FlatBuffer fetch via SDN node record store or HTTP open-record endpoint.
          if (node) {
            const local = await node.get(req.schema as SchemaName, req.cid);
            if (local?.data && local.data.byteLength > 0) {
              const copy = local.data.slice();
              postResp({ id: req.id, ok: true, bytes: copy }, [copy.buffer]);
              return;
            }
          }
          const base = (req.baseUrl ?? activeConfig?.delegatedRoutingBaseUrl ?? '').replace(/\/+$/, '');
          if (!base) {
            throw new Error(`record ${req.schema}/${req.cid} not found locally and no baseUrl configured`);
          }
          const url = `${base}/api/v1/data/records/${encodeURIComponent(req.schema)}/${encodeURIComponent(req.cid)}`;
          const res = await fetch(url, { headers: { Accept: 'application/x-flatbuffers' } });
          if (!res.ok) {
            throw new Error(`fetchRecordByCid HTTP ${res.status} for ${req.schema}/${req.cid}`);
          }
          const buf = new Uint8Array(await res.arrayBuffer());
          postResp({ id: req.id, ok: true, bytes: buf }, [buf.buffer]);
          return;
        }
        case 'listTopics': {
          if (!node) throw new Error('network worker not initialized');
          postResp({ id: req.id, ok: true, topics: node.listSubscribedTopics() });
          return;
        }
        default: {
          throw new Error(`unknown worker request kind`);
        }
      }
    } catch (err) {
      const message = err instanceof Error ? err.message : String(err);
      postResp({ id: req.id, ok: false, error: message });
    }
  };

  port.addEventListener('message', onMessage);
  port.start?.();

  return {
    async dispose() {
      port.removeEventListener('message', onMessage);
      if (webrtcPort) {
        webrtcPort.removeEventListener('message', onWebRtcMessage);
        try {
          webrtcPort.close();
        } catch {
          // ignore
        }
        webrtcPort = null;
      }
      await cleanupNode();
    },
  };
}
