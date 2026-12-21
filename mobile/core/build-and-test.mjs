#!/usr/bin/env node
/**
 * Reproducible build and cross-runtime E2E verification harness for mobile/core
 * (C++17 SDNCore), mobile/ios (SDNCore.xcframework + Swift 6 SDNCompanionKit),
 * and mobile/android (JNI C++ bridge).
 *
 * Flags:
 *   --skip-xcframework  Skip rebuilding Apple SDNCore.xcframework if already present
 *   --skip-swift        Skip SwiftPM build/run
 *   --skip-jni          Skip host JDK JNI compile+link verification
 */

import fs from "node:fs";
import path from "node:path";
import { spawnSync } from "node:child_process";
import { fileURLToPath } from "node:url";

import { generateMobileSdsHeaders } from "./generate-sds-headers.mjs";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const repoRoot = path.resolve(__dirname, "../..");
const mobileRoot = path.resolve(__dirname, "..");
const coreDir = __dirname;
const iosDir = path.join(mobileRoot, "ios");
const androidJniCpp = path.join(mobileRoot, "android/app/src/main/cpp/sdn_core_jni.cpp");
const hostBuildDir = path.join(coreDir, "build/host");
const vectorsDir = path.join(coreDir, "build/vectors");

const flags = new Set(process.argv.slice(2));

function execStep(label, cmd, args, cwd = repoRoot) {
  console.log(`\n==> ${label}`);
  const r = spawnSync(cmd, args, { cwd, stdio: "inherit" });
  if (r.error) throw r.error;
  if (r.status !== 0) {
    throw new Error(`${label} failed with exit code ${r.status}`);
  }
}

function findJdkIncludeDir() {
  const candidates = [
    process.env.JAVA_HOME ? path.join(process.env.JAVA_HOME, "include") : null,
    "/opt/homebrew/opt/openjdk/include",
    "/usr/local/opt/openjdk/include",
  ].filter(Boolean);
  for (const dir of candidates) {
    if (fs.existsSync(path.join(dir, "jni.h"))) return dir;
  }
  return null;
}

function newestMtimeMs(paths) {
  let newest = 0;
  for (const p of paths) {
    if (!fs.existsSync(p)) continue;
    const st = fs.statSync(p);
    if (st.isDirectory()) {
      for (const entry of fs.readdirSync(p)) {
        newest = Math.max(newest, newestMtimeMs([path.join(p, entry)]));
      }
    } else {
      newest = Math.max(newest, st.mtimeMs);
    }
  }
  return newest;
}

function walkSourceFiles(dir, out = []) {
  if (!fs.existsSync(dir)) return out;
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    if (entry.name === "build" || entry.name === ".build" || entry.name === ".gradle") continue;
    const full = path.join(dir, entry.name);
    if (entry.isDirectory()) {
      walkSourceFiles(full, out);
    } else if (/\.(swift|kt|java|gradle|kts|xml|plist|cmake|txt|h|hpp|c|cpp|sh)$/i.test(entry.name)) {
      out.push(full);
    }
  }
  return out;
}

/**
 * Phase E (#3361 / T-06): Automated store-binary compliance & native hardening audit.
 *   1. ZERO gomobile artifacts or imports anywhere under mobile/
 *   2. ZERO payment / external digital-goods checkout SDKs in iOS/Android store sources (web-only ruling)
 *   3. Hidden C++ symbol visibility (-fvisibility=hidden) + 16 KB ELF page alignment on Android
 *   4. iOS NSE strictly App Group Keychain with zero SQLite / FlatSQL imports (< 16 MiB RSS, zero 0xdead10cc)
 *   5. Android HCE implements ISO 7816-4 NFC Forum Type 4 Tag (D2760000850101, E103 CC, E104 NDEF)
 */
