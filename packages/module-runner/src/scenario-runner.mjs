/**
 * Headless $SCN Scenario Orchestrator & Deterministic Continuation Handoffs.
 *
 * Implements:
 * - validateScenarioSafe(spec, options): zero-execution static validator verifying
 *   scenario ID, epochs, explicit reference frames, module artifact paths/manifests,
 *   port types, and input SHA-256 digests without loading or executing WASM.
 * - runScenarioPipeline(spec, options): executes multi-step module pipelines via
 *   real WasmEdge / createModuleRunner invocations, persists content-addressed
 *   FlatBuffer shards using symlink-safe O_NOFOLLOW writes, and writes a
 *   deterministic run-receipt.json.
 * - createContinuationHandoff(runDir, handoffSpec): extracts a deterministic
 *   checkpoint (e.g. $GNC CHECKPOINT_BYTES / terminal state) from a completed run
 *   into a new validated continuation scenario with parent-run provenance digest
 *   and epoch continuity enforcement.
 *
 * ZERO JS/TS physics: all dynamics/astrodynamics execute exclusively inside
 * compiled WASM modules.
 */
import fs from "node:fs";
import fsp from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { performance } from "node:perf_hooks";
import { Builder, ByteBuffer } from "flatbuffers";

import { createModuleRunner } from "./runner.js";
import {
  canonicalDigest,
  canonicalJson,
  ensureDirNoFollow,
  readFileNoFollow,
  sha256Hex,
  writeFileNoFollow,
  writeJsonNoFollow,
} from "./fs-safe.mjs";

export { canonicalDigest, canonicalJson, sha256Hex };

const WASM_MAGIC = Uint8Array.from([0x00, 0x61, 0x73, 0x6d]);
const SCENARIO_ID_RE = /^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$/;
const SHA256_HEX_RE = /^[0-9a-f]{64}$/;

const CANONICAL_REFERENCE_FRAMES = new Set([
  "EME2000",
  "GCRF",
  "ICRF",
  "ITRF",
  "ITRF93",
  "ITRF2000",
  "ITRF2014",
  "ITRF2020",
  "TEME",
  "TOD",
  "MOD",
  "J2000",
  "ECI",
  "ECEF",
  "RIC",
  "LVLH",
  "RTN",
  "VNC",
  "NTW",
  "BODY",
  "NED",
  "ENU",
  "SEZ",
  "TOPO",
  "HELIO_ICRF",
  "MOON_ME",
  "MOON_PA",
]);

const FORBIDDEN_IMPLICIT_FRAMES = new Set([
  "",
  "DEFAULT",
  "AUTO",
  "UNKNOWN",
  "UNSPECIFIED",
  "IMPLICIT",
  "NONE",
]);

/** Read 4-byte ASCII FlatBuffer file identifier at bytes [4..8], or null. */
export function readFlatBufferIdentifier(bytes) {
  if (!bytes || bytes.byteLength < 8) return null;
  const u8 = bytes instanceof Uint8Array ? bytes : new Uint8Array(bytes);
  let id = "";
  for (let i = 4; i < 8; i++) {
    const code = u8[i];
    if (code < 0x20 || code > 0x7e) return null;
    id += String.fromCharCode(code);
  }
  return id;
}

function isValidIsoEpoch(value) {
  if (typeof value !== "string" || value.trim().length === 0) return false;
  // Require explicit ISO-8601 date + time with timezone offset or Z
  if (!/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$/.test(value.trim())) {
    return false;
  }
  return Number.isFinite(Date.parse(value));
}

function isExplicitReferenceFrame(frame) {
  if (typeof frame !== "string") return false;
  const trimmed = frame.trim();
  const upper = trimmed.toUpperCase();
  if (FORBIDDEN_IMPLICIT_FRAMES.has(upper)) return false;
  if (CANONICAL_REFERENCE_FRAMES.has(upper)) return true;
  if (/^RFM:[A-Za-z0-9_.-]+$/.test(trimmed)) return true;
  return false;
}

function decodeInputBytesSyncOrInline(input, baseDir) {
  if (input.payloadBytes instanceof Uint8Array) {
    return input.payloadBytes;
  }
  if (Array.isArray(input.payloadBytes)) {
    return Uint8Array.from(input.payloadBytes);
  }
  if (typeof input.payloadBase64 === "string") {
    const buf = Buffer.from(input.payloadBase64, "base64");
    return new Uint8Array(buf.buffer, buf.byteOffset, buf.byteLength);
  }
  if (typeof input.payloadPath === "string") {
    return null; // resolved asynchronously via readFileNoFollow
  }
  return null;
}

async function resolveInputBytes(input, baseDir) {
  const inline = decodeInputBytesSyncOrInline(input, baseDir);
  if (inline) return inline;
  if (typeof input.payloadPath === "string") {
    const resolved = path.isAbsolute(input.payloadPath)
      ? input.payloadPath
      : path.resolve(baseDir, input.payloadPath);
    return readFileNoFollow(resolved);
  }
  return null;
}

function findManifestPathForModule(modulePath, explicitManifestPath, baseDir) {
  if (explicitManifestPath) {
    return path.isAbsolute(explicitManifestPath)
      ? explicitManifestPath
      : path.resolve(baseDir, explicitManifestPath);
  }
  const modDir = path.dirname(modulePath);
  const candidates = [
    path.join(modDir, "plugin-manifest.json"),
    path.resolve(modDir, "..", "plugin-manifest.json"),
    path.resolve(modDir, "..", "..", "plugin-manifest.json"),
  ];
  for (const c of candidates) {
    if (fs.existsSync(c)) return c;
  }
  return null;
}

function portAllowedTypes(port) {
  const out = [];
  for (const ts of port?.acceptedTypeSets ?? []) {
    for (const t of ts?.allowedTypes ?? []) {
      out.push(t);
    }
  }
  return out;
}

/**
 * Compute deterministic SHA-256 digest of a scenario specification (excluding
 * transient runtime-only hints).
 */
export function computeScenarioDigest(spec) {
  const normalized = {
    schemaVersion: spec.schemaVersion ?? "sdn-scenario/v1",
    scenarioId: spec.scenarioId,
    epochStart: spec.epochStart,
    epochEnd: spec.epochEnd ?? null,
    referenceFrame: spec.referenceFrame,
    parentRun: spec.parentRun ?? null,
    steps: (spec.steps ?? []).map((step) => ({
      stepId: step.stepId,
      modulePath: step.modulePath,
      manifestPath: step.manifestPath ?? null,
      methodId: step.methodId,
      wasmSha256: step.wasmSha256 ?? step.expectedWasmSha256 ?? null,
      inputs: (step.inputs ?? []).map((inp) => ({
        portId: inp.portId,
        schemaName: inp.schemaName ?? null,
        fileIdentifier: inp.fileIdentifier ?? null,
        wireFormat: inp.wireFormat ?? "flatbuffer",
        sha256: inp.sha256 ?? null,
        payloadBase64: inp.payloadBase64 ?? null,
        payloadPath: inp.payloadPath ?? null,
        fromStep: inp.fromStep ?? null,
      })),
    })),
  };
  return canonicalDigest(normalized);
}

