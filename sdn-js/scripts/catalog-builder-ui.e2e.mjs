import { createRequire } from 'node:module';
import { spawn, spawnSync } from 'node:child_process';
import fs from 'node:fs';
import net from 'node:net';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import os from 'node:os';
import assert from 'node:assert/strict';
import crypto from 'node:crypto';

// End-to-end test for stack #3366: SDN instance UI managing a mounted
// catalog-builder flow service (sources, priorities, sharded/ephemeris sources,
// license classes, active $DPM generations, $CAT/$PPE freshness, OPS alerts,
// and per-object outcome lookup by NORAD_CAT_ID over native FlatSQL/QRP).
//
// Usage: node sdn-js/scripts/catalog-builder-ui.e2e.mjs [spacedatanetwork-binary]
const scriptDir = path.dirname(fileURLToPath(import.meta.url));
const repoRoot = path.resolve(scriptDir, '../..');
const require = createRequire(path.resolve(scriptDir, '../package.json'));

const home = fs.mkdtempSync(path.join(os.tmpdir(), 'catalog-builder-ui-e2e-'));
let binary;
if (process.argv[2]) {
  binary = path.resolve(process.argv[2]);
  assert.ok(fs.existsSync(binary), `binary does not exist: ${binary}`);
} else {
  binary = path.join(home, 'spacedatanetwork-e2e');
  const built = spawnSync(
    path.join(repoRoot, 'scripts/go-with-wasmedge.sh'),
    ['build', '-o', binary, './cmd/spacedatanetwork'],
    { cwd: path.join(repoRoot, 'sdn-server'), stdio: 'inherit', env: process.env },
  );
  if (built.status !== 0) {
    fs.rmSync(home, { recursive: true, force: true });
    process.exit(built.status ?? 1);
  }
}

const { chromium } = require('@playwright/test');
const flatbuffers = require('flatbuffers');
const { Builder } = flatbuffers;
const catMod = await import(require.resolve('spacedatastandards.org/lib/js/CAT/main.js'));
const ocmMod = await import(require.resolve('spacedatastandards.org/lib/js/OCM/main.js'));
const ppeMod = await import(require.resolve('spacedatastandards.org/lib/js/PPE/main.js'));
const dpmMod = await import(require.resolve('spacedatastandards.org/lib/js/DPM/main.js'));
const qrpMod = await import(require.resolve('spacedatastandards.org/lib/js/QRP/main.js'));

const freePort = () =>
  new Promise((resolve, reject) => {
    const server = net.createServer();
    server.on('error', reject);
    server.listen(0, '127.0.0.1', () => {
      const { port } = server.address();
      server.close(() => resolve(port));
    });
  });

function buildOcmFrame({ noradCatId, objectName, objectId, sourceId, licenseClass, licenseId, seedEpoch, creationDate, messageId, meanEpoch }) {
  const b = new Builder(512);
  const nameOff = b.createString(objectName);
  const intDesOff = b.createString(objectId);
  const timeSysOff = b.createString('UTC');
  ocmMod.Metadata.startMetadata(b);
  ocmMod.Metadata.addObjectName(b, nameOff);
  ocmMod.Metadata.addInternationalDesignator(b, intDesOff);
  ocmMod.Metadata.addTimeSystem(b, timeSysOff);
  ocmMod.Metadata.addNoradCatId(b, noradCatId);
  const metaOff = ocmMod.Metadata.endMetadata(b);

  const srcIdOff = b.createString(sourceId);
  const licIdOff = b.createString(licenseId);
  ocmMod.PVN.startPVN(b);
  ocmMod.PVN.addSourceId(b, srcIdOff);
  ocmMod.PVN.addSourceKind(b, ocmMod.pvnSourceKind.ElementSet);
  ocmMod.PVN.addLicenseClass(b, licenseClass);
  ocmMod.PVN.addLicenseId(b, licIdOff);
  const pvnOff = ocmMod.PVN.endPVN(b);

  const meanEpochOff = b.createString(meanEpoch);
  ocmMod.OCMMeanElements.startOCMMeanElements(b);
  ocmMod.OCMMeanElements.addMeanElementTheory(b, ocmMod.meanElementSource.AP);
  ocmMod.OCMMeanElements.addEpoch(b, meanEpochOff);
  const meanOff = ocmMod.OCMMeanElements.endOCMMeanElements(b);

  const seedEpochOff = b.createString(seedEpoch);
  const seedCreatedOff = b.createString(creationDate);
  const seedMsgOff = b.createString(messageId);
  ocmMod.OCMSeedSet.startOCMSeedSet(b);
  ocmMod.OCMSeedSet.addNoradCatId(b, noradCatId);
  ocmMod.OCMSeedSet.addEpoch(b, seedEpochOff);
  ocmMod.OCMSeedSet.addCreationDate(b, seedCreatedOff);
  ocmMod.OCMSeedSet.addMessageId(b, seedMsgOff);
  const seedOff = ocmMod.OCMSeedSet.endOCMSeedSet(b);
  const seedsVec = ocmMod.OCM.createSeedSetsVector(b, [seedOff]);

  ocmMod.OCM.startOCM(b);
  ocmMod.OCM.addMetadata(b, metaOff);
  ocmMod.OCM.addProvenance(b, pvnOff);
  ocmMod.OCM.addMeanElements(b, meanOff);
  ocmMod.OCM.addSeedSets(b, seedsVec);
  ocmMod.OCM.finishSizePrefixedOCMBuffer(b, ocmMod.OCM.endOCM(b));
  return b.asUint8Array();
}

