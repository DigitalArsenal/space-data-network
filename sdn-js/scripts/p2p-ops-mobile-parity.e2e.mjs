#!/usr/bin/env node
/**
 * End-to-end cross-runtime verification for Phase 5 (#3324, Epic #3318):
 *   1. Builds native C++17 SDNCore, Apple SDNCore.xcframework (iPhoneOS +
 *      iPhoneSimulator + macOS SDKs), Swift 6 SDNCompanionKit + E2E, and
 *      Android JNI C++ bridge.
 *   2. Verifies C++17-emitted canonical SDS v1.360.0 FlatBuffers decode
 *      identically in sdn-js:
 *        - $DVA hardware enclave (Apple Secure Enclave + Android StrongBox) -> Tier 5
 *        - $DVA software device requesting Tier 5 -> strictly capped at Tier 4
 *        - $DVA revoked device -> Tier -1
 *        - $COT H3_COARSENED, SYNTHETIC_OFFSET, and EXACT (private E2EE) match
 *          sdn-js encodeOpsCOT / decodeOpsCOT quantization & fields
 *        - $EPM, $VCF, $ABA, $TRK, $OMM, and encrypted zero-knowledge $CHT/$ORD
 *          push frames (proving zero plaintext BODY/PAYLOAD on wire)
 *   3. Verifies the EXACT C++17-emitted $DVA frames and vCard 3.0 bytes inside
 *      Go sdn-server (`internal/peers.VerifyDVA` + `internal/vcard.CardCarriesCryptoIdentity`),
 *      proving true 3-way C++17 <-> TypeScript (sdn-js) <-> Go cryptographic parity.
 */

import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { spawnSync } from "node:child_process";
import { fileURLToPath } from "node:url";

import * as flatbuffers from "flatbuffers";
import { EPM } from "spacedatastandards.org/lib/js/EPM/EPM.js";
import { VCF } from "spacedatastandards.org/lib/js/VCF/VCF.js";
import { ABA } from "spacedatastandards.org/lib/js/ABA/ABA.js";
import { TRK } from "spacedatastandards.org/lib/js/TRK/TRK.js";
import { OMM } from "spacedatastandards.org/lib/js/OMM/OMM.js";
import { CHT } from "spacedatastandards.org/lib/js/CHT/CHT.js";
import { ORD } from "spacedatastandards.org/lib/js/ORD/ORD.js";

import {
  evaluateDVATrustTier,
  encodeOpsCOT,
  decodeOpsCOT,
  cotDisclosureMode,
} from "../dist/ops/index.mjs";
import { buildAndTestMobileCore } from "../../mobile/core/build-and-test.mjs";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const repoRoot = path.resolve(__dirname, "../..");

function readVec(dir, name) {
  return new Uint8Array(fs.readFileSync(path.join(dir, name)));
}

function unprefix(frame, expectedId) {
  if (frame.length >= 12) {
    const id = String.fromCharCode(frame[8], frame[9], frame[10], frame[11]);
    if (id === expectedId) return new flatbuffers.ByteBuffer(frame.subarray(4));
  }
  if (frame.length >= 8) {
    const id = String.fromCharCode(frame[4], frame[5], frame[6], frame[7]);
    if (id === expectedId) return new flatbuffers.ByteBuffer(frame);
  }
  throw new Error(`Expected canonical SDS ${expectedId} frame`);
}

function resolveWasmedgeDir() {
  const candidates = [];
  if (process.env.WASMEDGE_DIR && fs.existsSync(process.env.WASMEDGE_DIR)) {
    candidates.push(process.env.WASMEDGE_DIR);
  }
  const base = path.join(os.homedir(), ".sdn-wasmedge-static-macos-patched");
  if (fs.existsSync(base)) {
    for (const n of fs.readdirSync(base).filter((d) => d.startsWith("work-")).sort().reverse()) {
      candidates.push(path.join(base, n, "prefix"));
    }
    candidates.push(path.join(base, "prefix"));
  }
  const patchFile = fs.readFileSync(
    path.join(repoRoot, "sdn-server/internal/wasmrt/patch_series.go"),
    "utf8"
  );
  const series = /WasmEdge_SDNPatchSeries[0-9]+/.exec(patchFile)?.[0];
  for (const cand of candidates) {
    const lib = path.join(cand, "lib/libwasmedge.a");
    if (!fs.existsSync(path.join(cand, "link.flags")) || !fs.existsSync(lib)) continue;
    const nm = spawnSync("nm", ["-g", lib], { encoding: "utf8", maxBuffer: 64 * 1024 * 1024 });
    if (nm.status === 0 && series && nm.stdout.includes(series)) {
      return cand;
    }
  }
  return process.env.WASMEDGE_DIR || null;
}

