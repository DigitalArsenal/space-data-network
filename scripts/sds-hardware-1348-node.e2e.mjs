#!/usr/bin/env node
// SDS 1.348.0 spacecraft hardware node E2E (stack #3029 / #2992): verifies a scratch native SDN node built from this
// checkout embeds $SPC, $SUE and $CAR (wide ordinals 336, 337, 335) with their search schemas, stores a record of each
// through the publish lane (provider and source spacecraft-hardware, the lane the hardware catalog uses), signs each as a
// dataset publication, and answers each byte-for-byte over the $QRP query API.
//
// Standalone:
//   SDS_PIN=<spacedatastandards.org@1.348.0 package> node scripts/sds-hardware-1348-node.e2e.mjs
// Explicit binary and work directory:
//   SDS_PIN=... SDN_NODE_BINARY=<spacedatanetwork> node scripts/sds-hardware-1348-node.e2e.mjs /tmp/sdn-1348-e2e/work
import assert from "node:assert/strict";
import { execFileSync, spawn } from "node:child_process";
import { createHash } from "node:crypto";
import { existsSync, mkdirSync, mkdtempSync, openSync, readdirSync, readFileSync, writeFileSync } from "node:fs";
import { createRequire } from "node:module";
import net from "node:net";
import os from "node:os";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

const root = fileURLToPath(new URL("../", import.meta.url));
const work = process.argv[2] || mkdtempSync(path.join(os.tmpdir(), "sdn-hardware-1348-e2e-"));
const SDS_PIN = process.env.SDS_PIN || path.join(root, "sdn-js/node_modules/spacedatastandards.org");

const sha256 = (bytes) => createHash("sha256").update(bytes).digest("hex");
let failures = 0;
const check = (ok, what) => {
  if (!ok) failures += 1;
  console.log(`${ok ? "PASS" : "FAIL"} ${what}`);
};

function resolvePatchedWasmedgeDir() {
  if (process.env.WASMEDGE_DIR && existsSync(path.join(process.env.WASMEDGE_DIR, "include/wasmedge/wasmedge.h"))) {
    return process.env.WASMEDGE_DIR;
  }
  const base = path.join(os.homedir(), ".sdn-wasmedge-static-macos-patched");
  if (!existsSync(base)) throw new Error(`WASMEDGE_DIR not set and ${base} does not exist`);
  const patchFile = readFileSync(path.join(root, "sdn-server/internal/wasmrt/patch_series.go"), "utf8");
  const series = /WasmEdge_SDNPatchSeries[0-9]+/.exec(patchFile)?.[0];
  const candidates = readdirSync(base, { withFileTypes: true })
    .filter((entry) => entry.isDirectory() && entry.name.startsWith("work-"))
    .map((entry) => path.join(base, entry.name, "prefix"))
    .sort()
    .reverse();
  candidates.push(path.join(base, "prefix"));
  for (const candidate of candidates) {
    const lib = path.join(candidate, "lib/libwasmedge.a");
    if (!existsSync(path.join(candidate, "link.flags")) || !existsSync(lib)) continue;
    if (!series) return candidate;
    try {
      const symbols = execFileSync("nm", ["-g", lib], { encoding: "utf8", maxBuffer: 64 << 20 });
      if (new RegExp(`_*${series}\\b`).test(symbols)) return candidate;
    } catch {
      /* try next candidate */
    }
  }
  throw new Error(`No static WasmEdge prefix under ${base} carries ${series || "required symbols"}`);
}

function resolveOrBuildNodeBinary(workDir) {
  if (process.env.SDN_NODE_BINARY) {
    assert(existsSync(process.env.SDN_NODE_BINARY), `SDN_NODE_BINARY missing: ${process.env.SDN_NODE_BINARY}`);
    return process.env.SDN_NODE_BINARY;
  }
  const out = path.join(workDir, "spacedatanetwork");
  const env = { ...process.env, WASMEDGE_DIR: resolvePatchedWasmedgeDir() };
  for (const k of ["LIBRARY_PATH", "CPATH", "CGO_CFLAGS", "CGO_LDFLAGS", "WASMEDGE_LIB_DIR"]) delete env[k];
  execFileSync(path.join(root, "scripts/go-with-wasmedge.sh"), ["build", "-o", out, "./cmd/spacedatanetwork"], {
    cwd: path.join(root, "sdn-server"),
    env,
    stdio: "inherit",
  });
  return out;
}

