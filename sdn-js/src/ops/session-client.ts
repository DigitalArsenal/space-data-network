/**
 * Unified SDN Peer-to-Peer Operations & Social Session SDK (#3321):
 * - Runs over SDNNetworkWorkerClient (or any compatible PubSub transport)
 * - PQ X25519+ML-KEM-768 room encryption with KEY_COMMITMENT split-key defense
 * - WebRTC DataChannel peer-to-peer binary SDS lane signaled via $WRS
 * - Waku-style Filter/LightPush/Store HTTP/store resilience + $DSS reconnect catch-up
 * - Deterministic per-field LWW CRDT scenario patches ($ORD)
 * - NTP-compensated < 150 ms synchronized simulation clock ($PRS)
 * - 4D scenario chat ($CHT) + OPSEC-gated live GNSS beacons ($COT)
 *
 * ZERO JSON.parse / JSON.stringify, ZERO WebCrypto.
 */

import {
  ChannelKeys,
  encryptChannelMessage,
  decryptChannelMessage,
  channelChatTopic,
  channelPresenceTopic,
  opsTopic,
} from '../channel-keys';
import { OpsClockSync, type ClockSyncSnapshot } from './clock-sync';
import {
  OpsScenarioCRDT,
  type OpsMemberRoleName,
  type ScenarioPatchEntry,
  type CRDTApplyResult,
} from './crdt';
import {
  encodeSignedORD,
  decodeORD,
  verifyORDSignature,
  encodeClockPRS,
  decodeClockPRS,
  encodeWRS,
  decodeWRS,
  encodeOpsChat,
  decodeOpsChat,
  encodeOpsCOT,
  decodeOpsCOT,
  encodeReplayCursorDSS,
  ordKind,
  ordPatchScope,
  wrsKind,
  type OpsSigner,
  type DecodedOpsOrder,
  type DecodedOpsChat,
  type DecodedOpsCOT,
  type DecodedOpsWRS,
  type OpsCOTInput,
} from './records';

export interface OpsPubSubTransport {
  subscribeTopic(topic: string, handler: (data: Uint8Array, from: string, topic: string) => void): Promise<() => Promise<void>>;
  publishTopic(topic: string, data: Uint8Array): Promise<void>;
}

/**
 * Optional resilience fallback adapter (Waku Filter/LightPush/Store semantics
 * over SDN relay /ws or HTTP binary store) used when GossipSub mesh peers are
 * unreachable or reconnecting after offline partition (#3321).
 */
export interface OpsStoreResilienceAdapter {
  lightPush(topic: string, frame: Uint8Array): Promise<void>;
  replaySince(topic: string, dssCursorFrame: Uint8Array): Promise<Uint8Array[]>;
}

/** Optional WebRTC DataChannel peer adapter signaled via $WRS. */
export interface OpsDataChannelPeer {
  readonly remotePubkey: string;
  sendBinary(frame: Uint8Array): void;
  close(): void;
}

export interface OpsSessionClientOptions {
  sessionId: string;
  roomId: string;
  transport: OpsPubSubTransport;
  channelKeys: ChannelKeys;
  signer: OpsSigner;
  /** 32-byte Ed25519 seed used for channel message envelope signing. */
  channelEd25519Seed: Uint8Array;
  /** Pubkey of the authorized clock master for $PRS timeline sync. */
  clockAuthorityPubkey?: string;
  /**
   * Optional 32-byte Ed25519 hex public key expected on the authenticated
   * channel envelope of $PRS clock heartbeats from the clock authority.
   */
  clockAuthorityChannelPubkeyHex?: string;
  /** Optional Store/LightPush fallback when GossipSub mesh drops. */
  resilience?: OpsStoreResilienceAdapter;
  /** Enforce cryptographic signatures on incoming $ORD frames (default true). */
  verifyOrderSignatures?: boolean;
}

const MAX_SEEN_IDS = 10_000;