/**
 * Pure FlatBuffer inspection of canonical SDS $GNC (SDS 1.329.0) record.
 * Extracts metadata, telemetry scalars, STATE_HASH_SHA256, and raw CHECKPOINT_BYTES
 * directly from the FlatBuffer vtable — zero JS physics.
 */
export function inspectGncFlatBuffer(bytes) {
  const u8 = bytes instanceof Uint8Array ? bytes : new Uint8Array(bytes);
  const ident = readFlatBufferIdentifier(u8);
  if (ident !== "$GNC") {
    throw new Error(`Expected $GNC FlatBuffer identifier, got ${JSON.stringify(ident)}`);
  }
  const bb = new ByteBuffer(u8);
  const rootPos = bb.readInt32(bb.position()) + bb.position();

  const readString = (vtableOff) => {
    const off = bb.__offset(rootPos, vtableOff);
    return off ? bb.__string(rootPos + off) : null;
  };
  const readInt8 = (vtableOff, def = 0) => {
    const off = bb.__offset(rootPos, vtableOff);
    return off ? bb.readInt8(rootPos + off) : def;
  };
  const readInt64 = (vtableOff, def = 0n) => {
    const off = bb.__offset(rootPos, vtableOff);
    return off ? bb.readInt64(rootPos + off) : def;
  };
  const readFloat64 = (vtableOff, def = 0.0) => {
    const off = bb.__offset(rootPos, vtableOff);
    return off ? bb.readFloat64(rootPos + off) : def;
  };

  let checkpointBytes = null;
  const cpOff = bb.__offset(rootPos, 62);
  if (cpOff) {
    const vecStart = bb.__vector(rootPos + cpOff);
    const vecLen = bb.__vector_len(rootPos + cpOff);
    checkpointBytes = new Uint8Array(u8.buffer, u8.byteOffset + vecStart, vecLen).slice();
  }

  return {
    fileIdentifier: "$GNC",
    invocationId: readString(4),
    objectId: readString(6),
    stackId: readString(8),
    profileId: readString(10),
    envelopeKind: readInt8(12, 3),
    attitudeLaw: readInt8(14, 0),
    pointingRef: readInt8(16, 0),
    gateStatus: readInt8(18, 0),
    activeMode: readString(20),
    invocationTimeNs: readInt64(22, 0n),
    dtS: readFloat64(24, 0.0),
    thrustAlignTolRad: readFloat64(26, 0.0),
    pointingErrorRad: readFloat64(28, 0.0),
    fuelReserveMinKg: readFloat64(30, 0.0),
    keepOutRadiusM: readFloat64(32, 0.0),
    burnRequested: readInt8(34, 0) !== 0,
    burnApplied: readInt8(36, 0) !== 0,
    cmdAccelEciM_s2: [readFloat64(38, 0.0), readFloat64(40, 0.0), readFloat64(42, 0.0)],
    cmdTorqueBodyNm: [readFloat64(44, 0.0), readFloat64(46, 0.0), readFloat64(48, 0.0)],
    stateHashSha256: readString(50),
    errorCode: readString(52),
    errorMessage: readString(54),
    checkpointBytes,
    checkpointSha256: checkpointBytes ? sha256Hex(checkpointBytes) : null,
  };
}

/**
 * Pure FlatBuffer framing helper for canonical SDS $GNC (SDS 1.329.0) step invocation.
 * Encodes fields + optional raw CHECKPOINT_BYTES — zero JS physics.
 */
export function encodeGncInvocationFlatBuffer(fields = {}) {
  const b = new Builder(2048);
  const str = (v) => (typeof v === "string" && v.length > 0 ? b.createString(v) : 0);

  const invocationIdOff = str(fields.invocationId ?? fields.INVOCATION_ID);
  const objectIdOff = str(fields.objectId ?? fields.OBJECT_ID);
  const stackIdOff = str(fields.stackId ?? fields.STACK_ID);
  const profileIdOff = str(fields.profileId ?? fields.PROFILE_ID);
  const activeModeOff = str(fields.activeMode ?? fields.ACTIVE_MODE);
  const stateHashOff = str(fields.stateHashSha256 ?? fields.STATE_HASH_SHA256);
  const errorCodeOff = str(fields.errorCode ?? fields.ERROR_CODE);
  const errorMsgOff = str(fields.errorMessage ?? fields.ERROR_MESSAGE);

  const cpRaw = fields.checkpointBytes ?? fields.CHECKPOINT_BYTES ?? null;
  let cpOff = 0;
  if (cpRaw && cpRaw.length > 0) {
    const u8 = cpRaw instanceof Uint8Array ? cpRaw : Uint8Array.from(cpRaw);
    b.startVector(1, u8.length, 1);
    for (let i = u8.length - 1; i >= 0; i--) {
      b.addInt8(u8[i]);
    }
    cpOff = b.endVector();
  }

  b.startObject(30);
  if (invocationIdOff) b.addFieldOffset(0, invocationIdOff, 0);
  if (objectIdOff) b.addFieldOffset(1, objectIdOff, 0);
  if (stackIdOff) b.addFieldOffset(2, stackIdOff, 0);
  if (profileIdOff) b.addFieldOffset(3, profileIdOff, 0);
  b.addFieldInt8(4, fields.envelopeKind ?? fields.ENVELOPE_KIND ?? 2, 3); // default STEP_INPUT=2
  b.addFieldInt8(5, fields.attitudeLaw ?? fields.ATTITUDE_LAW ?? 0, 0);
  b.addFieldInt8(6, fields.pointingRef ?? fields.POINTING_REF ?? 0, 0);
  b.addFieldInt8(7, fields.gateStatus ?? fields.GATE_STATUS ?? 0, 0);
  if (activeModeOff) b.addFieldOffset(8, activeModeOff, 0);
  b.addFieldInt64(9, BigInt(fields.invocationTimeNs ?? fields.INVOCATION_TIME_NS ?? 0n), 0n);
  b.addFieldFloat64(10, Number(fields.dtS ?? fields.DT_S ?? 0.0), 0.0);
  b.addFieldFloat64(11, Number(fields.thrustAlignTolRad ?? fields.THRUST_ALIGN_TOL_RAD ?? 0.0), 0.0);
  b.addFieldFloat64(12, Number(fields.pointingErrorRad ?? fields.POINTING_ERROR_RAD ?? 0.0), 0.0);
  b.addFieldFloat64(13, Number(fields.fuelReserveMinKg ?? fields.FUEL_RESERVE_MIN_KG ?? 0.0), 0.0);
  b.addFieldFloat64(14, Number(fields.keepOutRadiusM ?? fields.KEEP_OUT_RADIUS_M ?? 0.0), 0.0);
  b.addFieldInt8(15, fields.burnRequested ?? fields.BURN_REQUESTED ? 1 : 0, 0);
  b.addFieldInt8(16, fields.burnApplied ?? fields.BURN_APPLIED ? 1 : 0, 0);
  const accel = fields.cmdAccelEciM_s2 ?? [
    fields.CMD_ACCEL_ECI_X_M_S2 ?? 0.0,
    fields.CMD_ACCEL_ECI_Y_M_S2 ?? 0.0,
    fields.CMD_ACCEL_ECI_Z_M_S2 ?? 0.0,
  ];
  b.addFieldFloat64(17, Number(accel[0] ?? 0.0), 0.0);
  b.addFieldFloat64(18, Number(accel[1] ?? 0.0), 0.0);
  b.addFieldFloat64(19, Number(accel[2] ?? 0.0), 0.0);
  const torque = fields.cmdTorqueBodyNm ?? [
    fields.CMD_TORQUE_BODY_X_NM ?? 0.0,
    fields.CMD_TORQUE_BODY_Y_NM ?? 0.0,
    fields.CMD_TORQUE_BODY_Z_NM ?? 0.0,
  ];
  b.addFieldFloat64(20, Number(torque[0] ?? 0.0), 0.0);
  b.addFieldFloat64(21, Number(torque[1] ?? 0.0), 0.0);
  b.addFieldFloat64(22, Number(torque[2] ?? 0.0), 0.0);
  if (stateHashOff) b.addFieldOffset(23, stateHashOff, 0);
  if (errorCodeOff) b.addFieldOffset(24, errorCodeOff, 0);
  if (errorMsgOff) b.addFieldOffset(25, errorMsgOff, 0);
  if (cpOff) b.addFieldOffset(29, cpOff, 0);

  const root = b.endObject();
  b.finish(root, "$GNC");
  return b.asUint8Array().slice();
}

