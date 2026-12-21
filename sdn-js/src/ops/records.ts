/**
 * Canonical SDS v1.360.0 FlatBuffer builders, signers, verifiers, and decoders
 * for the SDN Peer-to-Peer Operations System (#3321):
 *   $OPS, $ORD, $WRS, $PRS (clock sync), $COT (OPSEC-gated live GNSS),
 *   $CHT (4D scenario chat), $DVA (hardware attestation tier verification),
 *   and $DSS (reconnect replay cursor).
 *
 * ZERO JSON.parse / JSON.stringify, ZERO WebCrypto (all crypto via hd-wallet-wasm).
 */

import * as flatbuffers from 'flatbuffers';
import { OPS } from 'spacedatastandards.org/lib/js/OPS/OPS.js';
import { opsMode } from 'spacedatastandards.org/lib/js/OPS/opsMode.js';
import { opsFogMode } from 'spacedatastandards.org/lib/js/OPS/opsFogMode.js';
import { ORD } from 'spacedatastandards.org/lib/js/ORD/ORD.js';
import { ORDPayload } from 'spacedatastandards.org/lib/js/ORD/ORDPayload.js';
import { ordKind } from 'spacedatastandards.org/lib/js/ORD/ordKind.js';
import { ordPatchScope } from 'spacedatastandards.org/lib/js/ORD/ordPatchScope.js';
import { WRS } from 'spacedatastandards.org/lib/js/WRS/WRS.js';
import { WRSPayload } from 'spacedatastandards.org/lib/js/WRS/WRSPayload.js';
import { wrsKind } from 'spacedatastandards.org/lib/js/WRS/wrsKind.js';
import { PRS } from 'spacedatastandards.org/lib/js/PRS/PRS.js';
import { PRSPayload } from 'spacedatastandards.org/lib/js/PRS/PRSPayload.js';
import { prsActivity } from 'spacedatastandards.org/lib/js/PRS/prsActivity.js';
import { COT } from 'spacedatastandards.org/lib/js/COT/COT.js';
import { COTPoint } from 'spacedatastandards.org/lib/js/COT/COTPoint.js';
import { cotDisclosureMode } from 'spacedatastandards.org/lib/js/COT/cotDisclosureMode.js';
import { CHT } from 'spacedatastandards.org/lib/js/CHT/CHT.js';
import { CHTBody } from 'spacedatastandards.org/lib/js/CHT/CHTBody.js';
import { chtMessageKind } from 'spacedatastandards.org/lib/js/CHT/chtMessageKind.js';
import { DVA } from 'spacedatastandards.org/lib/js/DVA/DVA.js';
import { dvaPlatform } from 'spacedatastandards.org/lib/js/DVA/dvaPlatform.js';
import { dvaAttestationFormat } from 'spacedatastandards.org/lib/js/DVA/dvaAttestationFormat.js';
import { DSS } from 'spacedatastandards.org/lib/js/DSS/DSS.js';
import { dssAction } from 'spacedatastandards.org/lib/js/DSS/dssAction.js';

import {
  initHDWallet,
  sha256,
  ed25519Sign,
  ed25519Verify,
  mlDsa65Sign,
  mlDsaVerify,
} from '../crypto/hd-wallet';

export {
  opsMode,
  opsFogMode,
  ordKind,
  ordPatchScope,
  wrsKind,
  prsActivity,
  cotDisclosureMode,
  chtMessageKind,
  dvaPlatform,
  dvaAttestationFormat,
  dssAction,
};

const TEXT_ENCODER = new TextEncoder();

export interface OpsSigner {
  algorithm: 'ml-dsa-65' | 'ed25519';
  publicKeyHex: string;
  privateSeed: Uint8Array;
}

export interface OpsSessionInput {
  sessionId: string;
  rootRoomId: string;
  scenarioCid?: string;
  title?: string;
  description?: string;
  mode?: opsMode;
  fogMode?: opsFogMode;
  clockAuthorityPubkey?: string;
  turnDurationS?: number;
  lookaheadS?: number;
  revisionSeq?: bigint;
  createdAtMs?: bigint;
  updatedAtMs?: bigint;
  notional?: boolean;
  signerPubkey: string;
  signatureAlgorithm?: string;
  signature?: Uint8Array;
}

export interface DecodedOpsSession {
  sessionId: string;
  rootRoomId: string;
  scenarioCid: string;
  title: string;
  mode: opsMode;
  fogMode: opsFogMode;
  clockAuthorityPubkey: string;
  revisionSeq: bigint;
  notional: boolean;
  signerPubkey: string;
  signatureAlgorithm: string;
}

export interface OpsOrderInput {
  orderId: string;
  sessionId: string;
  roomId: string;
  factionId?: string;
  issuerPubkey: string;
  kind: ordKind;
  patchScope?: ordPatchScope;
  entityId?: string;
  turnSeq?: bigint;
  lamportClock: bigint;
  effectiveEpochTaiMs?: bigint;
  createdAtMs: bigint;
  keyEpoch?: bigint;
  targetEntityId?: string;
  payloadStandard?: string;
  payloadCid?: string;
  payloadBytes?: Uint8Array;
  commitHashSha256?: Uint8Array;
  revealNonce?: Uint8Array;
  rngSeedShare?: Uint8Array;
  note?: string;
}

