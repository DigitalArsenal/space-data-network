/**
 * Window-side WebRTC proxy paired with the dedicated `sdn-network.worker.ts`
 * (#3360, T-01).
 *
 * Browsers do NOT expose `RTCPeerConnection` inside Dedicated Web Workers.
 * This proxy owns real `RTCPeerConnection` + binary `RTCDataChannel` handles on
 * the Window thread and relays signaling + binary SDS frames to/from the
 * Network Web Worker over a transferred `MessagePort` (zero JSON, zero
 * `RTCPeerConnection` calls inside the worker).
 */

import type { WorkerPortLike } from './sdn-network-protocol';

export type WebRTCProxyOutboundMessage =
  | { kind: 'webrtc-open'; peerId: string }
  | { kind: 'webrtc-close'; peerId: string }
  | { kind: 'webrtc-data'; peerId: string; data: Uint8Array }
  | { kind: 'webrtc-error'; peerId: string; message: string }
  | { kind: 'webrtc-signal-out'; peerId: string; signalKind: 'offer' | 'answer' | 'ice'; payload: Uint8Array };

export type WebRTCProxyInboundMessage =
  | { kind: 'webrtc-connect'; peerId: string; initiator: boolean }
  | { kind: 'webrtc-signal-in'; peerId: string; signalKind: 'offer' | 'answer' | 'ice'; payload: Uint8Array }
  | { kind: 'webrtc-send'; peerId: string; data: Uint8Array }
  | { kind: 'webrtc-disconnect'; peerId: string };

const TEXT_ENC = new TextEncoder();
const TEXT_DEC = new TextDecoder();

interface PeerConnEntry {
  pc: RTCPeerConnection;
  dc: RTCDataChannel | null;
  pendingOut: Uint8Array[];
}

export class WindowWebRTCProxy {
  private readonly port: WorkerPortLike;
  private readonly iceServers: RTCIceServer[];
  private readonly peers = new Map<string, PeerConnEntry>();
  private readonly onPortMessageBound: (ev: MessageEvent) => void;

  constructor(port: WorkerPortLike, iceServers: RTCIceServer[] = []) {
    if (typeof globalThis.RTCPeerConnection !== 'function') {
      throw new Error('WindowWebRTCProxy must run on a Window thread with RTCPeerConnection');
    }
    this.port = port;
    this.iceServers = iceServers;
    this.onPortMessageBound = (ev: MessageEvent) => {
      void this.handleMessage(ev.data as WebRTCProxyInboundMessage);
    };
    this.port.addEventListener('message', this.onPortMessageBound);
    this.port.start?.();
  }

  /**
   * Establish a direct binary RTCDataChannel loopback pair on the Window thread
   * (useful for real Chromium E2E verification and local multi-session bridging).
   */
  async createLoopbackPair(localPeerId: string, remotePeerId: string): Promise<{
    local: RTCPeerConnection;
    remote: RTCPeerConnection;
    sendFromRemote(data: Uint8Array): void;
    close(): void;
  }> {
    const pcA = new RTCPeerConnection({ iceServers: this.iceServers });
    const pcB = new RTCPeerConnection({ iceServers: this.iceServers });
    pcA.onicecandidate = (ev) => {
      if (ev.candidate) void pcB.addIceCandidate(ev.candidate);
    };
    pcB.onicecandidate = (ev) => {
      if (ev.candidate) void pcA.addIceCandidate(ev.candidate);
    };

    const entryA: PeerConnEntry = { pc: pcA, dc: null, pendingOut: [] };
    this.peers.set(remotePeerId, entryA);

    const dcA = pcA.createDataChannel(`sdn-ops:${localPeerId}`, { ordered: true });
    dcA.binaryType = 'arraybuffer';
    this.bindDataChannel(remotePeerId, entryA, dcA);

    let dcB: RTCDataChannel | null = null;
    const readyPromise = new Promise<void>((resolve, reject) => {
      let openCount = 0;
      const onOneOpen = () => {
        openCount += 1;
        if (openCount >= 2) resolve();
      };
      dcA.addEventListener('open', onOneOpen, { once: true });
      dcA.addEventListener('error', () => reject(new Error('RTCDataChannel A error')), { once: true });
      pcB.ondatachannel = (ev) => {
        dcB = ev.channel;
        dcB.binaryType = 'arraybuffer';
        dcB.addEventListener('open', onOneOpen, { once: true });
      };
    });

    const offer = await pcA.createOffer();
    await pcA.setLocalDescription(offer);
    await pcB.setRemoteDescription(offer);
    const answer = await pcB.createAnswer();
    await pcB.setLocalDescription(answer);
    await pcA.setRemoteDescription(answer);
    await readyPromise;

    return {
      local: pcA,
      remote: pcB,
      sendFromRemote: (data: Uint8Array) => {
        if (!dcB || dcB.readyState !== 'open') {
          throw new Error('remote RTCDataChannel not open');
        }
        dcB.send(data.slice().buffer);
      },
      close: () => {
        this.closePeer(remotePeerId);
        try {
          dcB?.close();
        } catch {
          // ignore
        }
        try {
          pcB.close();
        } catch {
          // ignore
        }
      },
    };
  }