/**
 * Patch ONLY the `stepsPerCall` uint32 header field (offset 12) in a GNC1 v1
 * binary checkpoint buffer for continuation runs — zero physics, pure framing.
 */
export function patchGncCheckpointStepsPerCall(checkpointBytes, stepsPerCall) {
  const u8 = new Uint8Array(checkpointBytes).slice();
  if (
    u8.byteLength < 16 ||
    u8[0] !== 0x47 ||
    u8[1] !== 0x4e ||
    u8[2] !== 0x43 ||
    u8[3] !== 0x31
  ) {
    throw new Error("Checkpoint buffer does not carry GNC1 v1 header magic");
  }
  if (!Number.isInteger(stepsPerCall) || stepsPerCall < 1) {
    throw new RangeError(`stepsPerCall must be a positive integer, got ${stepsPerCall}`);
  }
  const dv = new DataView(u8.buffer, u8.byteOffset, u8.byteLength);
  dv.setUint32(12, stepsPerCall, true);
  return u8;
}

/**
 * Zero-execution static scenario validator.
 *
 * Verifies scenario ID, epochs, explicit reference frames, parent provenance
 * continuity, WASM artifact existence & magic header, manifest/method/port type
 * compatibility, topological dependencies, and input SHA-256 digests WITHOUT
 * loading, compiling, or executing any WASM or user code.
 */
