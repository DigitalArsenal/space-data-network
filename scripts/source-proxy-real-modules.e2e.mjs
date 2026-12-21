#!/usr/bin/env node
// Source route class node E2E with the REAL data_proxy modules (stack #2365): a scratch native SDN node built from
// this checkout serves NASA DSN Now, Skydex and FAA NOTAM through the data_proxy flows of space-data-network-modules
// main (data-proxy/dsn-now, data-proxy/skydex, data-proxy/faa-notam and their flows/<id>-proxy and flows/<id>-probe),
// live against eyes.nasa.gov, api.github.com, raw.githubusercontent.com, tfr.faa.gov and www.fly.faa.gov (public
// endpoints, no credentials; no GitHub token).
//
// The six flows are compiled here as that repository compiles its flows (`space-data-module flow compile
// <flow.json> --deps <deps.json> --out <dir>`, the SDK CLI), against its committed module dists. Each proxy flow is
// mounted at /api/v1/source/<id>/records; each probe flow runs as a flows.services timer under its own flow
// reference (a probe is a separate flow, egressing the folded $DSR on egress.source). The run asserts:
//   1. each source's $DSR at /api/v1/source/<id> (sdn-js SourceClient.getSource);
//   2. DSN $SEN: SourceClient.querySource GET answers a $QRP Page of RECORD_COUNT > 0 $SEN records; POST the same;
//   3. DSN $LKS and $GST, one GET each;
//   4. nothing stored but $DSR / $PNM / DPM: SQL counts on SEN, LKS, GST, ADF, AVL are 0, catalog growth only there;
//   5. no upstream request carried an If-None-Match / If-Modified-Since the module did not set (the node's URL
//      ledger, source-metrics.db fetch_events, read after the node stops; the TLS wire itself is not observable);
// and asserts the fan-in shapes (DSN $CAT: one round of 2 requests; Skydex and FAA NOTAM: chained plan_fetch rounds),
// and that each probe's egressed $DSR is kept for its bound source (flows.services[].source) and announced by a $PNM.
// FAA NOTAM (modules main >= f87094c7, faa-notam 0.1.1): the FAA's operations plan page is flaky upstream, so its
// records answer is Ok, or Partial with a MESSAGE naming www.fly.faa.gov/adv/adv_spt, and its $DSR OK, or DEGRADED
// with LAST_ERROR naming that page; whichever state came back is asserted and never retried (the TFRs are complete).
// Live upstream: one retry per query; an unreachable upstream is SKIP, not FAIL.
//
//   SDN_MODULES_DIR=<space-data-network-modules checkout> SDM_SDK_DIR=<space-data-module-sdk 0.18.1 checkout with
//   node_modules> [SDN_NODE_BINARY=<spacedatanetwork>] node scripts/source-proxy-real-modules.e2e.mjs [<work dir>]
import assert from "node:assert/strict";
import { execFileSync, spawn } from "node:child_process";
import { createHash } from "node:crypto";
import { copyFileSync, existsSync, mkdirSync, mkdtempSync, openSync, readdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { createRequire } from "node:module";
import net from "node:net";
import os from "node:os";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

const root = fileURLToPath(new URL("../", import.meta.url));
const explicitWork = process.argv[2];
const ownWork = !explicitWork;
const work = explicitWork || mkdtempSync(path.join(os.tmpdir(), "sdn-source-real-e2e-"));
const SDS_PIN = process.env.SDS_PIN || path.join(root, "sdn-js/node_modules/spacedatastandards.org");
const MODULES = process.env.SDN_MODULES_DIR;
const SDK = process.env.SDM_SDK_DIR;
const STREAM = "application/vnd.sdn.flatbuffers.stream";
const SOURCES = {
  "dsn-now": {
    proxy: "com.digitalarsenal.flows.dsn-now-proxy",
    probe: "com.digitalarsenal.flows.dsn-now-probe",
    module: "data-proxy/dsn-now",
    // The probe timer at 15 s (the flow's own 5 s is DSN Now's poll period; a short run needs a few ticks, not 30).
    intervals: { dsn_now_probe: "15s" },
    retrieval: "5s",
  },
  skydex: {
    proxy: "com.digitalarsenal.flows.skydex-proxy",
    probe: "com.digitalarsenal.flows.skydex-probe",
    module: "data-proxy/skydex",
    // The flow's own hourly timer; the boot-time first fire is the one probe this run needs (GitHub's unauthenticated
    // REST quota is 60 requests an hour).
    intervals: {},
    retrieval: "",
  },
  "faa-notam": {
    proxy: "com.digitalarsenal.flows.faa-notam-proxy",
    probe: "com.digitalarsenal.flows.faa-notam-probe",
    module: "data-proxy/faa-notam",
    // The flow's own 5 min timer; the boot-time first fire is the probe this run needs.
    intervals: {},
    retrieval: "",
  },
};
const UPSTREAM_HOSTS = /^https:\/\/(eyes\.nasa\.gov|api\.github\.com|raw\.githubusercontent\.com|tfr\.faa\.gov|www\.fly\.faa\.gov)\//;

const sha256 = (bytes) => createHash("sha256").update(bytes).digest("hex");
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
let failures = 0;
const check = (ok, what) => {
  if (!ok) failures += 1;
  console.log(`${ok ? "PASS" : "FAIL"} ${what}`);
  return ok;
};
const skip = (what) => console.log(`SKIP ${what}`);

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

if (!MODULES || !existsSync(path.join(MODULES, "flows/dsn-now-proxy.flow.json")) || !SDK || !existsSync(path.join(SDK, "bin/space-data-module.js"))) {
  console.error("usage: SDN_MODULES_DIR=<space-data-network-modules> SDM_SDK_DIR=<space-data-module-sdk with node_modules> node scripts/source-proxy-real-modules.e2e.mjs [<work dir>]");
  process.exit(2);
}

// ---- SDS bindings and the sdn-js client (bundled from its TypeScript source) ---------------------------------------
const req = createRequire(path.join(SDS_PIN, "package.json"));
const fb = await import(pathToFileURL(req.resolve("flatbuffers")).href);
const lib = async (p) => import(pathToFileURL(path.join(SDS_PIN, "lib/js", p)).href);
const { QRP, QRPT } = await lib("QRP/QRP.js");
const { qrpKind } = await lib("QRP/qrpKind.js");
const { qrpStatus } = await lib("QRP/qrpStatus.js");
const { dsrStatus } = await lib("DSR/dsrStatus.js");
const { qrpValueKind } = await lib("QRP/qrpValueKind.js");
const { CAT } = await lib("CAT/CAT.js");
const { ADF } = await lib("ADF/ADF.js");

if (!ownWork) rmSync(work, { recursive: true, force: true });
mkdirSync(path.join(work, "kubo"), { recursive: true });

const esbuild = await import(pathToFileURL(createRequire(path.join(root, "sdn-js/package.json")).resolve("esbuild")).href);
const clientBundle = path.join(work, "sdn-js-sources.mjs");
await esbuild.build({
  stdin: {
    contents: 'export * from "./src/transport/sources.ts"; export { HttpTransport } from "./src/transport/http.ts";',
    resolveDir: path.join(root, "sdn-js"),
    loader: "ts",
  },
  absWorkingDir: path.join(root, "sdn-js"),
  bundle: true,
  format: "esm",
  platform: "node",
  outfile: clientBundle,
  logLevel: "error",
});
const client = await import(pathToFileURL(clientBundle).href);

const u32 = (bytes, at) => new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength).getUint32(at, true);
function frames(body) {
  const out = [];
  for (let at = 0; at + 4 <= body.length; ) {
    const n = u32(body, at);
    out.push(body.subarray(at + 4, at + 4 + n));
    at += 4 + n;
  }
  return out;
}
const same = (a, b) => Buffer.compare(Buffer.from(a), Buffer.from(b)) === 0;
const ident = (root) => (root?.length >= 8 ? Buffer.from(root.subarray(4, 8)).toString("latin1") : "");
const git = (dir, ...args) => execFileSync("git", ["-C", dir, ...args], { encoding: "utf8" }).trim();