export interface DecodedOpsOrder {
  orderId: string;
  sessionId: string;
  roomId: string;
  factionId: string;
  issuerPubkey: string;
  kind: ordKind;
  patchScope: ordPatchScope;
  entityId: string;
  turnSeq: bigint;
  lamportClock: bigint;
  effectiveEpochTaiMs: bigint;
  createdAtMs: bigint;
  keyEpoch: bigint;
  signatureAlgorithm: string;
  signature: Uint8Array;
  targetEntityId: string;
  payloadStandard: string;
  payloadCid: string;
  payloadBytes: Uint8Array;
  commitHashSha256: Uint8Array;
  revealNonce: Uint8Array;
  rngSeedShare: Uint8Array;
  note: string;
}

export interface ClockPRSInput {
  roomId: string;
  authorPubkey: string;
  keyEpoch?: bigint;
  timestampMs: bigint;
  ttlMs?: number;
  clockSeq: bigint;
  wallAnchorUtcMs: bigint;
  simEpochTaiMs: bigint;
  driftBoundMs: number;
  isClockAuthority: boolean;
  rttProbeNonce?: bigint;
  simSpeed?: number;
  animating?: boolean;
  loadedScenarioCid?: string;
}

export interface DecodedClockPRS {
  roomId: string;
  authorPubkey: string;
  timestampMs: bigint;
  clockSeq: bigint;
  wallAnchorUtcMs: bigint;
  simEpochTaiMs: bigint;
  driftBoundMs: number;
  isClockAuthority: boolean;
  rttProbeNonce: bigint;
  simSpeed: number;
  animating: boolean;
  loadedScenarioCid: string;
}

export interface OpsWRSInput {
  signalId: string;
  roomId: string;
  fromPubkey: string;
  toPubkey?: string;
  kind: wrsKind;
  keyEpoch?: bigint;
  timestampMs: bigint;
  ttlMs?: number;
  sdp?: string;
  iceCandidate?: string;
  sdpMid?: string;
  sdpMlineIndex?: number;
  voiceNetId?: string;
  pttSeq?: bigint;
  pttLeaseMs?: number;
  sframeE2Ee?: boolean;
}

export interface DecodedOpsWRS {
  signalId: string;
  roomId: string;
  fromPubkey: string;
  toPubkey: string;
  kind: wrsKind;
  timestampMs: bigint;
  sdp: string;
  iceCandidate: string;
  sdpMid: string;
  sdpMlineIndex: number;
  voiceNetId: string;
  pttSeq: bigint;
  pttLeaseMs: number;
  sframeE2Ee: boolean;
}

export interface OpsChatInput {
  messageId: string;
  roomId: string;
  authorPubkey: string;
  kind?: chtMessageKind;
  threadRootId?: string;
  lamportClock: bigint;
  createdAtMs: bigint;
  keyEpoch?: bigint;
  text: string;
}

export interface DecodedOpsChat {
  messageId: string;
  roomId: string;
  authorPubkey: string;
  kind: chtMessageKind;
  threadRootId: string;
  lamportClock: bigint;
  createdAtMs: bigint;
  text: string;
}

export interface OpsCOTInput {
  uid: string;
  type: string;
  roomId: string;
  authorPubkey: string;
  deviceAttestationCid?: string;
  latDeg: number;
  lonDeg: number;
  haeM: number;
  disclosureMode: cotDisclosureMode;
  h3Resolution?: number;
  locationIsSimulated?: boolean;
  ephemeralTtlMs?: number;
  syntheticOffsetLatDeg?: number;
  syntheticOffsetLonDeg?: number;
  privateRoomE2EE?: boolean;
}

export interface DecodedOpsCOT {
  uid: string;
  type: string;
  roomId: string;
  authorPubkey: string;
  deviceAttestationCid: string;
  latDeg: number;
  lonDeg: number;
  haeM: number;
  disclosureMode: cotDisclosureMode;
  h3Resolution: number;
  locationIsSimulated: boolean;
  ephemeralTtlMs: number;
}

export interface VerifiedDVATier {
  delegationId: string;
  deviceId: string;
  rootPubkeyHex: string;
  revoked: boolean;
  hardwareAttested: boolean;
  effectiveMaxTrustTier: number;
}

function stripOptionalSizePrefix(frame: Uint8Array, expectedId: string): flatbuffers.ByteBuffer {
  if (frame.length >= 12) {
    const idPrefixed = String.fromCharCode(frame[8], frame[9], frame[10], frame[11]);
    if (idPrefixed === expectedId) {
      return new flatbuffers.ByteBuffer(frame.subarray(4));
    }
  }
  if (frame.length >= 8) {
    const idRaw = String.fromCharCode(frame[4], frame[5], frame[6], frame[7]);
    if (idRaw === expectedId) {
      return new flatbuffers.ByteBuffer(frame);
    }
  }
  throw new Error(`Expected SDS ${expectedId} FlatBuffer`);
}