function buildCatFrame({ noradCatId, objectName, objectId, productsAsOf, products }) {
  const b = new Builder(512);
  const nameOff = b.createString(objectName);
  const idOff = b.createString(objectId);
  const asOfOff = b.createString(productsAsOf);
  const prodOffs = products.map((p) => {
    const cidOff = p.recordCid ? b.createString(p.recordCid) : 0;
    const srcOff = p.sourceId ? b.createString(p.sourceId) : 0;
    const epOff = p.epoch ? b.createString(p.epoch) : 0;
    const reasonOff = p.selectionReason ? b.createString(p.selectionReason) : 0;
    catMod.CATProduct.startCATProduct(b);
    catMod.CATProduct.addKind(b, p.kind);
    if (cidOff) catMod.CATProduct.addRecordCid(b, cidOff);
    if (srcOff) catMod.CATProduct.addSourceId(b, srcOff);
    if (epOff) catMod.CATProduct.addEpoch(b, epOff);
    if (reasonOff) catMod.CATProduct.addSelectionReason(b, reasonOff);
    catMod.CATProduct.addStale(b, Boolean(p.stale));
    return catMod.CATProduct.endCATProduct(b);
  });
  const prodsVec = catMod.CAT.createProductsVector(b, prodOffs);

  catMod.CAT.startCAT(b);
  catMod.CAT.addObjectName(b, nameOff);
  catMod.CAT.addObjectId(b, idOff);
  catMod.CAT.addNoradCatId(b, noradCatId);
  catMod.CAT.addProducts(b, prodsVec);
  catMod.CAT.addProductsAsOf(b, asOfOff);
  catMod.CAT.finishSizePrefixedCATBuffer(b, catMod.CAT.endCAT(b));
  return b.asUint8Array();
}

function buildPpeFrame({ noradCatId, objectName, referenceEpoch, startTime, stopTime, ephemerisSource }) {
  const b = new Builder(512);
  const nameOff = b.createString(objectName);
  ppeMod.CAT.startCAT(b);
  ppeMod.CAT.addObjectName(b, nameOff);
  ppeMod.CAT.addNoradCatId(b, noradCatId);
  const objOff = ppeMod.CAT.endCAT(b);

  const refOff = b.createString(referenceEpoch);
  const startOff = b.createString(startTime);
  const stopOff = b.createString(stopTime);
  const srcOff = b.createString(ephemerisSource);
  ppeMod.PPE.startPPE(b);
  ppeMod.PPE.addObject(b, objOff);
  ppeMod.PPE.addReferenceEpoch(b, refOff);
  ppeMod.PPE.addStartTime(b, startOff);
  ppeMod.PPE.addStopTime(b, stopOff);
  ppeMod.PPE.addEphemerisSource(b, srcOff);
  ppeMod.PPE.finishSizePrefixedPPEBuffer(b, ppeMod.PPE.endPPE(b));
  return b.asUint8Array();
}

