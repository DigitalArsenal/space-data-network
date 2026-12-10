/**
 * Unified Astrodynamics Analysis, Durable Execution & Scientific Review MCP Tools.
 *
 * Bridges MCP agents directly to local compiled WASM modules via
 * @spacedatanetwork/module-runner (WasmEdge) and ReviewStore (SQLite) with:
 * - Dynamic capability discovery from configured `moduleRoots` (zero hardcoded data)
 * - Zero-execution static scenario validation (`sdn_validate_scenario`)
 * - Content-bound bounded approval grants (`sdn_issue_approval_grant`)
 * - Durable scenario runs (`sdn_start_run`, `sdn_poll_run`)
 * - Deterministic continuation handoffs (`sdn_handoff_scenario`)
 * - Direct local WASM module invocation (`sdn_invoke_analysis_module`, zero JS physics)
 * - Typed scientific evidence queries (`sdn_review_query`, 0..324 decimal truncation)
 * - Tamper-evident Study Record replay audit & Markdown export
 *   (`sdn_verify_study_replay`, `sdn_export_study_report`)
 */
import crypto from "node:crypto";
import fs from "node:fs";
import fsp from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { McpServer } from "@modelcontextprotocol/sdk/server/mcp.js";
import type { CallToolResult } from "@modelcontextprotocol/sdk/types.js";
import { z } from "zod";

import { DurableOperationLedger, LedgerError } from "./durable-ledger.js";

const O_NOFOLLOW = fs.constants.O_NOFOLLOW ?? 0;
const SKIP_DISCOVERY_DIRS = new Set([
  "node_modules",
  ".git",
  "build",
  "target",
  ".cache",
  "tests",
  "test",
  "src",
]);

export interface AnalysisRuntimeOptions {
  /** Directories scanned dynamically for `plugin-manifest.json` + compiled `.wasm` modules. */
  moduleRoots?: string[];
  /** Directory storing durable ledger JSONL/snapshot, scenario runs, and review-store.sqlite. */
  stateDir?: string;
  /** Optional explicit path to wasmedge binary. */
  wasmEdgeBinary?: string;
  /** Optional externally managed DurableOperationLedger instance. */
  ledger?: DurableOperationLedger;
  /** Optional custom clock for testing bounded grant expiry. */
  nowFn?: () => number;
}

export interface DiscoveredModule {
  pluginId: string;
  name: string;
  version: string;
  description: string;
  pluginFamily: string;
  threadModel: string;
  runtimeTargets: string[];
  invokeSurfaces: string[];
  manifestPath: string;
  wasmPath: string;
  wasmSha256: string;
  wasmByteLength: number;
  schemasUsed: unknown[];
  methods: Array<{
    methodId: string;
    displayName?: string;
    description?: string;
    inputPorts?: unknown[];
    outputPorts?: unknown[];
  }>;
}

interface ModuleRunnerApi {
  createModuleRunner: (opts: Record<string, unknown>) => Promise<{
    invoke: (methodId: string, inputs?: unknown[]) => Promise<{
      statusCode: number;
      errorMessage?: string | null;
      outputs?: Array<{
        portId?: string;
        payload?: Uint8Array;
        typeRef?: {
          schemaName?: string;
          fileIdentifier?: string;
          rootTypeName?: string;
          wireFormat?: string;
        };
      }>;
    }>;
    destroy: () => Promise<void>;
  }>;
  validateScenarioSafe: (spec: unknown, opts?: Record<string, unknown>) => Promise<{
    ok: boolean;
    valid: boolean;
    executedWasm: boolean;
    scenarioId: string | null;
    scenarioDigest: string | null;
    errors: string[];
    warnings: string[];
    validatedSteps: unknown[];
  }>;
  runScenarioPipeline: (spec: unknown, opts?: Record<string, unknown>) => Promise<{
    runDir: string;
    receiptPath: string;
    receipt: Record<string, unknown>;
    shards: unknown[];
  }>;
  createContinuationHandoff: (runDir: string, spec?: Record<string, unknown>) => Promise<{
    scenario: Record<string, unknown>;
    scenarioDigest: string;
    validation: Record<string, unknown>;
    provenance: Record<string, unknown>;
    checkpointBytes: Uint8Array;
    checkpointSha256: string;
    stateHashSha256: string | null;
  }>;
  readFlatBufferIdentifier: (bytes: Uint8Array) => string | null;
  ReviewStore: new (dbPath: string) => ReviewStoreLike;
}

