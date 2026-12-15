#!/usr/bin/env node
// A scheduled tick the retrieval gate refuses waits for the publisher window's own remaining time, never a fixed
// 15 s recheck past its deadline (stack #2459).
//
// The real node runs the source-proxy test guest's `refresh` probe as a flow service, mounted as a data_proxy, against
// a loopback upstream. Two boots, scaled from host-01's dsn-now (60 s probe, 1m window: every run took 15.3 s). The
// ledger keeps attempts to the whole second, so a window closes at <attempt second> + window:
//   A. interval 20 s, window 20950 ms. A tick lands up to 950 ms inside the window, which its wait (a twentieth of the
//      interval, 1 s) covers: it waits for the window to close, to the millisecond, then runs, and no cycle is lost.
//   B. interval 1 s, window 2500 ms. The tick after a run lands well over a second inside the window, which no wait
//      inside the 50 ms bound can cover: it is skipped at once.
// Each boot checks that no cron run outlasts its wait bound by a second, where before the fix a gated tick lasted 15 s
// (the recheck), and that every wait for the window is within its deadline.
//
//   node scripts/flow-window-wait.e2e.mjs          (SDN_NODE_BINARY=<built node> to skip the build)
import assert from "node:assert/strict";
import { execFileSync, spawn } from "node:child_process";
import { createHash } from "node:crypto";
import { copyFileSync, existsSync, mkdirSync, mkdtempSync, openSync, readdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import http from "node:http";
import net from "node:net";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const GUEST = path.join(root, "sdn-server/internal/sources/testdata/source-proxy-guest/source-proxy");
const PROGRAM = "com.digitalarsenal.tests.flows.source-proxy";
const RECORDS = "/api/v1/source/test-proxy/records";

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

const freePort = () =>
  new Promise((ok, fail) => {
    const s = net.createServer();
    s.once("error", fail);
    s.listen(0, "127.0.0.1", () => {
      const { port } = s.address();
      s.close(() => ok(port));
    });
  });

// A Go time.Duration string ("52.1ms", "15.003s", "1m2.5s", "812µs") in milliseconds.
function goDurationMs(text) {
  const unit = { h: 3_600_000, m: 60_000, s: 1000, ms: 1, us: 1e-3, "µs": 1e-3, ns: 1e-6 };
  let ms = 0;
  for (const [, value, u] of text.matchAll(/([0-9.]+)(h|ms|m|s|us|µs|ns)/g)) ms += Number(value) * unit[u];
  return ms;
}

const work = mkdtempSync(path.join(os.tmpdir(), "flow-window-wait-e2e-"));
const nodeBinary = resolveOrBuildNodeBinary(work);

// The loopback upstream: the probe asks /revision, and it never changes.
const probes = [];
const upstream = http.createServer((request, response) => {
  const url = new URL(request.url, "http://upstream");
  if (request.method === "GET" && url.pathname === "/revision") {
    probes.push(performance.now());
    response.writeHead(200, { "Content-Type": "text/plain", ETag: '"rev-r1"' });
    response.end("r1");
    return;
  }
  response.writeHead(404, { "Content-Type": "text/plain" });
  response.end("not found");
});
await new Promise((ok) => upstream.listen(0, "127.0.0.1", ok));
const upstreamUrl = `http://127.0.0.1:${upstream.address().port}`;

async function boot(label, interval, window) {
  const dir = path.join(work, label);
  const flowDir = path.join(dir, "flows", PROGRAM);
  mkdirSync(flowDir, { recursive: true });
  for (const file of ["runtime.wasm", "flow.json"]) copyFileSync(path.join(GUEST, file), path.join(flowDir, file));
  const moduleHash = sha256(readFileSync(path.join(flowDir, "runtime.wasm")));
  const policyPath = path.join(dir, "capability-policy.json");
  writeFileSync(policyPath, JSON.stringify({
    version: 1,
    approvals: ["http", "storage_write"].map((capability) => ({
      module_hash: moduleHash, capability, plugin_id: PROGRAM, approved_at: new Date().toISOString(),
      approved_by: "flow-window-wait.e2e", note: "stack #2459 E2E test guest",
    })),
  }, null, 1));
  const port = { tcp: await freePort(), ws: await freePort(), admin: await freePort(), lane: await freePort(), kubo: await freePort(), gateway: await freePort() };
  const proxyConfig = { upstream_url: upstreamUrl, source_id: "test-proxy" };
  const config = {
    mode: "full",
    network: {
      listen: [`/ip4/127.0.0.1/tcp/${port.tcp}`, `/ip4/127.0.0.1/tcp/${port.ws}/ws`],
      bootstrap: ["/ip4/127.0.0.1/tcp/9/p2p/16Uiu2HAmJLiU4PMyyJSRb1N2vrEP6TesdzVLZjGC9X56qLHb2khn"],
      max_connections: 128,
      enable_relay: false,
      dht_server: false,
    },
    storage: { path: path.join(dir, "data"), max_size: "1GiB" },
    setup: { data_path: dir },
    admin: {
      enabled: true,
      listen_addr: `127.0.0.1:${port.admin}`,
      require_auth: true,
      local_console: true,
      tls_enabled: false,
      ipfs_api_url: `http://127.0.0.1:${port.kubo}`,
      ipfs_gateway_url: `http://127.0.0.1:${port.gateway}`,
    },
    asset_pins: { enabled: false, kubo_repo_path: path.join(dir, "kubo") },
    peers: { enable_dht: false, enable_mdns: false, trusted_peers: [] },
    schemas: { validate: true, strict: false },
    publishing: { enabled: true, allowed_schemas: [], local_publish_addr: `127.0.0.1:${port.lane}`, max_record_bytes: 10 << 20 },
    ingest: { enabled: false, spacetrack_enabled: false, udl_enabled: false },
    flows: {
      enabled: true,
      storage_path: path.join(dir, "flows"),
      first_fire_when_due: true,
      // Mounted too, so the service is a data_proxy and its probe writes the source's $DSR as on host-01.
      mounts: [{ path: RECORDS, flow: PROGRAM, pool: 1, config: proxyConfig }],
      services: [{ flow: PROGRAM, intervals: { refresh: interval }, retrieval_interval: window, config: proxyConfig }],
    },
    update: { enabled: false },
  };
  writeFileSync(path.join(dir, "config.json"), JSON.stringify(config, null, 1));
  const logPath = path.join(dir, "sdn.log");
  const env = { ...process.env, SDN_MODULE_CAPABILITY_POLICY_PATH: policyPath };
  delete env.SDN_MODULE_SIGNATURE_ENFORCE;
  const child = spawn(nodeBinary, ["daemon", "--allow-multi-daemon", "--config", path.join(dir, "config.json")], {
    cwd: dir,
    env,
    stdio: ["ignore", openSync(logPath, "a"), openSync(logPath, "a")],
  });
  return { child, logPath, admin: `http://127.0.0.1:${port.admin}` };
}

async function stop(child) {
  if (child.exitCode !== null) return;
  child.kill("SIGTERM");
  for (let i = 0; i < 40 && child.exitCode === null; i += 1) await sleep(250);
  if (child.exitCode === null) child.kill("SIGKILL");
  for (let i = 0; i < 40 && child.exitCode === null; i += 1) await sleep(250);
}

async function run(label, interval, window, intervalMs, observeMs) {
  probes.length = 0;
  const node = await boot(label, interval, window);
  try {
    const t0 = Date.now();
    for (;;) {
      if (node.child.exitCode !== null) throw new Error(`node exited (${node.child.exitCode}); see ${node.logPath}`);
      if (probes.length > 0) break;
      if (Date.now() - t0 > 240_000) throw new Error(`no probe reached the upstream in 240 s; see ${node.logPath}`);
      await sleep(250);
    }
    const first = probes.length;
    await sleep(observeMs);
    const log = readFileSync(node.logPath, "utf8");
    const runs = [...log.matchAll(/Plugin "[^"]*source-proxy" cron "refresh" end status=(\S+) .*?duration=(\S+) /g)]
      .map(([, status, duration]) => ({ status, ms: goDurationMs(duration) }));
    const waits = [...log.matchAll(/trigger "refresh" waited (\S+) for its window to close and runs/g)].map(([, d]) => goDurationMs(d));
    const skips = [...log.matchAll(/trigger "refresh" skipped \(([^\n]*)\)/g)].map(([, reason]) => reason);
    const backoff = skips.filter((r) => /backoff window/.test(r)).length;
    const observed = probes.slice(first - 1);
    const gaps = observed.slice(1).map((t, i) => t - observed[i]);
    const deadlineMs = intervalMs / 20;
    const longest = Math.max(0, ...runs.map((r) => r.ms));
    console.log(`  ${label}: ${runs.length} cron runs (longest ${longest.toFixed(1)} ms), ${waits.length} waited [${waits.map((w) => w.toFixed(1)).join(", ")}] ms, ` +
      `${skips.length} skipped, ${observed.length} probes in ${observeMs / 1000} s, gaps [${gaps.map((g) => (g / 1000).toFixed(3)).join(", ")}] s`);
    if (skips.length) console.log(`  ${label}: e.g. skipped (${skips[skips.length - 1]})`);
    check(runs.length >= 3 && longest < deadlineMs + 1000,
      `${label}: no cron run outlasts its ${deadlineMs} ms wait bound by 1 s (${runs.length} runs, longest ${longest.toFixed(1)} ms; ` +
        `a gated tick took 15 s before #2459)`);
    check(waits.every((w) => w <= deadlineMs + 50),
      `${label}: every wait for the window is within the ${deadlineMs} ms deadline, a twentieth of the interval (${waits.length} waits, longest ${Math.max(0, ...waits).toFixed(1)} ms)`);
    check(backoff === 0, `${label}: no failure backoff (${backoff} backoff refusals)`);
    return { runs, waits, skips, observed, gaps };
  } finally {
    await stop(node.child);
  }
}

let failed = null;
try {
  const a = await run("A interval 20s, window 20950ms", "20s", "20950ms", 20000, 85_000);
  // The boot's first fire is not a tick, so the first tick may land past its 1 s wait; every later one waits.
  const ranLate = a.gaps.filter((g) => g > 20000 + 1000 + 250).length;
  check(a.waits.length >= 2 && a.waits.every((w) => w > 0) && ranLate <= 1 && a.observed.length >= 4,
    `A: a tick that lands inside the window waits for it to close and runs (${a.waits.length} waited and ran, ` +
      `${a.observed.length} probes, ${ranLate} gap past interval + wait; before #2459 each such tick waited 15 s)`);
  const b = await run("B interval 1s, window 2500ms", "1s", "2500ms", 1000, 14_000);
  const atOnce = b.skips.filter((r) => /the window closes .* after this tick's wait of/.test(r)).length;
  check(atOnce >= 3 && b.observed.length >= 4 && b.gaps.every((g) => g >= 1900 && g < 3200),
    `B: a tick whose window closes past its 50 ms wait is skipped at once (${atOnce} such skips), and the probe keeps a ` +
      `2-3 s cadence (${b.observed.length} probes, gaps ${(Math.min(...b.gaps) / 1000).toFixed(3)}-${(Math.max(...b.gaps) / 1000).toFixed(3)} s)`);
} catch (error) {
  failed = error;
} finally {
  upstream.close();
}
if (failed) {
  console.log(`FAIL ${failed.stack || failed}`);
  console.log(`  logs kept in ${work}`);
  process.exit(1);
}
if (failures > 0) {
  console.log(`\nFLOW-WINDOW-WAIT-E2E FAIL: ${failures} check(s); logs kept in ${work}`);
  process.exit(1);
}
rmSync(work, { recursive: true, force: true });
console.log("\nFLOW-WINDOW-WAIT-E2E PASS: a gated scheduled tick waits only for the window's own remaining time, within its deadline, or is skipped at once");