function buildDpmFrame({ datasetId, updateId, providerPeerId, publishTimestamp, sources }) {
  const b = new Builder(1024);
  const dsOff = b.createString(datasetId);
  const upOff = b.createString(updateId);
  const provOff = b.createString(providerPeerId);
  const tsOff = b.createString(publishTimestamp);

  const cidOff = b.createString('bafkreie2ecataloggenerationstatement0000000000000000000001');
  const schemaOff = b.createString('MOR.fbs');
  const fileOff = b.createString('catalog.mor');
  dpmMod.DPMAsset.startDPMAsset(b);
  dpmMod.DPMAsset.addAssetKind(b, dpmMod.publicationAssetKind.DATA_SHARD);
  dpmMod.DPMAsset.addCid(b, cidOff);
  dpmMod.DPMAsset.addByteLength(b, 4096n);
  dpmMod.DPMAsset.addSchemaName(b, schemaOff);
  dpmMod.DPMAsset.addFileName(b, fileOff);
  const assetOff = dpmMod.DPMAsset.endDPMAsset(b);
  const assetsVec = dpmMod.DPM.createAssetsVector(b, [assetOff]);

  const srcOffs = sources.map((s) => {
    const nameOff = b.createString(s.sourceName);
    const warnOffs = (s.warnings || []).map((w) => b.createString(w));
    const warnVec = warnOffs.length ? dpmMod.DPMSourceBatch.createWarningsVector(b, warnOffs) : 0;
    dpmMod.DPMSourceBatch.startDPMSourceBatch(b);
    dpmMod.DPMSourceBatch.addSourceName(b, nameOff);
    dpmMod.DPMSourceBatch.addRecordCount(b, BigInt(s.recordCount));
    if (warnVec) dpmMod.DPMSourceBatch.addWarnings(b, warnVec);
    return dpmMod.DPMSourceBatch.endDPMSourceBatch(b);
  });
  const sourcesVec = dpmMod.DPM.createSourcesVector(b, srcOffs);

  dpmMod.DPM.startDPM(b);
  dpmMod.DPM.addDatasetId(b, dsOff);
  dpmMod.DPM.addUpdateId(b, upOff);
  dpmMod.DPM.addProviderPeerId(b, provOff);
  dpmMod.DPM.addPublishTimestamp(b, tsOff);
  dpmMod.DPM.addAssets(b, assetsVec);
  dpmMod.DPM.addSources(b, sourcesVec);
  dpmMod.DPM.finishSizePrefixedDPMBuffer(b, dpmMod.DPM.endDPM(b));
  return b.asUint8Array();
}

const port = await freePort();
const ingestPort = await freePort();

// Stage the real published catalog-builder WASM flow fixture as a bundle directory.
const flowBundleDir = path.join(home, 'catalog-builder-bundle');
fs.mkdirSync(flowBundleDir, { recursive: true });
const flowWasmSrc = path.join(repoRoot, 'sdn-server/cmd/local-flow-backoff-e2e/testdata/catalog-builder-flow.wasm');
const flowJsonSrc = path.join(repoRoot, 'sdn-server/cmd/local-flow-backoff-e2e/testdata/catalog-builder-flow.json');
assert.ok(fs.existsSync(flowWasmSrc), `missing fixture: ${flowWasmSrc}`);
assert.ok(fs.existsSync(flowJsonSrc), `missing fixture: ${flowJsonSrc}`);
const flowWasmBytes = fs.readFileSync(flowWasmSrc);
fs.writeFileSync(path.join(flowBundleDir, 'runtime.wasm'), flowWasmBytes);
fs.copyFileSync(flowJsonSrc, path.join(flowBundleDir, 'flow.json'));

// Strip any appended $REC publication trailer so the SHA-256 matches the
// node's canonical portable WASM content hash (modulert.StripPublicationTrailer).
function portableWasmBytes(bytes) {
  if (bytes.length < 8 || bytes[0] !== 0x00 || bytes[1] !== 0x61 || bytes[2] !== 0x73 || bytes[3] !== 0x6d) {
    return bytes;
  }
  let off = 8;
  while (off < bytes.length) {
    const start = off;
    const id = bytes[off++];
    if (id > 12) return bytes.subarray(0, start);
    let size = 0;
    let shift = 0;
    let b = 0;
    do {
      if (off >= bytes.length) return bytes.subarray(0, start);
      b = bytes[off++];
      size |= (b & 0x7f) << shift;
      shift += 7;
    } while (b & 0x80);
    if (size < 0 || off + size > bytes.length) return bytes.subarray(0, start);
    off += size;
  }
  return bytes.subarray(0, off);
}

