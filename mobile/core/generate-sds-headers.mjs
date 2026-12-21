#!/usr/bin/env node
/**
 * Generates canonical C++17 FlatBuffers headers for SDNCore directly from the
 * installed `spacedatastandards.org` v1.363.0 schemas via `flatc-wasm`.
 *
 * ZERO custom .fbs files. Every record schema ($DVA, $EPM, $VCF, $ABA, $COT,
 * $TRK, $OMM, $SNR, $CHT, $ORD, $ENC, $KMF) is compiled verbatim from upstream
 * spacedatastandards.org.
 */

import fs from "node:fs/promises";
import fsSync from "node:fs";
import os from "node:os";
import path from "node:path";
import { createRequire } from "node:module";
import { fileURLToPath } from "node:url";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const repoRoot = path.resolve(__dirname, "../..");
const sdnJsDir = path.join(repoRoot, "sdn-js");
const sdnJsNodeModules = path.join(sdnJsDir, "node_modules");
const require = createRequire(path.join(sdnJsDir, "package.json"));

const createFlatc = require("flatc-wasm/module");

const SDS_FAMILIES = [
  "ENC",
  "KMF",
  "DVA",
  "EPM",
  "VCF",
  "ABA",
  "COT",
  "TRK",
  "OMM",
  "SNR",
  "CHT",
  "ORD",
];

function resolveSdsRoot() {
  const candidates = [
    process.env.SPACE_DATA_STANDARDS_ROOT,
    path.join(sdnJsNodeModules, "spacedatastandards.org"),
  ].filter(Boolean);
  for (const cand of candidates) {
    if (fsSync.existsSync(path.join(cand, "schema/DVA/main.fbs"))) {
      return cand;
    }
  }
  throw new Error("Could not locate spacedatastandards.org v1.363.0 with schema/DVA/main.fbs");
}

function resolveFlatbuffersInclude() {
  const toolCache = path.resolve(
    process.env.SDN_TOOL_CACHE || path.join(os.homedir(), ".cache", "sdn-tools"),
  );
  const candidates = [
    process.env.FLATBUFFERS_INCLUDE_DIR,
    path.join(toolCache, "flatbuffers-include-0bb27c3d66f4"),
    "/opt/homebrew/include",
    "/usr/local/include",
  ].filter(Boolean);
  for (const cand of candidates) {
    if (fsSync.existsSync(path.join(cand, "flatbuffers/flatbuffers.h"))) {
      return cand;
    }
  }
  throw new Error(
    "Could not locate flatbuffers/flatbuffers.h (checked FLATBUFFERS_INCLUDE_DIR and ~/.cache/sdn-tools/flatbuffers-include-0bb27c3d66f4)",
  );
}

const includesOf = (text) =>
  [...text.matchAll(/^\s*include\s+"\.\.\/([A-Z0-9_]+)\/main\.fbs";/gm)].map((m) => m[1]);