// ---- compile the six flows as space-data-network-modules does ----------------------------------------------------
const modulesHead = (() => {
  try {
    return git(MODULES, "rev-parse", "--short=9", "HEAD");
  } catch {
    return "(not a git checkout)";
  }
})();
const sdkVersion = JSON.parse(readFileSync(path.join(SDK, "package.json"), "utf8")).version;
const depsPath = path.join(work, "deps.json");
writeFileSync(
  depsPath,
  JSON.stringify(
    {
      "com.digitalarsenal.data-proxy.dsn-now": path.join(MODULES, "data-proxy/dsn-now"),
      "com.digitalarsenal.data-proxy.skydex": path.join(MODULES, "data-proxy/skydex"),
      "com.digitalarsenal.data-proxy.faa-notam": path.join(MODULES, "data-proxy/faa-notam"),
      "com.digitalarsenal.hostcap.http-request": path.join(MODULES, "hostcap/http-request"),
      "com.digitalarsenal.foundation.http-respond": path.join(MODULES, "foundation/http-respond"),
    },
    null,
    1,
  ),
);
const compiled = {};
for (const [id, source] of Object.entries(SOURCES)) {
  for (const kind of ["proxy", "probe"]) {
    const name = `${id}-${kind}`;
    const out = path.join(work, "compiled", name);
    execFileSync(process.execPath, [path.join(SDK, "bin/space-data-module.js"), "flow", "compile", path.join(MODULES, "flows", `${name}.flow.json`), "--deps", depsPath, "--out", out], {
      cwd: MODULES,
      stdio: ["ignore", "ignore", "inherit"],
    });
    const artifact = JSON.parse(readFileSync(path.join(out, "artifact.json"), "utf8"));
    compiled[name] = { out, program: source[kind], capabilities: artifact.capabilities ?? [], wasm: readFileSync(path.join(out, "runtime.wasm")) };
  }
  const moduleWasm = readFileSync(path.join(MODULES, source.module, "dist/isomorphic/module.wasm"));
  source.moduleSha = sha256(moduleWasm).slice(0, 16);
}
check(
  Object.values(compiled).every((c) => c.wasm.length > 0 && c.capabilities.every((cap) => ["http", "timers", "clock", "storage_write"].includes(cap))),
  `compiled ${Object.keys(compiled).join(", ")} with space-data-module ${sdkVersion} flow compile against space-data-network-modules ${modulesHead} ` +
    `(module.wasm dsn-now ${SOURCES["dsn-now"].moduleSha}, skydex ${SOURCES.skydex.moduleSha}, faa-notam ${SOURCES["faa-notam"].moduleSha}): ` +
    Object.entries(compiled).map(([n, c]) => `${n} ${c.wasm.length} B [${c.capabilities}]`).join(", "),
);