function concat(...parts: Uint8Array[]): Uint8Array {
  let total = 0;
  for (const p of parts) total += p.length;
  const out = new Uint8Array(total);
  let off = 0;
  for (const p of parts) {
    out.set(p, off);
    off += p.length;
  }
  return out;
}

function u64BE(v: bigint): Uint8Array {
  const out = new Uint8Array(8);
  new DataView(out.buffer).setBigUint64(0, v, false);
  return out;
}

function u32BE(v: number): Uint8Array {
  const out = new Uint8Array(4);
  new DataView(out.buffer).setUint32(0, v >>> 0, false);
  return out;
}

function lp(b: Uint8Array): Uint8Array {
  return concat(u32BE(b.length), b);
}

function hexToBytes(hex: string): Uint8Array {
  const clean = hex.startsWith('0x') ? hex.slice(2) : hex;
  if (clean.length % 2 !== 0) throw new Error('invalid hex length');
  const out = new Uint8Array(clean.length / 2);
  for (let i = 0; i < out.length; i++) {
    out[i] = parseInt(clean.slice(i * 2, i * 2 + 2), 16);
  }
  return out;
}

async function signBytes(signer: OpsSigner, digest: Uint8Array): Promise<Uint8Array> {
  await initHDWallet();
  if (signer.algorithm === 'ml-dsa-65') {
    return mlDsa65Sign(signer.privateSeed, digest);
  }
  return ed25519Sign(signer.privateSeed, digest);
}

async function verifyBytes(alg: string, pubHex: string, digest: Uint8Array, sig: Uint8Array): Promise<boolean> {
  await initHDWallet();
  const pub = hexToBytes(pubHex);
  const norm = alg.toLowerCase();
  if (norm === 'ml-dsa-65' || norm === 'ml-dsa-87' || norm === '') {
    try {
      await mlDsaVerify(pub, digest, sig);
      return true;
    } catch {
      return false;
    }
  }
  if (norm === 'ed25519') {
    return ed25519Verify(pub, digest, sig);
  }
  return false;
}

export function encodeOPS(input: OpsSessionInput): Uint8Array {
  const b = new flatbuffers.Builder(512);
  const sessionOff = b.createString(input.sessionId);
  const roomOff = b.createString(input.rootRoomId);
  const scnOff = input.scenarioCid ? b.createString(input.scenarioCid) : 0;
  const titleOff = input.title ? b.createString(input.title) : 0;
  const descOff = input.description ? b.createString(input.description) : 0;
  const clockOff = input.clockAuthorityPubkey ? b.createString(input.clockAuthorityPubkey) : 0;
  const signerOff = b.createString(input.signerPubkey);
  const algOff = b.createString(input.signatureAlgorithm ?? 'ml-dsa-65');
  const sigOff = input.signature && input.signature.length > 0 ? OPS.createSignatureVector(b, input.signature) : 0;

  OPS.startOPS(b);
  OPS.addSessionId(b, sessionOff);
  OPS.addRootRoomId(b, roomOff);
  if (scnOff) OPS.addScenarioCid(b, scnOff);
  if (titleOff) OPS.addTitle(b, titleOff);
  if (descOff) OPS.addDescription(b, descOff);
  OPS.addMode(b, input.mode ?? opsMode.FREE_COLLAB);
  OPS.addFogMode(b, input.fogMode ?? opsFogMode.FULL_VISIBILITY);
  if (clockOff) OPS.addClockAuthorityPubkey(b, clockOff);
  if (input.turnDurationS !== undefined) OPS.addTurnDurationS(b, input.turnDurationS);
  if (input.lookaheadS !== undefined) OPS.addLookaheadS(b, input.lookaheadS);
  OPS.addRevisionSeq(b, input.revisionSeq ?? 1n);
  OPS.addCreatedAt(b, input.createdAtMs ?? BigInt(Date.now()));
  OPS.addUpdatedAt(b, input.updatedAtMs ?? BigInt(Date.now()));
  OPS.addNotional(b, input.notional ?? true);
  OPS.addSignerPubkey(b, signerOff);
  OPS.addSignatureAlgorithm(b, algOff);
  if (sigOff) OPS.addSignature(b, sigOff);
  OPS.finishSizePrefixedOPSBuffer(b, OPS.endOPS(b));
  return b.asUint8Array().slice();
}

export function decodeOPS(frame: Uint8Array): DecodedOpsSession {
  const bb = stripOptionalSizePrefix(frame, '$OPS');
  const rec = OPS.getRootAsOPS(bb);
  return {
    sessionId: rec.SESSION_ID() ?? '',
    rootRoomId: rec.ROOT_ROOM_ID() ?? '',
    scenarioCid: rec.SCENARIO_CID() ?? '',
    title: rec.TITLE() ?? '',
    mode: rec.MODE(),
    fogMode: rec.FOG_MODE(),
    clockAuthorityPubkey: rec.CLOCK_AUTHORITY_PUBKEY() ?? '',
    revisionSeq: rec.REVISION_SEQ(),
    notional: rec.NOTIONAL(),
    signerPubkey: rec.SIGNER_PUBKEY() ?? '',
    signatureAlgorithm: rec.SIGNATURE_ALGORITHM() ?? '',
  };
}