export async function validateScenarioSafe(specOrPath, options = {}) {
  const errors = [];
  const warnings = [];
  let spec = specOrPath;
  let baseDir = options.baseDir ?? process.cwd();

  if (typeof specOrPath === "string") {
    const resolvedPath = path.resolve(specOrPath);
    baseDir = options.baseDir ?? path.dirname(resolvedPath);
    try {
      const rawText = await readFileNoFollow(resolvedPath, "utf8");
      spec = JSON.parse(rawText);
    } catch (err) {
      return {
        ok: false,
        valid: false,
        executedWasm: false,
        scenarioId: null,
        scenarioDigest: null,
        errors: [`Failed to read scenario JSON at ${resolvedPath}: ${err.message}`],
        warnings,
        validatedSteps: [],
      };
    }
  }

  if (!spec || typeof spec !== "object" || Array.isArray(spec)) {
    return {
      ok: false,
      valid: false,
      executedWasm: false,
      scenarioId: null,
      scenarioDigest: null,
      errors: ["Scenario specification must be a JSON object."],
      warnings,
      validatedSteps: [],
    };
  }

  // 1. Scenario ID
  if (typeof spec.scenarioId !== "string" || !SCENARIO_ID_RE.test(spec.scenarioId)) {
    errors.push(
      `Invalid or missing scenarioId (${JSON.stringify(spec.scenarioId)}): must match ${SCENARIO_ID_RE}`,
    );
  }

  // 2. Epochs
  if (!isValidIsoEpoch(spec.epochStart)) {
    errors.push(
      `Invalid or missing epochStart (${JSON.stringify(spec.epochStart)}): must be explicit RFC3339 UTC timestamp`,
    );
  }
  if (spec.epochEnd !== undefined && spec.epochEnd !== null) {
    if (!isValidIsoEpoch(spec.epochEnd)) {
      errors.push(
        `Invalid epochEnd (${JSON.stringify(spec.epochEnd)}): must be explicit RFC3339 UTC timestamp`,
      );
    } else if (isValidIsoEpoch(spec.epochStart) && Date.parse(spec.epochEnd) < Date.parse(spec.epochStart)) {
      errors.push(`epochEnd (${spec.epochEnd}) precedes epochStart (${spec.epochStart})`);
    }
  }

  // 3. Explicit reference frame
  if (!isExplicitReferenceFrame(spec.referenceFrame)) {
    errors.push(
      `Missing or non-explicit referenceFrame (${JSON.stringify(spec.referenceFrame)}): explicit canonical frame required (e.g. EME2000, GCRF, ICRF, ITRF, RIC, LVLH, BODY)`,
    );
  }

  // 4. Optional continuation parent-run provenance & epoch continuity
  if (spec.parentRun !== undefined && spec.parentRun !== null) {
    const pr = spec.parentRun;
    if (typeof pr !== "object") {
      errors.push("parentRun must be an object when present.");
    } else {
      const digestField = pr.parentReceiptDigest ?? pr.parentDeterministicDigest;
      if (typeof digestField !== "string" || !SHA256_HEX_RE.test(digestField)) {
        errors.push("parentRun must include a valid 64-hex-character parentReceiptDigest or parentDeterministicDigest.");
      }
      if (!isValidIsoEpoch(pr.parentEpochEnd)) {
        errors.push(`parentRun.parentEpochEnd (${JSON.stringify(pr.parentEpochEnd)}) must be a valid RFC3339 timestamp.`);
      } else if (isValidIsoEpoch(spec.epochStart)) {
        const parentEndMs = Date.parse(pr.parentEpochEnd);
        const startMs = Date.parse(spec.epochStart);
        if (startMs < parentEndMs) {
          errors.push(
            `Continuation epoch discontinuity: epochStart (${spec.epochStart}) precedes parentEpochEnd (${pr.parentEpochEnd}).`,
          );
        } else if (startMs > parentEndMs && !pr.allowEpochGap) {
          errors.push(
            `Continuation epoch gap refused: epochStart (${spec.epochStart}) does not match parentEpochEnd (${pr.parentEpochEnd}) and allowEpochGap is not set.`,
          );
        }
      }
      if (pr.checkpointSha256 !== undefined && pr.checkpointSha256 !== null) {
        if (typeof pr.checkpointSha256 !== "string" || !SHA256_HEX_RE.test(pr.checkpointSha256)) {
          errors.push("parentRun.checkpointSha256 must be a valid 64-hex-character SHA-256 digest.");
        }
      }
    }
  }

  // 5. Pipeline steps
  const validatedSteps = [];
  const priorStepOutputs = new Map();
  const seenStepIds = new Set();

  if (!Array.isArray(spec.steps) || spec.steps.length === 0) {
    errors.push("Scenario must define a non-empty steps array.");
  } else {
    for (let idx = 0; idx < spec.steps.length; idx++) {
      const step = spec.steps[idx];
      const prefix = `steps[${idx}]`;
      if (!step || typeof step !== "object") {
        errors.push(`${prefix}: step must be an object.`);
        continue;
      }
      const stepId = step.stepId;
      if (typeof stepId !== "string" || stepId.trim().length === 0) {
        errors.push(`${prefix}: missing non-empty stepId.`);
        continue;
      }
      if (seenStepIds.has(stepId)) {
        errors.push(`${prefix}: duplicate stepId "${stepId}".`);
        continue;
      }
      seenStepIds.add(stepId);

      // Module path & static WASM magic + SHA-256 verification (ZERO execution!)
      if (typeof step.modulePath !== "string" || step.modulePath.trim().length === 0) {
        errors.push(`${prefix} (${stepId}): missing modulePath.`);
        continue;
      }
      const resolvedModulePath = path.isAbsolute(step.modulePath)
        ? step.modulePath
        : path.resolve(baseDir, step.modulePath);
      let wasmSha256 = null;
      let wasmByteLength = 0;
      try {
        const wasmBytes = await readFileNoFollow(resolvedModulePath);
        wasmByteLength = wasmBytes.byteLength;
        if (
          wasmBytes.byteLength < 8 ||
          wasmBytes[0] !== WASM_MAGIC[0] ||
          wasmBytes[1] !== WASM_MAGIC[1] ||
          wasmBytes[2] !== WASM_MAGIC[2] ||
          wasmBytes[3] !== WASM_MAGIC[3]
        ) {
          errors.push(`${prefix} (${stepId}): artifact at ${resolvedModulePath} does not have valid WASM binary magic.`);
        }
        wasmSha256 = sha256Hex(wasmBytes);
        const expectedWasm = step.wasmSha256 ?? step.expectedWasmSha256;
        if (expectedWasm !== undefined && expectedWasm !== null) {
          if (typeof expectedWasm !== "string" || !SHA256_HEX_RE.test(expectedWasm)) {
            errors.push(`${prefix} (${stepId}): expectedWasmSha256 is not a valid 64-hex SHA-256 string.`);
          } else if (expectedWasm !== wasmSha256) {
            errors.push(
              `${prefix} (${stepId}): WASM SHA-256 mismatch (expected ${expectedWasm}, actual ${wasmSha256}).`,
            );
          }
        }
      } catch (err) {
        errors.push(`${prefix} (${stepId}): cannot safely read modulePath ${resolvedModulePath}: ${err.message}`);
        continue;
      }

      // Manifest resolution & validation (pure JSON read)
      const manifestPath = findManifestPathForModule(resolvedModulePath, step.manifestPath, baseDir);
      if (!manifestPath) {
        errors.push(`${prefix} (${stepId}): plugin-manifest.json not found for ${resolvedModulePath}.`);
        continue;
      }
      let manifest;
      try {
        const manifestRaw = await readFileNoFollow(manifestPath, "utf8");
        manifest = JSON.parse(manifestRaw);
      } catch (err) {
        errors.push(`${prefix} (${stepId}): failed to read manifest ${manifestPath}: ${err.message}`);
        continue;
      }
      if (!manifest?.pluginId || !Array.isArray(manifest?.methods)) {
        errors.push(`${prefix} (${stepId}): invalid plugin-manifest.json at ${manifestPath}.`);
        continue;
      }

      const method = manifest.methods.find((m) => m.methodId === step.methodId);
      if (!method) {
        errors.push(
          `${prefix} (${stepId}): methodId "${step.methodId}" is not declared in ${manifest.pluginId} (${manifest.methods.map((m) => m.methodId).join(", ")}).`,
        );
        continue;
      }

      const inputPortMap = new Map((method.inputPorts ?? []).map((p) => [p.portId, p]));
      const outputPortMap = new Map((method.outputPorts ?? []).map((p) => [p.portId, p]));
      const portCounts = new Map();
      const validatedInputs = [];

      if (!Array.isArray(step.inputs)) {
        errors.push(`${prefix} (${stepId}): inputs must be an array.`);
      } else {
        for (let j = 0; j < step.inputs.length; j++) {
          const inp = step.inputs[j];
          const inpPrefix = `${prefix} (${stepId}).inputs[${j}]`;
          if (!inp || typeof inp !== "object") {
            errors.push(`${inpPrefix}: input entry must be an object.`);
            continue;
          }
          const port = inputPortMap.get(inp.portId);
          if (!port) {
            errors.push(
              `${inpPrefix}: unknown input port "${inp.portId}" for method "${step.methodId}".`,
            );
            continue;
          }
          portCounts.set(inp.portId, (portCounts.get(inp.portId) ?? 0) + 1);
          const allowed = portAllowedTypes(port);
          const allowedIds = new Set(allowed.map((t) => t.fileIdentifier).filter(Boolean));
          const allowedSchemas = new Set(allowed.map((t) => t.schemaName).filter(Boolean));

          if (inp.fromStep) {
            const upstream = priorStepOutputs.get(inp.fromStep.stepId);
            if (!upstream) {
              errors.push(
                `${inpPrefix}: fromStep.stepId "${inp.fromStep.stepId}" does not refer to a prior step.`,
              );
              continue;
            }
            const upPort = upstream.outputPorts.get(inp.fromStep.portId);
            if (!upPort) {
              errors.push(
                `${inpPrefix}: upstream step "${inp.fromStep.stepId}" has no output port "${inp.fromStep.portId}".`,
              );
              continue;
            }
            const upAllowed = portAllowedTypes(upPort);
            const compatible = upAllowed.some(
              (ut) =>
                (ut.fileIdentifier && allowedIds.has(ut.fileIdentifier)) ||
                (ut.schemaName && allowedSchemas.has(ut.schemaName)),
            );
            if (!compatible) {
              errors.push(
                `${inpPrefix}: incompatible port types between ${inp.fromStep.stepId}.${inp.fromStep.portId} and ${stepId}.${inp.portId}.`,
              );
            }
            validatedInputs.push({
              portId: inp.portId,
              source: "fromStep",
              fromStep: inp.fromStep,
            });
          } else {
            let payloadBytes;
            try {
              payloadBytes = await resolveInputBytes(inp, baseDir);
            } catch (err) {
              errors.push(`${inpPrefix}: failed to read input payload: ${err.message}`);
              continue;
            }
            if (!payloadBytes || payloadBytes.byteLength === 0) {
              errors.push(
                `${inpPrefix}: static input must supply non-empty payloadBytes, payloadBase64, or payloadPath.`,
              );
              continue;
            }
            const actualSha = sha256Hex(payloadBytes);
            if (inp.sha256 !== undefined && inp.sha256 !== null) {
              if (typeof inp.sha256 !== "string" || !SHA256_HEX_RE.test(inp.sha256)) {
                errors.push(`${inpPrefix}: declared sha256 is not a valid 64-hex SHA-256 digest.`);
              } else if (inp.sha256 !== actualSha) {
                errors.push(
                  `${inpPrefix}: input SHA-256 mismatch (expected ${inp.sha256}, actual ${actualSha}).`,
                );
              }
            }
            const detectedIdent = readFlatBufferIdentifier(payloadBytes);
            if (allowedIds.size > 0 && (!detectedIdent || !allowedIds.has(detectedIdent))) {
              errors.push(
                `${inpPrefix}: FlatBuffer file identifier ${JSON.stringify(detectedIdent)} is not accepted by port "${inp.portId}" (allowed: ${[...allowedIds].join(", ")}).`,
              );
            }
            if (inp.fileIdentifier && detectedIdent && inp.fileIdentifier !== detectedIdent) {
              errors.push(
                `${inpPrefix}: declared fileIdentifier "${inp.fileIdentifier}" does not match binary header "${detectedIdent}".`,
              );
            }
            if (inp.schemaName && allowedSchemas.size > 0 && !allowedSchemas.has(inp.schemaName)) {
              errors.push(
                `${inpPrefix}: declared schemaName "${inp.schemaName}" is not accepted by port "${inp.portId}".`,
              );
            }
            // If continuation declares checkpointSha256 and this is $GNC, verify checkpoint digest statically!
            if (
              detectedIdent === "$GNC" &&
              inp.expectedCheckpointSha256 &&
              SHA256_HEX_RE.test(inp.expectedCheckpointSha256)
            ) {
              try {
                const gncInfo = inspectGncFlatBuffer(payloadBytes);
                if (gncInfo.checkpointSha256 !== inp.expectedCheckpointSha256) {
                  errors.push(
                    `${inpPrefix}: $GNC CHECKPOINT_BYTES SHA-256 mismatch (expected ${inp.expectedCheckpointSha256}, actual ${gncInfo.checkpointSha256}).`,
                  );
                }
              } catch (err) {
                errors.push(`${inpPrefix}: failed to inspect $GNC checkpoint: ${err.message}`);
              }
            }
            validatedInputs.push({
              portId: inp.portId,
              source: "static",
              fileIdentifier: detectedIdent,
              byteLength: payloadBytes.byteLength,
              sha256: actualSha,
            });
          }
        }
      }

      // Check required ports and min/max stream cardinality
      for (const port of method.inputPorts ?? []) {
        const count = portCounts.get(port.portId) ?? 0;
        const minStreams = port.required ? Math.max(1, port.minStreams ?? 1) : (port.minStreams ?? 0);
        const maxStreams = port.maxStreams ?? Infinity;
        if (count < minStreams) {
          errors.push(
            `${prefix} (${stepId}): required input port "${port.portId}" received ${count} stream(s), minimum ${minStreams}.`,
          );
        }
        if (count > maxStreams) {
          errors.push(
            `${prefix} (${stepId}): input port "${port.portId}" received ${count} stream(s), maximum ${maxStreams}.`,
          );
        }
      }

      priorStepOutputs.set(stepId, {
        pluginId: manifest.pluginId,
        methodId: step.methodId,
        outputPorts: outputPortMap,
      });

      validatedSteps.push({
        stepId,
        pluginId: manifest.pluginId,
        pluginVersion: manifest.version ?? null,
        methodId: step.methodId,
        modulePath: resolvedModulePath,
        manifestPath,
        wasmSha256,
        wasmByteLength,
        inputs: validatedInputs,
        declaredOutputPorts: [...outputPortMap.keys()],
      });
    }
  }

  let scenarioDigest = null;
  try {
    scenarioDigest = computeScenarioDigest(spec);
  } catch {
    scenarioDigest = null;
  }

  return {
    ok: errors.length === 0,
    valid: errors.length === 0,
    executedWasm: false,
    scenarioId: spec.scenarioId ?? null,
    scenarioDigest,
    epochStart: spec.epochStart ?? null,
    epochEnd: spec.epochEnd ?? null,
    referenceFrame: spec.referenceFrame ?? null,
    errors,
    warnings,
    validatedSteps,
  };
}

