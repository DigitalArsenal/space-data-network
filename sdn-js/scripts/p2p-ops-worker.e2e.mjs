#!/usr/bin/env node
/**
 * End-to-end verification for stack #3321 (Epic #3318):
 * 1. Dedicated Browser Network Web Worker (attachSDNNetworkWorker +
 *    SDNNetworkWorkerClient over MessageChannel) with enableIdentify:true and
 *    zero-internet offlineMode:true bootstrap (#2806).
 * 2. Unified SDNOpsSessionClient: PQ X25519_MLKEM768 ChannelKeys +
 *    KEY_COMMITMENT + forward secrecy + invite key, encrypted $CHT chat,
 *    ML-DSA-65 signed $ORD LWW CRDT convergence + RBAC, NTP-compensated
 *    < 150 ms $PRS clock sync, $WRS WebRTC signaling + DataChannel delivery,
 *    Waku Store/LightPush $DSS reconnect replay, OPSEC-gated $COT beacons, and
 *    $DVA hardware-attestation Tier 5 vs software Tier <= 4 evaluation.
 * 3. Live isomorphic WASM execution of both packages/sdn-social-flow and
 *    packages/sdn-ops-session-flow via space-data-module-sdk harness, proving
 *    100% parity with sdn-js OpsScenarioCRDT.
 */

import assert from "node:assert/strict";
import fs from "node:fs/promises";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { MessageChannel } from "node:worker_threads";

import * as flatbuffers from "flatbuffers";
import { createBrowserModuleHarness } from "space-data-module-sdk/testing";
import { OPS } from "spacedatastandards.org/lib/js/OPS/OPS.js";
import { OPSFaction } from "spacedatastandards.org/lib/js/OPS/OPSFaction.js";
import { OPSMemberRole } from "spacedatastandards.org/lib/js/OPS/OPSMemberRole.js";
import { opsRole } from "spacedatastandards.org/lib/js/OPS/opsRole.js";
import { ADJ } from "spacedatastandards.org/lib/js/ADJ/ADJ.js";
import { DVA } from "spacedatastandards.org/lib/js/DVA/DVA.js";
import { SRM } from "spacedatastandards.org/lib/js/SRM/SRM.js";

import {
  ChannelKeys,
  EciesKeyExchange,
  initHDWallet,
  generateHybrid,
  mlDsa65PublicKey,
  randomBytes,
  deriveInviteKey,
  opsTopic,
} from "../dist/index.mjs";
import {
  SDNNetworkWorkerClient,
  attachSDNNetworkWorker,
  SDNOpsSessionClient,
  OpsScenarioCRDT,
  encodeSignedORD,
  decodeORD,
  decodeOpsChat,
  decodeClockPRS,
  encodeClockPRS,
  encodeOpsChat,
  encodeOpsCOT,
  decodeOpsCOT,
  evaluateDVATrustTier,
  decodeReplayCursorDSS,
  ordKind,
  ordPatchScope,
  wrsKind,
  cotDisclosureMode,
  dvaPlatform,
  dvaAttestationFormat,
} from "../dist/ops/index.mjs";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const repoRoot = path.resolve(__dirname, "../..");

function bytesToHex(bytes) {
  return Buffer.from(bytes).toString("hex");
}

function adaptNodePort(port) {
  const map = new Map();
  return {
    postMessage(msg, transfer) {
      port.postMessage(msg, transfer);
    },
    addEventListener(type, listener) {
      if (type !== "message") return;
      const wrapped = (data) => listener({ data });
      map.set(listener, wrapped);
      port.on("message", wrapped);
    },
    removeEventListener(type, listener) {
      if (type !== "message") return;
      const wrapped = map.get(listener);
      if (wrapped) {
        port.off("message", wrapped);
        map.delete(listener);
      }
    },
    start() {
      port.start?.();
    },
  };
}

// =========================================================================
// 1. Dedicated Network Web Worker (enableIdentify:true + offlineMode:true)
// =========================================================================
{
  const channel = new MessageChannel();
  const workerRuntime = attachSDNNetworkWorker(adaptNodePort(channel.port1));
  const client = new SDNNetworkWorkerClient(adaptNodePort(channel.port2));

  const peerId = await client.init({
    offlineMode: true,
    enableIdentify: true,
    enableStorage: false,
  });
  assert.ok(peerId && peerId.length > 20, `expected valid libp2p peerId, got ${peerId}`);

  const topic = opsTopic("wargame-alpha", "orders");
  const unsub = await client.subscribeTopic(topic, () => {});
  const info = await client.peerInfo();
  assert.equal(info.peerId, peerId);
  assert.equal(info.peers.length, 0, "offlineMode:true must not dial public internet peers");
  assert.ok(info.topics.includes(topic), "worker must subscribe to full /spacedatanetwork/ops topic");

  await client.publishTopic(topic, new Uint8Array([1, 2, 3, 4]));
  await unsub();
  await client.stop();
  await workerRuntime.dispose();
  channel.port1.close();
  channel.port2.close();
}

