#!/usr/bin/env node
// SDS 1.331.0 Track C Weather node E2E (stack #1935 / #1841): verifies a scratch
// native SDN node built from this checkout embeds all 330 SDS 1.331.0 schemas,
// carries $WXA (wide ordinal 329) and extended $WXF (+7 variables, +2 levels),
// admits both $WXA and $WXF on the anonymous public-read data plane, ingests
// records built with published 1.331.0 JS bindings, signs each as a dataset
// publication, and answers each byte-for-byte over the $QRP query API.
//
// Standalone:
//   node scripts/sds-weather-1331-node.e2e.mjs
// Explicit binary/pin/workdir:
//   SDS_PIN=<spacedatastandards.org@1.331.0> SDN_NODE_BINARY=<spacedatanetwork> \
//     node scripts/sds-weather-1331-node.e2e.mjs /tmp/sdn-1331-e2e/work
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
const work = explicitWork || mkdtempSync(path.join(os.tmpdir(), "sdn-weather-1331-e2e-"));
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
  if (!existsSync(base)) {
    throw new Error(`WASMEDGE_DIR not set and ${base} does not exist`);
  }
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
  sdsVersion === goPin &&
    sdsVersion === embedded.sdsVersion &&
    sdsVersion === "1.331.0" &&
    publishedSchemas.length === 330 &&
    missingPublished.length === 0,
  `one SDS 1.331.0 release (${publishedSchemas.length} published schemas embedded, ${embeddedSchemaSet.size} total .fbs): bindings ${sdsVersion}, Go module ${goPin}, embedded search manifest ${embedded.sdsVersion}`,
);

const recSchema = readFileSync(path.join(root, "sdn-server/internal/sds/schemas/REC.fbs"), "utf8");
check(/\bWXA\s*=\s*329\b/.test(recSchema), "REC.fbs registers $WXA wide ordinal 329");