/**
 * Deterministically execute a multi-step module pipeline via real WasmEdge /
 * createModuleRunner WASM invocations, persist content-addressed FlatBuffer
 * shards using symlink-safe O_NOFOLLOW writes, and write run-receipt.json.
 */
export async function runScenarioPipeline(specOrPath, options = {}) {
  let spec = specOrPath;
  let baseDir = options.baseDir ?? process.cwd();
  if (typeof specOrPath === "string") {
    const resolvedPath = path.resolve(specOrPath);
    baseDir = options.baseDir ?? path.dirname(resolvedPath);
    spec = JSON.parse(await readFileNoFollow(resolvedPath, "utf8"));
  }

  const validation = await validateScenarioSafe(spec, { ...options, baseDir });
  if (!validation.ok) {
    const err = new Error(`Scenario validation failed:\n- ${validation.errors.join("\n- ")}`);
    err.code = "SCENARIO_VALIDATION_FAILED";
    err.validation = validation;
    throw err;
  }

  const runDir = options.runDir
    ? path.resolve(options.runDir)
    : path.resolve(
        options.outputRoot ?? path.join(os.tmpdir(), "sdn-scenario-runs"),
        `${spec.scenarioId}-${validation.scenarioDigest.slice(0, 12)}`,
      );
  const shardsDir = path.join(runDir, "shards");
  await ensureDirNoFollow(runDir);
  await ensureDirNoFollow(shardsDir, runDir);

  const stepOutputBuffers = new Map(); // `${stepId}:${portId}` -> { payload, typeRef, sha256, shardPath }
  const receiptInputs = [];
  const receiptOutputs = [];
  const receiptSteps = [];
  const shards = new Map(); // sha256 -> { sha256, shardPath, byteLength, fileIdentifier, schemaName, payload }

  const runStartedAt = new Date().toISOString();
  const runT0 = performance.now();

  for (let i = 0; i < spec.steps.length; i++) {
    const step = spec.steps[i];
    const vStep = validation.validatedSteps[i];
    const manifest = JSON.parse(await readFileNoFollow(vStep.manifestPath, "utf8"));
    const method = manifest.methods.find((m) => m.methodId === step.methodId);
    const inputPortMap = new Map((method.inputPorts ?? []).map((p) => [p.portId, p]));

    const invokeFrames = [];
    const stepInputDigests = [];

    for (const inp of step.inputs ?? []) {
      let payload;
      let typeRef;
      let sha;
      let shardRelPath;

      if (inp.fromStep) {
        const key = `${inp.fromStep.stepId}:${inp.fromStep.portId}`;
        const prev = stepOutputBuffers.get(key);
        if (!prev) {
          throw new Error(`Missing upstream output ${key} required by step "${step.stepId}".`);
        }
        payload = prev.payload;
        typeRef = { ...prev.typeRef, byteLength: payload.byteLength };
        sha = prev.sha256;
        shardRelPath = prev.shardRelPath;
      } else {
        payload = await resolveInputBytes(inp, baseDir);
        sha = sha256Hex(payload);
        const ident = readFlatBufferIdentifier(payload);
        const port = inputPortMap.get(inp.portId);
        const allowed = portAllowedTypes(port);
        const matchedType =
          allowed.find((t) => t.fileIdentifier === ident) ??
          allowed.find((t) => t.schemaName === inp.schemaName) ??
          allowed[0] ??
          {};
        typeRef = {
          schemaName: inp.schemaName ?? matchedType.schemaName ?? "",
          fileIdentifier: inp.fileIdentifier ?? ident ?? matchedType.fileIdentifier ?? "",
          rootTypeName: matchedType.rootTypeName ?? "",
          wireFormat: matchedType.wireFormat ?? "flatbuffer",
          byteLength: payload.byteLength,
        };
        const shardAbs = path.join(shardsDir, `${sha}.fb`);
        await writeFileNoFollow(shardAbs, payload, {
          contentAddressed: true,
          overwrite: false,
          boundaryRoot: runDir,
        });
        shardRelPath = path.relative(runDir, shardAbs);
        shards.set(sha, {
          sha256: sha,
          shardPath: shardAbs,
          shardRelPath,
          byteLength: payload.byteLength,
          fileIdentifier: typeRef.fileIdentifier,
          schemaName: typeRef.schemaName,
          payload,
        });
        receiptInputs.push({
          stepId: step.stepId,
          portId: inp.portId,
          fileIdentifier: typeRef.fileIdentifier,
          schemaName: typeRef.schemaName,
          byteLength: payload.byteLength,
          sha256: sha,
          shardPath: shardRelPath,
        });
      }

      invokeFrames.push({ portId: inp.portId, payload, typeRef });
      stepInputDigests.push({ portId: inp.portId, sha256: sha, byteLength: payload.byteLength });
    }

    const stepStartedAt = new Date().toISOString();
    const stepT0 = performance.now();
    const runner = await createModuleRunner({
      wasmSource: vStep.modulePath,
      surface: step.surface,
      wasmEdgeBinary: options.wasmEdgeBinary,
      logOutput: Boolean(options.logOutput),
    });

    let response;
    try {
      response = await runner.invoke(step.methodId, invokeFrames);
    } finally {
      await runner.destroy();
    }
    const stepDurationMs = Number((performance.now() - stepT0).toFixed(3));
    const stepFinishedAt = new Date().toISOString();

    if (!response || response.statusCode !== 0) {
      const err = new Error(
        `WASM step "${step.stepId}" (${vStep.pluginId}::${step.methodId}) failed with statusCode=${response?.statusCode}: ${response?.errorMessage || "unknown error"}`,
      );
      err.code = "WASM_STEP_FAILED";
      err.stepId = step.stepId;
      err.response = response;
      throw err;
    }

    const stepOutputDigests = [];
    for (const out of response.outputs ?? []) {
      const outPayload =
        out.payload instanceof Uint8Array ? out.payload : new Uint8Array(out.payload ?? []);
      const outSha = sha256Hex(outPayload);
      const outIdent = readFlatBufferIdentifier(outPayload) ?? out.typeRef?.fileIdentifier ?? "";
      const outSchema = out.typeRef?.schemaName ?? "";
      const shardAbs = path.join(shardsDir, `${outSha}.fb`);
      await writeFileNoFollow(shardAbs, outPayload, {
        contentAddressed: true,
        overwrite: false,
        boundaryRoot: runDir,
      });
      const shardRelPath = path.relative(runDir, shardAbs);
      const outEntry = {
        stepId: step.stepId,
        portId: out.portId ?? "output",
        fileIdentifier: outIdent,
        schemaName: outSchema,
        byteLength: outPayload.byteLength,
        sha256: outSha,
        shardPath: shardRelPath,
      };
      receiptOutputs.push(outEntry);
      stepOutputDigests.push({
        portId: outEntry.portId,
        sha256: outSha,
        byteLength: outPayload.byteLength,
        fileIdentifier: outIdent,
      });
      stepOutputBuffers.set(`${step.stepId}:${outEntry.portId}`, {
        payload: outPayload,
        typeRef: {
          schemaName: outSchema,
          fileIdentifier: outIdent,
          rootTypeName: out.typeRef?.rootTypeName ?? "",
          wireFormat: out.typeRef?.wireFormat ?? "flatbuffer",
          byteLength: outPayload.byteLength,
        },
        sha256: outSha,
        shardPath: shardAbs,
        shardRelPath,
      });
      shards.set(outSha, {
        sha256: outSha,
        shardPath: shardAbs,
        shardRelPath,
        byteLength: outPayload.byteLength,
        fileIdentifier: outIdent,
        schemaName: outSchema,
        payload: outPayload,
      });
    }

    receiptSteps.push({
      stepId: step.stepId,
      pluginId: vStep.pluginId,
      pluginVersion: vStep.pluginVersion,
      methodId: step.methodId,
      modulePath: vStep.modulePath,
      manifestPath: vStep.manifestPath,
      wasmSha256: vStep.wasmSha256,
      statusCode: response.statusCode,
      inputs: stepInputDigests,
      outputs: stepOutputDigests,
      timing: {
        startedAt: stepStartedAt,
        finishedAt: stepFinishedAt,
        durationMs: stepDurationMs,
      },
    });
  }

  const runFinishedAt = new Date().toISOString();
  const runDurationMs = Number((performance.now() - runT0).toFixed(3));

  const deterministicCore = {
    schemaVersion: "sdn-scenario-run-receipt/v1",
    scenarioId: spec.scenarioId,
    scenarioDigest: validation.scenarioDigest,
    epochStart: spec.epochStart,
    epochEnd: spec.epochEnd ?? null,
    referenceFrame: spec.referenceFrame,
    parentRun: spec.parentRun ?? null,
    inputs: receiptInputs,
    outputs: receiptOutputs,
    steps: receiptSteps.map(({ timing: _t, modulePath: _mp, manifestPath: _mf, ...det }) => det),
  };
  const deterministicDigest = canonicalDigest(deterministicCore);

  const receiptBody = {
    ...deterministicCore,
    deterministicDigest,
    steps: receiptSteps,
    timing: {
      startedAt: runStartedAt,
      finishedAt: runFinishedAt,
      durationMs: runDurationMs,
    },
  };
  const receipt = {
    ...receiptBody,
    receiptDigest: canonicalDigest(receiptBody),
  };

  const scenarioPath = path.join(runDir, "scenario.json");
  const receiptPath = path.join(runDir, "run-receipt.json");
  await writeJsonNoFollow(scenarioPath, spec, { boundaryRoot: runDir });
  await writeJsonNoFollow(receiptPath, receipt, { boundaryRoot: runDir });

  return {
    runDir,
    receiptPath,
    scenarioPath,
    receipt,
    shards: [...shards.values()],
  };
}