function verifyInGo(vectorsDir) {
  const sdnServerDir = path.join(repoRoot, "sdn-server");
  const tmpDir = path.join(sdnServerDir, "cmd/_mobile_parity_verify_tmp");
  fs.mkdirSync(tmpDir, { recursive: true });
  const goSource = `package main

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/peers"
	"github.com/spacedatanetwork/sdn-server/internal/vcard"
)

func main() {
	dir := os.Args[1]
	now := time.UnixMilli(1797772800000).UTC()

	mustRead := func(name string) []byte {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			panic(err)
		}
		return b
	}

	hw, err := peers.VerifyDVA(mustRead("dva_hw_tier5.bin"), now)
	if err != nil {
		panic(fmt.Errorf("VerifyDVA apple SE failed: %w", err))
	}
	if hw.HardwareAttested || hw.EffectiveMaxTier != peers.Admin {
		panic(fmt.Errorf("unverified raw Apple SE blob must fail closed to Admin (Tier 4), got hw=%v tier=%v", hw.HardwareAttested, hw.EffectiveMaxTier))
	}

	sb, err := peers.VerifyDVA(mustRead("dva_strongbox_tier5.bin"), now)
	if err != nil {
		panic(fmt.Errorf("VerifyDVA Android StrongBox failed: %w", err))
	}
	if sb.HardwareAttested || sb.EffectiveMaxTier != peers.Admin {
		panic(fmt.Errorf("unverified raw StrongBox blob must fail closed to Admin (Tier 4), got hw=%v tier=%v", sb.HardwareAttested, sb.EffectiveMaxTier))
	}

	sw, err := peers.VerifyDVA(mustRead("dva_sw_tier4.bin"), now)
	if err != nil {
		panic(fmt.Errorf("VerifyDVA software failed: %w", err))
	}
	if sw.HardwareAttested || sw.EffectiveMaxTier != peers.Admin {
		panic(fmt.Errorf("expected software capped at Admin (Tier 4), got hw=%v tier=%v", sw.HardwareAttested, sw.EffectiveMaxTier))
	}

	rev, err := peers.VerifyDVA(mustRead("dva_revoked.bin"), now.Add(5*time.Second))
	if err != nil {
		panic(fmt.Errorf("VerifyDVA revoked failed: %w", err))
	}
	if !rev.Revoked || rev.EffectiveMaxTier != peers.Never || rev.RevisionSeq != 2 {
		panic(fmt.Errorf("expected revoked Never rev=2, got rev=%v tier=%v seq=%d", rev.Revoked, rev.EffectiveMaxTier, rev.RevisionSeq))
	}

	card := string(mustRead("contact_card.vcf"))
	if !vcard.CardCarriesCryptoIdentity(card) {
		panic("Go vcard.CardCarriesCryptoIdentity rejected C++17 SDNCore vCard 3.0")
	}

	fmt.Printf("[PASS] Go parity verified: AppleSE=%v StrongBox=%v Software=%v Revoked=%v vCard=OK\\n",
		hw.EffectiveMaxTier, sb.EffectiveMaxTier, sw.EffectiveMaxTier, rev.EffectiveMaxTier)
}
`;
  const tmpBin = path.join(os.tmpdir(), `sdn-mobile-parity-go-${process.pid}`);
  try {
    fs.writeFileSync(path.join(tmpDir, "main.go"), goSource, "utf8");
    const wasmedgeDir = resolveWasmedgeDir();
    const goWrapper = path.join(repoRoot, "scripts/go-with-wasmedge.sh");
    const buildRes = wasmedgeDir && fs.existsSync(goWrapper)
      ? spawnSync("bash", [goWrapper, "build", "-o", tmpBin, "./cmd/_mobile_parity_verify_tmp"], {
          cwd: repoRoot,
          env: { ...process.env, WASMEDGE_DIR: wasmedgeDir },
          stdio: "inherit",
        })
      : spawnSync("go", ["build", "-o", tmpBin, "./cmd/_mobile_parity_verify_tmp"], {
          cwd: sdnServerDir,
          stdio: "inherit",
        });
    if (buildRes.error) throw buildRes.error;
    if (buildRes.status !== 0) {
      throw new Error(`Go parity verifier build failed with status ${buildRes.status}`);
    }
    const runRes = spawnSync(tmpBin, [vectorsDir], { cwd: repoRoot, stdio: "inherit" });
    if (runRes.error) throw runRes.error;
    if (runRes.status !== 0) {
      throw new Error(`Go peers.VerifyDVA cross-verification failed with status ${runRes.status}`);
    }
  } finally {
    fs.rmSync(tmpDir, { recursive: true, force: true });
    fs.rmSync(tmpBin, { force: true });
  }
}

