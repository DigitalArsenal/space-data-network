#!/usr/bin/env node
// SDS 1.338.0 DSN Now node E2E (stack #2301): verifies a scratch native SDN node
// built from this checkout embeds all 332 published SDS 1.338.0 schemas, and
// that the fields 1.338.0 added for NASA's Deep Space Network
// ($SEN ACTIVITY/AZIMUTH_DEG/ELEVATION_DEG/WIND_SPEED_KMH/IS_MSPA/IS_ARRAYED/IS_DDOR,
// $LKS SIGNAL_TYPE*/FREQUENCY*_HZ/TRANSMIT_POWER1_TO2_KW/RECEIVED_POWER2_TO1_DBM,
// $GST ANTENNA_TYPE/ANTENNA_DIAMETER_M, $CAT CATALOG_SHORT_NAME) survive the
// node: records built with the published 1.338.0 JS bindings are ingested on
// the dsn-now lanes, signed as dataset publications, answered byte-for-byte
// over the $QRP query API, and the new $LKS fields are typed SQL columns.
//
// Standalone:
//   node scripts/sds-dsn-1338-node.e2e.mjs
// Explicit binary/pin/workdir:
//   SDS_PIN=<spacedatastandards.org@1.338.0> SDN_NODE_BINARY=<spacedatanetwork> \
//     node scripts/sds-dsn-1338-node.e2e.mjs /tmp/sdn-1338-e2e/work
import assert from "node:assert/strict";
import { execFileSync, spawn } from "node:child_process";
import { createHash } from "node:crypto";
import { existsSync, mkdirSync, mkdtempSync, openSync, readdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { createRequire } from "node:module";
import net from "node:net";
import os from "node:os";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

const root = fileURLToPath(new URL("../", import.meta.url));
const explicitWork = process.argv[2];
const ownWork = !explicitWork;
const work = explicitWork || mkdtempSync(path.join(os.tmpdir(), "sdn-dsn-1338-e2e-"));
const SDS_PIN = process.env.SDS_PIN || path.join(root, "sdn-js/node_modules/spacedatastandards.org");
const SDS = "1.338.0";
const PUBLISHED = 332;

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

// 1. One SDS release across bindings, Go module, embedded IDL and search schemas.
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
  sdsVersion === SDS && goPin === SDS && embedded.sdsVersion === SDS && publishedSchemas.length === PUBLISHED && missingPublished.length === 0,
  `one SDS ${SDS} release (${publishedSchemas.length} published schemas embedded, ${embeddedSchemaSet.size} total .fbs): bindings ${sdsVersion}, Go module ${goPin}, embedded search manifest ${embedded.sdsVersion}`,
);

const NEW_FIELDS = {
  SEN: ["ACTIVITY", "AZIMUTH_DEG", "ELEVATION_DEG", "WIND_SPEED_KMH", "IS_MSPA", "IS_ARRAYED", "IS_DDOR"],
  LKS: ["SIGNAL_TYPE1_TO2", "SIGNAL_TYPE2_TO1", "FREQUENCY1_TO2_HZ", "FREQUENCY2_TO1_HZ", "TRANSMIT_POWER1_TO2_KW", "RECEIVED_POWER2_TO1_DBM"],
  GST: ["ANTENNA_TYPE", "ANTENNA_DIAMETER_M"],
  CAT: ["CATALOG_SHORT_NAME"],
  TDM: [],
  SIT: [],
};
for (const [code, fields] of Object.entries(NEW_FIELDS)) {
  const idl = readFileSync(path.join(root, `sdn-server/internal/sds/schemas/${code}.fbs`));
  const text = idl.toString("utf8");
  const declared = fields.filter((f) => new RegExp(`^\\s*${f}\\s*:`, "m").test(text));
  check(
    Buffer.compare(idl, readFileSync(path.join(SDS_PIN, `schema/${code}/main.fbs`))) === 0 &&
      typeof embedded.outputs[`${code}.bfbs`] === "string" &&
      declared.length === fields.length,
    `embedded ${code}.fbs matches ${sdsVersion}, has search schema ${code}.bfbs${fields.length ? ` and declares ${declared.length}/${fields.length} DSN fields` : ""}`,
  );
}

const req = createRequire(path.join(SDS_PIN, "package.json"));
const fb = await import(pathToFileURL(req.resolve("flatbuffers")).href);
const lib = async (p) => import(pathToFileURL(path.join(SDS_PIN, "lib/js", p)).href);