// One release, in the bindings, the Go module and the embedded search schemas.
const sdsVersion = JSON.parse(readFileSync(path.join(SDS_PIN, "package.json"), "utf8")).version.split("+")[0];
const goPin = /github\.com\/DigitalArsenal\/spacedatastandards\.org\/lib\/go v(\S+)/.exec(
  readFileSync(path.join(root, "sdn-server/go.mod"), "utf8"),
)?.[1];
const embedded = JSON.parse(readFileSync(path.join(root, "sdn-server/internal/sds/search-schemas/manifest.json"), "utf8"));
const embeddedSchemaSet = new Set(
  readdirSync(path.join(root, "sdn-server/internal/sds/schemas"))
    .filter((f) => f.endsWith(".fbs"))
    .map((f) => f.slice(0, -4)),
);
const publishedSchemas = readdirSync(path.join(SDS_PIN, "schema"), { withFileTypes: true })
  .filter((d) => d.isDirectory())
  .map((d) => d.name);
const missingPublished = publishedSchemas.filter((name) => !embeddedSchemaSet.has(name));
check(
  sdsVersion === goPin && sdsVersion === embedded.sdsVersion && sdsVersion === "1.348.0" && missingPublished.length === 0,
  `one SDS 1.348.0 release (${publishedSchemas.length} published schemas, none missing from the ${embeddedSchemaSet.size} embedded): bindings ${sdsVersion}, Go module ${goPin}, search manifest ${embedded.sdsVersion}`,
);

const recSchema = readFileSync(path.join(root, "sdn-server/internal/sds/schemas/REC.fbs"), "utf8");
for (const [code, ordinal] of [["CAR", 335], ["SPC", 336], ["SUE", 337]]) {
  check(new RegExp(`\\b${code}\\s*=\\s*${ordinal}\\b`).test(recSchema), `REC.fbs registers $${code} wide ordinal ${ordinal}`);
  const idl = readFileSync(path.join(root, `sdn-server/internal/sds/schemas/${code}.fbs`));
  check(
    Buffer.compare(idl, readFileSync(path.join(SDS_PIN, `schema/${code}/main.fbs`))) === 0 &&
      typeof embedded.outputs[`${code}.bfbs`] === "string",
    `embedded ${code}.fbs matches ${sdsVersion} and has search schema ${code}.bfbs`,
  );
}

const req = createRequire(path.join(SDS_PIN, "package.json"));
const fb = await import(pathToFileURL(req.resolve("flatbuffers")).href);
const lib = async (p) => import(pathToFileURL(path.join(SDS_PIN, "lib/js", p)).href);

const { SPC, SPCT } = await lib("SPC/SPC.js");
const { SPCMassT } = await lib("SPC/SPCMass.js");
const { SPCPowerT } = await lib("SPC/SPCPower.js");
const { SPCInterfaceT } = await lib("SPC/SPCInterface.js");
const { SPCSourceT } = await lib("SPC/SPCSource.js");
const { spcProductKind } = await lib("SPC/spcProductKind.js");
const { spcProductRole } = await lib("SPC/spcProductRole.js");
const { spcPowerBasis } = await lib("SPC/spcPowerBasis.js");
const { spcCircuitKind } = await lib("SPC/spcCircuitKind.js");
const { SUE, SUET } = await lib("SUE/SUE.js");
const { CAR, CART } = await lib("CAR/CAR.js");
const { CAREvidenceT } = await lib("CAR/CAREvidence.js");
const { carKind } = await lib("CAR/carKind.js");
const { QRP, QRPT } = await lib("QRP/QRP.js");
const { qrpKind } = await lib("QRP/qrpKind.js");

function buildSpcBytes() {
  const rec = Object.assign(new SPCT(), {
    ID: "hardware-e2e-bus-6u",
    KIND: spcProductKind.BUS,
    ROLE: spcProductRole.PRODUCT,
    CATEGORY: "platform",
    MAKER: "Example Maker",
    MODEL: "E2E-6U",
    URL: "https://example.invalid/e2e-6u",
    RETRIEVED_UTC: "2026-12-15T06:00:00.000Z",
    SOURCES: [Object.assign(new SPCSourceT(), { URL: "https://example.invalid/e2e-6u/spec", RETRIEVED_AT: "2026-12-15T06:00:01.000Z", FIELDS: ["MAKER"] })],
    MASS: Object.assign(new SPCMassT(), { DRY_KG: 8.25, CAPACITY_KG: 4 }),
    POWER: Object.assign(new SPCPowerT(), { POWER_BASIS: spcPowerBasis.AVERAGE, AVERAGE_W: 30.5, GENERATION_W: 70 }),
    INTERFACE: Object.assign(new SPCInterfaceT(), { VOLTAGE_KIND: spcCircuitKind.LOAD_INPUT, RAILS_V: [3.3, 5, 12], INTERFACES: ["CAN", "UART"] }),
  });
  const b = new fb.Builder(2048);
  SPC.finishSPCBuffer(b, rec.pack(b));
  return b.asUint8Array();
}

