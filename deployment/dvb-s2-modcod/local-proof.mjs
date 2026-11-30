// Prove the DVB-S2 MODCOD record on a SCRATCH node, then through the engine: a node of its own (own throwaway key, loopback, no
// bootstrap), the built rfl.sdn published to it and signed into a dataset publication by that node, read back over the query API,
// compared byte for byte with the built file, and the read-back record handed to the engine's own call,
// Cesium.CommsPlugin.modcodThreshold, for every one of its 28 rows.
//
//   SDS_PIN=<spacedatastandards.org at its release> SDN_NODE_BINARY=<built node> ORBPRO=<OrbPro tree at or after OrbPro #145, its
//   packages/wasm-engine/dist-sdn/isomorphic/module.wasm built> node local-proof.mjs <built dir (build-record.mjs out)> <work dir> [--keep]
//
// <work dir> belongs under /Volumes/ramdisk (a flush-heavy node run freezes the desktop on the internal disk).
// --keep leaves the node running and writes <work dir>/node.json (pid, admin, ws multiaddr, peer id) for a console run; stop it by that PID.
// The two writes below are the SAME two calls the production step makes, against another address.
import { spawn } from "node:child_process";
import { createHash } from "node:crypto";
import { mkdirSync, openSync, readFileSync, writeFileSync, rmSync } from "node:fs";
import net from "node:net";
import path from "node:path";
import { createRequire } from "node:module";
import { pathToFileURL } from "node:url";
import { LANE, LINK_ID, frame } from "./build-record.mjs";
import { STANDARD, TABLE_13 } from "./table-13.mjs";

const built = process.argv[2];
const work = process.argv[3];
const keep = process.argv.includes("--keep");
const { SDN_NODE_BINARY, SDS_PIN, ORBPRO } = process.env;
if (!built || !work || !SDN_NODE_BINARY || !SDS_PIN || !ORBPRO) {
  throw new Error("Usage: SDS_PIN=<sds> SDN_NODE_BINARY=<node> ORBPRO=<OrbPro tree> local-proof.mjs <built dir> <work dir under /Volumes/ramdisk> [--keep]");
}
if (!path.resolve(work).startsWith("/Volumes/ramdisk/")) throw new Error("the work dir must be under /Volumes/ramdisk");
const body = readFileSync(path.join(built, LANE.file));
const provenance = JSON.parse(readFileSync(path.join(built, "provenance.json"), "utf8"));
const sha256 = (bytes) => createHash("sha256").update(bytes).digest("hex");
if (sha256(body) !== provenance.sha256) throw new Error(`${LANE.file} is not the file provenance.json describes`);

let failures = 0;
const check = (ok, what) => {
  if (!ok) failures += 1;
  console.log(`${ok ? "PASS" : "FAIL"} ${what}`);
};

// The engine, loaded the way OrbPro's own Node tests load it: its CommsPlugin source and the plaintext wasm-engine build.
const engineFile = (p) => pathToFileURL(path.join(ORBPRO, "packages/engine", p)).href;
const { default: CommsPlugin } = await import(engineFile("Source/Plugins/CommsPlugin.js"));
const { default: NativePhysics } = await import(engineFile("Source/Core/NativePhysics.js"));
const { default: joinNativePhysics } = await import(engineFile("Specs/Core/NativePhysicsFixture.js"));
if (typeof CommsPlugin.modcodThreshold !== "function") throw new Error(`${ORBPRO} has no CommsPlugin.modcodThreshold (OrbPro #145)`);
{
  const wasm = readFileSync(path.join(ORBPRO, "packages/wasm-engine/dist-sdn/isomorphic/module.wasm"));
  const before = globalThis.fetch;
  globalThis.fetch = async (url, ...rest) => (String(url).endsWith("/packages/wasm-engine/dist-sdn/isomorphic/module.wasm") ? new Response(wasm) : before(url, ...rest));
  try {
    await joinNativePhysics(NativePhysics);
  } finally {
    globalThis.fetch = before;
  }
}

