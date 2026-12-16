#!/usr/bin/env node
// Source route class node E2E (stack #2365): a scratch native SDN node built from this checkout serves an external
// source through a data_proxy flow and stores only that source's one $DSR, never its records.
//
// The test guest (sdn-server/internal/sources/testdata/source-proxy-guest, built artifacts committed) is mounted at
// /api/v1/source/test-proxy/records and run as a flows.services timer with the same flow reference; a variant that
// also declares storage_ingest is mounted at /api/v1/source/bad/records. A local fake upstream serves three $OMM
// records built with the pinned SDS JS bindings, and "<revision>[ <record count>]". The records route is opened to anonymous
// callers by the flow bundle's own api.routes[].anonymous declarations (no admin.public_paths entry). The guest decodes
// every request with the SDK's own sdm::proxy::queryFromHttp (the data_proxy request grammar of space-data-module-sdk
// docs/data-proxy.md: $QRP IDL names SCHEMA_NAME, FROM_EPOCH_MS, TO_EPOCH_MS, LIMIT, CURSOR, FILTERS). The run proves:
//   0. sdn-js sourceRecordsQuery is byte for byte the pinned SDK's encodeProxyQuery (space-data-module-sdk/proxy, from
//      SDM_PROXY_JS or `npm pack` at the sdn-js pin into the work dir) over requests with epochs, a
//      cursor, UTF-8 and FILTERS (In included);
//   1. GET records (sdn-js sourceRecordsQuery, SCHEMA_NAME=OMM&LIMIT=3): the $QRP page header plus the upstream records
//      byte for byte, the module's Cache-Control and the upstream ETag, and the source route class headers (ACAO *, no
//      Set-Cookie, no Vary: Origin). Every records answer, refusals included, ends in a $SSG stream signature (SDS
//      1.341.0) that the node's publisher key (GET /api/v1/id) verifies for exactly the request-target sent (stack #2414);
//   2. POST of the equivalent $QRP request (sdn-js encodeSourceRecordsRequest): signed for its own target, over the
//      same bytes as the GET;
//   3. a malformed GET (?bogus=1): 400 with one $QRP Error frame "invalid-query"; the retired lowercase grammar is
//      invalid-query too, a FILTERS request this source cannot select on is unsupported-filter, another schema not-found;
//   4. no record landed: the OMM table is empty, and no table but DSR / PNM / DPM gained rows;
//   5. the $DSR at /api/v1/source/test-proxy (cacheable, strong ETag, 304), in /api/v1/source and the catalog; its
//      REFRESH_CADENCE_S is the cadence the node runs the probe at (TimerTick INTERVAL_MS, SDK 0.20.0), not the
//      guest's own: 1 s, from flows.services[].intervals;
//   6. the first $DSR after boot is announced; a changed upstream revision supersedes it (one left) and is announced
//      by one more $PNM. Every probe stamps LAST_CHECKED_AT_MS, like the real proxies (stack #2426): 60 probes of an
//      unchanged upstream add no $PNM and leave the stored $DSR as it was, while /api/v1/source/test-proxy serves
//      the latest probe's check time; a changed record count is announced by exactly one more $PNM;
//   7. the storage_ingest variant is refused at load because it is a data_proxy, not for a missing approval;
//   8. the node injects no conditional header into a data_proxy's upstream GETs (its URL ledger is for ingest), though
//      the fake upstream sends ETags and answers a matching If-None-Match with a bodiless 304;
//   9. after a restart the first $DSR write supersedes the one held from the last run (one left) and is announced;
//  10. the stream signature through a caching edge (a loopback CDN) in front of the node (stack #2414). sdn-js
//      SourceClient, given the node's publisher key, verifies a page. The edge's cached replay of it 1.5 s later still
//      verifies, with the node's original signing time. One flipped record byte, a stripped trailer and the page cached
//      for another request-target are refused. Verification is opt-in during the rollout: a SourceClient given no key
//      reads the same 3 records, unverified, both from this signed node (its trailer dropped) and from the edge with the
//      trailer stripped, which is byte for byte an unsigned node's answer; a signed error answer still throws its
//      SourceQueryError. A conditional GET matching the page ETag is a 304: no body, so no trailer, and sdn-js reads it
//      as not modified. The signature's cross-protocol separation is cmd/stream-signature-e2e.
//
// Standalone (builds the node from this checkout when SDN_NODE_BINARY is unset):
//   node scripts/source-proxy-node.e2e.mjs
// Explicit binary, SDK proxy encoder and work dir:
//   SDN_NODE_BINARY=<spacedatanetwork> SDM_PROXY_JS=<pinned space-data-module-sdk>/src/proxy/index.js \
//     node scripts/source-proxy-node.e2e.mjs /tmp/source-proxy-e2e/work
import assert from "node:assert/strict";
import { execFileSync, spawn } from "node:child_process";
import { createHash } from "node:crypto";
import { copyFileSync, existsSync, mkdirSync, mkdtempSync, openSync, readdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import http from "node:http";
import { createRequire } from "node:module";
import net from "node:net";
import os from "node:os";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

const root = fileURLToPath(new URL("../", import.meta.url));
const explicitWork = process.argv[2];
const ownWork = !explicitWork;
const work = explicitWork || mkdtempSync(path.join(os.tmpdir(), "sdn-source-proxy-e2e-"));
const SDS_PIN = process.env.SDS_PIN || path.join(root, "sdn-js/node_modules/spacedatastandards.org");
const GUEST = path.join(root, "sdn-server/internal/sources/testdata/source-proxy-guest");
const PROGRAM = "com.digitalarsenal.tests.flows.source-proxy";
const PROGRAM_INGEST = "com.digitalarsenal.tests.flows.source-proxy-ingest";
const RECORDS = "/api/v1/source/test-proxy/records";
const BAD_RECORDS = "/api/v1/source/bad/records";
const PAGE_CACHE = "public, max-age=60, stale-while-revalidate=60, stale-if-error=86400";
// The $DSR states the node's cadence (the refresh timer, 1 s; its retrieval window is shorter): REFRESH_CADENCE_S 1.
const DSR_CACHE = "public, max-age=1, stale-while-revalidate=1, stale-if-error=86400";
const STREAM = "application/vnd.sdn.flatbuffers.stream";
const TICK = "1s";
const SDK_VERSION = JSON.parse(readFileSync(path.join(root, "sdn-js/package.json"), "utf8"))
  .dependencies["space-data-module-sdk"];
assert.match(SDK_VERSION, /^\d+\.\d+\.\d+$/, "sdn-js must pin an exact SDK release");

const sha256 = (bytes) => createHash("sha256").update(bytes).digest("hex");
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
let failures = 0;
const check = (ok, what) => {
  if (!ok) failures += 1;
  console.log(`${ok ? "PASS" : "FAIL"} ${what}`);
  return ok;
};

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

// ---- the pinned SDS bindings and the sdn-js client (bundled from its TypeScript source) -------------------------------
const req = createRequire(path.join(SDS_PIN, "package.json"));
const fb = await import(pathToFileURL(req.resolve("flatbuffers")).href);
const lib = async (p) => import(pathToFileURL(path.join(SDS_PIN, "lib/js", p)).href);
const sdsVersion = JSON.parse(readFileSync(path.join(SDS_PIN, "package.json"), "utf8")).version.split("+")[0];
const { OMM, OMMT } = await lib("OMM/OMM.js");
const { QRP, QRPT } = await lib("QRP/QRP.js");
const { qrpKind } = await lib("QRP/qrpKind.js");
const { qrpValueKind } = await lib("QRP/qrpValueKind.js");
const { DSR } = await lib("DSR/DSR.js");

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

// The SDK's canonical encoder of the data_proxy request grammar (space-data-module-sdk/proxy, src/proxy/index.js; it
// imports nothing): SDM_PROXY_JS, or the published SDK_VERSION package packed into the work dir.
function sdkProxyModulePath() {
  if (process.env.SDM_PROXY_JS) {
    assert(existsSync(process.env.SDM_PROXY_JS), `SDM_PROXY_JS missing: ${process.env.SDM_PROXY_JS}`);
    return { file: path.resolve(process.env.SDM_PROXY_JS), from: "SDM_PROXY_JS" };
  }
  const packDir = path.join(work, "sdk-pack");
  mkdirSync(packDir, { recursive: true });
  const tarball = execFileSync("npm", ["pack", `space-data-module-sdk@${SDK_VERSION}`, "--pack-destination", packDir, "--silent"], {
    cwd: packDir,
    encoding: "utf8",
  }).trim().split("\n").pop();
  execFileSync("tar", ["-xzf", path.join(packDir, tarball), "-C", packDir, "package/package.json", "package/src/proxy/index.js"]);
  const version = JSON.parse(readFileSync(path.join(packDir, "package/package.json"), "utf8")).version;
  assert.equal(version, SDK_VERSION, `npm pack gave space-data-module-sdk ${version}`);
  return { file: path.join(packDir, "package/src/proxy/index.js"), from: `npm pack space-data-module-sdk@${version}` };
}
const sdkProxy = sdkProxyModulePath();
const { encodeProxyQuery } = await import(pathToFileURL(sdkProxy.file).href);

const u32 = (bytes, at) => new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength).getUint32(at, true);
function frames(body) {
  const out = [];
  for (let at = 0; at < body.length; ) {
    const n = u32(body, at);
    out.push(body.subarray(at + 4, at + 4 + n));
    at += 4 + n;
  }
  return out;
}
const same = (a, b) => Buffer.compare(Buffer.from(a), Buffer.from(b)) === 0;

