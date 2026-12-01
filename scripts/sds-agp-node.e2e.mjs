// The node takes $AGP (antenna gain pattern, in spacedatastandards.org since 1.313.0): a SCRATCH node of its own (own throwaway
// key, loopback, no bootstrap) is handed one small valid $AGP record built with the published JavaScript bindings of the SDS
// release the node embeds, signs it into a dataset publication, and answers it over the query API byte for byte.
// The pattern is deployment/dvb-s2-modcod/local-proof.mjs; the two writes are the same two calls a production publish makes.
//
//   SDS_PIN=<spacedatastandards.org package at the node's embedded release (lib/js, schema, and a resolvable flatbuffers)> \
//   SDN_NODE_BINARY=<node built from this checkout> node scripts/sds-agp-node.e2e.mjs <work dir under /Volumes/ramdisk>
//
// The record is a thin half-wave dipole along +Z in free space, from its closed form
// (directive gain 1.6409 [cos(pi/2 cos cone) / sin cone]^2), on a 7 x 4 grid. Its two signatures are 64 zero bytes, as the
// producing module (rf-nec-mom) leaves them: the node signs the dataset publication. No clock is read: same bytes every run.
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
if (!work || !SDN_NODE_BINARY || !SDS_PIN) throw new Error("Usage: SDS_PIN=<sds> SDN_NODE_BINARY=<node> sds-agp-node.e2e.mjs <work dir under /Volumes/ramdisk>");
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
const idl = readFileSync(path.join(root, "sdn-server/internal/sds/schemas/AGP.fbs"));
check(Buffer.compare(idl, readFileSync(path.join(SDS_PIN, "schema/AGP/main.fbs"))) === 0 && typeof embedded.outputs["AGP.bfbs"] === "string",
  `the embedded AGP.fbs is the published one (sha256 ${sha256(idl)}) and has a search schema`);

const req = createRequire(path.join(SDS_PIN, "package.json"));
const fb = await import(pathToFileURL(req.resolve("flatbuffers")).href);
const lib = async (p) => import(pathToFileURL(path.join(SDS_PIN, "lib/js", p)).href);
const { AGP, AGPT } = await lib("AGP/AGP.js");
const { AGPGridT } = await lib("AGP/AGPGrid.js");
const { agpGainKind } = await lib("AGP/agpGainKind.js");
const { agpGround } = await lib("AGP/agpGround.js");
const { RFLProvenanceT } = await lib("AGP/RFLProvenance.js");
const { rflMethod } = await lib("AGP/rflMethod.js");
const { QRP, QRPT } = await lib("QRP/QRP.js");
const { qrpKind } = await lib("QRP/qrpKind.js");

const LANE = Object.freeze({ schema: "AGP.fbs", providerId: "sdn-e2e", sourceName: "agp-half-wave-dipole", batchId: "agp-half-wave-dipole-1" });
const AGP_ID = "e2e-half-wave-dipole-free-space";
const FREQUENCY_MHZ = 145.8;
const NO_FIELD_DBI = -999.99; // the schema's floor where a direction has no field
const CONE = [0, 30, 60, 90, 120, 150, 180];
const CLOCK = [0, 90, 180, 270];
const dipoleDbi = (coneDeg) => {
  const s = Math.sin((coneDeg * Math.PI) / 180);
  if (Math.abs(s) < 1e-12) return NO_FIELD_DBI;
  const f = Math.cos((Math.PI / 2) * Math.cos((coneDeg * Math.PI) / 180)) / s;
  return 10 * Math.log10(1.6409 * f * f);
};
const TOTAL = CONE.flatMap((cone) => CLOCK.map(() => dipoleDbi(cone))); // row-major by cone angle