function bytesToHexLower(bytes: Uint8Array): string {
  let out = '';
  for (let i = 0; i < bytes.length; i++) {
    out += bytes[i].toString(16).padStart(2, '0');
  }
  return out;
}

export interface OpsSessionClientHandlers {
  onChat?: (msg: DecodedOpsChat, fromPeer: string) => void;
  onOrder?: (ord: DecodedOpsOrder, crdtResult?: CRDTApplyResult) => void;
  onClock?: (snapshot: ClockSyncSnapshot) => void;
  onSignal?: (sig: DecodedOpsWRS, fromPeer: string) => void;
  onCot?: (cot: DecodedOpsCOT, fromPeer: string) => void;
}

export class SDNOpsSessionClient {
  readonly sessionId: string;
  readonly roomId: string;
  readonly crdt = new OpsScenarioCRDT();
  readonly clockSync = new OpsClockSync();

  private readonly transport: OpsPubSubTransport;
  private readonly channelKeys: ChannelKeys;
  private readonly signer: OpsSigner;
  private readonly channelEd25519Seed: Uint8Array;
  private readonly clockAuthorityPubkey: string;
  private readonly clockAuthorityChannelPubkeyHex: string;
  private readonly resilience?: OpsStoreResilienceAdapter;
  private readonly verifyOrderSignatures: boolean;
  private readonly handlers: OpsSessionClientHandlers;
  private readonly unsubs: Array<() => Promise<void>> = [];
  private readonly dataChannels = new Map<string, OpsDataChannelPeer>();
  private readonly topicCursors = new Map<string, string>();
  private readonly seenIds = new Set<string>();
  private committedCtxCache = '';

  constructor(options: OpsSessionClientOptions, handlers: OpsSessionClientHandlers = {}) {
    this.sessionId = options.sessionId;
    this.roomId = options.roomId;
    this.transport = options.transport;
    this.channelKeys = options.channelKeys;
    this.signer = options.signer;
    this.channelEd25519Seed = options.channelEd25519Seed;
    this.clockAuthorityPubkey = (options.clockAuthorityPubkey ?? '').toLowerCase();
    this.clockAuthorityChannelPubkeyHex = (options.clockAuthorityChannelPubkeyHex ?? '').toLowerCase();
    this.resilience = options.resilience;
    this.verifyOrderSignatures = options.verifyOrderSignatures ?? true;
    this.handlers = handlers;
  }

  private rememberSeenId(key: string): boolean {
    if (this.seenIds.has(key)) return false;
    if (this.seenIds.size >= MAX_SEEN_IDS) {
      const oldest = this.seenIds.values().next().value;
      if (oldest !== undefined) this.seenIds.delete(oldest);
    }
    this.seenIds.add(key);
    return true;
  }

  private async sealRoomFrame(plaintext: Uint8Array): Promise<Uint8Array> {
    const ctx = this.committedCtxCache || (await this.channelKeys.committedContext());
    this.committedCtxCache = ctx;
    return encryptChannelMessage(
      this.channelKeys.getContentKey(),
      this.channelEd25519Seed,
      ctx,
      this.channelKeys.epoch,
      plaintext,
      { timestampMs: Date.now() },
    );
  }

  private async openRoomFrame(envelope: Uint8Array) {
    const ctx = this.committedCtxCache || (await this.channelKeys.committedContext());
    this.committedCtxCache = ctx;
    return decryptChannelMessage(this.channelKeys.getContentKey(), envelope, ctx);
  }

  get chatTopic(): string {
    return channelChatTopic(this.roomId);
  }
  get presenceTopic(): string {
    return channelPresenceTopic(this.roomId);
  }
  get ordersTopic(): string {
    return opsTopic(this.sessionId, 'orders');
  }
  get signalTopic(): string {
    return opsTopic(this.sessionId, 'signal');
  }
  get cotTopic(): string {
    return opsTopic(this.sessionId, 'cot');
  }