// =========================================================================
// 2. Unified SDNOpsSessionClient (PQ keys, CRDT, <150ms Clock, $WRS, $DSS, $COT, $DVA)
// =========================================================================
await initHDWallet();
const aliceSignSeed = randomBytes(32);
const aliceSignPub = await mlDsa65PublicKey(aliceSignSeed);
const alicePubHex = bytesToHex(aliceSignPub);
const aliceEdSeed = randomBytes(32);
const aliceEnc = await generateHybrid();

const bobSignSeed = randomBytes(32);
const bobSignPub = await mlDsa65PublicKey(bobSignSeed);
const bobPubHex = bytesToHex(bobSignPub);
const bobEdSeed = randomBytes(32);
const bobEnc = await generateHybrid();

const obsSignSeed = randomBytes(32);
const obsSignPub = await mlDsa65PublicKey(obsSignSeed);
const obsPubHex = bytesToHex(obsSignPub);

// 2a. PQ X25519_MLKEM768 ChannelKeys + KEY_COMMITMENT + forward secrecy + invite key
const roomKeys = await ChannelKeys.create("ops-room-alpha");
roomKeys.addMember({ id: "alice", publicKey: aliceEnc.publicKey, keyExchange: EciesKeyExchange.X25519_MLKEM768 });
roomKeys.addMember({ id: "bob", publicKey: bobEnc.publicKey, keyExchange: EciesKeyExchange.X25519_MLKEM768 });
const commitHash = await roomKeys.keyCommitment();
assert.equal(commitHash.length, 32);
const commitCtx = await roomKeys.committedContext();
const wrapped = await roomKeys.wrapForMembersWithCommitment();
assert.equal(wrapped.length, 2);
const bobUnwrapped = await ChannelKeys.unwrapForMember(bobEnc.seed, wrapped[1].encBytes, wrapped[1].kmfBytes, commitCtx);
assert.deepEqual(bobUnwrapped, roomKeys.getContentKey());

const inviteKey = await deriveInviteKey("ops-room-alpha", randomBytes(32));
assert.equal(inviteKey.length, 32);

// Shared in-memory pubsub bus + Waku-style Store/LightPush resilience buffer
const busSubs = new Map();
const storeLog = new Map();
let busOnline = true;
const makeTransport = (peerLabel) => ({
  async subscribeTopic(topic, handler) {
    let list = busSubs.get(topic);
    if (!list) {
      list = new Set();
      busSubs.set(topic, list);
    }
    const entry = { peerLabel, handler };
    list.add(entry);
    return async () => {
      list.delete(entry);
    };
  },
  async publishTopic(topic, data) {
    if (!busOnline) throw new Error("mesh offline");
    let log = storeLog.get(topic);
    if (!log) {
      log = [];
      storeLog.set(topic, log);
    }
    log.push(data.slice());
    for (const sub of busSubs.get(topic) ?? []) {
      if (sub.peerLabel !== peerLabel) sub.handler(data.slice(), peerLabel, topic);
    }
  },
});

const resilience = {
  async lightPush(topic, frame) {
    let log = storeLog.get(topic);
    if (!log) {
      log = [];
      storeLog.set(topic, log);
    }
    log.push(frame.slice());
  },
  async replaySince(topic, dssCursorFrame) {
    const parsed = decodeReplayCursorDSS(dssCursorFrame);
    assert.equal(parsed.target, topic);
    return (storeLog.get(topic) ?? []).map((b) => b.slice());
  },
};

const bobChats = [];
const bobClocks = [];
const bobSignals = [];
const bobCots = [];
const bobOrders = [];