function auditMobileStoreAndBuildHygiene() {
  console.log("\n==> Phase E (T-06) store-binary & native build hygiene audit");

  const mobileFiles = walkSourceFiles(mobileRoot);
  const bannedMobilePatterns = [
    { re: /\bgomobile\b/i, reason: "gomobile is forbidden (pure native C++17 SDNCore only)" },
  ];
  const bannedStorePaymentPatterns = [
    { re: /\b(com\.stripe|stripe-ios|STPPayment|checkout\.stripe\.com)\b/i, reason: "Stripe SDK forbidden in mobile store binaries (web-only checkout)" },
    { re: /\b(com\.paypal|BraintreeCore|BraintreePayment|PayPalCheckout)\b/i, reason: "PayPal/Braintree SDK forbidden in mobile store binaries (web-only checkout)" },
    { re: /\b(com\.adyen|AdyenDropIn|SquareInAppPayments|AuthorizeNet)\b/i, reason: "External PSP SDK forbidden in mobile store binaries (web-only checkout)" },
    { re: /\b(PKPaymentAuthorization|PKPaymentRequest|PaymentDataRequest|PaymentsClient|play-services-wallet|samsungpay)\b/i, reason: "In-app payment sheet SDK forbidden in mobile store binaries (web-only checkout)" },
  ];

  for (const file of mobileFiles) {
    const rel = path.relative(repoRoot, file);
    const content = fs.readFileSync(file, "utf8");
    for (const rule of bannedMobilePatterns) {
      if (rule.re.test(content)) {
        throw new Error(`T-06 hygiene violation in ${rel}: ${rule.reason}`);
      }
    }
    if (rel.startsWith("mobile/ios/") || rel.startsWith("mobile/android/")) {
      for (const rule of bannedStorePaymentPatterns) {
        if (rule.re.test(content)) {
          throw new Error(`T-06 web-only checkout violation in ${rel}: ${rule.reason}`);
        }
      }
    }
  }

  const coreCmake = fs.readFileSync(path.join(coreDir, "CMakeLists.txt"), "utf8");
  const androidCmake = fs.readFileSync(path.join(mobileRoot, "android/app/src/main/cpp/CMakeLists.txt"), "utf8");
  const androidGradle = fs.readFileSync(path.join(mobileRoot, "android/app/build.gradle.kts"), "utf8");
  const xcfwScript = fs.readFileSync(path.join(iosDir, "build-xcframework.sh"), "utf8");
  const iosNse = fs.readFileSync(
    path.join(iosDir, "Sources/SDNCompanionKit/NotificationServiceExtension/SDNNotificationService.swift"),
    "utf8",
  );
  const androidHce = fs.readFileSync(
    path.join(mobileRoot, "android/app/src/main/java/org/spacedatanetwork/companion/identity/IdentityShareManager.kt"),
    "utf8",
  );

  if (!coreCmake.includes("-fvisibility=hidden") || !xcfwScript.includes("-fvisibility=hidden") || !androidCmake.includes("-fvisibility=hidden")) {
    throw new Error("T-06 violation: -fvisibility=hidden must be set across CMake and xcframework builds");
  }
  if (!androidCmake.includes("max-page-size=16384") || !coreCmake.includes("max-page-size=16384")) {
    throw new Error("T-06 violation: -Wl,-z,max-page-size=16384 (16 KB ELF page alignment) missing in CMakeLists.txt");
  }
  if (!androidGradle.includes("useLegacyPackaging = false")) {
    throw new Error("T-06 violation: packaging.jniLibs.useLegacyPackaging = false missing in mobile/android/app/build.gradle.kts");
  }
  const iosNseCode = iosNse
    .replace(/\/\*[\s\S]*?\*\//g, "")
    .replace(/\/\/[^\n]*/g, "");
  if (!iosNseCode.includes("kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly") || /\b(SQLite3|sqlite3_|FlatSQL|GRDB|CoreData)\b/.test(iosNseCode)) {
    throw new Error("T-06 violation: iOS NSE must use App Group Keychain with zero SQLite/FlatSQL/CoreData dependencies");
  }
  if (
    !androidHce.includes("0xD2.toByte(), 0x76, 0x00, 0x00, 0x85.toByte(), 0x01, 0x01") ||
    !androidHce.includes("0xE1.toByte(), 0x03") ||
    !androidHce.includes("0xE1.toByte(), 0x04")
  ) {
    throw new Error("T-06 violation: Android SDNHceApduService must implement ISO 7816-4 Type 4 Tag AID/CC(E103)/NDEF(E104)");
  }

  console.log(
    `[PASS] T-06 hygiene verified across ${mobileFiles.length} mobile files (0 gomobile, 0 in-app checkout SDKs, -fvisibility=hidden, 16KB ELF alignment, NSE Keychain-only, ISO 7816-4 T4T HCE)`,
  );
}

export async function buildAndTestMobileCore({
  skipXcframework = false,
  forceXcframework = false,
  skipSwift = false,
  skipJni = false,
} = {}) {
  const t0 = Date.now();

  // 0. T-06 store-binary & native build hygiene audit
  auditMobileStoreAndBuildHygiene();

  // 1. Generate canonical SDS v1.363.0 C++17 headers via flatc-wasm
  const gen = await generateMobileSdsHeaders();
  console.log(
    `[sdn-core] SDS v${gen.sdsVersion} C++17 headers ready (${gen.families.length} schemas)`,
  );

  // 2. Configure & build native host libsdncore.a + sdn_core_e2e
  if (!fs.existsSync(path.join(hostBuildDir, "CMakeCache.txt"))) {
    execStep("CMake configure native host SDNCore", "cmake", [
      "-S",
      coreDir,
      "-B",
      hostBuildDir,
      "-DCMAKE_BUILD_TYPE=Release",
    ]);
  }
  execStep("CMake build native host SDNCore + E2E", "cmake", [
    "--build",
    hostBuildDir,
    "--parallel",
  ]);

  // 3. Execute compiled C++17 E2E suite and export binary SDS vectors
  fs.mkdirSync(vectorsDir, { recursive: true });
  execStep("Run native C++17 SDNCore E2E + export binary vectors", path.join(hostBuildDir, "sdn_core_e2e"), [
    "--export-dir",
    vectorsDir,
  ]);

  // 4. Verify Android JNI C++ bridge compiles & links cleanly against real JDK JNI headers
  if (!skipJni) {
    const jdkInc = findJdkIncludeDir();
    if (!jdkInc) {
      throw new Error("JNI verification requires jni.h (install OpenJDK or set JAVA_HOME)");
    }
    const platformInc = fs.existsSync(path.join(jdkInc, "darwin"))
      ? path.join(jdkInc, "darwin")
      : path.join(jdkInc, "linux");
    const jniOut = path.join(hostBuildDir, "libsdncore_jni_verify.dylib");
    execStep("Compile & link Android JNI C++ bridge (-Wall -Wextra -Werror)", "clang++", [
      "-std=c++17",
      "-O2",
      "-Wall",
      "-Wextra",
      "-Werror",
      "-shared",
      "-fPIC",
      `-I${jdkInc}`,
      `-I${platformInc}`,
      `-I${path.join(coreDir, "include")}`,
      androidJniCpp,
      path.join(hostBuildDir, "libsdncore.a"),
      "-o",
      jniOut,
    ]);
    console.log(`[PASS] Android JNI bridge verified -> ${path.relative(repoRoot, jniOut)}`);
  }

  // 5. Build Apple SDNCore.xcframework across real Xcode iOS / Simulator / macOS SDKs
  const xcfwPath = path.join(iosDir, "build/SDNCore.xcframework");
  const xcfwPlist = path.join(xcfwPath, "Info.plist");
  const coreInputMtime = newestMtimeMs([
    path.join(coreDir, "src"),
    path.join(coreDir, "include"),
    path.join(coreDir, "build/generated"),
    path.join(iosDir, "build-xcframework.sh"),
  ]);
  const xcfwUpToDate =
    !forceXcframework && fs.existsSync(xcfwPlist) && fs.statSync(xcfwPlist).mtimeMs >= coreInputMtime;

  if (process.platform === "darwin" && !skipXcframework) {
    if (xcfwUpToDate) {
      console.log(`\n==> Apple SDNCore.xcframework up to date (${path.relative(repoRoot, xcfwPath)})`);
    } else {
      execStep("Build Apple SDNCore.xcframework (iphoneos + iphonesimulator + macosx)", "bash", [
        path.join(iosDir, "build-xcframework.sh"),
      ]);
    }
  }

  // 6. Build Swift 6 SDNCompanionKit package & run native Swift 6 E2E
  if (process.platform === "darwin" && !skipSwift) {
    execStep("Swift 6 build SDNCompanionKit", "swift", ["build"], iosDir);
    execStep("Run Swift 6 SDNCompanionE2E", "swift", ["run", "SDNCompanionE2E"], iosDir);
  }

  const elapsedSec = ((Date.now() - t0) / 1000).toFixed(1);
  console.log(`\n[sdn-core] Native build + Apple/Swift/JNI verification completed in ${elapsedSec}s`);
  return { vectorsDir, xcfwPath, hostBuildDir };
}

if (import.meta.url === `file://${process.argv[1]}`) {
  await buildAndTestMobileCore({
    skipXcframework: flags.has("--skip-xcframework"),
    forceXcframework: flags.has("--force-xcframework"),
    skipSwift: flags.has("--skip-swift"),
    skipJni: flags.has("--skip-jni"),
  });
}
