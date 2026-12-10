#!/usr/bin/env node
/**
 * Wave 6 Platform End-to-End Verification Suite
 * (#1924, #718, #739, #756, #759, CAP-007, CAP-267, CAP-326, CAP-328,
 *  CAP-339, CAP-340, CAP-344, CAP-345, CAP-346, CAP-366)
 *
 * Exercises all three Wave 6 platform packages end-to-end with REAL compiled
 * WASM modules via WasmEdge (zero JS/TS physics):
 *   1. @spacedatanetwork/module-runner:
 *      - Zero-execution static validation (`validateScenarioSafe` + `sdn-scenario --safe` CLI)
 *      - Real WasmEdge multi-step pipeline (`gnc/adcs-controllers` + `analysis/spacecraft-resources`)
 *      - Bit-identical deterministic continuation handoff (40 + 60 steps === 100 steps)
 *      - Symlink-safe O_NOFOLLOW write refusal
 *      - Persisted SQLite ReviewStore: read-only SQL registry (rejects writes/DDL),
 *        all 6 evidence query kinds (`describe`/`exact`/`nearest`/`bracket`/`extremum`/`difference`),
 *        exact 0..324 decimal truncation without float drift, Study Record `VERIFIED` &
 *        1-byte tamper detection (`TAMPERED`), and portable review slice verification.
 *   2. @spacedatanetwork/sdn-mcp-server (v0.2.0):
 *      - In-process MCP client/server testing dynamic capability discovery,
 *        safe scenario validation, content-bound bounded approval grants
 *        (missing/mismatched/exhausted/expired refusal + valid grant execution),
 *        idempotency replay, durable polling, continuation handoff, direct WASM
 *        module invocation, evidence review queries, and study replay tamper audit.
 *   3. @sdn/xtce:
 *      - FSW C++17 WASM module scaffold, inspection, compliance validation, and
 *        deterministic SHA-256 smoke receipt.
 *      - Live localhost UDP loopback NASA cFS 7.0.1 CCSDS 133.0-B-2 Space Packet
 *        round-trip framing real WasmEdge `$GNC` output bytes + checksum verification.
 *      - Yamcs XTCE Ops Gateway command-admission policy gate (auth, allowlist,
 *        parameter bounds, safety interlocks) & persistent at-most-once execution
 *        ledger surviving disk reload (`DUPLICATE_COMMAND_REJECTED`).
 */
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import crypto from "node:crypto";
import fs from "node:fs";
import fsp from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { createRequire } from "node:module";
import { fileURLToPath, pathToFileURL } from "node:url";
import { Builder } from "flatbuffers";

import {
  ReviewStore,
  assertReadOnlySql,
  computeScenarioDigest,
  createContinuationHandoff,
  encodeGncInvocationFlatBuffer,
  inspectGncFlatBuffer,
  runScenarioPipeline,
  sha256Hex,
  subtractExactDecimals,
  truncateDecimalString,
  validateScenarioSafe,
  verifyReviewSlice,
  writeFileNoFollow,
} from "../packages/module-runner/src/index.js";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const repoRoot = path.resolve(__dirname, "..");
const require = createRequire(import.meta.url);

// Resolve compiled WASM modules root without hardcoding any user home path
function resolveModulesRoot() {
  const candidates = [
    process.env.SDN_WAVE6_MODULES_ROOT,
    path.resolve(repoRoot, "../oel-v13-modules"),
    path.resolve(repoRoot, "../space-data-network-modules"),
  ].filter(Boolean);
  for (const dir of candidates) {
    const adcs = path.join(dir, "gnc/adcs-controllers/dist/isomorphic/module.wasm");
    const res = path.join(dir, "analysis/spacecraft-resources/dist/isomorphic/module.wasm");
    if (fs.existsSync(adcs) && fs.existsSync(res)) return dir;
  }
  throw new Error(
    `Could not locate compiled adcs-controllers and spacecraft-resources WASM modules in: ${candidates.join(", ")}. Set SDN_WAVE6_MODULES_ROOT.`,
  );
}

const modulesRoot = resolveModulesRoot();
const adcsWasm = path.join(modulesRoot, "gnc/adcs-controllers/dist/isomorphic/module.wasm");
const adcsManifest = path.join(modulesRoot, "gnc/adcs-controllers/plugin-manifest.json");
const resourcesWasm = path.join(modulesRoot, "analysis/spacecraft-resources/dist/isomorphic/module.wasm");
const resourcesManifest = path.join(modulesRoot, "analysis/spacecraft-resources/plugin-manifest.json");

// Load SDS $PPS builder classes from repo's pinned spacedatastandards.org
const sdsRoot = path.dirname(require.resolve("spacedatastandards.org/package.json"));
const { PPST } = await import(pathToFileURL(path.join(sdsRoot, "lib/js/PPS/PPS.js")));
const { ppsScenarioT } = await import(pathToFileURL(path.join(sdsRoot, "lib/js/PPS/ppsScenario.js")));
const { ppsSolarArrayT } = await import(pathToFileURL(path.join(sdsRoot, "lib/js/PPS/ppsSolarArray.js")));
const { ppsBatteryT } = await import(pathToFileURL(path.join(sdsRoot, "lib/js/PPS/ppsBattery.js")));
const { ephemerisDataBlockT } = await import(
  pathToFileURL(path.join(sdsRoot, "lib/js/PPS/ephemerisDataBlock.js"))
);

// Load built sdn-mcp-server + MCP SDK Client + sdn-xtce
const mcpPkgRequire = createRequire(path.join(repoRoot, "packages/sdn-mcp-server/package.json"));
const { Client } = await import(pathToFileURL(mcpPkgRequire.resolve("@modelcontextprotocol/sdk/client/index.js")));
const { InMemoryTransport } = await import(
  pathToFileURL(mcpPkgRequire.resolve("@modelcontextprotocol/sdk/inMemory.js"))
);
const { SdnClient } = await import(
  pathToFileURL(path.join(repoRoot, "packages/sdn-mcp-server/dist/client.js"))
);
const {
  SERVER_VERSION,
  DurableOperationLedger,
  createServer,
} = await import(pathToFileURL(path.join(repoRoot, "packages/sdn-mcp-server/dist/server.js")));

const xtce = require(path.join(repoRoot, "packages/sdn-xtce/dist/index.js"));