  setMemberRole(pubkey: string, role: OpsMemberRoleName): void {
    this.crdt.setMemberRole(pubkey, role);
  }

  registerDataChannelPeer(peer: OpsDataChannelPeer): void {
    this.dataChannels.set(peer.remotePubkey.toLowerCase(), peer);
  }

  unregisterDataChannelPeer(remotePubkey: string): void {
    const key = remotePubkey.toLowerCase();
    this.dataChannels.get(key)?.close();
    this.dataChannels.delete(key);
  }

  /** Deliver a binary SDS frame received over a direct WebRTC DataChannel. */
  async ingestDataChannelFrame(topic: string, frame: Uint8Array, fromPeer: string): Promise<void> {
    await this.dispatchFrame(topic, frame, fromPeer);
  }

  async start(): Promise<void> {
    this.committedCtxCache = await this.channelKeys.committedContext();
    const topics = [this.chatTopic, this.presenceTopic, this.ordersTopic, this.signalTopic, this.cotTopic];
    for (const topic of topics) {
      const unsub = await this.transport.subscribeTopic(topic, (data, from) => {
        void this.dispatchFrame(topic, data, from);
      });
      this.unsubs.push(unsub);
    }
  }

  async stop(): Promise<void> {
    for (const unsub of this.unsubs.splice(0)) {
      await unsub();
    }
    for (const peer of this.dataChannels.values()) {
      peer.close();
    }
    this.dataChannels.clear();
  }

  /**
   * Catch up missed room/session frames after reconnect using a canonical $DSS
   * cursor against the resilience store adapter (Waku Store / SDN relay).
   */
  async replayMissedFrames(topics: string[] = [this.chatTopic, this.ordersTopic]): Promise<number> {
    if (!this.resilience) return 0;
    let appliedCount = 0;
    for (const topic of topics) {
      const cursor = this.topicCursors.get(topic) ?? '0';
      const dssFrame = encodeReplayCursorDSS(topic, cursor);
      const frames = await this.resilience.replaySince(topic, dssFrame);
      for (const frame of frames) {
        const handled = await this.dispatchFrame(topic, frame, 'store-replay');
        if (handled) appliedCount += 1;
      }
    }
    return appliedCount;
  }

  async sendChatMessage(messageId: string, text: string, threadRootId?: string): Promise<Uint8Array> {
    const lamport = this.crdt.nextLamportSeq();
    const cht = encodeOpsChat({
      messageId,
      roomId: this.roomId,
      authorPubkey: this.signer.publicKeyHex,
      lamportClock: lamport,
      createdAtMs: BigInt(Date.now()),
      keyEpoch: BigInt(this.channelKeys.epoch),
      text,
      threadRootId,
    });
    const ctx = await this.channelKeys.committedContext();
    const sealed = await encryptChannelMessage(
      this.channelKeys.getContentKey(),
      this.channelEd25519Seed,
      ctx,
      this.channelKeys.epoch,
      cht,
      { timestampMs: Date.now() },
    );
    await this.publishWithResilience(this.chatTopic, sealed);
    return sealed;
  }

  async publishScenarioPatch(params: {
    orderId: string;
    targetEntityId: string;
    patchScope: ordPatchScope;
    fieldPath: string;
    payloadStandard: string;
    payloadCid?: string;
    payloadBytes: Uint8Array;
    factionId?: string;
  }): Promise<Uint8Array> {
    const lamport = this.crdt.nextLamportSeq();
    const nowMs = BigInt(Date.now());
    const ordFrame = await encodeSignedORD(
      {
        orderId: params.orderId,
        sessionId: this.sessionId,
        roomId: this.roomId,
        factionId: params.factionId,
        issuerPubkey: this.signer.publicKeyHex,
        kind: ordKind.SCENARIO_PATCH,
        patchScope: params.patchScope,
        entityId: params.fieldPath,
        lamportClock: lamport,
        createdAtMs: nowMs,
        keyEpoch: BigInt(this.channelKeys.epoch),
        targetEntityId: params.targetEntityId,
        payloadStandard: params.payloadStandard,
        payloadCid: params.payloadCid ?? '',
        payloadBytes: params.payloadBytes,
      },
      this.signer,
    );
    // Apply locally first so our own LWW clock & state stay in lockstep.
    await this.dispatchFrame(this.ordersTopic, ordFrame, 'self');
    await this.publishWithResilience(this.ordersTopic, ordFrame);
    return ordFrame;
  }

