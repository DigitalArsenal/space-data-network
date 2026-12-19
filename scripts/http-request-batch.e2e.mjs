#!/usr/bin/env node
// E2E: the http capability's http.request_batch (stack #2391) on a real node.
//
//   SKYDEX_PROXY_FLOW=<dir with the skydex proxy flow's runtime.wasm and flow.json> \
//   [SDN_NODE_BINARY=<built node>] [SDM_PROXY_JS=<space-data-module-sdk src/proxy/index.js>] \
//   node scripts/http-request-batch.e2e.mjs [work-dir]
//
// One scratch node is booted three times: with modules.http_batch_concurrency unset (the default, 8), with 4, and
// with 1. Every boot mounts the test flow sdn-server/internal/modulert/testdata/http-batch-guest twice:
// /api/v1/batch-test is an ordinary mount, and /api/v1/source/batch-test/records is a data_proxy mount. The test flow
// fetches N URLs of a local upstream through ONE http.request_batch hostcall (sdm_http::fetch), and request i is
// answered (N-1-i)*step ms late, so the upstream completes them in reverse order. The default and 1 boots also mount
// the real skydex data_proxy at /api/v1/source/skydex/records, rebuilt against the SDK that makes the batch call.
//
// Checks:
//   1. Request order. N=12: line i answers request i (URL, body item-<i>, status 200) while the upstream finished
//      them out of order.
//   2. The bound. The upstream never holds more than the bound in flight, and it reaches the bound: 8 by default,
//      4 and 1 as configured. The first <bound> requests to arrive are requests 0..bound-1.
//   3. Timing. N=8, step=150 (4200 ms of upstream delay in all): about 1050 ms batched (bounds 8 and 4) and the full
//      4200 ms or more at bound 1.
//   4. One request fails alone. A request that hangs past its TIMEOUT_MS answers STATUS 0 and
//      "timeout: timed out after <TIMEOUT_MS> ms"; every other request of the batch answers 200.
//   5. The exact-header rule holds per batch item, for every mount: a data_proxy (a9714d12) and an ordinary mount alike
//      (stack #2906: a mounted flow answers one request and keeps no copy of what it fetched). Through either mount, no
//      item ever carries a validator the module did not set, and the ordinary mount's second batch answers 200 with its
//      bodies, never a 304 it did not ask for.
//   6. skydex live. One page of ADF findings, read 5 times, through the real proxy at bounds 8 and 1. The flow is
//      AOT-compiled first (prewarm-aot, as a release roll does), so its page time is its fetches, not the interpreter.
//      The node's debug line shows one http.request_batch per page read, at most <bound> in flight (more than one at
//      8). The pages carry the same records, and the median page time batched is below the sequential one.
import assert from "node:assert/strict";
import { execFileSync, spawn } from "node:child_process";
import { createHash } from "node:crypto";
import { copyFileSync, existsSync, mkdirSync, mkdtempSync, openSync, readdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import http from "node:http";
import net from "node:net";
import os from "node:os";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

const root = fileURLToPath(new URL("../", import.meta.url));
const explicitWork = process.argv[2];
const work = explicitWork || mkdtempSync(path.join(os.tmpdir(), "sdn-http-batch-e2e-"));
const GUEST = path.join(root, "sdn-server/internal/modulert/testdata/http-batch-guest/http-batch");
const PROGRAM = "com.digitalarsenal.tests.flows.http-batch";
const SKYDEX_PROGRAM = "com.digitalarsenal.flows.skydex-proxy";
const PLAIN = "/api/v1/batch-test";
const PROXY = "/api/v1/source/batch-test/records";
const SKYDEX = "/api/v1/source/skydex/records";
const STREAM = "application/vnd.sdn.flatbuffers.stream";
const SDK_VERSION = "0.19.0";

const sha256 = (bytes) => createHash("sha256").update(bytes).digest("hex");
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
let failures = 0;
const check = (ok, what) => {
  if (!ok) failures += 1;
  console.log(`${ok ? "PASS" : "FAIL"} ${what}`);
  return ok;
};

const skydexFlow = process.env.SKYDEX_PROXY_FLOW && path.resolve(process.env.SKYDEX_PROXY_FLOW);
if (!skydexFlow || !existsSync(path.join(skydexFlow, "runtime.wasm")) || !existsSync(path.join(skydexFlow, "flow.json"))) {
  console.error("SKYDEX_PROXY_FLOW must name the skydex proxy flow's directory (runtime.wasm, flow.json), rebuilt against the SDK that calls http.request_batch");
  process.exit(2);
}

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

function resolveOrBuildNodeBinary() {
  if (process.env.SDN_NODE_BINARY) {
    assert(existsSync(process.env.SDN_NODE_BINARY), `SDN_NODE_BINARY missing: ${process.env.SDN_NODE_BINARY}`);
    return process.env.SDN_NODE_BINARY;
  }
  const out = path.join(work, "spacedatanetwork");
  const env = { ...process.env, WASMEDGE_DIR: resolvePatchedWasmedgeDir() };
  for (const k of ["LIBRARY_PATH", "CPATH", "CGO_CFLAGS", "CGO_LDFLAGS", "WASMEDGE_LIB_DIR"]) delete env[k];
  execFileSync(path.join(root, "scripts/go-with-wasmedge.sh"), ["build", "-o", out, "./cmd/spacedatanetwork"], {
    cwd: path.join(root, "sdn-server"),
    env,
    stdio: "inherit",
  });
  return out;
}

// The SDK's canonical encoder of the data_proxy request grammar: SDM_PROXY_JS, or the published package.
function sdkProxyModulePath() {
  if (process.env.SDM_PROXY_JS) {
    assert(existsSync(process.env.SDM_PROXY_JS), `SDM_PROXY_JS missing: ${process.env.SDM_PROXY_JS}`);
    return path.resolve(process.env.SDM_PROXY_JS);
  }
  const packDir = path.join(work, "sdk-pack");
  mkdirSync(packDir, { recursive: true });
  const tarball = execFileSync("npm", ["pack", `space-data-module-sdk@${SDK_VERSION}`, "--pack-destination", packDir, "--silent"], {
    cwd: packDir,
    encoding: "utf8",
  }).trim().split("\n").pop();
  execFileSync("tar", ["-xzf", path.join(packDir, tarball), "-C", packDir, "package/src/proxy/index.js"]);
  return path.join(packDir, "package/src/proxy/index.js");
}
const { encodeProxyQuery } = await import(pathToFileURL(sdkProxyModulePath()).href);

const u32 = (bytes, at) => new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength).getUint32(at, true);
function frames(body) {
  const out = [];
  for (let at = 0; at < body.length; ) {
    const n = u32(body, at);
    if (at + 4 + n > body.length) throw new Error(`frame at byte ${at} declares ${n} bytes past the end`);
    out.push(body.subarray(at + 4, at + 4 + n));
    at += 4 + n;
  }
  return out;
}
const fileId = (frame) => Buffer.from(frame.subarray(4, 8)).toString("latin1");
// A page's data frames: every frame but the node's $SSG stream-signature trailer (stack #2414), which differs per answer.
const dataFrames = (page) => page.records.filter((frame) => fileId(frame) !== "$SSG");
const adfCount = (page) => page.records.filter((frame) => fileId(frame) === "$ADF").length;