export async function ordSigningDigest(input: OpsOrderInput): Promise<Uint8Array> {
  await initHDWallet();
  return sha256(
    concat(
      TEXT_ENCODER.encode('$ORD\x00'),
      lp(TEXT_ENCODER.encode(input.orderId)),
      lp(TEXT_ENCODER.encode(input.sessionId)),
      lp(TEXT_ENCODER.encode(input.roomId)),
      lp(TEXT_ENCODER.encode(input.issuerPubkey)),
      u32BE(input.kind),
      u32BE(input.patchScope ?? ordPatchScope.UNSPECIFIED),
      lp(TEXT_ENCODER.encode(input.entityId ?? '')),
      u64BE(input.turnSeq ?? 0n),
      u64BE(input.lamportClock),
      u64BE(input.createdAtMs),
      lp(TEXT_ENCODER.encode(input.targetEntityId ?? '')),
      lp(TEXT_ENCODER.encode(input.payloadStandard ?? '')),
      lp(TEXT_ENCODER.encode(input.payloadCid ?? '')),
      lp(input.payloadBytes ?? new Uint8Array(0)),
      lp(input.commitHashSha256 ?? new Uint8Array(0)),
    ),
  );
}

export async function encodeSignedORD(input: OpsOrderInput, signer?: OpsSigner): Promise<Uint8Array> {
  let sig: Uint8Array | undefined;
  let alg = signer?.algorithm ?? 'ml-dsa-65';
  if (signer) {
    const digest = await ordSigningDigest(input);
    sig = await signBytes(signer, digest);
  }
  const b = new flatbuffers.Builder(1024 + (input.payloadBytes?.length ?? 0) + (sig?.length ?? 0));
  const tgtOff = input.targetEntityId ? b.createString(input.targetEntityId) : 0;
  const stdOff = input.payloadStandard ? b.createString(input.payloadStandard) : 0;
  const cidOff = input.payloadCid ? b.createString(input.payloadCid) : 0;
  const bytesOff = input.payloadBytes && input.payloadBytes.length > 0 ? ORDPayload.createPayloadBytesVector(b, input.payloadBytes) : 0;
  const nonceOff = input.revealNonce && input.revealNonce.length > 0 ? ORDPayload.createRevealNonceVector(b, input.revealNonce) : 0;
  const seedOff = input.rngSeedShare && input.rngSeedShare.length > 0 ? ORDPayload.createRngSeedShareVector(b, input.rngSeedShare) : 0;
  const noteOff = input.note ? b.createString(input.note) : 0;

  ORDPayload.startORDPayload(b);
  if (tgtOff) ORDPayload.addTargetEntityId(b, tgtOff);
  if (stdOff) ORDPayload.addPayloadStandard(b, stdOff);
  if (cidOff) ORDPayload.addPayloadCid(b, cidOff);
  if (bytesOff) ORDPayload.addPayloadBytes(b, bytesOff);
  if (nonceOff) ORDPayload.addRevealNonce(b, nonceOff);
  if (seedOff) ORDPayload.addRngSeedShare(b, seedOff);
  if (noteOff) ORDPayload.addNote(b, noteOff);
  const payloadOff = ORDPayload.endORDPayload(b);

  const ordOff = b.createString(input.orderId);
  const sessOff = b.createString(input.sessionId);
  const roomOff = b.createString(input.roomId);
  const facOff = input.factionId ? b.createString(input.factionId) : 0;
  const issuerOff = b.createString(input.issuerPubkey);
  const entOff = input.entityId ? b.createString(input.entityId) : 0;
  const algOff = b.createString(alg);
  const commitOff = input.commitHashSha256 && input.commitHashSha256.length > 0 ? ORD.createCommitHashSha256Vector(b, input.commitHashSha256) : 0;
  const sigOff = sig && sig.length > 0 ? ORD.createSignatureVector(b, sig) : 0;

  ORD.startORD(b);
  ORD.addOrderId(b, ordOff);
  ORD.addSessionId(b, sessOff);
  ORD.addRoomId(b, roomOff);
  if (facOff) ORD.addFactionId(b, facOff);
  ORD.addIssuerPubkey(b, issuerOff);
  ORD.addKind(b, input.kind);
  ORD.addPatchScope(b, input.patchScope ?? ordPatchScope.UNSPECIFIED);
  if (entOff) ORD.addEntityId(b, entOff);
  ORD.addTurnSeq(b, input.turnSeq ?? 0n);
  ORD.addLamportClock(b, input.lamportClock);
  ORD.addEffectiveEpochTaiMs(b, input.effectiveEpochTaiMs ?? 0n);
  ORD.addCreatedAt(b, input.createdAtMs);
  ORD.addKeyEpoch(b, input.keyEpoch ?? 1n);
  ORD.addSignatureAlgorithm(b, algOff);
  if (commitOff) ORD.addCommitHashSha256(b, commitOff);
  ORD.addPayload(b, payloadOff);
  if (sigOff) ORD.addSignature(b, sigOff);
  ORD.finishSizePrefixedORDBuffer(b, ORD.endORD(b));
  return b.asUint8Array().slice();
}

