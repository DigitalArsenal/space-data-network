#!/usr/bin/env node
// $OXC and $PFT on a node (stack #3656, #3600, #3633): a scratch native SDN node built from this checkout embeds both
// standards (wide ordinals 352, 353) with their search schemas, stores a record of each through the publish lane, signs
// each as a dataset publication, and answers each byte-for-byte over the $QRP query API. What a record leaves out reads
// as not given, and a zero stays a zero. A $LAM keeps whose motion its ascent shows (REFERENCE_ASCENT, stack #3737),
// and a $SCN keeps an object's rotations next to its orbit (ATTITUDE_CID, stack #3776). A piloted vehicle's
// description ($PVD) and one step of it ($PVS) go the same way (stack #4032, wide ordinals 354, 355), and so does a
// light curve ($LCV, stack #4047, wide ordinal 357). The fields SDS 1.387.0 appends (stack #4106) are kept too: how a
// picture's capture time was found ($GDI), what a flash was ($FBL), where a picture's pixels lie on the sky and how they
// become physical values ($SKI), and a rotorcraft's rotor layout, air and hop cycle ($HEL). So is what SDS 1.388.0 and
// 1.389.0 add: the wake a vehicle leaves ($VWK, wide ordinal 359), a planet candidate's transit fit and vetting ($EXO), a
// galaxy's redshift and the cosmology its distance came from ($SSY), a star's radius and crowding ($STR), the service and
// wavelength of a link ($LKS), a terrain's surface models ($TRN) and a light curve's relative flux ($LCV). SDS 1.390.0
// adds a fire that a satellite detected ($FIR, wide ordinal 360) and one spacecraft serving another ($SVC, wide ordinal
// 361), and appends what joins two habitats on a surface ($DCK), the assessments of an on-orbit event ($OOE), the shape
// and spin worked out from observations ($SOI) and how a radio signal is built ($RFO). SDS 1.391.0 adds no standard. It
// appends whether a detected change is a maneuver or two objects whose catalog numbers were exchanged ($MDE), the optical
// depth of dust and other aerosols ($WXF), one network's users on another's constellation ($COM), how a stage comes back
// ($ROC) and a receiver that measures a radio field by a quantum effect ($SEN).
//
//   [SDN_NODE_BINARY=<spacedatanetwork>] node scripts/sds-oxc-pft-node.e2e.mjs [work directory]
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
const work = process.argv[2] || mkdtempSync(path.join(os.tmpdir(), "sdn-oxc-pft-e2e-"));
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
const differing = publishedSchemas.filter(
  (name) =>
    !embeddedSchemaSet.has(name) ||
    !readFileSync(path.join(root, `sdn-server/internal/sds/schemas/${name}.fbs`)).equals(readFileSync(path.join(SDS_PIN, `schema/${name}/main.fbs`))),
);
check(
  sdsVersion === goPin && sdsVersion === embedded.sdsVersion && differing.length === 0,
  `one SDS release (${publishedSchemas.length} published schemas, ${differing.join(", ") || "none"} missing from or different in the ${embeddedSchemaSet.size} embedded): bindings ${sdsVersion}, Go module ${goPin}, search manifest ${embedded.sdsVersion}`,
);

