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

export async function buildAndTestMobileCore({
  skipXcframework = false,
  forceXcframework = false,
  skipSwift = false,
  skipJni = false,
} = {}) {
  const t0 = Date.now();

  // 1. Generate canonical SDS v1.360.0 C++17 headers via flatc-wasm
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