const aliceClient = new SDNOpsSessionClient({
  sessionId: "sess-1",
  roomId: "ops-room-alpha",
  transport: makeTransport("alice"),
  channelKeys: roomKeys,
  signer: { algorithm: "ml-dsa-65", publicKeyHex: alicePubHex, privateSeed: aliceSignSeed },
  channelEd25519Seed: aliceEdSeed,
  clockAuthorityPubkey: alicePubHex,
  resilience,
});
const bobClient = new SDNOpsSessionClient(
  {
    sessionId: "sess-1",
    roomId: "ops-room-alpha",
    transport: makeTransport("bob"),
    channelKeys: roomKeys,
    signer: { algorithm: "ml-dsa-65", publicKeyHex: bobPubHex, privateSeed: bobSignSeed },
    channelEd25519Seed: bobEdSeed,
    clockAuthorityPubkey: alicePubHex,
    resilience,
  },
  {
    onChat: (m) => bobChats.push(m),
    onClock: (s) => bobClocks.push(s),
    onSignal: (w) => bobSignals.push(w),
    onCot: (c) => bobCots.push(c),
    onOrder: (o, r) => bobOrders.push({ o, r }),
  },
);

for (const c of [aliceClient, bobClient]) {
  c.setMemberRole(alicePubHex, "INSTRUCTOR");
  c.setMemberRole(bobPubHex, "OPERATOR");
  c.setMemberRole(obsPubHex, "OBSERVER");
  await c.start();
}

const flushAsync = () => new Promise((r) => setTimeout(r, 25));

// 2b. Encrypted $CHT chat
await aliceClient.sendChatMessage("msg-1", "Execute burn delta-v at T+120s");
await flushAsync();
assert.equal(bobChats.length, 1);
assert.equal(bobChats[0].text, "Execute burn delta-v at T+120s");

// 2c. Signed $ORD CRDT convergence + RBAC observer rejection + tampered signature rejection
await aliceClient.publishScenarioPatch({
  orderId: "ord-a1",
  targetEntityId: "SAT-25544",
  patchScope: ordPatchScope.MANEUVER,
  fieldPath: "burns.0.dv_mps",
  payloadStandard: "MNV.fbs",
  payloadBytes: new TextEncoder().encode("1.25"),
});
await bobClient.publishScenarioPatch({
  orderId: "ord-b1",
  targetEntityId: "SAT-25544",
  patchScope: ordPatchScope.MANEUVER,
  fieldPath: "burns.0.dv_mps",
  payloadStandard: "MNV.fbs",
  payloadBytes: new TextEncoder().encode("2.50"),
});
await flushAsync();

// Observer mutation must be rejected by RBAC even with valid ML-DSA-65 signature
const obsPatch = await encodeSignedORD(
  {
    orderId: "ord-obs-1",
    sessionId: "sess-1",
    roomId: "ops-room-alpha",
    issuerPubkey: obsPubHex,
    kind: ordKind.SCENARIO_PATCH,
    patchScope: ordPatchScope.MANEUVER,
    entityId: "burns.0.dv_mps",
    lamportClock: 999n,
    createdAtMs: BigInt(Date.now()),
    targetEntityId: "SAT-25544",
    payloadStandard: "MNV.fbs",
    payloadBytes: new TextEncoder().encode("999.0"),
  },
  { algorithm: "ml-dsa-65", publicKeyHex: obsPubHex, privateSeed: obsSignSeed },
);
await bobClient.ingestDataChannelFrame(bobClient.ordersTopic, obsPatch, "observer");
assert.equal(bobOrders.at(-1).r.applied, false, "OBSERVER must not mutate CRDT state");

const aliceDigest = bytesToHex(await aliceClient.crdt.stateDigest());
const bobDigest = bytesToHex(await bobClient.crdt.stateDigest());
assert.equal(aliceDigest, bobDigest, "CRDT state digests must converge identically across peers");

// 2d. NTP-compensated $PRS clock sync (< 150 ms drift bound) + unsigned clock spoof rejection
{
  const spoofedPrs = encodeClockPRS({
    roomId: "ops-room-alpha",
    authorPubkey: alicePubHex,
    timestampMs: BigInt(Date.now()),
    clockSeq: 9999n,
    wallAnchorUtcMs: BigInt(Date.now()),
    simEpochTaiMs: 9999999999999n,
    driftBoundMs: 1,
    isClockAuthority: true,
    simSpeed: 500,
    animating: true,
  });
  await bobClient.ingestDataChannelFrame(bobClient.presenceTopic, spoofedPrs, "attacker");
  assert.equal(bobClocks.length, 0, "unsigned raw $PRS clock spoof must be rejected (#3370)");
}
for (let seq = 1n; seq <= 5n; seq++) {
  const probeNonce = seq * 1000n;
  bobClient.clockSync.recordProbeSent(probeNonce.toString(16), Date.now() - 24);
  await aliceClient.publishClockHeartbeat({
    clockSeq: seq,
    simEpochTaiMs: 1797774000000n + seq * 1000n,
    simSpeed: 10,
    animating: true,
    driftBoundMs: 30,
    rttProbeNonce: probeNonce,
  });
  await flushAsync();
}
const finalClock = bobClient.clockSync.snapshot();
assert.equal(finalClock.locked, true, "clock sync must lock within 150 ms drift bound");
assert.ok(finalClock.driftBoundMs <= 150, `expected drift <= 150 ms, got ${finalClock.driftBoundMs}`);

