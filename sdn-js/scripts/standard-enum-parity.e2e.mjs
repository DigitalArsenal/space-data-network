// Cross-host parity E2E for the five types spliced into /api/v1/standards/{CODE}.fbs
// from embedded SDS sources (timingStandard, meanElementSource, ephemerisFormat,
// tbsRadioClass, OMMUserDefinedParameter), plus durable Go desktop-node restart and
// real Chromium headless-shell OPFS restart (stack #724).
import assert from 'node:assert/strict';
import crypto from 'node:crypto';
import fs from 'node:fs/promises';
import { existsSync, openSync } from 'node:fs';
import { createServer } from 'node:http';
import net from 'node:net';
import os from 'node:os';
import path from 'node:path';
import { execFileSync, spawn } from 'node:child_process';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { build } from 'esbuild';
import { Builder, ByteBuffer } from 'flatbuffers';
import { chromium } from '@playwright/test';
import { FlatcRunner } from 'flatc-wasm/runner';
import { encodeFlatSqlQuery } from 'space-data-module-sdk/runtime-host';
import { QRP, QRPRow, QRPValue, qrpKind, qrpValueKind } from 'spacedatastandards.org/lib/js/QRP/main.js';
import {
  OMM, OMMT, OMMUserDefinedParameterT,
  ephemerisFormat, meanElementSource, timingStandard,
} from 'spacedatastandards.org/lib/js/OMM/main.js';
import {
  TBS, TBST, TBSConsensusT, TBSProvenanceT,
  tbsMergeMethod, tbsRadioClass,
} from 'spacedatastandards.org/lib/js/TBS/main.js';

const scriptDir = path.dirname(fileURLToPath(import.meta.url));
const sdnJsDir = path.resolve(scriptDir, '..');
const repoRoot = path.resolve(sdnJsDir, '..');

function freePort() {
  return new Promise((resolve, reject) => {
    const srv = net.createServer();
    srv.on('error', reject);
    srv.listen(0, '127.0.0.1', () => {
      const { port } = srv.address();
      srv.close(() => resolve(port));
    });
  });
}

async function findHeadlessShell() {
  if (process.env.GAUNTLET_HEADLESS_SHELL) return process.env.GAUNTLET_HEADLESS_SHELL;
  const cache = process.env.PLAYWRIGHT_BROWSERS_PATH
    ?? path.join(os.homedir(), process.platform === 'darwin' ? 'Library/Caches/ms-playwright' : '.cache/ms-playwright');
  for (const dir of (await fs.readdir(cache))
    .filter(d => /^chromium_headless_shell-\d+$/.test(d))
    .sort((a, b) => Number(b.split('-')[1]) - Number(a.split('-')[1]))) {
    for (const sub of await fs.readdir(path.join(cache, dir))) {
      const bin = path.join(cache, dir, sub, 'chrome-headless-shell');
      if (existsSync(bin)) return bin;
    }
  }
  throw new Error('Chromium headless shell required');
}

function buildOmmFrame() {
  const rec = new OMMT();
  rec.CCSDS_OMM_VERS = 3.0;
  rec.CREATION_DATE = '2026-12-21T00:00:00Z';
  rec.ORIGINATOR = 'SDN-724-PARITY';
  rec.OBJECT_NAME = 'ISS-PARITY-724';
  rec.OBJECT_ID = '1998-067A';
  rec.CENTER_NAME = 'EARTH';
  rec.TIME_SYSTEM = timingStandard.TAI;
  rec.MEAN_ELEMENT_THEORY = meanElementSource.DSST;
  rec.EPOCH = '2026-12-21T00:00:00Z';
  rec.MEAN_MOTION = 15.5;
  rec.ECCENTRICITY = 0.0004;
  rec.INCLINATION = 51.64;
  rec.EPHEMERIS_TYPE = ephemerisFormat.SDP4;
  rec.CLASSIFICATION_TYPE = 'U';
  rec.NORAD_CAT_ID = 25544;
  rec.CLASSIFICATION = 'UNCLASSIFIED';
  rec.MESSAGE_ID = 'msg-parity-724';
  rec.USER_DEFINED_PARAMETERS = [
    new OMMUserDefinedParameterT('SDN_PARITY', 'enum-cross-check'),
    new OMMUserDefinedParameterT('SECOND_PARAM', 'value-724'),
  ];
  const b = new Builder(512);
  OMM.finishSizePrefixedOMMBuffer(b, rec.pack(b));
  return b.asUint8Array().slice();
}