export async function generateMobileSdsHeaders() {
  const sdsRoot = resolveSdsRoot();
  const sdsPkg = JSON.parse(await fs.readFile(path.join(sdsRoot, "package.json"), "utf8"));
  const flatbuffersInclude = resolveFlatbuffersInclude();

  const buildDir = path.join(__dirname, "build");
  const genDir = path.join(buildDir, "generated");
  const incDir = path.join(buildDir, "include");
  await fs.mkdir(genDir, { recursive: true });
  await fs.mkdir(incDir, { recursive: true });

  // Mirror flatbuffers/ runtime headers into mobile/core/build/include/flatbuffers
  // so CMake and SwiftPM use strictly repo-relative header search paths.
  const dstFb = path.join(incDir, "flatbuffers");
  if (!fsSync.existsSync(path.join(dstFb, "flatbuffers.h"))) {
    await fs.cp(path.join(flatbuffersInclude, "flatbuffers"), dstFb, { recursive: true });
  }

  const order = [];
  const visiting = new Set();
  const texts = new Map();

  const visit = async (family) => {
    if (order.includes(family)) return;
    if (visiting.has(family)) throw new Error(`Schema include cycle through ${family}`);
    visiting.add(family);
    const schemaPath = path.join(sdsRoot, "schema", family, "main.fbs");
    const text = await fs.readFile(schemaPath, "utf8");
    texts.set(family, text);
    for (const dep of includesOf(text)) {
      await visit(dep);
    }
    visiting.delete(family);
    order.push(family);
  };

  for (const family of SDS_FAMILIES) {
    await visit(family);
  }

  const flatc = await createFlatc();
  const mkdir = (d) => {
    try {
      flatc.FS.mkdir(d);
    } catch {
      /* already exists */
    }
  };
  mkdir("/schemas");
  mkdir("/out");

  for (const family of order) {
    mkdir(`/schemas/${family}`);
    flatc.FS.writeFile(`/schemas/${family}/main.fbs`, texts.get(family));
  }

  const chunks = [];
  for (const family of order) {
    const rc = flatc.callMain([
      "--cpp",
      "--cpp-std",
      "c++17",
      "--preserve-case",
      "--no-warnings",
      "-I",
      "/schemas",
      "-o",
      "/out",
      `/schemas/${family}/main.fbs`,
    ]);
    if (rc !== 0) {
      throw new Error(`flatc-wasm failed for canonical SDS schema ${family} (rc=${rc})`);
    }
    const hdr = flatc.FS.readFile("/out/main_generated.h", { encoding: "utf8" })
      .replaceAll("FLATBUFFERS_GENERATED_MAIN_H_", `FLATBUFFERS_GENERATED_SDN_${family}_MAIN_H_`)
      .replace(/^#include "main_generated\.h"\n/gm, "")
      .replace(/^#include "flatbuffers\/flatbuffers\.h"\n/gm, "")
      .replace(
        /static_assert\(FLATBUFFERS_VERSION_MAJOR[\s\S]*?"Non-compatible flatbuffers version included"\);\n/g,
        "",
      );
    chunks.push(`// === Canonical SDS ${family} (spacedatastandards.org v${sdsPkg.version}) ===\n${hdr}`);
  }

  const guardedMacros = ["SIGINT", "DOMAIN", "SING", "OVERFLOW", "UNDERFLOW", "TLOSS", "PLOSS"];
  const pushGuards = guardedMacros.flatMap((m) => [
    `#ifdef ${m}`,
    `#pragma push_macro("${m}")`,
    `#undef ${m}`,
    `#define SDN_RESTORE_${m}_MACRO 1`,
    `#endif`,
  ]);
  const popGuards = guardedMacros.flatMap((m) => [
    `#ifdef SDN_RESTORE_${m}_MACRO`,
    `#pragma pop_macro("${m}")`,
    `#undef SDN_RESTORE_${m}_MACRO`,
    `#endif`,
  ]);

  const combined = [
    "#ifndef SDN_MOBILE_SDS_GENERATED_H",
    "#define SDN_MOBILE_SDS_GENERATED_H",
    `// Auto-generated via flatc-wasm from spacedatastandards.org v${sdsPkg.version}`,
    `// Families (topologically ordered): ${order.join(", ")}`,
    '#include "flatbuffers/flatbuffers.h"',
    ...pushGuards,
    "namespace sdn::sds {",
    chunks.join("\n"),
    "}  // namespace sdn::sds",
    ...popGuards,
    "#endif  // SDN_MOBILE_SDS_GENERATED_H",
    "",
  ].join("\n");

  const outHeader = path.join(genDir, "sds_mobile_generated.h");
  const existing = fsSync.existsSync(outHeader) ? await fs.readFile(outHeader, "utf8") : null;
  if (existing !== combined) {
    await fs.writeFile(outHeader, combined, "utf8");
  }

  return {
    sdsVersion: sdsPkg.version,
    families: order,
    outHeader,
    includeDir: incDir,
    generatedDir: genDir,
  };
}

if (import.meta.url === `file://${process.argv[1]}`) {
  const info = await generateMobileSdsHeaders();
  console.log(
    `[sdn-core] generated canonical SDS v${info.sdsVersion} C++17 header (${info.families.length} schemas: ${info.families.join(",")}) -> ${path.relative(repoRoot, info.outHeader)}`,
  );
}
