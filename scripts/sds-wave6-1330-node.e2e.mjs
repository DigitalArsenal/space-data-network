#!/usr/bin/env node
// SDS 1.330.0 Wave 6 node E2E (stack #1372 / #1924): verifies a scratch native
// SDN node built from this checkout embeds all 329 SDS 1.330.0 schemas, carries
// $CMP (wide ordinal 327) and $STD (wide ordinal 328), ingests $CMP and $STD
// records built with published 1.330.0 JS bindings, signs each as a dataset
// publication, and answers each byte-for-byte over the $QRP query API with all
// scalar, vector, and nested-table fields intact.
//
// Standalone:
//   node scripts/sds-wave6-1330-node.e2e.mjs
// Explicit binary/pin/workdir:
//   SDS_PIN=<spacedatastandards.org@1.330.0> SDN_NODE_BINARY=<spacedatanetwork> \
//     node scripts/sds-wave6-1330-node.e2e.mjs /tmp/sdn-1330-e2e/work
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
const work = explicitWork || mkdtempSync(path.join(os.tmpdir(), "sdn-wave6-1330-e2e-"));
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
    sdsVersion === "1.330.0" &&
    publishedSchemas.length === 329 &&
    missingPublished.length === 0,
  `one SDS 1.330.0 release (${publishedSchemas.length} published schemas embedded, ${embeddedSchemaSet.size} total .fbs): bindings ${sdsVersion}, Go module ${goPin}, embedded search manifest ${embedded.sdsVersion}`,
);

const recSchema = readFileSync(path.join(root, "sdn-server/internal/sds/schemas/REC.fbs"), "utf8");
check(
  /\bCMP\s*=\s*327\b/.test(recSchema) && /\bSTD\s*=\s*328\b/.test(recSchema),
  "REC.fbs registers $CMP wide ordinal 327 and $STD wide ordinal 328",
);

