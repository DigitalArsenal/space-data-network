/**
 * Main-thread client proxy for the dedicated `sdn-network.worker.ts` (#3321 / #3360).
 *
 * Uses structured-clone + zero-copy Transferable ArrayBuffers (zero JSON).
 */

import type {
  SDNNetworkWorkerEvent,
  SDNNetworkWorkerInitConfig,
  SDNNetworkWorkerOutbound,
  SDNNetworkWorkerRequest,
  SDNNetworkWorkerResponse,
  WorkerPortLike,
} from './sdn-network-protocol';

export type PubSubTopicHandler = (data: Uint8Array, from: string, topic: string) => void;
export type SchemaFrameHandler = (data: Uint8Array, from: string, schema: string) => void;
export type WebRTCFrameHandler = (data: Uint8Array, peerId: string) => void;

interface PendingCall {
  resolve: (resp: Extract<SDNNetworkWorkerResponse, { ok: true }>) => void;
  reject: (err: Error) => void;
}

export class SDNNetworkWorkerClient {
  private readonly port: WorkerPortLike;
  private readonly pending = new Map<number, PendingCall>();
  private readonly topicHandlers = new Map<string, Set<PubSubTopicHandler>>();
  private readonly schemaHandlers = new Map<string, Set<SchemaFrameHandler>>();
  private readonly webrtcHandlers = new Set<WebRTCFrameHandler>();
  private readonly peerListeners = new Set<(kind: 'connect' | 'disconnect', peerId: string) => void>();
  private readonly onMessageBound: (ev: MessageEvent) => void;
  private nextId = 1;
  private _peerId = '';

  constructor(port: WorkerPortLike) {
    this.port = port;
    this.onMessageBound = (ev: MessageEvent) => this.handleOutbound(ev.data as SDNNetworkWorkerOutbound);
    this.port.addEventListener('message', this.onMessageBound);
    this.port.start?.();
  }

  get peerId(): string {
    return this._peerId;
  }

  async init(config: SDNNetworkWorkerInitConfig = {}): Promise<string> {
    const resp = await this.call({ id: 0, kind: 'init', config });
    this._peerId = resp.peerId ?? '';
    return this._peerId;
  }

  async stop(): Promise<void> {
    await this.call({ id: 0, kind: 'stop' });
    this.port.removeEventListener('message', this.onMessageBound);
  }

  async peerInfo(): Promise<{ peerId: string; peers: string[]; topics: string[] }> {
    const resp = await this.call({ id: 0, kind: 'peerInfo' });
    return {
      peerId: resp.peerId ?? '',
      peers: resp.peers ?? [],
      topics: resp.topics ?? [],
    };
  }

  async dial(multiaddr: string): Promise<void> {
    await this.call({ id: 0, kind: 'dial', multiaddr });
  }

  async subscribeTopic(topic: string, handler: PubSubTopicHandler): Promise<() => Promise<void>> {
    let set = this.topicHandlers.get(topic);
    const first = !set;
    if (!set) {
      set = new Set();
      this.topicHandlers.set(topic, set);
    }
    set.add(handler);
    if (first) {
      await this.call({ id: 0, kind: 'subscribeTopic', topic });
    }
    return async () => {
      const current = this.topicHandlers.get(topic);
      if (!current) return;
      current.delete(handler);
      if (current.size === 0) {
        this.topicHandlers.delete(topic);
        await this.call({ id: 0, kind: 'unsubscribeTopic', topic });
      }
    };
  }

  async publishTopic(topic: string, data: Uint8Array): Promise<void> {
    const copy = data.slice();
    await this.call({ id: 0, kind: 'publishTopic', topic, data: copy }, [copy.buffer]);
  }

  async publishSchema(schema: string, data: Uint8Array): Promise<string> {
    const copy = data.slice();
    const resp = await this.call({ id: 0, kind: 'publishSchema', schema, data: copy }, [copy.buffer]);
    return resp.cid ?? '';
  }

  async subscribeSchema(schema: string, handler: SchemaFrameHandler): Promise<() => Promise<void>> {
    let set = this.schemaHandlers.get(schema);
    const first = !set;
    if (!set) {
      set = new Set();
      this.schemaHandlers.set(schema, set);
    }
    set.add(handler);
    if (first) {
      await this.call({ id: 0, kind: 'subscribeSchema', schema });
    }
    return async () => {
      const current = this.schemaHandlers.get(schema);
      if (!current) return;
      current.delete(handler);
      if (current.size === 0) {
        this.schemaHandlers.delete(schema);
        await this.call({ id: 0, kind: 'unsubscribeSchema', schema });
      }
    };
  }

  async putCidBytes(bytes: Uint8Array): Promise<string> {
    const copy = bytes.slice();
    const resp = await this.call({ id: 0, kind: 'putCidBytes', bytes: copy }, [copy.buffer]);
    return resp.cid ?? '';
  }

  async fetchCidBytes(cid: string, timeoutMs?: number): Promise<Uint8Array> {
    const resp = await this.call({ id: 0, kind: 'fetchCidBytes', cid, timeoutMs });
    if (!resp.bytes) throw new Error(`missing CID bytes for ${cid}`);
    return resp.bytes;
  }