export interface ReviewStoreLike {
  dbPath: string;
  close(): void;
  listSavedQueries(): unknown[];
  registerSavedQuery(spec: Record<string, unknown>): unknown;
  runSavedQuery(queryId: string, params?: unknown): Record<string, unknown>;
  ingestRun(runDir: string, options?: Record<string, unknown>): Promise<{
    runId: string;
    series: Array<Record<string, unknown>>;
    shards: Array<Record<string, unknown>>;
  }>;
  ingestSeries(spec: Record<string, unknown>): Record<string, unknown>;
  queryEvidence(query: Record<string, unknown>): Record<string, unknown>;
  createStudyRecord(spec: Record<string, unknown>): Promise<Record<string, unknown>>;
  verifyStudyReplay(studyOrId: unknown): Promise<Record<string, unknown>>;
  exportStudyMarkdown(studyOrId: unknown): Promise<Record<string, unknown>>;
  exportReviewSlice(spec: Record<string, unknown>, destDir: string): Promise<Record<string, unknown>>;
}

let cachedRunnerApi: Promise<ModuleRunnerApi> | null = null;

async function loadModuleRunnerApi(): Promise<ModuleRunnerApi> {
  if (!cachedRunnerApi) {
    const runnerUrl = new URL("../../module-runner/src/index.js", import.meta.url).href;
    cachedRunnerApi = import(runnerUrl) as Promise<ModuleRunnerApi>;
  }
  return cachedRunnerApi;
}

function sha256Hex(data: Uint8Array | string): string {
  return crypto.createHash("sha256").update(data).digest("hex");
}

function ok(payload: unknown): CallToolResult {
  return { content: [{ type: "text", text: JSON.stringify(payload, null, 2) }] };
}

function fail(err: unknown): CallToolResult {
  if (err instanceof LedgerError) {
    return {
      isError: true,
      content: [{ type: "text", text: JSON.stringify({ error: err.code, message: err.message }) }],
    };
  }
  const message = err instanceof Error ? err.message : String(err);
  return { isError: true, content: [{ type: "text", text: message }] };
}

async function runTool(fn: () => Promise<unknown>): Promise<CallToolResult> {
  try {
    return ok(await fn());
  } catch (err) {
    return fail(err);
  }
}

async function readRegularFileNoFollow(filePath: string): Promise<Buffer> {
  let fh: fsp.FileHandle | null = null;
  try {
    fh = await fsp.open(filePath, fs.constants.O_RDONLY | O_NOFOLLOW);
    const st = await fh.stat();
    if (!st.isFile()) throw new Error(`Not a regular file: ${filePath}`);
    return await fh.readFile();
  } finally {
    if (fh) await fh.close();
  }
}

async function findWasmForManifestDir(moduleDir: string): Promise<string | null> {
  const candidates = [
    path.join(moduleDir, "dist", "isomorphic", "module.wasm"),
    path.join(moduleDir, "dist", "module.wasm"),
    path.join(moduleDir, "module.wasm"),
  ];
  for (const c of candidates) {
    if (fs.existsSync(c)) {
      const st = await fsp.lstat(c).catch(() => null);
      if (st && st.isFile() && !st.isSymbolicLink()) return c;
    }
  }
  const distDir = path.join(moduleDir, "dist");
  if (fs.existsSync(distDir)) {
    const entries = await fsp.readdir(distDir, { withFileTypes: true }).catch(() => []);
    for (const ent of entries) {
      if (ent.isFile() && ent.name.endsWith(".wasm")) {
        return path.join(distDir, ent.name);
      }
    }
  }
  return null;
}

/**
 * Dynamically discover local compiled WASM modules under `moduleRoots` by
 * scanning for `plugin-manifest.json` + compiled `.wasm` artifacts.
 */
