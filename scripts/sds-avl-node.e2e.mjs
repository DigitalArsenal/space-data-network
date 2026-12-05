// The node takes $AVL 1.191.1 (spacedatastandards.org 1.319.0: notice volume types and the NOTAM fields that the
// data-source/notam module emits): a SCRATCH node of its own (own throwaway key, loopback, parked bootstrap) is handed one
// NOTAM volume built with the published JavaScript bindings of the SDS release the node embeds, signs it into a dataset
// publication, and answers it over the query API byte for byte. Pattern: scripts/sds-agp-node.e2e.mjs.
//
//   SDS_PIN=<spacedatastandards.org package at the node's embedded release (lib/js, schema, and a resolvable flatbuffers)> \
//   SDN_NODE_BINARY=<node built from this checkout> node scripts/sds-avl-node.e2e.mjs <work dir under /Volumes/ramdisk>
//
// The record is a space-operations hazard area in the shape the module writes for an FAA domestic notice: a four-vertex
// counter-clockwise ring (implicitly closed), surface to unlimited, the notice verbatim in RAW_TEXT and public-domain
// provenance. No clock is read: same bytes every run.
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { createHash } from "node:crypto";
import { mkdirSync, openSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { createRequire } from "node:module";
import net from "node:net";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

const work = process.argv[2];
const { SDN_NODE_BINARY, SDS_PIN } = process.env;
if (!work || !SDN_NODE_BINARY || !SDS_PIN) throw new Error("Usage: SDS_PIN=<sds> SDN_NODE_BINARY=<node> sds-avl-node.e2e.mjs <work dir under /Volumes/ramdisk>");
if (!path.resolve(work).startsWith("/Volumes/ramdisk/")) throw new Error("the work dir must be under /Volumes/ramdisk");

const root = fileURLToPath(new URL("../", import.meta.url));
const sha256 = (bytes) => createHash("sha256").update(bytes).digest("hex");
let failures = 0;
const check = (ok, what) => {
  if (!ok) failures += 1;
  console.log(`${ok ? "PASS" : "FAIL"} ${what}`);
};

// 0. One SDS release on every side: the bindings that build the record, the node's Go module, and its embedded schemas.
const sdsVersion = JSON.parse(readFileSync(path.join(SDS_PIN, "package.json"), "utf8")).version;
const goPin = /github\.com\/DigitalArsenal\/spacedatastandards\.org\/lib\/go v(\S+)/.exec(readFileSync(path.join(root, "sdn-server/go.mod"), "utf8"))?.[1];
const embedded = JSON.parse(readFileSync(path.join(root, "sdn-server/internal/sds/search-schemas/manifest.json"), "utf8"));
check(sdsVersion === goPin && sdsVersion === embedded.sdsVersion, `one SDS release: bindings ${sdsVersion}, Go module ${goPin}, embedded schemas ${embedded.sdsVersion}`);
const idl = readFileSync(path.join(root, "sdn-server/internal/sds/schemas/AVL.fbs"));
check(Buffer.compare(idl, readFileSync(path.join(SDS_PIN, "schema/AVL/main.fbs"))) === 0 && /\/\/ Version: 1\.191\.1/u.test(idl.toString()) && typeof embedded.outputs["AVL.bfbs"] === "string",
  `the embedded AVL.fbs is the published $AVL 1.191.1 (sha256 ${sha256(idl)}) and has a search schema`);

const req = createRequire(path.join(SDS_PIN, "package.json"));
const fb = await import(pathToFileURL(req.resolve("flatbuffers")).href);
const lib = async (p) => import(pathToFileURL(path.join(SDS_PIN, "lib/js", p)).href);
const { AVL, AVLT } = await lib("AVL/AVL.js");
const { AVLProvenanceT } = await lib("AVL/AVLProvenance.js");
const { avlVolumeType } = await lib("AVL/avlVolumeType.js");
const { avlNotamType } = await lib("AVL/avlNotamType.js");
const { avlVerticalDatum } = await lib("AVL/avlVerticalDatum.js");
const { avlRingRole } = await lib("AVL/avlRingRole.js");
const { QRP, QRPT } = await lib("QRP/QRP.js");
const { qrpKind } = await lib("QRP/qrpKind.js");

const LANE = Object.freeze({ schema: "AVL.fbs", providerId: "sdn-e2e", sourceName: "avl-notam-volume", batchId: "avl-notam-volume-1" });
const AVL_ID = "notam:faa-domestic:6/4116:area-1";
const RAW_TEXT = "!FDC 6/4116 ZMA FL..AIRSPACE CAPE CANAVERAL FL..TEMPORARY FLIGHT RESTRICTIONS. PURSUANT TO 14 CFR SECTION 91.143, "
  + "FLIGHT LIMITATION IN THE PROXIMITY OF SPACE FLIGHT OPERATIONS, OPERATIONS BY FAA CERTIFICATED PILOTS OR U.S. REGISTERED "
  + "CIVIL AIRCRAFT ARE PROHIBITED WITHIN AN AREA DEFINED AS 2830N08050W TO 2830N08030W TO 2810N08030W TO 2810N08050W TO POINT OF "
  + "ORIGIN SFC-UNL. 2612061200-2612061600";
// Counter-clockwise on lon/lat (positive signed area), implicitly closed: one outer ring.
const LON = [-80.8333333333, -80.8333333333, -80.5, -80.5];
const LAT = [28.5, 28.1666666667, 28.1666666667, 28.5];

function recordBytes() {
  const record = Object.assign(new AVLT(), {
    ID: AVL_ID,
    NAME: "Space operations TFR, Cape Canaveral",
    VOLUME_TYPE: avlVolumeType.SPACE_OPERATIONS,
    COUNTRY_CODE: "US",
    FLOOR_VALUE: Number.NaN,
    FLOOR_DATUM: avlVerticalDatum.SURFACE,
    CEILING_VALUE: Number.NaN,
    CEILING_DATUM: avlVerticalDatum.UNLIMITED,
    EFFECTIVE_FROM: "2026-12-06T12:00:00Z",
    EFFECTIVE_TO: "2026-12-06T16:00:00Z",
    VERTEX_LONGITUDE_DEG: LON,
    VERTEX_LATITUDE_DEG: LAT,
    RING_OFFSETS: [0, LON.length],
    RING_POLYGON_INDEXES: [0],
    RING_ROLES: [avlRingRole.OUTER],
    POLYGON_COUNT: 1,
    ARC_DENSIFIED: false,
    DENSIFICATION_TOLERANCE_M: Number.NaN,
    SOURCE: Object.assign(new AVLProvenanceT(), {
      DATASET_ID: "faa-domestic",
      DATASET_NAME: "FAA domestic NOTAM (sdn e2e)",
      DATASET_EPOCH: "2026-12-05T00:00:00Z",
      RETRIEVED_AT: "2026-12-05T00:00:00Z",
      LICENSE: "Public Domain (17 U.S.C. 105)",
      ATTRIBUTION: "Federal Aviation Administration (FAA)",
      NATIVE_ID: "6/4116",
    }),
    NOTAM_ID: "6/4116",
    NOTAM_TYPE: avlNotamType.NEW,
    FIR: "KZMA",
    RAW_TEXT,
  });
  const builder = new fb.Builder(2048);
  AVL.finishAVLBuffer(builder, record.pack(builder));
  return builder.asUint8Array();
}
/** [u32 little-endian length][bare record] per record: the node's batch body. */
function frame(records) {
  const out = new Uint8Array(records.reduce((n, bytes) => n + 4 + bytes.length, 0));
  const view = new DataView(out.buffer);
  let at = 0;
  for (const bytes of records) {
    view.setUint32(at, bytes.length, true);
    out.set(bytes, at + 4);
    at += 4 + bytes.length;
  }
  return out;
}
const record = recordBytes();
const body = frame([record]);
check(AVL.bufferHasIdentifier(new fb.ByteBuffer(record)), `built one $AVL with the ${sdsVersion} bindings: ${record.length} bytes, sha256 ${sha256(record)}`);

rmSync(work, { recursive: true, force: true });
mkdirSync(path.join(work, "kubo"), { recursive: true });
const freePort = () => new Promise((ok, fail) => {
  const s = net.createServer();
  s.once("error", fail);
  s.listen(0, "127.0.0.1", () => { const { port } = s.address(); s.close(() => ok(port)); });
});
const port = { tcp: await freePort(), ws: await freePort(), admin: await freePort(), lane: await freePort(), kubo: await freePort(), gateway: await freePort() };
// An empty bootstrap list means the build's public defaults; a scratch node is parked on a closed loopback port instead.
const PARKED_BOOTSTRAP = "/ip4/127.0.0.1/tcp/9/p2p/16Uiu2HAmJLiU4PMyyJSRb1N2vrEP6TesdzVLZjGC9X56qLHb2khn";
const config = {
  mode: "full",
  network: { listen: [`/ip4/127.0.0.1/tcp/${port.tcp}`, `/ip4/127.0.0.1/tcp/${port.ws}/ws`], bootstrap: [PARKED_BOOTSTRAP], max_connections: 128, enable_relay: false, dht_server: false },
  storage: { path: path.join(work, "data"), max_size: "1GiB" },
  setup: { data_path: work },
  admin: { enabled: true, listen_addr: `127.0.0.1:${port.admin}`, require_auth: true, local_console: true, tls_enabled: false,
    ipfs_api_url: `http://127.0.0.1:${port.kubo}`, ipfs_gateway_url: `http://127.0.0.1:${port.gateway}` },
  asset_pins: { enabled: false, kubo_repo_path: path.join(work, "kubo") },
  peers: { enable_dht: false, enable_mdns: false, trusted_peers: [] },
  schemas: { validate: true, strict: false },
  publishing: { enabled: true, allowed_schemas: [], local_publish_addr: `127.0.0.1:${port.lane}`, max_record_bytes: 10 << 20 },
  ingest: { enabled: false, spacetrack_enabled: false, udl_enabled: false },
  flows: { enabled: false, storage_path: path.join(work, "flows"), services: [], mounts: [] },
  update: { enabled: false },
};
writeFileSync(path.join(work, "config.json"), JSON.stringify(config, null, 1));
const log = openSync(path.join(work, "sdn.log"), "a");
const child = spawn(SDN_NODE_BINARY, ["daemon", "--allow-multi-daemon", "--config", path.join(work, "config.json")], { cwd: work, stdio: ["ignore", log, log] });
console.log(`node pid ${child.pid}`);
const admin = `http://127.0.0.1:${port.admin}`;

const u32 = (bytes, at) => new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength).getUint32(at, true);
/** The batch's records, as the node's query API answers them: one $QRP Request in; runs of [$QRP Page][RECORD_COUNT record frames] out. */
async function readBatch() {
  const request = Object.assign(new QRPT(), { KIND: qrpKind.Request, SCHEMA_NAME: LANE.schema, PROVIDER_ID: LANE.providerId, SOURCE_NAME: LANE.sourceName, BATCH_ID: LANE.batchId, PAGE: 1, LIMIT: 100 });
  const b = new fb.Builder(256);
  b.finishSizePrefixed(request.pack(b), "$QRP");
  const answer = await fetch(`${admin}/api/v1/data/query`, { method: "POST", headers: { "Content-Type": "application/vnd.sdn.flatbuffers.stream" }, body: b.asUint8Array() });
  const raw = new Uint8Array(await answer.arrayBuffer());
  if (!answer.ok) throw new Error(`read back: HTTP ${answer.status} ${new TextDecoder().decode(raw).replace(/[^\x20-\x7e]/g, " ").slice(0, 300)}`);
  const records = [];
  for (let at = 0; at < raw.length; ) {
    const headerSize = u32(raw, at);
    const page = QRP.getRootAsQRP(new fb.ByteBuffer(raw.subarray(at + 4, at + 4 + headerSize)));
    at += 4 + headerSize;
    for (let i = 0; i < page.RECORD_COUNT(); i += 1) {
      const n = u32(raw, at);
      records.push(raw.subarray(at + 4, at + 4 + n));
      at += 4 + n;
    }
  }
  return records;
}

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

  // 1. the record, as a batch on its provider/source (the publisher's own loopback lane)
  const q = new URLSearchParams({ provider_id: LANE.providerId, source_name: LANE.sourceName, batch_id: LANE.batchId });
  const put = await fetch(`http://127.0.0.1:${port.lane}/api/v1/data/publish/batch/${LANE.schema}?${q}`, { method: "POST", headers: { "Content-Type": "application/vnd.sdn.flatbuffers.stream" }, body });
  const putText = await put.text();
  console.log(`publish.batch ${LANE.schema} ${LANE.sourceName} (${body.length} bytes) -> ${put.status} ${putText.slice(0, 400)}`);
  check(put.status === 201 && JSON.parse(putText).count === 1 && !/validation failed|unknown schema/u.test(putText), "the node took the batch: 201, count 1, no record refused");
  // 2. the node signs and announces the batch as a dataset publication
  const sign = await fetch(`${admin}/api/v1/admin/dataset-updates/publish`, { method: "POST", body: JSON.stringify({ schema: LANE.schema, providerId: LANE.providerId, sourceName: LANE.sourceName, batchId: LANE.batchId }) });
  const signedText = await sign.text();
  const signed = (() => { try { return JSON.parse(signedText); } catch { return {}; } })();
  console.log(`dataset-updates/publish ${LANE.schema} -> ${sign.status} recordCount=${signed.recordCount} manifestCid=${signed.manifestCid}${sign.status === 202 ? "" : ` ${signedText.slice(0, 300)}`}`);
  check(sign.status === 202 && signed.recordCount === 1 && typeof signed.manifestCid === "string" && signed.manifestCid.length > 0, "the node signed the batch as a dataset publication: 202, recordCount 1, a manifest CID");
  // 3. read back over the query API, byte for byte
  const records = await readBatch();
  const readback = frame(records);
  writeFileSync(path.join(work, "readback-avl.sdn"), readback);
  check(records.length === 1 && Buffer.compare(Buffer.from(readback), Buffer.from(body)) === 0, `the read-back batch is the posted one byte for byte (${readback.length} bytes, sha256 ${sha256(readback)}; posted sha256 ${sha256(body)})`);
  // 4. and it reads as the $AVL 1.191.1 NOTAM volume that was built
  if (records.length === 1) {
    const back = AVL.getRootAsAVL(new fb.ByteBuffer(records[0])).unpack();
    assert.equal(back.SOURCE.NATIVE_ID, "6/4116");
    check(back.ID === AVL_ID && back.VOLUME_TYPE === avlVolumeType.SPACE_OPERATIONS && back.NOTAM_ID === "6/4116" && back.NOTAM_TYPE === avlNotamType.NEW
      && back.FIR === "KZMA" && back.RAW_TEXT === RAW_TEXT && back.FLOOR_DATUM === avlVerticalDatum.SURFACE && back.CEILING_DATUM === avlVerticalDatum.UNLIMITED
      && back.VERTEX_LONGITUDE_DEG.every((v, i) => v === LON[i]) && back.VERTEX_LATITUDE_DEG.every((v, i) => v === LAT[i]) && back.RING_OFFSETS.join() === "0,4"
      && back.SOURCE.LICENSE === "Public Domain (17 U.S.C. 105)",
      `the read-back record decodes: ${back.ID}, VOLUME_TYPE ${avlVolumeType[back.VOLUME_TYPE]}, NOTAM ${back.NOTAM_ID} ${avlNotamType[back.NOTAM_TYPE]}, FIR ${back.FIR}, ${back.VERTEX_LONGITUDE_DEG.length} vertices, RAW_TEXT ${back.RAW_TEXT.length} chars`);
  }
  if (failures) throw new Error(`${failures} check(s) failed`);
  console.log("AVL-NODE-E2E PASS: one $AVL 1.191.1 NOTAM volume posted, signed as a dataset publication, read back byte for byte");
} catch (error) {
  failed = error;
  console.error(`AVL-NODE-E2E FAIL: ${error.message}`);
} finally {
  child.kill("SIGTERM");
  await new Promise((r) => setTimeout(r, 3000));
}
process.exit(failed ? 1 : 0);
