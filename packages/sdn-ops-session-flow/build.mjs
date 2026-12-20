import fs from "node:fs/promises";
import fsSync from "node:fs";
import os from "node:os";
import path from "node:path";
import { createRequire } from "node:module";
import { fileURLToPath } from "node:url";

const packageRoot = path.dirname(fileURLToPath(import.meta.url));
const repoRoot = path.resolve(packageRoot, "../..");
const sdnJsNodeModules = path.join(repoRoot, "sdn-js/node_modules");
const require = createRequire(path.join(repoRoot, "sdn-js/package.json"));

const { compileModuleFromSource } = await import(
  path.join(sdnJsNodeModules, "space-data-module-sdk/src/compiler/index.js")
);
const { validatePluginArtifact, validateManifestWithStandards } = await import(
  path.join(sdnJsNodeModules, "space-data-module-sdk/src/compliance/index.js")
);
const createFlatc = require("flatc-wasm/module");

const sdsRoot = path.join(sdnJsNodeModules, "spacedatastandards.org");
const toolCache = path.resolve(process.env.SDN_TOOL_CACHE || path.join(os.homedir(), ".cache", "sdn-tools"));
const emsdkRoot = process.env.SDN_LOCAL_EMSDK_DIR || path.join(toolCache, "emsdk-6.0.1");
const flatbuffersInclude = path.join(toolCache, "flatbuffers-include-0bb27c3d66f4");

if (fsSync.existsSync(path.join(emsdkRoot, "upstream/bin/clang++"))) {
  process.env.SDN_WASI_CLANG = path.join(emsdkRoot, "upstream/bin/clang");
  process.env.SDN_WASI_CLANGXX = path.join(emsdkRoot, "upstream/bin/clang++");
}
process.env.SPACE_DATA_STANDARDS_ROOT = sdsRoot;

const includesOf = (text) =>
  [...text.matchAll(/^\s*include\s+"\.\.\/([A-Z0-9_]+)\/main\.fbs";/gm)].map((m) => m[1]);

async function generateSdsCppHeader(families) {
  const order = [];
  const visiting = new Set();
  const texts = new Map();
  const visit = async (family) => {
    if (order.includes(family)) return;
    if (visiting.has(family)) throw new Error(`include cycle through ${family}`);
    visiting.add(family);
    const text = await fs.readFile(path.join(sdsRoot, "schema", family, "main.fbs"), "utf8");
    texts.set(family, text);
    for (const dep of includesOf(text)) await visit(dep);
    visiting.delete(family);
    order.push(family);
  };
  for (const f of families) await visit(f);

  const flatc = await createFlatc();
  const mkdir = (d) => {
    try {
      flatc.FS.mkdir(d);
    } catch {
      /* exists */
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
    if (rc !== 0) throw new Error(`flatc failed for ${family}`);
    const hdr = flatc.FS.readFile("/out/main_generated.h", { encoding: "utf8" })
      .replaceAll("FLATBUFFERS_GENERATED_MAIN_H_", `FLATBUFFERS_GENERATED_${family}_MAIN_H_`)
      .replace(/^#include "main_generated\.h"\n/gm, "")
      .replace(/^#include "flatbuffers\/flatbuffers\.h"\n/gm, "")
      .replace(/static_assert\(FLATBUFFERS_VERSION_MAJOR[\s\S]*?"Non-compatible flatbuffers version included"\);\n/g, "");
    chunks.push(hdr);
  }
  return `#include "flatbuffers/flatbuffers.h"\nnamespace {\n${chunks.join("\n")}\n}  // namespace\n`;
}

const manifest = JSON.parse(await fs.readFile(path.join(packageRoot, "manifest.json"), "utf8"));
const sdsHeader = await generateSdsCppHeader(["OPS", "ORD", "ADJ"]);
const moduleCpp = await fs.readFile(path.join(packageRoot, "src/module.cpp"), "utf8");
const sourceCode = ['#include "space_data_module_invoke.h"', sdsHeader, moduleCpp].join("\n\n");

const outputPath = path.join(packageRoot, "dist/isomorphic/module.wasm");
await fs.mkdir(path.dirname(outputPath), { recursive: true });

const extraFlags = fsSync.existsSync(flatbuffersInclude) ? [`-I${flatbuffersInclude}`] : [];
const result = await compileModuleFromSource({
  manifest,
  sourceCode,
  language: "c++",
  outputPath,
  standardsRoot: sdsRoot,
  threadModel: "wasi-sequential",
  initialMemoryBytes: 8 * 1024 * 1024,
  maximumMemoryBytes: 64 * 1024 * 1024,
  stackSize: 512 * 1024,
  extraCompilerFlags: extraFlags,
});

const manifestCheck = await validateManifestWithStandards(manifest, { standardsRoot: sdsRoot });
if (!manifestCheck.ok) {
  throw new Error(`manifest validation failed: ${JSON.stringify(manifestCheck.issues, null, 2)}`);
}
const wasmBytes = await fs.readFile(outputPath);
const artifactCheck = await validatePluginArtifact({ wasmBytes, manifest, standardsRoot: sdsRoot });
if (!artifactCheck.ok) {
  throw new Error(`artifact validation failed: ${JSON.stringify(artifactCheck.issues, null, 2)}`);
}
console.log(
  `[sdn-ops-session-flow] built ${wasmBytes.length} bytes (${result.compiler}, ${result.threadModel}) -> ${path.relative(repoRoot, outputPath)}`,
);