// ---- node config, installed flows, capability approvals -----------------------------------------------------------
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
const port = { tcp: await freePort(), ws: await freePort(), admin: await freePort(), lane: await freePort(), kubo: await freePort(), gateway: await freePort() };

const approvals = [];
for (const c of Object.values(compiled)) {
  const dir = path.join(work, "flows", c.program);
  mkdirSync(dir, { recursive: true });
  for (const file of ["runtime.wasm", "flow.json", "artifact.json"]) copyFileSync(path.join(c.out, file), path.join(dir, file));
  for (const capability of c.capabilities) {
    approvals.push({
      module_hash: sha256(c.wasm),
      capability,
      plugin_id: c.program,
      approved_at: new Date().toISOString(),
      approved_by: "source-proxy-real-modules.e2e",
      note: "stack #2365 E2E, space-data-network-modules data_proxy flow",
    });
  }
}
const policyPath = path.join(work, "capability-policy.json");
writeFileSync(policyPath, JSON.stringify({ version: 1, approvals }, null, 1));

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
  flows: {
    enabled: true,
    storage_path: path.join(work, "flows"),
    first_fire_when_due: true,
    mounts: Object.entries(SOURCES).map(([id, s]) => ({ path: `/api/v1/source/${id}/records`, flow: s.proxy, pool: 1 })),
    services: Object.entries(SOURCES).map(([id, s]) => ({
      flow: s.probe,
      source: id,
      ...(Object.keys(s.intervals).length ? { intervals: s.intervals } : {}),
      ...(s.retrieval ? { retrieval_interval: s.retrieval } : {}),
    })),
  },
  update: { enabled: false },
};
writeFileSync(path.join(work, "config.json"), JSON.stringify(config, null, 1));
const logPath = path.join(work, "sdn.log");
const log = openSync(logPath, "a");
const env = { ...process.env, SDN_MODULE_CAPABILITY_POLICY_PATH: policyPath };
// The flows link the modules' test-signed dists: keep the node's module signature policy report-only. No GitHub
// token reaches the node (the Skydex probes run unauthenticated).
delete env.SDN_MODULE_SIGNATURE_ENFORCE;
for (const k of Object.keys(env)) if (/^(GITHUB_TOKEN|GH_TOKEN|GH_ENTERPRISE_TOKEN|GITHUB_PAT)$/i.test(k)) delete env[k];
const child = spawn(nodeBinary, ["daemon", "--allow-multi-daemon", "--config", path.join(work, "config.json")], {
  cwd: work,
  env,
  stdio: ["ignore", log, log],
});
async function stopNode() {
  if (child.exitCode !== null) return;
  child.kill("SIGTERM");
  for (let i = 0; i < 40 && child.exitCode === null; i += 1) await sleep(250);
  if (child.exitCode === null) child.kill("SIGKILL");
  for (let i = 0; i < 40 && child.exitCode === null; i += 1) await sleep(250);
}
const admin = `http://127.0.0.1:${port.admin}`;

