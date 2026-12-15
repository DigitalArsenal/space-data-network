// Builds the source-proxy test flows from guest.cpp with the space-data-module-sdk compiler (0.18.1, which stages the
// data_proxy request grammar header space_data_module_proxy.hpp in every compile; see README.md):
//
//   node build.mjs <space-data-module-sdk checkout> [<spacedatastandards.org package>]
//
// The standards package defaults to this repository's sdn-js/node_modules/spacedatastandards.org (SDS 1.339.0, the
// first release with $DSR). The guest is compiled twice, once per manifest:
//
//   - com.digitalarsenal.tests.source-proxy with capabilities http + storage_write, linked into
//     source-proxy/runtime.wasm (flow source-proxy/flow.json);
//   - the same code whose manifest ALSO declares storage_ingest, linked into source-proxy-ingest/runtime.wasm
//     (flow source-proxy-ingest/flow.json). Mounted in the source route class it must be refused at load.
//
// The flows link through the SDK's own dependency loader (resolveFlowDependencies over a scratch package with
// dist/guest-link), exactly as `space-data-module flow compile --deps` does. The artifacts are UNSIGNED: the node's
// module signature policy is report-only unless SDN_MODULE_SIGNATURE_ENFORCE is set, so the default flow load path
// admits them.
import { createHash } from "node:crypto";
import fs from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

const here = path.dirname(fileURLToPath(import.meta.url));
const sdk = path.resolve(process.argv[2] || "");
const standardsRoot = path.resolve(
  process.argv[3] || path.join(here, "../../../../../sdn-js/node_modules/spacedatastandards.org"),
);
try {
  await fs.access(path.join(sdk, "src/compiler/index.js"));
  await fs.access(path.join(standardsRoot, "schema/DSR/main.fbs"));
} catch {
  console.error("usage: node build.mjs <space-data-module-sdk checkout> [<spacedatastandards.org package with DSR>]");
  process.exit(1);
}
// The manifest validator reads the same standards package the SDS header is generated from.
process.env.SPACE_DATA_STANDARDS_ROOT = standardsRoot;

const { compileModuleFromSource, cleanupCompilation, generateSdsCppHeaders, writeGuestLinkFiles } = await import(
  path.join(sdk, "src/compiler/index.js")
);
const { compileFlowProgram, resolveFlowDependencies } = await import(path.join(sdk, "src/flow/flowCompiler.js"));
const sdkPackage = JSON.parse(await fs.readFile(path.join(sdk, "package.json"), "utf8"));
const sdsVersion = JSON.parse(await fs.readFile(path.join(standardsRoot, "package.json"), "utf8")).version;

const PLUGIN_ID = "com.digitalarsenal.tests.source-proxy";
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
const manifestWith = (capabilities) => ({
  pluginId: PLUGIN_ID,
  name: "Source proxy test guest",
  version: "1.0.0",
  description:
    "Test data_proxy guest (stack #2365): serve passes a $QRP request through to the configured upstream and answers the $QRP page header plus the upstream records byte for byte; refresh writes the source's $DSR.",
  pluginFamily: "data_source",
  capabilities,
  externalInterfaces: [],
  invokeSurfaces: ["direct"],
  runtimeTargets: ["wasmedge"],
  threadModel: "wasi-sequential",
  sequentialJustification: {
    kind: "pure-transform",
    detail: "One request or tick per call: one upstream GET, then one response or one $DSR write. No threads.",
  },
  schemasUsed: [
    { schemaName: "QRP.fbs", fileIdentifier: "$QRP", rootTypeName: "QRP" },
    { schemaName: "DSR.fbs", fileIdentifier: "$DSR", rootTypeName: "DSR" },
  ],
  methods: [
    {
      methodId: "serve",
      displayName: "Serve source records",
      inputPorts: [flatbufferPort("request", "HttpRequestAbi.fbs", "$HTQ", "HttpRequest", "The records request.")],
      outputPorts: [flatbufferPort("response", "HttpResponseAbi.fbs", "$HTR", "HttpResponse", "The $QRP page and records.")],
      maxBatch: 1,
      drainPolicy: "single-shot",
    },
    {
      methodId: "refresh",
      displayName: "Refresh the source's $DSR",
      inputPorts: [flatbufferPort("tick", "TimerTick.fbs", "TICK", "TimerTick", "The refresh timer's tick.")],
      outputPorts: [flatbufferPort("report", "FlowNotice.fbs", "FNTC", "FlowNotice", "What the refresh wrote.")],
      maxBatch: 1,
      drainPolicy: "single-shot",
    },
  ],
});