function buildSueBytes() {
  const rec = Object.assign(new SUET(), {
    SUPPLIER: "Example Maker", COUNTRY: "Nowhere", CATEGORY: "Spacecraft", OFFERING: "E2E-6U bus", STATUS: "Manufacturer",
    URL: "https://example.invalid/e2e-6u", RETRIEVED_UTC: "2026-12-15T06:00:00Z", PRODUCT_IDS: ["hardware-e2e-bus-6u"],
  });
  const b = new fb.Builder(512);
  SUE.finishSUEBuffer(b, rec.pack(b));
  return b.asUint8Array();
}

function buildCarBytes() {
  const rec = Object.assign(new CART(), {
    ID: "hardware-e2e-balloon", KIND: carKind.BALLOON, CATEGORY: "Atmospheric research", PROVIDER: "Example Maker", MODEL: "E2E-Balloon",
    DIAMETER_M: 120.5, PAYLOAD_LIMIT_KG: 1500,
    EVIDENCE: [Object.assign(new CAREvidenceT(), { URL: "https://example.invalid/balloon", RETRIEVED_UTC: "2026-12-15T06:00:00Z", LOCATOR: "p. 2", ACCESS: "web" })],
  });
  const b = new fb.Builder(512);
  CAR.finishCARBuffer(b, rec.pack(b));
  return b.asUint8Array();
}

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

const spcRecord = buildSpcBytes();
const sueRecord = buildSueBytes();
const carRecord = buildCarBytes();
check(SPC.bufferHasIdentifier(new fb.ByteBuffer(spcRecord)), `built $SPC (${spcRecord.length} B)`);
check(SUE.bufferHasIdentifier(new fb.ByteBuffer(sueRecord)), `built $SUE (${sueRecord.length} B)`);
check(CAR.bufferHasIdentifier(new fb.ByteBuffer(carRecord)), `built $CAR (${carRecord.length} B)`);

mkdirSync(path.join(work, "kubo"), { recursive: true });
const nodeBinary = resolveOrBuildNodeBinary(work);

const freePort = () =>
  new Promise((ok, fail) => {
    const s = net.createServer();
    s.once("error", fail);
    s.listen(0, "127.0.0.1", () => {
      const { port } = s.address();
      s.close(() => ok(port));
    });
  });
const port = {
  tcp: await freePort(),
  ws: await freePort(),
  admin: await freePort(),
  lane: await freePort(),
  kubo: await freePort(),
  gateway: await freePort(),
};
const PARKED_BOOTSTRAP = "/ip4/127.0.0.1/tcp/9/p2p/16Uiu2HAmJLiU4PMyyJSRb1N2vrEP6TesdzVLZjGC9X56qLHb2khn";
const config = {
  mode: "full",
  network: {
    listen: [`/ip4/127.0.0.1/tcp/${port.tcp}`, `/ip4/127.0.0.1/tcp/${port.ws}/ws`],
    bootstrap: [PARKED_BOOTSTRAP],
    max_connections: 128,
    enable_relay: false,
    dht_server: false,
  },
  storage: { path: path.join(work, "data"), max_size: "1GiB" },
  setup: { data_path: work },
  admin: {
    enabled: true,
    listen_addr: `127.0.0.1:${port.admin}`,
    require_auth: true,
    local_console: true,
    tls_enabled: false,
    ipfs_api_url: `http://127.0.0.1:${port.kubo}`,
    ipfs_gateway_url: `http://127.0.0.1:${port.gateway}`,
  },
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
const child = spawn(nodeBinary, ["daemon", "--allow-multi-daemon", "--config", path.join(work, "config.json")], {
  cwd: work,
  stdio: ["ignore", log, log],
});
const admin = `http://127.0.0.1:${port.admin}`;
const u32 = (bytes, at) => new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength).getUint32(at, true);