export function decodeORD(frame: Uint8Array): DecodedOpsOrder {
  const bb = stripOptionalSizePrefix(frame, '$ORD');
  const rec = ORD.getRootAsORD(bb);
  const p = rec.PAYLOAD();
  return {
    orderId: rec.ORDER_ID() ?? '',
    sessionId: rec.SESSION_ID() ?? '',
    roomId: rec.ROOM_ID() ?? '',
    factionId: rec.FACTION_ID() ?? '',
    issuerPubkey: rec.ISSUER_PUBKEY() ?? '',
    kind: rec.KIND(),
    patchScope: rec.PATCH_SCOPE(),
    entityId: rec.ENTITY_ID() ?? '',
    turnSeq: rec.TURN_SEQ(),
    lamportClock: rec.LAMPORT_CLOCK(),
    effectiveEpochTaiMs: rec.EFFECTIVE_EPOCH_TAI_MS(),
    createdAtMs: rec.CREATED_AT(),
    keyEpoch: rec.KEY_EPOCH(),
    signatureAlgorithm: rec.SIGNATURE_ALGORITHM() ?? '',
    signature: rec.signatureArray()?.slice() ?? new Uint8Array(0),
    targetEntityId: p?.TARGET_ENTITY_ID() ?? '',
    payloadStandard: p?.PAYLOAD_STANDARD() ?? '',
    payloadCid: p?.PAYLOAD_CID() ?? '',
    payloadBytes: p?.payloadBytesArray()?.slice() ?? new Uint8Array(0),
    commitHashSha256: rec.commitHashSha256Array()?.slice() ?? new Uint8Array(0),
    revealNonce: p?.revealNonceArray()?.slice() ?? new Uint8Array(0),
    rngSeedShare: p?.rngSeedShareArray()?.slice() ?? new Uint8Array(0),
    note: p?.NOTE() ?? '',
  };
}

export async function verifyORDSignature(decoded: DecodedOpsOrder): Promise<boolean> {
  if (!decoded.signature || decoded.signature.length === 0) return false;
  const digest = await ordSigningDigest({
    orderId: decoded.orderId,
    sessionId: decoded.sessionId,
    roomId: decoded.roomId,
    factionId: decoded.factionId,
    issuerPubkey: decoded.issuerPubkey,
    kind: decoded.kind,
    patchScope: decoded.patchScope,
    entityId: decoded.entityId,
    turnSeq: decoded.turnSeq,
    lamportClock: decoded.lamportClock,
    effectiveEpochTaiMs: decoded.effectiveEpochTaiMs,
    createdAtMs: decoded.createdAtMs,
    keyEpoch: decoded.keyEpoch,
    targetEntityId: decoded.targetEntityId,
    payloadStandard: decoded.payloadStandard,
    payloadCid: decoded.payloadCid,
    payloadBytes: decoded.payloadBytes,
    commitHashSha256: decoded.commitHashSha256,
  });
  return verifyBytes(decoded.signatureAlgorithm, decoded.issuerPubkey, digest, decoded.signature);
}

export function encodeClockPRS(input: ClockPRSInput): Uint8Array {
  const b = new flatbuffers.Builder(512);
  const scnOff = input.loadedScenarioCid ? b.createString(input.loadedScenarioCid) : 0;
  PRSPayload.startPRSPayload(b);
  PRSPayload.addActivity(b, input.isClockAuthority ? prsActivity.PRESENTING : prsActivity.ONLINE);
  if (input.simSpeed !== undefined) {
    PRSPayload.addSimSpeed(b, input.simSpeed);
    PRSPayload.addHasSimSpeed(b, true);
  }
  PRSPayload.addAnimating(b, input.animating ?? true);
  if (scnOff) PRSPayload.addLoadedScenarioCid(b, scnOff);
  PRSPayload.addClockSeq(b, input.clockSeq);
  PRSPayload.addWallAnchorUtcMs(b, input.wallAnchorUtcMs);
  PRSPayload.addSimEpochTaiMs(b, input.simEpochTaiMs);
  PRSPayload.addDriftBoundMs(b, input.driftBoundMs);
  PRSPayload.addIsClockAuthority(b, input.isClockAuthority);
  if (input.rttProbeNonce !== undefined) PRSPayload.addRttProbeNonce(b, input.rttProbeNonce);
  const payloadOff = PRSPayload.endPRSPayload(b);

  const roomOff = b.createString(input.roomId);
  const authorOff = b.createString(input.authorPubkey);
  PRS.startPRS(b);
  PRS.addRoomId(b, roomOff);
  PRS.addAuthorPubkey(b, authorOff);
  PRS.addKeyEpoch(b, input.keyEpoch ?? 1n);
  PRS.addTimestampMs(b, input.timestampMs);
  PRS.addTtlMs(b, input.ttlMs ?? 15_000);
  PRS.addPayload(b, payloadOff);
  PRS.finishSizePrefixedPRSBuffer(b, PRS.endPRS(b));
  return b.asUint8Array().slice();
}