export async function discoverLocalModules(moduleRoots: string[]): Promise<DiscoveredModule[]> {
  const found: DiscoveredModule[] = [];
  const seenPluginPaths = new Set<string>();

  async function walk(dir: string, depth: number): Promise<void> {
    if (depth > 4) return;
    let entries: fs.Dirent[];
    try {
      entries = await fsp.readdir(dir, { withFileTypes: true });
    } catch {
      return;
    }

    const hasManifest = entries.some((e) => e.isFile() && e.name === "plugin-manifest.json");
    if (hasManifest && path.basename(dir) !== "dist") {
      const manifestPath = path.join(dir, "plugin-manifest.json");
      const wasmPath = await findWasmForManifestDir(dir);
      if (wasmPath && !seenPluginPaths.has(wasmPath)) {
        try {
          const manifestBuf = await readRegularFileNoFollow(manifestPath);
          const manifest = JSON.parse(manifestBuf.toString("utf8")) as Record<string, unknown>;
          const wasmBuf = await readRegularFileNoFollow(wasmPath);
          if (
            wasmBuf.length >= 8 &&
            wasmBuf[0] === 0x00 &&
            wasmBuf[1] === 0x61 &&
            wasmBuf[2] === 0x73 &&
            wasmBuf[3] === 0x6d &&
            typeof manifest.pluginId === "string"
          ) {
            seenPluginPaths.add(wasmPath);
            found.push({
              pluginId: manifest.pluginId,
              name: String(manifest.name ?? manifest.pluginId),
              version: String(manifest.version ?? "0.0.0"),
              description: String(manifest.description ?? ""),
              pluginFamily: String(manifest.pluginFamily ?? "analysis"),
              threadModel: String(manifest.threadModel ?? "wasi-sequential"),
              runtimeTargets: Array.isArray(manifest.runtimeTargets)
                ? manifest.runtimeTargets.map(String)
                : [],
              invokeSurfaces: Array.isArray(manifest.invokeSurfaces)
                ? manifest.invokeSurfaces.map(String)
                : [],
              manifestPath,
              wasmPath,
              wasmSha256: sha256Hex(wasmBuf),
              wasmByteLength: wasmBuf.byteLength,
              schemasUsed: Array.isArray(manifest.schemasUsed) ? manifest.schemasUsed : [],
              methods: Array.isArray(manifest.methods)
                ? (manifest.methods as DiscoveredModule["methods"])
                : [],
            });
          }
        } catch {
          // Ignore malformed manifest or unreadable artifact
        }
      }
      // Do not descend into subdirs of a module directory (e.g. dist/, src/)
      return;
    }

    for (const ent of entries) {
      if (!ent.isDirectory() || ent.isSymbolicLink()) continue;
      if (SKIP_DISCOVERY_DIRS.has(ent.name) || ent.name.startsWith(".")) continue;
      await walk(path.join(dir, ent.name), depth + 1);
    }
  }

  for (const root of moduleRoots) {
    if (!root) continue;
    const resolved = path.resolve(root);
    if (fs.existsSync(resolved)) {
      await walk(resolved, 0);
    }
  }

  found.sort((a, b) => a.pluginId.localeCompare(b.pluginId));
  return found;
}

export interface AnalysisRuntimeContext {
  moduleRoots: string[];
  stateDir: string;
  ledger: DurableOperationLedger;
  getReviewStore: () => Promise<ReviewStoreLike>;
  close: () => void;
}

export function createAnalysisRuntime(options: AnalysisRuntimeOptions = {}): AnalysisRuntimeContext {
  const envRoots = (process.env.SDN_MODULE_ROOTS ?? "")
    .split(/[:,]/)
    .map((s) => s.trim())
    .filter(Boolean);
  const moduleRoots = (options.moduleRoots ?? envRoots).map((r) => path.resolve(r));

  const stateDir = path.resolve(
    options.stateDir ??
      process.env.SDN_MCP_STATE_DIR ??
      path.join(os.tmpdir(), `sdn-mcp-state-${process.pid}`),
  );
  const ledger = options.ledger ?? new DurableOperationLedger(stateDir, { nowFn: options.nowFn });

  let reviewStore: ReviewStoreLike | null = null;
  async function getReviewStore(): Promise<ReviewStoreLike> {
    if (!reviewStore) {
      const api = await loadModuleRunnerApi();
      const dbPath = path.join(stateDir, "review-store.sqlite");
      reviewStore = new api.ReviewStore(dbPath);
    }
    return reviewStore;
  }

  return {
    moduleRoots,
    stateDir,
    ledger,
    getReviewStore,
    close() {
      if (reviewStore) {
        reviewStore.close();
        reviewStore = null;
      }
    },
  };
}