/**
 * Extract a deterministic checkpoint / terminal state from a completed scenario
 * run into a new validated continuation scenario with cryptographic parent-run
 * provenance digest and epoch continuity enforcement.
 */
export async function createContinuationHandoff(runDir, handoffSpec = {}) {
  const resolvedRunDir = path.resolve(runDir);
  const receiptPath = path.join(resolvedRunDir, "run-receipt.json");
  const scenarioPath = path.join(resolvedRunDir, "scenario.json");

  const parentReceipt = JSON.parse(await readFileNoFollow(receiptPath, "utf8", resolvedRunDir));
  const parentScenario = JSON.parse(await readFileNoFollow(scenarioPath, "utf8", resolvedRunDir));

  // Independently verify parent receipt deterministic digest
  const expectedDetCore = {
    schemaVersion: parentReceipt.schemaVersion,
    scenarioId: parentReceipt.scenarioId,
    scenarioDigest: parentReceipt.scenarioDigest,
    epochStart: parentReceipt.epochStart,
    epochEnd: parentReceipt.epochEnd ?? null,
    referenceFrame: parentReceipt.referenceFrame,
    parentRun: parentReceipt.parentRun ?? null,
    inputs: parentReceipt.inputs,
    outputs: parentReceipt.outputs,
    steps: (parentReceipt.steps ?? []).map(({ timing: _t, modulePath: _mp, manifestPath: _mf, ...det }) => det),
  };
  const recomputedDet = canonicalDigest(expectedDetCore);
  if (recomputedDet !== parentReceipt.deterministicDigest) {
    const err = new Error(
      `Parent run deterministicDigest mismatch (recorded ${parentReceipt.deterministicDigest}, actual ${recomputedDet}).`,
    );
    err.code = "PARENT_RUN_TAMPERED";
    throw err;
  }

  // Locate terminal output shard to hand off
  const outputs = parentReceipt.outputs ?? [];
  if (outputs.length === 0) {
    throw new Error(`Parent run at ${resolvedRunDir} produced no output shards to hand off.`);
  }
  const sourceOutput =
    handoffSpec.fromStepId || handoffSpec.fromPortId
      ? outputs.find(
          (o) =>
            (!handoffSpec.fromStepId || o.stepId === handoffSpec.fromStepId) &&
            (!handoffSpec.fromPortId || o.portId === handoffSpec.fromPortId),
        )
      : outputs[outputs.length - 1];

  if (!sourceOutput) {
    throw new Error(
      `Requested handoff output (stepId=${handoffSpec.fromStepId}, portId=${handoffSpec.fromPortId}) not found in parent run.`,
    );
  }

  const shardAbsPath = path.resolve(resolvedRunDir, sourceOutput.shardPath);
  const shardBytes = await readFileNoFollow(shardAbsPath, null, resolvedRunDir);
  const actualShardSha = sha256Hex(shardBytes);
  if (actualShardSha !== sourceOutput.sha256) {
    const err = new Error(
      `Parent output shard tamper detected at ${shardAbsPath}: expected ${sourceOutput.sha256}, actual ${actualShardSha}.`,
    );
    err.code = "PARENT_SHARD_TAMPERED";
    throw err;
  }

  // Epoch continuity check
  const parentEpochEnd = parentReceipt.epochEnd ?? parentReceipt.epochStart;
  const nextEpochStart = handoffSpec.epochStart ?? parentEpochEnd;
  if (!isValidIsoEpoch(parentEpochEnd) || !isValidIsoEpoch(nextEpochStart)) {
    throw new Error(
      `Invalid continuation epoch boundary: parentEpochEnd=${parentEpochEnd}, epochStart=${nextEpochStart}`,
    );
  }
  const parentEndMs = Date.parse(parentEpochEnd);
  const nextStartMs = Date.parse(nextEpochStart);
  if (nextStartMs < parentEndMs) {
    const err = new Error(
      `Epoch continuity violation: continuation epochStart (${nextEpochStart}) precedes parent epochEnd (${parentEpochEnd}).`,
    );
    err.code = "EPOCH_CONTINUITY_VIOLATION";
    throw err;
  }
  if (nextStartMs > parentEndMs && !handoffSpec.allowEpochGap) {
    const err = new Error(
      `Epoch continuity violation: gap between parent epochEnd (${parentEpochEnd}) and continuation epochStart (${nextEpochStart}).`,
    );
    err.code = "EPOCH_CONTINUITY_VIOLATION";
    throw err;
  }

  const nextEpochEnd =
    handoffSpec.epochEnd ??
    new Date(nextStartMs + (handoffSpec.durationSeconds ?? 60) * 1000).toISOString();

  // Extract deterministic checkpoint bytes
  const ident = readFlatBufferIdentifier(shardBytes);
  let checkpointBytes = shardBytes;
  let stateHashSha256 = null;
  let continuationInputPayload = shardBytes;
  let checkpointSha256 = actualShardSha;

  const parentStepSpec =
    (parentScenario.steps ?? []).find((s) => s.stepId === sourceOutput.stepId) ??
    parentScenario.steps?.[parentScenario.steps.length - 1];
  const parentStepReceipt =
    (parentReceipt.steps ?? []).find((s) => s.stepId === sourceOutput.stepId) ??
    parentReceipt.steps?.[parentReceipt.steps.length - 1];

  if (ident === "$GNC") {
    const gnc = inspectGncFlatBuffer(shardBytes);
    if (!gnc.checkpointBytes || gnc.checkpointBytes.byteLength === 0) {
      throw new Error("Parent $GNC output carries no CHECKPOINT_BYTES for deterministic continuation.");
    }
    checkpointBytes =
      handoffSpec.stepsPerCall !== undefined
        ? patchGncCheckpointStepsPerCall(gnc.checkpointBytes, handoffSpec.stepsPerCall)
        : gnc.checkpointBytes;
    checkpointSha256 = sha256Hex(checkpointBytes);
    stateHashSha256 = gnc.stateHashSha256;

    const patch = handoffSpec.gncPatch ?? {};
    continuationInputPayload = encodeGncInvocationFlatBuffer({
      invocationId: patch.invocationId ?? `${parentScenario.scenarioId}-cont`,
      objectId: patch.objectId ?? gnc.objectId ?? "SC-1",
      stackId: patch.stackId ?? gnc.stackId ?? "gnc-handoff",
      profileId: patch.profileId ?? gnc.profileId ?? "continuation",
      envelopeKind: patch.envelopeKind ?? 2, // STEP_INPUT
      attitudeLaw: patch.attitudeLaw ?? gnc.attitudeLaw,
      pointingRef: patch.pointingRef ?? gnc.pointingRef,
      activeMode: patch.activeMode ?? gnc.activeMode ?? "CONTINUE",
      invocationTimeNs: patch.invocationTimeNs ?? gnc.invocationTimeNs,
      dtS: patch.dtS ?? (gnc.dtS > 0 ? gnc.dtS : 1.0),
      thrustAlignTolRad: patch.thrustAlignTolRad ?? gnc.thrustAlignTolRad,
      fuelReserveMinKg: patch.fuelReserveMinKg ?? gnc.fuelReserveMinKg,
      keepOutRadiusM: patch.keepOutRadiusM ?? gnc.keepOutRadiusM,
      burnRequested: patch.burnRequested ?? gnc.burnRequested,
      checkpointBytes,
    });
  } else if (handoffSpec.continuationPayloadBase64) {
    const buf = Buffer.from(handoffSpec.continuationPayloadBase64, "base64");
    continuationInputPayload = new Uint8Array(buf.buffer, buf.byteOffset, buf.byteLength);
  } else if (handoffSpec.continuationPayloadBytes) {
    continuationInputPayload =
      handoffSpec.continuationPayloadBytes instanceof Uint8Array
        ? handoffSpec.continuationPayloadBytes
        : Uint8Array.from(handoffSpec.continuationPayloadBytes);
  }

  const continuationInputSha = sha256Hex(continuationInputPayload);
  const continuationScenarioId =
    handoffSpec.scenarioId ?? `${parentScenario.scenarioId}-cont`;

  const provenance = {
    parentScenarioId: parentReceipt.scenarioId,
    parentScenarioDigest: parentReceipt.scenarioDigest,
    parentRunDir: resolvedRunDir,
    parentReceiptDigest: parentReceipt.receiptDigest,
    parentDeterministicDigest: parentReceipt.deterministicDigest,
    parentEpochEnd,
    parentOutputStepId: sourceOutput.stepId,
    parentOutputPortId: sourceOutput.portId,
    parentOutputShardSha256: actualShardSha,
    checkpointSha256,
    stateHashSha256,
    allowEpochGap: Boolean(handoffSpec.allowEpochGap),
  };

  const targetStepId = handoffSpec.stepId ?? `${sourceOutput.stepId}-cont`;
  const targetPortId =
    handoffSpec.targetPortId ??
    parentStepSpec?.inputs?.[0]?.portId ??
    (ident === "$GNC" ? "invocation" : "scenario");

  const continuationStep = {
    stepId: targetStepId,
    modulePath: handoffSpec.modulePath ?? parentStepReceipt?.modulePath ?? parentStepSpec?.modulePath,
    manifestPath:
      handoffSpec.manifestPath ?? parentStepReceipt?.manifestPath ?? parentStepSpec?.manifestPath,
    methodId: handoffSpec.methodId ?? parentStepReceipt?.methodId ?? parentStepSpec?.methodId,
    wasmSha256: handoffSpec.wasmSha256 ?? parentStepReceipt?.wasmSha256,
    inputs: [
      {
        portId: targetPortId,
        schemaName: sourceOutput.schemaName || (ident === "$GNC" ? "GNC.fbs" : undefined),
        fileIdentifier: readFlatBufferIdentifier(continuationInputPayload) ?? sourceOutput.fileIdentifier,
        wireFormat: "flatbuffer",
        sha256: continuationInputSha,
        ...(ident === "$GNC" ? { expectedCheckpointSha256: checkpointSha256 } : {}),
        payloadBase64: Buffer.from(continuationInputPayload).toString("base64"),
      },
      ...(handoffSpec.extraInputs ?? []),
    ],
  };

  const continuationScenario = {
    schemaVersion: "sdn-scenario/v1",
    scenarioId: continuationScenarioId,
    epochStart: nextEpochStart,
    epochEnd: nextEpochEnd,
    referenceFrame: handoffSpec.referenceFrame ?? parentReceipt.referenceFrame,
    parentRun: provenance,
    steps: [continuationStep, ...(handoffSpec.additionalSteps ?? [])],
  };

  const validation = await validateScenarioSafe(continuationScenario);
  if (!validation.ok) {
    const err = new Error(
      `Generated continuation scenario failed safe validation:\n- ${validation.errors.join("\n- ")}`,
    );
    err.code = "CONTINUATION_VALIDATION_FAILED";
    err.validation = validation;
    throw err;
  }

  if (handoffSpec.outputPath) {
    await writeJsonNoFollow(handoffSpec.outputPath, continuationScenario);
  }
  if (handoffSpec.checkpointOutputPath) {
    await writeFileNoFollow(handoffSpec.checkpointOutputPath, checkpointBytes, {
      contentAddressed: false,
      overwrite: true,
    });
  }

  return {
    scenario: continuationScenario,
    scenarioDigest: validation.scenarioDigest,
    validation,
    provenance,
    checkpointBytes,
    checkpointSha256,
    stateHashSha256,
  };
}