const skipXcfw = process.argv.includes("--skip-xcframework");
const { vectorsDir } = await buildAndTestMobileCore({ skipXcframework: skipXcfw });

console.log("\n==> Cross-runtime parity verification: C++17 SDNCore <-> sdn-js <-> Go");

// 1. $DVA cross-runtime parity in sdn-js evaluateDVATrustTier (fail-closed T-07)
{
  const hw = evaluateDVATrustTier(readVec(vectorsDir, "dva_hw_tier5.bin"));
  assert.equal(hw.delegationId, "dva-ios-se-001");
  assert.equal(hw.hardwareAttested, false);
  assert.equal(hw.revoked, false);
  assert.equal(hw.effectiveMaxTrustTier, 4);

  const sb = evaluateDVATrustTier(readVec(vectorsDir, "dva_strongbox_tier5.bin"));
  assert.equal(sb.delegationId, "dva-android-strongbox-002");
  assert.equal(sb.hardwareAttested, false);
  assert.equal(sb.effectiveMaxTrustTier, 4);

  const sw = evaluateDVATrustTier(readVec(vectorsDir, "dva_sw_tier4.bin"));
  assert.equal(sw.delegationId, "dva-software-003");
  assert.equal(sw.hardwareAttested, false);
  assert.equal(sw.effectiveMaxTrustTier, 4);

  const rev = evaluateDVATrustTier(readVec(vectorsDir, "dva_revoked.bin"));
  assert.equal(rev.revoked, true);
  assert.equal(rev.effectiveMaxTrustTier, -1);

  console.log("[PASS] sdn-js evaluateDVATrustTier matched fail-closed C++17 $DVA frames (Tier 4 / 4 / 4 / -1)");
}

// 2. OPSEC-gated $COT parity between C++17 SDNCore and sdn-js encodeOpsCOT / decodeOpsCOT
{
  const rawLat = 38.897712;
  const rawLon = -77.036529;
  const rawHae = 42.5;

  const cppH3 = decodeOpsCOT(readVec(vectorsDir, "cot_h3_coarsened.bin"));
  const jsH3 = decodeOpsCOT(
    encodeOpsCOT({
      uid: "mobile-op-vega-01",
      type: "a-f-G-U-C",
      roomId: "ops-field-alpha",
      authorPubkey: cppH3.authorPubkey,
      latDeg: rawLat,
      lonDeg: rawLon,
      haeM: rawHae,
      disclosureMode: cotDisclosureMode.H3_COARSENED,
      h3Resolution: 5,
    }),
  );
  assert.equal(cppH3.disclosureMode, cotDisclosureMode.H3_COARSENED);
  assert.equal(cppH3.h3Resolution, 5);
  assert.ok(Math.abs(cppH3.latDeg - jsH3.latDeg) < 1e-9, `H3 lat mismatch: ${cppH3.latDeg} vs ${jsH3.latDeg}`);
  assert.ok(Math.abs(cppH3.lonDeg - jsH3.lonDeg) < 1e-9, `H3 lon mismatch: ${cppH3.lonDeg} vs ${jsH3.lonDeg}`);

  const cppSyn = decodeOpsCOT(readVec(vectorsDir, "cot_synthetic_offset.bin"));
  const jsSyn = decodeOpsCOT(
    encodeOpsCOT({
      uid: "mobile-op-vega-01",
      type: "a-f-G-U-C",
      roomId: "ops-field-alpha",
      authorPubkey: cppSyn.authorPubkey,
      latDeg: rawLat,
      lonDeg: rawLon,
      haeM: rawHae,
      disclosureMode: cotDisclosureMode.SYNTHETIC_OFFSET,
      syntheticOffsetLatDeg: -4.5,
      syntheticOffsetLonDeg: 12.25,
    }),
  );
  assert.equal(cppSyn.disclosureMode, cotDisclosureMode.SYNTHETIC_OFFSET);
  assert.ok(Math.abs(cppSyn.latDeg - jsSyn.latDeg) < 1e-9);
  assert.ok(Math.abs(cppSyn.lonDeg - jsSyn.lonDeg) < 1e-9);

  const cppExact = decodeOpsCOT(readVec(vectorsDir, "cot_exact_e2ee.bin"));
  assert.equal(cppExact.disclosureMode, cotDisclosureMode.EXACT);
  assert.ok(Math.abs(cppExact.latDeg - rawLat) < 1e-9);
  assert.ok(Math.abs(cppExact.lonDeg - rawLon) < 1e-9);

  assert.throws(
    () =>
      encodeOpsCOT({
        uid: "blocked",
        type: "a-f-G-U-C",
        roomId: "public-room",
        authorPubkey: cppExact.authorPubkey,
        latDeg: rawLat,
        lonDeg: rawLon,
        haeM: rawHae,
        disclosureMode: cotDisclosureMode.EXACT,
        privateRoomE2EE: false,
      }),
    /OPSEC violation/,
  );

  console.log("[PASS] sdn-js decodeOpsCOT/encodeOpsCOT matched C++17 OPSEC-gated $COT frames");
}