// Static initial-condition fixtures (NO physics computed in JS — pure data serialization!)
function buildGncInitialCheckpoint({ stepsPerCall = 40 } = {}) {
  const buf = new ArrayBuffer(728);
  const dv = new DataView(buf);
  const u8 = new Uint8Array(buf);
  // GNC1 v1 binary checkpoint header
  u8[0] = 0x47;
  u8[1] = 0x4e;
  u8[2] = 0x43;
  u8[3] = 0x31;
  dv.setUint32(4, 1, true); // version 1
  dv.setUint32(8, 1 << 3, true); // FLAG_RW_STORAGE
  dv.setUint32(12, stepsPerCall, true);
  dv.setBigUint64(16, 0n, true);
  dv.setFloat64(24, 0.0, true);

  let off = 32;
  const f64 = (v) => {
    dv.setFloat64(off, v, true);
    off += 8;
  };
  const v3 = (a) => {
    f64(a[0]);
    f64(a[1]);
    f64(a[2]);
  };
  const q4 = (a) => {
    f64(a[0]);
    f64(a[1]);
    f64(a[2]);
    f64(a[3]);
  };

  // Initial attitude quaternion (45 deg about Z, pre-tabulated constant), rates, RW momentum
  q4([0.9238795325112867, 0.0, 0.0, 0.3826834323650898]);
  v3([0.02, -0.01, 0.015]);
  v3([0.0, 0.0, 0.0]);
  v3([0.0, 0.0, 0.0]);
  v3([0.0, 0.0, 0.0]);
  // Initial LEO state constants (meters, m/s)
  v3([6878137.0, 0.0, 0.0]);
  v3([0.0, 7612.607, 0.0]);
  f64(50.0); // fuelKg
  f64(50.0); // fuelInitialKg
  f64(0.0); // modeElapsedS
  for (const val of [10.0, 12.0, 8.0, 0.0, 0.0, 0.0]) f64(val); // diagonal inertia tensor
  f64(100.0); // scMassKg
  f64(220.0); // ispS
  f64(3.986004418e14); // mu
  f64(0.2); // rwMaxTorqueNm
  f64(10.0); // rwMaxMomentumNms
  q4([1.0, 0.0, 0.0, 0.0]); // target reference qRn
  v3([0.0, 0.0, 0.0]);
  v3([0.0, 0.0, 0.0]);
  v3([2.0e-5, -1.5e-5, 3.0e-5]); // bEciT
  v3([1.0, 0.0, 0.0]); // sunEci
  v3([0.0, 0.0, 0.0]); // targetEci
  v3([1.0, 0.0, 0.0]); // thrustAxisBody
  v3([0.0, 0.0, 0.0]);
  v3([0.0, 0.0, 0.0]);
  f64(2.0); // gainK
  f64(6.0); // gainP
  f64(0.0); // gainKi
  f64(1.0); // integralLimit
  f64(0.15); // steerK1
  f64(0.5); // steerK3
  f64(0.05); // steerOmegaMax
  f64(2000.0); // gainBdot
  f64(0.05); // gainDump
  f64(0.0); // maxDipoleAm2
  f64(0.01); // detumbleRateThresh
  v3([0.0, 0.0, 0.0]);
  v3([0.0, 0.0, 0.0]);
  v3([0.0, 0.0, 0.0]);
  v3([0.0, 0.0, 0.0]);
  assert.equal(off, 728);
  return u8;
}

function buildPpsScenarioPayload({ scenarioId = "w6-eps-nom", baseLoadW = 25.0 } = {}) {
  // Pre-tabulated 6-sample equatorial LEO state table (km, km/s) at 60 s cadence
  const tabulatedEphem = [
    6878.137, 0.0, 0.0, 0.0, 7.6126, 0.0,
    6862.9, 456.4, 0.0, -0.5051, 7.5958, 0.0,
    6817.3, 910.8, 0.0, -1.0080, 7.5453, 0.0,
    6741.5, 1361.2, 0.0, -1.5064, 7.4614, 0.0,
    6635.9, 1805.5, 0.0, -1.9981, 7.3445, 0.0,
    6500.9, 2241.8, 0.0, -2.4810, 7.1951, 0.0,
  ];
  const make = (Cls, fields) => Object.assign(new Cls(), fields);
  const b = new Builder(2048);
  const obj = make(PPST, {
    SCENARIO: make(ppsScenarioT, {
      SCENARIO_ID: scenarioId,
      START_EPOCH_MS: BigInt(Date.parse("2026-06-01T00:00:00.000Z")),
      DURATION_S: 300,
      STEP_S: 60,
      BUS_LOAD_W: baseLoadW,
      SOLAR_ARRAY: make(ppsSolarArrayT, { AREA_M2: 0.05, EFFICIENCY: 0.28 }),
      BATTERY: make(ppsBatteryT, {
        CAPACITY_WH: 100.0,
        INITIAL_STATE_OF_CHARGE: 0.8,
        MIN_STATE_OF_CHARGE: 0.1,
        CHARGE_EFFICIENCY: 0.95,
        DISCHARGE_EFFICIENCY: 0.95,
      }),
      TRAJECTORY: make(ephemerisDataBlockT, {
        CENTER_NAME: "EARTH",
        CENTER_NAIF_ID: 399,
        STEP_SIZE: 60,
        STATE_VECTOR_SIZE: 6,
        EPHEMERIS_DATA: tabulatedEphem,
      }),
    }),
  });
  b.finish(obj.pack(b), "$PPS");
  return b.asUint8Array().slice();
}

const workRoot = await fsp.mkdtemp(path.join(os.tmpdir(), "sdn-wave6-e2e-"));
const metrics = {};