// Approve sensitive storage capabilities for the exact portable SHA-256 content hash of the real flow bundle.
const flowSha256 = crypto.createHash('sha256').update(portableWasmBytes(flowWasmBytes)).digest('hex');
const capPolicyPath = path.join(home, 'capability-policy.json');
fs.writeFileSync(
  capPolicyPath,
  JSON.stringify(
    {
      version: 1,
      approvals: [
        {
          module_hash: flowSha256,
          capability: 'storage_query',
          plugin_id: 'com.digitalarsenal.flows.catalog-builder',
          approved_at: '2026-12-21T00:00:00Z',
          approved_by: 'e2e',
        },
        {
          module_hash: flowSha256,
          capability: 'storage_ingest',
          plugin_id: 'com.digitalarsenal.flows.catalog-builder',
          approved_at: '2026-12-21T00:00:00Z',
          approved_by: 'e2e',
        },
      ],
    },
    null,
    2,
  ),
);

const configPath = path.join(home, 'config.yaml');
fs.writeFileSync(
  configPath,
  `mode: full
network:
  listen: [/ip4/127.0.0.1/tcp/0]
  bootstrap: []
  edge_relays: []
  enable_relay: false
storage:
  path: "${home}/data"
  max_size: 1GB
peers:
  strict_mode: false
  enable_dht: false
  enable_mdns: false
admin:
  enabled: true
  listen_addr: "127.0.0.1:${port}"
  require_auth: false
  local_console: true
  tls_mode: disabled
  ipfs_api_url: "http://127.0.0.1:${await freePort()}"
  ipfs_gateway_url: "http://127.0.0.1:${await freePort()}"
gateway:
  anonymous:
    allow: ["/api/v1/data/query", "/api/v1/data/scan"]
publishing:
  enabled: true
  local_publish_addr: "127.0.0.1:${ingestPort}"
flows:
  enabled: true
  max_flows: 4
  max_memory_pages: 4096
  first_fire_when_due: false
  services:
    - flow: "${flowBundleDir}"
      memory_pages: 4096
      release_after_run: true
      intervals:
        refresh: "24h"
        rows-refresh: "24h"
      config:
        catalog.provider: "catalog-e2e-provider"
        catalog.partition_count: 2
        catalog.partition_index: 0
        catalog.seed_sources:
          - "alpha-seeds"
          - "beta-seeds"
        catalog.seed_providers:
          - "prov-a"
          - "prov-b"
        catalog.sharded_sources:
          - "shard-leo-0"
        catalog.ephemeris_sources:
          - "owner-ephem"
        catalog.ephemeris_providers:
          - "owner-prov"
        catalog.source_license_classes:
          alpha-seeds: "Reproducible"
          beta-seeds: "NonCommercial"
          owner-ephem: "CiteOnly"
        catalog.max_fit_rms_km: 2
        catalog.max_fit_error_km: 10
        catalog.batch_size: 256
setup:
  data_path: "${home}/data"
`,
);

// Reuse host FlatSQL AOT cache to keep startup fast.
const cacheRelative = process.platform === 'darwin' ? 'Library/Caches' : '.cache';
const existingCache = path.join(process.env.XDG_CACHE_HOME || path.join(os.homedir(), cacheRelative), 'flatsql-aot');
if (fs.existsSync(existingCache)) {
  fs.mkdirSync(path.join(home, cacheRelative), { recursive: true });
  fs.symlinkSync(existingCache, path.join(home, cacheRelative, 'flatsql-aot'));
}

