#!/usr/bin/env node
/**
 * E2E for stack #3335: the main SDN package has no load-time side effect in a
 * dedicated worker, while the `./network-worker` entry still binds itself.
 *
 *   1. A plain module worker imports dist/index.mjs, is sent a foreign message
 *      ({id, op:"open"}, the catalog cache worker's protocol) and must not
 *      answer (the network handler answered "unknown worker request kind").
 *   2. The same for dist/ops/index.mjs.
 *   3. A module worker on dist/workers/sdn-network.worker.mjs still answers its
 *      own protocol ({id, kind:"listTopics"} -> {id, ok:false, ...}).
 *
 * Run: npm run build:core && node scripts/network-worker-side-effect.e2e.mjs
 * Runs in Chromium's headless shell (stack graph/e2e/headless.mjs).
 */
import assert from 'node:assert/strict';
import fs from 'node:fs';
import http from 'node:http';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const stack = process.env.SDN_STACK_ROOT || '/Users/tj/software/spacedatanetwork-stack';
const { withHeadlessShell, loadPage } = await import(pathToFileURL(path.join(stack, 'graph/e2e/headless.mjs')).href);

const MIME = { '.mjs': 'text/javascript', '.js': 'text/javascript', '.wasm': 'application/wasm', '.json': 'application/json', '.html': 'text/html' };
const PAGE = `<!doctype html><meta charset=utf-8><title>#3335</title><script>
window.probe = (url, message, waitMs) => new Promise((resolve) => {
  const replies = [];
  let error = null;
  const w = new Worker(url, { type: 'module' });
  w.onerror = (e) => { error = String(e.message || 'worker error'); };
  w.onmessage = (e) => replies.push(e.data);
  setTimeout(() => { w.postMessage(message); }, 1000);
  setTimeout(() => { w.terminate(); resolve({ replies, error }); }, 1000 + waitMs);
});
</script>`;
const server = http.createServer((req, res) => {
  const url = new URL(req.url, 'http://x');
  if (url.pathname === '/') { res.setHeader('content-type', 'text/html'); res.end(PAGE); return; }
  const file = path.join(root, path.normalize(url.pathname));
  if (!file.startsWith(root + path.sep) || !fs.existsSync(file) || !fs.statSync(file).isFile()) { res.statusCode = 404; res.end(); return; }
  res.setHeader('content-type', MIME[path.extname(file)] || 'application/octet-stream');
  fs.createReadStream(file).pipe(res);
});
await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
const origin = `http://127.0.0.1:${server.address().port}`;

try {
  const out = await withHeadlessShell(async (shell) => {
    const probes = {
      main: { url: '/dist/index.mjs', message: { id: 1, op: 'open' } },
      ops: { url: '/dist/ops/index.mjs', message: { id: 2, op: 'call' } },
      networkWorker: { url: '/dist/workers/sdn-network.worker.mjs', message: { id: 3, kind: 'listTopics' } },
    };
    const expr = `Promise.all(${JSON.stringify(Object.entries(probes))}.map(async ([k, p]) => [k, await window.probe(p.url, p.message, 2000)])).then(Object.fromEntries)`;
    const page = await loadPage(shell, origin + '/', { settleMs: 500, evaluate: expr });
    return page.evaluated;
  });
  console.log(JSON.stringify(out));
  for (const name of ['main', 'ops']) {
    assert.equal(out[name].error, null, `${name}: worker failed to load: ${out[name].error}`);
    assert.deepEqual(out[name].replies, [], `${name}: the library answered a foreign message: ${JSON.stringify(out[name].replies)}`);
  }
  assert.equal(out.networkWorker.error, null, `network-worker failed to load: ${out.networkWorker.error}`);
  assert.equal(out.networkWorker.replies.length, 1, 'network-worker entry did not answer its own protocol');
  assert.equal(out.networkWorker.replies[0].id, 3);
  assert.equal(out.networkWorker.replies[0].ok, false);
  assert.match(out.networkWorker.replies[0].error, /not initialized/);
  console.log('PASS network-worker-side-effect: library is silent, ./network-worker still binds');
} finally {
  server.close();
}