// An anonymous read as from off the host: a request that crossed a proxy (X-Forwarded-For) is never the loopback
// console (auth requestCrossedAProxy), so it gets exactly what a browser on another origin gets. Loopback trust hid a
// misplaced records route once. The control: the same hop on an admin-only route is refused.
const FORWARDED_FOR = "203.0.113.9";
async function anonymousRead(pathname) {
  const r = await fetch(`${admin}${pathname}`, { headers: { Origin: "https://spaceaware.io", Accept: STREAM, "X-Forwarded-For": FORWARDED_FOR } });
  const body = new Uint8Array(await r.arrayBuffer());
  return { status: r.status, acao: r.headers.get("access-control-allow-origin"), vary: r.headers.get("vary") || "", setCookie: r.headers.getSetCookie().length, body };
}
const anonymousOk = (a) => a.status === 200 && a.acao === "*" && !/\borigin\b/i.test(a.vary) && a.setCookie === 0;
const describeAnonymous = (a) => (a.skipped ? a.skipped : `HTTP ${a.status}, ACAO ${a.acao}, Vary "${a.vary}", Set-Cookie ${a.setCookie}` + (a.status !== 200 ? ` (${new TextDecoder().decode(a.body.subarray(0, 160))})` : ""));

const nodeLog = () => readFileSync(logPath, "utf8");

async function fetchBytes(pathname, init = {}) {
  const response = await fetch(`${admin}${pathname}`, init);
  return { status: response.status, headers: response.headers, body: new Uint8Array(await response.arrayBuffer()) };
}
function qrpBytes(request) {
  const b = new fb.Builder(256);
  b.finishSizePrefixed(Object.assign(new QRPT(), request).pack(b), "$QRP");
  return b.asUint8Array();
}
async function sql(text) {
  const answer = await fetchBytes("/api/v1/query", {
    method: "POST",
    headers: { "Content-Type": STREAM },
    body: qrpBytes({ KIND: qrpKind.Request, SQL: text, MAX_ROWS: 1000n, MAX_BYTES: 16777216n }),
  });
  const raw = answer.body;
  const page = QRP.getRootAsQRP(new fb.ByteBuffer(raw.subarray(4, 4 + u32(raw, 0)))).unpack();
  if (answer.status !== 200 || page.ERROR_CODE) throw new Error(`${text}: HTTP ${answer.status} ${page.ERROR_CODE} ${page.MESSAGE}`);
  const cell = (v) => (v.KIND === qrpValueKind.Int ? Number(v.INT_VALUE) : v.KIND === qrpValueKind.Float ? v.FLOAT_VALUE : v.KIND === qrpValueKind.Text ? v.TEXT_VALUE : null);
  return (page.ROWS || []).map((row) => row.CELLS.map(cell));
}
async function poll(what, fn, timeoutMs, everyMs = 500) {
  const t0 = Date.now();
  for (;;) {
    const value = await fn();
    if (value) return value;
    if (child.exitCode !== null) throw new Error(`node exited (${child.exitCode}) while waiting for ${what}; see ${logPath}`);
    if (Date.now() - t0 > timeoutMs) throw new Error(`timed out after ${timeoutMs} ms waiting for ${what}`);
    await sleep(everyMs);
  }
}
async function schemaCounts() {
  const catalog = await poll("a fresh /api/v1/catalog", async () => {
    const answer = await fetch(`${admin}/api/v1/catalog`).then((r) => r.json());
    return answer.catalog_cached ? null : answer;
  }, 40_000, 2000);
  return Object.fromEntries(catalog.schemas.map((s) => [s.name, s.record_count]));
}

