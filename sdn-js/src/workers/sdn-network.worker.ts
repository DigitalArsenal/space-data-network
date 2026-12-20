/**
 * Dedicated Browser Network Web Worker hosting libp2p (enableIdentify: true,
 * webRTC(), webRTCDirect(), circuitRelayTransport(), webSockets(),
 * webTransport()), Helia/CID retrieval, FlatSQLEngineRecordStore, and
 * configurable zero-internet bootstrap (#3321 / #2806).
 *
 * All heavy P2P networking and FlatSQL persistence run off the main render
 * thread so OrbPro maintains 120 fps. Zero JSON.parse / JSON.stringify.
 */

import { SDNNode } from '../node';
import type { SchemaName } from '../schemas';
import {
  buildWorkerSDNConfig,
  type SDNNetworkWorkerEvent,
  type SDNNetworkWorkerInitConfig,
  type SDNNetworkWorkerRequest,
  type SDNNetworkWorkerResponse,
  type WorkerPortLike,
} from './sdn-network-protocol';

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
  let activeConfig: SDNNetworkWorkerInitConfig | null = null;

  const postEvent = (ev: SDNNetworkWorkerEvent, transfer?: Transferable[]) => {
    port.postMessage(ev, transfer);
  };

  const postResp = (resp: SDNNetworkWorkerResponse, transfer?: Transferable[]) => {
    port.postMessage(resp, transfer);
  };

  const onMessage = async (ev: MessageEvent) => {
    const req = ev.data as SDNNetworkWorkerRequest;
    if (!req || typeof req !== 'object' || typeof req.id !== 'number') return;

    try {
      switch (req.kind) {
        case 'init': {
          if (node) {
            await node.stop();
            node = null;
          }
          activeConfig = req.config;
          const sdnConfig = buildWorkerSDNConfig(req.config);
          node = await SDNNode.create(sdnConfig, {
            onPeerConnected: (peerId: string) => postEvent({ event: 'peer-connect', peerId }),
            onPeerDisconnected: (peerId: string) => postEvent({ event: 'peer-disconnect', peerId }),
          });
          const peerId = node.peerId;
          postEvent({
            event: 'ready',
            peerId,
            offlineMode: sdnConfig.offlineMode === true,
            enableIdentify: sdnConfig.enableIdentify === true,
          });
          postResp({ id: req.id, ok: true, peerId });
          return;
        }
        case 'stop': {
          if (node) {
            await node.stop();
            node = null;
          }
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
        case 'fetchCidBytes': {
          if (!node) throw new Error('network worker not initialized');
          const bytes = (await node.fetchCIDBytes(req.cid)).slice();
          postResp({ id: req.id, ok: true, bytes }, [bytes.buffer]);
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
      if (node) {
        await node.stop();
        node = null;
      }
    },
  };
}

// Auto-bind when executed directly as a DedicatedWorkerGlobalScope.
const maybeSelf = globalThis as unknown as {
  postMessage?: WorkerPortLike['postMessage'];
  addEventListener?: WorkerPortLike['addEventListener'];
  removeEventListener?: WorkerPortLike['removeEventListener'];
  document?: unknown;
};
if (typeof maybeSelf.document === 'undefined' && typeof maybeSelf.postMessage === 'function' && typeof maybeSelf.addEventListener === 'function') {
  attachSDNNetworkWorker(maybeSelf as unknown as WorkerPortLike);
}