// ---- the upstream: /item/<i>?delay=<ms> answers item-<i> (ETag "e<i>") after <ms>; /hang/<i> never answers --------
let arrivals = [];
let inFlight = 0;
let mostInFlight = 0;
const hanging = new Set();
const upstream = http.createServer((request, response) => {
  const url = new URL(request.url, "http://upstream");
  const hang = /^\/hang\/(\d+)$/.exec(url.pathname);
  if (hang) {
    hanging.add(response);
    response.on("close", () => hanging.delete(response));
    return;
  }
  const item = /^\/item\/(\d+)$/.exec(url.pathname);
  if (!item) {
    response.writeHead(404).end();
    return;
  }
  const index = Number(item[1]);
  const arrival = { index, url: request.url, at: Date.now(), done: 0, ifNoneMatch: request.headers["if-none-match"] || "", ifModifiedSince: request.headers["if-modified-since"] || "" };
  arrivals.push(arrival);
  inFlight += 1;
  mostInFlight = Math.max(mostInFlight, inFlight);
  setTimeout(() => {
    inFlight -= 1;
    arrival.done = Date.now();
    const etag = `"e${index}"`;
    if (arrival.ifNoneMatch === etag) {
      response.writeHead(304, { ETag: etag }).end();
      return;
    }
    response.writeHead(200, { "Content-Type": "text/plain", ETag: etag, "Cache-Control": "max-age=60" }).end(`item-${index}`);
  }, Number(url.searchParams.get("delay") || 0));
});
await new Promise((ok) => upstream.listen(0, "127.0.0.1", ok));
const upstreamUrl = `http://127.0.0.1:${upstream.address().port}`;
const resetUpstream = () => {
  arrivals = [];
  inFlight = 0;
  mostInFlight = 0;
};

