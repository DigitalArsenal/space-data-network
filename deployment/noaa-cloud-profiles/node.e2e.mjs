// Signed NOAA service -> scratch SDN node -> real NOAA upstreams -> sdn-js.
import assert from "node:assert/strict";
import { execFileSync, spawn } from "node:child_process";
import { createHash } from "node:crypto";
import { once } from "node:events";
import { mkdtemp, open, rm, writeFile } from "node:fs/promises";
import { createRequire } from "node:module";
import net from "node:net";
import os from "node:os";
import path from "node:path";
import { setTimeout as sleep } from "node:timers/promises";
import { fileURLToPath, pathToFileURL } from "node:url";
import { endpoint, source, stage } from "./stage.mjs";

const clientDir = fileURLToPath(new URL("../../sdn-js", import.meta.url));
const require = createRequire(path.join(clientDir, "package.json"));
const { build } = await import(pathToFileURL(require.resolve("esbuild")));
const { ByteBuffer } = require("flatbuffers");
const { qrpFilterOp } = require("spacedatastandards.org/lib/js/QRP/main.js");
const { dsrStatus } = require("spacedatastandards.org/lib/js/DSR/main.js");
const { WXF, wxfVariable, wxfLevelKind } = require("spacedatastandards.org/lib/js/WXF/main.js");
assert(process.env.SDN_NODE_BINARY && process.argv[2], "Set SDN_NODE_BINARY and supply the built modules checkout");
const work = await mkdtemp(path.join(os.tmpdir(), "sdn-noaa-e2e-"));
const bundle = path.join(work, "client.mjs");
await build({
  stdin: {
    contents:
      'export { SourceClient } from "./src/transport/sources.ts"; export { HttpTransport } from "./src/transport/http.ts";',
    resolveDir: clientDir,
    loader: "ts",
  },
  bundle: true,
  format: "esm",
  platform: "node",
  outfile: bundle,
});
const { SourceClient, HttpTransport } = await import(pathToFileURL(bundle));
const install = path.join(work, "install");
const flows = await stage(path.resolve(process.argv[2]), install);

async function port() {
  const socket = net.createServer().listen(0, "127.0.0.1");
  await once(socket, "listening");
  const { port } = socket.address();
  await new Promise((resolve) => socket.close(resolve));
  return port;
}
const admin = `127.0.0.1:${await port()}`;
const config = {
  mode: "full",
  network: {
    listen: [`/ip4/127.0.0.1/tcp/${await port()}`, `/ip4/127.0.0.1/tcp/${await port()}/ws`],
    bootstrap: ["/ip4/127.0.0.1/tcp/9/p2p/16Uiu2HAmJLiU4PMyyJSRb1N2vrEP6TesdzVLZjGC9X56qLHb2khn"],
    max_connections: 128,
    enable_relay: false,
    dht_server: false,
  },
  storage: { path: path.join(work, "data"), max_size: "1GiB" },
  setup: { data_path: work },
  admin: {
    enabled: true,
    listen_addr: admin,
    require_auth: true,
    local_console: true,
    tls_enabled: false,
    ipfs_api_url: `http://127.0.0.1:${await port()}`,
    ipfs_gateway_url: `http://127.0.0.1:${await port()}`,
  },
  asset_pins: { enabled: false, kubo_repo_path: path.join(work, "kubo") },
  peers: { enable_dht: false, enable_mdns: false, trusted_peers: [] },
  schemas: { validate: true, strict: false },
  publishing: { enabled: true, local_publish_addr: `127.0.0.1:${await port()}`, max_record_bytes: 10 << 20 },
  ingest: { enabled: false, spacetrack_enabled: false, udl_enabled: false },
  flows: { ...flows, storage_path: path.join(install, "flows") },
  update: { enabled: false },
};
const configPath = path.join(work, "config.json");
await writeFile(configPath, JSON.stringify(config));
const log = await open(path.join(work, "node.log"), "wx");
const binary = path.resolve(process.env.SDN_NODE_BINARY);
const nodeOptions = {
  cwd: work,
  stdio: ["ignore", log.fd, log.fd],
  env: {
    HOME: work,
    PATH: process.env.PATH,
    SDN_MODULE_CAPABILITY_POLICY_PATH: path.join(install, "capability-policy.json"),
  },
};
// --config discovers timer services. HTTP mounts must be named explicitly.
execFileSync(binary, ["prewarm-aot", "--config", configPath, "--flow", flows.mounts[0].flow], nodeOptions);
const node = spawn(binary, ["daemon", "--allow-multi-daemon", "--config", configPath], nodeOptions);
await once(node, "spawn");
await log.close();
async function poll(label, fn, ms = 60000) {
  const until = Date.now() + ms;
  while (Date.now() < until && node.exitCode === null && node.signalCode === null) {
    const result = await fn();
    if (result) return result;
    await sleep(500);
  }
  throw new Error(`Could not verify ${label}`);
}