  async publishClockHeartbeat(params: {
    clockSeq: bigint;
    simEpochTaiMs: bigint;
    simSpeed?: number;
    animating?: boolean;
    driftBoundMs?: number;
    rttProbeNonce?: bigint;
    loadedScenarioCid?: string;
  }): Promise<Uint8Array> {
    const nowMs = BigInt(Date.now());
    const frame = encodeClockPRS({
      roomId: this.roomId,
      authorPubkey: this.signer.publicKeyHex,
      keyEpoch: BigInt(this.channelKeys.epoch),
      timestampMs: nowMs,
      clockSeq: params.clockSeq,
      wallAnchorUtcMs: nowMs,
      simEpochTaiMs: params.simEpochTaiMs,
      driftBoundMs: params.driftBoundMs ?? 50,
      isClockAuthority: true,
      rttProbeNonce: params.rttProbeNonce,
      simSpeed: params.simSpeed ?? 1,
      animating: params.animating ?? true,
      loadedScenarioCid: params.loadedScenarioCid,
    });
    const sealed = await this.sealRoomFrame(frame);
    await this.publishWithResilience(this.presenceTopic, sealed);
    return sealed;
  }

  async sendWebRTCSignal(params: {
    signalId: string;
    toPubkey: string;
    kind: wrsKind;
    sdp?: string;
    iceCandidate?: string;
    sdpMid?: string;
    sdpMlineIndex?: number;
    voiceNetId?: string;
    pttSeq?: bigint;
    pttLeaseMs?: number;
  }): Promise<Uint8Array> {
    const frame = encodeWRS({
      signalId: params.signalId,
      roomId: this.roomId,
      fromPubkey: this.signer.publicKeyHex,
      toPubkey: params.toPubkey,
      kind: params.kind,
      keyEpoch: BigInt(this.channelKeys.epoch),
      timestampMs: BigInt(Date.now()),
      sdp: params.sdp,
      iceCandidate: params.iceCandidate,
      sdpMid: params.sdpMid,
      sdpMlineIndex: params.sdpMlineIndex,
      voiceNetId: params.voiceNetId,
      pttSeq: params.pttSeq,
      pttLeaseMs: params.pttLeaseMs,
      sframeE2Ee: true,
    });
    const sealed = await this.sealRoomFrame(frame);
    await this.publishWithResilience(this.signalTopic, sealed);
    return sealed;
  }

  async publishLiveCOT(input: Omit<OpsCOTInput, 'roomId' | 'authorPubkey'>): Promise<Uint8Array> {
    const cotFrame = encodeOpsCOT({
      ...input,
      roomId: this.roomId,
      authorPubkey: this.signer.publicKeyHex,
    });
    const sealed = await this.sealRoomFrame(cotFrame);
    await this.publishWithResilience(this.cotTopic, sealed);
    return sealed;
  }

  private async publishWithResilience(topic: string, frame: Uint8Array): Promise<void> {
    // Fan out directly over any active WebRTC DataChannel peers for low-latency delivery.
    for (const peer of this.dataChannels.values()) {
      try {
        peer.sendBinary(frame);
      } catch {
        // Non-fatal: GossipSub / resilience adapter remains authoritative.
      }
    }
    try {
      await this.transport.publishTopic(topic, frame);
    } catch (err) {
      if (!this.resilience) throw err;
      await this.resilience.lightPush(topic, frame);
    }
  }

