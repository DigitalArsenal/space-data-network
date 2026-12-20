/**
 * Browser leg of the wallet E2E (stack #3255), headless Chromium. Serves dist/
 * as /sdn-js/ and a wallet runtime (the site's live one in the check) as
 * /wallet-wasm/, behind an import map like the site's:
 *   hd-wallet-wasm -> /wallet-wasm/runtime/index.mjs?v=<version>
 * Import maps do NOT apply in workers, so this proves:
 *   a. a module worker loads dist/index.mjs and opens nothing wallet-related;
 *      an unconfigured wallet call there fails explicitly (no silent fallback);
 *      a worker handed the served runtime URL does a wallet round trip;
 *   b. the page's sdn-js runtime IS the page's own `import 'hd-wallet-wasm'`
 *      namespace (one module record, one runtime fetch);
 *   c. the network worker initializes through walletRuntimeUrl.
 * Control: a worker importing the bare specifier directly fails.
 */
import assert from 'node:assert/strict';
import fs from 'node:fs';
import http from 'node:http';
import path from 'node:path';

const MIME = { '.mjs': 'text/javascript', '.js': 'text/javascript', '.wasm': 'application/wasm', '.html': 'text/html', '.json': 'application/json' };

const WORKER = `
const q = new URL(self.location.href).searchParams;
const out = { mode: q.get('mode') };
try {
  const sdn = await import('/sdn-js/index.mjs');
  out.loaded = typeof sdn.FlatSQLEngineRecordStore;
  const wallet = () => performance.getEntriesByType('resource').map((e) => e.name).filter((n) => /wallet-wasm/.test(n));
  out.walletFetchesAfterLoad = wallet();
  if (q.get('mode') === 'configured') sdn.configureHDWalletRuntime({ url: q.get('runtime') });
  const realError = console.error; const errors = []; console.error = (...a) => errors.push(String(a[0]));
  out.initResult = await sdn.initHDWallet();
  console.error = realError;
  out.initErrors = errors;
  if (out.initResult) {
    const seed = crypto.getRandomValues(new Uint8Array(64));
    const id = await sdn.deriveIdentity(seed);
    const msg = new TextEncoder().encode('worker round trip');
    const sig = await sdn.sign(id.signingKey.privateKey, msg);
    out.roundTrip = (await sdn.verify(id.signingKey.publicKey, msg, sig)) === true;
    out.walletFetchesAfterInit = wallet();
  }
} catch (e) { out.error = String(e && e.message || e); }
postMessage(out);
`;
const CONTROL = `
let out = {};
try { await import('hd-wallet-wasm'); out.imported = true; } catch (e) { out.imported = false; out.error = String(e.message || e); }
postMessage(out);
`;

const PAGE = (version) => `<!doctype html><meta charset="utf-8"><script type="importmap">
{"imports":{"hd-wallet-wasm":"/wallet-wasm/runtime/index.mjs?v=${version}"}}</script>
<script type="module">
const spawn = (url) => new Promise((resolve) => {
  const w = new Worker(url, { type: 'module' });
  w.onmessage = (e) => { resolve(e.data); w.terminate(); };
  w.onerror = (e) => { resolve({ workerError: String(e.message || 'worker failed to load') }); w.terminate(); };
});
window.result = (async () => {
  const out = {};
  const wallet = await import('hd-wallet-wasm');
  const runtimeUrl = import.meta.resolve('hd-wallet-wasm');
  out.runtimeUrl = runtimeUrl;
  const sdn = await import('/sdn-js/index.mjs');
  out.beforeInit = (() => { try { sdn.requireHDWalletRuntime(); return 'loaded'; } catch { return 'not loaded'; } })();
  out.initResult = await sdn.initHDWallet();
  out.sameNamespace = (await sdn.loadHDWalletRuntime()) === wallet && sdn.requireHDWalletRuntime() === wallet;
  const seed = crypto.getRandomValues(new Uint8Array(64));
  const id = await sdn.deriveIdentity(seed);
  const msg = new TextEncoder().encode('page round trip');
  const sig = await sdn.sign(id.signingKey.privateKey, msg);
  out.roundTrip = (await sdn.verify(id.signingKey.publicKey, msg, sig)) === true;
  out.epmForwarder = typeof sdn.buildEPMSigningContent === 'function' && sdn.buildCanonicalPayload !== wallet.buildCanonicalPayload;
  out.pageRuntimeFetches = performance.getEntriesByType('resource').map((e) => e.name).filter((n) => /runtime\\/index\\.mjs/.test(n));
  out.control = await spawn('/t/control.mjs');
  out.unconfigured = await spawn('/t/worker.mjs?mode=unconfigured');
  out.configured = await spawn('/t/worker.mjs?mode=configured&runtime=' + encodeURIComponent(runtimeUrl));
  const nw = new Worker('/sdn-js/workers/sdn-network.worker.mjs', { type: 'module' });
  out.networkWorker = await new Promise((resolve) => {
    const t = setTimeout(() => resolve({ timeout: true }), 60000);
    nw.onerror = (e) => { clearTimeout(t); resolve({ workerError: String(e.message || 'failed to load') }); };
    nw.onmessage = (e) => { if (e.data && e.data.id === 1) { clearTimeout(t); resolve({ ok: e.data.ok, error: e.data.error, peerId: typeof e.data.peerId }); } };
    nw.postMessage({ id: 1, kind: 'init', config: { offlineMode: true, enableStorage: false, walletRuntimeUrl: runtimeUrl } });
  });
  nw.terminate();
  return out;
})().catch((e) => ({ fatal: String(e && e.stack || e) }));
</script>`;