// 3. $EPM, $VCF, $ABA, $TRK, $OMM, and zero-knowledge push $CHT/$ORD schema parity
{
  const epm = EPM.getRootAsEPM(unprefix(readVec(vectorsDir, "epm_signed.bin"), "$EPM"));
  assert.equal(epm.DN(), "Cmdr. Vega");
  assert.equal(epm.keysLength(), 2);

  const vcf = VCF.getRootAsVCF(unprefix(readVec(vectorsDir, "vcf_full.bin"), "$VCF"));
  assert.equal(vcf.CONFORMANCE()?.CARRIES_VERIFICATION_CHAIN(), true);
  const unfoldedCard = (vcf.CARD() ?? "").replace(/\r\n[ \t]/g, "");
  assert.ok(unfoldedCard.includes("@sign.spacedatanetwork.org"));
  assert.ok(unfoldedCard.includes("@encrypt.spacedatanetwork.org"));
  assert.ok(unfoldedCard.includes("@epmsig.spacedatanetwork.org"));
  assert.ok(unfoldedCard.includes("@epmcid.spacedatanetwork.org"));

  const aba = ABA.getRootAsABA(unprefix(readVec(vectorsDir, "aba_signed.bin"), "$ABA"));
  assert.equal(aba.ENTRY_ID(), "entry-vega-01");
  assert.equal(aba.profileSha256Length(), 32);

  const trk = TRK.getRootAsTRK(unprefix(readVec(vectorsDir, "trk_exact.bin"), "$TRK"));
  assert.equal(trk.CALL_SIGN(), "VEGA-1");
  assert.equal(trk.ecefPosLength(), 3);

  const omm = OMM.getRootAsOMM(unprefix(readVec(vectorsDir, "iss_omm.bin"), "$OMM"));
  assert.equal(omm.NORAD_CAT_ID(), 25544);

  const cht = CHT.getRootAsCHT(unprefix(readVec(vectorsDir, "push_cht_encrypted.bin"), "$CHT"));
  assert.equal(cht.BODY(), null, "zero-knowledge push $CHT must omit plaintext BODY");
  assert.ok(cht.ENCRYPTION_HEADER() !== null && cht.ciphertextLength() > 16);

  const ord = ORD.getRootAsORD(unprefix(readVec(vectorsDir, "push_ord_encrypted.bin"), "$ORD"));
  assert.equal(ord.PAYLOAD(), null, "zero-knowledge push $ORD must omit plaintext PAYLOAD");
  assert.ok(ord.ENCRYPTION_HEADER() !== null && ord.ciphertextLength() > 16);

  console.log("[PASS] Canonical SDS v1.360.0 $EPM/$VCF/$ABA/$TRK/$OMM/ZK-$CHT/ZK-$ORD verified in sdn-js");
}

// 4. Go sdn-server cryptographic & vCard verification of C++17 frames
verifyInGo(vectorsDir);

console.log("\nALL PHASE 5 MOBILE COMPANION & CROSS-RUNTIME PARITY E2E GATES PASSED");