  private async dispatchFrame(topic: string, frame: Uint8Array, fromPeer: string): Promise<boolean> {
    if (topic === this.chatTopic) {
      let opened;
      try {
        opened = await this.openRoomFrame(frame);
      } catch {
        return false;
      }
      const chat = decodeOpsChat(opened.plaintext);
      if (!this.rememberSeenId(`cht:${chat.messageId}`)) return false;
      this.topicCursors.set(topic, chat.lamportClock.toString());
      this.handlers.onChat?.(chat, fromPeer);
      return true;
    }

    if (topic === this.ordersTopic) {
      const ord = decodeORD(frame);
      const dedupeKey = `ord:${ord.orderId}`;
      if (this.seenIds.has(dedupeKey)) return false;
      if (this.verifyOrderSignatures) {
        const ok = await verifyORDSignature(ord);
        if (!ok) return false;
      }
      if (!this.rememberSeenId(dedupeKey)) return false;
      this.topicCursors.set(topic, ord.lamportClock.toString());
      let crdtResult: CRDTApplyResult | undefined;
      if (ord.kind === ordKind.SCENARIO_PATCH) {
        const entry: ScenarioPatchEntry = {
          orderId: ord.orderId,
          sessionId: ord.sessionId,
          issuerPubkey: ord.issuerPubkey,
          targetEntityId: ord.targetEntityId,
          patchScope: ord.patchScope,
          fieldPath: ord.entityId,
          lamportSeq: ord.lamportClock,
          wallClockMs: ord.createdAtMs,
          payloadStandard: ord.payloadStandard,
          payloadCid: ord.payloadCid,
          payloadBytes: ord.payloadBytes,
        };
        crdtResult = this.crdt.apply(entry);
      }
      this.handlers.onOrder?.(ord, crdtResult);
      return true;
    }

    if (topic === this.presenceTopic) {
      // Authenticate & decrypt room-sealed $PRS envelope (rejects unsigned/spoofed plaintext).
      let opened;
      try {
        opened = await this.openRoomFrame(frame);
      } catch {
        return false;
      }
      const prs = decodeClockPRS(opened.plaintext);
      const senderHex = bytesToHexLower(opened.senderPublicKey);
      if (
        this.clockAuthorityChannelPubkeyHex !== '' &&
        senderHex !== this.clockAuthorityChannelPubkeyHex
      ) {
        return false;
      }
      if (
        prs.isClockAuthority &&
        (this.clockAuthorityPubkey === '' || prs.authorPubkey.toLowerCase() === this.clockAuthorityPubkey)
      ) {
        const nowMs = Date.now();
        const rttMs =
          prs.rttProbeNonce !== 0n ? this.clockSync.resolveProbeRtt(prs.rttProbeNonce.toString(16), nowMs) : undefined;
        const snap = this.clockSync.ingestAuthoritySample({
          wallAnchorUtcMs: Number(prs.wallAnchorUtcMs),
          simEpochTaiMs: Number(prs.simEpochTaiMs),
          playbackRate: prs.simSpeed,
          paused: !prs.animating,
          clockSeq: prs.clockSeq,
          rttMs,
          localReceivedUtcMs: nowMs,
          declaredDriftBoundMs: prs.driftBoundMs,
        });
        this.handlers.onClock?.(snap);
        return true;
      }
      return false;
    }

    if (topic === this.signalTopic) {
      let opened;
      try {
        opened = await this.openRoomFrame(frame);
      } catch {
        return false;
      }
      const sig = decodeWRS(opened.plaintext);
      if (!this.rememberSeenId(`wrs:${sig.signalId}`)) return false;
      this.handlers.onSignal?.(sig, fromPeer);
      return true;
    }

    if (topic === this.cotTopic) {
      let opened;
      try {
        opened = await this.openRoomFrame(frame);
      } catch {
        return false;
      }
      const cot = decodeOpsCOT(opened.plaintext);
      this.handlers.onCot?.(cot, fromPeer);
      return true;
    }

    return false;
  }
}
