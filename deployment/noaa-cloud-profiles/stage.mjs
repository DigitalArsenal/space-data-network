// Compile and sign an isolated SDN FlowStore and emit configuration fragments.
// No writes to a node, its config, capability policy or other installed flows.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";
import { copyFile, mkdir, readFile, writeFile } from "node:fs/promises";
import { createRequire } from "node:module";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

export const source = "noaa-cloud-profiles";
export const endpoint = `/api/v1/source/${source}`;
const records = `${endpoint}/records`;
const readJson = async (name) => JSON.parse(await readFile(name, "utf8"));
const writeJson = (name, value) => writeFile(name, JSON.stringify(value, null, 2) + "\n", { flag: "wx" });

export async function stage(modules, output) {
  const guest = path.join(modules, "data-proxy", source);
  const require = createRequire(path.join(guest, "package.json"));
  const sdk = (entry) => import(pathToFileURL(require.resolve(`space-data-module-sdk/${entry}`)));
  const { compileFlowProgram, resolveFlowDependencies } = await sdk("flow/compiler");
  const { toLoadableWasmBytes, verifyModuleArtifact, SDK_TEST_SIGNER_PUBLIC_KEY_HEX } = await sdk("bundle");
  const standardsRoot = path.dirname(require.resolve("spacedatastandards.org/package.json"));
  const trustedPublicKeys = [SDK_TEST_SIGNER_PUBLIC_KEY_HEX];
  const dependencies = new Map();
  for (const dir of [
    guest,
    path.join(modules, "hostcap/http-request"),
    path.join(modules, "foundation/http-respond"),
  ]) {
    for (const [id, entry] of await resolveFlowDependencies({ depsPath: dir })) dependencies.set(id, entry);
  }

  await mkdir(output);
  const store = path.join(output, "flows");
  const policy = { version: 1, approvals: [] };
  const flows = { enabled: true, first_fire_when_due: true, mounts: [], services: [] };
  for (const kind of ["proxy", "probe"]) {
    const flowSourcePath = path.join(modules, "flows", `${source}-${kind}.flow.json`);
    const flow = await readJson(flowSourcePath);
    const id = `com.digitalarsenal.flows.${source}-${kind}`;
    assert.equal(flow.programId, id);
    const { outputs, check } = await compileFlowProgram({
      flow,
      dependencies,
      outDir: path.join(store, id),
      standardsRoot,
      flowSourcePath,
      allowTestSigner: true,
    });
    assert.deepEqual(check.capabilities, ["http"]);
    execFileSync(process.execPath, [path.join(modules, "scripts/sign-module-artifact.mjs"), outputs.runtimeWasmPath]);
    const bytes = await readFile(outputs.runtimeWasmPath);
    assert.equal((await verifyModuleArtifact(bytes, { requireSignature: true, trustedPublicKeys })).verified, true);
    await copyFile(outputs.runtimeWasmPath, outputs.moduleWasmPath);
    // The node keys grants on the portable program before AOT and without its publication trailer.
    const module_hash = createHash("sha256").update(toLoadableWasmBytes(bytes)).digest("hex");
    for (const capability of check.capabilities) {
      policy.approvals.push({
        plugin_id: id,
        module_hash,
        capability,
        approved_at: new Date().toISOString(),
        approved_by: "noaa-cloud-profiles.stage",
      });
    }
    if (kind === "proxy") {
      assert.equal(flow.api.basePath, records);
      assert.deepEqual(flow.api.routes.map((r) => [r.method, r.path, r.anonymous]).sort(), [
        ["GET", "", true],
        ["POST", "", true],
      ]);
      flows.mounts.push({ path: records, flow: id, pool: 1, memory_pages: 8192 });
    } else {
      const [timer] = flow.triggers;
      assert.equal(timer.kind, "timer");
      const interval = `${timer.defaultIntervalMs}ms`;
      flows.services.push({
        flow: id,
        source,
        intervals: { [timer.triggerId]: interval },
        retrieval_interval: interval,
      });
    }
    console.log(`Signed ${id} (portable SHA-256 ${module_hash})`);
  }
  await writeJson(path.join(output, "config.json"), { flows });
  await writeJson(path.join(output, "capability-policy.json"), policy);
  return flows;
}

if (process.argv[1] === fileURLToPath(import.meta.url)) {
  if (process.argv.length !== 4)
    throw new Error("Usage: node stage.mjs <built-modules-checkout> <new-output-directory>");
  await stage(path.resolve(process.argv[2]), path.resolve(process.argv[3]));
}