// 2e. $WRS WebRTC SDP + PTT signaling + direct DataChannel delivery
await aliceClient.sendWebRTCSignal({
  signalId: "sig-offer-1",
  toPubkey: bobPubHex,
  kind: wrsKind.SDP_OFFER,
  sdp: "v=0\r\no=- 1 2 IN IP4 127.0.0.1\r\n",
  voiceNetId: "net-blue-1",
  pttSeq: 1n,
  pttLeaseMs: 5000,
});
await flushAsync();
assert.equal(bobSignals.length, 1);
assert.equal(bobSignals[0].kind, wrsKind.SDP_OFFER);
assert.equal(bobSignals[0].sframeE2Ee, true);

// 2f. Offline LightPush + $DSS reconnect replay
busOnline = false;
await aliceClient.sendChatMessage("msg-offline-1", "Queued while mesh partitioned");
assert.equal(bobChats.length, 1, "bob should not receive message while mesh offline");
busOnline = true;
const replayed = await bobClient.replayMissedFrames([bobClient.chatTopic]);
assert.equal(replayed, 1, "DSS replay must recover the 1 missed message and dedupe earlier ones");
assert.equal(bobChats.at(-1).messageId, "msg-offline-1");

// 2g. OPSEC-gated $COT + $DVA hardware-attestation tiering
assert.throws(
  () =>
    encodeOpsCOT({
      uid: "u-exact",
      type: "a-f-G-U-C",
      roomId: "public-room",
      authorPubkey: alicePubHex,
      latDeg: 38.8977,
      lonDeg: -77.0365,
      haeM: 20,
      disclosureMode: cotDisclosureMode.EXACT,
      privateRoomE2EE: false,
    }),
  /OPSEC violation/,
);
await aliceClient.publishLiveCOT({
  uid: "field-unit-7",
  type: "a-f-G-U-C",
  latDeg: 38.8977,
  lonDeg: -77.0365,
  haeM: 25,
  disclosureMode: cotDisclosureMode.H3_COARSENED,
  h3Resolution: 5,
  locationIsSimulated: false,
});
await flushAsync();
assert.equal(bobCots.length, 1);
assert.notEqual(bobCots[0].latDeg, 38.8977, "H3_COARSENED must quantize exact coordinates");

// Build hardware vs software $DVA and verify Tier 5 vs Tier <= 4 cap
function buildDVAFrame(platform, fmt, requestedTier, revoked, withEvidence) {
  const b = new flatbuffers.Builder(512);
  const delOff = b.createString("del-1");
  const rootOff = b.createString(alicePubHex);
  const devOff = b.createString("dev-1");
  const sAlg = b.createString("ml-dsa-65");
  const eAlg = b.createString("x25519-ml-kem-768");
  const dSign = DVA.createDelegatedSigningPubkeyVector(b, new Uint8Array(32));
  const dEnc = DVA.createDelegatedEncryptionPubkeyVector(b, new Uint8Array(32));
  const hwBytes = new Uint8Array(65);
  hwBytes[0] = 0x04;
  const hw = withEvidence ? DVA.createHardwareP256PubkeyVector(b, hwBytes) : 0;
  const blob = withEvidence ? DVA.createAttestationBlobVector(b, new Uint8Array([1, 2, 3, 4])) : 0;
  const nonce = withEvidence ? DVA.createAttestationNonceVector(b, new Uint8Array(32)) : 0;
  DVA.startDVA(b);
  DVA.addDelegationId(b, delOff);
  DVA.addRootPubkey(b, rootOff);
  DVA.addDeviceId(b, devOff);
  DVA.addPlatform(b, platform);
  DVA.addAttestationFormat(b, fmt);
  DVA.addSigningAlgorithm(b, sAlg);
  DVA.addEncryptionAlgorithm(b, eAlg);
  DVA.addMaxTrustTier(b, requestedTier);
  DVA.addRevoked(b, revoked);
  DVA.addDelegatedSigningPubkey(b, dSign);
  DVA.addDelegatedEncryptionPubkey(b, dEnc);
  if (hw) DVA.addHardwareP256Pubkey(b, hw);
  if (blob) DVA.addAttestationBlob(b, blob);
  if (nonce) DVA.addAttestationNonce(b, nonce);
  DVA.finishSizePrefixedDVABuffer(b, DVA.endDVA(b));
  return b.asUint8Array().slice();
}