// Three $OMM records, each one size-prefixed frame as the upstream serves them.
const ommRecords = [
  { OBJECT_NAME: "ISS (ZARYA)", OBJECT_ID: "1998-067A", NORAD_CAT_ID: 25544, EPOCH: "2026-12-14T12:00:00.000Z", MEAN_MOTION: 15.5, ECCENTRICITY: 0.0003, INCLINATION: 51.64 },
  { OBJECT_NAME: "HST", OBJECT_ID: "1990-037B", NORAD_CAT_ID: 20580, EPOCH: "2026-12-14T11:00:00.000Z", MEAN_MOTION: 15.1, ECCENTRICITY: 0.0002, INCLINATION: 28.47 },
  { OBJECT_NAME: "NOAA 19", OBJECT_ID: "2009-005A", NORAD_CAT_ID: 33591, EPOCH: "2026-12-14T10:00:00.000Z", MEAN_MOTION: 14.12, ECCENTRICITY: 0.0014, INCLINATION: 99.19 },
].map((fields) => {
  const b = new fb.Builder(512);
  b.finishSizePrefixed(Object.assign(new OMMT(), fields).pack(b), "$OMM");
  return b.asUint8Array();
});
const upstreamStream = Buffer.concat(ommRecords.map((r) => Buffer.from(r)));
const upstreamRoots = ommRecords.map((r) => r.subarray(4));
check(
  upstreamRoots.every((r) => OMM.bufferHasIdentifier(new fb.ByteBuffer(r))),
  `built 3 size-prefixed $OMM records with the SDS ${sdsVersion} bindings (${upstreamStream.length} B, sha256 ${sha256(upstreamStream).slice(0, 16)})`,
);

// ---- the fake upstream --------------------------------------------------------------------------------------------
let revision = "r1";
let recordCount = null;
const upstreamLog = [];
// Conditional headers the upstream received. The guest sets none, so any here were injected by the node; a real
// upstream honours them with a bodiless 304 a proxy (no record cache) cannot translate. This one does too.
const upstreamValidators = [];
const upstream = http.createServer((request, response) => {
  const url = new URL(request.url, "http://upstream");
  upstreamLog.push(`${request.method} ${url.pathname}${url.search}`);
  for (const name of ["if-none-match", "if-modified-since"]) {
    if (request.headers[name]) upstreamValidators.push(`${url.pathname} ${name}: ${request.headers[name]}`);
  }
  if (request.method === "GET" && url.pathname === "/records") {
    const limit = Number(url.searchParams.get("limit") || "100");
    const body = url.searchParams.get("schema") === "OMM" ? Buffer.concat(ommRecords.slice(0, limit).map((r) => Buffer.from(r))) : Buffer.alloc(0);
    if (request.headers["if-none-match"] === '"up-1"') {
      response.writeHead(304, { ETag: '"up-1"' });
      response.end();
      return;
    }
    response.writeHead(200, { "Content-Type": STREAM, ETag: '"up-1"', "Content-Length": body.length });
    response.end(body);
  } else if (request.method === "GET" && url.pathname === "/revision") {
    const body = recordCount === null ? revision : `${revision} ${recordCount}`;
    const etag = `"rev-${body.replace(" ", "-")}"`;
    if (request.headers["if-none-match"] === etag) {
      response.writeHead(304, { ETag: etag });
      response.end();
      return;
    }
    response.writeHead(200, { "Content-Type": "text/plain", ETag: etag });
    response.end(body);
  } else {
    response.writeHead(404, { "Content-Type": "text/plain" });
    response.end("not found");
  }
});
await new Promise((ok) => upstream.listen(0, "127.0.0.1", ok));
const upstreamUrl = `http://127.0.0.1:${upstream.address().port}`;
const upstreamCount = (prefix) => upstreamLog.filter((line) => line.startsWith(prefix)).length;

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
const port = {
  tcp: await freePort(),
  ws: await freePort(),
  admin: await freePort(),
  lane: await freePort(),
  kubo: await freePort(),
  gateway: await freePort(),
};