// ---- node config, installed flows, capability approvals -----------------------------------------------------------
const nodeBinary = resolveOrBuildNodeBinary();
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
const admin = `http://127.0.0.1:${port.admin}`;

const approvals = [];
for (const [program, from] of [[PROGRAM, GUEST], [SKYDEX_PROGRAM, skydexFlow]]) {
  const dir = path.join(work, "flows", program);
  mkdirSync(dir, { recursive: true });
  for (const file of ["runtime.wasm", "flow.json"]) copyFileSync(path.join(from, file), path.join(dir, file));
  const moduleHash = sha256(readFileSync(path.join(dir, "runtime.wasm")));
  approvals.push({ module_hash: moduleHash, capability: "http", plugin_id: program, approved_at: new Date().toISOString(), approved_by: "http-request-batch.e2e", note: "stack #2391 E2E" });
}
const policyPath = path.join(work, "capability-policy.json");
writeFileSync(policyPath, JSON.stringify({ version: 1, approvals }, null, 1));
console.log(`PASS installed ${PROGRAM} (sha256 ${approvals[0].module_hash.slice(0, 16)}) and ${SKYDEX_PROGRAM} (sha256 ${approvals[1].module_hash.slice(0, 16)}, from ${skydexFlow})`);

const PARKED_BOOTSTRAP = "/ip4/127.0.0.1/tcp/9/p2p/16Uiu2HAmJLiU4PMyyJSRb1N2vrEP6TesdzVLZjGC9X56qLHb2khn";
function writeConfig(label, bound, skydex) {
  const batchConfig = { upstream_url: upstreamUrl };
  const config = {
    mode: "full",
    network: { listen: [`/ip4/127.0.0.1/tcp/${port.tcp}`, `/ip4/127.0.0.1/tcp/${port.ws}/ws`], bootstrap: [PARKED_BOOTSTRAP], max_connections: 128, enable_relay: false, dht_server: false },
    storage: { path: path.join(work, `data-${label}`), max_size: "1GiB" },
    setup: { data_path: work },
    admin: { enabled: true, listen_addr: `127.0.0.1:${port.admin}`, require_auth: true, local_console: true, tls_enabled: false, ipfs_api_url: `http://127.0.0.1:${port.kubo}`, ipfs_gateway_url: `http://127.0.0.1:${port.gateway}` },
    asset_pins: { enabled: false, kubo_repo_path: path.join(work, "kubo") },
    peers: { enable_dht: false, enable_mdns: false, trusted_peers: [] },
    schemas: { validate: true, strict: false },
    publishing: { enabled: true, allowed_schemas: [], local_publish_addr: `127.0.0.1:${port.lane}`, max_record_bytes: 10 << 20 },
    ingest: { enabled: false, spacetrack_enabled: false, udl_enabled: false },
    modules: bound ? { http_batch_concurrency: bound } : {},
    flows: {
      enabled: true,
      storage_path: path.join(work, "flows"),
      mounts: [
        { path: PLAIN, flow: PROGRAM, pool: 1, config: batchConfig },
        { path: PROXY, flow: PROGRAM, pool: 1, config: batchConfig },
        ...(skydex ? [{ path: SKYDEX, flow: SKYDEX_PROGRAM, pool: 1 }] : []),
      ],
      services: [],
    },
    update: { enabled: false },
  };
  writeFileSync(path.join(work, "config.json"), JSON.stringify(config, null, 1));
}