  async fetchRecordByCid(schema: string, cid: string, baseUrl?: string): Promise<Uint8Array> {
    const resp = await this.call({ id: 0, kind: 'fetchRecordByCid', schema, cid, baseUrl });
    if (!resp.bytes) throw new Error(`missing record bytes for ${schema}/${cid}`);
    return resp.bytes;
  }

  async cachePeerEpm(input: {
    cid: string;
    peerId: string;
    epmBytes: Uint8Array;
    revisionSeq: number;
    pinned?: boolean;
    nowMs?: number;
  }): Promise<string> {
    const copy = input.epmBytes.slice();
    const resp = await this.call(
      {
        id: 0,
        kind: 'cachePeerEpm',
        cid: input.cid,
        peerId: input.peerId,
        epmBytes: copy,
        revisionSeq: input.revisionSeq,
        pinned: input.pinned,
        nowMs: input.nowMs,
      },
      [copy.buffer],
    );
    return resp.cid ?? '';
  }

  async getPeerEpm(peerId: string): Promise<{ cid: string; bytes: Uint8Array }> {
    const resp = await this.call({ id: 0, kind: 'getPeerEpm', peerId });
    if (!resp.bytes) throw new Error(`peer EPM missing for ${peerId}`);
    return { cid: resp.cid ?? '', bytes: resp.bytes };
  }

  async sweepPeerEpmCache(nowMs?: number): Promise<{ swept: number; remaining: number; pinned: number }> {
    const resp = await this.call({ id: 0, kind: 'sweepPeerEpmCache', nowMs });
    return {
      swept: resp.swept ?? 0,
      remaining: resp.remaining ?? 0,
      pinned: resp.pinned ?? 0,
    };
  }

  async publishDelegatedPnm(pnmBytes: Uint8Array, homeNodeUrl?: string): Promise<number> {
    const copy = pnmBytes.slice();
    const resp = await this.call(
      { id: 0, kind: 'publishDelegatedPnm', pnmBytes: copy, homeNodeUrl },
      [copy.buffer],
    );
    return resp.statusCode ?? 200;
  }

  async attachWebRtcProxyPort(workerPort: MessagePort): Promise<void> {
    await this.call({ id: 0, kind: 'attachWebRtcProxy', port: workerPort }, [workerPort]);
  }

  async sendWebRtcFrame(peerId: string, data: Uint8Array): Promise<void> {
    const copy = data.slice();
    await this.call({ id: 0, kind: 'sendWebRtcFrame', peerId, data: copy }, [copy.buffer]);
  }

  onWebRtcFrame(handler: WebRTCFrameHandler): () => void {
    this.webrtcHandlers.add(handler);
    return () => {
      this.webrtcHandlers.delete(handler);
    };
  }

  async listTopics(): Promise<string[]> {
    const resp = await this.call({ id: 0, kind: 'listTopics' });
    return resp.topics ?? [];
  }

  onPeerChange(listener: (kind: 'connect' | 'disconnect', peerId: string) => void): () => void {
    this.peerListeners.add(listener);
    return () => {
      this.peerListeners.delete(listener);
    };
  }

  private call(
    req: SDNNetworkWorkerRequest,
    transfer?: Transferable[],
  ): Promise<Extract<SDNNetworkWorkerResponse, { ok: true }>> {
    const id = this.nextId++;
    const envelope = { ...req, id };
    return new Promise((resolve, reject) => {
      this.pending.set(id, { resolve, reject });
      this.port.postMessage(envelope, transfer);
    });
  }

  private handleOutbound(msg: SDNNetworkWorkerOutbound): void {
    if (!msg || typeof msg !== 'object') return;
    if ('id' in msg && typeof msg.id === 'number') {
      const call = this.pending.get(msg.id);
      if (!call) return;
      this.pending.delete(msg.id);
      if (msg.ok) {
        call.resolve(msg);
      } else {
        call.reject(new Error(msg.error));
      }
      return;
    }
    const ev = msg as SDNNetworkWorkerEvent;
    switch (ev.event) {
      case 'pubsub': {
        const handlers = this.topicHandlers.get(ev.topic);
        if (handlers) {
          for (const fn of handlers) fn(ev.data, ev.from, ev.topic);
        }
        return;
      }
      case 'schema': {
        const handlers = this.schemaHandlers.get(ev.schema);
        if (handlers) {
          for (const fn of handlers) fn(ev.data, ev.from, ev.schema);
        }
        return;
      }
      case 'webrtc-data': {
        for (const fn of this.webrtcHandlers) fn(ev.data, ev.peerId);
        return;
      }
      case 'peer-connect': {
        for (const fn of this.peerListeners) fn('connect', ev.peerId);
        return;
      }
      case 'peer-disconnect': {
        for (const fn of this.peerListeners) fn('disconnect', ev.peerId);
        return;
      }
      case 'ready': {
        this._peerId = ev.peerId;
        return;
      }
    }
  }
}
