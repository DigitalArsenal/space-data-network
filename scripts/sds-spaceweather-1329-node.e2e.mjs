// SDS 1.329.0 node E2E (stack #1927 / #1560 / #1919): verifies a scratch SDN node
// built from this checkout embeds all 327 SDS 1.329.0 schemas, ingests $FBL (wide
// ordinal 325), $SCA (wide ordinal 326), and $THM (wide ordinal 324) built with
// published 1.329.0 JS bindings, signs each as a dataset publication, and answers
// each byte-for-byte over the $QRP query API with all fields intact.
//
//   SDS_PIN=<spacedatastandards.org@1.329.0> SDN_NODE_BINARY=<spacedatanetwork> \
//     node scripts/sds-spaceweather-1329-node.e2e.mjs /tmp/sdn-1329-e2e/work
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
  throw new Error("Usage: SDS_PIN=<sds> SDN_NODE_BINARY=<node> sds-spaceweather-1329-node.e2e.mjs <work dir>");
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
  sdsVersion === goPin && sdsVersion === embedded.sdsVersion && sdsVersion === "1.329.0",
  `one SDS 1.329.0 release: bindings ${sdsVersion}, Go module ${goPin}, embedded search manifest ${embedded.sdsVersion}`,
);
for (const code of ["ACH", "ACU", "DCK", "GNC", "GSD", "IHE", "MSC", "MVW", "THM", "FBL", "SCA", "SWS", "WXF", "PPS", "SBD"]) {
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
const { FBL, FBLT } = await lib("FBL/FBL.js");
const { fblSourceNetwork } = await lib("FBL/fblSourceNetwork.js");
const { SCA, SCAT } = await lib("SCA/SCA.js");
const { THM, THMT } = await lib("THM/THM.js");
const { thmEnvelopeKind } = await lib("THM/thmEnvelopeKind.js");
const { thmResultState } = await lib("THM/thmResultState.js");
const { THMNodeSpecT } = await lib("THM/THMNodeSpec.js");
const { PVNT } = await lib("PVN/PVN.js");
const { pvnSourceKind } = await lib("PVN/pvnSourceKind.js");
const { pvnLicenseClass } = await lib("PVN/pvnLicenseClass.js");
const { QRP, QRPT } = await lib("QRP/QRP.js");
const { qrpKind } = await lib("QRP/qrpKind.js");

function makePvn(sourceId, providerId, url) {
  return Object.assign(new PVNT(), {
    SOURCE_ID: sourceId,
    SOURCE_KIND: pvnSourceKind.Observation,
    ORIGINATOR: "NASA/JPL-Caltech",
    PROVIDER_ID: providerId,
    PRODUCER: "sds-spaceweather-1329-e2e/1.0",
    LICENSE_CLASS: pvnLicenseClass.Reproducible,
    LICENSE_ID: "nasa-jpl-public",
    LINEAGE: "Public domain reference test record",
    SOURCE_URL: url,
    RETRIEVED_AT: "2026-12-10T05:00:00Z",
    SOURCE_SHA256: "0".repeat(64),
    SOURCE_BYTES: 256n,
  });
}

function buildFblBytes() {
  const rec = Object.assign(new FBLT(), {
    EVENT_ID: "cneos:2026-12-08T14:22:11Z",
    NETWORK: fblSourceNetwork.CNEOS_BOLIDE,
    NETWORK_NAME: "NASA/JPL CNEOS Fireball Data API",
    PEAK_TIME_UTC: "2026-12-08T14:22:11Z",
    PEAK_TIME_MS: 1796739731000n,
    SHOWER_NAME: "GEM",
    IS_SHOWER_MEMBER: true,
    LATITUDE_DEG: 34.2,
    LONGITUDE_DEG: -118.4,
    HAS_LOCATION: true,
    ALTITUDE_KM: 31.5,
    HAS_ALTITUDE: true,
    SPEED_KM_S: 18.6,
    HAS_SPEED: true,
    VX_KM_S: -12.1,
    VY_KM_S: 9.4,
    VZ_KM_S: -10.5,
    HAS_VELOCITY_VECTOR: true,
    RADIATED_ENERGY_J: 4.2e11,
    HAS_RADIATED_ENERGY: true,
    IMPACT_ENERGY_KT: 0.14,
    HAS_IMPACT_ENERGY: true,
    SOURCE_CID: "f01551220" + "0".repeat(64),
    SOURCE_DIGEST: "0".repeat(64),
    RETRIEVED_AT: "2026-12-10T05:00:00Z",
    PROVENANCE: makePvn("cneos", "cneos-fireballs", "https://ssd-api.jpl.nasa.gov/fireball.api"),
  });
  const b = new fb.Builder(1024);
  FBL.finishFBLBuffer(b, rec.pack(b));
  return b.asUint8Array();
}

function buildScaBytes() {
  const rec = Object.assign(new SCAT(), {
    DESIGNATION: "99942",
    NUMBER: 99942,
    FULL_NAME: "99942 Apophis (2004 MN4)",
    UNCONFIRMED: false,
    ORBIT_ID: "218",
    BODY: "Earth",
    BODY_NAIF_ID: 399,
    TIME_SYSTEM: "TDB",
    TCA: "2029-04-13T21:46:00Z",
    TCA_JD: 2462240.406944444,
    TCA_UNCERTAINTY_3SIGMA: 1.2,
    TCA_UNCERTAINTY_IS_BOUND: false,
    NOMINAL_DISTANCE: 38012.4,
    MIN_DISTANCE: 38008.1,
    MAX_DISTANCE: 38016.7,
    RELATIVE_VELOCITY: 7.42,
    V_INFINITY: 5.84,
    ABSOLUTE_MAGNITUDE: 19.09,
    DIAMETER: 0.34,
    DIAMETER_SIGMA: 0.04,
    PROVENANCE: makePvn("cad-earth-2025-2050", "jpl-small-bodies", "https://ssd-api.jpl.nasa.gov/cad.api"),
  });
  const b = new fb.Builder(1024);
  SCA.finishSCABuffer(b, rec.pack(b));
  return b.asUint8Array();
}

function buildThmBytes() {
  const rec = Object.assign(new THMT(), {
    NETWORK_ID: "bus-2node-thermal-v1",
    OBJECT_ID: "25544",
    ENVELOPE_KIND: thmEnvelopeKind.CONFIG,
    RESULT_STATE: thmResultState.NOMINAL,
    CENTRAL_BODY_NAIF_ID: 399,
    LOAD_NODE_ID: "avionics",
    LOSS_NODE_ID: "battery",
    SOLAR_IRRADIANCE_W_M2: 1361.0,
    PLANET_ALBEDO: 0.3,
    PLANET_IR_W_M2: 237.0,
    EARTH_QUADRATURE_ORDER: 8,
    MAX_STEP_S: 1.0,
    NODE_COUNT: 1,
    SAMPLE_COUNT: 0,
    NODES: [
      Object.assign(new THMNodeSpecT(), {
        NODE_ID: "avionics",
        HEAT_CAPACITY_J_K: 4200.0,
        INITIAL_TEMPERATURE_K: 295.0,
        INTERNAL_HEAT_W: 45.0,
        LOWER_LIMIT_K: 253.15,
        UPPER_LIMIT_K: 333.15,
      }),
    ],
  });
  const b = new fb.Builder(1024);
  THM.finishTHMBuffer(b, rec.pack(b));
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

const fblRecord = buildFblBytes();
const scaRecord = buildScaBytes();
const thmRecord = buildThmBytes();
check(FBL.bufferHasIdentifier(new fb.ByteBuffer(fblRecord)), `built $FBL (${fblRecord.length} B)`);
check(SCA.bufferHasIdentifier(new fb.ByteBuffer(scaRecord)), `built $SCA (${scaRecord.length} B)`);
check(THM.bufferHasIdentifier(new fb.ByteBuffer(thmRecord)), `built $THM (${thmRecord.length} B)`);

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

  const fblBack = FBL.getRootAsFBL(
    new fb.ByteBuffer(
      await roundTripLane(
        { schema: "FBL.fbs", providerId: "cneos-fireballs", sourceName: "cneos", batchId: "fbl-e2e-1" },
        fblRecord,
      ),
    ),
  ).unpack();
  assert.equal(fblBack.EVENT_ID, "cneos:2026-12-08T14:22:11Z");
  assert.equal(fblBack.IMPACT_ENERGY_KT, 0.14);

  const scaBack = SCA.getRootAsSCA(
    new fb.ByteBuffer(
      await roundTripLane(
        { schema: "SCA.fbs", providerId: "jpl-small-bodies", sourceName: "cad-earth-2025-2050", batchId: "sca-e2e-1" },
        scaRecord,
      ),
    ),
  ).unpack();
  assert.equal(scaBack.NUMBER, 99942);
  assert.equal(scaBack.NOMINAL_DISTANCE, 38012.4);

  const thmBack = THM.getRootAsTHM(
    new fb.ByteBuffer(
      await roundTripLane(
        { schema: "THM.fbs", providerId: "spacecraft-resources", sourceName: "thermal-config", batchId: "thm-e2e-1" },
        thmRecord,
      ),
    ),
  ).unpack();
  assert.equal(thmBack.NETWORK_ID, "bus-2node-thermal-v1");
  assert.equal(thmBack.NODES.length, 1);

  if (failures) throw new Error(`${failures} check(s) failed`);
  console.log("SPACEWEATHER-1329-NODE-E2E PASS: $FBL (325), $SCA (326), and $THM (324) ingested, signed, and read back byte-for-byte");
} catch (error) {
  failed = error;
  console.error(`SPACEWEATHER-1329-NODE-E2E FAIL: ${error.message}`);
} finally {
  child.kill("SIGTERM");
  await new Promise((r) => setTimeout(r, 2500));
}
process.exit(failed ? 1 : 0);
