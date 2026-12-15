// Builds the http.request_batch test flow from guest.cpp with the space-data-module-sdk compiler (the first release
// whose space_data_module_http.hpp makes one http.request_batch hostcall; see README.md):
//
//   node build.mjs <space-data-module-sdk checkout>
//
// The flow links through the SDK's own dependency loader (resolveFlowDependencies over a scratch package with
// dist/guest-link), exactly as `space-data-module flow compile --deps` does. The artifact is UNSIGNED: the node's
// module signature policy stays report-only in the E2E.
import { createHash } from "node:crypto";
import fs from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

const here = path.dirname(fileURLToPath(import.meta.url));
const sdk = path.resolve(process.argv[2] || "");
try {
  await fs.access(path.join(sdk, "src/host/cpp/space_data_module_http.hpp"));
} catch {
  console.error("usage: node build.mjs <space-data-module-sdk checkout with space_data_module_http.hpp>");
  process.exit(1);
}
const { compileModuleFromSource, cleanupCompilation, writeGuestLinkFiles } = await import(path.join(sdk, "src/compiler/index.js"));
const { compileFlowProgram, resolveFlowDependencies } = await import(path.join(sdk, "src/flow/flowCompiler.js"));
const sdkPackage = JSON.parse(await fs.readFile(path.join(sdk, "package.json"), "utf8"));

const flatbufferPort = (portId, schemaName, fileIdentifier, rootTypeName, description) => ({
  portId,
  description,
  acceptedTypeSets: [
    { setId: `${portId}-${rootTypeName}`, allowedTypes: [{ schemaName, fileIdentifier, rootTypeName, wireFormat: "flatbuffer" }] },
  ],
  minStreams: 1,
  maxStreams: 1,
  required: true,
});
const manifest = {
  pluginId: "com.digitalarsenal.tests.http-batch",
  name: "http.request_batch test guest",
  version: "1.0.0",
  description:
    "Test guest for http.request_batch (stack #2391): serve fetches N upstream URLs through sdm_http::fetch (one http.request_batch hostcall) and answers one text line per request, in request order.",
  pluginFamily: "data_source",
  capabilities: ["http"],
  externalInterfaces: [],
  invokeSurfaces: ["direct"],
  runtimeTargets: ["wasmedge"],
  threadModel: "wasi-sequential",
  sequentialJustification: {
    kind: "pure-transform",
    detail: "One request per call: one http.request_batch hostcall, whose concurrency lives in the host, then one response.",
  },
  schemasUsed: [],
  methods: [
    {
      methodId: "serve",
      displayName: "Fetch a batch",
      inputPorts: [flatbufferPort("request", "HttpRequestAbi.fbs", "$HTQ", "HttpRequest", "The request: n, step, timeout, hang.")],
      outputPorts: [flatbufferPort("response", "HttpResponseAbi.fbs", "$HTR", "HttpResponse", "One line per upstream answer.")],
      maxBatch: 1,
      drainPolicy: "single-shot",
    },
  ],
};

const sha256 = (bytes) => createHash("sha256").update(bytes).digest("hex");
const sourceCode = await fs.readFile(path.join(here, "guest.cpp"), "utf8");
const scratch = await fs.mkdtemp(path.join(os.tmpdir(), "http-batch-guest-"));
try {
  const compilation = await compileModuleFromSource({ manifest, sourceCode, language: "c++", threadModel: "wasi-sequential", allowUndefinedImports: true });
  if (compilation.report && !compilation.report.ok) {
    const issues = (compilation.report.issues ?? []).map((i) => `  ${i.severity} ${i.code}: ${i.message}`).join("\n");
    throw new Error(`module failed SDK validation:\n${issues}`);
  }
  const pkg = path.join(scratch, "http-batch", "module");
  await fs.mkdir(path.join(pkg, "dist", "isomorphic"), { recursive: true });
  await fs.writeFile(path.join(pkg, "plugin-manifest.json"), `${JSON.stringify(manifest, null, 2)}\n`);
  await fs.writeFile(path.join(pkg, "dist", "isomorphic", "module.wasm"), compilation.wasmBytes);
  await writeGuestLinkFiles(compilation, path.join(pkg, "dist", "guest-link"));
  await cleanupCompilation(compilation);

  const flowPath = path.join(here, "http-batch", "flow.json");
  const flow = JSON.parse(await fs.readFile(flowPath, "utf8"));
  const dependencies = await resolveFlowDependencies({ depsPath: path.join(scratch, "http-batch") });
  const compiled = await compileFlowProgram({ flow, dependencies, flowSourcePath: flowPath });
  await fs.writeFile(path.join(here, "http-batch", "runtime.wasm"), compiled.wasmBytes);
  console.log(`http-batch/runtime.wasm: ${compiled.wasmBytes.length} bytes, sha256 ${sha256(compiled.wasmBytes)} (SDK ${sdkPackage.version}, unsigned)`);
} finally {
  await fs.rm(scratch, { recursive: true, force: true });
}
process.exit(0);