export function decodeClockPRS(frame: Uint8Array): DecodedClockPRS {
  const bb = stripOptionalSizePrefix(frame, '$PRS');
  const rec = PRS.getRootAsPRS(bb);
  const p = rec.PAYLOAD();
  return {
    roomId: rec.ROOM_ID() ?? '',
    authorPubkey: rec.AUTHOR_PUBKEY() ?? '',
    timestampMs: rec.TIMESTAMP_MS(),
    clockSeq: p?.CLOCK_SEQ() ?? 0n,
    wallAnchorUtcMs: p?.WALL_ANCHOR_UTC_MS() ?? 0n,
    simEpochTaiMs: p?.SIM_EPOCH_TAI_MS() ?? 0n,
    driftBoundMs: p?.DRIFT_BOUND_MS() ?? 0,
    isClockAuthority: p?.IS_CLOCK_AUTHORITY() ?? false,
    rttProbeNonce: p?.RTT_PROBE_NONCE() ?? 0n,
    simSpeed: p?.HAS_SIM_SPEED() ? p.SIM_SPEED() : 1,
    animating: p?.ANIMATING() ?? false,
    loadedScenarioCid: p?.LOADED_SCENARIO_CID() ?? '',
  };
}

export function encodeWRS(input: OpsWRSInput): Uint8Array {
  const b = new flatbuffers.Builder(512 + (input.sdp?.length ?? 0));
  const sdpOff = input.sdp ? b.createString(input.sdp) : 0;
  const iceOff = input.iceCandidate ? b.createString(input.iceCandidate) : 0;
  const midOff = input.sdpMid ? b.createString(input.sdpMid) : 0;
  const netOff = input.voiceNetId ? b.createString(input.voiceNetId) : 0;

  WRSPayload.startWRSPayload(b);
  if (sdpOff) WRSPayload.addSdp(b, sdpOff);
  if (iceOff) WRSPayload.addIceCandidate(b, iceOff);
  if (midOff) WRSPayload.addSdpMid(b, midOff);
  if (input.sdpMlineIndex !== undefined) WRSPayload.addSdpMlineIndex(b, input.sdpMlineIndex);
  if (netOff) WRSPayload.addVoiceNetId(b, netOff);
  if (input.pttSeq !== undefined) WRSPayload.addPttSeq(b, input.pttSeq);
  if (input.pttLeaseMs !== undefined) WRSPayload.addPttLeaseMs(b, input.pttLeaseMs);
  WRSPayload.addSframeE2Ee(b, input.sframeE2Ee ?? true);
  const payloadOff = WRSPayload.endWRSPayload(b);

  const idOff = b.createString(input.signalId);
  const roomOff = b.createString(input.roomId);
  const fromOff = b.createString(input.fromPubkey);
  const toOff = input.toPubkey ? b.createString(input.toPubkey) : 0;

  WRS.startWRS(b);
  WRS.addSignalId(b, idOff);
  WRS.addRoomId(b, roomOff);
  WRS.addFromPubkey(b, fromOff);
  if (toOff) WRS.addToPubkey(b, toOff);
  WRS.addKind(b, input.kind);
  WRS.addKeyEpoch(b, input.keyEpoch ?? 1n);
  WRS.addTimestampMs(b, input.timestampMs);
  WRS.addTtlMs(b, input.ttlMs ?? 30_000);
  WRS.addPayload(b, payloadOff);
  WRS.finishSizePrefixedWRSBuffer(b, WRS.endWRS(b));
  return b.asUint8Array().slice();
}

export function decodeWRS(frame: Uint8Array): DecodedOpsWRS {
  const bb = stripOptionalSizePrefix(frame, '$WRS');
  const rec = WRS.getRootAsWRS(bb);
  const p = rec.PAYLOAD();
  return {
    signalId: rec.SIGNAL_ID() ?? '',
    roomId: rec.ROOM_ID() ?? '',
    fromPubkey: rec.FROM_PUBKEY() ?? '',
    toPubkey: rec.TO_PUBKEY() ?? '',
    kind: rec.KIND(),
    timestampMs: rec.TIMESTAMP_MS(),
    sdp: p?.SDP() ?? '',
    iceCandidate: p?.ICE_CANDIDATE() ?? '',
    sdpMid: p?.SDP_MID() ?? '',
    sdpMlineIndex: p?.SDP_MLINE_INDEX() ?? 0,
    voiceNetId: p?.VOICE_NET_ID() ?? '',
    pttSeq: p?.PTT_SEQ() ?? 0n,
    pttLeaseMs: p?.PTT_LEASE_MS() ?? 0,
    sframeE2Ee: p?.SFRAME_E2EE() ?? false,
  };
}