const keyPassword = path.join(home, 'key-password');
fs.writeFileSync(keyPassword, crypto.randomBytes(32).toString('hex'), { mode: 0o400 });
const daemonLog = path.join(home, 'daemon.log');
const out = fs.openSync(daemonLog, 'w');
const child = spawn(binary, ['daemon', '--allow-multi-daemon', '--config', configPath], {
  cwd: home,
  env: {
    ...process.env,
    HOME: home,
    XDG_CACHE_HOME: path.join(home, '.cache'),
    SDN_STORE_FORMAT: '5',
    SDN_KEY_PASSWORD_FILE: keyPassword,
    SDM_MODULE_UNSIGNED_BUILD: '1',
    SDN_MODULE_SIGNING_AUDIT_LOG: path.join(home, 'module-signing.jsonl'),
    SDN_MODULE_CAPABILITY_POLICY_PATH: capPolicyPath,
  },
  stdio: ['ignore', out, out],
});

let exited = false;
const done = new Promise((resolve) =>
  child.once('exit', (code, signal) => {
    exited = true;
    resolve({ code, signal });
  }),
);

const base = `http://127.0.0.1:${port}`;
const ingestBase = `http://127.0.0.1:${ingestPort}`;
const result = {
  consoleErrors: [],
  pageErrors: [],
  httpErrors: [],
  externalRequests: [],
  configSaved: false,
  configPersistedOnDisk: false,
  generationsVerified: false,
  acceptedObjectVerified: false,
  refusedObjectVerified: false,
};