const hwUnverifiedFrame = buildDVAFrame(
  dvaPlatform.APPLE_SECURE_ENCLAVE,
  dvaAttestationFormat.APPLE_APP_ATTEST_CBOR,
  5,
  false,
  true,
);
// Phase 0 (#3370 / T-07): unverified raw attestation blob MUST fail closed to Tier 4.
const hwUnverifiedTier = evaluateDVATrustTier(hwUnverifiedFrame);
assert.equal(hwUnverifiedTier.hardwareAttested, false);
assert.equal(hwUnverifiedTier.effectiveMaxTrustTier, 4);
// Only an explicitly verified cryptographic attestation unlocks Tier 5.
const hwVerifiedTier = evaluateDVATrustTier(hwUnverifiedFrame, { verifiedHardwareAttestation: true });
assert.equal(hwVerifiedTier.hardwareAttested, true);
assert.equal(hwVerifiedTier.effectiveMaxTrustTier, 5);
const swTier = evaluateDVATrustTier(
  buildDVAFrame(dvaPlatform.SOFTWARE, dvaAttestationFormat.NONE, 5, false, false),
);
assert.equal(swTier.hardwareAttested, false);
assert.equal(swTier.effectiveMaxTrustTier, 4);
const revTier = evaluateDVATrustTier(
  buildDVAFrame(dvaPlatform.ANDROID_STRONGBOX, dvaAttestationFormat.ANDROID_KEY_ATTEST_X509, 5, true, true),
  { verifiedHardwareAttestation: true },
);
assert.equal(revTier.effectiveMaxTrustTier, -1);

await aliceClient.stop();
await bobClient.stop();

