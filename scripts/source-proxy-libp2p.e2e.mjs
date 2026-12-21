#!/usr/bin/env node
// Two-node libp2p source proxy E2E (stack #2388):
//   - Scratch Node A: native Go spacedatanetwork daemon serving the committed
//     source-proxy WASM data_proxy flow over both HTTP and libp2p /sdn/source/1.
//   - Scratch Node B: real sdn-js SDNNode dialing Node A over libp2p
//     WebSocket + Noise + Yamux using SourceClient + Libp2pSourceTransport.
//
// Proves:
//   1. getSources() over /sdn/source/1 returns $DSR bytes byte-identical to
//      Node A's HTTP GET /api/v1/source (plus ETag, Cache-Control, and 304).
//   2. getSource('test-proxy') over /sdn/source/1 returns $DSR bytes
//      byte-identical to HTTP GET /api/v1/source/test-proxy; missing -> null.
//   3. querySource('test-proxy', { SCHEMA_NAME: 'OMM', LIMIT: 3 }, { method: 'GET' })
//      verifies Node A's ML-DSA-65 $SSG signature over the exact target and
//      returns covered ($QRP Page + 3 $OMM) bytes byte-identical to HTTP GET
//      (plus ETag, Cache-Control, and If-None-Match -> 304).
//   4. querySource('test-proxy', { SCHEMA_NAME: 'OMM', LIMIT: 2 }, { method: 'POST' })
//      sends a size-prefixed $QRP Request body over /sdn/source/1, verifies
//      $SSG, and returns covered bytes byte-identical to HTTP POST.
//   5. Flow-parsed errors (SCHEMA_NAME: 'CAT' -> 404 not-found) and host route
//      confinement (/api/v1/catalog -> 404, POST /api/v1/source -> 405).
//   6. Zero $OMM records stored on Node A (pure pass-through).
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
const work = explicitWork || mkdtempSync(path.join(os.tmpdir(), "sdn-source-proxy-libp2p-e2e-"));
const SDS_PIN = process.env.SDS_PIN || path.join(root, "sdn-js/node_modules/spacedatastandards.org");
const GUEST = path.join(root, "sdn-server/internal/sources/testdata/source-proxy-guest");
const PROGRAM = "com.digitalarsenal.tests.flows.source-proxy";
const RECORDS = "/api/v1/source/test-proxy/records";
const STREAM = "application/vnd.sdn.flatbuffers.stream";

const sha256 = (bytes) => createHash("sha256").update(bytes).digest("hex");
const same = (a, b) => Buffer.compare(Buffer.from(a), Buffer.from(b)) === 0;
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const u32 = (bytes, at) => new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength).getUint32(at, true);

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
      /* next */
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

const req = createRequire(path.join(SDS_PIN, "package.json"));
const fb = await import(pathToFileURL(req.resolve("flatbuffers")).href);
const lib = async (p) => import(pathToFileURL(path.join(SDS_PIN, "lib/js", p)).href);
const { OMMT } = await lib("OMM/OMM.js");
const { QRP, QRPT } = await lib("QRP/QRP.js");
const { qrpKind } = await lib("QRP/qrpKind.js");
const { qrpValueKind } = await lib("QRP/qrpValueKind.js");

const sdnJsDist = path.join(root, "sdn-js/dist/index.mjs");
assert(existsSync(sdnJsDist), `sdn-js dist missing (${sdnJsDist}) — run npm run build:core in sdn-js first`);
const sdnJs = await import(pathToFileURL(sdnJsDist).href);

if (!ownWork) rmSync(work, { recursive: true, force: true });
mkdirSync(path.join(work, "kubo"), { recursive: true });