let sources = null;
// One live query, retried once on an upstream failure; an upstream that stays unreachable is SKIP.
const upstreamTrouble = (e) => e?.code === "upstream-failed" || e?.status === 502 || e?.status === 504 || /fetch failed|ECONN|ETIMEDOUT|ENOTFOUND/i.test(String(e?.message));
async function live(fn) {
  try {
    return { value: await fn() };
  } catch (first) {
    if (!upstreamTrouble(first)) return { error: first };
    await sleep(3000);
    try {
      return { value: await fn(), retried: first };
    } catch (second) {
      return { error: second, unreachable: upstreamTrouble(second) };
    }
  }
}
// faa-notam 0.1.1 names the FAA's operations plan page when it answered without the plan.
const planMissing = (message) => /^https:\/\/www\.fly\.faa\.gov\/adv\/adv_spt [^;]*$/.test(message || "");
const describeError = (e) => `${e?.name || "Error"} ${e?.status ?? ""} ${e?.code ?? ""} "${String(e?.message).slice(0, 200)}"`.replace(/\s+/g, " ");
const describePage = (r) =>
  `HTTP ${r.status}, $QRP Page SCHEMA_NAME ${r.page?.SCHEMA_NAME} RECORD_COUNT ${r.page?.RECORD_COUNT} (${[...new Set(r.records.map(ident))].join(",")}), ` +
  `ETag ${(r.etag || "").slice(0, 14)}…, Cache-Control "${r.cacheControl}"`;

// A records query outside the client (its decoder throws on anything but a $QRP answer): what actually came back.
async function rawQuery(id, request) {
  const answer = await fetchBytes(`/api/v1/source/${id}/records?${client.sourceRecordsQuery(request)}`);
  const parts = answer.body.length >= 8 ? frames(answer.body) : [];
  const head = parts[0] && ident(parts[0]) === "$QRP" ? QRP.getRootAsQRP(new fb.ByteBuffer(parts[0])).unpack() : null;
  const text = head ? "" : new TextDecoder().decode(answer.body.subarray(0, 240)).replace(/\s+/g, " ").trim();
  // What the records say: a $CAT's id and the name config.xml gave it, an $ADF's finding id.
  const records = parts.slice(1).map((r) => {
    const bb = new fb.ByteBuffer(r);
    if (ident(r) === "$CAT") return `${CAT.getRootAsCAT(bb).CATALOG_OBJECT_ID()}:${CAT.getRootAsCAT(bb).CATALOG_SHORT_NAME()}`;
    if (ident(r) === "$ADF") return `${ADF.getRootAsADF(bb).ID()}`;
    return ident(r);
  });
  return { status: answer.status, contentType: answer.headers.get("content-type"), head, frames: parts.length, text, records };
}
const describeRaw = (r) =>
  `HTTP ${r.status} (${r.contentType}), ` +
  (r.head
    ? `$QRP KIND ${qrpKind[r.head.KIND]} STATUS ${qrpStatus[r.head.STATUS]} ERROR_CODE "${r.head.ERROR_CODE || ""}" RECORD_COUNT ${r.head.RECORD_COUNT}, ${r.frames - 1} record frame(s)` +
      `${r.records.length ? ` [${r.records.join(", ")}]` : ""}${r.head.MESSAGE ? `, MESSAGE "${r.head.MESSAGE.slice(0, 200)}"` : ""}`
    : `no $QRP frame: "${r.text}"`);