for (const code of ["CMP", "STD", "ACH", "ACU", "DCK", "GNC", "GSD", "IHE", "MSC", "MVW", "THM", "PPS", "FBL", "SCA", "SWS", "WXF", "SBD"]) {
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

const { CMP, CMPT } = await lib("CMP/CMP.js");
const { cmpEnvelopeKind } = await lib("CMP/cmpEnvelopeKind.js");
const { cmpCampaignKind } = await lib("CMP/cmpCampaignKind.js");
const { cmpDistributionKind } = await lib("CMP/cmpDistributionKind.js");
const { cmpSolveStatus } = await lib("CMP/cmpSolveStatus.js");
const { CMPParameterSpecT } = await lib("CMP/CMPParameterSpec.js");
const { CMPControllerCandidateT } = await lib("CMP/CMPControllerCandidate.js");
const { CMPSampleResultT } = await lib("CMP/CMPSampleResult.js");
const { CMPPercentileSummaryT } = await lib("CMP/CMPPercentileSummary.js");
const { CMPSensitivityIndexT } = await lib("CMP/CMPSensitivityIndex.js");

const { STD, STDT } = await lib("STD/STD.js");
const { stdEnvelopeKind } = await lib("STD/stdEnvelopeKind.js");
const { stdAuditStatus } = await lib("STD/stdAuditStatus.js");
const { stdQueryKind } = await lib("STD/stdQueryKind.js");
const { stdExtremumKind } = await lib("STD/stdExtremumKind.js");
const { STDArtifactRefT } = await lib("STD/STDArtifactRef.js");
const { STDClaimT } = await lib("STD/STDClaim.js");
const { STDSeriesT } = await lib("STD/STDSeries.js");
const { STDEvidenceReceiptT } = await lib("STD/STDEvidenceReceipt.js");

const { QRP, QRPT } = await lib("QRP/QRP.js");
const { qrpKind } = await lib("QRP/qrpKind.js");

function buildCmpBytes() {
  const rec = Object.assign(new CMPT(), {
    CAMPAIGN_ID: "oel-w6-l1-rendezvous-mc-001",
    ENVELOPE_KIND: cmpEnvelopeKind.RESULT,
    CAMPAIGN_KIND: cmpCampaignKind.ORBITAL_DELIVERY,
    STATUS: cmpSolveStatus.COMPLETED,
    SCENARIO_DIGEST_SHA256: "a".repeat(64),
    MASTER_SEED: 0x51a7f00d1330n,
    SAMPLE_COUNT: 32,
    COMPLETED_COUNT: 32,
    SUCCESS_COUNT: 32,
    SUCCESS_RATE: 1.0,
    BEST_CANDIDATE_ID: "lqr-no-radial-v1",
    RESULT_DIGEST_SHA256: "b".repeat(64),
    ERROR_CODE: "",
    ERROR_MESSAGE: "",
    PARAMETERS: [
      Object.assign(new CMPParameterSpecT(), {
        NAME: "injection_dv_error_m_s",
        UNITS: "m/s",
        DISTRIBUTION: cmpDistributionKind.GAUSSIAN,
        NOMINAL: 0.0,
        SIGMA_OR_HALF_WIDTH: 0.05,
        MIN_VALUE: -0.25,
        MAX_VALUE: 0.25,
        GRID_LEVELS: 0,
        DISCRETE_VALUES: [],
      }),
    ],
    CANDIDATES: [
      Object.assign(new CMPControllerCandidateT(), {
        CANDIDATE_ID: "lqr-no-radial-v1",
        MODULE_ID: "com.digitalarsenal.analysis.rpo-control",
        LAW_NAME: "HCW_LQR_NO_RADIAL",
        SCORE: 98.4,
        SETTLING_TIME_S: 1420.5,
        OVERSHOOT_DEG: 0.35,
        DELTA_V_M_S: 1.82,
        ENERGY_WH: 14.6,
        VIOLATIONS: 0,
        PASSED: true,
        GAINS: [1.0e-4, 2.5e-2],
      }),
    ],
    SAMPLES: [
      Object.assign(new CMPSampleResultT(), {
        SAMPLE_INDEX: 0,
        SEED: 0x51a7f00d1330n,
        CANDIDATE_ID: "lqr-no-radial-v1",
        CONVERGED: true,
        VIOLATIONS: 0,
        PRIMARY_METRIC: 0.42,
        SECONDARY_METRIC: 1.82,
        CORRECTION_DV_M_S: 0.11,
        PARAMETER_VALUES: [0.012],
        METRIC_VALUES: [0.42, 1.82],
      }),
    ],
    SUMMARIES: [
      Object.assign(new CMPPercentileSummaryT(), {
        METRIC_NAME: "terminal_miss_m",
        UNITS: "m",
        MEAN: 0.44,
        STD_DEV: 0.09,
        MIN_VALUE: 0.28,
        P05: 0.31,
        P50: 0.43,
        P95: 0.61,
        P99: 0.68,
        MAX_VALUE: 0.71,
      }),
    ],
    SENSITIVITIES: [
      Object.assign(new CMPSensitivityIndexT(), {
        PARAMETER_NAME: "injection_dv_error_m_s",
        METRIC_NAME: "terminal_miss_m",
        MORRIS_MU_STAR: 0.38,
        MORRIS_SIGMA: 0.04,
        SOBOL_FIRST_ORDER: 0.74,
        SOBOL_TOTAL_ORDER: 0.81,
        RANK: 1,
      }),
    ],
  });
  const b = new fb.Builder(2048);
  CMP.finishCMPBuffer(b, rec.pack(b));
  return b.asUint8Array();
}

function buildStdBytes() {
  const rec = Object.assign(new STDT(), {
    STUDY_ID: "oel-w6-review-audit-001",
    ENVELOPE_KIND: stdEnvelopeKind.STUDY_RECORD,
    AUDIT_STATUS: stdAuditStatus.VERIFIED,
    TITLE: "CR3BP L1 Rendezvous Monte Carlo Delivery Audit",
    QUESTION: "Does the closed-loop LQR controller keep 95th-percentile terminal miss below 1.0 m?",
    PLAN_SUMMARY: "Run 32 seeded dispersion cases and query terminal_miss_m extremum with 4-decimal Dragon4 truncation.",
    CREATED_UTC: "2026-12-10T07:30:00Z",
    DECIMAL_PLACES: 4,
    QUERY_KIND: stdQueryKind.EXTREMUM,
    EXTREMUM_KIND: stdExtremumKind.MAXIMUM,
    QUERY_TARGET_EPOCH_S: 86400.0,
    QUERY_SERIES_A: "terminal_miss_m",
    QUERY_SERIES_B: "",
    STUDY_DIGEST_SHA256: "c".repeat(64),
    EXPECTED_DIGEST_SHA256: "c".repeat(64),
    ERROR_CODE: "",
    ERROR_MESSAGE: "",
    ARTIFACTS: [
      Object.assign(new STDArtifactRefT(), {
        ARTIFACT_ID: "oel-w6-l1-rendezvous-mc-001",
        SCHEMA_CODE: "CMP",
        ROLE: "campaign-result",
        CONTENT_SHA256: "b".repeat(64),
        BYTE_LENGTH: 1024n,
        EPOCH_START_S: 0.0,
        EPOCH_END_S: 86400.0,
      }),
    ],
    CLAIMS: [
      Object.assign(new STDClaimT(), {
        CLAIM_ID: "claim-p95-miss",
        STATEMENT: "95th-percentile terminal miss remains below 1.0 m across all 32 dispersion runs.",
        METRIC_NAME: "terminal_miss_m_p95",
        MEASURED_VALUE: 0.61,
        TOLERANCE: 1.0,
        UNITS: "m",
        FRAME: "RIC",
        EPOCH_S: 86400.0,
        EVIDENCE_DIGEST_SHA256: "d".repeat(64),
        IS_FORECAST: false,
        DATA_AVAILABLE_UTC: "2026-12-10T07:30:00Z",
        VERIFIED: true,
      }),
    ],
    NON_CLAIMS: [
      "Does not model thruster plume impingement on target solar arrays.",
    ],
    SERIES: [
      Object.assign(new STDSeriesT(), {
        SERIES_ID: "terminal_miss_m",
        TABLE_NAME: "CMP",
        UNITS: "m",
        FRAME: "RIC",
        SOURCE_DIGEST_SHA256: "b".repeat(64),
        EPOCHS_S: [0.0, 43200.0, 86400.0],
        VALUES: [120.0, 4.15, 0.71],
      }),
    ],
    RECEIPTS: [
      Object.assign(new STDEvidenceReceiptT(), {
        RECEIPT_ID: "rcpt-max-miss-001",
        QUERY_KIND: stdQueryKind.EXTREMUM,
        EXTREMUM_KIND: stdExtremumKind.MAXIMUM,
        TABLE_NAME: "CMP",
        SERIES_NAME: "terminal_miss_m",
        UNITS: "m",
        FRAME: "RIC",
        TARGET_EPOCH_S: 86400.0,
        MATCHED_EPOCH_S: 0.0,
        BRACKET_LO_EPOCH_S: 0.0,
        BRACKET_HI_EPOCH_S: 86400.0,
        VALUE: 120.0,
        BRACKET_LO_VALUE: 0.71,
        BRACKET_HI_VALUE: 120.0,
        DELTA_VALUE: 119.29,
        DECIMAL_PLACES: 4,
        FORMATTED_VALUE: "120.0000",
        SOURCE_DIGEST_SHA256: "b".repeat(64),
        RECEIPT_DIGEST_SHA256: "d".repeat(64),
      }),
    ],
  });
  const b = new fb.Builder(2048);
  STD.finishSTDBuffer(b, rec.pack(b));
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

const cmpRecord = buildCmpBytes();
const stdRecord = buildStdBytes();
check(CMP.bufferHasIdentifier(new fb.ByteBuffer(cmpRecord)), `built $CMP (${cmpRecord.length} B)`);
check(STD.bufferHasIdentifier(new fb.ByteBuffer(stdRecord)), `built $STD (${stdRecord.length} B)`);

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

  const cmpBack = CMP.getRootAsCMP(
    new fb.ByteBuffer(
      await roundTripLane(
        { schema: "CMP.fbs", providerId: "campaign-runner", sourceName: "wave6-oel-mc", batchId: "cmp-e2e-1" },
        cmpRecord,
      ),
    ),
  ).unpack();
  assert.equal(cmpBack.CAMPAIGN_ID, "oel-w6-l1-rendezvous-mc-001");
  assert.equal(cmpBack.ENVELOPE_KIND, cmpEnvelopeKind.RESULT);
  assert.equal(cmpBack.CAMPAIGN_KIND, cmpCampaignKind.ORBITAL_DELIVERY);
  assert.equal(cmpBack.STATUS, cmpSolveStatus.COMPLETED);
  assert.equal(cmpBack.MASTER_SEED, 0x51a7f00d1330n);
  assert.equal(cmpBack.SAMPLE_COUNT, 32);
  assert.equal(cmpBack.BEST_CANDIDATE_ID, "lqr-no-radial-v1");
  assert.equal(cmpBack.PARAMETERS.length, 1);
  assert.equal(cmpBack.CANDIDATES.length, 1);
  assert.equal(cmpBack.SAMPLES.length, 1);
  assert.equal(cmpBack.SUMMARIES.length, 1);
  assert.equal(cmpBack.SUMMARIES[0].P95, 0.61);
  assert.equal(cmpBack.SENSITIVITIES.length, 1);
  assert.equal(cmpBack.SENSITIVITIES[0].SOBOL_TOTAL_ORDER, 0.81);

  const stdBack = STD.getRootAsSTD(
    new fb.ByteBuffer(
      await roundTripLane(
        { schema: "STD.fbs", providerId: "study-review", sourceName: "wave6-oel-audit", batchId: "std-e2e-1" },
        stdRecord,
      ),
    ),
  ).unpack();
  assert.equal(stdBack.STUDY_ID, "oel-w6-review-audit-001");
  assert.equal(stdBack.ENVELOPE_KIND, stdEnvelopeKind.STUDY_RECORD);
  assert.equal(stdBack.AUDIT_STATUS, stdAuditStatus.VERIFIED);
  assert.equal(stdBack.DECIMAL_PLACES, 4);
  assert.equal(stdBack.ARTIFACTS.length, 1);
  assert.equal(stdBack.ARTIFACTS[0].SCHEMA_CODE, "CMP");
  assert.equal(stdBack.CLAIMS.length, 1);
  assert.equal(stdBack.CLAIMS[0].MEASURED_VALUE, 0.61);
  assert.equal(stdBack.NON_CLAIMS.length, 1);
  assert.equal(stdBack.SERIES.length, 1);
  assert.deepEqual(stdBack.SERIES[0].VALUES, [120.0, 4.15, 0.71]);
  assert.equal(stdBack.RECEIPTS.length, 1);
  assert.equal(stdBack.RECEIPTS[0].FORMATTED_VALUE, "120.0000");

  if (failures) throw new Error(`${failures} check(s) failed`);
  console.log("WAVE6-1330-NODE-E2E PASS: $CMP (327) and $STD (328) ingested, signed, and read back byte-for-byte");
} catch (error) {
  failed = error;
  console.error(`WAVE6-1330-NODE-E2E FAIL: ${error.message}`);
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