// The flows are installed in the node's flow store under their program ids, so the mount and the timer service name
// the same flow reference (the service is then a data_proxy too, and its retrieval_interval applies to it).
const approvals = [];
for (const [program, bundle, capabilities] of [
  [PROGRAM, "source-proxy", ["http", "storage_write"]],
  // storage_ingest approved too: the variant's refusal must come from data_proxy, not from a missing approval.
  [PROGRAM_INGEST, "source-proxy-ingest", ["http", "storage_ingest", "storage_write"]],
]) {
  const dir = path.join(work, "flows", program);
  mkdirSync(dir, { recursive: true });
  for (const file of ["runtime.wasm", "flow.json"]) copyFileSync(path.join(GUEST, bundle, file), path.join(dir, file));
  const moduleHash = sha256(readFileSync(path.join(dir, "runtime.wasm")));
  for (const capability of capabilities) {
    approvals.push({
      module_hash: moduleHash,
      capability,
      plugin_id: program,
      approved_at: new Date().toISOString(),
      approved_by: "source-proxy-node.e2e",
      note: "stack #2365 E2E test guest",
    });
  }
}
const policyPath = path.join(work, "capability-policy.json");
writeFileSync(policyPath, JSON.stringify({ version: 1, approvals }, null, 1));

const proxyConfig = { upstream_url: upstreamUrl, source_id: "test-proxy" };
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
    mounts: [
      { path: RECORDS, flow: PROGRAM, pool: 1, config: proxyConfig },
      { path: BAD_RECORDS, flow: PROGRAM_INGEST, pool: 1, config: { upstream_url: upstreamUrl, source_id: "bad" } },
      // Not a records route: refused at mount (the flow's routes would not resolve to RoutePrefix/<id>/records).
      { path: "/api/v1/source/misplaced", flow: PROGRAM, pool: 1, config: proxyConfig },
    ],
    services: [{ flow: PROGRAM, intervals: { refresh: TICK }, retrieval_interval: "500ms", config: proxyConfig }],
  },
  update: { enabled: false },
};
writeFileSync(path.join(work, "config.json"), JSON.stringify(config, null, 1));
const logPath = path.join(work, "sdn.log");
const log = openSync(logPath, "a");
const env = { ...process.env, SDN_MODULE_CAPABILITY_POLICY_PATH: policyPath };
// The committed artifacts are unsigned: keep the node's module signature policy in its default report-only state.
delete env.SDN_MODULE_SIGNATURE_ENFORCE;
const bootNode = () =>
  spawn(nodeBinary, ["daemon", "--allow-multi-daemon", "--config", path.join(work, "config.json")], {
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
let child = bootNode();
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

// The node's sandboxed SQL route: one $QRP Request in, one $QRP Page of typed rows out.
async function sql(text) {
  const answer = await fetchBytes("/api/v1/query", {
    method: "POST",
    headers: { "Content-Type": STREAM },
    body: qrpBytes({ KIND: qrpKind.Request, SQL: text, MAX_ROWS: 1000n, MAX_BYTES: 16777216n }),
  });
  const raw = answer.body;
  const page = QRP.getRootAsQRP(new fb.ByteBuffer(raw.subarray(4, 4 + u32(raw, 0)))).unpack();
  if (answer.status !== 200 || page.ERROR_CODE) throw new Error(`${text}: HTTP ${answer.status} ${page.ERROR_CODE} ${page.MESSAGE}`);
  const cell = (v) => (v.KIND === qrpValueKind.Int ? Number(v.INT_VALUE)
    : v.KIND === qrpValueKind.Float ? v.FLOAT_VALUE
    : v.KIND === qrpValueKind.Text ? v.TEXT_VALUE
    : v.KIND === qrpValueKind.Bytes ? Uint8Array.from(v.BYTES_VALUE || [])
    : null);
  return (page.ROWS || []).map((row) => row.CELLS.map(cell));
}
const count = async (table, where = "") => (await sql(`SELECT COUNT(*) FROM ${table}${where ? ` WHERE ${where}` : ""}`))[0][0];
// Stored records per schema, from the catalog (the store's record index is outside the SQL route's public surface).
// The catalog caches its counts for 30 s: wait for a fresh answer.
async function schemaCounts() {
  const catalog = await poll("a fresh /api/v1/catalog", async () => {
    const answer = await fetch(`${admin}/api/v1/catalog`).then((r) => r.json());
    return answer.catalog_cached ? null : answer;
  }, 40_000, 2000);
  return Object.fromEntries(catalog.schemas.map((s) => [s.name, s.record_count]));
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

async function currentDsr() {
  const answer = await fetchBytes("/api/v1/source/test-proxy");
  if (answer.status !== 200) return null;
  return { ...answer, dsr: DSR.getRootAsDSR(new fb.ByteBuffer(frames(answer.body)[0])).unpack() };
}

let failed = null;
try {
  await poll("/api/node/info", async () => (await fetch(`${admin}/api/node/info`).catch(() => null))?.ok, 240_000);
  // The records route answers once the store's engine is warm (503 before). Probed with a malformed request, which
  // the flow refuses without asking the upstream.
  await poll("the records route", async () => (await fetchBytes(`${RECORDS}?probe=1`)).status !== 503, 120_000);
  // Stored records per schema before any record is proxied, once the node's own boot-time connector row ($ICN) is in.
  await poll("the boot-time $ICN connector row", async () => /Connector lane: persisted/.test(nodeLog()), 30_000).catch(() => {});
  const before = await schemaCounts();

  // The node's publisher key, which signs every data_proxy answer (stack #2414): GET /api/v1/id, as a client reads it.
  const identity = await fetch(`${admin}/api/v1/id`).then((r) => r.json());
  const publisherKey = String(identity.publisher_key ?? "");
  const publisherKeyBytes = new Uint8Array(Buffer.from(publisherKey, "hex"));
  check(identity.publisher_key_algorithm === "ML-DSA-65" && publisherKeyBytes.length === 1952,
    `GET /api/v1/id: publisher_key ${identity.publisher_key_algorithm} (${publisherKeyBytes.length} B, sha256 ${sha256(publisherKeyBytes).slice(0, 16)})`);
  // An answer's $SSG trailer, verified for the request-target sent: the covered bytes, or why not.
  const seal = (body, target) => {
    try {
      return client.verifyStreamSignature(body, { target, publicKey: publisherKeyBytes });
    } catch (error) {
      return { error, covered: null };
    }
  };
  const iso = (ms) => (ms ? new Date(Number(ms)).toISOString() : String(ms));
  const sealText = (v) => (v.error ? `refused ${v.error.reason}: ${v.error.message}` : `verified, signed ${iso(v.signedAtMs)}`);

  // 0. The sdn-js GET form is the SDK's canonical encoding, byte for byte (FILTERS OP as a qrpFilterOp ordinal, which
  // both take; 7 = In, 4 = Gt, 6 = Contains).
  const grammarCases = [
    { SCHEMA_NAME: "OMM", LIMIT: 3 },
    { SCHEMA_NAME: "SEN" },
    { SCHEMA_NAME: "SPW", FROM_EPOCH_MS: 1797033600000, TO_EPOCH_MS: 1797120000000n, LIMIT: 2 },
    { SCHEMA_NAME: "SPW", FROM_EPOCH_MS: -86400000n, TO_EPOCH_MS: 0, LIMIT: 0 },
    { SCHEMA_NAME: "LKS", LIMIT: 4294967295, CURSOR: "opaque/+=&?#cursor~:x 1" },
    { SCHEMA_NAME: "SPW", FILTERS: [{ FIELD: "DATE", OP: 7, VALUE: "2026-12-12,2026-12-14" }] },
    {
      SCHEMA_NAME: "LKS",
      FROM_EPOCH_MS: 1,
      CURSOR: "c1",
      FILTERS: [
        { FIELD: "END_POINT1_NAME", VALUE: "Voyager 1" },
        { FIELD: "ID_ON_ORBIT2", OP: 7, VALUE: "DSS-14,DSS-43,DSS-63" },
        { FIELD: "MESSAGE", OP: 6, VALUE: "Ångström — 東京 🚀 100%" },
        { FIELD: "RANGE_KM", OP: 4, VALUE: "1e9:2" },
      ],
    },
  ];
  const grammar = grammarCases.map((request) => {
    let ours;
    let theirs;
    try {
      ours = client.sourceRecordsQuery(request);
    } catch (error) {
      ours = `throws ${error.message}`;
    }
    try {
      theirs = encodeProxyQuery(request);
    } catch (error) {
      theirs = `throws ${error.message}`;
    }
    return { ours, theirs, same: same(Buffer.from(ours), Buffer.from(theirs)) && !ours.startsWith("throws") };
  });
  check(grammar.every((g) => g.same),
    `sdn-js sourceRecordsQuery === SDK ${SDK_VERSION} encodeProxyQuery byte for byte over ${grammar.length} requests ` +
      `(epochs, CURSOR, UTF-8, FILTERS with In; ${sdkProxy.from}, sha256 ${sha256(readFileSync(sdkProxy.file)).slice(0, 16)}): ` +
      `e.g. ${grammar[grammar.length - 1].ours}` +
      grammar.filter((g) => !g.same).map((g) => ` MISMATCH ${g.ours} != ${g.theirs}`).join(""));

  // 1. GET records.
  const getQuery = client.sourceRecordsQuery({ SCHEMA_NAME: "OMM", LIMIT: 3 });
  check(getQuery === "SCHEMA_NAME=OMM&LIMIT=3", `sdn-js sourceRecordsQuery({SCHEMA_NAME:"OMM", LIMIT:3}) = "${getQuery}"`);
  const getPath = `${RECORDS}?${getQuery}`;
  const origin = "https://client.example";
  const got = await fetchBytes(getPath, { headers: { Origin: origin } });
  const gotSeal = seal(got.body, getPath);
  const gotBody = gotSeal.covered ?? new Uint8Array(0);
  check(got.status === 200 && gotBody.length > 0,
    `GET ${getPath}: the answer ends in a $SSG trailer the node's publisher key verifies for this request-target ` +
      `(${got.body.length - gotBody.length}-byte trailer after ${gotBody.length} B; ${sealText(gotSeal)})`);
  const gotFrames = gotBody.length ? frames(gotBody) : [];
  const page = gotFrames.length ? QRP.getRootAsQRP(new fb.ByteBuffer(gotFrames[0])).unpack() : null;
  check(got.status === 200 && page?.KIND === qrpKind.Page && page.RECORD_COUNT === 3 && page.SCHEMA_NAME === "OMM",
    `GET ${getPath}: 200, first frame $QRP Page SCHEMA_NAME ${page?.SCHEMA_NAME} RECORD_COUNT ${page?.RECORD_COUNT} (HTTP ${got.status}, ${got.body.length} B)`);
  const passed = gotBody.length ? gotBody.subarray(4 + u32(gotBody, 0)) : gotBody;
  check(gotFrames.length === 4 && same(passed, upstreamStream) && gotFrames.slice(1).every((f, i) => same(f, upstreamRoots[i])),
    `the 3 records are the upstream's frames byte for byte (${passed.length} B, sha256 ${sha256(passed).slice(0, 16)})`);
  check(got.headers.get("cache-control") === PAGE_CACHE && got.headers.get("etag") === '"up-1"' && got.headers.get("content-type") === STREAM,
    `module headers: Cache-Control "${got.headers.get("cache-control")}", ETag ${got.headers.get("etag")}, Content-Type ${got.headers.get("content-type")}`);
  const vary = got.headers.get("vary") || "";
  check(got.headers.get("access-control-allow-origin") === "*" && got.headers.getSetCookie().length === 0 && !/\borigin\b/i.test(vary) &&
      got.headers.get("cross-origin-resource-policy") === "cross-origin",
    `source route class (Origin: ${origin} sent): ACAO ${got.headers.get("access-control-allow-origin")}, CORP ${got.headers.get("cross-origin-resource-policy")}, Set-Cookie ${got.headers.getSetCookie().length}, Vary "${vary}"`);
  check(upstreamLog.includes("GET /records?schema=OMM&limit=3"), `one upstream GET /records?schema=OMM&limit=3 per request (${upstreamCount("GET /records")} so far)`);
  let decoded = null;
  try {
    decoded = client.decodeSourceRecordsPage(got.status, gotBody);
  } catch (error) {
    decoded = { error };
  }
  check(decoded?.page?.RECORD_COUNT === 3 && decoded.records.every((r, i) => same(r, upstreamRoots[i])) &&
      decoded.records.every((r) => OMM.getRootAsOMM(new fb.ByteBuffer(r)).NORAD_CAT_ID() > 0),
    `sdn-js decodeSourceRecordsPage: page of ${decoded?.page?.RECORD_COUNT} $OMM, NORAD ${decoded?.records?.map((r) => OMM.getRootAsOMM(new fb.ByteBuffer(r)).NORAD_CAT_ID()).join(",")}${decoded?.error ? ` (${decoded.error.message})` : ""}`);

  // 2. POST of the equivalent $QRP request, encoded by the sdn-js client.
  const postBody = client.encodeSourceRecordsRequest({ SCHEMA_NAME: "OMM", LIMIT: 3 });
  const posted = await fetchBytes(RECORDS, { method: "POST", headers: { "Content-Type": STREAM, Origin: origin }, body: postBody });
  const postedSeal = seal(posted.body, RECORDS);
  check(posted.status === 200 && postedSeal.covered && same(postedSeal.covered, gotBody) && posted.headers.get("access-control-allow-origin") === "*",
    `POST ${RECORDS} (sdn-js encodeSourceRecordsRequest, ${postBody.length} B): HTTP ${posted.status}, signed for ${RECORDS} ` +
      `(${sealText(postedSeal)}), over the same ${postedSeal.covered?.length} B as the GET`);

  // 3. A malformed GET.
  const bad = await fetchBytes(`${RECORDS}?bogus=1`);
  const badSeal = seal(bad.body, `${RECORDS}?bogus=1`);
  const badFrames = badSeal.covered?.length >= 8 ? frames(badSeal.covered) : [];
  const badQrp = badFrames.length === 1 && QRP.bufferHasIdentifier(new fb.ByteBuffer(badFrames[0])) ? QRP.getRootAsQRP(new fb.ByteBuffer(badFrames[0])).unpack() : null;
  let clientError = null;
  try {
    client.decodeSourceRecordsPage(bad.status, badSeal.covered ?? bad.body);
  } catch (error) {
    clientError = error;
  }
  check(bad.status === 400 && badQrp?.KIND === qrpKind.Error && badQrp.ERROR_CODE === "invalid-query" && badQrp.HTTP_STATUS === 400 &&
      clientError?.code === "invalid-query" && !!badSeal.covered,
    `GET ${RECORDS}?bogus=1: HTTP ${bad.status} (${sealText(badSeal)}), one $QRP Error frame ${badQrp?.ERROR_CODE} HTTP_STATUS ${badQrp?.HTTP_STATUS} ("${badQrp?.MESSAGE}"); sdn-js throws ${clientError?.name} ${clientError?.code}`);
  // More refusals in the SDK's codes, none of which reaches the upstream.
  const recordsBeforeRefusals = upstreamCount("GET /records");
  const refusalCases = [
    ["?schema_name=OMM&limit=3", 400, "invalid-query"],
    [`?${client.sourceRecordsQuery({ SCHEMA_NAME: "OMM", FILTERS: [{ FIELD: "NORAD_CAT_ID", OP: 7, VALUE: "25544,20580" }] })}`, 400, "unsupported-filter"],
    ["?SCHEMA_NAME=SPW", 404, "not-found"],
    ["?SCHEMA_NAME=OMM&LIMIT=03", 400, "invalid-query"],
  ];
  const refusals = [];
  for (const [query, status, code] of refusalCases) {
    const answer = await fetchBytes(`${RECORDS}${query}`);
    const answerSeal = seal(answer.body, `${RECORDS}${query}`);
    const frame = answerSeal.covered?.length >= 8 ? frames(answerSeal.covered) : [];
    const qrp = frame.length === 1 && QRP.bufferHasIdentifier(new fb.ByteBuffer(frame[0])) ? QRP.getRootAsQRP(new fb.ByteBuffer(frame[0])).unpack() : null;
    refusals.push({
      query,
      ok: answer.status === status && qrp?.KIND === qrpKind.Error && qrp.ERROR_CODE === code && !!answerSeal.covered,
      got: `${answer.status} ${qrp?.ERROR_CODE}${answerSeal.covered ? " (signed)" : ` (${sealText(answerSeal)})`}`,
    });
  }
  check(refusals.every((r) => r.ok) && upstreamCount("GET /records") === recordsBeforeRefusals,
    `SDK codes: ${refusals.map((r) => `${r.query} -> ${r.got}`).join("; ")}; no upstream request`);

  // 4. Nothing the proxy served landed in record storage.
  const ommRows = await count("OMM");
  check(ommRows === 0, `OMM table holds ${ommRows} rows after ${upstreamCount("GET /records")} pass-through answers`);
  // (the per-schema growth across the whole run is compared at the end, 4b)

  // Control: the same hop on an admin-only route is refused, so the anonymous reads below are truly anonymous.
  {
    const r = await fetch(`${admin}/api/accounts`, { headers: { "X-Forwarded-For": FORWARDED_FOR } });
    check(r.status === 401 || r.status === 403, `control: GET /api/accounts via X-Forwarded-For ${FORWARDED_FOR}: HTTP ${r.status} (refused, not the loopback console)`);
  }
  // 1c. Anonymous, from off the host: the records route and the $DSR read, with the source route class headers.
  for (const pathname of [`${RECORDS}?${client.sourceRecordsQuery({ SCHEMA_NAME: "OMM", LIMIT: 3 })}`, "/api/v1/source/test-proxy"]) {
    const a = await poll(`an anonymous ${pathname}`, async () => {
      const got = await anonymousRead(pathname);
      return got.skipped || got.status === 200 ? got : null;
    }, 30_000).catch(() => anonymousRead(pathname));
    if (a.skipped) console.log(`SKIP anonymous GET ${pathname}: ${a.skipped}`);
    else check(anonymousOk(a), `anonymous GET ${pathname} via X-Forwarded-For ${FORWARDED_FOR} (not the loopback console, no session): ${describeAnonymous(a)}`);
  }
  // 1d. A flow mounted in the source route class at anything but RoutePrefix/<id>/records is refused at mount.
  check(nodeLog().includes('Flow mount "/api/v1/source/misplaced" refused') && (await fetch(`${admin}/api/node/info`)).ok,
    `the source-route flow mounted at /api/v1/source/misplaced was refused at mount (node log), and the node serves on`);

  // 5. The $DSR the refresh service wrote.
  const r1 = await poll("the $DSR at /api/v1/source/test-proxy", currentDsr, 60_000);
  const d = r1.dsr;
  check(d.SOURCE_ID === "test-proxy" && d.REVISION === "r1" && d.NAME === "Test proxy" && d.PROVIDER === "e2e" &&
      d.REFRESH_CADENCE_S === 1 && d.SERVED_TYPES?.[0]?.SCHEMA_CODE === "OMM" && Number(d.LAST_CHECKED_AT_MS) > 0,
    `GET /api/v1/source/test-proxy: $DSR SOURCE_ID ${d.SOURCE_ID} REVISION ${d.REVISION} NAME "${d.NAME}" PROVIDER ${d.PROVIDER} REFRESH_CADENCE_S ${d.REFRESH_CADENCE_S} SERVED_TYPES [${d.SERVED_TYPES?.map((t) => t.SCHEMA_CODE)}] LAST_CHECKED_AT_MS ${d.LAST_CHECKED_AT_MS}`);
  const dsrEtag = r1.headers.get("etag") || "";
  check(r1.headers.get("cache-control") === DSR_CACHE && /^"[0-9a-f]{64}"$/.test(dsrEtag) && r1.headers.get("x-sdn-schema") === "DSR" &&
      r1.headers.get("access-control-allow-origin") === "*",
    `$DSR headers: Cache-Control "${r1.headers.get("cache-control")}", ETag ${dsrEtag.slice(0, 18)}…", X-SDN-Schema ${r1.headers.get("x-sdn-schema")}, ACAO ${r1.headers.get("access-control-allow-origin")}`);
  // The ETag names the bytes served, which change with every 1 s probe: a revalidation that lands across a probe
  // answers 200 with the newer $DSR, so it is retried with the fresh ETag.
  let cached = null;
  let cachedEtag = dsrEtag;
  for (let attempt = 0; attempt < 5 && cached?.status !== 304; attempt += 1) {
    if (attempt > 0) cachedEtag = (await fetchBytes("/api/v1/source/test-proxy")).headers.get("etag") || "";
    cached = await fetchBytes("/api/v1/source/test-proxy", { headers: { "If-None-Match": cachedEtag } });
  }
  check(cached.status === 304 && cached.body.length === 0, `If-None-Match ${cachedEtag.slice(0, 18)}…": HTTP ${cached.status}`);
  let metadata = null;
  try {
    metadata = client.decodeSourceMetadata(r1.status, r1.body);
  } catch (error) {
    metadata = { error };
  }
  check(metadata?.[0]?.dsr?.SOURCE_ID === "test-proxy" && metadata[0].dsr.REVISION === "r1",
    `sdn-js decodeSourceMetadata: ${metadata?.length} $DSR, ${metadata?.[0]?.dsr?.SOURCE_ID} ${metadata?.[0]?.dsr?.REVISION}${metadata?.error ? ` (${metadata.error.message})` : ""}`);
  // The sdn-js client end to end: SourceClient over HttpTransport, GET and POST records and the $DSR reads.
  let viaClient = null;
  try {
    const sources = new client.SourceClient(new client.HttpTransport(admin), { publisherKey });
    const [viaGet, viaPost, one, list, none] = [
      await sources.querySource("test-proxy", { SCHEMA_NAME: "OMM", LIMIT: 3 }),
      await sources.querySource("test-proxy", { SCHEMA_NAME: "OMM", LIMIT: 3 }, { method: "POST" }),
      await sources.getSource("test-proxy"),
      await sources.getSources(),
      await sources.getSource("nope"),
    ];
    viaClient = { viaGet, viaPost, one, list, none };
  } catch (error) {
    viaClient = { error };
  }
  check(viaClient.viaGet?.page?.RECORD_COUNT === 3 && viaClient.viaGet.etag === '"up-1"' && viaClient.viaGet.signedAtMs > 0 && viaClient.viaPost?.signedAtMs > 0 &&
      viaClient.viaGet.records.every((r, i) => same(r, upstreamRoots[i])) && viaClient.viaPost?.records?.every((r, i) => same(r, upstreamRoots[i])) &&
      viaClient.one?.sources?.[0]?.dsr?.SOURCE_ID === "test-proxy" && viaClient.list?.sources?.length === 1 && viaClient.none === null,
    `sdn-js SourceClient over HttpTransport, given the publisher key: querySource GET ${viaClient.viaGet?.page?.RECORD_COUNT} records ` +
      `(ETag ${viaClient.viaGet?.etag}, verified, signed ${iso(viaClient.viaGet?.signedAtMs)}), POST ` +
      `${viaClient.viaPost?.records?.length}, getSource ${viaClient.one?.sources?.[0]?.dsr?.SOURCE_ID}, getSources ${viaClient.list?.sources?.length}, ` +
      `getSource("nope") ${viaClient.none}${viaClient.error ? ` (${viaClient.error.message})` : ""}`);
  // 10. The stream signature through an edge (stack #2414). A loopback caching proxy stands in for the CDN in front of
  // the node. It keeps each 200 by its request-target, so a page it replays later carries the signature the node made
  // when it first answered. Its modes model what an edge, or anyone on the path, can do to an answer.
  {
    const edgeCache = new Map();
    let edgeMode = "pass";
    let swapFrom = "";
    let originReads = 0;
    const lastFrameAt = (body) => {
      let at = 0;
      let last = 0;
      while (at + 4 <= body.length) {
        last = at;
        at += 4 + u32(body, at);
      }
      return last;
    };
    const edge = http.createServer(async (request, response) => {
      try {
        let hit = edgeCache.get(request.url);
        if (!hit) {
          originReads += 1;
          const r = await fetch(`${admin}${request.url}`, { headers: { Accept: STREAM } });
          hit = { status: r.status, type: r.headers.get("content-type") ?? "", etag: r.headers.get("etag") ?? "", body: Buffer.from(await r.arrayBuffer()) };
          if (r.status === 200) edgeCache.set(request.url, hit);
        }
        let body = hit.body;
        if (edgeMode === "tamper") {
          body = Buffer.from(body);
          body[4 + u32(body, 0) + 12] ^= 0x01; // a byte of the first record
        } else if (edgeMode === "strip") {
          body = body.subarray(0, lastFrameAt(body));
        } else if (edgeMode === "swap") {
          body = edgeCache.get(swapFrom).body;
        }
        response.writeHead(hit.status, { "Content-Type": hit.type, ...(hit.etag ? { ETag: hit.etag } : {}), "Content-Length": body.length });
        response.end(body);
      } catch (error) {
        response.writeHead(502, { "Content-Type": "text/plain" });
        response.end(String(error));
      }
    });
    await new Promise((ok) => edge.listen(0, "127.0.0.1", ok));
    const viaEdge = new client.SourceClient(new client.HttpTransport(`http://127.0.0.1:${edge.address().port}`), { publisherKey });
    const page3 = { SCHEMA_NAME: "OMM", LIMIT: 3 };
    const attempt = async (fn) => {
      try {
        return await fn();
      } catch (error) {
        return { error };
      }
    };
    const outcome = (r) => (r.error ? `${r.error.name} ${r.error.reason ?? r.error.code}` : `accepted (${r.page?.RECORD_COUNT} records)`);
    try {
      const first = await attempt(() => viaEdge.querySource("test-proxy", page3));
      const readsAfterFirst = originReads;
      await sleep(1500);
      const replay = await attempt(() => viaEdge.querySource("test-proxy", page3));
      check(first.page?.RECORD_COUNT === 3 && replay.page?.RECORD_COUNT === 3 && originReads === readsAfterFirst &&
          replay.signedAtMs === first.signedAtMs && Date.now() - Number(replay.signedAtMs) >= 1500,
        `edge: sdn-js SourceClient verifies the page (${outcome(first)}, signed ${iso(first.signedAtMs)}); the edge's cached replay ` +
          `1.5 s later still verifies (${outcome(replay)}), with the node's original signing time ${iso(replay.signedAtMs)} ` +
          `(the node answered ${originReads} edge read(s))`);
      const through = async (mode, fn) => {
        edgeMode = mode;
        try {
          return outcome(await attempt(fn));
        } finally {
          edgeMode = "pass";
        }
      };
      const tampered = await through("tamper", () => viaEdge.querySource("test-proxy", page3));
      const stripped = await through("strip", () => viaEdge.querySource("test-proxy", page3));
      // The page cached for LIMIT=2, served to a LIMIT=3 request: a CDN cache-key mix-up, or a replay aimed elsewhere.
      await attempt(() => viaEdge.querySource("test-proxy", { SCHEMA_NAME: "OMM", LIMIT: 2 }));
      swapFrom = `${RECORDS}?${client.sourceRecordsQuery({ SCHEMA_NAME: "OMM", LIMIT: 2 })}`;
      const swapped = await through("swap", () => viaEdge.querySource("test-proxy", page3));
      check(tampered === "StreamSignatureError signature" && stripped === "StreamSignatureError unsigned" &&
          swapped === "StreamSignatureError target",
        `refused, given the publisher key: one flipped record byte (${tampered}), the trailer stripped (${stripped}), the ` +
          `LIMIT=2 page served for LIMIT=3 (${swapped})`);
      // No key: verification is opt-in until the rollout requires it. The same records from the signed node, and from
      // the edge with the trailer stripped (an unsigned node's answer, byte for byte); a signed error is still an error.
      const keylessNode = new client.SourceClient(new client.HttpTransport(admin));
      const keylessEdge = new client.SourceClient(new client.HttpTransport(`http://127.0.0.1:${edge.address().port}`));
      const keylessSigned = await attempt(() => keylessNode.querySource("test-proxy", page3));
      edgeMode = "strip";
      const keylessUnsigned = await attempt(() => keylessEdge.querySource("test-proxy", page3));
      edgeMode = "pass";
      const keylessError = await attempt(() => keylessNode.querySource("test-proxy", { SCHEMA_NAME: "SPW", LIMIT: 3 }));
      const sameRecords = (r) => r.records?.length === 3 && r.records.every((rec, i) => same(rec, upstreamRoots[i]));
      check(keylessSigned.page?.RECORD_COUNT === 3 && sameRecords(keylessSigned) && keylessSigned.signedAtMs === null &&
          keylessUnsigned.page?.RECORD_COUNT === 3 && sameRecords(keylessUnsigned) && keylessUnsigned.signedAtMs === null &&
          keylessError.error?.name === "SourceQueryError" && keylessError.error.code === "not-found",
        `a SourceClient given no publisher key reads unverified: the signed node ${outcome(keylessSigned)}, trailer dropped, ` +
          `records byte for byte (signedAtMs ${keylessSigned.signedAtMs}); an unsigned answer ${outcome(keylessUnsigned)}, ` +
          `records byte for byte; another schema ${outcome(keylessError)}`);
    } finally {
      await new Promise((ok) => edge.close(ok));
    }
    // A conditional GET naming the page's ETag: the guest answers 304, which has no body and so no trailer.
    const notModified = await fetchBytes(getPath, { headers: { "If-None-Match": '"up-1"' } });
    const read304 = await attempt(() =>
      new client.SourceClient(new client.HttpTransport(admin), { publisherKey }).querySource("test-proxy", page3, { ifNoneMatch: '"up-1"' }));
    check(notModified.status === 304 && notModified.body.length === 0 && read304.notModified === true && read304.page === null,
      `If-None-Match "up-1": HTTP ${notModified.status}, ${notModified.body.length} B, no trailer; sdn-js querySource reads ` +
        `${read304.notModified ? "not modified" : outcome(read304)}`);
  }

  const all = await fetchBytes("/api/v1/source");
  const allIds = all.status === 200 ? frames(all.body).map((f) => DSR.getRootAsDSR(new fb.ByteBuffer(f)).SOURCE_ID()) : [];
  check(all.status === 200 && allIds.includes("test-proxy") && all.headers.get("access-control-allow-origin") === "*",
    `GET /api/v1/source: HTTP ${all.status}, sources [${allIds.join(", ")}]`);
  const catalog = await fetch(`${admin}/api/v1/catalog`).then((r) => r.json());
  check(Array.isArray(catalog.sources) && catalog.sources.includes("test-proxy"), `GET /api/v1/catalog: sources ${JSON.stringify(catalog.sources)}`);
  const nope = await fetchBytes("/api/v1/source/nope");
  const nopeQrp = nope.body.length >= 8 ? QRP.getRootAsQRP(new fb.ByteBuffer(frames(nope.body)[0])).unpack() : null;
  check(nope.status === 404 && nopeQrp?.KIND === qrpKind.Error, `GET /api/v1/source/nope: HTTP ${nope.status}, $QRP Error ${nopeQrp?.ERROR_CODE}`);

  // 6. A changed revision supersedes the $DSR and is announced by one more $PNM. Every probe stamps
  // LAST_CHECKED_AT_MS, so its $DSR bytes differ each time; one that differs from the stored $DSR only in its liveness
  // stamps is neither stored nor announced, and /api/v1/source/<id> serves it (stack #2426).
  // Baseline: the PNM row count, stable across two polls 2.5 s apart (r1 is probed every second).
  let pnmSettled = -1;
  const pnmR1 = await poll("the r1 $PNM count to settle", async () => {
    const n = await count("PNM");
    if (n === pnmSettled) return { n };
    pnmSettled = n;
    return null;
  }, 60_000, 2500).then((v) => v.n);
  check(pnmR1 >= 1, `r1, the first $DSR after boot, announced: ${pnmR1} $PNM row(s) in PNM`);
  revision = "r2";
  const r2 = await poll("REVISION r2", async () => {
    const current = await currentDsr();
    return current?.dsr.REVISION === "r2" ? current : null;
  }, 60_000);
  const dsrRows = await poll("one $DSR for test-proxy", async () => {
    const n = await count("DSR", "SOURCE_ID = 'test-proxy'");
    return n === 1 ? n : null;
  }, 20_000).catch(async () => count("DSR", "SOURCE_ID = 'test-proxy'"));
  check(r2.dsr.REVISION === "r2" && r2.headers.get("etag") !== dsrEtag && dsrRows === 1,
    `upstream r2: /api/v1/source/test-proxy REVISION ${r2.dsr.REVISION} (new ETag ${(r2.headers.get("etag") || "").slice(0, 18)}…"), ${dsrRows} $DSR row for test-proxy in DSR`);
  const pnmR2 = await poll("the r2 $PNM", async () => {
    const n = await count("PNM");
    return n > pnmR1 ? n : null;
  }, 60_000).catch(async () => count("PNM"));
  check(pnmR2 === pnmR1 + 1, `r2 announced once: PNM rows ${pnmR1} -> ${pnmR2}`);
  // 60 more probes of the unchanged r2, each with a new LAST_CHECKED_AT_MS. Waited for, not timed: a scheduled tick
  // that lands inside the retrieval debounce window rechecks only after cronmount's windowRecheck.
  const storedChecked = async () => Number((await sql("SELECT LAST_CHECKED_AT_MS FROM DSR WHERE SOURCE_ID = 'test-proxy'"))[0]?.[0] ?? -1);
  const storedBefore = await storedChecked();
  const probesBefore = upstreamCount("GET /revision");
  const probesAfter = await poll("60 more /revision probes", async () => {
    const n = upstreamCount("GET /revision");
    return n - probesBefore >= 60 ? n : null;
  }, 240_000, 1000).catch(() => upstreamCount("GET /revision"));
  const latest = await currentDsr();
  const pnmQuiet = await count("PNM");
  const dsrQuiet = await count("DSR", "SOURCE_ID = 'test-proxy'");
  const storedAfter = await storedChecked();
  check(probesAfter - probesBefore >= 60 && pnmQuiet === pnmR2 && dsrQuiet === 1 && storedAfter === storedBefore &&
      latest?.dsr.REVISION === "r2" && Number(latest.dsr.LAST_CHECKED_AT_MS) > storedBefore,
    `${probesAfter - probesBefore} probes of the unchanged r2: PNM rows stay ${pnmQuiet} (1 announcement), ${dsrQuiet} $DSR row, ` +
      `stored LAST_CHECKED_AT_MS ${storedBefore} -> ${storedAfter}, served LAST_CHECKED_AT_MS ${latest?.dsr.LAST_CHECKED_AT_MS}`);
  // A changed record count is a content change: stored, and announced by exactly one more $PNM.
  recordCount = 4;
  const counted = await poll("UPSTREAM_RECORD_COUNT 4", async () => {
    const current = await currentDsr();
    return Number(current?.dsr.SERVED_TYPES?.[0]?.UPSTREAM_RECORD_COUNT ?? 0) === 4 ? current : null;
  }, 60_000);
  const pnmCounted = await poll("the count $PNM", async () => {
    const n = await count("PNM");
    return n > pnmQuiet ? n : null;
  }, 60_000).catch(async () => count("PNM"));
  const settleBefore = upstreamCount("GET /revision");
  await poll("5 more /revision probes", async () => upstreamCount("GET /revision") - settleBefore >= 5, 60_000, 1000).catch(() => null);
  const pnmCountedQuiet = await count("PNM");
  const dsrCounted = await count("DSR", "SOURCE_ID = 'test-proxy'");
  check(counted.dsr.SERVED_TYPES[0].HAS_UPSTREAM_RECORD_COUNT === true && pnmCounted === pnmQuiet + 1 &&
      pnmCountedQuiet === pnmCounted && dsrCounted === 1 && (await storedChecked()) > storedAfter,
    `record count 4: announced once (PNM rows ${pnmQuiet} -> ${pnmCounted}, ${pnmCountedQuiet} after 5 more probes), ${dsrCounted} $DSR row`);

  // 7. The storage_ingest variant is refused at load, as a data_proxy.
  const recordsBeforeRefused = upstreamCount("GET /records");
  const refused = await fetchBytes(`${BAD_RECORDS}?SCHEMA_NAME=OMM`);
  const refusedText = new TextDecoder().decode(refused.body).trim();
  const logged = nodeLog();
  const refusal = `data_proxy "${PROGRAM_INGEST}" declares storage_ingest`;
  check(refused.status >= 400 && logged.includes(refusal) && !/unapproved sensitive capabilit/.test(logged),
    `GET ${BAD_RECORDS}?SCHEMA_NAME=OMM: HTTP ${refused.status} ("${refusedText.slice(0, 160)}"); node log has '${refusal}' and no capability-policy denial`);
  check(upstreamCount("GET /records") === recordsBeforeRefused, `the refused flow never reached the upstream (${upstreamCount("GET /records")} records requests, all from test-proxy)`);

  // 4b. Across the whole run, stored records grew only in the source-metadata and publication schemas.
  const after = await schemaCounts();
  const grew = Object.keys(after).filter((schema) => (after[schema] || 0) > (before[schema] || 0));
  check(grew.every((schema) => /^(DSR|PNM|DPM)\.fbs$/.test(schema)) && !after["OMM.fbs"],
    `stored records by schema (/api/v1/catalog) grew only in [${grew.join(", ")}]: before ${JSON.stringify(before)}, after ${JSON.stringify(after)}`);

  // 8. A data_proxy's upstream requests carry exactly the guest's headers: the node presents none of the validators
  // its URL ledger booked from earlier 2xx answers (ETag "up-1", "rev-r1", ...).
  check(upstreamValidators.length === 0 && upstreamCount("GET /records") >= 2 && upstreamCount("GET /revision") >= 3,
    `no conditional header injected into ${upstreamCount("GET /records")} /records and ${upstreamCount("GET /revision")} /revision upstream GETs` +
      (upstreamValidators.length ? ` (saw ${JSON.stringify(upstreamValidators.slice(0, 3))})` : ""));

  // 9. A restart: the source store seeds its current $DSR from the store before any flow writes, so the first
  // write after a boot supersedes the $DSR held from the last run and is announced (upstream now at r3).
  const pnmBeforeRestart = await count("PNM");
  await stopNode();
  revision = "r3";
  child = bootNode();
  await poll("/api/node/info after restart", async () => (await fetch(`${admin}/api/node/info`).catch(() => null))?.ok, 240_000);
  const r3 = await poll("REVISION r3 after restart", async () => {
    const current = await currentDsr();
    return current?.dsr.REVISION === "r3" ? current : null;
  }, 90_000);
  const dsrR3 = await poll("one $DSR for test-proxy after restart", async () => {
    const n = await count("DSR", "SOURCE_ID = 'test-proxy'");
    return n === 1 ? n : null;
  }, 20_000).catch(async () => count("DSR", "SOURCE_ID = 'test-proxy'"));
  const pnmR3 = await poll("the r3 $PNM", async () => {
    const n = await count("PNM");
    return n > pnmBeforeRestart ? n : null;
  }, 60_000).catch(async () => count("PNM"));
  check(r3.dsr.REVISION === "r3" && dsrR3 === 1 && pnmR3 > pnmBeforeRestart,
    `restart with upstream r3: REVISION ${r3.dsr.REVISION}, ${dsrR3} $DSR row for test-proxy, PNM rows ${pnmBeforeRestart} -> ${pnmR3}`);

  if (failures) throw new Error(`${failures} check(s) failed`);
  console.log(
    "SOURCE-PROXY-NODE-E2E PASS: data_proxy records route passes the upstream through byte for byte (GET and POST), " +
      "stores no record, keeps one $DSR per source across a restart, announces only a changed $DSR as a $PNM (never a probe's " +
      "liveness stamps alone), and refuses " +
      "storage_ingest at load",
  );
} catch (error) {
  failed = error;
  console.error(`SOURCE-PROXY-NODE-E2E FAIL: ${error.message} (node log: ${logPath})`);
} finally {
  await stopNode();
  await new Promise((ok) => upstream.close(ok));
  if (ownWork && !failed) rmSync(work, { recursive: true, force: true });
}
process.exit(failed ? 1 : 0);