let failed = null;
const ledger = [];
try {
  await poll("/api/node/info", async () => (await fetch(`${admin}/api/node/info`).catch(() => null))?.ok, 240_000);
  const { publisher_key: publisherKey } = await fetch(`${admin}/api/v1/id`).then((r) => r.json());
  assert.ok(publisherKey, "GET /api/v1/id missing publisher_key");
  sources = new client.SourceClient(new client.HttpTransport(admin), { publisherKey });
  // The records routes answer once the store's engine is warm (503 before): probed with a request each module
  // refuses before planning any upstream request (an unknown parameter).
  for (const id of Object.keys(SOURCES)) {
    await poll(`the ${id} records route`, async () => (await fetchBytes(`/api/v1/source/${id}/records?probe=1`)).status !== 503, 120_000);
  }
  await poll("the boot-time $ICN connector row", async () => /Connector lane: persisted/.test(nodeLog()), 30_000).catch(() => {});
  const before = await schemaCounts();

  // 2. DSN $SEN, GET then POST (sdn-js SourceClient). The page ETAG is the records' SHA-256, so a GET and a POST of
  // one dsn.xml snapshot carry the same ETAG and the same bytes; a snapshot that turned over between them is retried.
  const senRequest = { SCHEMA_NAME: "SEN", LIMIT: 5 };
  let senPair = null;
  for (let attempt = 0; attempt < 3; attempt += 1) {
    const viaGet = await live(() => sources.querySource("dsn-now", senRequest));
    const viaPost = viaGet.value ? await live(() => sources.querySource("dsn-now", senRequest, { method: "POST" })) : null;
    senPair = { viaGet, viaPost };
    if (!viaGet.value || !viaPost?.value || viaGet.value.etag === viaPost.value.etag) break;
  }
  const { viaGet, viaPost } = senPair;
  if (viaGet.unreachable || viaPost?.unreachable) {
    skip(`DSN $SEN: eyes.nasa.gov unreachable (${describeError(viaGet.error || viaPost.error)})`);
  } else {
    const g = viaGet.value;
    check(g?.page?.KIND === qrpKind.Page && g.page.RECORD_COUNT > 0 && g.records.length === g.page.RECORD_COUNT && g.records.every((r) => ident(r) === "$SEN"),
      `querySource("dsn-now", {SCHEMA_NAME:"SEN", LIMIT:5}) GET ?${client.sourceRecordsQuery(senRequest)}: ` +
        (g ? describePage(g) : describeError(viaGet.error)) + (viaGet.retried ? ` (after one retry: ${describeError(viaGet.retried)})` : ""));
    check(/^public, max-age=\d+, stale-while-revalidate=\d+, stale-if-error=86400$/.test(g?.cacheControl || ""),
      `records answer Cache-Control "${g?.cacheControl}": the node's default from the source's $DSR (REFRESH_CADENCE_S, else 300 s); the module sets none`);
    const p = viaPost?.value;
    check(p?.page?.KIND === qrpKind.Page && p.page.RECORD_COUNT === g?.page?.RECORD_COUNT && p.etag === g?.etag && p.records.every((r, i) => same(r, g.records[i])),
      `querySource("dsn-now", ..., {method:"POST"}): ` + (p ? `${describePage(p)}; the same ${p.records.length} records byte for byte as the GET` : describeError(viaPost?.error)));
  }

  // 3. DSN $LKS and $GST, one GET each.
  for (const code of ["LKS", "GST"]) {
    const request = { SCHEMA_NAME: code, LIMIT: 5 };
    const r = await live(() => sources.querySource("dsn-now", request));
    if (r.unreachable) {
      skip(`DSN $${code}: eyes.nasa.gov unreachable (${describeError(r.error)})`);
      continue;
    }
    check(r.value?.page?.KIND === qrpKind.Page && r.value.page.RECORD_COUNT > 0 && r.value.records.length === r.value.page.RECORD_COUNT && r.value.records.every((x) => ident(x) === `$${code}`),
      `querySource("dsn-now", {SCHEMA_NAME:"${code}", LIMIT:5}) GET: ` + (r.value ? describePage(r.value) : describeError(r.error)) + (r.retried ? " (after one retry)" : ""));
  }

  // Fan-in: DSN $CAT joins dsn.xml and config.xml in one translate (one round of 2 requests); Skydex records chain
  // plan_request -> fetch -> plan_fetch -> the page's files -> one translate (two rounds). The compiled flow runtime
  // delivers each round's responses to the next method together.
  for (const [id, request, why] of [
    ["dsn-now", { SCHEMA_NAME: "CAT", LIMIT: 5 }, "DSN $CAT (dsn.xml + config.xml joined in one translate)"],
    ["skydex", { SCHEMA_NAME: "ADF", LIMIT: 2 }, "Skydex $ADF (plan_request -> fetch -> plan_fetch -> fetches -> one translate)"],
    ["faa-notam", { SCHEMA_NAME: "AVL", LIMIT: 5 }, "FAA NOTAM $AVL (TFR list -> plan_fetch -> XNOTAM files + operations plan -> one translate)"],
  ]) {
    let r = await rawQuery(id, request);
    if (r.status === 502 || r.status === 504) {
      await sleep(3000);
      r = await rawQuery(id, request);
    }
    const works = r.status === 200 && r.head?.KIND === qrpKind.Page && r.head.RECORD_COUNT > 0 && r.frames - 1 === r.head.RECORD_COUNT;
    if (r.status === 502 || r.status === 504) skip(`${why}: upstream unreachable (${describeRaw(r)})`);
    else check(works, `${why}: GET ?${client.sourceRecordsQuery(request)} -> ${describeRaw(r)}`);
    // faa-notam 0.1.1: the FAA's operations plan page is flaky upstream. Without the plan the page is Partial and its
    // MESSAGE names that page; the TFRs are complete either way. Whichever state came back is asserted, never retried.
    if (id === "faa-notam" && r.head) {
      const named = r.head.STATUS === qrpStatus.Partial && planMissing(r.head.MESSAGE);
      check(r.head.STATUS === qrpStatus.Ok || named,
        `faa-notam records state: ${named ? `Partial, the operations plan named as missing ("${r.head.MESSAGE}")` : `${qrpStatus[r.head.STATUS]}${r.head.MESSAGE ? ` ("${r.head.MESSAGE}")` : ""}`}`);
    }
  }

  // 1. Each source's $DSR, from its probe service. The probes egress the folded $DSR on egress.source.
  for (const [id, s] of Object.entries(SOURCES)) {
    // A scheduled run logs "cron <trigger> end status=..."; the boot-time first fire "first-fire trigger ... completed".
    const ran = () => nodeLog().split("\n").filter((line) => line.includes(s.probe) && /cron .* end status=|first-fire trigger .* (completed|failed)/.test(line));
    await poll(`a ${s.probe} run`, async () => ran().length > 0, 90_000).catch(() => {});
    let dsr = null;
    let error = null;
    try {
      dsr = await poll(`/api/v1/source/${id}`, async () => (await sources.getSource(id)) || null, 45_000, 1500);
    } catch (e) {
      error = e;
    }
    const d = dsr?.sources?.[0]?.dsr;
    const runs = ran().map((line) => line.replace(/^.*?((cron|first-fire) )/, "$1").trim());
    // The probe egresses its folded $DSR on egress.source; the node keeps it for the service's bound source.
    // faa-notam: OK, or DEGRADED with LAST_ERROR naming the operations plan page (flaky upstream; the TFRs are complete).
    const state = id !== "faa-notam" || d?.STATUS === dsrStatus.OK || (d?.STATUS === dsrStatus.DEGRADED && planMissing(d.LAST_ERROR));
    check(d?.SOURCE_ID === id && (d.SERVED_TYPES?.length ?? 0) > 0 && state,
      `getSource("${id}"): ` +
        (d
          ? `$DSR SOURCE_ID ${d.SOURCE_ID} NAME "${d.NAME}" REVISION ${d.REVISION} STATUS ${dsrStatus[d.STATUS]}${d.LAST_ERROR ? ` LAST_ERROR "${d.LAST_ERROR}"` : ""} SERVED_TYPES [${d.SERVED_TYPES?.map((t) => `${t.SCHEMA_CODE}:${t.RECORD_COUNT}`)}] ETag ${(dsr.etag || "").slice(0, 14)}…`
          : `no $DSR (${error ? error.message : "null"}); ${s.probe} runs: ${runs.length ? runs.slice(-2).join(" | ") : "none in the node log"}`));
  }

  // Control: the same hop on an admin-only route is refused, so the anonymous reads below are truly anonymous.
  {
    const r = await fetch(`${admin}/api/accounts`, { headers: { "X-Forwarded-For": FORWARDED_FOR } });
    check(r.status === 401 || r.status === 403, `control: GET /api/accounts via X-Forwarded-For ${FORWARDED_FOR}: HTTP ${r.status} (refused, not the loopback console)`);
  }
  // 1a. Anonymous, from off the host: each real records route and each $DSR read, as a browser on another origin.
  for (const [id, request] of [["dsn-now", { SCHEMA_NAME: "SEN", LIMIT: 2 }], ["skydex", { SCHEMA_NAME: "ADF", LIMIT: 1 }], ["faa-notam", { SCHEMA_NAME: "AVL", LIMIT: 1 }]]) {
    for (const pathname of [`/api/v1/source/${id}/records?${client.sourceRecordsQuery(request)}`, `/api/v1/source/${id}`]) {
      let a = await anonymousRead(pathname);
      if (!a.skipped && (a.status === 502 || a.status === 504)) {
        await sleep(3000);
        a = await anonymousRead(pathname);
      }
      if (a.skipped) skip(`anonymous GET ${pathname}: ${a.skipped}`);
      else if (a.status === 502 || a.status === 504) skip(`anonymous GET ${pathname}: upstream unreachable (${describeAnonymous(a)})`);
      else check(anonymousOk(a), `anonymous GET ${pathname} via X-Forwarded-For ${FORWARDED_FOR} (not the loopback console, no session): ${describeAnonymous(a)}`);
    }
  }

  // 1b. Each kept $DSR is one row per source, announced by a signed $PNM.
  const dsrRows = {};
  for (const id of Object.keys(SOURCES)) dsrRows[id] = (await sql(`SELECT COUNT(*) FROM DSR WHERE SOURCE_ID = '${id}'`))[0][0];
  const pnm = await poll("a $PNM for the kept $DSR set", async () => {
    const n = (await sql("SELECT COUNT(*) FROM PNM"))[0][0];
    return n > 0 ? n : null;
  }, 60_000).catch(async () => (await sql("SELECT COUNT(*) FROM PNM"))[0][0]);
  check(Object.values(dsrRows).every((n) => n === 1) && pnm > 0,
    `$DSR rows per source ${JSON.stringify(dsrRows)}; ${pnm} $PNM row(s) announce the $DSR set`);

  // 4. Nothing the proxies served landed in record storage.
  const counts = {};
  for (const table of ["SEN", "LKS", "GST", "ADF", "AVL"]) {
    try {
      counts[table] = (await sql(`SELECT COUNT(*) FROM ${table}`))[0][0];
    } catch (e) {
      counts[table] = /no such table/i.test(e.message) ? 0 : `error: ${e.message}`;
    }
  }
  const after = await schemaCounts();
  const grew = Object.keys(after).filter((schema) => (after[schema] || 0) > (before[schema] || 0));
  check(Object.values(counts).every((n) => n === 0) && grew.every((schema) => /^(DSR|PNM|DPM)\.fbs$/.test(schema)),
    `SQL counts ${JSON.stringify(counts)}; stored records grew only in [${grew.join(", ")}] (before ${JSON.stringify(before)}, after ${JSON.stringify(after)})`);

  if (failures) throw new Error(`${failures} check(s) failed`);
} catch (error) {
  failed = error;
} finally {
  await stopNode();
  // 5. The URL ledger (source-metrics.db fetch_events), read once the node has stopped.
  try {
    const db = execFileSync("find", [work, "-name", "source-metrics.db"], { encoding: "utf8" }).trim().split("\n")[0];
    const rows = execFileSync("sqlite3", ["-readonly", "-separator", "\t", db, "SELECT url, last_status, fetch_count, last_etag, last_modified FROM fetch_events ORDER BY url"], { encoding: "utf8" })
      .trim()
      .split("\n")
      .filter(Boolean)
      .map((line) => {
        const [url, status, count, etag, lastModified] = line.split("\t");
        return { url, status: Number(status), count: Number(count), etag, lastModified };
      })
      .filter((row) => UPSTREAM_HOSTS.test(row.url));
    ledger.push(...rows);
  } catch (e) {
    ledger.push({ error: e.message });
  }
}