export const ANALYSIS_TOOL_NAMES = [
  "sdn_describe_capabilities",
  "sdn_export_study_report",
  "sdn_handoff_scenario",
  "sdn_invoke_analysis_module",
  "sdn_issue_approval_grant",
  "sdn_list_saved_queries",
  "sdn_poll_run",
  "sdn_review_query",
  "sdn_start_run",
  "sdn_validate_scenario",
  "sdn_verify_study_replay",
] as const;

export function registerAnalysisTools(
  server: McpServer,
  options: AnalysisRuntimeOptions = {},
): AnalysisRuntimeContext {
  const ctx = createAnalysisRuntime(options);
  const activeRunPromises = new Map<string, Promise<void>>();

  // 1. sdn_describe_capabilities
  server.registerTool(
    "sdn_describe_capabilities",
    {
      title: "Describe discovered WASM analysis capabilities",
      description:
        "Dynamically discover local compiled WASM analysis modules from configured moduleRoots " +
        "(reading plugin-manifest.json and hashing module.wasm), returning module IDs, versions, " +
        "methods, and canonical SDS FlatBuffer port schemas.",
      inputSchema: {
        module_roots: z
          .array(z.string())
          .optional()
          .describe("Optional override module root directories to scan"),
      },
    },
    async ({ module_roots }) =>
      runTool(async () => {
        const roots = module_roots?.length
          ? module_roots.map((r) => path.resolve(r))
          : ctx.moduleRoots;
        const modules = await discoverLocalModules(roots);
        return {
          module_roots: roots,
          discovered_count: modules.length,
          modules,
        };
      }),
  );

  // 2. sdn_list_saved_queries
  server.registerTool(
    "sdn_list_saved_queries",
    {
      title: "List registered read-only review queries",
      description:
        "List all registered read-only SQL review queries stored in the persisted scientific review store.",
      inputSchema: {},
    },
    async () =>
      runTool(async () => {
        const store = await ctx.getReviewStore();
        const queries = store.listSavedQueries();
        return { count: queries.length, queries };
      }),
  );

  // 3. sdn_validate_scenario
  server.registerTool(
    "sdn_validate_scenario",
    {
      title: "Validate a scenario safely (zero execution)",
      description:
        "Statically validate a scenario specification (scenario ID, RFC3339 epochs, explicit " +
        "reference frame, module artifact paths/manifests, port schemas, and input SHA-256 digests) " +
        "without loading or executing any WASM or user code.",
      inputSchema: {
        scenario: z
          .union([z.string(), z.record(z.string(), z.unknown())])
          .describe("Scenario specification object or file path to a scenario JSON file"),
      },
    },
    async ({ scenario }) =>
      runTool(async () => {
        const api = await loadModuleRunnerApi();
        return await api.validateScenarioSafe(scenario);
      }),
  );

  // 4. sdn_issue_approval_grant
  server.registerTool(
    "sdn_issue_approval_grant",
    {
      title: "Issue content-bound bounded approval grant",
      description:
        "Issue a SHA-256 content-bound, time-bounded, use-bounded approval grant in the durable " +
        "execution ledger authorizing execution of an exact scenario digest.",
      inputSchema: {
        content_sha256: z
          .string()
          .describe("Exact 64-hex-character SHA-256 digest of the validated scenario to authorize"),
        scope: z
          .string()
          .optional()
          .describe("Grant scope (default: scenario:run)"),
        ttl_seconds: z
          .number()
          .positive()
          .max(86_400)
          .optional()
          .describe("Grant expiry duration in seconds (default: 300, max: 86400)"),
        max_uses: z
          .number()
          .int()
          .positive()
          .max(1_000)
          .optional()
          .describe("Maximum number of times this grant can be consumed (default: 1)"),
        issued_by: z.string().optional().describe("Operator or policy principal issuing the grant"),
      },
    },
    async ({ content_sha256, scope, ttl_seconds, max_uses, issued_by }) =>
      runTool(async () => {
        return await ctx.ledger.issueApprovalGrant({
          contentSha256: content_sha256,
          scope: scope ?? "scenario:run",
          ttlSeconds: ttl_seconds,
          maxUses: max_uses,
          issuedBy: issued_by,
        });
      }),
  );

  // 5. sdn_start_run
  server.registerTool(
    "sdn_start_run",
    {
      title: "Start a durable scenario run (grant-gated)",
      description:
        "Start a durable headless scenario run gated by a valid SHA-256 content-bound approval grant. " +
        "Refuses execution without a valid grant matching the exact scenario digest, or on expired/exhausted grants.",
      inputSchema: {
        scenario: z
          .union([z.string(), z.record(z.string(), z.unknown())])
          .describe("Scenario specification object or path to scenario JSON"),
        approval_grant_id: z
          .string()
          .optional()
          .describe("Content-bound approval grantId issued for this exact scenarioDigest"),
        idempotency_key: z
          .string()
          .optional()
          .describe("Optional idempotency key preventing duplicate runs for the same scenario"),
        wait: z
          .boolean()
          .optional()
          .describe("If true, await pipeline completion before returning (default: false)"),
      },
    },
    async ({ scenario, approval_grant_id, idempotency_key, wait }) =>
      runTool(async () => {
        const api = await loadModuleRunnerApi();
        const validation = await api.validateScenarioSafe(scenario);
        if (!validation.ok || !validation.scenarioDigest || !validation.scenarioId) {
          throw new LedgerError(
            "SCENARIO_INVALID",
            `Scenario failed safe validation: ${validation.errors.join("; ")}`,
          );
        }

        // Idempotent replay short-circuit (does not re-consume grant)
        if (idempotency_key) {
          const existing = ctx.ledger.findRunByIdempotencyKey(
            idempotency_key,
            validation.scenarioDigest,
          );
          if (existing) {
            return { idempotent_replay: true, run: existing };
          }
        }

        if (!approval_grant_id) {
          throw new LedgerError(
            "APPROVAL_GRANT_REQUIRED",
            `sdn_start_run requires a valid content-bound approval_grant_id matching scenarioDigest ${validation.scenarioDigest}.`,
          );
        }

        const consumed = await ctx.ledger.consumeApprovalGrant(
          approval_grant_id,
          validation.scenarioDigest,
          "scenario:run",
        );

        const runDir = path.join(
          ctx.stateDir,
          "runs",
          `${validation.scenarioId}-${validation.scenarioDigest.slice(0, 12)}-${Date.now().toString(36)}`,
        );

        const runRecord = await ctx.ledger.createRun({
          scenarioId: validation.scenarioId,
          scenarioDigest: validation.scenarioDigest,
          grantId: consumed.grantId,
          idempotencyKey: idempotency_key,
          runDir,
        });

        const executePromise = (async () => {
          try {
            await ctx.ledger.transitionRun(runRecord.runId, "running", { runDir });
            const result = await api.runScenarioPipeline(scenario, {
              runDir,
              wasmEdgeBinary: options.wasmEdgeBinary,
            });
            const store = await ctx.getReviewStore();
            const ingested = await store.ingestRun(result.runDir, { runId: runRecord.runId });
            await ctx.ledger.transitionRun(runRecord.runId, "completed", {
              runDir: result.runDir,
              receiptDigest: String(result.receipt.receiptDigest ?? ""),
              deterministicDigest: String(result.receipt.deterministicDigest ?? ""),
              receipt: result.receipt,
              ingestedSeries: ingested.series,
            });
          } catch (err) {
            const msg = err instanceof Error ? err.message : String(err);
            await ctx.ledger.transitionRun(runRecord.runId, "failed", { error: msg }).catch(() => {});
          } finally {
            activeRunPromises.delete(runRecord.runId);
          }
        })();

        activeRunPromises.set(runRecord.runId, executePromise);

        if (wait) {
          await executePromise;
        }
        return {
          grant: consumed,
          run: ctx.ledger.getRun(runRecord.runId),
        };
      }),
  );

  // 6. sdn_poll_run
  server.registerTool(
    "sdn_poll_run",
    {
      title: "Poll durable scenario run status",
      description:
        "Read the current durable execution state (queued, running, completed, failed), " +
        "run receipt digests, and ingested series metadata for a run_id.",
      inputSchema: {
        run_id: z.string().describe("Durable run identifier returned by sdn_start_run"),
      },
    },
    async ({ run_id }) =>
      runTool(async () => {
        const record = ctx.ledger.getRun(run_id);
        if (!record) {
          throw new LedgerError("RUN_NOT_FOUND", `Durable run "${run_id}" not found.`);
        }
        return { run: record };
      }),
  );

  // 7. sdn_handoff_scenario
  server.registerTool(
    "sdn_handoff_scenario",
    {
      title: "Create validated continuation handoff scenario",
      description:
        "Extract a deterministic checkpoint / terminal state from a completed run into a new " +
        "validated continuation scenario with parent-run provenance digest and epoch continuity checks.",
      inputSchema: {
        run_id: z
          .string()
          .optional()
          .describe("Completed durable run_id from the ledger (alternative to run_dir)"),
        run_dir: z
          .string()
          .optional()
          .describe("Filesystem path to a completed scenario run directory"),
        handoff_spec: z
          .record(z.string(), z.unknown())
          .optional()
          .describe("Optional continuation handoff parameters (scenarioId, epochStart, epochEnd, stepsPerCall, etc.)"),
      },
    },
    async ({ run_id, run_dir, handoff_spec }) =>
      runTool(async () => {
        let targetDir = run_dir;
        if (!targetDir && run_id) {
          const rec = ctx.ledger.getRun(run_id);
          if (!rec || !rec.runDir) {
            throw new LedgerError("RUN_NOT_FOUND", `Completed run "${run_id}" with runDir not found.`);
          }
          targetDir = rec.runDir;
        }
        if (!targetDir) {
          throw new Error("sdn_handoff_scenario requires either run_id or run_dir.");
        }
        const api = await loadModuleRunnerApi();
        const handoff = await api.createContinuationHandoff(targetDir, handoff_spec ?? {});
        return {
          scenarioDigest: handoff.scenarioDigest,
          provenance: handoff.provenance,
          checkpointSha256: handoff.checkpointSha256,
          stateHashSha256: handoff.stateHashSha256,
          validation: handoff.validation,
          scenario: handoff.scenario,
        };
      }),
  );

  // 8. sdn_invoke_analysis_module
  server.registerTool(
    "sdn_invoke_analysis_module",
    {
      title: "Invoke a local WASM analysis module",
      description:
        "Invoke any discovered local compiled WASM analysis module method over canonical SDS " +
        "FlatBuffer base64 payloads via WasmEdge (zero JS/TS physics).",
      inputSchema: {
        plugin_id: z
          .string()
          .optional()
          .describe("Discovered module pluginId (e.g. com.digitalarsenal.gnc.adcs-controllers)"),
        wasm_path: z
          .string()
          .optional()
          .describe("Optional explicit module.wasm path within configured moduleRoots"),
        method_id: z.string().describe("Method identifier declared in plugin-manifest.json"),
        inputs: z
          .array(
            z.object({
              port_id: z.string(),
              payload_base64: z.string(),
              schema_name: z.string().optional(),
              file_identifier: z.string().optional(),
            }),
          )
          .describe("Canonical SDS FlatBuffer input frames (base64-encoded)"),
      },
    },
    async ({ plugin_id, wasm_path, method_id, inputs }) =>
      runTool(async () => {
        const discovered = await discoverLocalModules(ctx.moduleRoots);
        let mod: DiscoveredModule | undefined;
        if (plugin_id) {
          mod = discovered.find((m) => m.pluginId === plugin_id);
        } else if (wasm_path) {
          const resolvedWasm = path.resolve(wasm_path);
          mod = discovered.find((m) => path.resolve(m.wasmPath) === resolvedWasm);
        }
        if (!mod) {
          throw new Error(
            `Module not discovered in configured moduleRoots (${ctx.moduleRoots.join(", ")}) for plugin_id=${plugin_id ?? ""} wasm_path=${wasm_path ?? ""}`,
          );
        }
        const method = mod.methods.find((m) => m.methodId === method_id);
        if (!method) {
          throw new Error(
            `Method "${method_id}" is not declared in ${mod.pluginId} (${mod.methods.map((m) => m.methodId).join(", ")})`,
          );
        }

        const api = await loadModuleRunnerApi();
        const inputPorts = (method.inputPorts ?? []) as Array<{
          portId?: string;
          acceptedTypeSets?: Array<{
            allowedTypes?: Array<{
              schemaName?: string;
              fileIdentifier?: string;
              rootTypeName?: string;
              wireFormat?: string;
            }>;
          }>;
        }>;
        const invokeFrames = inputs.map((inp) => {
          const bytes = Uint8Array.from(Buffer.from(inp.payload_base64, "base64"));
          if (bytes.byteLength === 0) {
            throw new Error(`Input frame for port "${inp.port_id}" decoded to empty bytes.`);
          }
          const detectedId = api.readFlatBufferIdentifier(bytes);
          const port = inputPorts.find((p) => p.portId === inp.port_id);
          const allowedTypes = (port?.acceptedTypeSets ?? []).flatMap(
            (ts) => ts.allowedTypes ?? [],
          );
          const matched =
            allowedTypes.find((t) => detectedId && t.fileIdentifier === detectedId) ??
            allowedTypes.find((t) => inp.schema_name && t.schemaName === inp.schema_name) ??
            allowedTypes[0];
          return {
            portId: inp.port_id,
            payload: bytes,
            typeRef: {
              schemaName: inp.schema_name ?? matched?.schemaName ?? "",
              fileIdentifier: inp.file_identifier ?? detectedId ?? matched?.fileIdentifier ?? "",
              rootTypeName: matched?.rootTypeName ?? "",
              wireFormat: matched?.wireFormat ?? "flatbuffer",
              byteLength: bytes.byteLength,
            },
          };
        });

        const runner = await api.createModuleRunner({
          wasmSource: mod.wasmPath,
          wasmEdgeBinary: options.wasmEdgeBinary,
        });
        let response;
        try {
          response = await runner.invoke(method_id, invokeFrames);
        } finally {
          await runner.destroy();
        }

        if (response.statusCode !== 0) {
          throw new Error(
            `Module ${mod.pluginId}::${method_id} returned statusCode=${response.statusCode}: ${response.errorMessage ?? "error"}`,
          );
        }

        return {
          pluginId: mod.pluginId,
          version: mod.version,
          methodId: method_id,
          wasmSha256: mod.wasmSha256,
          statusCode: response.statusCode,
          outputs: (response.outputs ?? []).map((out) => {
            const bytes =
              out.payload instanceof Uint8Array ? out.payload : new Uint8Array(out.payload ?? []);
            return {
              portId: out.portId ?? "output",
              fileIdentifier:
                api.readFlatBufferIdentifier(bytes) ?? out.typeRef?.fileIdentifier ?? "",
              schemaName: out.typeRef?.schemaName ?? "",
              byteLength: bytes.byteLength,
              sha256: sha256Hex(bytes),
              payload_base64: Buffer.from(bytes).toString("base64"),
            };
          }),
        };
      }),
  );

  // 9. sdn_review_query
  server.registerTool(
    "sdn_review_query",
    {
      title: "Query persisted scientific review evidence",
      description:
        "Execute a typed scientific evidence query (describe, exact, nearest, bracket, extremum, " +
        "difference) with exact 0..324 decimal-place truncation returning a FIPS 180-4 SHA-256 " +
        "digest-bound receipt, OR execute a registered read-only saved SQL query.",
      inputSchema: {
        saved_query_id: z
          .string()
          .optional()
          .describe("Registered read-only saved query ID (mutually exclusive with kind)"),
        saved_query_params: z
          .array(z.union([z.string(), z.number(), z.null()]))
          .optional()
          .describe("Optional positional parameters for a registered saved query"),
        kind: z
          .enum(["describe", "exact", "nearest", "bracket", "extremum", "difference"])
          .optional()
          .describe("Typed scientific evidence query kind"),
        series_id: z.string().optional().describe("Target series ID in the review store"),
        run_id: z.string().optional().describe("Optional run ID when selecting by series_name"),
        object_id: z.string().optional().describe("Optional object ID when selecting by series_name"),
        series_name: z.string().optional().describe("Series name when not specifying series_id"),
        compare_series_id: z
          .string()
          .optional()
          .describe("Series B ID for `difference` query (series A minus series B)"),
        epoch: z
          .union([z.string(), z.number()])
          .optional()
          .describe("Target epoch (ISO-8601 UTC or epoch ms) for exact/nearest/bracket/difference"),
        extremum: z
          .enum(["min", "max"])
          .optional()
          .describe("Extremum mode for `extremum` query"),
        decimal_places: z
          .number()
          .int()
          .min(0)
          .max(324)
          .optional()
          .describe("Exact decimal-place truncation without floating-point drift (0..324, default 6)"),
      },
    },
    async (args) =>
      runTool(async () => {
        const store = await ctx.getReviewStore();
        if (args.saved_query_id) {
          return store.runSavedQuery(args.saved_query_id, args.saved_query_params ?? []);
        }
        if (!args.kind) {
          throw new Error("sdn_review_query requires either `kind` or `saved_query_id`.");
        }
        return store.queryEvidence({
          kind: args.kind,
          seriesId: args.series_id,
          runId: args.run_id,
          objectId: args.object_id,
          seriesName: args.series_name,
          compareSeriesId: args.compare_series_id,
          epoch: args.epoch,
          extremum: args.extremum,
          decimalPlaces: args.decimal_places ?? 6,
        });
      }),
  );

  // 10. sdn_verify_study_replay
  server.registerTool(
    "sdn_verify_study_replay",
    {
      title: "Audit a content-bound Study Record",
      description:
        "Independently recompute study digests, persisted FlatBuffer shard digests, and evidence " +
        "query receipts for a Study Record, returning VERIFIED or TAMPERED with exact mismatch diagnostics.",
      inputSchema: {
        study_id: z.string().optional().describe("Persisted Study ID in the review store"),
        study_path: z.string().optional().describe("Path to a study JSON file on disk"),
        study_record: z
          .record(z.string(), z.unknown())
          .optional()
          .describe("Inline Study Record object to verify"),
      },
    },
    async ({ study_id, study_path, study_record }) =>
      runTool(async () => {
        const target = study_record ?? study_id ?? study_path;
        if (!target) {
          throw new Error("sdn_verify_study_replay requires study_id, study_path, or study_record.");
        }
        const store = await ctx.getReviewStore();
        return await store.verifyStudyReplay(target);
      }),
  );

  // 11. sdn_export_study_report
  server.registerTool(
    "sdn_export_study_report",
    {
      title: "Export Study Record Markdown report",
      description:
        "Export a deterministic Markdown scientific study report strictly citing stored evidence " +
        "receipt digests, forecast/nowcast status, data availability timestamps, non-claims, and artifact digests.",
      inputSchema: {
        study_id: z.string().optional().describe("Persisted Study ID in the review store"),
        study_path: z.string().optional().describe("Path to a study JSON file on disk"),
        study_record: z
          .record(z.string(), z.unknown())
          .optional()
          .describe("Inline Study Record object to export"),
      },
    },
    async ({ study_id, study_path, study_record }) =>
      runTool(async () => {
        const target = study_record ?? study_id ?? study_path;
        if (!target) {
          throw new Error("sdn_export_study_report requires study_id, study_path, or study_record.");
        }
        const store = await ctx.getReviewStore();
        return await store.exportStudyMarkdown(target);
      }),
  );

  return ctx;
}