function buildTbsFrame() {
  const prov = new TBSProvenanceT(
    'parity-provider',
    'SDN Test Authority',
    'https://example.invalid/tbs',
    'mcc=310',
    '2026-12-21T00:00:00.000Z',
    'CC0-1.0',
    '',
    '',
    false,
    'nat-724',
    37.7749,
    -122.4194,
    true,
  );
  const consensus = new TBSConsensusT(
    tbsMergeMethod.SINGLE_SOURCE,
    1,
    1,
    'parity-provider',
    0,
    1.0,
    '2026-12-21T00:00:00.000Z',
  );
  const rec = new TBST();
  rec.ID = '310-410-100-724';
  rec.NATIVE_ID = 'nat-724';
  rec.RADIO = tbsRadioClass.NR;
  rec.MCC = 310;
  rec.MNC = 410;
  rec.TAC = 100;
  rec.CELL_ID = '724';
  rec.LATITUDE = 37.7749;
  rec.LONGITUDE = -122.4194;
  rec.SAMPLES = 42;
  rec.OPERATOR = 'ParityTel';
  rec.COUNTRY_CODE = 'US';
  rec.SOURCES = [prov];
  rec.CONSENSUS = consensus;
  const b = new Builder(512);
  TBS.finishSizePrefixedTBSBuffer(b, rec.pack(b));
  return b.asUint8Array().slice();
}

function decodeOmmParams(payloadBytes) {
  const bare = payloadBytes.length > 8 && String.fromCharCode(...payloadBytes.slice(8, 12)) === '$OMM'
    ? payloadBytes.subarray(4)
    : payloadBytes;
  const msg = OMM.getRootAsOMM(new ByteBuffer(bare));
  const params = [];
  for (let i = 0; i < msg.userDefinedParametersLength(); i++) {
    const p = msg.USER_DEFINED_PARAMETERS(i);
    params.push([p.PARAM_NAME(), p.PARAM_VALUE()]);
  }
  return {
    timeSystem: msg.TIME_SYSTEM(),
    meanElementTheory: msg.MEAN_ELEMENT_THEORY(),
    ephemerisType: msg.EPHEMERIS_TYPE(),
    params,
  };
}

function decodeTbsRadio(payloadBytes) {
  const bare = payloadBytes.length > 8 && String.fromCharCode(...payloadBytes.slice(8, 12)) === '$TBS'
    ? payloadBytes.subarray(4)
    : payloadBytes;
  const msg = TBS.getRootAsTBS(new ByteBuffer(bare));
  return { id: msg.ID(), radio: msg.RADIO(), mcc: msg.MCC(), mnc: msg.MNC() };
}