// --debug: the http capability logs each http.request_batch (requests, bound, most in flight, overtaken pairs) at Debug.
const env = { ...process.env, SDN_MODULE_CAPABILITY_POLICY_PATH: policyPath };
delete env.SDN_MODULE_SIGNATURE_ENFORCE;
let child = null;
let logPath = "";
async function boot(label, bound, skydex) {
  // A store per boot: validators one boot books (source-metrics.db beside the store) never reach the next.
  writeConfig(label, bound, skydex);
  logPath = path.join(work, `sdn-${label}.log`);
  child = spawn(nodeBinary, ["daemon", "--allow-multi-daemon", "--debug", "--config", path.join(work, "config.json")], { cwd: work, env, stdio: ["ignore", openSync(logPath, "a"), openSync(logPath, "a")] });
  const t0 = Date.now();
  for (;;) {
    if (child.exitCode !== null) throw new Error(`node exited (${child.exitCode}) at boot; see ${logPath}`);
    try {
      const r = await fetch(`${admin}${PLAIN}?n=1&step=0`);
      if (r.status === 200) return;
    } catch {
      /* not listening yet */
    }
    if (Date.now() - t0 > 120_000) throw new Error(`node not serving ${PLAIN} after 120 s; see ${logPath}`);
    await sleep(500);
  }
}
async function stopNode() {
  if (!child || child.exitCode !== null) return;
  child.kill("SIGTERM");
  for (let i = 0; i < 40 && child.exitCode === null; i += 1) await sleep(250);
  if (child.exitCode === null) child.kill("SIGKILL");
  for (let i = 0; i < 40 && child.exitCode === null; i += 1) await sleep(250);
}

// One batch through a mount: the guest's lines, the upstream's view of it, and the wall time.
async function batch(mount, query) {
  resetUpstream();
  const t0 = performance.now();
  const r = await fetch(`${admin}${mount}?${query}`);
  const text = await r.text();
  const ms = Math.round(performance.now() - t0);
  assert.equal(r.status, 200, `${mount}?${query}: HTTP ${r.status}: ${text.slice(0, 300)}`);
  const lines = text.trimEnd().split("\n").map((line) => {
    const [index, status, retrievedMs, url, body, ...error] = line.split(" ");
    return { index: Number(index), status: Number(status), retrievedMs: Number(retrievedMs), url, body, error: error.join(" ") };
  });
  const seen = [...arrivals];
  return { lines, arrivals: seen, mostInFlight, ms, completion: [...seen].sort((a, b) => a.done - b.done || a.index - b.index).map((a) => a.index) };
}

const batchLines = (log) => [...log.matchAll(/http\.request_batch: (\d+) requests, bound (\d+), at most (\d+) in flight, (\d+) pairs completed out of request order, (\d+) ms/g)]
  .map((m) => ({ requests: Number(m[1]), bound: Number(m[2]), most: Number(m[3]), overtaken: Number(m[4]), ms: Number(m[5]) }));