export function encodeOpsChat(input: OpsChatInput): Uint8Array {
  const b = new flatbuffers.Builder(512 + input.text.length);
  const txtOff = b.createString(input.text);
  CHTBody.startCHTBody(b);
  CHTBody.addText(b, txtOff);
  const bodyOff = CHTBody.endCHTBody(b);

  const idOff = b.createString(input.messageId);
  const roomOff = b.createString(input.roomId);
  const authorOff = b.createString(input.authorPubkey);
  const threadOff = input.threadRootId ? b.createString(input.threadRootId) : 0;

  CHT.startCHT(b);
  CHT.addMessageId(b, idOff);
  CHT.addRoomId(b, roomOff);
  CHT.addAuthorPubkey(b, authorOff);
  CHT.addKind(b, input.kind ?? chtMessageKind.TEXT);
  if (threadOff) CHT.addThreadRootId(b, threadOff);
  CHT.addKeyEpoch(b, input.keyEpoch ?? 1n);
  CHT.addLamportClock(b, input.lamportClock);
  CHT.addCreatedAt(b, input.createdAtMs);
  CHT.addBody(b, bodyOff);
  CHT.finishSizePrefixedCHTBuffer(b, CHT.endCHT(b));
  return b.asUint8Array().slice();
}

export function decodeOpsChat(frame: Uint8Array): DecodedOpsChat {
  const bb = stripOptionalSizePrefix(frame, '$CHT');
  const rec = CHT.getRootAsCHT(bb);
  return {
    messageId: rec.MESSAGE_ID() ?? '',
    roomId: rec.ROOM_ID() ?? '',
    authorPubkey: rec.AUTHOR_PUBKEY() ?? '',
    kind: rec.KIND(),
    threadRootId: rec.THREAD_ROOT_ID() ?? '',
    lamportClock: rec.LAMPORT_CLOCK(),
    createdAtMs: rec.CREATED_AT(),
    text: rec.BODY()?.TEXT() ?? '',
  };
}

/**
 * OPSEC gate for live GNSS $COT position beacons (#3321 / #3324):
 * - EXACT coordinates are refused outside PRIVATE_E2EE rooms (fail-closed).
 * - H3_COARSENED snaps coordinates to a deterministic cell quantum corresponding
 *   to h3Resolution (default resolution 5 ~= 0.1 deg) before serialization.
 * - SYNTHETIC_OFFSET translates real coordinates into a training theater.
 */
export function encodeOpsCOT(input: OpsCOTInput): Uint8Array {
  if (input.disclosureMode === cotDisclosureMode.EXACT && input.privateRoomE2EE !== true) {
    throw new Error('OPSEC violation: cotDisclosureMode.EXACT is permitted only in PRIVATE_E2EE rooms');
  }
  let lat = input.latDeg;
  let lon = input.lonDeg;
  const h3Res = input.h3Resolution ?? 5;
  if (input.disclosureMode === cotDisclosureMode.H3_COARSENED) {
    const stepDeg = Math.max(0.01, 2.0 / Math.pow(2, Math.max(0, Math.min(10, h3Res))));
    lat = Math.round(lat / stepDeg) * stepDeg;
    lon = Math.round(lon / stepDeg) * stepDeg;
  } else if (input.disclosureMode === cotDisclosureMode.SYNTHETIC_OFFSET) {
    lat = Math.max(-90, Math.min(90, lat + (input.syntheticOffsetLatDeg ?? 0)));
    lon = (((lon + (input.syntheticOffsetLonDeg ?? 0) + 180) % 360) + 360) % 360 - 180;
  }

  const b = new flatbuffers.Builder(512);
  COTPoint.startCOTPoint(b);
  COTPoint.addLatitude(b, lat);
  COTPoint.addLongitude(b, lon);
  COTPoint.addHae(b, input.haeM);
  const ptOff = COTPoint.endCOTPoint(b);

  const uidOff = b.createString(input.uid);
  const typeOff = b.createString(input.type);
  const roomOff = b.createString(input.roomId);
  const authorOff = b.createString(input.authorPubkey);
  const dvaOff = input.deviceAttestationCid ? b.createString(input.deviceAttestationCid) : 0;

  COT.startCOT(b);
  COT.addUid(b, uidOff);
  COT.addType(b, typeOff);
  COT.addPoint(b, ptOff);
  COT.addRoomId(b, roomOff);
  COT.addAuthorPubkey(b, authorOff);
  if (dvaOff) COT.addDeviceAttestationCid(b, dvaOff);
  COT.addDisclosureMode(b, input.disclosureMode);
  COT.addH3Resolution(b, h3Res);
  COT.addLocationIsSimulated(b, input.locationIsSimulated ?? false);
  COT.addEphemeralTtlMs(b, input.ephemeralTtlMs ?? 30_000);
  COT.finishSizePrefixedCOTBuffer(b, COT.endCOT(b));
  return b.asUint8Array().slice();
}