async function queryNodeSql(baseUrl, sql) {
  const res = await fetch(`${baseUrl}/api/v1/query`, {
    method: 'POST',
    headers: {
      'content-type': 'application/vnd.sdn.flatbuffers.stream',
      accept: 'application/vnd.sdn.flatbuffers.stream',
    },
    body: encodeFlatSqlQuery(sql),
  });
  const bytes = new Uint8Array(await res.arrayBuffer());
  if (!res.ok) throw new Error(`POST /api/v1/query failed (${res.status}): ${Buffer.from(bytes).toString('utf8')}`);
  const q = QRP.getSizePrefixedRootAsQRP(new ByteBuffer(bytes));
  if (q.KIND() === qrpKind.Error) throw new Error(`QRP error: ${q.ERROR_CODE()} ${q.MESSAGE()}`);
  assert.equal(q.KIND(), qrpKind.Page, `expected QRP Page, got ${q.KIND()}`);
  const columns = [];
  for (let i = 0; i < q.columnsLength(); i++) columns.push(q.COLUMNS(i)?.NAME() ?? '');
  const rows = [];
  const row = new QRPRow();
  const cell = new QRPValue();
  for (let i = 0; i < q.rowsLength(); i++) {
    q.ROWS(i, row);
    const values = [];
    for (let j = 0; j < row.cellsLength(); j++) {
      row.CELLS(j, cell);
      switch (cell.KIND()) {
        case qrpValueKind.Int: values.push(Number(cell.INT_VALUE())); break;
        case qrpValueKind.Double: values.push(cell.DOUBLE_VALUE()); break;
        case qrpValueKind.Text: values.push(cell.TEXT_VALUE()); break;
        case qrpValueKind.Bytes: values.push(cell.bytesValueArray()?.slice() ?? new Uint8Array()); break;
        case qrpValueKind.Bool: values.push(cell.BOOL_VALUE()); break;
        default: values.push(null); break;
      }
    }
    rows.push(values);
  }
  assert.ok(rows.length > 0, `expected rows from ${sql}`);
  return { columns, rows };
}

function startDaemon(binary, home, config, logPath, keyPassword) {
  const out = openSync(logPath, 'a');
  const child = spawn(binary, ['daemon', '--allow-multi-daemon', '--config', config], {
    cwd: home,
    env: {
      ...process.env,
      HOME: home,
      XDG_CACHE_HOME: path.join(home, '.cache'),
      SDN_STORE_FORMAT: '5',
      SDN_KEY_PASSWORD_FILE: keyPassword,
      SDM_MODULE_UNSIGNED_BUILD: '1',
      SDN_MODULE_SIGNING_AUDIT_LOG: path.join(home, 'module-signing.jsonl'),
    },
    stdio: ['ignore', out, out],
  });
  let exited = false;
  const done = new Promise(resolve => child.once('exit', (code, signal) => { exited = true; resolve({ code, signal }); }));
  return {
    child,
    done,
    isExited: () => exited,
    async waitReady(baseUrl, timeoutMs = 180_000) {
      const deadline = Date.now() + timeoutMs;
      while (!exited && Date.now() < deadline) {
        try {
          const r = await fetch(`${baseUrl}/api/v1/health`, { signal: AbortSignal.timeout(2000) });
          if (r.ok) return;
        } catch {}
        await new Promise(r => setTimeout(r, 400));
      }
      const tail = (await fs.readFile(logPath, 'utf8')).split('\n').slice(-25).join('\n');
      throw new Error(`daemon did not become ready:\n${tail}`);
    },
    async stop() {
      if (!exited) {
        child.kill('SIGTERM');
        await Promise.race([done, new Promise(r => setTimeout(r, 15_000))]);
        if (!exited) child.kill('SIGKILL');
      }
      await done;
    },
  };
}

const workRoot = await fs.mkdtemp(path.join(os.tmpdir(), 'sdn-enum-parity-'));
let daemon = null;
let browser = null;
let webServer = null;