rmSync(work, { recursive: true, force: true });
mkdirSync(path.join(work, "kubo"), { recursive: true });
const freePort = () => new Promise((ok, fail) => {
  const s = net.createServer();
  s.once("error", fail);
  s.listen(0, "127.0.0.1", () => { const { port } = s.address(); s.close(() => ok(port)); });
});
const port = { tcp: await freePort(), ws: await freePort(), admin: await freePort(), lane: await freePort(), kubo: await freePort(), gateway: await freePort() };
const config = {
  mode: "full",
  network: { listen: [`/ip4/127.0.0.1/tcp/${port.tcp}`, `/ip4/127.0.0.1/tcp/${port.ws}/ws`], bootstrap: [], max_connections: 128, enable_relay: false, dht_server: false },
  storage: { path: path.join(work, "data"), max_size: "1GiB" },
  setup: { data_path: work },
  admin: { enabled: true, listen_addr: `127.0.0.1:${port.admin}`, require_auth: true, local_console: true, tls_enabled: false,
    ipfs_api_url: `http://127.0.0.1:${port.kubo}`, ipfs_gateway_url: `http://127.0.0.1:${port.gateway}` },
  asset_pins: { enabled: false, kubo_repo_path: path.join(work, "kubo") },
  peers: { enable_dht: false, enable_mdns: false, trusted_peers: [] },
  schemas: { validate: true, strict: false },
  // Production (host-01) runs with allowed_schemas [] (every schema) and max_record_bytes 10 MiB.
  publishing: { enabled: true, allowed_schemas: [], local_publish_addr: `127.0.0.1:${port.lane}`, max_record_bytes: 10 << 20 },
  ingest: { enabled: false, spacetrack_enabled: false, udl_enabled: false },
  flows: { enabled: false, storage_path: path.join(work, "flows"), services: [], mounts: [] },
  update: { enabled: false },
};
writeFileSync(path.join(work, "config.json"), JSON.stringify(config, null, 1));
const log = openSync(path.join(work, "sdn.log"), "a");
const child = spawn(SDN_NODE_BINARY, ["daemon", "--allow-multi-daemon", "--config", path.join(work, "config.json")], { cwd: work, stdio: ["ignore", log, log], detached: keep });
console.log(`node pid ${child.pid}`);
const admin = `http://127.0.0.1:${port.admin}`;

const req = createRequire(path.join(SDS_PIN, "package.json"));
const fbm = await import(pathToFileURL(req.resolve("flatbuffers")).href);
const { QRP, QRPT } = await import(pathToFileURL(path.join(SDS_PIN, "lib/js/QRP/QRP.js")).href);
const { qrpKind } = await import(pathToFileURL(path.join(SDS_PIN, "lib/js/QRP/qrpKind.js")).href);
const u32 = (bytes, at) => new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength).getUint32(at, true);
/** The batch's records, as the node's query API answers them: one $QRP Request in; runs of [$QRP Page][RECORD_COUNT record frames] out. */
async function readBatch() {
  const request = Object.assign(new QRPT(), { KIND: qrpKind.Request, SCHEMA_NAME: LANE.schema, PROVIDER_ID: LANE.providerId, SOURCE_NAME: LANE.sourceName, BATCH_ID: LANE.batchId, PAGE: 1, LIMIT: 100 });
  const b = new fbm.Builder(256);
  b.finishSizePrefixed(request.pack(b), "$QRP");
  const answer = await fetch(`${admin}/api/v1/data/query`, { method: "POST", headers: { "Content-Type": "application/vnd.sdn.flatbuffers.stream" }, body: b.asUint8Array() });
  const raw = new Uint8Array(await answer.arrayBuffer());
  if (!answer.ok) throw new Error(`read back: HTTP ${answer.status} ${new TextDecoder().decode(raw).replace(/[^\x20-\x7e]/g, " ").slice(0, 300)}`);
  const records = [];
  for (let at = 0; at < raw.length; ) {
    const headerSize = u32(raw, at);
    const page = QRP.getRootAsQRP(new fbm.ByteBuffer(raw.subarray(at + 4, at + 4 + headerSize)));
    at += 4 + headerSize;
    for (let i = 0; i < page.RECORD_COUNT(); i += 1) {
      const n = u32(raw, at);
      records.push(raw.subarray(at + 4, at + 4 + n));
      at += 4 + n;
    }
  }
  return records;
}