async function skydexPage(label, bound) {
  const query = encodeProxyQuery({ SCHEMA_NAME: "ADF", LIMIT: 20 });
  const before = batchLines(readFileSync(logPath, "utf8")).length;
  const times = [];
  let body = null;
  for (let round = 0; round < 5; round += 1) {
    const t0 = performance.now();
    const r = await fetch(`${admin}${SKYDEX}?${query}`, { headers: { Accept: STREAM } });
    const bytes = new Uint8Array(await r.arrayBuffer());
    times.push(Math.round(performance.now() - t0));
    assert.equal(r.status, 200, `skydex page at bound ${bound}: HTTP ${r.status}: ${Buffer.from(bytes.subarray(0, 300)).toString()}`);
    body = bytes;
  }
  await sleep(300);
  const calls = batchLines(readFileSync(logPath, "utf8")).slice(before);
  const records = frames(body);
  times.sort((a, b) => a - b);
  return { label, bound, times, median: times[2], calls, records };
}

const results = {};
try {
  // The skydex flow AOT-compiled first, as a release roll prewarms it (prewarm-aot): interpreted, parsing a page's
  // files costs seconds and hides the fetch time this compares.
  writeConfig("default", 0, true);
  const prewarm = execFileSync(nodeBinary, ["prewarm-aot", "--config", path.join(work, "config.json"), "--flow", SKYDEX_PROGRAM],
    { cwd: work, env, encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] });
  const prewarmed = prewarm.split("\n").find((line) => line.includes(`flow ${SKYDEX_PROGRAM}:`)) ?? "";
  check(/\((compiled|already present)\)/.test(prewarmed), `prewarm-aot ${SKYDEX_PROGRAM}: ${prewarmed.trim().replace(/^flow \S+: /, "") || prewarm.trim().split("\n").pop()}`);
  for (const [label, bound, skydex] of [["default", 0, true], ["bound-4", 4, false], ["bound-1", 1, true]]) {
    await boot(label, bound, skydex);
    const want = bound || 8;
    console.log(`\n== boot ${label}: modules.http_batch_concurrency ${bound || "unset"} (bound ${want})`);

    // 1, 2: request order under reverse completion; the bound.
    const b12 = await batch(PLAIN, "n=12&step=100");
    const ordered = b12.lines.length === 12 && b12.lines.every((l, i) => l.index === i && l.status === 200 && l.body === `item-${i}` && l.url === `${upstreamUrl}/item/${i}?delay=${(11 - i) * 100}`);
    const reversed = b12.completion.some((index, k) => k > 0 && index < b12.completion[k - 1]);
    check(ordered && (want === 1 || reversed),
      `[${label}] N=12: lines answer requests 0..11 in order (item-0 .. item-11, URL and status 200 each) while the upstream completed them in the order ${b12.completion.join(",")}`);
    const firstArrivals = b12.arrivals.slice(0, want).map((a) => a.index).sort((x, y) => x - y);
    check(b12.mostInFlight === want && firstArrivals.every((index, k) => index === k),
      `[${label}] bound ${want}: the upstream held at most ${b12.mostInFlight} in flight; the first ${want} to arrive were requests ${firstArrivals.join(",")}`);

    // 3: timing.
    const b8 = await batch(PLAIN, "n=8&step=150");
    results[label] = b8.ms;
    const timely = want === 1 ? b8.ms >= 4200 : b8.ms < 2600;
    check(timely && b8.lines.every((l, i) => l.body === `item-${i}`),
      `[${label}] N=8, step 150 (4200 ms of upstream delay): ${b8.ms} ms at bound ${want}${want === 1 ? " (sequential)" : " (batched)"}`);

    if (label === "default") {
      // 5: exact headers through both mounts (stack #2906).
      const proxyFirst = await batch(PROXY, "n=4&step=5");
      const plainFirst = await batch(PLAIN, "n=4&step=5");
      const plainSecond = await batch(PLAIN, "n=4&step=5");
      const proxySecond = await batch(PROXY, "n=4&step=5");
      const bare = (b) => b.arrivals.length === 4 && b.arrivals.every((a) => !a.ifNoneMatch && !a.ifModifiedSince);
      check(bare(plainFirst) && bare(plainSecond) && plainSecond.lines.every((l) => l.status === 200 && l.body === `item-${l.index}`),
        `ordinary mount: no batch item carries If-None-Match or If-Modified-Since, and the second batch answers 200 with its bodies (request-driven exact headers, stack #2906)`);
      check(bare(proxyFirst) && bare(proxySecond) && proxySecond.lines.every((l) => l.status === 200 && l.body === `item-${l.index}`),
        `data_proxy mount: no batch item carries If-None-Match or If-Modified-Since, before or after the ordinary mount's batches (exact headers, a9714d12)`);
      // 4: one request fails alone.
      const hung = await batch(PROXY, "n=4&step=0&hang=1&timeout=500");
      const others = hung.lines.filter((l) => l.index !== 1);
      check(hung.lines[1].status === 0 && hung.lines[1].error === "timeout: timed out after 500 ms" && hung.lines[1].url === `${upstreamUrl}/hang/1` &&
        others.every((l) => l.status === 200 && l.body === `item-${l.index}`),
        `request 1 hangs past TIMEOUT_MS 500: it answers STATUS 0 "${hung.lines[1].error}" for ${hung.lines[1].url}; requests 0, 2, 3 answer ${others.map((l) => `${l.status} ${l.body}`).join(", ")} (batch ${hung.ms} ms)`);
      for (const response of hanging) response.destroy();

    }

    // 6: skydex live.
    if (skydex) {
      const page = await skydexPage(label, want);
      results[`skydex-${label}`] = page;
      const fetchCalls = page.calls.filter((c) => c.requests > 1);
      const aot = /Flow "com\.digitalarsenal\.flows\.skydex-proxy" loaded lazily at \S+ \(pool \d+, aot true/.test(readFileSync(logPath, "utf8"));
      check(aot && fetchCalls.length >= 5 && fetchCalls.every((c) => c.bound === want && c.most <= want && (want === 1 || c.most > 1)),
        `[${label}] skydex (AOT ${aot}): ${adfCount(page)} $ADF records per page (${page.records.map(fileId).filter((id, i, all) => all.indexOf(id) === i).join(", ")} frames); ${fetchCalls.length} http.request_batch calls over 5 pages, ` +
        `${fetchCalls.map((c) => `${c.requests} requests ${c.most} in flight ${c.overtaken} overtaken ${c.ms} ms`).join("; ")}; page times ${page.times.join(", ")} ms`);
    }
    await stopNode();
  }

  const fast = results["skydex-default"];
  const slow = results["skydex-bound-1"];
  const sizes = (p) => dataFrames(p).map((r) => r.length).join(",");
  check(dataFrames(fast).length === dataFrames(slow).length && sizes(fast) === sizes(slow),
    `skydex: the same page at bounds 8 and 1 (${adfCount(fast)} $ADF records, data frame sizes equal${dataFrames(fast).every((r, i) => Buffer.compare(Buffer.from(r), Buffer.from(dataFrames(slow)[i])) === 0) ? ", bytes equal" : ""})`);
  check(fast.median < slow.median,
    `skydex page time: median ${fast.median} ms batched (bound 8) vs ${slow.median} ms sequential (bound 1); test flow N=8: ${results.default} ms (8), ${results["bound-4"]} ms (4), ${results["bound-1"]} ms (1)`);
} finally {
  await stopNode();
  for (const response of hanging) response.destroy();
  upstream.close();
  if (!explicitWork && failures === 0) rmSync(work, { recursive: true, force: true });
}

if (failures) {
  console.log(`\nHTTP-REQUEST-BATCH-E2E FAIL: ${failures} check(s); work dir ${work}`);
  process.exit(1);
}
console.log("\nHTTP-REQUEST-BATCH-E2E PASS: http.request_batch answers in request order under out-of-order completion, honours modules.http_batch_concurrency (8 by default), fails a request alone, keeps a data_proxy's exact headers per item, and pages the real skydex proxy batched faster than sequential with the same records");