// guest.cpp with the SDS header (QRP, DSR) inlined at its SDS_HEADERS line. The SDK stages the $HTQ / $HTR headers and
// space_data_module_proxy.hpp (the data_proxy request grammar, sdm::proxy::queryFromHttp) in every compile; guest.cpp
// includes the proxy header right after this line, as the grammar header requires.
const guest = await fs.readFile(path.join(here, "guest.cpp"), "utf8");
const sds = await generateSdsCppHeaders(["QRP", "DSR"], { standardsRoot });
if (!guest.includes("// SDS_HEADERS\n#include \"space_data_module_proxy.hpp\"\n")) {
  throw new Error("guest.cpp lost its // SDS_HEADERS line, or the proxy header no longer follows it");
}
const sourceCode = guest.replace("// SDS_HEADERS\n", () => `${sds.header}\n`);

const sha256 = (bytes) => createHash("sha256").update(bytes).digest("hex");
const scratch = await fs.mkdtemp(path.join(os.tmpdir(), "source-proxy-guest-"));
try {
  for (const [bundle, capabilities] of [
    ["source-proxy", ["http", "storage_write"]],
    ["source-proxy-ingest", ["http", "storage_ingest", "storage_write"]],
  ]) {
    const manifest = manifestWith(capabilities);
    const compilation = await compileModuleFromSource({
      manifest,
      sourceCode,
      language: "c++",
      threadModel: "wasi-sequential",
      standardsRoot,
      allowUndefinedImports: true,
    });
    if (compilation.report && !compilation.report.ok) {
      const issues = (compilation.report.issues ?? []).map((i) => `  ${i.severity} ${i.code}: ${i.message}`).join("\n");
      throw new Error(`${bundle}: module failed SDK validation:\n${issues}`);
    }
    // A scratch package the SDK's dependency loader reads, as `flow compile --deps` would.
    const pkg = path.join(scratch, bundle, "module");
    await fs.mkdir(path.join(pkg, "dist", "isomorphic"), { recursive: true });
    await fs.writeFile(path.join(pkg, "plugin-manifest.json"), `${JSON.stringify(manifest, null, 2)}\n`);
    await fs.writeFile(path.join(pkg, "dist", "isomorphic", "module.wasm"), compilation.wasmBytes);
    await writeGuestLinkFiles(compilation, path.join(pkg, "dist", "guest-link"));
    await cleanupCompilation(compilation);

    const flowPath = path.join(here, bundle, "flow.json");
    const flow = JSON.parse(await fs.readFile(flowPath, "utf8"));
    const dependencies = await resolveFlowDependencies({ depsPath: path.join(scratch, bundle) });
    const compiled = await compileFlowProgram({ flow, dependencies, standardsRoot, flowSourcePath: flowPath });
    await fs.writeFile(path.join(here, bundle, "runtime.wasm"), compiled.wasmBytes);
    console.log(
      `${bundle}/runtime.wasm: ${compiled.wasmBytes.length} bytes, sha256 ${sha256(compiled.wasmBytes)} ` +
        `(capabilities ${[...(compiled.artifact?.capabilities ?? capabilities)].join(", ")}; SDK ${sdkPackage.version}, SDS ${sdsVersion}, unsigned)`,
    );
  }
} finally {
  await fs.rm(scratch, { recursive: true, force: true });
}
process.exit(0);