const base = `http://${admin}`;
// A forwarded request cannot inherit local-console authority.
const remote = { Origin: "https://spaceaware.io", "X-Forwarded-For": "203.0.113.9" };
const transport = new HttpTransport(base, undefined, { credentials: "omit" });
const client = new SourceClient({
  async request(route, init, options) {
    const response = await transport.request(route, { ...init, headers: { ...init.headers, ...remote } }, options);
    assert.equal(response.headers.get("access-control-allow-origin"), "*");
    assert.equal(response.headers.getSetCookie().length, 0);
    return response;
  },
});
const asOf = process.env.NOAA_TEST_ASOF ? Date.parse(process.env.NOAA_TEST_ASOF) : Date.now();
const valid = BigInt(
  process.env.NOAA_TEST_VALID ? Date.parse(process.env.NOAA_TEST_VALID) : Math.ceil(asOf / 3600000) * 3600000,
);
async function forecast(model, grid, method) {
  console.log(new Date().toISOString(), "Requesting", method, model);
  const { records, page, status, etag, cacheControl } = await client.querySource(
    source,
    {
      SCHEMA_NAME: "WXF",
      FROM_EPOCH_MS: valid,
      TO_EPOCH_MS: valid,
      FILTERS: [
        { FIELD: "GRID", VALUE: grid },
        { FIELD: "INIT_TIME_MS", OP: qrpFilterOp.Lte, VALUE: String(asOf) },
        { FIELD: "MODEL_ID", VALUE: model },
      ],
    },
    { method },
  );
  assert.equal(status, 200);
  assert.equal(page.SCHEMA_NAME, "WXF");
  assert.equal(page.FILE_IDENTIFIER, "$WXF");
  assert.equal(page.ETAG, etag);
  const digest = createHash("sha256");
  for (const bytes of records) {
    const length = Buffer.alloc(4);
    length.writeUInt32LE(bytes.length);
    digest.update(length).update(bytes);
  }
  assert.equal(etag, '"' + digest.digest("hex") + '"');
  // SourceRecordsCacheDefaults applies to GET and HEAD. The POST body is private to its caller.
  if (method === "GET")
    assert.match(cacheControl, /^public, max-age=\d+, stale-while-revalidate=\d+, stale-if-error=86400$/);
  else assert.doesNotMatch(cacheControl ?? "", /public/);
  const variables = new Set([wxfVariable.CloudWaterMixingRatio, wxfVariable.CloudIceMixingRatio]);
  if (model === "gfs") variables.add(wxfVariable.TotalCloudCover);
  const side = model === "gfs" ? 96 : 80;
  const missing = new Set([...variables].flatMap((v) => Array.from({ length: 84 }, (_, i) => `${v}/${125 + 250 * i}`)));
  let init;
  for (const bytes of records) {
    const bb = new ByteBuffer(bytes);
    assert(WXF.bufferHasIdentifier(bb));
    const row = WXF.getRootAsWXF(bb);
    init ??= row.INIT_TIME_MS();
    assert.equal(row.INIT_TIME_MS(), init);
    assert.equal(row.VALID_TIME_MS(), valid);
    assert.equal(row.RETRIEVED_AT(), page.AS_OF_MS);
    assert.equal(row.MODEL_ID(), model);
    assert.equal(row.DATASET_ID(), source);
    assert.match(row.CITATION(), /NOAA/);
    assert.equal(row.LEVEL_KIND(), wxfLevelKind.HeightAboveEllipsoid);
    assert(missing.delete(`${row.VARIABLE()}/${row.LEVEL_VALUE()}`));
    assert.equal(row.GRID().NLAT(), side);
    assert.equal(row.GRID().NLON(), side);
    assert.equal(row.valuesLength(), side * side);
  }
  assert.equal(missing.size, 0);
  const iso = (ms) => new Date(Number(ms)).toISOString();
  console.log(
    `${method} ${model} forecast run ${iso(init)}, valid ${iso(valid)}, retrieved ${iso(page.AS_OF_MS)}, ${records.length} $WXF records`,
  );
}