async function roundTripLane(lane, recordBytes) {
  const body = frame([recordBytes]);
  const q = new URLSearchParams({ provider_id: lane.providerId, source_name: lane.sourceName, batch_id: lane.batchId });
  const put = await fetch(`http://127.0.0.1:${port.lane}/api/v1/data/publish/batch/${lane.schema}?${q}`, {
    method: "POST",
    headers: { "Content-Type": "application/vnd.sdn.flatbuffers.stream" },
    body,
  });
  const putText = await put.text();
  check(put.status === 201 && JSON.parse(putText).count === 1, `publish ${lane.schema}: 201 count=1 (${putText.slice(0, 120)})`);

  const sign = await fetch(`${admin}/api/v1/admin/dataset-updates/publish`, { method: "POST", body: JSON.stringify(lane) });
  const signed = await sign.json().catch(() => ({}));
  check(sign.status === 202 && signed.recordCount === 1 && Boolean(signed.manifestCid), `sign ${lane.schema}: manifest ${signed.manifestCid}`);

  const request = Object.assign(new QRPT(), {
    KIND: qrpKind.Request, SCHEMA_NAME: lane.schema, PROVIDER_ID: lane.providerId, SOURCE_NAME: lane.sourceName,
    BATCH_ID: lane.batchId, PAGE: 1, LIMIT: 100,
  });
  const b = new fb.Builder(256);
  b.finishSizePrefixed(request.pack(b), "$QRP");
  const answer = await fetch(`${admin}/api/v1/data/query`, {
    method: "POST",
    headers: { "Content-Type": "application/vnd.sdn.flatbuffers.stream" },
    body: b.asUint8Array(),
  });
  const raw = new Uint8Array(await answer.arrayBuffer());
  assert(answer.ok, `query ${lane.schema} HTTP ${answer.status}`);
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
  const readback = frame(records);
  check(
    records.length === 1 && Buffer.compare(Buffer.from(readback), Buffer.from(body)) === 0,
    `${lane.schema} byte-for-byte readback matches posted batch (${readback.length} B, sha256 ${sha256(readback)})`,
  );
  return records[0];
}

let failed = null;
try {
  for (const t0 = Date.now(); ; ) {
    try {
      const r = await fetch(`${admin}/api/node/info`);
      if (r.ok) break;
    } catch {
      /* starting */
    }
    if (child.exitCode !== null) throw new Error(`node exited (${child.exitCode}); see ${work}/sdn.log`);
    if (Date.now() - t0 > 240_000) throw new Error("node start timeout");
    await new Promise((r) => setTimeout(r, 500));
  }

  const lane = (schema) => ({ schema, providerId: "spacecraft-hardware", sourceName: "spacecraft-hardware", batchId: "hardware-e2e-1" });
  const spcBack = SPC.getRootAsSPC(new fb.ByteBuffer(await roundTripLane(lane("SPC.fbs"), spcRecord))).unpack();
  assert.equal(spcBack.ID, "hardware-e2e-bus-6u");
  assert.equal(spcBack.KIND, spcProductKind.BUS);
  assert.equal(spcBack.MASS.DRY_KG, 8.25);
  assert.ok(Number.isNaN(spcBack.MASS.MASS_KG), "an unset mass is NaN, never zero");
  assert.equal(spcBack.POWER.POWER_BASIS, spcPowerBasis.AVERAGE);
  assert.deepEqual(spcBack.INTERFACE.RAILS_V, [3.3, 5, 12]);
  assert.deepEqual(spcBack.INTERFACE.INTERFACES, ["CAN", "UART"]);
  assert.deepEqual(spcBack.SOURCES.map((s) => [s.URL, s.RETRIEVED_AT, s.FIELDS]), [["https://example.invalid/e2e-6u/spec", "2026-12-15T06:00:01.000Z", ["MAKER"]]]);

  const sueBack = SUE.getRootAsSUE(new fb.ByteBuffer(await roundTripLane(lane("SUE.fbs"), sueRecord))).unpack();
  assert.equal(sueBack.SUPPLIER, "Example Maker");
  assert.deepEqual(sueBack.PRODUCT_IDS, ["hardware-e2e-bus-6u"]);

  const carBack = CAR.getRootAsCAR(new fb.ByteBuffer(await roundTripLane(lane("CAR.fbs"), carRecord))).unpack();
  assert.equal(carBack.KIND, carKind.BALLOON);
  assert.equal(carBack.DIAMETER_M, 120.5);
  assert.deepEqual(carBack.EVIDENCE.map((e) => [e.URL, e.LOCATOR, e.ACCESS]), [["https://example.invalid/balloon", "p. 2", "web"]]);

  if (failures) throw new Error(`${failures} check(s) failed`);
  console.log("HARDWARE-1348-NODE-E2E PASS: $SPC, $SUE and $CAR stored through the publish lane, signed, and read back byte-for-byte");
} catch (error) {
  failed = error;
  console.error(`HARDWARE-1348-NODE-E2E FAIL: ${error.message}`);
} finally {
  if (child.exitCode === null) {
    child.kill("SIGTERM");
    for (let i = 0; i < 40 && child.exitCode === null; i += 1) {
      await new Promise((r) => setTimeout(r, 250));
    }
    if (child.exitCode === null) child.kill("SIGKILL");
  }
}
process.exit(failed ? 1 : 0);