function recordBytes() {
  const grid = Object.assign(new AGPGridT(), {
    FREQUENCY_MHZ,
    CONE_ANGLES_DEG: CONE,
    CLOCK_ANGLES_DEG: CLOCK,
    GAIN_KIND: agpGainKind.DIRECTIVE,
    TOTAL_GAIN_DBI: TOTAL,
    PEAK_GAIN_DBI: dipoleDbi(90),
    PEAK_CONE_DEG: 90,
    PEAK_CLOCK_DEG: 0,
  });
  const record = Object.assign(new AGPT(), {
    AGP_ID,
    NAME: "Thin half-wave dipole in free space (closed form)",
    FRAME_DESCRIPTION: "+Z along the dipole wire; +X any direction square to the wire (the pattern is the same at every clock angle).",
    SOLVER: "closed form: far field of a thin half-wave dipole with a sinusoidal current",
    GEOMETRY_REFERENCE: "directive gain 1.6409 [cos(pi/2 cos cone) / sin cone]^2",
    GROUND: agpGround.FREE_SPACE,
    COMPUTED_AT: 1764547200000n, // fixed: the record is the same bytes on every run
    PRODUCER_ID: "sdn-e2e",
    GRIDS: [grid],
    PROVENANCE: Object.assign(new RFLProvenanceT(), {
      METHOD: rflMethod.MODELED,
      SOURCE: "closed form, no solver run: scripts/sds-agp-node.e2e.mjs",
      CITATION: "C. A. Balanis, Antenna Theory: Analysis and Design, the half-wavelength dipole (directivity 1.643)",
    }),
    SIGNATURE: new Array(64).fill(0),
    CANONICAL_JSON_SIGNATURE: new Array(64).fill(0),
  });
  const builder = new fb.Builder(2048);
  AGP.finishAGPBuffer(builder, record.pack(builder));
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
check(AGP.bufferHasIdentifier(new fb.ByteBuffer(record)), `built one $AGP with the ${sdsVersion} bindings: ${record.length} bytes, sha256 ${sha256(record)}`);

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
  // Production (host-01) validates, and runs with allowed_schemas [] (every schema) and max_record_bytes 10 MiB.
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
  // A node without $AGP answers 201 too, with "validation failed: unknown schema: AGP.fbs" on the record and nothing stored.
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
  writeFileSync(path.join(work, "readback-agp.sdn"), readback);
  check(records.length === 1 && Buffer.compare(Buffer.from(readback), Buffer.from(body)) === 0, `the read-back batch is the posted one byte for byte (${readback.length} bytes, sha256 ${sha256(readback)}; posted sha256 ${sha256(body)})`);
  // 4. and it reads as the $AGP that was built
  if (records.length === 1) {
    const back = AGP.getRootAsAGP(new fb.ByteBuffer(records[0])).unpack();
    assert.equal(back.GRIDS.length, 1);
    const grid = back.GRIDS[0];
    check(back.AGP_ID === AGP_ID && back.GROUND === agpGround.FREE_SPACE && grid.FREQUENCY_MHZ === FREQUENCY_MHZ && grid.TOTAL_GAIN_DBI.length === CONE.length * CLOCK.length
      && grid.TOTAL_GAIN_DBI.every((v, i) => v === TOTAL[i]) && Math.abs(grid.PEAK_GAIN_DBI - 2.1508) < 1e-3 && grid.TOTAL_GAIN_DBI[0] === NO_FIELD_DBI,
      `the read-back record decodes: ${back.AGP_ID}, ${grid.FREQUENCY_MHZ} MHz, ${grid.TOTAL_GAIN_DBI.length} gains, peak ${grid.PEAK_GAIN_DBI.toFixed(4)} dBi at cone ${grid.PEAK_CONE_DEG}`);
  }
  if (failures) throw new Error(`${failures} check(s) failed`);
  console.log("AGP-NODE-E2E PASS: one $AGP posted, signed as a dataset publication, read back byte for byte");
} catch (error) {
  failed = error;
  console.error(`AGP-NODE-E2E FAIL: ${error.message}`);
} finally {
  child.kill("SIGTERM");
  await new Promise((r) => setTimeout(r, 3000));
}
process.exit(failed ? 1 : 0);