const { SEN, SENT } = await lib("SEN/SEN.js");
const { sensorStatus } = await lib("SEN/sensorStatus.js");
const { LKS, LKST } = await lib("LKS/LKS.js");
const { linkCategory } = await lib("LKS/linkCategory.js");
const { linkCondition } = await lib("LKS/linkCondition.js");
const { linkSignalContent } = await lib("LKS/linkSignalContent.js");
const { GST, GSTT } = await lib("GST/GST.js");
const { gstNetwork } = await lib("GST/gstNetwork.js");
const { gstFrameRealization } = await lib("GST/gstFrameRealization.js");
const { gstAntennaAxisType } = await lib("GST/gstAntennaAxisType.js");
const { CAT, CATT } = await lib("CAT/CAT.js");
const { QRP, QRPT } = await lib("QRP/QRP.js");
const { qrpKind } = await lib("QRP/qrpKind.js");
const { qrpValueKind } = await lib("QRP/qrpValueKind.js");

// The values are DSN Now's 2026-12-14T17:29:53Z snapshot (DSS35 receiving MRO's
// 3 Mb/s X-band downlink at -120 dBm; DSS43 sending Juno 18 kW) and DSS-43's row
// of DSN 810-005 module 301 Rev. P, Table 2.
const finish = (Type, name, object) => {
  const b = new fb.Builder(1024);
  Type[`finish${name}Buffer`](b, object.pack(b));
  return b.asUint8Array();
};
const senRecord = finish(SEN, "SEN", Object.assign(new SENT(), {
  ID: "DSS-35",
  NAME: "DSS 35",
  TYPE: "34M",
  STATUS: sensorStatus.OPERATIONAL,
  SITE_ID: "cdscc",
  LATITUDE: -35.39579,
  LONGITUDE: 148.98145,
  ALTITUDE: 694.9,
  STATUS_TIME: "2026-12-14T17:29:53.000Z",
  ACTIVITY: "Spacecraft Telemetry, Tracking, and Command",
  AZIMUTH_DEG: 31,
  ELEVATION_DEG: 38,
  WIND_SPEED_KMH: 0,
  IS_MSPA: true,
  IS_ARRAYED: false,
  IS_DDOR: false,
}));
const lksDown = finish(LKS, "LKS", Object.assign(new LKST(), {
  ID: "DSS-35:MRO:down:1",
  LINK_NAME: "DSS-35:MRO:down:1",
  ID_ON_ORBIT2: "-74",
  LINK_TYPE: linkCategory.DOWNLINK,
  LINK_STATE: linkCondition.ESTABLISHED,
  BAND: "X",
  END_POINT1_NAME: "DSS-35",
  END_POINT2_NAME: "MRO",
  DATA_RATE1_TO2: Number.NaN,
  DATA_RATE2_TO1: 3,
  SIGNAL_TYPE2_TO1: linkSignalContent.DATA,
  RECEIVED_POWER2_TO1_DBM: -120,
}));
const lksUp = finish(LKS, "LKS", Object.assign(new LKST(), {
  ID: "DSS-43:JNO:up:1",
  LINK_NAME: "DSS-43:JNO:up:1",
  ID_ON_ORBIT2: "-61",
  LINK_TYPE: linkCategory.UPLINK,
  LINK_STATE: linkCondition.ESTABLISHED,
  BAND: "X",
  END_POINT1_NAME: "DSS-43",
  END_POINT2_NAME: "JNO",
  DATA_RATE1_TO2: 0,
  DATA_RATE2_TO1: Number.NaN,
  SIGNAL_TYPE1_TO2: linkSignalContent.DATA,
  TRANSMIT_POWER1_TO2_KW: 18,
  FREQUENCY1_TO2_HZ: 7.1534e9,
}));
const gstRecord = finish(GST, "GST", Object.assign(new GSTT(), {
  STATION_ID: "DSS-43",
  NAME: "DSS 43",
  NETWORK: gstNetwork.DSN,
  FRAME_REALIZATION: gstFrameRealization.ITRF93,
  REFERENCE_EPOCH: "2003-01-11",
  POSITION_X: -4460894.917,
  POSITION_Y: 2682361.507,
  POSITION_Z: -3674748.152,
  ANTENNA_AXIS_TYPE: gstAntennaAxisType.AZ_EL,
  ANTENNA_TYPE: "70M",
  ANTENNA_DIAMETER_M: 70,
}));
const catRecord = finish(CAT, "CAT", Object.assign(new CATT(), {
  OBJECT_NAME: "Mars Reconnaissance Orbiter",
  CATALOG_URI: "urn:nasa-jpl:dsn-now:spacecraft-id",
  CATALOG_OBJECT_ID: "-74",
  CATALOG_SHORT_NAME: "MRO",
}));
for (const [code, Type, bytes] of [["SEN", SEN, senRecord], ["LKS", LKS, lksDown], ["GST", GST, gstRecord], ["CAT", CAT, catRecord]]) {
  check(Type.bufferHasIdentifier(new fb.ByteBuffer(bytes)), `built $${code} (${bytes.length} B)`);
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

if (!ownWork) rmSync(work, { recursive: true, force: true });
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

async function qrp(request) {
  const b = new fb.Builder(256);
  b.finishSizePrefixed(Object.assign(new QRPT(), request).pack(b), "$QRP");
  return b.asUint8Array();
}

// 2-3. Ingest on the dsn-now lane, sign as a dataset publication, read back over $QRP.
async function roundTripLane(lane, records) {
  const body = frame(records);
  const q = new URLSearchParams({ provider_id: lane.providerId, source_name: lane.sourceName, batch_id: lane.batchId });
  const put = await fetch(`http://127.0.0.1:${port.lane}/api/v1/data/publish/batch/${lane.schema}?${q}`, {
    method: "POST",
    headers: { "Content-Type": "application/vnd.sdn.flatbuffers.stream" },
    body,
  });
  const putText = await put.text();
  check(put.status === 201 && JSON.parse(putText).count === records.length,
    `publish ${lane.schema} on ${lane.providerId}/${lane.sourceName}: 201 count=${records.length} (${putText.slice(0, 120)})`);

  const sign = await fetch(`${admin}/api/v1/admin/dataset-updates/publish`, { method: "POST", body: JSON.stringify(lane) });
  const signed = await sign.json().catch(() => ({}));
  check(sign.status === 202 && signed.recordCount === records.length && Boolean(signed.manifestCid),
    `sign ${lane.schema}: ${signed.recordCount} record(s), manifest ${signed.manifestCid}`);

  const answer = await fetch(`${admin}/api/v1/data/query`, {
    method: "POST",
    headers: { "Content-Type": "application/vnd.sdn.flatbuffers.stream" },
    body: await qrp({
      KIND: qrpKind.Request,
      SCHEMA_NAME: lane.schema,
      PROVIDER_ID: lane.providerId,
      SOURCE_NAME: lane.sourceName,
      BATCH_ID: lane.batchId,
      PAGE: 1,
      LIMIT: 100,
    }),
  });
  const raw = new Uint8Array(await answer.arrayBuffer());
  assert(answer.ok, `query ${lane.schema} HTTP ${answer.status}`);
  const back = [];
  for (let at = 0; at < raw.length; ) {
    const headerSize = u32(raw, at);
    const page = QRP.getRootAsQRP(new fb.ByteBuffer(raw.subarray(at + 4, at + 4 + headerSize)));
    at += 4 + headerSize;
    for (let i = 0; i < page.RECORD_COUNT(); i += 1) {
      const n = u32(raw, at);
      back.push(raw.subarray(at + 4, at + 4 + n));
      at += 4 + n;
    }
  }
  const readback = frame(back);
  check(back.length === records.length && Buffer.compare(Buffer.from(readback), Buffer.from(body)) === 0,
    `${lane.schema} byte-for-byte readback matches posted batch (${readback.length} B, sha256 ${sha256(readback)})`);
  return back;
}

// 4. The node's sandboxed SQL route: one $QRP Request in, one $QRP Page of typed rows out.
async function sql(text) {
  const answer = await fetch(`${admin}/api/v1/query`, {
    method: "POST",
    headers: { "Content-Type": "application/vnd.sdn.flatbuffers.stream" },
    body: await qrp({ KIND: qrpKind.Request, SQL: text, MAX_ROWS: 1000n, MAX_BYTES: 16777216n }),
  });
  const raw = new Uint8Array(await answer.arrayBuffer());
  assert(answer.ok, `${text}: HTTP ${answer.status} ${new TextDecoder().decode(raw.subarray(0, 200))}`);
  const page = QRP.getRootAsQRP(new fb.ByteBuffer(raw.subarray(4, 4 + u32(raw, 0)))).unpack();
  assert(!page.ERROR_CODE, `${text}: ${page.ERROR_CODE} ${page.MESSAGE}`);
  const cell = (v) => (v.KIND === qrpValueKind.Int ? Number(v.INT_VALUE)
    : v.KIND === qrpValueKind.Float ? v.FLOAT_VALUE
    : v.KIND === qrpValueKind.Text ? v.TEXT_VALUE
    : v.KIND === qrpValueKind.Bytes ? Uint8Array.from(v.BYTES_VALUE || [])
    : null);
  return (page.ROWS || []).map((row) => row.CELLS.map(cell));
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

  const lane = (schema, sourceName) => ({ schema, providerId: "dsn-now", sourceName, batchId: `dsn-1338-e2e-${schema.slice(0, 3).toLowerCase()}` });
  const [sen] = await roundTripLane(lane("SEN.fbs", "dish-status"), [senRecord]);
  const s = SEN.getRootAsSEN(new fb.ByteBuffer(sen)).unpack();
  check(s.ACTIVITY === "Spacecraft Telemetry, Tracking, and Command" && s.AZIMUTH_DEG === 31 && s.ELEVATION_DEG === 38 &&
      s.WIND_SPEED_KMH === 0 && s.IS_MSPA === true && s.IS_ARRAYED === false && s.IS_DDOR === false,
    `$SEN read back: ACTIVITY "${s.ACTIVITY}", az ${s.AZIMUTH_DEG} deg, el ${s.ELEVATION_DEG} deg, wind ${s.WIND_SPEED_KMH} km/h, MSPA ${s.IS_MSPA}`);

  const lks = await roundTripLane(lane("LKS.fbs", "links"), [lksDown, lksUp]);
  const [down, up] = lks.map((bytes) => LKS.getRootAsLKS(new fb.ByteBuffer(bytes)).unpack());
  check(down.SIGNAL_TYPE2_TO1 === linkSignalContent.DATA && down.RECEIVED_POWER2_TO1_DBM === -120 && Number.isNaN(down.TRANSMIT_POWER1_TO2_KW) &&
      up.SIGNAL_TYPE1_TO2 === linkSignalContent.DATA && up.TRANSMIT_POWER1_TO2_KW === 18 && up.FREQUENCY1_TO2_HZ === 7.1534e9 && Number.isNaN(up.FREQUENCY2_TO1_HZ),
    `$LKS read back: downlink ${down.RECEIVED_POWER2_TO1_DBM} dBm (no kW), uplink ${up.TRANSMIT_POWER1_TO2_KW} kW at ${up.FREQUENCY1_TO2_HZ} Hz, unset values NaN`);

  const [gst] = await roundTripLane(lane("GST.fbs", "antennas"), [gstRecord]);
  const g = GST.getRootAsGST(new fb.ByteBuffer(gst)).unpack();
  check(g.ANTENNA_TYPE === "70M" && g.ANTENNA_DIAMETER_M === 70 && g.POSITION_X === -4460894.917,
    `$GST read back: ${g.STATION_ID} ${g.ANTENNA_TYPE} ${g.ANTENNA_DIAMETER_M} m at X ${g.POSITION_X} m`);

  const [cat] = await roundTripLane(lane("CAT.fbs", "spacecraft"), [catRecord]);
  const c = CAT.getRootAsCAT(new fb.ByteBuffer(cat)).unpack();
  check(c.CATALOG_SHORT_NAME === "MRO" && c.CATALOG_OBJECT_ID === "-74" && c.CATALOG_URI === "urn:nasa-jpl:dsn-now:spacecraft-id",
    `$CAT read back: ${c.CATALOG_URI} ${c.CATALOG_OBJECT_ID} "${c.CATALOG_SHORT_NAME}" (${c.OBJECT_NAME})`);

  // The new $LKS fields are typed engine columns; NaN is stored as SQL NULL.
  const rows = await sql("SELECT ID, SIGNAL_TYPE1_TO2, SIGNAL_TYPE2_TO1, FREQUENCY1_TO2_HZ, TRANSMIT_POWER1_TO2_KW, RECEIVED_POWER2_TO1_DBM FROM LKS ORDER BY ID");
  check(rows.length === 2 &&
      JSON.stringify(rows) === JSON.stringify([
        ["DSS-35:MRO:down:1", 0, 3, null, null, -120],
        ["DSS-43:JNO:up:1", 3, 0, 7.1534e9, 18, null],
      ]),
    `SQL over the new $LKS columns: ${JSON.stringify(rows)}`);
  const senRows = await sql("SELECT _data FROM SEN");
  check(senRows.length === 1 && Buffer.compare(Buffer.from(senRows[0][0]), Buffer.from(senRecord)) === 0,
    `SQL _data carries the $SEN with its 1.338.0 fields byte-for-byte (${senRows[0]?.[0]?.length} B)`);

  if (failures) throw new Error(`${failures} check(s) failed`);
  console.log("DSN-1338-NODE-E2E PASS: $SEN/$LKS/$GST/$CAT with the SDS 1.338.0 DSN fields ingested, signed, read back byte-for-byte, $LKS fields queryable in SQL");
} catch (error) {
  failed = error;
  console.error(`DSN-1338-NODE-E2E FAIL: ${error.message}`);
} finally {
  if (child.exitCode === null) {
    child.kill("SIGTERM");
    for (let i = 0; i < 40 && child.exitCode === null; i += 1) await new Promise((r) => setTimeout(r, 250));
    if (child.exitCode === null) child.kill("SIGKILL");
  }
  if (ownWork && !failed) rmSync(work, { recursive: true, force: true });
}
process.exit(failed ? 1 : 0);
