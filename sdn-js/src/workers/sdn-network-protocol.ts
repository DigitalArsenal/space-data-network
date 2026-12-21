/**
 * Structured-clone + zero-copy Transferable binary RPC protocol between the
 * renderer main thread and the dedicated `sdn-network.worker.ts` (#3321 / #3360).
 *
 * ZERO JSON.parse / JSON.stringify: every SDS record frame crosses the worker
 * boundary as a transferred Uint8Array / ArrayBuffer.
 *
 * Single-OPFS-owner law (#3360, T-12): the Network Web Worker defaults to
 * `enableStorage: false` so ONLY the main thread owns `FlatSQLEngineRecordStore`
 * OPFS handles, while peer `$EPM` CIDs live in the dedicated 30-day IndexedDB
 * cache and IPFS blocks travel over pure Bitswap.
 */

import type { SDNConfig } from '../node';

export interface SDNNetworkWorkerInitConfig {
  /**
   * URL of the host's served hd-wallet-wasm runtime (the page's
   * `import.meta.resolve('hd-wallet-wasm')`). A worker has no import map, so the
   * page hands the URL; sdn-js never bundles the wallet.
   */
  walletRuntimeUrl?: string;
  /** Override SDNNode config; enableIdentify defaults to true off-main-thread. */
  edgeRelays?: string[];
  bootstrapPeers?: string[];
  includeIPFSBootstrap?: boolean;
  /** Zero-internet / air-gapped LAN bootstrap mode (#2806). */
  offlineMode?: boolean;
  /** Defaults to true in the dedicated Network Web Worker so circuit-relay-v2 & GossipSub work. */
  enableIdentify?: boolean;
  /** Optional Kad-DHT (safe inside dedicated worker; defaults to false unless needed). */
  enableDHT?: boolean;
  /** Defaults to false (#3360) so the main thread remains the sole OPFS FlatSQL owner. */
  enableStorage?: boolean;
  /** Defaults to true (#3360) so the worker attaches pure Helia/Bitswap over libp2p. */
  enableBitswap?: boolean;
  storeName?: string;
  allowPrivateAddressDial?: boolean;
  /** Optional IPIP-337 / home full-node base URL for delegated IPNS/$PNM publication. */
  delegatedRoutingBaseUrl?: string;
  /** Optional private Ed25519 seed (32 bytes) for signing. */
  privateKey?: Uint8Array;
  /** Optional raw secp256k1 identity private key (32 bytes) for deterministic PeerID. */
  identityPrivateKey?: Uint8Array;
}

export type SDNNetworkWorkerRequest =
  | { id: number; kind: 'init'; config: SDNNetworkWorkerInitConfig }
  | { id: number; kind: 'stop' }
  | { id: number; kind: 'peerInfo' }
  | { id: number; kind: 'dial'; multiaddr: string }
  | { id: number; kind: 'subscribeTopic'; topic: string }
  | { id: number; kind: 'unsubscribeTopic'; topic: string }
  | { id: number; kind: 'publishTopic'; topic: string; data: Uint8Array }
  | { id: number; kind: 'publishSchema'; schema: string; data: Uint8Array }
  | { id: number; kind: 'subscribeSchema'; schema: string }
  | { id: number; kind: 'unsubscribeSchema'; schema: string }
  | { id: number; kind: 'fetchRecordByCid'; schema: string; cid: string; baseUrl?: string }
  | { id: number; kind: 'putCidBytes'; bytes: Uint8Array }
  | { id: number; kind: 'fetchCidBytes'; cid: string; timeoutMs?: number }
  | { id: number; kind: 'cachePeerEpm'; cid: string; peerId: string; epmBytes: Uint8Array; revisionSeq: number; pinned?: boolean; nowMs?: number }
  | { id: number; kind: 'getPeerEpm'; peerId: string }
  | { id: number; kind: 'sweepPeerEpmCache'; nowMs?: number }
  | { id: number; kind: 'publishDelegatedPnm'; pnmBytes: Uint8Array; homeNodeUrl?: string }
  | { id: number; kind: 'attachWebRtcProxy'; port: MessagePort }
  | { id: number; kind: 'sendWebRtcFrame'; peerId: string; data: Uint8Array }
  | { id: number; kind: 'listTopics' };

export type SDNNetworkWorkerResponse =
  | {
      id: number;
      ok: true;
      peerId?: string;
      peers?: string[];
      topics?: string[];
      cid?: string;
      bytes?: Uint8Array;
      swept?: number;
      remaining?: number;
      pinned?: number;
      statusCode?: number;
    }
  | { id: number; ok: false; error: string };

export type SDNNetworkWorkerEvent =
  | { event: 'pubsub'; topic: string; from: string; data: Uint8Array }
  | { event: 'schema'; schema: string; from: string; data: Uint8Array }
  | { event: 'webrtc-data'; peerId: string; data: Uint8Array }
  | { event: 'peer-connect'; peerId: string }
  | { event: 'peer-disconnect'; peerId: string }
  | { event: 'ready'; peerId: string; offlineMode: boolean; enableIdentify: boolean; enableStorage: boolean; enableBitswap: boolean };

export type SDNNetworkWorkerOutbound = SDNNetworkWorkerResponse | SDNNetworkWorkerEvent;

export interface WorkerPortLike {
  postMessage(message: unknown, transfer?: Transferable[]): void;
  addEventListener(type: 'message', listener: (ev: MessageEvent) => void): void;
  removeEventListener(type: 'message', listener: (ev: MessageEvent) => void): void;
  start?: () => void;
}

export function buildWorkerSDNConfig(cfg: SDNNetworkWorkerInitConfig): SDNConfig {
  const offlineMode = cfg.offlineMode === true;
  return {
    edgeRelays: cfg.edgeRelays,
    bootstrapPeers: cfg.bootstrapPeers,
    includeIPFSBootstrap: offlineMode ? false : (cfg.includeIPFSBootstrap ?? false),
    offlineMode,
    // Off-main-thread worker safely enables real libp2p Identify so browser
    // circuit-relay-v2 reservations and GossipSub work cleanly (#3321 / #3360).
    enableIdentify: cfg.enableIdentify ?? true,
    enableDHT: cfg.enableDHT ?? false,
    // Single OPFS owner law (#3360, T-12): default false in worker so main
    // thread owns FlatSQLEngineRecordStore exclusively with 0 OPFS lock errors.
    enableStorage: cfg.enableStorage ?? false,
    storeName: cfg.storeName,
    allowPrivateAddressDial: cfg.allowPrivateAddressDial ?? offlineMode,
    privateKey: cfg.privateKey,
    identityPrivateKey: cfg.identityPrivateKey,
  };
}
