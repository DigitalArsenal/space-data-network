// SDS 1.324.0 node E2E (stack #1890 / #1889): verifies a scratch SDN node
// built from this checkout takes $SSF (Solar Synoptic Feature, ordinal 314)
// and $BFT (Body Feature, ordinal 313) built with the published 1.324.0 JS
// bindings, signs both as dataset publications, and answers both byte-for-byte
// over the query API with all fields intact.
//
//   SDS_PIN=<spacedatastandards.org@1.324.0> SDN_NODE_BINARY=<spacedatanetwork> \
//     node scripts/sds-solar-atlas-node.e2e.mjs /Volumes/ramdisk/sds-solar-atlas-e2e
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
if (!work || !SDN_NODE_BINARY || !SDS_PIN) {
  throw new Error("Usage: SDS_PIN=<sds> SDN_NODE_BINARY=<node> sds-solar-atlas-node.e2e.mjs <work dir>");
}

const root = fileURLToPath(new URL("../", import.meta.url));
const sha256 = (bytes) => createHash("sha256").update(bytes).digest("hex");
let failures = 0;
const check = (ok, what) => {
  if (!ok) failures += 1;
  console.log(`${ok ? "PASS" : "FAIL"} ${what}`);
};

const sdsVersion = JSON.parse(readFileSync(path.join(SDS_PIN, "package.json"), "utf8")).version.split("+")[0];
const goPin = /github\.com\/DigitalArsenal\/spacedatastandards\.org\/lib\/go v(\S+)/.exec(
  readFileSync(path.join(root, "sdn-server/go.mod"), "utf8"),
)?.[1];
const embedded = JSON.parse(readFileSync(path.join(root, "sdn-server/internal/sds/search-schemas/manifest.json"), "utf8"));
check(
  sdsVersion === goPin && sdsVersion === embedded.sdsVersion,
  `one SDS release: bindings ${sdsVersion}, Go module ${goPin}, embedded schemas ${embedded.sdsVersion}`,
);
for (const code of ["SSF", "BFT", "SRO", "SWS"]) {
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
const { SSF, SSFT } = await lib("SSF/SSF.js");
const { ssfFeatureType } = await lib("SSF/ssfFeatureType.js");
const { ssfPolarity } = await lib("SSF/ssfPolarity.js");
const { ssfCoordinateFrame } = await lib("SSF/ssfCoordinateFrame.js");
const { ssfGeometryType } = await lib("SSF/ssfGeometryType.js");
const { ssfImportanceTier } = await lib("SSF/ssfImportanceTier.js");
const { BFT, BFTT } = await lib("BFT/BFT.js");
const { bftFeatureClass } = await lib("BFT/bftFeatureClass.js");
const { bftImportanceTier } = await lib("BFT/bftImportanceTier.js");
const { bftCoordinateFrame } = await lib("BFT/bftCoordinateFrame.js");
const { bftGeometryType } = await lib("BFT/bftGeometryType.js");
const { bftTemporalMode } = await lib("BFT/bftTemporalMode.js");
const { PVNT } = await lib("PVN/PVN.js");
const { pvnSourceKind } = await lib("PVN/pvnSourceKind.js");
const { pvnLicenseClass } = await lib("PVN/pvnLicenseClass.js");
const { QRP, QRPT } = await lib("QRP/QRP.js");
const { qrpKind } = await lib("QRP/qrpKind.js");

function makePvn(sourceId, providerId) {
  return Object.assign(new PVNT(), {
    SOURCE_ID: sourceId,
    SOURCE_KIND: pvnSourceKind.Observation,
    ORIGINATOR: "SDN Solar Atlas E2E",
    PROVIDER_ID: providerId,
    PRODUCER: "sds-solar-atlas-e2e/1.0",
    LICENSE_CLASS: pvnLicenseClass.Reproducible,
    LICENSE_ID: "public-domain-us-government-work",
    LINEAGE: "Public domain reference test record",
    SOURCE_URL: "https://gong2.nso.edu/",
    RETRIEVED_AT: "2026-12-09T12:00:00Z",
    SOURCE_SHA256: "0".repeat(64),
    SOURCE_BYTES: 128n,
  });
}

function buildSsfBytes() {
  const rec = Object.assign(new SSFT(), {
    FEATURE_ID: "ch:pfss:cr2318:polar-north",
    DISPLAY_NAME: "Polar CH+",
    CATEGORY_LABEL: "CORONAL HOLES",
    FEATURE_KIND: ssfFeatureType.CORONAL_HOLE,
    POLARITY_KIND: ssfPolarity.POSITIVE,
    COORDINATE_SYSTEM: ssfCoordinateFrame.CARRINGTON,
    GEOMETRY_KIND: ssfGeometryType.POLYGON,
    TIER: ssfImportanceTier.MAJOR,
    OBSERVED_AT: "2026-12-09T12:00:00Z",
    CARRINGTON_ROTATION: 2318,
    HAS_CARRINGTON_ROTATION: true,
    IS_POLAR: true,
    CENTROID_LON_DEG: 236.0,
    CENTROID_LAT_DEG: 72.5,
    HAS_CENTROID: true,
    BOUNDING_RADIUS_DEG: 18.0,
    AREA_MSH: 48200.0,
    HAS_AREA_MSH: true,
    MEAN_BR_GAUSS: 6.4,
    MAX_BR_GAUSS: 18.2,
    HAS_MAGNETIC_STATS: true,
    SOURCE_SURFACE_RSUN: 2.5,
    HAS_SOURCE_SURFACE_RSUN: true,
    DESCRIPTION: "Positive open-field polar coronal hole (PFSS R_ss=2.5 R_sun).",
    SOURCE_CID: "f01551220" + "0".repeat(64),
    SOURCE_DIGEST: "0".repeat(64),
    RETRIEVED_AT: "2026-12-09T12:05:00Z",
    LONGITUDES_DEG: [200, 240, 280, 200],
    LATITUDES_DEG: [65, 78, 65, 65],
    PROVENANCE: makePvn("gong-pfss", "solar-synoptic"),
  });
  const b = new fb.Builder(1024);
  SSF.finishSSFBuffer(b, rec.pack(b));
  return b.asUint8Array();
}

function buildBftBytes() {
  const rec = Object.assign(new BFTT(), {
    FEATURE_ID: "iau:301:mare-tranquillitatis",
    NAIF_ID: 301,
    BODY_NAME: "Moon",
    NAME: "Mare Tranquillitatis",
    CATEGORY_LABEL: "MARIA & BASINS",
    FEATURE_CLASS: bftFeatureClass.MARE,
    TIER: bftImportanceTier.MAJOR,
    COORDINATE_SYSTEM: bftCoordinateFrame.MOON_ME,
    GEOMETRY_KIND: bftGeometryType.POLYGON,
    TEMPORAL_MODE: bftTemporalMode.STATIC,
    LATITUDE_DEG: 8.5,
    LONGITUDE_DEG: 31.4,
    DIAMETER_KM: 876.0,
    HAS_DIAMETER_KM: true,
    AREA_KM2: 421000.0,
    HAS_AREA_KM2: true,
    EPOCH: "2026-12-09T12:00:00Z",
    DEFAULT_COLOR_HEX: "#5b86b8",
    IAU_DESCRIPTOR: "Mare",
    DESCRIPTION: "Basaltic lunar mare on the near side; Apollo 11 landing basin.",
    SOURCE_CID: "f01551220" + "0".repeat(64),
    SOURCE_DIGEST: "0".repeat(64),
    RETRIEVED_AT: "2026-12-09T12:05:00Z",
    ALIASES: ["Sea of Tranquility"],
    LONGITUDES_DEG: [18, 31, 46, 34, 18],
    LATITUDES_DEG: [12, 20.5, 9.5, -1.5, 12],
    PROVENANCE: makePvn("iau-usgs-gazetteer", "body-features"),
  });
  const b = new fb.Builder(1024);
  BFT.finishBFTBuffer(b, rec.pack(b));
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

const ssfRecord = buildSsfBytes();
const bftRecord = buildBftBytes();
check(SSF.bufferHasIdentifier(new fb.ByteBuffer(ssfRecord)), `built $SSF (${ssfRecord.length} B)`);
check(BFT.bufferHasIdentifier(new fb.ByteBuffer(bftRecord)), `built $BFT (${bftRecord.length} B)`);

rmSync(work, { recursive: true, force: true });
mkdirSync(path.join(work, "kubo"), { recursive: true });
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
const child = spawn(SDN_NODE_BINARY, ["daemon", "--allow-multi-daemon", "--config", path.join(work, "config.json")], {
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

  const ssfBackBytes = await roundTripLane(
    { schema: "SSF.fbs", providerId: "solar-synoptic", sourceName: "gong-suvi-swpc", batchId: "ssf-e2e-1" },
    ssfRecord,
  );
  const ssfBack = SSF.getRootAsSSF(new fb.ByteBuffer(ssfBackBytes)).unpack();
  assert.equal(ssfBack.DISPLAY_NAME, "Polar CH+");
  assert.equal(ssfBack.CARRINGTON_ROTATION, 2318);
  assert.equal(ssfBack.MEAN_BR_GAUSS, 6.4);

  const bftBackBytes = await roundTripLane(
    { schema: "BFT.fbs", providerId: "body-features", sourceName: "iau-usgs-gazetteer", batchId: "bft-e2e-1" },
    bftRecord,
  );
  const bftBack = BFT.getRootAsBFT(new fb.ByteBuffer(bftBackBytes)).unpack();
  assert.equal(bftBack.NAIF_ID, 301);
  assert.equal(bftBack.NAME, "Mare Tranquillitatis");
  assert.equal(bftBack.DIAMETER_KM, 876.0);

  if (failures) throw new Error(`${failures} check(s) failed`);
  console.log("SOLAR-ATLAS-NODE-E2E PASS: $SSF (314) and $BFT (313) ingested, signed, and read back byte-for-byte");
} catch (error) {
  failed = error;
  console.error(`SOLAR-ATLAS-NODE-E2E FAIL: ${error.message}`);
} finally {
  child.kill("SIGTERM");
  await new Promise((r) => setTimeout(r, 2500));
}
process.exit(failed ? 1 : 0);