try {
  let binary = process.argv[2] ? path.resolve(process.argv[2]) : '';
  if (!binary) {
    binary = path.join(workRoot, 'spacedatanetwork');
    execFileSync('bash', ['scripts/go-with-wasmedge.sh', 'build', '-o', binary, './cmd/spacedatanetwork'], {
      cwd: repoRoot,
      stdio: 'inherit',
      env: { ...process.env, GOFLAGS: process.env.GOFLAGS || '-p=4' },
    });
  }
  assert.ok(existsSync(binary), `binary must exist: ${binary}`);

  const home = path.join(workRoot, 'node-home');
  await fs.mkdir(home, { recursive: true });
  const port = await freePort();
  const ingestPort = await freePort();
  const config = path.join(home, 'config.yaml');
  await fs.writeFile(config, `mode: full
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
    allow: ["/api/v1/data/query", "/api/v1/data/scan", "/api/v1/query", "/api/v1/standards"]
publishing:
  enabled: true
  local_publish_addr: "127.0.0.1:${ingestPort}"
setup:
  data_path: "${home}/data"
`);

  const cacheRel = process.platform === 'darwin' ? 'Library/Caches' : '.cache';
  const hostAot = path.join(process.env.XDG_CACHE_HOME || path.join(os.homedir(), cacheRel), 'flatsql-aot');
  if (existsSync(hostAot)) {
    await fs.mkdir(path.join(home, cacheRel), { recursive: true });
    await fs.symlink(hostAot, path.join(home, cacheRel, 'flatsql-aot'));
  }
  const keyPassword = path.join(home, 'key-password');
  await fs.writeFile(keyPassword, crypto.randomBytes(32).toString('hex'), { mode: 0o400 });
  const daemonLog = path.join(workRoot, 'daemon.log');
  const baseUrl = `http://127.0.0.1:${port}`;

  daemon = startDaemon(binary, home, config, daemonLog, keyPassword);
  await daemon.waitReady(baseUrl);

  const ommFrame = buildOmmFrame();
  const tbsFrame = buildTbsFrame();

  for (const [schema, frame] of [['OMM.fbs', ommFrame], ['TBS.fbs', tbsFrame]]) {
    const resp = await fetch(`http://127.0.0.1:${ingestPort}/api/v1/data/publish/${schema}?provider_id=parity&source_name=enum-724`, {
      method: 'POST',
      headers: { 'content-type': 'application/vnd.sdn.flatbuffers.stream' },
      body: frame,
    });
    if (!resp.ok) throw new Error(`ingest ${schema} failed (${resp.status}): ${await resp.text()}`);
  }

  const ommSql = 'SELECT OBJECT_NAME, NORAD_CAT_ID, TIME_SYSTEM, MEAN_ELEMENT_THEORY, EPHEMERIS_TYPE, MESSAGE_ID FROM OMM WHERE NORAD_CAT_ID = 25544';
  const tbsSql = "SELECT ID, NATIVE_ID, RADIO, MCC, MNC FROM TBS WHERE ID = '310-410-100-724'";

  const nodeOmmBefore = (await queryNodeSql(baseUrl, ommSql)).rows[0];
  const nodeTbsBefore = (await queryNodeSql(baseUrl, tbsSql)).rows[0];
  assert.deepEqual(nodeOmmBefore, ['ISS-PARITY-724', 25544, timingStandard.TAI, meanElementSource.DSST, ephemerisFormat.SDP4, 'msg-parity-724']);
  assert.deepEqual(nodeTbsBefore, ['310-410-100-724', 'nat-724', tbsRadioClass.NR, 310, 410]);

  // Desktop/local-node restart durability check: stop and restart the Go daemon
  // on the same store directory and confirm identical decoded SQL results.
  await daemon.stop();
  daemon = startDaemon(binary, home, config, daemonLog, keyPassword);
  await daemon.waitReady(baseUrl);
  const nodeOmmAfter = (await queryNodeSql(baseUrl, ommSql)).rows[0];
  const nodeTbsAfter = (await queryNodeSql(baseUrl, tbsSql)).rows[0];
  assert.deepEqual(nodeOmmAfter, nodeOmmBefore);
  assert.deepEqual(nodeTbsAfter, nodeTbsBefore);
  const nodeOmmRaw = (await queryNodeSql(baseUrl, 'SELECT _data FROM OMM WHERE NORAD_CAT_ID = 25544')).rows[0][0];
  assert.deepEqual(decodeOmmParams(nodeOmmRaw), {
    timeSystem: timingStandard.TAI,
    meanElementTheory: meanElementSource.DSST,
    ephemerisType: ephemerisFormat.SDP4,
    params: [['SDN_PARITY', 'enum-cross-check'], ['SECOND_PARAM', 'value-724']],
  });

  // Fetch the node's own /api/v1/standards/{CODE}.fbs schemas and verify all
  // five spliced declarations from #724 are present.
  const ommSchemaRes = await fetch(`${baseUrl}/api/v1/standards/OMM.fbs`);
  const tbsSchemaRes = await fetch(`${baseUrl}/api/v1/standards/TBS.fbs`);
  assert.equal(ommSchemaRes.status, 200);
  assert.equal(tbsSchemaRes.status, 200);
  const ommSchemaText = await ommSchemaRes.text();
  const tbsSchemaText = await tbsSchemaRes.text();
  for (const sym of ['timingStandard', 'meanElementSource', 'ephemerisFormat', 'OMMUserDefinedParameter']) {
    assert.ok(ommSchemaText.includes(sym), `OMM.fbs response missing ${sym}`);
  }
  assert.ok(tbsSchemaText.includes('tbsRadioClass'), 'TBS.fbs response missing tbsRadioClass');

  // Compile the server-served schemas exactly as the browser/dashboard does.
  const flatc = await FlatcRunner.init();
  const compileSchema = (name, source) => {
    flatc.mountFile(`/${name}.fbs`, source);
    flatc.mountFile('/out/.keep', '');
    const res = flatc.runCommand(['--binary', '--schema', '-o', '/out', `/${name}.fbs`]);
    assert.equal(res.code, 0, `${name}.fbs failed to compile: ${res.stderr}`);
    return flatc.readFile(`/out/${name}.bfbs`).slice();
  };
  const ommSchema = { standardId: 'OMM', tableName: 'OMM', fileId: '$OMM', bfbs: compileSchema('OMM', ommSchemaText) };
  const tbsSchema = { standardId: 'TBS', tableName: 'TBS', fileId: '$TBS', bfbs: compileSchema('TBS', tbsSchemaText) };

  // Bundle sdn-js store for Node parity + deferred persistence cachedBytes + catalog-scale single-copy check.
  const engine = new URL(import.meta.resolve('flatsql')).pathname;
  const flatcPath = new URL(import.meta.resolve('flatc-wasm/runner')).pathname;
  const plugins = [{
    name: 'abs-pkgs',
    setup(b) {
      b.onResolve({ filter: /^flatsql$/ }, () => ({ path: engine, external: true }));
      b.onResolve({ filter: /^flatc-wasm\/runner$/ }, () => ({ path: flatcPath, external: true }));
    },
  }];
  await build({
    stdin: { contents: 'export * from "./src/local-flatsql.ts"; export * from "./src/engine-record-store.ts";', resolveDir: sdnJsDir },
    bundle: true, format: 'esm', platform: 'node', outfile: path.join(workRoot, 'store.mjs'), plugins,
  });
  const api = await import(pathToFileURL(path.join(workRoot, 'store.mjs')));

  const nodeStore = await api.FlatSQLEngineRecordStore.open({
    schemas: [ommSchema, tbsSchema],
    engine: { root: path.join(workRoot, 'sdn-js-data') },
  });
  try {
    await nodeStore.storeStream(ommFrame, { source: 'enum-724' });
    await nodeStore.storeStream(tbsFrame, { source: 'enum-724' });
    const stats = await nodeStore.standardsStore.getStats();
    assert.equal(stats.find(s => s.standardId === 'OMM').cachedBytes, ommFrame.length - 4);
    assert.equal(stats.find(s => s.standardId === 'TBS').cachedBytes, tbsFrame.length - 4);
    const jsOmmRow = (await nodeStore.sql(ommSql)).rows[0];
    const jsTbsRow = (await nodeStore.sql(tbsSql)).rows[0];
    assert.deepEqual(jsOmmRow, nodeOmmAfter);
    assert.deepEqual(jsTbsRow, nodeTbsAfter);
    const jsOmmRaw = (await nodeStore.sql('SELECT _data FROM OMM WHERE NORAD_CAT_ID = 25544')).rows[0][0];
    const jsTbsRaw = (await nodeStore.sql("SELECT _data FROM TBS WHERE ID = '310-410-100-724'")).rows[0][0];
    assert.deepEqual(decodeOmmParams(jsOmmRaw), {
      timeSystem: timingStandard.TAI,
      meanElementTheory: meanElementSource.DSST,
      ephemerisType: ephemerisFormat.SDP4,
      params: [['SDN_PARITY', 'enum-cross-check'], ['SECOND_PARAM', 'value-724']],
    });
    assert.deepEqual(decodeTbsRadio(jsTbsRaw), { id: '310-410-100-724', radio: tbsRadioClass.NR, mcc: 310, mnc: 410 });
  } finally {
    await nodeStore.close();
  }

  // Real Chromium headless shell OPFS parity + page.reload() OPFS restart check.
  const web = path.join(workRoot, 'web');
  await fs.mkdir(web, { recursive: true });
  const engineRoot = path.dirname(engine);
  const browserPlugins = [{
    name: 'browser-pkgs',
    setup(b) {
      b.onResolve({ filter: /^flatsql$/ }, () => ({ path: engine }));
      b.onResolve({ filter: /^flatc-wasm\/runner$/ }, () => ({ path: flatcPath }));
    },
  }];
  const browserCommon = {
    bundle: true, format: 'esm', platform: 'browser', target: 'es2022',
    external: ['node:*', 'module', 'fs', 'path', 'url', './runtime/*'], plugins: browserPlugins,
  };
  await build({ ...browserCommon, entryPoints: [path.join(sdnJsDir, 'src/ui/runtime/local-flatsql-store.worker.ts')], outfile: path.join(web, 'store.worker.mjs') });
  await build({
    ...browserCommon,
    stdin: {
      contents: `
        import { createWorkerLocalFlatSqlStore } from './src/ui/runtime/local-flatsql-worker-client.ts';
        const schemas = [
          { standardId: 'OMM', tableName: 'OMM', fileId: '$OMM', bfbs: new Uint8Array(${JSON.stringify(Array.from(ommSchema.bfbs))}) },
          { standardId: 'TBS', tableName: 'TBS', fileId: '$TBS', bfbs: new Uint8Array(${JSON.stringify(Array.from(tbsSchema.bfbs))}) },
        ];
        const ommFrame = new Uint8Array(${JSON.stringify(Array.from(ommFrame))});
        const tbsFrame = new Uint8Array(${JSON.stringify(Array.from(tbsFrame))});
        const options = {
          schemas,
          persistenceKey: 'enum-parity-724',
          engine: {
            wasmUrl: location.origin + '/flatsql.wasm',
            workerUrl: location.origin + '/runtime/browser-guest.mjs',
            threadWorkerUrl: location.origin + '/runtime/wasiThreadBrowserWorker.mjs',
            ioWorkerUrl: location.origin + '/runtime/opfsIoWorker.mjs',
          },
        };
        const open = () => createWorkerLocalFlatSqlStore(options, { createWorker: () => new Worker('/store.worker.mjs', { type: 'module' }) });
        window.runIngest = async () => {
          const s = await open();
          try {
            await s.ingestFlatBufferStream('OMM', ommFrame);
            await s.ingestFlatBufferStream('TBS', tbsFrame);
            const omm = (await s.query(${JSON.stringify(ommSql)}, 'OMM')).rows[0];
            const tbs = (await s.query(${JSON.stringify(tbsSql)}, 'TBS')).rows[0];
            const raw = Array.from((await s.query('SELECT _data FROM OMM WHERE NORAD_CAT_ID = 25544', 'OMM')).rows[0][0]);
            return { omm, tbs, raw };
          } finally { await s.destroy(); }
        };
        window.runReadAfterReload = async () => {
          const s = await open();
          try {
            const omm = (await s.query(${JSON.stringify(ommSql)}, 'OMM')).rows[0];
            const tbs = (await s.query(${JSON.stringify(tbsSql)}, 'TBS')).rows[0];
            const raw = Array.from((await s.query('SELECT _data FROM OMM WHERE NORAD_CAT_ID = 25544', 'OMM')).rows[0][0]);
            return { omm, tbs, raw };
          } finally { await s.destroy(); }
        };
        document.getElementById('status').textContent = 'Ready';
      `,
      resolveDir: sdnJsDir,
    },
    outfile: path.join(web, 'page.mjs'),
  });
  for (const file of ['flatsql.wasm', 'integrity.json']) await fs.copyFile(path.join(engineRoot, file), path.join(web, file));
  await fs.mkdir(path.join(web, 'runtime'), { recursive: true });
  await fs.cp(path.join(engineRoot, 'runtime'), path.join(web, 'runtime'), { recursive: true });
  await fs.writeFile(path.join(web, 'index.html'), '<!doctype html><p id="status">Opening</p><script type="module" src="/page.mjs"></script>');

  webServer = createServer(async (req, res) => {
    const file = path.resolve(web, '.' + (req.url === '/' ? '/index.html' : req.url));
    try {
      if (!file.startsWith(web + '/')) throw new Error('outside root');
      const data = await fs.readFile(file);
      res.writeHead(200, {
        'content-type': file.endsWith('.mjs') ? 'text/javascript' : file.endsWith('.html') ? 'text/html' : file.endsWith('.json') ? 'application/json' : 'application/octet-stream',
        'cross-origin-opener-policy': 'same-origin',
        'cross-origin-embedder-policy': 'require-corp',
      });
      res.end(data);
    } catch {
      res.writeHead(req.url === '/favicon.ico' ? 204 : 404);
      res.end();
    }
  });
  await new Promise(resolve => webServer.listen(0, '127.0.0.1', resolve));

  const shell = await findHeadlessShell();
  browser = await chromium.launch({ executablePath: shell, headless: true });
  const page = await browser.newPage();
  const errors = [];
  page.on('pageerror', e => errors.push(e.message));
  page.on('console', m => { if (m.type() === 'error') errors.push(m.text()); });

  await page.goto(`http://127.0.0.1:${webServer.address().port}/`);
  await page.waitForFunction(() => document.getElementById('status')?.textContent === 'Ready', null, { timeout: 30_000 });
  const beforeReload = await page.evaluate(() => window.runIngest());
  assert.deepEqual(beforeReload.omm, nodeOmmAfter);
  assert.deepEqual(beforeReload.tbs, nodeTbsAfter);
  assert.deepEqual(decodeOmmParams(new Uint8Array(beforeReload.raw)), {
    timeSystem: timingStandard.TAI,
    meanElementTheory: meanElementSource.DSST,
    ephemerisType: ephemerisFormat.SDP4,
    params: [['SDN_PARITY', 'enum-cross-check'], ['SECOND_PARAM', 'value-724']],
  });

  // Real browser OPFS restart (full page reload + fresh Worker open over OPFS).
  await page.reload();
  await page.waitForFunction(() => document.getElementById('status')?.textContent === 'Ready', null, { timeout: 30_000 });
  const afterReload = await page.evaluate(() => window.runReadAfterReload());
  assert.deepEqual(afterReload.omm, nodeOmmAfter);
  assert.deepEqual(afterReload.tbs, nodeTbsAfter);
  assert.deepEqual(decodeOmmParams(new Uint8Array(afterReload.raw)), {
    timeSystem: timingStandard.TAI,
    meanElementTheory: meanElementSource.DSST,
    ephemerisType: ephemerisFormat.SDP4,
    params: [['SDN_PARITY', 'enum-cross-check'], ['SECOND_PARAM', 'value-724']],
  });
  assert.deepEqual(errors, []);

  console.log('PASS #724 standard-enum-parity E2E: Go daemon (restart) == Node sdn-js == Chromium OPFS (reload) on timingStandard=TAI, meanElementSource=DSST, ephemerisFormat=SDP4, tbsRadioClass=NR, OMMUserDefinedParameter');
} finally {
  if (browser) await browser.close().catch(() => {});
  if (webServer) await new Promise(resolve => webServer.close(resolve));
  if (daemon) await daemon.stop().catch(() => {});
  await fs.rm(workRoot, { recursive: true, force: true });
}