export async function runBrowserLeg({ dist, walletDir, say, tmp }) {
  const version = JSON.parse(fs.readFileSync(path.join(walletDir, 'package.json'), 'utf8')).version;
  const testDir = path.join(tmp, 'browser-www');
  fs.mkdirSync(testDir, { recursive: true });
  fs.writeFileSync(path.join(testDir, 'worker.mjs'), WORKER);
  fs.writeFileSync(path.join(testDir, 'control.mjs'), CONTROL);
  fs.writeFileSync(path.join(testDir, 'index.html'), PAGE(version));
  const roots = [['/sdn-js/', dist], ['/wallet-wasm/runtime/', path.join(walletDir, 'dist/runtime')], ['/wallet-wasm/', path.join(walletDir, 'dist')], ['/t/', testDir]];
  const server = http.createServer((req, res) => {
    const pathname = decodeURIComponent(new URL(req.url, 'http://x').pathname);
    if (pathname === '/') { res.setHeader('content-type', 'text/html'); return res.end(fs.readFileSync(path.join(testDir, 'index.html'))); }
    for (const [prefix, dir] of roots) {
      if (!pathname.startsWith(prefix)) continue;
      const file = path.join(dir, pathname.slice(prefix.length));
      if (!file.startsWith(dir) || !fs.existsSync(file) || !fs.statSync(file).isFile()) continue;
      res.setHeader('content-type', MIME[path.extname(file)] ?? 'application/octet-stream');
      return res.end(fs.readFileSync(file));
    }
    res.statusCode = 404; res.end('not found');
  });
  await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
  const origin = `http://127.0.0.1:${server.address().port}`;
  const { chromium } = await import(process.env.PLAYWRIGHT_MODULE ?? 'playwright');
  const browser = await chromium.launch();
  try {
    const page = await browser.newPage();
    const pageErrors = [];
    page.on('pageerror', (e) => pageErrors.push(String(e)));
    const runtimeRequests = [];
    page.context().on('request', (req) => { if (/\/runtime\/index\.mjs/.test(req.url())) runtimeRequests.push(req.url()); });
    await page.goto(`${origin}/`);
    await page.waitForFunction(() => window.result, null, { timeout: 120000 });
    const r = await page.evaluate(() => window.result);
    assert.equal(r.fatal, undefined, `page: ${r.fatal}`);
    // page: the page's own instance
    assert.equal(r.beforeInit, 'not loaded');
    assert.equal(r.initResult, true, 'page: initHDWallet');
    assert.ok(r.sameNamespace, "page: sdn-js's wallet runtime is the page's own `hd-wallet-wasm` module namespace");
    assert.ok(r.roundTrip, 'page: ML-DSA-65 round trip through the page wallet');
    assert.equal(r.pageRuntimeFetches.length, 1, `page: ONE runtime module fetched: ${r.pageRuntimeFetches}`);
    assert.ok(r.pageRuntimeFetches[0].endsWith(`/wallet-wasm/runtime/index.mjs?v=${version}`), 'page: the import-map URL, version query included');
    // control: workers have no import map
    assert.equal(r.control.imported, false, `control: a worker importing the bare specifier must fail (${JSON.stringify(r.control)})`);
    // a. worker loads sdn-js and touches no wallet
    assert.equal(r.unconfigured.error, undefined, `worker: dist/index.mjs loads: ${r.unconfigured.error}`);
    assert.equal(r.unconfigured.loaded, 'function');
    assert.deepEqual(r.unconfigured.walletFetchesAfterLoad, [], 'worker: loading sdn-js fetches nothing wallet-related');
    assert.equal(r.unconfigured.initResult, false, 'worker: an unconfigured wallet call fails explicitly');
    assert.ok(r.unconfigured.initErrors.length > 0, 'worker: and says so');
    assert.equal(r.configured.error, undefined, `worker(configured): ${r.configured.error}`);
    assert.deepEqual(r.configured.walletFetchesAfterLoad, [], 'worker(configured): nothing wallet-related until a wallet call');
    assert.equal(r.configured.initResult, true, 'worker(configured): initHDWallet through the served runtime URL');
    assert.ok(r.configured.roundTrip, 'worker(configured): ML-DSA-65 round trip');
    assert.ok(r.configured.walletFetchesAfterInit.some((n) => n === r.runtimeUrl), "worker(configured): loaded the page's exact runtime URL");
    // c. network worker
    assert.equal(runtimeRequests.length, 3, `runtime requested by the page, the configured worker and the network worker only, all at one URL: ${runtimeRequests}`);
    assert.equal(new Set(runtimeRequests).size, 1, 'one runtime URL');
    assert.deepEqual(r.networkWorker, { ok: true, error: undefined, peerId: 'string' }, `network worker init: ${JSON.stringify(r.networkWorker)}`);
    say(`browser (chromium ${browser.version()}): import map ${r.runtimeUrl.replace(origin, '')}; page runtime === sdn-js runtime, 1 runtime fetch; control worker bare import fails; worker loads sdn-js with 0 wallet fetches, unconfigured wallet call fails explicitly, configured worker round-trips ML-DSA-65 via ${r.runtimeUrl.replace(origin, '')}; network worker init ok through walletRuntimeUrl (wallet ops: SDNNode.create -> initHDWallet)`);
    assert.deepEqual(pageErrors, [], 'no page errors');
  } finally {
    await browser.close();
    server.close();
  }
}