  private async handleMessage(msg: WebRTCProxyInboundMessage): Promise<void> {
    if (!msg || typeof msg !== 'object') return;
    try {
      switch (msg.kind) {
        case 'webrtc-connect': {
          const entry = this.ensurePeer(msg.peerId);
          if (msg.initiator) {
            const dc = entry.pc.createDataChannel('sdn-sds-v1', { ordered: true });
            dc.binaryType = 'arraybuffer';
            this.bindDataChannel(msg.peerId, entry, dc);
            const offer = await entry.pc.createOffer();
            await entry.pc.setLocalDescription(offer);
            this.postSignal(msg.peerId, 'offer', TEXT_ENC.encode(offer.sdp ?? ''));
          }
          return;
        }
        case 'webrtc-signal-in': {
          const entry = this.ensurePeer(msg.peerId);
          if (msg.signalKind === 'offer') {
            const sdp = TEXT_DEC.decode(msg.payload);
            await entry.pc.setRemoteDescription({ type: 'offer', sdp });
            const answer = await entry.pc.createAnswer();
            await entry.pc.setLocalDescription(answer);
            this.postSignal(msg.peerId, 'answer', TEXT_ENC.encode(answer.sdp ?? ''));
          } else if (msg.signalKind === 'answer') {
            const sdp = TEXT_DEC.decode(msg.payload);
            await entry.pc.setRemoteDescription({ type: 'answer', sdp });
          } else if (msg.signalKind === 'ice') {
            const cand = TEXT_DEC.decode(msg.payload);
            if (cand) await entry.pc.addIceCandidate({ candidate: cand, sdpMid: '0', sdpMLineIndex: 0 });
          }
          return;
        }
        case 'webrtc-send': {
          const entry = this.peers.get(msg.peerId);
          if (!entry) return;
          if (entry.dc && entry.dc.readyState === 'open') {
            entry.dc.send(msg.data.slice().buffer);
          } else {
            entry.pendingOut.push(msg.data.slice());
          }
          return;
        }
        case 'webrtc-disconnect': {
          this.closePeer(msg.peerId);
          return;
        }
      }
    } catch (err) {
      const message = err instanceof Error ? err.message : String(err);
      this.postOut({ kind: 'webrtc-error', peerId: msg.peerId, message });
    }
  }

  private ensurePeer(peerId: string): PeerConnEntry {
    const existing = this.peers.get(peerId);
    if (existing) return existing;
    const pc = new RTCPeerConnection({ iceServers: this.iceServers });
    const entry: PeerConnEntry = { pc, dc: null, pendingOut: [] };
    pc.onicecandidate = (ev) => {
      if (ev.candidate?.candidate) {
        this.postSignal(peerId, 'ice', TEXT_ENC.encode(ev.candidate.candidate));
      }
    };
    pc.ondatachannel = (ev) => {
      const dc = ev.channel;
      dc.binaryType = 'arraybuffer';
      this.bindDataChannel(peerId, entry, dc);
    };
    this.peers.set(peerId, entry);
    return entry;
  }

  private bindDataChannel(peerId: string, entry: PeerConnEntry, dc: RTCDataChannel): void {
    entry.dc = dc;
    dc.onopen = () => {
      while (entry.pendingOut.length > 0) {
        const next = entry.pendingOut.shift();
        if (next) dc.send(next.slice().buffer);
      }
      this.postOut({ kind: 'webrtc-open', peerId });
    };
    dc.onclose = () => {
      this.postOut({ kind: 'webrtc-close', peerId });
    };
    dc.onmessage = (ev) => {
      let bytes: Uint8Array;
      if (ev.data instanceof ArrayBuffer) {
        bytes = new Uint8Array(ev.data.slice(0));
      } else if (ev.data instanceof Uint8Array) {
        bytes = ev.data.slice();
      } else if (typeof ev.data === 'string') {
        bytes = TEXT_ENC.encode(ev.data);
      } else {
        return;
      }
      this.postOut({ kind: 'webrtc-data', peerId, data: bytes }, [bytes.buffer]);
    };
  }

  private postSignal(peerId: string, signalKind: 'offer' | 'answer' | 'ice', payload: Uint8Array): void {
    const copy = payload.slice();
    this.postOut({ kind: 'webrtc-signal-out', peerId, signalKind, payload: copy }, [copy.buffer]);
  }

  private postOut(msg: WebRTCProxyOutboundMessage, transfer?: Transferable[]): void {
    this.port.postMessage(msg, transfer);
  }

  private closePeer(peerId: string): void {
    const entry = this.peers.get(peerId);
    if (!entry) return;
    this.peers.delete(peerId);
    try {
      entry.dc?.close();
    } catch {
      // ignore
    }
    try {
      entry.pc.close();
    } catch {
      // ignore
    }
  }

  dispose(): void {
    this.port.removeEventListener('message', this.onPortMessageBound);
    for (const peerId of Array.from(this.peers.keys())) {
      this.closePeer(peerId);
    }
  }
}