let browser;
try {
  // Wait for health + flow service mount.
  const deadline = Date.now() + 120000;
  let ready = false;
  while (!ready && !exited && Date.now() < deadline) {
    try {
      const h = await fetch(`${base}/api/v1/health`, { signal: AbortSignal.timeout(2000) });
      if (h.ok) {
        const rt = await fetch(`${base}/api/v1/modules/runtime`, { signal: AbortSignal.timeout(2000) });
        if (rt.ok) {
          const snap = await rt.json();
          if ((snap.modules || []).some((m) => m.id === 'com.digitalarsenal.flows.catalog-builder')) {
            ready = true;
            break;
          }
        }
      }
    } catch {
      /* retry */
    }
    await new Promise((r) => setTimeout(r, 500));
  }
  if (!ready) {
    result.daemonLogTail = fs.readFileSync(daemonLog, 'utf8').split('\n').slice(-40);
    throw new Error(exited ? 'daemon exited before catalog-builder flow service loaded' : 'daemon readiness timeout');
  }

  // Helper to ingest a raw FlatBuffer frame into the daemon's real store.
  async function ingestFrame(schema, providerId, sourceName, bytes) {
    const resp = await fetch(
      `${ingestBase}/api/v1/data/publish/${encodeURIComponent(schema)}?provider_id=${encodeURIComponent(providerId)}&source_name=${encodeURIComponent(sourceName)}`,
      {
        method: 'POST',
        headers: { 'content-type': 'application/vnd.sdn.flatbuffers.stream' },
        body: bytes,
      },
    );
    if (!resp.ok) {
      throw new Error(`ingest ${schema} failed: HTTP ${resp.status} ${await resp.text()}`);
    }
  }

  // 1. Ingest real $OCM product with SEED_SETS + PROVENANCE for NORAD 25544.
  const ocm25544 = buildOcmFrame({
    noradCatId: 25544,
    objectName: 'ISS (ZARYA)',
    objectId: '1998-067A',
    sourceId: 'alpha-seeds',
    licenseClass: ocmMod.pvnLicenseClass.Reproducible,
    licenseId: 'CC-BY-4.0',
    seedEpoch: '2026-12-20T06:15:30Z',
    creationDate: '2026-12-20T06:20:00Z',
    messageId: 'GP-25544-E2E',
    meanEpoch: '2026-12-20T12:00:00Z',
  });
  await ingestFrame('OCM.fbs', 'catalog-e2e-provider', 'catalog-products', ocm25544);

  // Read the exact stored CID for the ingested OCM record via native $QRP /api/v1/data/index.
  const ocmIdxResp = await fetch(`${base}/api/v1/data/index?schema=OCM.fbs&limit=10`, {
    headers: { Accept: 'application/vnd.sdn.flatbuffers.stream' },
  });
  assert.equal(ocmIdxResp.status, 200, 'OCM index read must succeed');
  const ocmIdxBytes = new Uint8Array(await ocmIdxResp.arrayBuffer());
  const ocmIdxPage = qrpMod.QRP.getSizePrefixedRootAsQRP(new flatbuffers.ByteBuffer(ocmIdxBytes));
  assert.ok(ocmIdxPage.rowsLength() >= 1, 'OCM index must hold the ingested record');
  const ocmCid = ocmIdxPage.ROWS(0).CELLS(0).TEXT_VALUE();
  assert.ok(ocmCid, 'stored OCM CID must be non-empty');

  // 2. Ingest accepted SDN-AP $CAT entry for NORAD 25544 linking to that exact OCM CID.
  const cat25544 = buildCatFrame({
    noradCatId: 25544,
    objectName: 'ISS (ZARYA)',
    objectId: '1998-067A',
    productsAsOf: '2026-12-20T12:05:00Z',
    products: [
      {
        kind: catMod.catalogProductKind.ApElements,
        recordCid: ocmCid,
        sourceId: 'alpha-seeds',
        epoch: '2026-12-20T12:00:00Z',
        selectionReason:
          'accepted exact-W fit; fit RMS 0.42 km; catalog-input=deadbeef; data-source=alpha-seeds; data-kind=ElementSet; licence-class=Reproducible;',
        stale: false,
      },
    ],
  });
  await ingestFrame('CAT.fbs', 'catalog-e2e-provider', 'catalog-index', cat25544);

  // 3. Ingest placeholder/refusal $CAT entry for NORAD 99999.
  const cat99999 = buildCatFrame({
    noradCatId: 99999,
    objectName: 'REFUSED TEST OBJ',
    objectId: '2026-999Z',
    productsAsOf: '2026-12-20T12:05:00Z',
    products: [
      {
        kind: catMod.catalogProductKind.Unspecified,
        recordCid: '',
        sourceId: 'beta-seeds',
        epoch: '',
        selectionReason:
          'no orbit: seed eccentricity outside [0, 1); catalog-input=cafebabe; data-source=beta-seeds; data-kind=ElementSet; licence-class=NonCommercial;',
        stale: false,
      },
    ],
  });
  await ingestFrame('CAT.fbs', 'catalog-e2e-provider', 'catalog-index', cat99999);

  // 4. Ingest rolling $PPE row for NORAD 25544.
  const ppe25544 = buildPpeFrame({
    noradCatId: 25544,
    objectName: 'ISS (ZARYA)',
    referenceEpoch: '2026-12-20T12:00:00Z',
    startTime: '2026-12-20T00:00:00Z',
    stopTime: '2026-12-22T00:00:00Z',
    ephemerisSource: 'sdn-ap-rows',
  });
  await ingestFrame('PPE.fbs', 'catalog-e2e-provider', 'catalog-rows', ppe25544);

  // 5. Ingest generation $DPM asset statement into DPM.fbs/catalog-assets.
  const dpmGen = buildDpmFrame({
    datasetId: 'catalog-e2e-provider/catalog-index/partition-0-of-2',
    updateId: 'catalog-generation-20261220T120500Z',
    providerPeerId: 'catalog-e2e-provider',
    publishTimestamp: '2026-12-20T12:05:00Z',
    sources: [
      { sourceName: 'catalog-builder:objects seeded', recordCount: 2 },
      { sourceName: 'catalog-builder:records:SDN-AP', recordCount: 1 },
      { sourceName: 'catalog-builder:records:placeholder', recordCount: 1 },
      { sourceName: 'catalog-builder:made from:alpha-seeds:licence class Reproducible', recordCount: 1 },
      { sourceName: 'catalog-builder:records:SDN-AP:branch:accepted exact-W fit', recordCount: 1 },
      { sourceName: 'catalog-builder:records:SDN-AP:fit RMS 0.42 km', recordCount: 1 },
      { sourceName: 'catalog-builder:records:placeholder:no orbit: seed eccentricity outside [0, 1)', recordCount: 1 },
    ],
  });
  await ingestFrame('DPM.fbs', 'catalog-e2e-provider', 'catalog-assets', dpmGen);

  // Launch headless Chromium and strictly enforce zero external-origin bytes.
  browser = await chromium.launch({ headless: true });
  const page = await browser.newPage({ viewport: { width: 1440, height: 1100 } });
  page.setDefaultTimeout(20000);
  page.on('console', (msg) => {
    if (msg.type() === 'error') result.consoleErrors.push(msg.text());
  });
  page.on('response', (resp) => {
    if (resp.status() >= 400) result.httpErrors.push({ url: resp.url(), status: resp.status() });
  });
  page.on('pageerror', (err) => result.pageErrors.push(String(err)));
  await page.route('**/*', (route) => {
    const u = new URL(route.request().url());
    if (['127.0.0.1', 'localhost'].includes(u.hostname)) return route.continue();
    result.externalRequests.push(u.href);
    return route.abort();
  });

  const navResp = await page.goto(`${base}/#/node/settings?section=catalog`, { waitUntil: 'domcontentloaded' });
  const csp = navResp.headers()['content-security-policy'] || '';
  assert.ok(csp && !csp.includes("'unsafe-eval'"), `strict CSP expected, got: ${csp}`);

  // Wait for Catalog Builder panel and mounted flow partition to render.
  const panel = page.getByTestId('catalog-builder-panel');
  await panel.waitFor({ state: 'visible', timeout: 30000 });
  await panel.getByText('com.digitalarsenal.flows.catalog-builder').waitFor({ state: 'visible', timeout: 20000 });

  // Verify initial configured seed priority order, sharded source, and ephemeris source.
  const seedRows = panel.getByTestId('seed-source-row');
  assert.equal(await seedRows.count(), 2, 'must show 2 configured seed sources');
  assert.equal(await seedRows.nth(0).getByLabel('Seed source name').inputValue(), 'alpha-seeds');
  assert.equal(await seedRows.nth(1).getByLabel('Seed source name').inputValue(), 'beta-seeds');
  assert.equal(await panel.getByTestId('sharded-source-row').count(), 1, 'must show 1 configured sharded source');
  assert.equal(await panel.getByTestId('ephemeris-source-row').count(), 1, 'must show 1 configured ephemeris source');

  // Reorder beta-seeds above alpha-seeds and add shard-meo-1, then save via PUT /api/v1/modules/runtime/{id}/config.
  await seedRows.nth(1).getByRole('button', { name: 'Move seed up' }).click();
  assert.equal(await seedRows.nth(0).getByLabel('Seed source name').inputValue(), 'beta-seeds');
  await panel.getByLabel('New sharded source').fill('shard-meo-1');
  await panel.getByLabel('New sharded source').locator('..').getByRole('button', { name: 'Add' }).click();
  assert.equal(await panel.getByTestId('sharded-source-row').count(), 2, 'must have 2 sharded sources after add');

  await panel.getByRole('button', { name: 'Save configuration' }).click();
  await panel.getByText(/Configuration saved and reloaded/).waitFor({ state: 'visible', timeout: 20000 });

  // Verify live runtime API and YAML config file on disk both reflect the new order & sharded source.
  const cfgResp = await fetch(`${base}/api/v1/modules/runtime/com.digitalarsenal.flows.catalog-builder/config`);
  assert.equal(cfgResp.status, 200, 'GET runtime config must succeed');
  const cfgBody = await cfgResp.json();
  assert.deepEqual(cfgBody.config['catalog.seed_sources'], ['beta-seeds', 'alpha-seeds']);
  assert.deepEqual(cfgBody.config['catalog.sharded_sources'], ['shard-leo-0', 'shard-meo-1']);
  result.configSaved = true;

  const savedYaml = fs.readFileSync(configPath, 'utf8');
  assert.ok(savedYaml.includes('shard-meo-1'), 'updated sharded source must persist to node config YAML');
  assert.ok(savedYaml.indexOf('beta-seeds') < savedYaml.indexOf('alpha-seeds'), 'reordered seed priority must persist to YAML');
  result.configPersistedOnDisk = true;

  // Verify active generations ($DPM asset statement, $CAT counts, $PPE freshness, license classes, OPS alerts).
  const genRow = panel.getByTestId('generation-statement-row').first();
  await genRow.waitFor({ state: 'visible', timeout: 15000 });
  const panelText = await panel.innerText();
  assert.ok(panelText.includes('catalog-e2e-provider/catalog-index/partition-0-of-2'), 'DPM dataset ID must render');
  assert.ok(panelText.includes('Seeded 2') && panelText.includes('SDN-AP 1') && panelText.includes('Placeholder 1'), 'DPM totals must render');
  assert.ok(panelText.includes('alpha-seeds (Reproducible: 1)'), 'DPM source+license breakdown must render');
  assert.ok(panelText.includes('2026-12-20T12:00:00Z'), 'PPE latest reference epoch must render');
  assert.ok(panelText.includes('OPS alerts'), 'OPS alerts panel must render');
  result.generationsVerified = true;

  // Verify per-object outcome lookup for accepted SDN-AP object (NORAD 25544).
  const lookupInput = panel.getByLabel('NORAD catalog id');
  await lookupInput.fill('25544');
  await panel.getByRole('button', { name: 'Look up object' }).click();
  const outcome = panel.getByTestId('object-outcome-result');
  await outcome.waitFor({ state: 'visible', timeout: 15000 });
  const outcome25544 = await outcome.innerText();
  assert.ok(outcome25544.includes('ISS (ZARYA)'), 'object name must render');
  assert.ok(outcome25544.includes('alpha-seeds'), 'winning source must render');
  assert.ok(outcome25544.includes('Reproducible'), 'license class must render');
  assert.ok(outcome25544.includes('CC-BY-4.0'), 'OCM provenance license id must render');
  assert.ok(outcome25544.includes('accepted exact-W fit'), 'recipe branch must render');
  assert.ok(outcome25544.includes('fit RMS 0.42 km'), 'fit RMS band must render');
  assert.ok(outcome25544.includes('2026-12-20T06:15:30Z'), 'OCM.SEED_SETS seed epoch must render');
  assert.ok(outcome25544.includes('2026-12-20T00:00:00Z') && outcome25544.includes('2026-12-22T00:00:00Z'), 'rolling PPE span must render');
  result.acceptedObjectVerified = true;

  // Verify per-object outcome lookup for refused/placeholder object (NORAD 99999).
  await lookupInput.fill('99999');
  await panel.getByRole('button', { name: 'Look up object' }).click();
  await outcome.getByText('REFUSED TEST OBJ').waitFor({ state: 'visible', timeout: 15000 });
  const outcome99999 = await outcome.innerText();
  assert.ok(outcome99999.includes('Placeholder'), 'placeholder product kind must render');
  assert.ok(outcome99999.includes('beta-seeds'), 'placeholder source must render');
  assert.ok(outcome99999.includes('NonCommercial'), 'placeholder license class must render');
  assert.ok(outcome99999.includes('no orbit: seed eccentricity outside [0, 1)'), 'refusal/placeholder reason must render');
  result.refusedObjectVerified = true;

  const unexpectedHttpErrors = result.httpErrors.filter(
    (entry) => !(entry.status === 404 && entry.url.endsWith('/.well-known/sdn/modules.pmm')),
  );
  const expectedPmm404Count = result.httpErrors.length - unexpectedHttpErrors.length;
  const unexpectedConsoleErrors = result.consoleErrors.filter(
    (msg) =>
      !(
        expectedPmm404Count > 0 &&
        msg === 'Failed to load resource: the server responded with a status of 404 (Not Found)'
      ),
  );
  assert.deepEqual(unexpectedHttpErrors, [], `unexpected HTTP errors: ${JSON.stringify(unexpectedHttpErrors)}`);
  assert.deepEqual(result.externalRequests, [], `zero external-origin requests allowed, got: ${result.externalRequests.join(', ')}`);
  assert.deepEqual(result.pageErrors, [], `uncaught page errors: ${result.pageErrors.join('; ')}`);
  assert.deepEqual(unexpectedConsoleErrors, [], `console errors: ${unexpectedConsoleErrors.join('; ')}`);

  console.log('CATALOG BUILDER UI E2E PASS', JSON.stringify(result));
} catch (err) {
  result.error = String(err?.stack || err);
  if (fs.existsSync(daemonLog)) {
    result.daemonLogTail = fs.readFileSync(daemonLog, 'utf8').split('\n').slice(-40);
  }
  console.error('CATALOG BUILDER UI E2E FAIL', JSON.stringify(result, null, 2));
  process.exitCode = 1;
} finally {
  if (browser) {
    await browser.close().catch(() => {});
  }
  if (!exited) {
    child.kill('SIGTERM');
    await Promise.race([done, new Promise((r) => setTimeout(r, 15000))]);
    if (!exited) child.kill('SIGKILL');
  }
  await done;
  fs.rmSync(home, { recursive: true, force: true });
}