const refusal = (options) => {
  try {
    CommsPlugin.modcodThreshold(options);
    return "";
  } catch (error) {
    return String(error.message);
  }
};

let failed = null;
try {
  let info;
  for (const t0 = Date.now(); ; ) {
    try { const r = await fetch(`${admin}/api/node/info`); if (r.ok) { info = await r.json(); break; } } catch { /* not yet */ }
    if (child.exitCode !== null) throw new Error(`the node exited (${child.exitCode}); see ${work}/sdn.log`);
    if (Date.now() - t0 > 240_000) throw new Error("the node did not answer in 240 s");
    await new Promise((r) => setTimeout(r, 500));
  }
  console.log(`node up: peer ${info.peer_id}`);

  // 1. the record, as a batch on the lane's provider/source (the publisher's own loopback lane)
  const q = new URLSearchParams({ provider_id: LANE.providerId, source_name: LANE.sourceName, batch_id: LANE.batchId, source_url: STANDARD.url });
  const put = await fetch(`http://127.0.0.1:${port.lane}/api/v1/data/publish/batch/${LANE.schema}?${q}`, { method: "POST", headers: { "Content-Type": "application/vnd.sdn.flatbuffers.stream" }, body });
  const putText = await put.text();
  console.log(`publish.batch ${LANE.schema} ${LANE.sourceName} (${body.length} bytes) -> ${put.status} ${putText.slice(0, 200)}`);
  check(put.status === 201 && JSON.parse(putText).count === 1, "the node took the batch: 201, count 1");
  // 2. the node signs and announces the batch as a dataset publication
  const sign = await fetch(`${admin}/api/v1/admin/dataset-updates/publish`, { method: "POST", body: JSON.stringify({ schema: LANE.schema, providerId: LANE.providerId, sourceName: LANE.sourceName, batchId: LANE.batchId }) });
  const signed = await sign.json();
  console.log(`dataset-updates/publish ${LANE.schema} -> ${sign.status} recordCount=${signed.recordCount} manifestCid=${signed.manifestCid}`);
  check(sign.status === 202 && signed.recordCount === 1, "the node signed the batch: 202, recordCount 1");
  // 3. read back, byte for byte the built file
  const records = await readBatch();
  const readback = frame(records);
  writeFileSync(path.join(work, "readback-rfl.sdn"), readback);
  check(records.length === 1 && Buffer.compare(Buffer.from(readback), body) === 0, `the read-back batch is the built ${LANE.file} byte for byte (${readback.length} bytes, sha256 ${sha256(readback)})`);

  // 4. the engine reads the node's record: every row's threshold at symbol rate = noise bandwidth (Es/N0 itself) and its Eb/N0
  const rfl = records[0];
  const at = (modulation, fraction, extra = {}) => {
    const [n, d] = fraction.split("/").map(Number);
    return CommsPlugin.modcodThreshold({ rfl, linkId: LINK_ID, modulation, codeRate: n / d, targetBlockErrorRate: STANDARD.qefPacketErrorRate, symbolRate: 1e6, bandwidth: 1e6, ...extra });
  };
  const rows = [];
  for (const [modulation, fraction, eta, esN0] of TABLE_13) {
    const r = at(modulation, fraction);
    const ebN0 = esN0 - 10 * Math.log10(eta);
    rows.push([`${modulation} ${fraction}`, r.thresholdSnrDb, r.requiredEbN0Db, r.spectralEfficiencyBpsHz]);
    check(r.modcodId === `${modulation} ${fraction}` && r.thresholdSnrDb === esN0 && r.requiredEsN0Db === esN0 && Math.abs(r.requiredEbN0Db - ebN0) < 1e-9 && r.spectralEfficiencyBpsHz === eta,
      `${modulation} ${fraction}: threshold ${r.thresholdSnrDb} dB (Es/N0 ${esN0}), Eb/N0 ${r.requiredEbN0Db.toFixed(4)} dB, eta ${r.spectralEfficiencyBpsHz}`);
  }
  writeFileSync(path.join(work, "thresholds.tsv"), `${["modcod", "thresholdSnrDb (Rs = B)", "requiredEbN0Db", "spectralEfficiencyBpsHz"].join("\t")}\n${rows.map((r) => r.join("\t")).join("\n")}\n`);
  const ladder = [["QPSK", "1/2"], ["8PSK", "3/4"], ["16APSK", "3/4"], ["32APSK", "3/4"]].map(([m, f]) => at(m, f).thresholdSnrDb);
  check(ladder.every((v, i) => i === 0 || v > ladder[i - 1]), `higher order, higher threshold: QPSK 1/2 ${ladder[0]} < 8PSK 3/4 ${ladder[1]} < 16APSK 3/4 ${ladder[2]} < 32APSK 3/4 ${ladder[3]} dB`);
  // The symbol rate below the noise bandwidth (roll-off 0.35: B = 1.35 Rs) lowers the SNR threshold by 10 log10(1/1.35).
  const rolled = at("8PSK", "3/4", { bandwidth: 1.35e6 });
  check(Math.abs(rolled.thresholdSnrDb - (7.91 + 10 * Math.log10(1 / 1.35))) < 1e-9, `8PSK 3/4 in 1.35 x the symbol rate: threshold ${rolled.thresholdSnrDb.toFixed(4)} dB`);
  // What the table does not hold is refused, nothing interpolated.
  check(/rejected its inputs|holds no single/u.test(refusal({ rfl, linkId: LINK_ID, modulation: "8PSK", codeRate: 0.5, targetBlockErrorRate: 1e-7, symbolRate: 1e6, bandwidth: 1e6 })), "8PSK 1/2 (not a DVB-S2 mode) is refused");
  check(/has no 16QAM rows/u.test(refusal({ rfl, linkId: LINK_ID, modulation: "16QAM", codeRate: 0.75, targetBlockErrorRate: 1e-7, symbolRate: 1e6, bandwidth: 1e6 })), "16QAM (not a DVB-S2 modulation) is refused");
  check(/rejected its inputs|holds no single/u.test(refusal({ rfl, linkId: LINK_ID, modulation: "QPSK", codeRate: 0.5, targetBlockErrorRate: 1e-5, symbolRate: 1e6, bandwidth: 1e6 })), "a target the table does not state (PER 1e-5) is refused");
  if (failures) throw new Error(`${failures} check(s) failed`);
  writeFileSync(path.join(work, "node.json"), JSON.stringify({ pid: child.pid, admin, peerId: info.peer_id, ws: `/ip4/127.0.0.1/tcp/${port.ws}/ws/p2p/${info.peer_id}`, lane: port.lane }, null, 1));
  console.log(`MODCOD-PROOF PASS: ${TABLE_13.length} rows read back from the node and through CommsPlugin.modcodThreshold`);
} catch (error) {
  failed = error;
  console.error(`MODCOD-PROOF FAIL: ${error.message}`);
} finally {
  if (keep && !failed) child.unref();
  else {
    child.kill("SIGTERM");
    await new Promise((r) => setTimeout(r, 3000));
  }
}
process.exit(failed ? 1 : 0);