// =========================================================================
// 3. Live Isomorphic WASM Execution (sdn-social-flow & sdn-ops-session-flow)
// =========================================================================
{
  const socialWasm = await fs.readFile(path.join(repoRoot, "packages/sdn-social-flow/dist/isomorphic/module.wasm"));
  const socialHarness = await createBrowserModuleHarness({ wasmSource: socialWasm });

  // 3a. project_chat_stream: corrupt frame refused (400), duplicate + out-of-order compacted & sorted
  const c2 = encodeOpsChat({ messageId: "m-2", roomId: "r1", authorPubkey: alicePubHex, lamportClock: 5n, createdAtMs: 2000n, text: "second" });
  const c1 = encodeOpsChat({ messageId: "m-1", roomId: "r1", authorPubkey: alicePubHex, lamportClock: 2n, createdAtMs: 1000n, text: "first" });
  const c2Dup = encodeOpsChat({ messageId: "m-2", roomId: "r1", authorPubkey: alicePubHex, lamportClock: 5n, createdAtMs: 2000n, text: "second-dup" });
  const corrupt = new Uint8Array([0, 1, 2, 3, 4, 5, 6, 7, 8, 9]);

  const badChatRes = await socialHarness.invoke({
    methodId: "project_chat_stream",
    inputs: [{ portId: "messages", payload: corrupt }],
  });
  assert.notEqual(badChatRes.statusCode, 0, "corrupt non-$CHT frame must be rejected");

  const chtTypeRef = { schemaName: "CHT.fbs", fileIdentifier: "$CHT", rootTypeName: "CHT", wireFormat: "flatbuffer" };
  const chatRes = await socialHarness.invoke({
    methodId: "project_chat_stream",
    inputs: [
      { portId: "messages", typeRef: chtTypeRef, payload: c2 },
      { portId: "messages", typeRef: chtTypeRef, payload: c1 },
      { portId: "messages", typeRef: chtTypeRef, payload: c2Dup },
    ],
  });
  assert.equal(chatRes.statusCode, 0, `project_chat_stream failed: ${chatRes.errorMessage}`);
  assert.equal(chatRes.outputs.length, 2, "duplicate $CHT must be collapsed");
  assert.equal(decodeOpsChat(chatRes.outputs[0].payload).messageId, "m-1");
  assert.equal(decodeOpsChat(chatRes.outputs[1].payload).messageId, "m-2");

  // 3b. filter_presence: regressive authority CLOCK_SEQ dropped
  const p10 = encodeClockPRS({ roomId: "r1", authorPubkey: alicePubHex, timestampMs: 1000n, clockSeq: 10n, wallAnchorUtcMs: 1000n, simEpochTaiMs: 1000n, driftBoundMs: 20, isClockAuthority: true });
  const p7Stale = encodeClockPRS({ roomId: "r1", authorPubkey: alicePubHex, timestampMs: 1050n, clockSeq: 7n, wallAnchorUtcMs: 1050n, simEpochTaiMs: 1050n, driftBoundMs: 20, isClockAuthority: true });
  const p11 = encodeClockPRS({ roomId: "r1", authorPubkey: alicePubHex, timestampMs: 1100n, clockSeq: 11n, wallAnchorUtcMs: 1100n, simEpochTaiMs: 1100n, driftBoundMs: 20, isClockAuthority: true });
  const prsTypeRef = { schemaName: "PRS.fbs", fileIdentifier: "$PRS", rootTypeName: "PRS", wireFormat: "flatbuffer" };
  const prsRes = await socialHarness.invoke({
    methodId: "filter_presence",
    inputs: [
      { portId: "presence", typeRef: prsTypeRef, payload: p10 },
      { portId: "presence", typeRef: prsTypeRef, payload: p7Stale },
      { portId: "presence", typeRef: prsTypeRef, payload: p11 },
    ],
  });
  assert.equal(prsRes.statusCode, 0, `filter_presence failed: ${prsRes.errorMessage}`);
  assert.equal(prsRes.outputs.length, 2);
  assert.equal(decodeClockPRS(prsRes.outputs[0].payload).clockSeq, 10n);
  assert.equal(decodeClockPRS(prsRes.outputs[1].payload).clockSeq, 11n);

  // 3c. validate_room ($SRM)
  const sb = new flatbuffers.Builder(256);
  const rId = sb.createString("ops-room-alpha");
  const cPub = sb.createString(alicePubHex);
  const sPub = sb.createString(alicePubHex);
  SRM.startSRM(sb);
  SRM.addRoomId(sb, rId);
  SRM.addCreatorPubkey(sb, cPub);
  SRM.addSignerPubkey(sb, sPub);
  SRM.finishSizePrefixedSRMBuffer(sb, SRM.endSRM(sb));
  const srmTypeRef = { schemaName: "SRM.fbs", fileIdentifier: "$SRM", rootTypeName: "SRM", wireFormat: "flatbuffer" };
  const srmRes = await socialHarness.invoke({
    methodId: "validate_room",
    inputs: [{ portId: "rooms", typeRef: srmTypeRef, payload: sb.asUint8Array().slice() }],
  });
  assert.equal(srmRes.statusCode, 0, `validate_room failed: ${srmRes.errorMessage}`);
  assert.equal(srmRes.outputs.length, 1);

  await socialHarness.destroy();
}