try {
  console.log("=== [1/3] Deliverable 1: module-runner ($SCN orchestrator, handoffs, review store) ===");

  // 1A. Build real 2-step scenario invoking adcs-controllers (40 steps) + spacecraft-resources (PPS)
  const gnc40Bytes = encodeGncInvocationFlatBuffer({
    invocationId: "w6-gnc-part1",
    objectId: "SAT-W6",
    stackId: "adcs-w6",
    profileId: "mrp-slew",
    envelopeKind: 2, // STEP_INPUT
    attitudeLaw: 14, // MRP_FEEDBACK
    pointingRef: 0, // INERTIAL_HOLD
    activeMode: "SLEW",
    invocationTimeNs: 0n,
    dtS: 0.5,
    checkpointBytes: buildGncInitialCheckpoint({ stepsPerCall: 40 }),
  });
  const ppsNomBytes = buildPpsScenarioPayload({ scenarioId: "w6-eps-nom", baseLoadW: 25.0 });
  const ppsHighLoadBytes = buildPpsScenarioPayload({ scenarioId: "w6-eps-high", baseLoadW: 45.0 });

  const twoStepScenario = {
    schemaVersion: "sdn-scenario/v1",
    scenarioId: "w6-adcs-eps-part1",
    epochStart: "2026-06-01T00:00:00.000Z",
    epochEnd: "2026-06-01T00:00:20.000Z",
    referenceFrame: "EME2000",
    steps: [
      {
        stepId: "adcs_part1",
        modulePath: adcsWasm,
        manifestPath: adcsManifest,
        methodId: "step_gnc_loop",
        inputs: [
          {
            portId: "invocation",
            schemaName: "GNC.fbs",
            fileIdentifier: "$GNC",
            sha256: sha256Hex(gnc40Bytes),
            payloadBase64: Buffer.from(gnc40Bytes).toString("base64"),
          },
        ],
      },
      {
        stepId: "eps_nominal",
        modulePath: resourcesWasm,
        manifestPath: resourcesManifest,
        methodId: "simulate_power_schedule",
        inputs: [
          {
            portId: "scenario",
            schemaName: "PPS.fbs",
            fileIdentifier: "$PPS",
            sha256: sha256Hex(ppsNomBytes),
            payloadBase64: Buffer.from(ppsNomBytes).toString("base64"),
          },
        ],
      },
    ],
  };

  // Safe static validation (zero WASM execution) + CLI --safe test
  const scenarioFile = path.join(workRoot, "scenario-part1.json");
  await writeFileNoFollow(scenarioFile, JSON.stringify(twoStepScenario, null, 2));
  const safeVal = await validateScenarioSafe(twoStepScenario);
  assert.equal(safeVal.ok, true, `Expected valid scenario: ${safeVal.errors.join("; ")}`);
  assert.equal(safeVal.executedWasm, false);
  assert.equal(safeVal.validatedSteps.length, 2);

  const cliBin = path.join(repoRoot, "packages/module-runner/bin/sdn-scenario.mjs");
  const cliOut = execFileSync(process.execPath, [cliBin, "--safe", scenarioFile], {
    encoding: "utf8",
  });
  const cliParsed = JSON.parse(cliOut);
  assert.equal(cliParsed.ok, true);
  assert.equal(cliParsed.executedWasm, false);
  assert.equal(cliParsed.scenarioDigest, safeVal.scenarioDigest);

  // Negative static validation checks (implicit frame, bad SHA-256)
  const badFrameVal = await validateScenarioSafe({ ...twoStepScenario, referenceFrame: "AUTO" });
  assert.equal(badFrameVal.ok, false);
  assert.ok(badFrameVal.errors.some((e) => e.includes("referenceFrame")));

  const badHashScenario = structuredClone(twoStepScenario);
  badHashScenario.steps[0].inputs[0].sha256 = "0".repeat(64);
  const badHashVal = await validateScenarioSafe(badHashScenario);
  assert.equal(badHashVal.ok, false);
  assert.ok(badHashVal.errors.some((e) => e.includes("SHA-256 mismatch")));

  // Symlink-safe O_NOFOLLOW write refusal check
  const symDir = path.join(workRoot, "symlink-check");
  await fsp.mkdir(symDir, { recursive: true });
  const symReal = path.join(symDir, "real.txt");
  const symLink = path.join(symDir, "link.txt");
  await fsp.writeFile(symReal, "original");
  await fsp.symlink(symReal, symLink);
  await assert.rejects(
    writeFileNoFollow(symLink, "should-refuse"),
    (err) => err.code === "SYMLINK_REFUSED",
  );

  // 1B. Execute real WasmEdge pipeline (Part 1: 40 ADCS steps + PPS nominal)
  const runDirPart1 = path.join(workRoot, "run-part1");
  const runPart1 = await runScenarioPipeline(twoStepScenario, { runDir: runDirPart1 });
  assert.equal(runPart1.receipt.steps.length, 2);
  assert.equal(runPart1.receipt.outputs.length, 2);
  assert.equal(runPart1.receipt.outputs[0].fileIdentifier, "$GNC");
  assert.equal(runPart1.receipt.outputs[1].fileIdentifier, "$PPS");

  // Repeat execution produces identical deterministicDigest
  const runDirPart1Repeat = path.join(workRoot, "run-part1-repeat");
  const runPart1Repeat = await runScenarioPipeline(twoStepScenario, { runDir: runDirPart1Repeat });
  assert.equal(
    runPart1Repeat.receipt.deterministicDigest,
    runPart1.receipt.deterministicDigest,
    "Repeated WasmEdge pipeline run must be deterministic",
  );

  // 1C. Deterministic continuation handoff: 40 steps + handoff 60 steps === continuous 100 steps!
  await assert.rejects(
    createContinuationHandoff(runDirPart1, {
      fromStepId: "adcs_part1",
      epochStart: "2026-06-01T00:00:10.000Z", // precedes parent epochEnd!
    }),
    (err) => err.code === "EPOCH_CONTINUITY_VIOLATION",
  );

  const handoff = await createContinuationHandoff(runDirPart1, {
    fromStepId: "adcs_part1",
    fromPortId: "response",
    scenarioId: "w6-adcs-part2",
    epochStart: "2026-06-01T00:00:20.000Z",
    epochEnd: "2026-06-01T00:00:50.000Z",
    stepsPerCall: 60,
    outputPath: path.join(workRoot, "scenario-part2.json"),
  });
  assert.equal(handoff.validation.ok, true);
  assert.equal(handoff.provenance.parentDeterministicDigest, runPart1.receipt.deterministicDigest);
  assert.equal(handoff.checkpointBytes.byteLength, 728);

  const runPart2 = await runScenarioPipeline(handoff.scenario, {
    runDir: path.join(workRoot, "run-part2"),
  });

  // Uninterrupted 100-step baseline run via real WasmEdge adcs-controllers
  const gnc100Bytes = encodeGncInvocationFlatBuffer({
    invocationId: "w6-gnc-100",
    objectId: "SAT-W6",
    stackId: "adcs-w6",
    profileId: "mrp-slew",
    envelopeKind: 2,
    attitudeLaw: 14,
    pointingRef: 0,
    activeMode: "SLEW",
    invocationTimeNs: 0n,
    dtS: 0.5,
    checkpointBytes: buildGncInitialCheckpoint({ stepsPerCall: 100 }),
  });
  const runContinuous100 = await runScenarioPipeline(
    {
      schemaVersion: "sdn-scenario/v1",
      scenarioId: "w6-adcs-100-cont",
      epochStart: "2026-06-01T00:00:00.000Z",
      epochEnd: "2026-06-01T00:00:50.000Z",
      referenceFrame: "EME2000",
      steps: [
        {
          stepId: "adcs_100",
          modulePath: adcsWasm,
          manifestPath: adcsManifest,
          methodId: "step_gnc_loop",
          inputs: [
            {
              portId: "invocation",
              schemaName: "GNC.fbs",
              fileIdentifier: "$GNC",
              sha256: sha256Hex(gnc100Bytes),
              payloadBase64: Buffer.from(gnc100Bytes).toString("base64"),
            },
          ],
        },
      ],
    },
    { runDir: path.join(workRoot, "run-100-continuous") },
  );

  const part2GncShard = await fsp.readFile(
    path.join(runPart2.runDir, runPart2.receipt.outputs[0].shardPath),
  );
  const cont100GncShard = await fsp.readFile(
    path.join(runContinuous100.runDir, runContinuous100.receipt.outputs[0].shardPath),
  );
  const gncPart2Info = inspectGncFlatBuffer(part2GncShard);
  const gnc100Info = inspectGncFlatBuffer(cont100GncShard);
  assert.equal(
    gncPart2Info.stateHashSha256,
    gnc100Info.stateHashSha256,
    "40+60 continuation STATE_HASH_SHA256 must be BIT-IDENTICAL to 100 continuous steps!",
  );
  assert.equal(
    gncPart2Info.checkpointSha256,
    gnc100Info.checkpointSha256,
    "40+60 continuation 728-byte CHECKPOINT_BYTES must be BIT-IDENTICAL to 100 continuous steps!",
  );
  console.log(
    `  PASS WasmEdge GNC continuation bit-identical (40+60 === 100): stateHash=${gnc100Info.stateHashSha256.slice(0, 16)}...`,
  );

  // Run a second PPS variant (high load 45W) for A-vs-B difference evidence queries
  const runHighLoad = await runScenarioPipeline(
    {
      schemaVersion: "sdn-scenario/v1",
      scenarioId: "w6-eps-high-load",
      epochStart: "2026-06-01T00:00:00.000Z",
      epochEnd: "2026-06-01T00:05:00.000Z",
      referenceFrame: "EME2000",
      steps: [
        {
          stepId: "eps_high",
          modulePath: resourcesWasm,
          manifestPath: resourcesManifest,
          methodId: "simulate_power_schedule",
          inputs: [
            {
              portId: "scenario",
              schemaName: "PPS.fbs",
              fileIdentifier: "$PPS",
              sha256: sha256Hex(ppsHighLoadBytes),
              payloadBase64: Buffer.from(ppsHighLoadBytes).toString("base64"),
            },
          ],
        },
      ],
    },
    { runDir: path.join(workRoot, "run-eps-high") },
  );

  // 1D. Persisted ReviewStore: read-only SQL, all 6 query kinds, 0..324 decimal truncation, Study tamper check
  const storePath = path.join(workRoot, "review-store.sqlite");
  const store = new ReviewStore(storePath);

  const ing1 = await store.ingestRun(runPart1.runDir, { runId: "run-nom" });
  const ing2 = await store.ingestRun(runHighLoad.runDir, { runId: "run-high" });
  assert.ok(ing1.series.length >= 6);
  assert.ok(ing2.series.length >= 5);

  // Read-only saved query registry rejects write/DDL SQL
  for (const forbidden of [
    "DROP TABLE runs",
    "DELETE FROM shards",
    "INSERT INTO runs VALUES ('x','x','x','x','x','x','x','x','x','x')",
    "UPDATE runs SET scenario_id = 'pwn'",
    "PRAGMA writable_schema = ON",
    "SELECT * FROM runs; DROP TABLE runs",
  ]) {
    assert.throws(
      () => store.registerSavedQuery({ queryId: "bad", name: "bad", sql: forbidden }),
      (err) => err.code === "SQL_READONLY_VIOLATION",
    );
  }
  store.registerSavedQuery({
    queryId: "pps_series_summary",
    name: "PPS Series Summary",
    description: "List PPS series counts and units",
    sql: "SELECT series_id, series_name, units, sample_count FROM series_meta WHERE file_identifier = '$PPS' ORDER BY series_id",
  });
  const savedList = store.listSavedQueries();
  assert.ok(savedList.some((q) => q.queryId === "pps_series_summary"));
  const savedRes = store.runSavedQuery("pps_series_summary");
  assert.ok(savedRes.rowCount >= 10);
  assert.match(savedRes.resultDigest, /^[0-9a-f]{64}$/);

  // Exact decimal truncation 0..324 without float drift
  assert.equal(truncateDecimalString("1.999", 2), "1.99");
  assert.equal(truncateDecimalString("-1.999", 2), "-1.99");
  assert.equal(truncateDecimalString("123.987", 0), "123");
  assert.equal(truncateDecimalString("5e-324", 324), `0.${"0".repeat(323)}5`);
  assert.equal(truncateDecimalString("5e-324", 323), `0.${"0".repeat(323)}`);
  assert.equal(subtractExactDecimals("0.3", "0.1"), "0.2");
  assert.throws(() => truncateDecimalString("1.2", -1), RangeError);
  assert.throws(() => truncateDecimalString("1.2", 325), RangeError);

  // All 6 typed scientific evidence query kinds on real WasmEdge $PPS series
  const socNomId = "run-nom::w6-eps-nom::battery_soc";
  const socHighId = "run-high::w6-eps-high::battery_soc";

  const qDescribe = store.queryEvidence({ kind: "describe", seriesId: socNomId, decimalPlaces: 6 });
  assert.equal(qDescribe.values.sampleCount, 6);
  assert.equal(qDescribe.frame, "EME2000");
  assert.equal(qDescribe.units, "fraction");
  assert.match(qDescribe.receiptDigest, /^[0-9a-f]{64}$/);

  const qExact = store.queryEvidence({
    kind: "exact",
    seriesId: socNomId,
    epoch: "2026-06-01T00:03:00.000Z",
    decimalPlaces: 12,
  });
  assert.equal(qExact.epoch, "2026-06-01T00:03:00.000Z");
  assert.equal(qExact.value.split(".")[1].length, 12);

  const qNearest = store.queryEvidence({
    kind: "nearest",
    seriesId: socNomId,
    epoch: "2026-06-01T00:02:20.000Z",
    decimalPlaces: 6,
  });
  assert.equal(qNearest.epoch, "2026-06-01T00:02:00.000Z");

  const qBracket = store.queryEvidence({
    kind: "bracket",
    seriesId: socNomId,
    epoch: "2026-06-01T00:02:30.000Z",
    decimalPlaces: 6,
  });
  assert.equal(qBracket.values.exactMatch, false);
  assert.equal(qBracket.values.lower.epoch, "2026-06-01T00:02:00.000Z");
  assert.equal(qBracket.values.upper.epoch, "2026-06-01T00:03:00.000Z");

  const qExtremumMin = store.queryEvidence({
    kind: "extremum",
    seriesId: socNomId,
    extremum: "min",
    decimalPlaces: 324,
  });
  assert.equal(qExtremumMin.value.split(".")[1].length, 324);

  const qExtremumMax = store.queryEvidence({
    kind: "extremum",
    seriesId: socNomId,
    extremum: "max",
    decimalPlaces: 4,
  });
  assert.ok(Number(qExtremumMax.value) >= Number(qExtremumMin.value));

  const qDiff = store.queryEvidence({
    kind: "difference",
    seriesId: socNomId,
    compareSeriesId: socHighId,
    decimalPlaces: 8,
  });
  assert.equal(qDiff.values.count, 6);
  assert.ok(qDiff.compareSourceDigest && qDiff.compareSourceDigest !== qDiff.sourceDigest);
  assert.ok(Number(qDiff.values.maxAbsDiff.value) > 0, "Higher load must change battery SOC");

  // Study Record creation, VERIFIED replay, Markdown export, and 1-byte tamper detection!
  const ppsNomOut = runPart1.receipt.outputs.find((o) => o.fileIdentifier === "$PPS");
  const ppsNomShardPath = path.join(runPart1.runDir, ppsNomOut.shardPath);
  const study = await store.createStudyRecord({
    studyId: "w6-eps-margin-study",
    title: "Wave 6 Nominal vs High-Load EPS Margin Study",
    question: "How does increasing base load from 25 W to 45 W impact LEO battery SOC over 300 s?",
    plan: "Execute spacecraft-resources WASM simulate_power_schedule for 25 W and 45 W loads in EME2000 and compute exact decimal SOC difference.",
    claims: [
      {
        claimId: "C1-SOC-DIFF",
        statement: `Nominal 25 W vs high-load 45 W max |SOC difference| is ${qDiff.values.maxAbsDiff.value} fraction.`,
        headlineMeasure: "battery_soc_difference",
        isForecast: true,
        dataAvailableUtc: "2026-06-01T00:00:00.000Z",
        evidenceReceipt: qDiff,
      },
    ],
    nonClaims: [
      "Does not model solar-array thermal degradation over multi-year lifetime.",
      "Does not account for eclipse-season beta-angle drift beyond the 300 s window.",
    ],
    artifactDigests: [
      { name: "pps-nominal", sha256: ppsNomOut.sha256, shardPath: ppsNomShardPath },
      {
        name: "pps-high-load",
        sha256: runHighLoad.receipt.outputs[0].sha256,
        shardPath: path.join(runHighLoad.runDir, runHighLoad.receipt.outputs[0].shardPath),
      },
    ],
  });

  const verifyClean = await store.verifyStudyReplay(study.studyId);
  assert.equal(verifyClean.AUDIT_STATUS, "VERIFIED");
  assert.equal(verifyClean.verifiedClaims, 1);
  assert.equal(verifyClean.verifiedArtifacts, 2);

  const mdExport = await store.exportStudyMarkdown(study.studyId);
  assert.equal(mdExport.AUDIT_STATUS, "VERIFIED");
  assert.ok(mdExport.markdown.includes(qDiff.receiptDigest));
  assert.ok(mdExport.markdown.includes("Explicit Non-Claims"));
  assert.ok(mdExport.markdown.includes("Forecast"));

  // Flip 1 byte in on-disk FlatBuffer shard -> MUST return TAMPERED!
  const origShardBytes = await fsp.readFile(ppsNomShardPath);
  const tamperedShard = Buffer.from(origShardBytes);
  tamperedShard[tamperedShard.length - 1] ^= 0x01;
  await fsp.writeFile(ppsNomShardPath, tamperedShard);
  const verifyTampered = await store.verifyStudyReplay(study.studyId);
  assert.equal(verifyTampered.AUDIT_STATUS, "TAMPERED");
  assert.ok(verifyTampered.mismatches.some((m) => m.code === "ARTIFACT_DISK_TAMPERED"));
  // Restore original shard bytes cleanly
  await fsp.writeFile(ppsNomShardPath, origShardBytes);
  assert.equal((await store.verifyStudyReplay(study.studyId)).AUDIT_STATUS, "VERIFIED");

  // Portable review slice export & independent verification + 1-byte tamper check
  const sliceDir = path.join(workRoot, "portable-slice");
  const sliceRes = await store.exportReviewSlice(
    {
      sliceId: "w6-slice-1",
      runIds: ["run-nom"],
      objectIds: ["w6-eps-nom"],
      epochStart: "2026-06-01T00:01:00.000Z",
      epochEnd: "2026-06-01T00:04:00.000Z",
      receipts: [qExact],
    },
    sliceDir,
  );
  assert.ok(sliceRes.shardCount >= 1);
  assert.equal((await verifyReviewSlice(sliceDir)).AUDIT_STATUS, "VERIFIED");

  // Tamper 1 byte in portable slice data file
  const sliceDataPath = path.join(sliceDir, "slice-data.json");
  const sliceRaw = await fsp.readFile(sliceDataPath);
  await fsp.writeFile(sliceDataPath, Buffer.concat([sliceRaw, Buffer.from(" ")]));
  assert.equal((await verifyReviewSlice(sliceDir)).AUDIT_STATUS, "TAMPERED");

  store.close();
  console.log("  PASS Deliverable 1 (module-runner + review-store + 1-byte tamper + portable slice)");
  metrics.deliverable1 = {
    adcsContinuationBitIdentical: true,
    stateHashSha256: gnc100Info.stateHashSha256,
    evidenceKindsVerified: 6,
    maxDecimalTruncationVerified: 324,
    studyTamperDetected: true,
  };

  // =========================================================================
  console.log("=== [2/3] Deliverable 2: sdn-mcp-server (v0.2.0 unified MCP + durable ledger) ===");
  assert.equal(SERVER_VERSION, "0.2.0");

  const mcpStateDir = path.join(workRoot, "mcp-state");
  let fakeNowMs = Date.now();
  const ledger = new DurableOperationLedger(mcpStateDir, { nowFn: () => fakeNowMs });
  const mcpServer = createServer(new SdnClient({ baseUrl: "http://127.0.0.1:59999" }), {
    moduleRoots: [modulesRoot],
    stateDir: mcpStateDir,
    ledger,
  });
  const [clientTransport, serverTransport] = InMemoryTransport.createLinkedPair();
  const mcpClient = new Client({ name: "wave6-e2e-client", version: "1.0.0" });
  await Promise.all([mcpServer.connect(serverTransport), mcpClient.connect(clientTransport)]);

  const callJson = async (name, args = {}) => {
    const res = await mcpClient.callTool({ name, arguments: args });
    const text = res.content?.[0]?.text ?? "";
    let parsed;
    try {
      parsed = JSON.parse(text);
    } catch {
      parsed = { raw: text };
    }
    return { isError: Boolean(res.isError), data: parsed, text };
  };

  // Dynamic capability discovery (zero hardcoded data)
  const caps = await callJson("sdn_describe_capabilities");
  assert.equal(caps.isError, false);
  assert.ok(caps.data.discovered_count >= 2);
  const discoveredIds = caps.data.modules.map((m) => m.pluginId);
  assert.ok(discoveredIds.includes("com.digitalarsenal.gnc.adcs-controllers"));
  assert.ok(discoveredIds.includes("com.digitalarsenal.analysis.spacecraft-resources"));

  // List saved queries
  const mcpQueries = await callJson("sdn_list_saved_queries");
  assert.equal(mcpQueries.isError, false);
  assert.ok(mcpQueries.data.count >= 3);

  // Safe scenario validation via MCP
  const mcpVal = await callJson("sdn_validate_scenario", { scenario: twoStepScenario });
  assert.equal(mcpVal.isError, false);
  assert.equal(mcpVal.data.ok, true);
  assert.equal(mcpVal.data.executedWasm, false);
  const scenarioDigest = mcpVal.data.scenarioDigest;

  // sdn_start_run REFUSED without grant
  const noGrantRes = await callJson("sdn_start_run", { scenario: twoStepScenario });
  assert.equal(noGrantRes.isError, true);
  assert.equal(noGrantRes.data.error, "APPROVAL_GRANT_REQUIRED");

  // Issue grant for WRONG digest -> REFUSED
  const wrongGrant = await callJson("sdn_issue_approval_grant", {
    content_sha256: "f".repeat(64),
    ttl_seconds: 60,
    max_uses: 1,
  });
  assert.equal(wrongGrant.isError, false);
  const mismatchRes = await callJson("sdn_start_run", {
    scenario: twoStepScenario,
    approval_grant_id: wrongGrant.data.grantId,
  });
  assert.equal(mismatchRes.isError, true);
  assert.equal(mismatchRes.data.error, "GRANT_DIGEST_MISMATCH");

  // Issue expired grant -> REFUSED after TTL passes
  const shortGrant = await callJson("sdn_issue_approval_grant", {
    content_sha256: scenarioDigest,
    ttl_seconds: 10,
    max_uses: 1,
  });
  assert.equal(shortGrant.isError, false);
  fakeNowMs += 15_000;
  const expiredRes = await callJson("sdn_start_run", {
    scenario: twoStepScenario,
    approval_grant_id: shortGrant.data.grantId,
  });
  assert.equal(expiredRes.isError, true);
  assert.equal(expiredRes.data.error, "GRANT_EXPIRED");

  // Issue valid content-bound 1-use grant -> SUCCEEDS via real WasmEdge!
  const validGrant = await callJson("sdn_issue_approval_grant", {
    content_sha256: scenarioDigest,
    ttl_seconds: 300,
    max_uses: 1,
  });
  assert.equal(validGrant.isError, false);
  assert.equal(validGrant.data.remainingUses, 1);

  const started = await callJson("sdn_start_run", {
    scenario: twoStepScenario,
    approval_grant_id: validGrant.data.grantId,
    idempotency_key: "w6-idem-1",
    wait: true,
  });
  assert.equal(started.isError, false);
  assert.equal(started.data.run.status, "completed");
  const mcpRunId = started.data.run.runId;

  // Idempotent replay with same key returns existing run
  const idemReplay = await callJson("sdn_start_run", {
    scenario: twoStepScenario,
    approval_grant_id: validGrant.data.grantId,
    idempotency_key: "w6-idem-1",
  });
  assert.equal(idemReplay.isError, false);
  assert.equal(idemReplay.data.idempotent_replay, true);
  assert.equal(idemReplay.data.run.runId, mcpRunId);

  // Exhausted grant with new idempotency key -> REFUSED
  const exhaustedRes = await callJson("sdn_start_run", {
    scenario: twoStepScenario,
    approval_grant_id: validGrant.data.grantId,
    idempotency_key: "w6-idem-2",
  });
  assert.equal(exhaustedRes.isError, true);
  assert.equal(exhaustedRes.data.error, "GRANT_EXHAUSTED");

  // Poll durable run
  const polled = await callJson("sdn_poll_run", { run_id: mcpRunId });
  assert.equal(polled.isError, false);
  assert.equal(polled.data.run.status, "completed");
  assert.equal(polled.data.run.deterministicDigest, runPart1.receipt.deterministicDigest);

  // Continuation handoff via MCP
  const mcpHandoff = await callJson("sdn_handoff_scenario", {
    run_id: mcpRunId,
    handoff_spec: {
      fromStepId: "adcs_part1",
      stepsPerCall: 60,
      epochStart: "2026-06-01T00:00:20.000Z",
      epochEnd: "2026-06-01T00:00:50.000Z",
    },
  });
  assert.equal(mcpHandoff.isError, false);
  assert.equal(mcpHandoff.data.validation.ok, true);
  assert.equal(mcpHandoff.data.provenance.parentDeterministicDigest, runPart1.receipt.deterministicDigest);

  // Direct local WASM module invocation via MCP (zero JS physics)
  const directInvoke = await callJson("sdn_invoke_analysis_module", {
    plugin_id: "com.digitalarsenal.gnc.adcs-controllers",
    method_id: "step_gnc_loop",
    inputs: [
      {
        port_id: "invocation",
        schema_name: "GNC.fbs",
        file_identifier: "$GNC",
        payload_base64: Buffer.from(gnc40Bytes).toString("base64"),
      },
    ],
  });
  assert.equal(directInvoke.isError, false);
  assert.equal(directInvoke.data.statusCode, 0);
  assert.equal(directInvoke.data.outputs[0].fileIdentifier, "$GNC");
  const directGncBytes = Buffer.from(directInvoke.data.outputs[0].payload_base64, "base64");
  const directGncInfo = inspectGncFlatBuffer(directGncBytes);
  assert.equal(directGncInfo.checkpointBytes.byteLength, 728);

  // Scientific review query via MCP (exact + extremum + decimal truncation)
  const mcpEvidence = await callJson("sdn_review_query", {
    kind: "extremum",
    run_id: mcpRunId,
    object_id: "w6-eps-nom",
    series_name: "battery_soc",
    extremum: "min",
    decimal_places: 12,
  });
  assert.equal(mcpEvidence.isError, false);
  assert.equal(mcpEvidence.data.value.split(".")[1].length, 12);
  assert.match(mcpEvidence.data.receiptDigest, /^[0-9a-f]{64}$/);

  // Create study in MCP's review store, verify VERIFIED + export Markdown + detect 1-byte tamper via MCP!
  const mcpStore = new ReviewStore(path.join(mcpStateDir, "review-store.sqlite"));
  const mcpPpsOut = polled.data.run.receipt.outputs.find((o) => o.fileIdentifier === "$PPS");
  const mcpShardPath = path.join(polled.data.run.runDir, mcpPpsOut.shardPath);
  const mcpStudy = await mcpStore.createStudyRecord({
    studyId: "mcp-study-1",
    title: "MCP Audited EPS Study",
    question: "What is minimum battery SOC over the 300 s LEO pass?",
    plan: "Run spacecraft-resources WASM via grant-gated MCP pipeline and query extremum min.",
    claims: [
      {
        claimId: "MCP-C1",
        statement: `Minimum SOC is ${mcpEvidence.data.value}.`,
        isForecast: true,
        dataAvailableUtc: "2026-06-01T00:00:00.000Z",
        evidenceReceipt: mcpEvidence.data,
      },
    ],
    nonClaims: ["Single-orbit nominal case only."],
    artifactDigests: [{ name: "mcp-pps", sha256: mcpPpsOut.sha256, shardPath: mcpShardPath }],
  });
  mcpStore.close();

  const mcpVerifyOk = await callJson("sdn_verify_study_replay", { study_id: mcpStudy.studyId });
  assert.equal(mcpVerifyOk.isError, false);
  assert.equal(mcpVerifyOk.data.AUDIT_STATUS, "VERIFIED");

  const mcpReport = await callJson("sdn_export_study_report", { study_id: mcpStudy.studyId });
  assert.equal(mcpReport.isError, false);
  assert.ok(mcpReport.data.markdown.includes(mcpEvidence.data.receiptDigest));

  // Tamper 1 byte in MCP run's shard -> sdn_verify_study_replay MUST return TAMPERED!
  const mcpOrigShard = await fsp.readFile(mcpShardPath);
  const mcpBadShard = Buffer.from(mcpOrigShard);
  mcpBadShard[0] ^= 0x01;
  await fsp.writeFile(mcpShardPath, mcpBadShard);
  const mcpVerifyTampered = await callJson("sdn_verify_study_replay", { study_id: mcpStudy.studyId });
  assert.equal(mcpVerifyTampered.isError, false);
  assert.equal(mcpVerifyTampered.data.AUDIT_STATUS, "TAMPERED");

  await mcpClient.close();
  console.log("  PASS Deliverable 2 (sdn-mcp-server v0.2.0 + grant gating + durable run + tamper audit)");
  metrics.deliverable2 = {
    serverVersion: SERVER_VERSION,
    discoveredModules: caps.data.discovered_count,
    grantEnforcementVerified: ["missing", "digest_mismatch", "expired", "exhausted", "valid"],
    mcpStudyTamperDetected: true,
  };

  // =========================================================================
  console.log("=== [3/3] Deliverable 3: sdn-xtce (FSW kit, cFS UDP bridge, Yamcs ops gateway) ===");

  // 3A. FSW Authoring Kit: scaffold + inspect + validate + deterministic smoke receipt
  const fswDir = path.join(workRoot, "fsw-attitude-guard");
  const scaffold = xtce.scaffoldFswModule({
    outputDir: fswDir,
    pluginId: "com.digitalarsenal.gnc.attitude-guard",
    name: "Attitude Guard FSW",
    version: "0.1.0",
    methodId: "step_attitude_guard",
    includeModuleConfigPort: true,
  });
  assert.equal(scaffold.files.length, 4);

  const inspected = xtce.inspectFswModule(fswDir);
  assert.equal(inspected.hasGncInputPort, true);
  assert.equal(inspected.hasGncOutputPort, true);
  assert.equal(inspected.hasMcfgPort, true);
  assert.equal(inspected.threadModel, "wasi-sequential");

  const fswVal = xtce.validateFswModule(fswDir);
  assert.equal(fswVal.ok, true, `FSW validation failed: ${fswVal.errors.join("; ")}`);

  const receipt1 = xtce.buildFswSmokeReceipt(fswDir, {
    outputPath: path.join(workRoot, "fsw-smoke-receipt.json"),
  });
  const receipt2 = xtce.buildFswSmokeReceipt(fswDir);
  assert.equal(receipt1.receiptDigest, receipt2.receiptDigest);
  assert.match(receipt1.receiptDigest, /^[0-9a-f]{64}$/);

  // Negative check: corrupt manifest threadModel -> validation must fail
  const badFswDir = path.join(workRoot, "fsw-invalid");
  xtce.scaffoldFswModule({
    outputDir: badFswDir,
    pluginId: "com.digitalarsenal.gnc.bad-fsw",
    name: "Bad FSW",
  });
  const badManifestPath = path.join(badFswDir, "plugin-manifest.json");
  const badManifest = JSON.parse(await fsp.readFile(badManifestPath, "utf8"));
  badManifest.threadModel = "invalid-model";
  await fsp.writeFile(badManifestPath, JSON.stringify(badManifest, null, 2));
  assert.equal(xtce.validateFswModule(badFswDir).ok, false);

  // 3B. Live localhost UDP loopback NASA cFS 7.0.1 CCSDS 133.0-B-2 Space Packet round-trip
  const bridgeTx = new xtce.CfsUdpBridge();
  const bridgeRx = new xtce.CfsUdpBridge();
  const txAddr = await bridgeTx.start(0, "127.0.0.1");
  const rxAddr = await bridgeRx.start(0, "127.0.0.1");

  // Frame REAL WasmEdge $GNC output bytes into a CCSDS+cFS Space Packet!
  const framedGncPacket = xtce.frameSdsForCfs({
    apid: 0x1a2,
    packetType: 0, // TM
    sequenceCount: 42,
    functionCode: 7,
    timestampSeconds: 1780272000,
    timestampSubseconds: 0x4000,
    fileIdentifier: "$GNC",
    payload: directGncBytes,
  });

  // Verify checksum corruption detection
  const corruptedPacket = framedGncPacket.slice();
  corruptedPacket[corruptedPacket.length - 1] ^= 0xff;
  assert.throws(() => xtce.decodeCcsdsCfsPacket(corruptedPacket), /checksum mismatch/);

  // Verify non-loopback host refusal
  await assert.rejects(
    bridgeTx.sendRawBytes(framedGncPacket, rxAddr.port, "198.51.100.1"),
    /loopback/,
  );

  const rxWait = bridgeRx.waitForPacket(3000);
  await bridgeTx.sendRawBytes(framedGncPacket, rxAddr.port, "127.0.0.1");
  const rxEvent = await rxWait;
  const unframed = xtce.unframeSdsFromCfs(rxEvent.rawBytes);
  assert.equal(unframed.checksumValid, true);
  assert.equal(unframed.apid, 0x1a2);
  assert.equal(unframed.functionCode, 7);
  assert.equal(unframed.sequenceCount, 42);
  assert.equal(unframed.fileIdentifier, "$GNC");
  assert.equal(sha256Hex(unframed.payload), sha256Hex(directGncBytes));

  // 3C. Yamcs XTCE Ops Gateway: policy gate + live cFS dispatch + persistent at-most-once ledger reload
  const sampleXtceXml = await fsp.readFile(
    path.join(repoRoot, "packages/sdn-xtce/samples/example-spacecraft.xml"),
    "utf8",
  );
  const operatorSecret = "ops-flight-director-token-w6-test";
  const policy = xtce.createCommandPolicyFromXtce(sampleXtceXml, {
    authorizedOperators: [
      {
        operatorId: "flight-director-1",
        tokenSha256: xtce.hashOperatorToken(operatorSecret),
        roles: ["command"],
      },
    ],
    initialInterlocks: ["SAFE_MODE_LOCK"],
  });
  // Ensure explicit bounded thruster burn command rule exists in policy
  policy.allowedCommands["EXECUTE_SLEW_BURN"] = {
    commandName: "EXECUTE_SLEW_BURN",
    apid: 0x205,
    functionCode: 3,
    arguments: {
      DELTA_V_MM_S: { type: "number", min: 1.0, max: 500.0, required: true },
      MODE: { type: "enum", allowedValues: ["NOMINAL", "BACKUP"], required: true },
    },
    blockedByInterlocks: ["SAFE_MODE_LOCK"],
  };

  const yamcsLedgerPath = path.join(workRoot, "yamcs-command-ledger.jsonl");
  const gateway1 = new xtce.YamcsOpsGateway({
    ledgerPath: yamcsLedgerPath,
    policy,
    cfsDispatch: { bridge: bridgeTx, targetPort: rxAddr.port, targetHost: "127.0.0.1" },
  });

  // 1) Unauthorized operator refused
  const decAuth = await gateway1.submitCommand({
    commandId: "cmd-001",
    commandName: "EXECUTE_SLEW_BURN",
    arguments: { DELTA_V_MM_S: 25.0, MODE: "NOMINAL" },
    operatorToken: "wrong-token",
  });
  assert.equal(decAuth.admitted, false);
  assert.equal(decAuth.status, "UNAUTHORIZED_OPERATOR");

  // 2) Non-allowlisted command refused
  const decAllow = await gateway1.submitCommand({
    commandId: "cmd-002",
    commandName: "FORMAT_FLIGHT_FLASH",
    arguments: {},
    operatorToken: operatorSecret,
  });
  assert.equal(decAllow.admitted, false);
  assert.equal(decAllow.status, "COMMAND_NOT_ALLOWLISTED");

  // 3) Safety interlock active refused
  const decInterlock = await gateway1.submitCommand({
    commandId: "cmd-003",
    commandName: "EXECUTE_SLEW_BURN",
    arguments: { DELTA_V_MM_S: 25.0, MODE: "NOMINAL" },
    operatorToken: operatorSecret,
  });
  assert.equal(decInterlock.admitted, false);
  assert.equal(decInterlock.status, "SAFETY_INTERLOCK_ACTIVE");

  // Clear interlock, test parameter range violation refused
  gateway1.setInterlock("SAFE_MODE_LOCK", false);
  const decRange = await gateway1.submitCommand({
    commandId: "cmd-004",
    commandName: "EXECUTE_SLEW_BURN",
    arguments: { DELTA_V_MM_S: 9999.0, MODE: "NOMINAL" },
    operatorToken: operatorSecret,
  });
  assert.equal(decRange.admitted, false);
  assert.equal(decRange.status, "PARAMETER_OUT_OF_BOUNDS");

  // 4) Valid command ADMITTED + dispatched over live cFS UDP loopback!
  const cmdRxWait = bridgeRx.waitForPacket(3000);
  const decAdmitted = await gateway1.submitCommand({
    commandId: "cmd-burn-001",
    commandName: "EXECUTE_SLEW_BURN",
    arguments: { DELTA_V_MM_S: 42.5, MODE: "NOMINAL" },
    operatorToken: operatorSecret,
  });
  assert.equal(decAdmitted.admitted, true);
  assert.equal(decAdmitted.status, "ADMITTED");
  assert.match(decAdmitted.commandFrameSha256, /^[0-9a-f]{64}$/);
  const cmdUdpEvent = await cmdRxWait;
  assert.equal(cmdUdpEvent.packet.checksumValid, true);
  assert.equal(cmdUdpEvent.packet.apid, 0x205);
  assert.equal(cmdUdpEvent.packet.sdsFormat, "$XTC");
  assert.equal(sha256Hex(cmdUdpEvent.packet.payload), decAdmitted.commandFrameSha256);

  // 5) Immediate duplicate commandId replay REFUSED
  const decDupInMem = await gateway1.submitCommand({
    commandId: "cmd-burn-001",
    commandName: "EXECUTE_SLEW_BURN",
    arguments: { DELTA_V_MM_S: 42.5, MODE: "NOMINAL" },
    operatorToken: operatorSecret,
  });
  assert.equal(decDupInMem.admitted, false);
  assert.equal(decDupInMem.status, "DUPLICATE_COMMAND_REJECTED");

  // 6) Reload brand-new YamcsOpsGateway from disk -> duplicate commandId STILL REFUSED!
  const gatewayReloaded = new xtce.YamcsOpsGateway({
    ledgerPath: yamcsLedgerPath,
    policy,
  });
  const decDupAfterReload = await gatewayReloaded.submitCommand({
    commandId: "cmd-burn-001",
    commandName: "EXECUTE_SLEW_BURN",
    arguments: { DELTA_V_MM_S: 42.5, MODE: "NOMINAL" },
    operatorToken: operatorSecret,
  });
  assert.equal(decDupAfterReload.admitted, false);
  assert.equal(decDupAfterReload.status, "DUPLICATE_COMMAND_REJECTED");
  assert.equal(decDupAfterReload.originalRecord?.commandFrameSha256, decAdmitted.commandFrameSha256);

  const integrity = gatewayReloaded.verifyLedgerIntegrity();
  assert.equal(integrity.ok, true);
  assert.equal(integrity.entryCount, 7);

  await bridgeTx.close();
  await bridgeRx.close();

  console.log(
    `  PASS Deliverable 3 (FSW kit + live cFS UDP ${txAddr.port}->${rxAddr.port} + Yamcs at-most-once reload)`,
  );
  metrics.deliverable3 = {
    fswSmokeReceiptDigest: receipt1.receiptDigest,
    cfsUdpLoopbackBytes: framedGncPacket.byteLength,
    yamcsLedgerEntries: integrity.entryCount,
    yamcsReplayRejectedAfterReload: true,
  };

  console.log("\nWAVE6 PLATFORM E2E: PASS");
  console.log(JSON.stringify(metrics, null, 2));
} finally {
  await fsp.rm(workRoot, { recursive: true, force: true });
}