const recSchema = readFileSync(path.join(root, "sdn-server/internal/sds/schemas/REC.fbs"), "utf8");
for (const [code, ordinal] of [["OXC", 352], ["PFT", 353], ["PVD", 354], ["PVS", 355], ["LCV", 357], ["VWK", 359], ["FIR", 360], ["SVC", 361]]) {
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

const { OXC, OXCT } = await lib("OXC/OXC.js");
const { OXCComparisonT } = await lib("OXC/OXCComparison.js");
const { OXCExplanationScoreT } = await lib("OXC/OXCExplanationScore.js");
const { oxcMechanism } = await lib("OXC/oxcMechanism.js");
const { oxcOutcome } = await lib("OXC/oxcOutcome.js");
const { oxcRunStatus } = await lib("OXC/oxcRunStatus.js");
const { PFT, PFTT } = await lib("PFT/PFT.js");
const { PFTPuffT } = await lib("PFT/PFTPuff.js");
const { PFTLoadT } = await lib("PFT/PFTLoad.js");
const { pftMatter } = await lib("PFT/pftMatter.js");
const { pftSourceKind } = await lib("PFT/pftSourceKind.js");
const { LAM, LAMT } = await lib("LAM/LAM.js");
const { lamReferenceAscentT } = await lib("LAM/lamReferenceAscent.js");
const { lamReferenceMatch } = await lib("LAM/lamReferenceMatch.js");
const { lamReferenceOrigin } = await lib("LAM/lamReferenceOrigin.js");
const { SCN, SCNT } = await lib("SCN/SCN.js");
const { SCNReferenceT } = await lib("SCN/SCNReference.js");
const { PVD, PVDT } = await lib("PVD/PVD.js");
const { PVDWheelT } = await lib("PVD/PVDWheel.js");
const { pvdReality } = await lib("PVD/pvdReality.js");
const { PVS, PVST } = await lib("PVS/PVS.js");
const { PVSOutputT } = await lib("PVS/PVSOutput.js");
const { PVSVectorT } = await lib("PVS/PVSVector.js");
const { PVSWheelT } = await lib("PVS/PVSWheel.js");
const { LCV, LCVT } = await lib("LCV/LCV.js");
const { LCVSeriesT } = await lib("LCV/LCVSeries.js");
const { lcvTargetKind } = await lib("LCV/lcvTargetKind.js");
const { GDI, GDIT } = await lib("GDI/GDI.js");
const { gdiEpochMethod } = await lib("GDI/gdiEpochMethod.js");
const { FBL, FBLT } = await lib("FBL/FBL.js");
const { PVNT: FblPvnT } = await lib("FBL/PVN.js");
const { fblEventOriginClass } = await lib("FBL/fblEventOriginClass.js");
const { fblSourceNetwork } = await lib("FBL/fblSourceNetwork.js");
const { SKI, SKIT } = await lib("SKI/SKI.js");
const { SKIWcsProjectionT } = await lib("SKI/SKIWcsProjection.js");
const { SKIRadiometryT } = await lib("SKI/SKIRadiometry.js");
const { PVNT: SkiPvnT } = await lib("SKI/PVN.js");
const { HEL, HELT } = await lib("HEL/HEL.js");
const { HELPlanetaryEnvironmentT } = await lib("HEL/HELPlanetaryEnvironment.js");
const { HELHopDutyCycleT } = await lib("HEL/HELHopDutyCycle.js");
const { RotorType } = await lib("HEL/RotorType.js");
const { helPowerKind } = await lib("HEL/helPowerKind.js");
const { VWK, VWKT } = await lib("VWK/VWK.js");
const { VWKSegmentT } = await lib("VWK/VWKSegment.js");
const { PVSVectorT: VwkVectorT } = await lib("VWK/PVSVector.js");
const { vwkKind } = await lib("VWK/vwkKind.js");
const { EXO, EXOT } = await lib("EXO/EXO.js");
const { exoDisposition } = await lib("EXO/exoDisposition.js");
const { SSY, SSYT } = await lib("SSY/SSY.js");
const { ssyCosmologyT } = await lib("SSY/ssyCosmology.js");
const { ssyRedshiftType } = await lib("SSY/ssyRedshiftType.js");
const { STR, STRT } = await lib("STR/STR.js");
const { LKS, LKST } = await lib("LKS/LKS.js");
const { linkServiceClass } = await lib("LKS/linkServiceClass.js");
const { TRN, TRNT } = await lib("TRN/TRN.js");
const { TRNMeshAssetT } = await lib("TRN/TRNMeshAsset.js");
const { TerrainDataSource } = await lib("TRN/TerrainDataSource.js");
const { TerrainProductKind } = await lib("TRN/TerrainProductKind.js");
const { FIR, FIRT } = await lib("FIR/FIR.js");
const { firInstrument } = await lib("FIR/firInstrument.js");
const { firConfidenceClass } = await lib("FIR/firConfidenceClass.js");
const { firDayNight } = await lib("FIR/firDayNight.js");
const { firEventType } = await lib("FIR/firEventType.js");
const { SVC, SVCT } = await lib("SVC/SVC.js");
const { svcOperationType } = await lib("SVC/svcOperationType.js");
const { svcOperationPhase } = await lib("SVC/svcOperationPhase.js");
const { svcFuelInterfaceType } = await lib("SVC/svcFuelInterfaceType.js");
const { DCK, DCKT } = await lib("DCK/DCK.js");
const { dckMode } = await lib("DCK/dckMode.js");
const { SurfaceMatingInterfaceT } = await lib("DCK/SurfaceMatingInterface.js");
const { SurfaceMatingStandard } = await lib("DCK/SurfaceMatingStandard.js");
const { OOE, OOET } = await lib("OOE/OOE.js");
const { OOEAssessmentT } = await lib("OOE/OOEAssessment.js");
const { eventCategory } = await lib("OOE/eventCategory.js");
const { eventResult } = await lib("OOE/eventResult.js");
const { ooeAttachmentMode } = await lib("OOE/ooeAttachmentMode.js");
const { ooeAssessmentOutcome } = await lib("OOE/ooeAssessmentOutcome.js");
const { ooeEvidenceType } = await lib("OOE/ooeEvidenceType.js");
const { SOI, SOIT } = await lib("SOI/SOI.js");
const { SOICharacterizationT } = await lib("SOI/SOICharacterization.js");
const { SOIMaterialEstimateT } = await lib("SOI/SOIMaterialEstimate.js");
const { SOIVisibilitySignatureT } = await lib("SOI/SOIVisibilitySignature.js");
const { soiShapeClass } = await lib("SOI/soiShapeClass.js");
const { soiCharacterizationMethod } = await lib("SOI/soiCharacterizationMethod.js");
const { RFO, RFOT } = await lib("RFO/RFO.js");
const { RFOSignalStructureT } = await lib("RFO/RFOSignalStructure.js");
const { rfoFecType } = await lib("RFO/rfoFecType.js");
const { rfoContentAssessment } = await lib("RFO/rfoContentAssessment.js");
const { rfoSiblingComparison } = await lib("RFO/rfoSiblingComparison.js");
const { MDE, MDET } = await lib("MDE/MDE.js");
const { MDEDetectReportT } = await lib("MDE/MDEDetectReport.js");
const { MDEDetectOptionsT } = await lib("MDE/MDEDetectOptions.js");
const { MDEObjectDetectionT } = await lib("MDE/MDEObjectDetection.js");
const { MDEEventT } = await lib("MDE/MDEEvent.js");
const { mdeDetector } = await lib("MDE/mdeDetector.js");
const { mdeEventDisposition } = await lib("MDE/mdeEventDisposition.js");
const { WXF, WXFT } = await lib("WXF/WXF.js");
const { WXFGridT } = await lib("WXF/WXFGrid.js");
const { wxfVariable } = await lib("WXF/wxfVariable.js");
const { wxfLevelKind } = await lib("WXF/wxfLevelKind.js");
const { COM, COMT } = await lib("COM/COM.js");
const { ComRoamingOverlayT } = await lib("COM/ComRoamingOverlay.js");
const { ComNetworkGovernanceTier } = await lib("COM/ComNetworkGovernanceTier.js");
const { ROC, ROCT } = await lib("ROC/ROC.js");
const { STAGET } = await lib("ROC/STAGE.js");
const { StageRecoveryMode } = await lib("ROC/StageRecoveryMode.js");
const { SEN, SENT } = await lib("SEN/SEN.js");
const { QuantumRfReceiverSpecT } = await lib("SEN/QuantumRfReceiverSpec.js");
const { QuantumRfTransducerKind } = await lib("SEN/QuantumRfTransducerKind.js");
const { QRP, QRPT } = await lib("QRP/QRP.js");
const { qrpKind } = await lib("QRP/qrpKind.js");

function buildOxcBytes() {
  const rec = Object.assign(new OXCT(), {
    COMPARISON_ID: "e2e-comparison",
    COMPARISON: Object.assign(new OXCComparisonT(), {
      RUN_STATUS: oxcRunStatus.COMPARED, OUTCOME: oxcOutcome.AMBIGUOUS, FIT_MARGIN_BIC: 0, DECISION_TIME: "2026-12-15T06:00:00Z",
      FIT_RANKING: ["passive", "impulse"],
      SCORES: [Object.assign(new OXCExplanationScoreT(), { EXPLANATION_ID: "passive", MECHANISM: oxcMechanism.PASSIVE, BIC: 84.9 })],
    }),
  });
  const b = new fb.Builder(1024);
  OXC.finishOXCBuffer(b, rec.pack(b));
  return b.asUint8Array();
}

function buildPftBytes() {
  const rec = Object.assign(new PFTT(), {
    TRAIL_ID: "e2e-trail", SOURCE_KIND: pftSourceKind.LAUNCH_EXHAUST, EPOCH: "2026-12-15T06:00:00Z",
    PUFFS: [Object.assign(new PFTPuffT(), {
      RELEASE_TIME_S: 0, ALTITUDE_M: 1250.5,
      LOADS: [Object.assign(new PFTLoadT(), { MATTER: pftMatter.WATER_ICE, MASS_KG: 12.5 })],
    })],
  });
  const b = new fb.Builder(1024);
  PFT.finishPFTBuffer(b, rec.pack(b));
  return b.asUint8Array();
}

function buildLamBytes() {
  const rec = Object.assign(new LAMT(), {
    MISSION_NAME: "e2e-launch", VEHICLE_NAME: "Vehicle X",
    REFERENCE_ASCENT: Object.assign(new lamReferenceAscentT(), {
      MATCH: lamReferenceMatch.OTHER_VEHICLE, ORIGIN: lamReferenceOrigin.PRODUCER, VEHICLE_NAME: "Falcon 9", MISSION_NAME: "CRS-16", CUTOFF_TIME_FROM_LAUNCH_S: 518.5,
    }),
  });
  const b = new fb.Builder(1024);
  LAM.finishLAMBuffer(b, rec.pack(b));
  return b.asUint8Array();
}

function buildScnBytes() {
  const rec = Object.assign(new SCNT(), {
    REFERENCES: [Object.assign(new SCNReferenceT(), { TRAJECTORY_CID: "e2e-orbit-cid", ATTITUDE_CID: "e2e-attitude-cid" })],
  });
  const b = new fb.Builder(1024);
  SCN.finishSCNBuffer(b, rec.pack(b));
  return b.asUint8Array();
}

function buildPvdBytes() {
  const rec = Object.assign(new PVDT(), { VEHICLE_ID: "e2e-ship", NAME: "E2E ship", REALITY: pvdReality.FICTIONAL, EMPTY_MASS_KG: 9000, START_SPEED_M_S: 55, WHEELS: [Object.assign(new PVDWheelT(), { RADIUS_M: 0.25 })] });
  const b = new fb.Builder(1024);
  PVD.finishPVDBuffer(b, rec.pack(b));
  return b.asUint8Array();
}

function buildPvsBytes() {
  const rec = Object.assign(new PVST(), {
    SESSION_ID: "e2e-drive", SEQUENCE: 7,
    OUTPUT: Object.assign(new PVSOutputT(), {
      SIM_TIME_S: 0.5, CENTER_NAIF_ID: 301, VELOCITY_FIXED_M_S: new PVSVectorT(0, 0.25, 0),
      WHEELS: [Object.assign(new PVSWheelT(), { CONTACT: true, SINKAGE_M: 0 })],
    }),
  });
  const b = new fb.Builder(1024);
  PVS.finishPVSBuffer(b, rec.pack(b));
  return b.asUint8Array();
}

function buildLcvBytes() {
  const rec = Object.assign(new LCVT(), {
    ID: "e2e-star", TARGET_KIND: lcvTargetKind.STAR, TARGET_ID: "1",
    SERIES: [Object.assign(new LCVSeriesT(), {
      BAND_ID: "e2e-v", TIME_JD: [2461400.25, 2461401.25], MAG: [12.5, NaN], LIMIT_MAG: [17, 0], DETECTED: [true, false],
      RELATIVE_FLUX: [1, 0], RELATIVE_FLUX_UNC: [0.001, NaN],
    })],
  });
  const b = new fb.Builder(1024);
  LCV.finishLCVBuffer(b, rec.pack(b));
  return b.asUint8Array();
}

function buildGdiBytes() {
  const rec = Object.assign(new GDIT(), {
    ID: "e2e-picture", IMAGE_TIME: "1968-12-27T07:30:17Z", IMAGE_TIME_UNCERTAINTY_S: 90,
    EPOCH_SOURCE: gdiEpochMethod.EPHEMERIS_LIMB_FIT, POSE_FIT_RMS_PX: 0, EPHEMERIS_REF: "e2e-ephemeris-cid",
  });
  const b = new fb.Builder(1024);
  GDI.finishGDIBuffer(b, rec.pack(b));
  return b.asUint8Array();
}

function buildFblBytes() {
  const rec = Object.assign(new FBLT(), {
    EVENT_ID: "e2e-flash", NETWORK: fblSourceNetwork.HISTORICAL_FLASH_ARCHIVE, PEAK_TIME_UTC: "1968-12-27T07:30:00Z",
    PROVENANCE: Object.assign(new FblPvnT(), { SOURCE_ID: "e2e-archive" }), EVENT_ORIGIN: fblEventOriginClass.ATMOSPHERIC_NUCLEAR_TEST,
  });
  const b = new fb.Builder(1024);
  FBL.finishFBLBuffer(b, rec.pack(b));
  return b.asUint8Array();
}

function buildSkiBytes() {
  const rec = Object.assign(new SKIT(), {
    ID: "e2e-sky-image",
    WCS: Object.assign(new SKIWcsProjectionT(), {
      CTYPE1: "RA---TAN", CTYPE2: "DEC--TAN", CRVAL1_DEG: 0, CRVAL2_DEG: -5.25, CRPIX1: 512.5, CRPIX2: 512.5,
      CD1_1: -1.5e-5, CD1_2: 0, CD2_1: 0, CD2_2: 1.5e-5, RADESYS: "ICRS",
    }),
    RADIOMETRY: Object.assign(new SKIRadiometryT(), { PIXEL_UNIT: "MJy/sr", ZERO_OFFSET: 0, PHOTMJSR: 0.25 }),
    PROVENANCE: Object.assign(new SkiPvnT(), { SOURCE_ID: "e2e-archive" }),
  });
  const b = new fb.Builder(1024);
  SKI.finishSKIBuffer(b, rec.pack(b));
  return b.asUint8Array();
}

function buildHelBytes() {
  const rec = Object.assign(new HELT(), {
    ROTOR_CONFIGURATION: RotorType.COAXIAL_OCTOCOPTER,
    PLANETARY_ENVIRONMENT: Object.assign(new HELPlanetaryEnvironmentT(), { CENTRAL_BODY: "TITAN", SURFACE_GRAVITY_M_S2: 1.352 }),
    HOP_DUTY_CYCLE: Object.assign(new HELHopDutyCycleT(), { POWER_SOURCE: helPowerKind.RTG_BATTERY, ROTOR_COUNT: 8 }),
  });
  const b = new fb.Builder(1024);
  HEL.finishHELBuffer(b, rec.pack(b));
  return b.asUint8Array();
}

function buildVwkBytes() {
  const rec = Object.assign(new VWKT(), {
    SESSION_ID: "e2e-drive", VEHICLE_ID: "e2e-ship", SEQUENCE: 3n,
    SEGMENTS: [Object.assign(new VWKSegmentT(), {
      KIND: vwkKind.CLOUD_PUNCH, START_EPOCH_TAI_S: 0, END_EPOCH_TAI_S: 1.5,
      START_POSITION_FIXED_M: new VwkVectorT(6380000, 0, 0.25), END_POSITION_FIXED_M: new VwkVectorT(6380000, 300, 0.25),
      SPEED_M_S: 200, DECAY_S: Infinity,
    })],
  });
  const b = new fb.Builder(1024);
  VWK.finishVWKBuffer(b, rec.pack(b));
  return b.asUint8Array();
}

function buildExoBytes() {
  const rec = Object.assign(new EXOT(), {
    PL_NAME: "e2e-candidate", RETRIEVED_AT: "2026-12-26T00:00:00Z", ARCHIVE_STATUS: exoDisposition.FALSE_POSITIVE,
    TRANSIT_DEPTH_PPM: 10250.5, TRANSIT_DURATION_HR: 2.75, IMPACT_PARAMETER: 0, EPOCH_BJD_TDB: 2461400.25,
    STELLAR_RADIUS_RSUN: 1.5, FALSE_POSITIVE_SCORE: 0.96875,
  });
  const b = new fb.Builder(1024);
  EXO.finishEXOBuffer(b, rec.pack(b));
  return b.asUint8Array();
}

function buildSsyBytes() {
  const rec = Object.assign(new SSYT(), {
    ID: "e2e-galaxy", RETRIEVED_AT: "2026-12-26T00:00:00Z",
    REDSHIFT_CMB: 0.1595, REDSHIFT_TYPE: ssyRedshiftType.SPECTROSCOPIC, LUMINOSITY_DISTANCE_MPC: 786.5, PECULIAR_VELOCITY_KM_S: 0,
    LOOKBACK_EPOCH: "2.02 Gyr before present",
    COSMOLOGY: Object.assign(new ssyCosmologyT(), { NAME: "Planck18", H0_KM_S_MPC: 67.66, OMEGA_M: 0.30966, OMEGA_K: 0 }),
  });
  const b = new fb.Builder(1024);
  SSY.finishSSYBuffer(b, rec.pack(b));
  return b.asUint8Array();
}

function buildStrBytes() {
  const rec = Object.assign(new STRT(), { ID: "e2e-star", RADIUS_RSUN: 0.1542, CONTAMINATION_RATIO: 0 });
  const b = new fb.Builder(1024);
  STR.finishSTRBuffer(b, rec.pack(b));
  return b.asUint8Array();
}

function buildLksBytes() {
  const rec = Object.assign(new LKST(), {
    ID: "e2e-link", SERVICE_CLASS: linkServiceClass.BACKHAUL_RELAY, RELAY_HOP_COUNT: 2, SPARE_CAPACITY_BPS: 0,
    ENTITY_ID2: "e2e-aircraft", OPTICAL_WAVELENGTH_NM: 1550,
  });
  const b = new fb.Builder(1024);
  LKS.finishLKSBuffer(b, rec.pack(b));
  return b.asUint8Array();
}

function buildTrnBytes() {
  const rec = Object.assign(new TRNT(), {
    SOURCES: [TerrainDataSource.SATELLITE_MULTI_VIEW_3DSM], PRODUCT_KIND: TerrainProductKind.DSM,
    MESH_ASSETS: [Object.assign(new TRNMeshAssetT(), {
      PRODUCT_KIND: TerrainProductKind.TILESET_3D_TILES_1_1, GSD_M: 0.5, CE90_M: 0, GCP_CONSTRAINED: true, TILESET_URI: "ipfs://e2e/tileset.json",
    })],
  });
  const b = new fb.Builder(1024);
  TRN.finishTRNBuffer(b, rec.pack(b));
  return b.asUint8Array();
}

// A NASA FIRMS near-real-time VIIRS row: it states a class of confidence, no percent and no type of event.
function buildFirBytes() {
  const rec = Object.assign(new FIRT(), {
    ID: "e2e-hotspot", PROVIDER: "NASA LANCE FIRMS", SATELLITE: "NOAA-20", INSTRUMENT: firInstrument.VIIRS,
    ACQ_EPOCH: "2026-12-26T09:42:00Z", RETRIEVED_AT: "2026-12-26T12:00:00Z", LAT_DEG: 6.51234, LON_DEG: 0, FRP_MW: 4.75,
    BRIGHTNESS_PRIMARY_K: 331.25, BRIGHTNESS_SECONDARY_K: 292.5, CONFIDENCE_CLASS: firConfidenceClass.NOMINAL,
    DAY_NIGHT: firDayNight.NIGHT, SCAN_KM: 0.5, TRACK_KM: 0.375, PRODUCT_VERSION: "2.0NRT",
  });
  const b = new fb.Builder(1024);
  FIR.finishFIRBuffer(b, rec.pack(b));
  return b.asUint8Array();
}

function buildSvcBytes() {
  const rec = Object.assign(new SVCT(), {
    ID: "e2e-berthing", OPERATION_TYPE: svcOperationType.BERTHED_LOGISTICS, PHASE: svcOperationPhase.CAPTURED,
    SERVICER_OBJECT_ID: "e2e-cargo-ship", CLIENT_OBJECT_ID: "e2e-station", DCK_REF_ID: "e2e-docking", START_EPOCH: "2026-12-26T09:00:00Z",
    HOST_STATION_ID: "e2e-station", BERTH_PORT_ID: "nadir", PRESSURIZED_VOLUME_M3: 27, CARGO_MASS_KG: 0, CREW_ACCESSIBLE: true,
  });
  const b = new fb.Builder(1024);
  SVC.finishSVCBuffer(b, rec.pack(b));
  return b.asUint8Array();
}

function buildDckBytes() {
  const rec = Object.assign(new DCKT(), {
    CASE_ID: "e2e-passageway", CONTACT_MODE: dckMode.UNSPECIFIED,
    SURFACE_MATING: Object.assign(new SurfaceMatingInterfaceT(), {
      IS_PRESSURIZED: true, INTERNAL_PRESSURE_KPA: 56.5, DEPLOYED_LENGTH_M: 3.2, CLEAR_DIAMETER_M: 1.1, MAX_SLOPE_DEG: 0,
      POWER_TRANSFER_KW: 10.5, FLUID_GAS_TRANSFER: true, MATING_STANDARD: SurfaceMatingStandard.LUNAR_COMMON_BERTHING, INTERFACE_NAME: "e2e-tunnel",
    }),
  });
  const b = new fb.Builder(1024);
  DCK.finishDCKBuffer(b, rec.pack(b));
  return b.asUint8Array();
}

function buildOoeBytes() {
  const rec = Object.assign(new OOET(), {
    ID: "e2e-separation", CATEGORY: eventCategory.SEPARATION, RESULT: eventResult.PENDING, EVENT_TIME: "2026-12-26T09:00:00Z",
    SECONDARY_OBJECT_ID: "e2e-module", ATTACHMENT_MODE: ooeAttachmentMode.FREE, SEPARATION_MECHANISM: "springs", OUT_OF_CONTACT: true,
    CONFIRMATION_OUTCOME: ooeAssessmentOutcome.CONTRADICTED, OPERATIONAL_CONSTRAINTS: ["solar conjunction"],
    ASSESSMENTS: [
      Object.assign(new OOEAssessmentT(), {
        ASSESSMENT_EPOCH: "2026-12-26T10:00:00Z", SOURCE: "operator", OUTCOME: ooeAssessmentOutcome.INDICATED_SUCCESS,
        EVIDENCE_TYPE: ooeEvidenceType.DIRECT_TELEMETRY, SUPERSEDED: true,
      }),
      Object.assign(new OOEAssessmentT(), {
        ASSESSMENT_EPOCH: "2026-12-26T18:00:00Z", SOURCE: "operator", OUTCOME: ooeAssessmentOutcome.CONTRADICTED,
        EVIDENCE_TYPE: ooeEvidenceType.INDIRECT_OBSERVABLE, EVIDENCE_DESCRIPTION: "the attitude did not change",
      }),
    ],
  });
  const b = new fb.Builder(1024);
  OOE.finishOOEBuffer(b, rec.pack(b));
  return b.asUint8Array();
}

function buildSoiBytes() {
  const rec = Object.assign(new SOIT(), {
    ID: "e2e-characterization",
    CHARACTERIZATION: Object.assign(new SOICharacterizationT(), {
      EPOCH: "2026-12-26T09:00:00Z", SOURCE_SOI_IDS: ["e2e-night-1", "e2e-night-2"], SPIN_PERIOD_S: 12.6, SPIN_AXIS_RA_DEG: 0, TUMBLING: true,
      ATTITUDE_QUAT: [0, 0, 0, 1], SHAPE_CLASS: soiShapeClass.BOX_WING, EST_LENGTH_M: 4.5, METHOD: soiCharacterizationMethod.CONVEX_INVERSION,
      MATERIALS: [Object.assign(new SOIMaterialEstimateT(), { MATERIAL_CLASS: "SOLAR_CELL", BRDF_MODEL: "COOK_TORRANCE", AREA_FRACTION: 0.625 })],
      VISIBILITY_SIGNATURES: [Object.assign(new SOIVisibilitySignatureT(), { PHASE_ANGLE_DEG: 0, PREDICTED_VMAG: 11.5, SENSOR_NAME: "e2e-telescope", DETECTABLE: true })],
    }),
  });
  const b = new fb.Builder(1024);
  SOI.finishSOIBuffer(b, rec.pack(b));
  return b.asUint8Array();
}

function buildRfoBytes() {
  const rec = Object.assign(new RFOT(), {
    ID: "e2e-signal", OBSERVER: "e2e-observer", FIRST_OBSERVED: "2026-12-01", LAST_OBSERVED: "2026-12-26",
    SIBLING_COMPARISON: rfoSiblingComparison.OBJECT_ONLY, SIBLING_GROUP: "e2e-constellation",
    SIGNAL_STRUCTURE: Object.assign(new RFOSignalStructureT(), {
      MODULATION_TYPE: "BPSK", DIFFERENTIAL_CODING: true, SYMBOL_RATE_BAUD: 50.5, INTERLEAVER_TYPE: "BLOCK", INTERLEAVER_ROWS: 24, INTERLEAVER_COLS: 16,
      FEC_TYPE: rfoFecType.CONVOLUTIONAL, FEC_CONSTRAINT_LENGTH: 7, FEC_RATE: "1/2", FEC_GENERATORS: "171,133 octal",
      SCRAMBLER_PERIOD_BITS: 4294967295, CONTENT_ASSESSMENT: rfoContentAssessment.LIKELY_ENCRYPTED,
    }),
  });
  const b = new fb.Builder(1024);
  RFO.finishRFOBuffer(b, rec.pack(b));
  return b.asUint8Array();
}

// Two objects whose catalog numbers were exchanged: no propulsion gives this change, and the other number is known.
function buildMdeBytes() {
  const rec = Object.assign(new MDET(), {
    DETECT_REPORT: Object.assign(new MDEDetectReportT(), {
      OPTIONS: Object.assign(new MDEDetectOptionsT(), { MAX_CONTINUOUS_ACCEL_M_S2: 0.001, CROSSTAG_BOUND_MULTIPLIER: 1.5 }),
      OBJECTS: [Object.assign(new MDEObjectDetectionT(), {
        OBJECT_KEY: "e2e-object", NORAD_CAT_ID: 99001,
        EVENTS: [
          Object.assign(new MDEEventT(), {
            DETECTOR: mdeDetector.Crossing, TIME_MS: 1798275600000n, DISPOSITION: mdeEventDisposition.SUSPECTED_CATALOG_CROSSTAG,
            IMPLIED_ACCEL_M_S2: 0.0625, PROPULSION_BOUND_RATIO: 62.5, INTERMEDIATE_EPOCHS: 0, CANDIDATE_SWAP_NORAD_ID: 99002,
          }),
          Object.assign(new MDEEventT(), { DETECTOR: mdeDetector.RateChange, TIME_MS: 1798362000000n }),
        ],
      })],
    }),
  });
  const b = new fb.Builder(1024);
  MDE.finishMDEBuffer(b, rec.pack(b));
  return b.asUint8Array();
}

function buildWxfBytes() {
  const rec = Object.assign(new WXFT(), {
    FIELD_ID: "e2e-dust", VARIABLE: wxfVariable.DustAerosolOpticalDepth, UNITS: "1", LEVEL_KIND: wxfLevelKind.EntireAtmosphere,
    CHANNEL_WAVELENGTH_UM: 0.55, GRID: Object.assign(new WXFGridT(), { LAT0: 10, LON0: 0, DLAT: 0.5, DLON: 0.625, NLAT: 2, NLON: 2 }),
    VALUES: [0, 0.25, 1.5, NaN], MISSING_COUNT: 1,
  });
  const b = new fb.Builder(1024);
  WXF.finishWXFBuffer(b, rec.pack(b));
  return b.asUint8Array();
}

function buildComBytes() {
  const rec = Object.assign(new COMT(), {
    SYSTEM_ID: 1,
    ROAMING_OVERLAY: Object.assign(new ComRoamingOverlayT(), {
      GOVERNANCE_TIER: ComNetworkGovernanceTier.HYBRID_ROAMING, C2_AUTHORITY_EPM_ID: "e2e-ministry", HOST_CONSTELLATION_ID: "e2e-host",
      FALLBACK_CONSTELLATION_ID: "e2e-sovereign", SERVICE_PROFILE: "e2e-service", ROAMING_TERMINAL_COUNT: 4294967295,
      CUTOVER_TARGET_EPOCH: "2028-01-01T00:00:00Z", DISPLACED_LAUNCH_IDS: ["e2e-launch-1", "e2e-launch-2"],
    }),
  });
  const b = new fb.Builder(1024);
  COM.finishCOMBuffer(b, rec.pack(b));
  return b.asUint8Array();
}

function buildRocBytes() {
  const rec = Object.assign(new ROCT(), {
    NAME: "e2e-vehicle",
    STAGES: [
      Object.assign(new STAGET(), {
        STAGE_NUMBER: 1, REUSABLE: true, RECOVERY_MODE: StageRecoveryMode.WINGED_RUNWAY, RATED_REUSE_CYCLES: 100,
        MANUFACTURER_EPM_ID: "e2e-maker", COMPATIBLE_PARTNER_STAGES: ["e2e-upper-stage"], HYPERSONIC_L_OVER_D: 1.25,
      }),
      Object.assign(new STAGET(), { STAGE_NUMBER: 2 }),
    ],
  });
  const b = new fb.Builder(1024);
  ROC.finishROCBuffer(b, rec.pack(b));
  return b.asUint8Array();
}

function buildSenBytes() {
  const rec = Object.assign(new SENT(), {
    ID: "e2e-receiver",
    QUANTUM_RF_RECEIVER: Object.assign(new QuantumRfReceiverSpecT(), {
      TRANSDUCER_KIND: QuantumRfTransducerKind.RYDBERG_VAPOR_CELL, ATOMIC_SPECIES: "Cs-133", INTERROGATION_METHOD: "SUPERHETERODYNE_OPTICAL",
      MIN_FREQ_HZ: 0, MAX_FREQ_HZ: 40e9, RF_IMAGING_CAPABLE: true,
    }),
  });
  const b = new fb.Builder(1024);
  SEN.finishSENBuffer(b, rec.pack(b));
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

const oxcRecord = buildOxcBytes();
const pftRecord = buildPftBytes();
const lamRecord = buildLamBytes();
const scnRecord = buildScnBytes();
check(OXC.bufferHasIdentifier(new fb.ByteBuffer(oxcRecord)), `built $OXC (${oxcRecord.length} B)`);
check(PFT.bufferHasIdentifier(new fb.ByteBuffer(pftRecord)), `built $PFT (${pftRecord.length} B)`);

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

  const lane = (schema) => ({ schema, providerId: "oxc-pft-e2e", sourceName: "oxc-pft-e2e", batchId: "oxc-pft-e2e-1" });
  const { COMPARISON: oxc } = OXC.getRootAsOXC(new fb.ByteBuffer(await roundTripLane(lane("OXC.fbs"), oxcRecord))).unpack();
  assert.equal(oxc.OUTCOME, oxcOutcome.AMBIGUOUS);
  assert.equal(oxc.FIT_MARGIN_BIC, 0);
  assert.ok(Number.isNaN(oxc.MIN_BIC_MARGIN), "a margin that was not given is NaN, never zero");
  assert.deepEqual(oxc.FIT_RANKING, ["passive", "impulse"]);
  assert.deepEqual([oxc.SCORES[0].MECHANISM, oxc.SCORES[0].BIC], [oxcMechanism.PASSIVE, 84.9]);

  const pft = PFT.getRootAsPFT(new fb.ByteBuffer(await roundTripLane(lane("PFT.fbs"), pftRecord))).unpack();
  assert.equal(pft.SOURCE_KIND, pftSourceKind.LAUNCH_EXHAUST);
  assert.deepEqual([pft.PUFFS[0].RELEASE_TIME_S, pft.PUFFS[0].ALTITUDE_M], [0, 1250.5]);
  assert.ok(Number.isNaN(pft.PUFFS[0].WIND_E_M_PER_S), "a wind that was not given is NaN, never zero");
  assert.deepEqual([pft.PUFFS[0].LOADS[0].MATTER, pft.PUFFS[0].LOADS[0].MASS_KG, pft.PUFFS[0].LOADS[0].END_S], [pftMatter.WATER_ICE, 12.5, Infinity]);

  const { REFERENCE_ASCENT: own } = LAM.getRootAsLAM(new fb.ByteBuffer(await roundTripLane(lane("LAM.fbs"), lamRecord))).unpack();
  assert.deepEqual([own.MATCH, own.ORIGIN, own.VEHICLE_NAME, own.MISSION_NAME, own.CUTOFF_TIME_FROM_LAUNCH_S],
    [lamReferenceMatch.OTHER_VEHICLE, lamReferenceOrigin.PRODUCER, "Falcon 9", "CRS-16", 518.5]);
  assert.ok(Number.isNaN(own.SCALED_AFTER_S), "a scaling that was not given is NaN, never zero");

  const { REFERENCES: [placed] } = SCN.getRootAsSCN(new fb.ByteBuffer(await roundTripLane(lane("SCN.fbs"), scnRecord))).unpack();
  assert.deepEqual([placed.TRAJECTORY_CID, placed.ATTITUDE_CID], ["e2e-orbit-cid", "e2e-attitude-cid"]);

  const pvd = PVD.getRootAsPVD(new fb.ByteBuffer(await roundTripLane(lane("PVD.fbs"), buildPvdBytes()))).unpack();
  assert.deepEqual([pvd.VEHICLE_ID, pvd.REALITY, pvd.EMPTY_MASS_KG], ["e2e-ship", pvdReality.FICTIONAL, 9000]);
  assert.deepEqual([pvd.START_SPEED_M_S, pvd.WHEELS[0].RADIUS_M, pvd.WHEELS[0].WIDTH_M], [55, 0.25, NaN]);
  assert.ok(Number.isNaN(pvd.LENGTH_M), "a length that was not given is NaN, never zero");

  const { OUTPUT: step } = PVS.getRootAsPVS(new fb.ByteBuffer(await roundTripLane(lane("PVS.fbs"), buildPvsBytes()))).unpack();
  assert.deepEqual([step.CENTER_NAIF_ID, step.VELOCITY_FIXED_M_S.Y, step.POSITION_FIXED_M], [301, 0.25, null]);
  assert.deepEqual([step.WHEELS[0].CONTACT, step.WHEELS[0].SINKAGE_M], [true, 0]);
  assert.ok(Number.isNaN(step.WHEELS[0].LOAD_N), "a load that was not given is NaN, never zero");

  const lcv = LCV.getRootAsLCV(new fb.ByteBuffer(await roundTripLane(lane("LCV.fbs"), buildLcvBytes()))).unpack();
  const [curve] = lcv.SERIES;
  assert.deepEqual([lcv.ID, lcv.TARGET_KIND, curve.TIME_JD, curve.DETECTED], ["e2e-star", lcvTargetKind.STAR, [2461400.25, 2461401.25], [true, false]]);
  assert.deepEqual([curve.MAG, curve.LIMIT_MAG], [[12.5, NaN], [17, 0]], "a magnitude that was not given is NaN, a zero stays a zero");
  assert.deepEqual([curve.RELATIVE_FLUX, curve.RELATIVE_FLUX_UNC], [[1, 0], [0.001, NaN]], "an uncertainty that was not given is NaN, a zero flux stays a zero");
  assert.ok(Number.isNaN(lcv.RA) && curve.FLUX_DENSITY_JY.length === 0, "what the source does not give reads as not given");

  const gdi = GDI.getRootAsGDI(new fb.ByteBuffer(await roundTripLane(lane("GDI.fbs"), buildGdiBytes()))).unpack();
  assert.deepEqual([gdi.IMAGE_TIME, gdi.IMAGE_TIME_UNCERTAINTY_S, gdi.EPOCH_SOURCE, gdi.EPHEMERIS_REF],
    ["1968-12-27T07:30:17Z", 90, gdiEpochMethod.EPHEMERIS_LIMB_FIT, "e2e-ephemeris-cid"]);
  assert.equal(gdi.POSE_FIT_RMS_PX, 0, "a perfect pose fit stays a zero");
  assert.ok(Number.isNaN(gdi.CLOUD_COVER_PCT), "a cloud cover that was not given is NaN, never zero");

  const fbl = FBL.getRootAsFBL(new fb.ByteBuffer(await roundTripLane(lane("FBL.fbs"), buildFblBytes()))).unpack();
  assert.deepEqual([fbl.EVENT_ORIGIN, fbl.NETWORK, fbl.PROVENANCE.SOURCE_ID],
    [fblEventOriginClass.ATMOSPHERIC_NUCLEAR_TEST, fblSourceNetwork.HISTORICAL_FLASH_ARCHIVE, "e2e-archive"]);
  assert.ok(Number.isNaN(fbl.PEAK_TIME_UNCERTAINTY_S), "an uncertainty that was not given is NaN, never zero");

  const ski = SKI.getRootAsSKI(new fb.ByteBuffer(await roundTripLane(lane("SKI.fbs"), buildSkiBytes()))).unpack();
  const { WCS: wcs, RADIOMETRY: radiometry } = ski;
  assert.deepEqual([wcs.CTYPE1, wcs.CTYPE2, wcs.CRVAL1_DEG, wcs.CRVAL2_DEG, wcs.CRPIX1, wcs.CRPIX2, wcs.RADESYS],
    ["RA---TAN", "DEC--TAN", 0, -5.25, 512.5, 512.5, "ICRS"]);
  assert.deepEqual([wcs.CD1_1, wcs.CD1_2, wcs.CD2_1, wcs.CD2_2], [-1.5e-5, 0, 0, 1.5e-5]);
  assert.deepEqual([radiometry.PIXEL_UNIT, radiometry.ZERO_OFFSET, radiometry.PHOTMJSR], ["MJy/sr", 0, 0.25]);
  assert.ok(Number.isNaN(wcs.EQUINOX) && Number.isNaN(radiometry.PHOTFLAM), "a calibration that was not given is NaN, never zero");
  assert.equal(ski.PROVENANCE.SOURCE_ID, "e2e-archive");

  const hel = HEL.getRootAsHEL(new fb.ByteBuffer(await roundTripLane(lane("HEL.fbs"), buildHelBytes()))).unpack();
  const { PLANETARY_ENVIRONMENT: air, HOP_DUTY_CYCLE: hop } = hel;
  assert.deepEqual([hel.ROTOR_CONFIGURATION, air.CENTRAL_BODY, air.SURFACE_GRAVITY_M_S2], [RotorType.COAXIAL_OCTOCOPTER, "TITAN", 1.352]);
  assert.deepEqual([hop.POWER_SOURCE, hop.ROTOR_COUNT, hop.COAXIAL_PAIRS], [helPowerKind.RTG_BATTERY, 8, -1], "a count that was not given is -1");
  assert.ok(Number.isNaN(air.AMBIENT_TEMP_K) && Number.isNaN(hop.MAX_HOP_RANGE_KM), "what was not given is NaN, never zero");

  const vwk = VWK.getRootAsVWK(new fb.ByteBuffer(await roundTripLane(lane("VWK.fbs"), buildVwkBytes()))).unpack();
  const [wake] = vwk.SEGMENTS;
  assert.deepEqual([vwk.SESSION_ID, vwk.VEHICLE_ID, vwk.SEQUENCE], ["e2e-drive", "e2e-ship", 3n]);
  assert.equal(vwk.CENTER_NAIF_ID, 399, "a center that was not given is the Earth");
  assert.deepEqual([wake.KIND, wake.START_EPOCH_TAI_S, wake.END_EPOCH_TAI_S, wake.SPEED_M_S, wake.DECAY_S], [vwkKind.CLOUD_PUNCH, 0, 1.5, 200, Infinity]);
  assert.deepEqual([wake.START_POSITION_FIXED_M.X, wake.END_POSITION_FIXED_M.Y, wake.END_POSITION_FIXED_M.Z, wake.DIRECTION_FIXED], [6380000, 300, 0.25, null]);
  assert.ok(Number.isNaN(wake.MACH), "a Mach number that was not given is NaN, never zero");

  const exo = EXO.getRootAsEXO(new fb.ByteBuffer(await roundTripLane(lane("EXO.fbs"), buildExoBytes()))).unpack();
  assert.deepEqual([exo.PL_NAME, exo.ARCHIVE_STATUS, exo.TRANSIT_DEPTH_PPM, exo.TRANSIT_DURATION_HR, exo.EPOCH_BJD_TDB, exo.STELLAR_RADIUS_RSUN, exo.FALSE_POSITIVE_SCORE],
    ["e2e-candidate", exoDisposition.FALSE_POSITIVE, 10250.5, 2.75, 2461400.25, 1.5, 0.96875]);
  assert.equal(exo.IMPACT_PARAMETER, 0, "a central transit stays a zero");
  assert.ok(Number.isNaN(exo.ODD_EVEN_SIGMA), "a vetting test that was not given is NaN, never zero");

  const ssy = SSY.getRootAsSSY(new fb.ByteBuffer(await roundTripLane(lane("SSY.fbs"), buildSsyBytes()))).unpack();
  const { COSMOLOGY: model } = ssy;
  assert.deepEqual([ssy.REDSHIFT_CMB, ssy.REDSHIFT_TYPE, ssy.LUMINOSITY_DISTANCE_MPC, ssy.PECULIAR_VELOCITY_KM_S, ssy.LOOKBACK_EPOCH],
    [0.1595, ssyRedshiftType.SPECTROSCOPIC, 786.5, 0, "2.02 Gyr before present"]);
  assert.deepEqual([model.NAME, model.H0_KM_S_MPC, model.OMEGA_M, model.OMEGA_K], ["Planck18", 67.66, 0.30966, 0]);
  assert.ok(Number.isNaN(ssy.REDSHIFT_HELIO) && Number.isNaN(model.OMEGA_R), "a redshift or density that was not given is NaN, never zero");

  const str = STR.getRootAsSTR(new fb.ByteBuffer(await roundTripLane(lane("STR.fbs"), buildStrBytes()))).unpack();
  assert.deepEqual([str.ID, str.RADIUS_RSUN, str.CONTAMINATION_RATIO], ["e2e-star", 0.1542, 0]);
  assert.ok(Number.isNaN(str.MASS_MSUN), "a mass that was not given is NaN, never zero");

  const lks = LKS.getRootAsLKS(new fb.ByteBuffer(await roundTripLane(lane("LKS.fbs"), buildLksBytes()))).unpack();
  assert.deepEqual([lks.SERVICE_CLASS, lks.RELAY_HOP_COUNT, lks.SPARE_CAPACITY_BPS, lks.ENTITY_ID2, lks.OPTICAL_WAVELENGTH_NM],
    [linkServiceClass.BACKHAUL_RELAY, 2, 0, "e2e-aircraft", 1550]);
  assert.ok(Number.isNaN(lks.WPT_BEAM_POWER_W) && Number.isNaN(lks.QBER), "a power or error rate that was not given is NaN, never zero");

  const trn = TRN.getRootAsTRN(new fb.ByteBuffer(await roundTripLane(lane("TRN.fbs"), buildTrnBytes()))).unpack();
  const [mesh] = trn.MESH_ASSETS;
  assert.deepEqual([trn.SOURCES, trn.PRODUCT_KIND], [[TerrainDataSource.SATELLITE_MULTI_VIEW_3DSM], TerrainProductKind.DSM]);
  assert.deepEqual([mesh.PRODUCT_KIND, mesh.GSD_M, mesh.CE90_M, mesh.GCP_CONSTRAINED, mesh.TILESET_URI],
    [TerrainProductKind.TILESET_3D_TILES_1_1, 0.5, 0, true, "ipfs://e2e/tileset.json"]);
  assert.ok(Number.isNaN(mesh.LE90_M), "an accuracy that was not given is NaN, never zero");

  const fir = FIR.getRootAsFIR(new fb.ByteBuffer(await roundTripLane(lane("FIR.fbs"), buildFirBytes()))).unpack();
  assert.deepEqual([fir.ID, fir.PROVIDER, fir.SATELLITE, fir.INSTRUMENT, fir.ACQ_EPOCH, fir.PRODUCT_VERSION],
    ["e2e-hotspot", "NASA LANCE FIRMS", "NOAA-20", firInstrument.VIIRS, "2026-12-26T09:42:00Z", "2.0NRT"]);
  assert.deepEqual([fir.LAT_DEG, fir.LON_DEG, fir.FRP_MW, fir.BRIGHTNESS_PRIMARY_K, fir.BRIGHTNESS_SECONDARY_K, fir.SCAN_KM, fir.TRACK_KM],
    [6.51234, 0, 4.75, 331.25, 292.5, 0.5, 0.375], "a pixel on the prime meridian keeps its zero");
  assert.deepEqual([fir.CONFIDENCE_CLASS, fir.DAY_NIGHT, fir.EVENT_TYPE], [firConfidenceClass.NOMINAL, firDayNight.NIGHT, firEventType.UNKNOWN]);
  assert.ok(Number.isNaN(fir.CONFIDENCE_PCT), "a percent that the source did not state is NaN, never zero");

  const svc = SVC.getRootAsSVC(new fb.ByteBuffer(await roundTripLane(lane("SVC.fbs"), buildSvcBytes()))).unpack();
  assert.deepEqual([svc.ID, svc.OPERATION_TYPE, svc.PHASE, svc.SERVICER_OBJECT_ID, svc.CLIENT_OBJECT_ID, svc.DCK_REF_ID],
    ["e2e-berthing", svcOperationType.BERTHED_LOGISTICS, svcOperationPhase.CAPTURED, "e2e-cargo-ship", "e2e-station", "e2e-docking"]);
  assert.deepEqual([svc.HOST_STATION_ID, svc.BERTH_PORT_ID, svc.PRESSURIZED_VOLUME_M3, svc.CARGO_MASS_KG, svc.CREW_ACCESSIBLE],
    ["e2e-station", "nadir", 27, 0, true], "an empty hold stays a zero");
  assert.ok(Number.isNaN(svc.PROPELLANT_MASS_TRANSFERRED_KG) && Number.isNaN(svc.EXPECTED_LIFE_EXTENSION_YR), "a mass or a life that was not given is NaN, never zero");
  assert.deepEqual([svc.FUEL_INTERFACE_TYPE, svc.END_EPOCH], [svcFuelInterfaceType.UNKNOWN, null]);

  const dck = DCK.getRootAsDCK(new fb.ByteBuffer(await roundTripLane(lane("DCK.fbs"), buildDckBytes()))).unpack();
  const { SURFACE_MATING: tunnel } = dck;
  assert.deepEqual([dck.CASE_ID, dck.CONTACT_MODE], ["e2e-passageway", dckMode.UNSPECIFIED], "an interface alone is not a docking");
  assert.deepEqual([tunnel.IS_PRESSURIZED, tunnel.INTERNAL_PRESSURE_KPA, tunnel.DEPLOYED_LENGTH_M, tunnel.CLEAR_DIAMETER_M, tunnel.MAX_SLOPE_DEG, tunnel.POWER_TRANSFER_KW],
    [true, 56.5, 3.2, 1.1, 0, 10.5]);
  assert.deepEqual([tunnel.FLUID_GAS_TRANSFER, tunnel.THERMAL_LOOP_TRANSFER, tunnel.MATING_STANDARD, tunnel.INTERFACE_NAME],
    [true, false, SurfaceMatingStandard.LUNAR_COMMON_BERTHING, "e2e-tunnel"]);
  assert.ok(Number.isNaN(tunnel.STRUCTURAL_LOAD_CAPACITY_N), "a load that was not given is NaN, never zero");

  const ooe = OOE.getRootAsOOE(new fb.ByteBuffer(await roundTripLane(lane("OOE.fbs"), buildOoeBytes()))).unpack();
  assert.deepEqual([ooe.CATEGORY, ooe.RESULT, ooe.SECONDARY_OBJECT_ID, ooe.ATTACHMENT_MODE, ooe.SEPARATION_MECHANISM, ooe.OUT_OF_CONTACT, ooe.OPERATIONAL_CONSTRAINTS],
    [eventCategory.SEPARATION, eventResult.PENDING, "e2e-module", ooeAttachmentMode.FREE, "springs", true, ["solar conjunction"]]);
  assert.equal(ooe.CONFIRMATION_OUTCOME, ooeAssessmentOutcome.CONTRADICTED);
  assert.deepEqual(ooe.ASSESSMENTS.map((a) => [a.OUTCOME, a.EVIDENCE_TYPE, a.EVIDENCE_DESCRIPTION, a.SUPERSEDED]), [
    [ooeAssessmentOutcome.INDICATED_SUCCESS, ooeEvidenceType.DIRECT_TELEMETRY, null, true],
    [ooeAssessmentOutcome.CONTRADICTED, ooeEvidenceType.INDIRECT_OBSERVABLE, "the attitude did not change", false],
  ], "an assessment that a later one replaced stays, in order");

  const { CHARACTERIZATION: found } = SOI.getRootAsSOI(new fb.ByteBuffer(await roundTripLane(lane("SOI.fbs"), buildSoiBytes()))).unpack();
  assert.deepEqual([found.SOURCE_SOI_IDS, found.SPIN_PERIOD_S, found.SPIN_AXIS_RA_DEG, found.TUMBLING, found.ATTITUDE_QUAT, found.ATTITUDE_COV],
    [["e2e-night-1", "e2e-night-2"], 12.6, 0, true, [0, 0, 0, 1], []]);
  assert.deepEqual([found.SHAPE_CLASS, found.EST_LENGTH_M, found.METHOD], [soiShapeClass.BOX_WING, 4.5, soiCharacterizationMethod.CONVEX_INVERSION]);
  assert.deepEqual([found.MATERIALS[0].MATERIAL_CLASS, found.MATERIALS[0].BRDF_MODEL, found.MATERIALS[0].AREA_FRACTION], ["SOLAR_CELL", "COOK_TORRANCE", 0.625]);
  const [seen] = found.VISIBILITY_SIGNATURES;
  assert.deepEqual([seen.PHASE_ANGLE_DEG, seen.PREDICTED_VMAG, seen.SENSOR_NAME, seen.DETECTABLE], [0, 11.5, "e2e-telescope", true]);
  assert.ok(Number.isNaN(found.SPIN_AXIS_DEC_DEG) && Number.isNaN(found.EST_WIDTH_M) && Number.isNaN(found.MATERIALS[0].CONFIDENCE), "what was not worked out is NaN, never zero");

  const rfo = RFO.getRootAsRFO(new fb.ByteBuffer(await roundTripLane(lane("RFO.fbs"), buildRfoBytes()))).unpack();
  const { SIGNAL_STRUCTURE: signal } = rfo;
  assert.deepEqual([rfo.OBSERVER, rfo.FIRST_OBSERVED, rfo.LAST_OBSERVED, rfo.SIBLING_COMPARISON, rfo.SIBLING_GROUP],
    ["e2e-observer", "2026-12-01", "2026-12-26", rfoSiblingComparison.OBJECT_ONLY, "e2e-constellation"]);
  assert.deepEqual([signal.MODULATION_TYPE, signal.DIFFERENTIAL_CODING, signal.SYMBOL_RATE_BAUD, signal.INTERLEAVER_TYPE, signal.INTERLEAVER_ROWS, signal.INTERLEAVER_COLS],
    ["BPSK", true, 50.5, "BLOCK", 24, 16]);
  assert.deepEqual([signal.FEC_TYPE, signal.FEC_CONSTRAINT_LENGTH, signal.FEC_RATE, signal.FEC_GENERATORS, signal.SCRAMBLER_PERIOD_BITS, signal.CONTENT_ASSESSMENT],
    [rfoFecType.CONVOLUTIONAL, 7, "1/2", "171,133 octal", 4294967295, rfoContentAssessment.LIKELY_ENCRYPTED]);
  assert.ok(Number.isNaN(signal.SERVICE_CYCLE_S) && signal.SYNC_MARKER_SYMBOLS === 0, "a cycle that was not given is NaN, a count that was not given is 0");

  const { DETECT_REPORT: report } = MDE.getRootAsMDE(new fb.ByteBuffer(await roundTripLane(lane("MDE.fbs"), buildMdeBytes()))).unpack();
  assert.deepEqual([report.OPTIONS.MAX_CONTINUOUS_ACCEL_M_S2, report.OPTIONS.CROSSTAG_BOUND_MULTIPLIER], [0.001, 1.5]);
  const [crosstag, uncompared] = report.OBJECTS[0].EVENTS;
  assert.deepEqual([crosstag.DISPOSITION, crosstag.TIME_MS, crosstag.IMPLIED_ACCEL_M_S2, crosstag.PROPULSION_BOUND_RATIO, crosstag.INTERMEDIATE_EPOCHS, crosstag.CANDIDATE_SWAP_NORAD_ID, crosstag.MNV_ID],
    [mdeEventDisposition.SUSPECTED_CATALOG_CROSSTAG, 1798275600000n, 0.0625, 62.5, 0, 99002, null], "an exchange names the other object and no maneuver");
  assert.deepEqual([uncompared.DISPOSITION, uncompared.CANDIDATE_SWAP_NORAD_ID], [mdeEventDisposition.UNSPECIFIED, 0]);
  assert.ok(Number.isNaN(uncompared.IMPLIED_ACCEL_M_S2) && Number.isNaN(uncompared.PROPULSION_BOUND_RATIO), "what was not computed is NaN, never zero");

  const wxf = WXF.getRootAsWXF(new fb.ByteBuffer(await roundTripLane(lane("WXF.fbs"), buildWxfBytes()))).unpack();
  assert.deepEqual([wxf.FIELD_ID, wxf.VARIABLE, wxf.UNITS, wxf.LEVEL_KIND, wxf.CHANNEL_WAVELENGTH_UM, wxf.GRID.DLON, wxf.MISSING_COUNT],
    ["e2e-dust", wxfVariable.DustAerosolOpticalDepth, "1", wxfLevelKind.EntireAtmosphere, Math.fround(0.55), 0.625, 1]);
  assert.deepEqual(wxf.VALUES, [0, 0.25, 1.5, NaN], "air without dust is a zero, a missing cell is NaN");

  const { ROAMING_OVERLAY: roaming } = COM.getRootAsCOM(new fb.ByteBuffer(await roundTripLane(lane("COM.fbs"), buildComBytes()))).unpack();
  assert.deepEqual([roaming.GOVERNANCE_TIER, roaming.C2_AUTHORITY_EPM_ID, roaming.HOST_CONSTELLATION_ID, roaming.FALLBACK_CONSTELLATION_ID, roaming.SERVICE_PROFILE],
    [ComNetworkGovernanceTier.HYBRID_ROAMING, "e2e-ministry", "e2e-host", "e2e-sovereign", "e2e-service"]);
  assert.deepEqual([roaming.ROAMING_TERMINAL_COUNT, roaming.CUTOVER_TARGET_EPOCH, roaming.DISPLACED_LAUNCH_IDS, roaming.THEATER_SCOPE],
    [4294967295, "2028-01-01T00:00:00Z", ["e2e-launch-1", "e2e-launch-2"], null], "a region that was not given is absent");

  const [winged, unstated] = ROC.getRootAsROC(new fb.ByteBuffer(await roundTripLane(lane("ROC.fbs"), buildRocBytes()))).unpack().STAGES;
  assert.deepEqual([winged.REUSABLE, winged.RECOVERY_MODE, winged.RATED_REUSE_CYCLES, winged.MANUFACTURER_EPM_ID, winged.COMPATIBLE_PARTNER_STAGES, winged.HYPERSONIC_L_OVER_D],
    [true, StageRecoveryMode.WINGED_RUNWAY, 100, "e2e-maker", ["e2e-upper-stage"], 1.25]);
  assert.deepEqual([unstated.REUSABLE, unstated.RECOVERY_MODE, unstated.RATED_REUSE_CYCLES, unstated.MANUFACTURER_EPM_ID], [false, StageRecoveryMode.UNSPECIFIED, 0, null], "a stage that states nothing is not called expendable");
  assert.ok(Number.isNaN(unstated.HYPERSONIC_L_OVER_D), "a lift over drag that was not given is NaN, never zero");

  const { QUANTUM_RF_RECEIVER: receiver } = SEN.getRootAsSEN(new fb.ByteBuffer(await roundTripLane(lane("SEN.fbs"), buildSenBytes()))).unpack();
  assert.deepEqual([receiver.TRANSDUCER_KIND, receiver.ATOMIC_SPECIES, receiver.INTERROGATION_METHOD, receiver.MIN_FREQ_HZ, receiver.MAX_FREQ_HZ, receiver.RF_IMAGING_CAPABLE],
    [QuantumRfTransducerKind.RYDBERG_VAPOR_CELL, "Cs-133", "SUPERHETERODYNE_OPTICAL", 0, 40e9, true], "a receiver that starts at 0 Hz keeps its zero");
  assert.ok(Number.isNaN(receiver.FIELD_SENSITIVITY_UV_M_RT_HZ), "a sensitivity that was not given is NaN, never zero");

  if (failures) throw new Error(`${failures} check(s) failed`);
  console.log("OXC-PFT-NODE-E2E PASS: $OXC, $PFT, $LAM, $SCN, $PVD, $PVS, $LCV, $GDI, $FBL, $SKI, $HEL, $VWK, $EXO, $SSY, $STR, $LKS, $TRN, $FIR, $SVC, $DCK, $OOE, $SOI, $RFO, $MDE, $WXF, $COM, $ROC and $SEN stored through the publish lane, signed, and read back byte-for-byte");
} catch (error) {
  failed = error;
  console.error(`OXC-PFT-NODE-E2E FAIL: ${error.message}`);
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