export function decodeOpsCOT(frame: Uint8Array): DecodedOpsCOT {
  const bb = stripOptionalSizePrefix(frame, '$COT');
  const rec = COT.getRootAsCOT(bb);
  const pt = rec.POINT();
  return {
    uid: rec.UID() ?? '',
    type: rec.TYPE() ?? '',
    roomId: rec.ROOM_ID() ?? '',
    authorPubkey: rec.AUTHOR_PUBKEY() ?? '',
    deviceAttestationCid: rec.DEVICE_ATTESTATION_CID() ?? '',
    latDeg: pt?.LATITUDE() ?? 0,
    lonDeg: pt?.LONGITUDE() ?? 0,
    haeM: pt?.HAE() ?? 0,
    disclosureMode: rec.DISCLOSURE_MODE(),
    h3Resolution: rec.H3_RESOLUTION(),
    locationIsSimulated: rec.LOCATION_IS_SIMULATED(),
    ephemeralTtlMs: rec.EPHEMERAL_TTL_MS(),
  };
}

export interface EvaluateDVAOptions {
  /**
   * Must ONLY be set true after cryptographic verification of the platform
   * attestation certificate chain (Apple App Attest CBOR x5c + nonce OID, or
   * Android Key Attestation X.509 StrongBox + challenge OID) against trusted
   * platform roots. Unverified blobs ALWAYS fail closed to Tier <= 4 (#3370).
   */
  verifiedHardwareAttestation?: boolean;
}

/**
 * Evaluate hardware-attestation Trust Tier cap on a $DVA FlatBuffer, matching
 * Go internal/peers/dva.go (owner ruling 2026-12-20 / Phase 0 security gate
 * #3370): Tier 5 requires cryptographically verified hardware enclave evidence;
 * software, unattested, or unverified-blob devices strictly cap at Tier <= 4.
 */
export function evaluateDVATrustTier(
  frame: Uint8Array,
  options?: EvaluateDVAOptions,
): VerifiedDVATier {
  const bb = stripOptionalSizePrefix(frame, '$DVA');
  const rec = DVA.getRootAsDVA(bb);
  const platform = rec.PLATFORM();
  const fmt = rec.ATTESTATION_FORMAT();
  const blob = rec.attestationBlobArray();
  const hwKey = rec.hardwareP256PubkeyArray();
  const nonce = rec.attestationNonceArray();
  const hasEvidence =
    blob !== null &&
    blob.length > 0 &&
    hwKey !== null &&
    hwKey.length === 65 &&
    hwKey[0] === 0x04 &&
    nonce !== null &&
    nonce.length >= 16;

  const supportedPair =
    hasEvidence &&
    ((platform === dvaPlatform.APPLE_SECURE_ENCLAVE && fmt === dvaAttestationFormat.APPLE_APP_ATTEST_CBOR) ||
      (platform === dvaPlatform.ANDROID_STRONGBOX && fmt === dvaAttestationFormat.ANDROID_KEY_ATTEST_X509) ||
      (platform === dvaPlatform.TPM2 && fmt === dvaAttestationFormat.TPM2_QUOTE) ||
      (platform === dvaPlatform.HARDWARE_TOKEN &&
        (fmt === dvaAttestationFormat.WEBAUTHN_ATTESTATION || fmt === dvaAttestationFormat.TPM2_QUOTE)));

  // Fail closed (#3370): raw blob presence alone NEVER grants Tier 5.
  const hardwareAttested = supportedPair && options?.verifiedHardwareAttestation === true;

  const revoked = rec.REVOKED();
  const requested = Math.min(5, rec.MAX_TRUST_TIER());
  const effectiveMaxTrustTier = revoked ? -1 : hardwareAttested ? requested : Math.min(4, requested);

  return {
    delegationId: rec.DELEGATION_ID() ?? '',
    deviceId: rec.DEVICE_ID() ?? '',
    rootPubkeyHex: rec.ROOT_PUBKEY() ?? '',
    revoked,
    hardwareAttested,
    effectiveMaxTrustTier,
  };
}

/** Encode a $DSS reconnect catch-up cursor request for an ops session or channel. */
export function encodeReplayCursorDSS(topicOrSchema: string, cursor: string): Uint8Array {
  const b = new flatbuffers.Builder(256);
  const schemaOff = b.createString(topicOrSchema);
  const curOff = b.createString(cursor);
  DSS.startDSS(b);
  DSS.addSchemaName(b, schemaOff);
  DSS.addRequestedAction(b, dssAction.Subscribe);
  DSS.addCursor(b, curOff);
  DSS.finishSizePrefixedDSSBuffer(b, DSS.endDSS(b));
  return b.asUint8Array().slice();
}

export function decodeReplayCursorDSS(frame: Uint8Array): { target: string; cursor: string; action: dssAction } {
  const bb = stripOptionalSizePrefix(frame, '$DSS');
  const rec = DSS.getRootAsDSS(bb);
  return {
    target: rec.SCHEMA_NAME() ?? '',
    cursor: rec.CURSOR() ?? '',
    action: rec.REQUESTED_ACTION(),
  };
}