if (ledger[0]?.error) {
  console.log(`UNVERIFIED upstream validators: the URL ledger could not be read (${ledger[0].error})`);
} else {
  const notModified = ledger.filter((r) => r.status === 304);
  const booked = ledger.filter((r) => r.etag || r.lastModified);
  if (!check(notModified.length === 0 && ledger.length > 0,
    `no upstream answered 304 to a request the module did not make conditional: ${ledger.length} upstream URLs in the node's URL ledger, ` +
      `${ledger.reduce((n, r) => n + r.count, 0)} fetches, statuses [${[...new Set(ledger.map((r) => r.status))]}]` +
      (notModified.length ? `; 304 from ${notModified.map((r) => r.url).join(", ")}` : ""))) {
    failed ??= new Error("an upstream answered 304");
  }
  console.log(
    `UNVERIFIED the request headers on the TLS wire (no upstream override; not observable from the node). Ledger: validators booked for ` +
      `${booked.length} of ${ledger.length} URLs${booked.length ? ` (${booked.map((r) => `${r.url.replace(/^https:\/\//, "")} ETag ${r.etag || "-"} LM ${r.lastModified || "-"}`).slice(0, 4).join("; ")})` : ""}; ` +
      `a booked validator is presented only on a GET carrying neither If-None-Match nor If-Modified-Since, and every dsn-now and skydex request sets If-Modified-Since itself`,
  );
}
if (failed) {
  console.error(`SOURCE-PROXY-REAL-MODULES-E2E FAIL: ${failed.message} (node log: ${logPath})`);
} else {
  console.log("SOURCE-PROXY-REAL-MODULES-E2E PASS: the dsn-now, skydex and faa-notam data_proxy flows serve live records by pass-through and keep only their $DSR");
  if (ownWork) rmSync(work, { recursive: true, force: true });
}
process.exit(failed ? 1 : 0);