const ommRecords = [
  { OBJECT_NAME: "ISS (ZARYA)", OBJECT_ID: "1998-067A", NORAD_CAT_ID: 25544, EPOCH: "2026-12-21T12:00:00.000Z", MEAN_MOTION: 15.5, ECCENTRICITY: 0.0003, INCLINATION: 51.64 },
  { OBJECT_NAME: "HST", OBJECT_ID: "1990-037B", NORAD_CAT_ID: 20580, EPOCH: "2026-12-21T11:00:00.000Z", MEAN_MOTION: 15.1, ECCENTRICITY: 0.0002, INCLINATION: 28.47 },
  { OBJECT_NAME: "NOAA 19", OBJECT_ID: "2009-005A", NORAD_CAT_ID: 33591, EPOCH: "2026-12-21T10:00:00.000Z", MEAN_MOTION: 14.12, ECCENTRICITY: 0.0014, INCLINATION: 99.19 },
].map((fields) => {
  const b = new fb.Builder(512);
  b.finishSizePrefixed(Object.assign(new OMMT(), fields).pack(b), "$OMM");
  return b.asUint8Array();
});

const upstream = http.createServer((request, response) => {
  const url = new URL(request.url, "http://upstream");
  if (request.method === "GET" && url.pathname === "/records") {
    const limit = Number(url.searchParams.get("limit") || "100");
    const body = url.searchParams.get("schema") === "OMM" ? Buffer.concat(ommRecords.slice(0, limit).map((r) => Buffer.from(r))) : Buffer.alloc(0);
    response.writeHead(200, { "Content-Type": STREAM, ETag: '"up-1"', "Content-Length": body.length });
    response.end(body);
  } else if (request.method === "GET" && url.pathname === "/revision") {
    response.writeHead(200, { "Content-Type": "text/plain", ETag: '"rev-r1-3"' });
    response.end("r1 3");
  } else {
    response.writeHead(404, { "Content-Type": "text/plain" });
    response.end("not found");
  }
});
await new Promise((ok) => upstream.listen(0, "127.0.0.1", ok));
const upstreamUrl = `http://127.0.0.1:${upstream.address().port}`;

const nodeBinary = resolveOrBuildNodeBinary(work);
const port = {
  tcp: await freePort(),
  ws: await freePort(),
  admin: await freePort(),
  lane: await freePort(),
  kubo: await freePort(),
  gateway: await freePort(),
};

const flowDir = path.join(work, "flows", PROGRAM);
mkdirSync(flowDir, { recursive: true });
for (const file of ["runtime.wasm", "flow.json"]) copyFileSync(path.join(GUEST, "source-proxy", file), path.join(flowDir, file));
const moduleHash = sha256(readFileSync(path.join(flowDir, "runtime.wasm")));
const approvals = ["http", "storage_write"].map((capability) => ({
  module_hash: moduleHash,
  capability,
  plugin_id: PROGRAM,
  approved_at: new Date().toISOString(),
  approved_by: "source-proxy-libp2p.e2e",
  note: "stack #2388 E2E test guest",
}));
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
    mounts: [{ path: RECORDS, flow: PROGRAM, pool: 1, config: proxyConfig }],
    services: [{ flow: PROGRAM, intervals: { refresh: "60s" }, retrieval_interval: "500ms", config: proxyConfig }],
  },
  update: { enabled: false },
};
writeFileSync(path.join(work, "config.json"), JSON.stringify(config, null, 1));

const logPath = path.join(work, "sdn.log");
const logFd = openSync(logPath, "a");
const env = { ...process.env, SDN_MODULE_CAPABILITY_POLICY_PATH: policyPath };
delete env.SDN_MODULE_SIGNATURE_ENFORCE;
const child = spawn(nodeBinary, ["daemon", "--allow-multi-daemon", "--config", path.join(work, "config.json")], {
  cwd: work,
  env,
  stdio: ["ignore", logFd, logFd],
});
const admin = `http://127.0.0.1:${port.admin}`;
let nodeB = null;

async function poll(what, fn, timeoutMs, everyMs = 300) {
  const t0 = Date.now();
  for (;;) {
    const val = await fn();
    if (val) return val;
    if (child.exitCode !== null) throw new Error(`node A exited (${child.exitCode}) waiting for ${what}; see ${logPath}`);
    if (Date.now() - t0 > timeoutMs) throw new Error(`timed out waiting for ${what}; see ${logPath}`);
    await sleep(everyMs);
  }
}