let passed = false;
try {
  await poll("node", async () => (await fetch(base + "/api/node/info").catch(() => null))?.ok, 240000);
  const bad = await poll(
    "proxy",
    async () => {
      const response = await fetch(base + endpoint + "/records?schema_name=WXF", { headers: remote });
      return response.status === 503 ? null : response;
    },
    120000,
  );
  const preflight = await fetch(base + endpoint + "/records", {
    method: "OPTIONS",
    headers: { ...remote, "Access-Control-Request-Method": "POST", "Access-Control-Request-Headers": "content-type" },
  });
  assert.ok(preflight.ok);
  assert.equal(preflight.headers.get("access-control-allow-origin"), "*");
  assert.match(preflight.headers.get("access-control-allow-methods"), /POST/);
  const adminOnly = await fetch(base + "/api/accounts", { headers: remote });
  assert.ok([401, 403].includes(adminOnly.status));
  assert.equal(bad.status, 400);
  assert.equal(bad.headers.get("access-control-allow-origin"), "*");
  await forecast("gfs", "57,-138", "GET");
  await forecast("hrrr-ak", "57,-138", "POST");
  await forecast("hrrr-conus", "39,-76", "GET");
  const meta = await poll("$DSR", () => client.getSource(source));
  const [{ dsr }] = meta.sources;
  assert.equal(dsr.SOURCE_ID, source);
  assert.equal(dsr.STATUS, dsrStatus.OK);
  assert.match(dsr.REVISION, /^\d{10}$/);
  assert.equal(dsr.SERVED_TYPES[0].SCHEMA_CODE, "WXF");
  assert.equal(dsr.REFRESH_CADENCE_S, 900);
  assert.equal((await client.getSource(source, { ifNoneMatch: meta.etag })).status, 304);
  const catalog = await poll("catalog", async () => {
    const result = await fetch(base + "/api/v1/catalog").then((r) => r.json());
    return result.catalog_cached ? null : result;
  });
  const counts = Object.fromEntries(catalog.schemas.map((s) => [s.name, s.record_count]));
  assert.equal(counts["DSR.fbs"], 1);
  assert.equal(counts["WXF.fbs"] ?? 0, 0);
  assert.ok(counts["PNM.fbs"] > 0);
  console.log(`NOAA source revision ${dsr.REVISION}. Node holds one $DSR and zero $WXF records.`);
  passed = true;
} finally {
  if (node.exitCode === null && node.signalCode === null) {
    const exited = once(node, "exit");
    node.kill("SIGTERM");
    const timeout = setTimeout(() => node.kill("SIGKILL"), 10000);
    await exited;
    clearTimeout(timeout);
  }
  if (passed) await rm(work, { recursive: true });
  else console.error(`Scratch node logs retained in ${work}`);
}