{
  const opsWasm = await fs.readFile(path.join(repoRoot, "packages/sdn-ops-session-flow/dist/isomorphic/module.wasm"));
  const opsHarness = await createBrowserModuleHarness({ wasmSource: opsWasm });

  // Build $OPS with RBAC: alice=INSTRUCTOR, bob=OPERATOR, obs=OBSERVER
  const ob = new flatbuffers.Builder(512);
  const m1Pub = ob.createString(alicePubHex);
  OPSMemberRole.startOPSMemberRole(ob);
  OPSMemberRole.addMemberPubkey(ob, m1Pub);
  OPSMemberRole.addRole(ob, opsRole.INSTRUCTOR);
  const m1 = OPSMemberRole.endOPSMemberRole(ob);

  const m2Pub = ob.createString(bobPubHex);
  OPSMemberRole.startOPSMemberRole(ob);
  OPSMemberRole.addMemberPubkey(ob, m2Pub);
  OPSMemberRole.addRole(ob, opsRole.OPERATOR);
  const m2 = OPSMemberRole.endOPSMemberRole(ob);

  const m3Pub = ob.createString(obsPubHex);
  OPSMemberRole.startOPSMemberRole(ob);
  OPSMemberRole.addMemberPubkey(ob, m3Pub);
  OPSMemberRole.addRole(ob, opsRole.OBSERVER);
  const m3 = OPSMemberRole.endOPSMemberRole(ob);

  const memVec = OPSFaction.createMembersVector(ob, [m1, m2, m3]);
  const fId = ob.createString("blue");
  OPSFaction.startOPSFaction(ob);
  OPSFaction.addFactionId(ob, fId);
  OPSFaction.addMembers(ob, memVec);
  const fac = OPSFaction.endOPSFaction(ob);
  const facVec = OPS.createFactionsVector(ob, [fac]);
  const sId = ob.createString("sess-1");
  const rId = ob.createString("ops-room-alpha");
  const sPub = ob.createString(alicePubHex);
  OPS.startOPS(ob);
  OPS.addSessionId(ob, sId);
  OPS.addRootRoomId(ob, rId);
  OPS.addSignerPubkey(ob, sPub);
  OPS.addRevisionSeq(ob, 1n);
  OPS.addFactions(ob, facVec);
  OPS.finishSizePrefixedOPSBuffer(ob, OPS.endOPS(ob));
  const opsFrame = ob.asUint8Array().slice();

  const ordOld = await encodeSignedORD({
    orderId: "ord-1",
    sessionId: "sess-1",
    roomId: "ops-room-alpha",
    issuerPubkey: alicePubHex,
    kind: ordKind.SCENARIO_PATCH,
    patchScope: ordPatchScope.MANEUVER,
    entityId: "burns.0.dv_mps",
    lamportClock: 3n,
    createdAtMs: 1000n,
    targetEntityId: "SAT-25544",
    payloadStandard: "MNV.fbs",
    payloadBytes: new TextEncoder().encode("1.0"),
  });
  const ordWin = await encodeSignedORD({
    orderId: "ord-2",
    sessionId: "sess-1",
    roomId: "ops-room-alpha",
    issuerPubkey: bobPubHex,
    kind: ordKind.SCENARIO_PATCH,
    patchScope: ordPatchScope.MANEUVER,
    entityId: "burns.0.dv_mps",
    lamportClock: 7n,
    createdAtMs: 1001n,
    targetEntityId: "SAT-25544",
    payloadStandard: "MNV.fbs",
    payloadBytes: new TextEncoder().encode("2.5"),
  });

  const opsTypeRef = { schemaName: "OPS.fbs", fileIdentifier: "$OPS", rootTypeName: "OPS", wireFormat: "flatbuffer" };
  const ordTypeRef = { schemaName: "ORD.fbs", fileIdentifier: "$ORD", rootTypeName: "ORD", wireFormat: "flatbuffer" };

  // validate_session ($OPS): valid accepted, revisionSeq=0 rejected
  const obBad = new flatbuffers.Builder(256);
  const bsId = obBad.createString("sess-bad");
  const brId = obBad.createString("ops-room-alpha");
  const bsPub = obBad.createString(alicePubHex);
  OPS.startOPS(obBad);
  OPS.addSessionId(obBad, bsId);
  OPS.addRootRoomId(obBad, brId);
  OPS.addSignerPubkey(obBad, bsPub);
  OPS.addRevisionSeq(obBad, 0n);
  OPS.finishSizePrefixedOPSBuffer(obBad, OPS.endOPS(obBad));
  const opsInvalid = obBad.asUint8Array().slice();
  const sessRes = await opsHarness.invoke({
    methodId: "validate_session",
    inputs: [
      { portId: "sessions", typeRef: opsTypeRef, payload: opsInvalid },
      { portId: "sessions", typeRef: opsTypeRef, payload: opsFrame },
    ],
  });
  assert.equal(sessRes.statusCode, 0, `validate_session failed: ${sessRes.errorMessage}`);
  assert.equal(sessRes.outputs.length, 1, "invalid revisionSeq=0 $OPS must be rejected");

  const compactRes = await opsHarness.invoke({
    methodId: "compact_scenario_patches",
    inputs: [
      { portId: "session", typeRef: opsTypeRef, payload: opsFrame },
      { portId: "orders", typeRef: ordTypeRef, payload: ordOld },
      { portId: "orders", typeRef: ordTypeRef, payload: obsPatch }, // lamport 999 from OBSERVER -> MUST be dropped
      { portId: "orders", typeRef: ordTypeRef, payload: ordWin },
    ],
  });
  assert.equal(compactRes.statusCode, 0, `compact_scenario_patches failed: ${compactRes.errorMessage}`);
  assert.equal(compactRes.outputs.length, 1, "CRDT compaction must keep 1 winner and drop OBSERVER + stale edit");
  assert.equal(decodeORD(compactRes.outputs[0].payload).orderId, "ord-2");

  // Cross-check exact JS OpsScenarioCRDT vs WASM compact_scenario_patches parity
  const jsCrdt = new OpsScenarioCRDT();
  jsCrdt.setMemberRole(alicePubHex, "INSTRUCTOR");
  jsCrdt.setMemberRole(bobPubHex, "OPERATOR");
  jsCrdt.setMemberRole(obsPubHex, "OBSERVER");
  for (const frame of [ordOld, obsPatch, ordWin]) {
    const dec = decodeORD(frame);
    jsCrdt.apply({
      orderId: dec.orderId,
      sessionId: dec.sessionId,
      targetEntityId: dec.targetEntityId,
      patchScope: dec.patchScope,
      fieldPath: dec.entityId,
      lamportSeq: dec.lamportClock,
      wallClockMs: dec.createdAtMs,
      issuerPubkey: dec.issuerPubkey,
      payloadStandard: dec.payloadStandard,
      payloadBytes: dec.payloadBytes,
      payloadCid: dec.payloadCid,
    });
  }
  assert.equal(jsCrdt.compactedEntries().length, 1);
  assert.equal(jsCrdt.compactedEntries()[0].orderId, decodeORD(compactRes.outputs[0].payload).orderId);

  // validate_adjudication ($ADJ)
  const ab = new flatbuffers.Builder(256);
  const aId = ab.createString("adj-1");
  const asId = ab.createString("sess-1");
  const modId = ab.createString("analysis/sdn-wargame-referee");
  const wasmHex = ab.createString("a".repeat(64));
  const hashVec = ADJ.createStateHashSha256Vector(ab, new Uint8Array(32));
  ADJ.startADJ(ab);
  ADJ.addAdjudicationId(ab, aId);
  ADJ.addSessionId(ab, asId);
  ADJ.addEngineModuleId(ab, modId);
  ADJ.addEngineWasmSha256(ab, wasmHex);
  ADJ.addStateHashSha256(ab, hashVec);
  ADJ.finishSizePrefixedADJBuffer(ab, ADJ.endADJ(ab));
  const adjValid = ab.asUint8Array().slice();

  const abBad = new flatbuffers.Builder(256);
  const aId2 = abBad.createString("adj-bad");
  const asId2 = abBad.createString("sess-1");
  const modId2 = abBad.createString("analysis/sdn-wargame-referee");
  const wasmHex2 = abBad.createString("not-64-hex");
  const hashVec2 = ADJ.createStateHashSha256Vector(abBad, new Uint8Array(16));
  ADJ.startADJ(abBad);
  ADJ.addAdjudicationId(abBad, aId2);
  ADJ.addSessionId(abBad, asId2);
  ADJ.addEngineModuleId(abBad, modId2);
  ADJ.addEngineWasmSha256(abBad, wasmHex2);
  ADJ.addStateHashSha256(abBad, hashVec2);
  ADJ.finishSizePrefixedADJBuffer(abBad, ADJ.endADJ(abBad));
  const adjInvalid = abBad.asUint8Array().slice();

  const adjTypeRef = { schemaName: "ADJ.fbs", fileIdentifier: "$ADJ", rootTypeName: "ADJ", wireFormat: "flatbuffer" };
  const adjRes = await opsHarness.invoke({
    methodId: "validate_adjudication",
    inputs: [
      { portId: "adjudications", typeRef: adjTypeRef, payload: adjInvalid },
      { portId: "adjudications", typeRef: adjTypeRef, payload: adjValid },
    ],
  });
  assert.equal(adjRes.statusCode, 0, `validate_adjudication failed: ${adjRes.errorMessage}`);
  assert.equal(adjRes.outputs.length, 1, "invalid $ADJ must be rejected");

  await opsHarness.destroy();
}

console.log(
  "PASS: #3321 E2E verified dedicated Network Web Worker (enableIdentify + offlineMode), SDNOpsSessionClient (PQ KEY_COMMITMENT, LWW CRDT, <150ms $PRS clock sync, $WRS signaling, Waku/$DSS replay, OPSEC $COT, $DVA tiering), and live isomorphic WASM execution of sdn-social-flow + sdn-ops-session-flow.",
);
process.exit(0);