let failed = false;
try {
  // Wait for Node A /api/v1/id, warm records route, and its initial $DSR probe.
  const idInfo = await poll("node A /api/v1/id", async () => {
    try {
      const r = await fetch(`${admin}/api/v1/id`);
      if (!r.ok) return null;
      const body = await r.json();
      return body.peer_id && body.publisher_key ? body : null;
    } catch {
      return null;
    }
  }, 180_000, 500);

  const peerIdA = idInfo.peer_id;
  const publisherKeyHex = idInfo.publisher_key;
  const publisherKeyBytes = new Uint8Array(Buffer.from(publisherKeyHex, "hex"));
  const nodeAWsAddr = `/ip4/127.0.0.1/tcp/${port.ws}/ws/p2p/${peerIdA}`;

  await poll("node A records route warm", async () => {
    const r = await fetch(`${admin}${RECORDS}?probe=1`, { headers: { Accept: STREAM } });
    return r.status !== 503 ? true : null;
  }, 120_000, 500);

  await poll("node A $DSR for test-proxy", async () => {
    const r = await fetch(`${admin}/api/v1/source/test-proxy`, { headers: { Accept: STREAM } });
    return r.status === 200 ? true : null;
  }, 60_000, 500);

  // Boot scratch Node B (sdn-js SDNNode) dialing Node A over libp2p WS + Noise + Yamux.
  nodeB = await sdnJs.SDNNode.create({
    edgeRelays: [nodeAWsAddr],
    includeIPFSBootstrap: false,
    enableStorage: false,
    enableRelayProbing: false,
    allowPrivateAddressDial: true,
  });
  check(typeof nodeB.peerId === "string" && nodeB.peerId !== peerIdA, `Node B (${nodeB.peerId}) booted distinct from Node A (${peerIdA})`);

  const httpTransport = new sdnJs.HttpTransport(admin, undefined, { credentials: "omit" });
  const p2pTransport = new sdnJs.Libp2pSourceTransport(nodeB, peerIdA, { candidateAddrs: [nodeAWsAddr] });
  const httpClient = new sdnJs.SourceClient(httpTransport, { publisherKey: publisherKeyHex });
  const p2pClient = new sdnJs.SourceClient(p2pTransport, { publisherKey: publisherKeyHex });

  // 1. $DSR set: byte-identical raw stream + decoded SourceClient.getSources() + 304 revalidation.
  const [httpDsrSetResp, p2pDsrSetResp] = await Promise.all([
    httpTransport.request("/api/v1/source", { headers: { Accept: STREAM } }),
    p2pTransport.request("/api/v1/source", { headers: { Accept: STREAM } }),
  ]);
  const httpDsrSetBytes = new Uint8Array(await httpDsrSetResp.arrayBuffer());
  const p2pDsrSetBytes = new Uint8Array(await p2pDsrSetResp.arrayBuffer());
  check(
    httpDsrSetResp.status === 200 && p2pDsrSetResp.status === 200 && same(httpDsrSetBytes, p2pDsrSetBytes),
    `GET /api/v1/source over ${sdnJs.SOURCE_PROTOCOL_ID} is byte-identical to HTTP (${p2pDsrSetBytes.byteLength} B)`,
  );

  const p2pSources = await p2pClient.getSources();
  const httpSources = await httpClient.getSources();
  check(
    p2pSources.sources.length === 1 &&
      p2pSources.sources[0].dsr.SOURCE_ID === "test-proxy" &&
      p2pSources.etag === httpSources.etag &&
      p2pSources.cacheControl === httpSources.cacheControl,
    `SourceClient.getSources() over libp2p matches HTTP (SOURCE_ID=test-proxy, ETag=${p2pSources.etag})`,
  );

  const p2pSources304 = await p2pClient.getSources({ ifNoneMatch: p2pSources.etag });
  check(
    p2pSources304.status === 304 && p2pSources304.notModified && p2pSources304.sources.length === 0,
    "SourceClient.getSources({ ifNoneMatch }) over libp2p returns 304 notModified",
  );

  // 2. Single $DSR + missing source.
  const p2pOne = await p2pClient.getSource("test-proxy");
  const httpOne = await httpClient.getSource("test-proxy");
  check(
    p2pOne !== null &&
      httpOne !== null &&
      p2pOne.sources.length === 1 &&
      same(p2pOne.sources[0].record, httpOne.sources[0].record) &&
      p2pOne.etag === httpOne.etag,
    `SourceClient.getSource('test-proxy') over libp2p is byte-identical to HTTP (${p2pOne?.sources[0]?.record.byteLength} B)`,
  );
  const p2pMissing = await p2pClient.getSource("no-such-source");
  check(p2pMissing === null, "SourceClient.getSource('no-such-source') over libp2p returns null (404)");

  // 3. GET records: byte-identical covered ($QRP Page + 3 $OMM) stream + valid $SSG + 304 revalidation.
  const getReq = { SCHEMA_NAME: "OMM", LIMIT: 3 };
  const getTarget = `${RECORDS}?${sdnJs.sourceRecordsQuery(getReq)}`;
  const [rawHttpGetResp, rawP2pGetResp] = await Promise.all([
    httpTransport.request(getTarget, { headers: { Accept: STREAM } }),
    p2pTransport.request(getTarget, { headers: { Accept: STREAM } }),
  ]);
  const rawHttpGet = new Uint8Array(await rawHttpGetResp.arrayBuffer());
  const rawP2pGet = new Uint8Array(await rawP2pGetResp.arrayBuffer());
  const verifiedHttpGet = sdnJs.verifyStreamSignature(rawHttpGet, { target: getTarget, publicKey: publisherKeyBytes });
  const verifiedP2pGet = sdnJs.verifyStreamSignature(rawP2pGet, { target: getTarget, publicKey: publisherKeyBytes });
  check(
    same(verifiedP2pGet.covered, verifiedHttpGet.covered),
    `GET ${getTarget} over ${sdnJs.SOURCE_PROTOCOL_ID} verifies $SSG and covered $QRP+$OMM bytes are byte-identical to HTTP (${verifiedP2pGet.covered.byteLength} B)`,
  );

  const [httpPage, p2pPage] = await Promise.all([
    httpClient.querySource("test-proxy", getReq),
    p2pClient.querySource("test-proxy", getReq),
  ]);
  check(
    p2pPage.status === 200 &&
      p2pPage.records.length === 3 &&
      p2pPage.records.every((rec, i) => same(rec, httpPage.records[i])) &&
      p2pPage.etag === httpPage.etag &&
      p2pPage.cacheControl === httpPage.cacheControl &&
      p2pPage.signedAtMs !== null,
    `SourceClient.querySource(GET) over libp2p returns 3 byte-identical $OMM records, matching ETag=${p2pPage.etag}`,
  );

  const p2pPage304 = await p2pClient.querySource("test-proxy", getReq, { ifNoneMatch: p2pPage.etag });
  check(
    p2pPage304.status === 304 && p2pPage304.notModified && p2pPage304.records.length === 0,
    "SourceClient.querySource(GET, { ifNoneMatch }) over libp2p returns 304 notModified",
  );

  // 4. POST size-prefixed $QRP Request: byte-identical covered ($QRP Page + 2 $OMM) stream + valid $SSG.
  const postReq = { SCHEMA_NAME: "OMM", LIMIT: 2 };
  const postBody = sdnJs.encodeSourceRecordsRequest(postReq);
  const [rawHttpPostResp, rawP2pPostResp] = await Promise.all([
    httpTransport.request(RECORDS, { method: "POST", headers: { Accept: STREAM, "Content-Type": STREAM }, body: postBody }),
    p2pTransport.request(RECORDS, { method: "POST", headers: { Accept: STREAM, "Content-Type": STREAM }, body: postBody }),
  ]);
  const verifiedHttpPost = sdnJs.verifyStreamSignature(new Uint8Array(await rawHttpPostResp.arrayBuffer()), { target: RECORDS, publicKey: publisherKeyBytes });
  const verifiedP2pPost = sdnJs.verifyStreamSignature(new Uint8Array(await rawP2pPostResp.arrayBuffer()), { target: RECORDS, publicKey: publisherKeyBytes });
  check(
    same(verifiedP2pPost.covered, verifiedHttpPost.covered),
    `POST ${RECORDS} ($QRP Request) over ${sdnJs.SOURCE_PROTOCOL_ID} verifies $SSG and covered bytes are byte-identical to HTTP (${verifiedP2pPost.covered.byteLength} B)`,
  );

  const p2pPostPage = await p2pClient.querySource("test-proxy", postReq, { method: "POST" });
  check(
    p2pPostPage.status === 200 && p2pPostPage.records.length === 2 && p2pPostPage.records.every((rec, i) => same(rec, ommRecords[i].subarray(4))),
    "SourceClient.querySource(POST) over libp2p decodes 2 exact $OMM records",
  );

  // 5. Flow-parsed error + host route confinement.
  let schemaErr = null;
  try {
    await p2pClient.querySource("test-proxy", { SCHEMA_NAME: "CAT" });
  } catch (err) {
    schemaErr = err;
  }
  check(
    schemaErr instanceof sdnJs.SourceQueryError && schemaErr.status === 404 && schemaErr.code === "not-found",
    `unknown schema over libp2p surfaces flow-parsed SourceQueryError(404, not-found) (got ${schemaErr?.status} ${schemaErr?.code})`,
  );

  const nonSourceResp = await p2pTransport.request("/api/v1/catalog", { headers: { Accept: STREAM } }, { allowStatuses: [404] });
  check(nonSourceResp.status === 404, `/sdn/source/1 refuses non-source path /api/v1/catalog with 404 (got ${nonSourceResp.status})`);

  const badMethodResp = await p2pTransport.request("/api/v1/source", { method: "POST", headers: { Accept: STREAM } }, { allowStatuses: [405] });
  check(badMethodResp.status === 405, `/sdn/source/1 refuses POST /api/v1/source with 405 (got ${badMethodResp.status})`);

  // 6. Node A stored zero OMM records (pure pass-through).
  const sqlReqBuilder = new fb.Builder(256);
  sqlReqBuilder.finishSizePrefixed(Object.assign(new QRPT(), { KIND: qrpKind.Request, SQL: "SELECT COUNT(*) FROM OMM", MAX_ROWS: 10n, MAX_BYTES: 65536n }).pack(sqlReqBuilder), "$QRP");
  const sqlResp = await fetch(`${admin}/api/v1/query`, {
    method: "POST",
    headers: { "Content-Type": STREAM },
    body: sqlReqBuilder.asUint8Array(),
  });
  const sqlRaw = new Uint8Array(await sqlResp.arrayBuffer());
  const sqlPage = QRP.getRootAsQRP(new fb.ByteBuffer(sqlRaw.subarray(4, 4 + u32(sqlRaw, 0)))).unpack();
  const ommCell = sqlPage.ROWS?.[0]?.CELLS?.[0];
  const ommCount = ommCell?.KIND === qrpValueKind.Int ? Number(ommCell.INT_VALUE) : -1;
  check(ommCount === 0, `Node A OMM table remains empty (${ommCount} rows — pure pass-through)`);
} catch (err) {
  failed = true;
  throw err;
} finally {
  if (nodeB) {
    await nodeB.stop().catch(() => {});
  }
  if (child.exitCode === null) {
    child.kill("SIGTERM");
    for (let i = 0; i < 40 && child.exitCode === null; i += 1) await sleep(250);
    if (child.exitCode === null) child.kill("SIGKILL");
  }
  upstream.close();
  if (ownWork && !failed && failures === 0) {
    rmSync(work, { recursive: true, force: true });
  }
}

if (failures > 0) {
  console.error(`\nFAILED (${failures} check(s) failed; work dir: ${work})`);
  process.exit(1);
}
console.log("\nALL LIBP2P SOURCE PROXY CHECKS PASSED");
process.exit(0);