for (const code of ["WXA", "WXF", "CMP", "STD"]) {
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

const { WXA, WXAT } = await lib("WXA/WXA.js");
const { wxaHazardKind } = await lib("WXA/wxaHazardKind.js");
const { wxaSeverity } = await lib("WXA/wxaSeverity.js");
const { wxaUrgency } = await lib("WXA/wxaUrgency.js");
const { wxaCertainty } = await lib("WXA/wxaCertainty.js");
const { wxaStatus } = await lib("WXA/wxaStatus.js");
const { wxaMessageType } = await lib("WXA/wxaMessageType.js");

const { WXF, WXFT } = await lib("WXF/WXF.js");
const { WXFGridT } = await lib("WXF/WXFGrid.js");
const { wxfGridKind } = await lib("WXF/wxfGridKind.js");
const { wxfLevelKind } = await lib("WXF/wxfLevelKind.js");
const { wxfLicenseClass } = await lib("WXF/wxfLicenseClass.js");
const { wxfMemberKind } = await lib("WXF/wxfMemberKind.js");
const { wxfModelClass } = await lib("WXF/wxfModelClass.js");
const { wxfTemporalKind } = await lib("WXF/wxfTemporalKind.js");
const { wxfTimeBasis } = await lib("WXF/wxfTimeBasis.js");
const { wxfValuesEncoding } = await lib("WXF/wxfValuesEncoding.js");
const { wxfVariable } = await lib("WXF/wxfVariable.js");

const { QRP, QRPT } = await lib("QRP/QRP.js");
const { qrpKind } = await lib("QRP/qrpKind.js");

function buildWxaBytes() {
  const rec = Object.assign(new WXAT(), {
    ALERT_ID: "urn:oid:2.49.0.1.840.0.tuscaloosa-2011-04-27",
    SENDER_ID: "w-nws.webmaster@noaa.gov",
    SENDER_NAME: "NWS Birmingham AL",
    EVENT: "Tornado Warning",
    HAZARD_KIND: wxaHazardKind.Tornado,
    SEVERITY: wxaSeverity.Extreme,
    URGENCY: wxaUrgency.Immediate,
    CERTAINTY: wxaCertainty.Observed,
    STATUS: wxaStatus.Actual,
    MESSAGE_TYPE: wxaMessageType.Alert,
    HEADLINE: "Tornado Emergency for Tuscaloosa and Birmingham Metro",
    DESCRIPTION: "Large and extremely dangerous tornado observed moving northeast at 45 mph.",
    INSTRUCTION: "Take cover now in an interior room on the lowest floor.",
    AREA_DESC: "Tuscaloosa, AL; Jefferson, AL",
    SENT_TIME_MS: 1303942200000n,
    EFFECTIVE_TIME_MS: 1303942200000n,
    ONSET_TIME_MS: 1303942200000n,
    EXPIRES_TIME_MS: 1303945800000n,
    RETRIEVED_AT: 1303942215000n,
    CENTROID_LAT_DEG: 33.2098,
    CENTROID_LON_DEG: -87.5692,
    CENTROID_ALT_M: 68.0,
    RECOMMENDED_CAMERA_ALT_M: 18500.0,
    MAX_REFLECTIVITY_DBZ: 68.5,
    ROTATION_SHEAR_S1: 0.03125,
    TORNADO_DAMAGE_THREAT: "CATASTROPHIC",
    EF_SCALE_EST: 4,
    CLOUD_BASE_M: 650.0,
    FLOOD_DEPTH_MAX_M: 0.0,
    WXF_TILESET_CID: "bafybeigdyrzt5sfp7udm7hu76uh7y26nf3efuylqabf3oclgtqy55fbzdi",
    FLOOD_MESH_CID: "",
    ORIGIN_ID: "api.weather.gov",
    SOURCE_URL: "https://api.weather.gov/alerts/urn:oid:2.49.0.1.840.0.tuscaloosa-2011-04-27",
    LICENSE_URL: "https://www.weather.gov/disclaimer",
    CITATION: "NOAA National Weather Service (Public Domain)",
    PRODUCER_PEER_ID: "12D3KooWWeatherIngest00000000000000000000000000000001",
    POLYGON_LON_DEG: [-87.72, -87.41, -87.38, -87.69, -87.72],
    POLYGON_LAT_DEG: [33.12, 33.12, 33.31, 33.31, 33.12],
    SAME_CODES: ["001125", "001073"],
    UGC_CODES: ["ALC125", "ALC073"],
  });
  const b = new fb.Builder(2048);
  WXA.finishWXABuffer(b, rec.pack(b));
  return b.asUint8Array();
}

function buildWxfBytes() {
  const rec = Object.assign(new WXFT(), {
    FIELD_ID: "nexrad-kbmx-20110427-vr-0p5deg",
    MODEL_CLASS: wxfModelClass.Analysis,
    MODEL_ID: "NEXRAD-L2-KBMX",
    VALID_TIME_MS: 1303942200000n,
    MEMBER_KIND: wxfMemberKind.Deterministic,
    VARIABLE: wxfVariable.RadialVelocity,
    VARIABLE_NAME: "VEL",
    UNITS: "m s-1",
    LEVEL_KIND: wxfLevelKind.RadarElevationAngle,
    LEVEL_VALUE: 0.5,
    TEMPORAL_KIND: wxfTemporalKind.Instantaneous,
    GRID: Object.assign(new WXFGridT(), {
      KIND: wxfGridKind.RegularLatLon,
      LAT0: 33.15,
      LON0: -87.6,
      DLAT: 0.01,
      DLON: 0.01,
      NLAT: 2,
      NLON: 2,
      PERIODIC_LON: false,
    }),
    TILE_COUNT: 1,
    VALUES_ENCODING: wxfValuesEncoding.InlineFloat32,
    VALUES: [-42.5, -18.25, 24.75, 51.0],
    VALUE_MIN: -42.5,
    VALUE_MAX: 51.0,
    ORIGIN_ID: "unidata-nexrad-level2",
    RETRIEVED_AT: 1303942260000n,
    LICENSE_CLASS: wxfLicenseClass.OpenAttribution,
    LICENSE_URL: "https://www.ncei.noaa.gov/",
    CITATION: "NOAA NEXRAD Level II (Public Domain)",
    TIME_BASIS: wxfTimeBasis.ValidTimeOnly,
    SENSOR_ID: "WSR-88D/KBMX",
    PLATFORM_LONGITUDE_DEG: -86.7697,
    PLATFORM_LATITUDE_DEG: 33.1722,
    PLATFORM_HEIGHT_M: 196.6,
  });
  const b = new fb.Builder(2048);
  WXF.finishWXFBuffer(b, rec.pack(b));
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

const wxaRecord = buildWxaBytes();
const wxfRecord = buildWxfBytes();
check(WXA.bufferHasIdentifier(new fb.ByteBuffer(wxaRecord)), `built $WXA (${wxaRecord.length} B)`);
check(WXF.bufferHasIdentifier(new fb.ByteBuffer(wxfRecord)), `built $WXF (${wxfRecord.length} B)`);

if (!ownWork) {
  rmSync(work, { recursive: true, force: true });
}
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

  const sign = await fetch(`${admin}/api/v1/admin/dataset-updates/publish`, {
    method: "POST",
    body: JSON.stringify(lane),
  });
  const signed = await sign.json().catch(() => ({}));
  check(sign.status === 202 && signed.recordCount === 1 && Boolean(signed.manifestCid), `sign ${lane.schema}: manifest ${signed.manifestCid}`);

  const request = Object.assign(new QRPT(), {
    KIND: qrpKind.Request,
    SCHEMA_NAME: lane.schema,
    PROVIDER_ID: lane.providerId,
    SOURCE_NAME: lane.sourceName,
    BATCH_ID: lane.batchId,
    PAGE: 1,
    LIMIT: 100,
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

  const wxaBack = WXA.getRootAsWXA(
    new fb.ByteBuffer(
      await roundTripLane(
        { schema: "WXA.fbs", providerId: "noaa-nws", sourceName: "cap-alerts", batchId: "wxa-e2e-1" },
        wxaRecord,
      ),
    ),
  ).unpack();
  assert.equal(wxaBack.ALERT_ID, "urn:oid:2.49.0.1.840.0.tuscaloosa-2011-04-27");
  assert.equal(wxaBack.HAZARD_KIND, wxaHazardKind.Tornado);
  assert.equal(wxaBack.SEVERITY, wxaSeverity.Extreme);
  assert.equal(wxaBack.EF_SCALE_EST, 4);
  assert.equal(wxaBack.MAX_REFLECTIVITY_DBZ, 68.5);
  assert.equal(wxaBack.ROTATION_SHEAR_S1, 0.03125);
  assert.deepEqual(wxaBack.SAME_CODES, ["001125", "001073"]);

  const wxfBack = WXF.getRootAsWXF(
    new fb.ByteBuffer(
      await roundTripLane(
        { schema: "WXF.fbs", providerId: "noaa-nexrad", sourceName: "level2-kbmx", batchId: "wxf-e2e-1" },
        wxfRecord,
      ),
    ),
  ).unpack();
  assert.equal(wxfBack.FIELD_ID, "nexrad-kbmx-20110427-vr-0p5deg");
  assert.equal(wxfBack.VARIABLE, wxfVariable.RadialVelocity);
  assert.equal(wxfBack.LEVEL_KIND, wxfLevelKind.RadarElevationAngle);
  assert.equal(wxfBack.LEVEL_VALUE, 0.5);
  assert.deepEqual(wxfBack.VALUES, [-42.5, -18.25, 24.75, 51.0]);

  if (failures) throw new Error(`${failures} check(s) failed`);
  console.log("WEATHER-1331-NODE-E2E PASS: $WXA (329, public-read) and $WXF (+7 vars, +2 levels) ingested, signed, and read back byte-for-byte");
} catch (error) {
  failed = error;
  console.error(`WEATHER-1331-NODE-E2E FAIL: ${error.message}`);
} finally {
  if (child.exitCode === null) {
    child.kill("SIGTERM");
    for (let i = 0; i < 40 && child.exitCode === null; i += 1) {
      await new Promise((r) => setTimeout(r, 250));
    }
    if (child.exitCode === null) child.kill("SIGKILL");
  }
  if (ownWork && !failed) {
    rmSync(work, { recursive: true, force: true });
  }
}
process.exit(failed ? 1 : 0);
