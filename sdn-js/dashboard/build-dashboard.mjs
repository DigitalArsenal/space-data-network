#!/usr/bin/env node
/*
 * Reproducible build of the SDN Node Status $APP homepage.
 *
 *   1. vite + viteSingleFile  →  ONE self-contained dist/index.html
 *      (inline script + inline style; /fonts/*.woff2 + /ws/status stay as
 *      same-origin references the node serves).
 *   2. Compute the sha256 of every inline <script> so the served page runs
 *      under a STRICT CSP (script-src 'self' — no 'unsafe-inline'): the exact
 *      appSurfaceCSP-grade policy Iris set, plus the script hash(es).
 *   3. Emit the artifact + its CSP next to the Go embed:
 *        sdn-server/cmd/spacedatanetwork/embedded/dashboard.html
 *        sdn-server/cmd/spacedatanetwork/embedded/dashboard.csp
 *      Go go:embed's both, so the CSP always matches the shipped bytes.
 *   4. The same build of the `home` app, the node's public homepage, emitted as
 *        embedded/homepage.html + embedded/homepage.csp
 *      (served at https://<peer-label>.spacedatanetwork.org and at /home/).
 *
 * Run: `node dashboard/build-dashboard.mjs` from sdn-js (or npm run build:dashboard).
 */
import { spawnSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import {
  buildDashboardEntry,
  readCommittedOutputsManifest,
  writeCommittedOutputsManifest,
} from '../../scripts/lib/committed-outputs.mjs';

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const distHtml = path.resolve(__dirname, 'dist/index.html');
const embedDir = path.resolve(__dirname, '../../sdn-server/cmd/spacedatanetwork/embedded');
const outHtml = path.join(embedDir, 'dashboard.html');
const outCsp = path.join(embedDir, 'dashboard.csp');

// --- 0. Owner-ruled copy, BEFORE the build ----------------------------------
// Scans the design source. Fails on a new offender, or on a change in the count
// of a recorded one, naming both sides. See check-owner-ruled-copy.mjs for why
// this is a build step and not a manual one.
function guard(mode) {
  const r = spawnSync(process.execPath, [path.join(__dirname, 'check-owner-ruled-copy.mjs'), mode], {
    cwd: __dirname,
    stdio: 'inherit'
  });
  if (r.status !== 0) process.exit(r.status ?? 1);
}
guard('--sources');

// --- 0b. Browser engine artifact (embed == pin law) --------------------------
// The dashboard's data worker runs flatsql's wasm from the node's /sdn-js lane
// (same-origin), so the node embeds the engine binary and serves it signed
// with its publisher key as a module artifact (owner 2026-10-07; sdn-server
// conjunction_ui.go browserEngine). It is regenerated from the installed
// flatsql on every embed build, and the build refuses an install that does not satisfy
// sdn-js's flatsql pin: the embedded engine must equal the pin, never drift
// behind it (sdn-server's own engine is held to the same law).
// The dashboard source is the private SpaceAware-UI submodule, which clones
// and CI skip (update = none in .gitmodules): the embedded build ships in the
// repo, so the node builds without it. Rebuilding the embed needs it.
const uiPkgPath = path.resolve(__dirname, '../spaceaware-ui/package.json');
if (!fs.existsSync(uiPkgPath)) {
  console.error('[build-dashboard] sdn-js/spaceaware-ui is not checked out. The dashboard source is a private submodule; with access, run: git submodule update --init --checkout sdn-js/spaceaware-ui');
  process.exit(1);
}
const sdnJsPkg = JSON.parse(fs.readFileSync(path.resolve(__dirname, '../package.json'), 'utf8'));
const flatsqlPin = sdnJsPkg.dependencies?.flatsql ?? sdnJsPkg.devDependencies?.flatsql ?? null;
const flatsqlPkgPath = path.resolve(__dirname, '../node_modules/flatsql/package.json');
if (!flatsqlPin || !fs.existsSync(flatsqlPkgPath)) {
  console.error(`[build-dashboard] flatsql pin ${flatsqlPin ?? '(none)'} / install ${fs.existsSync(flatsqlPkgPath) ? 'present' : 'missing'} — run npm install in sdn-js`);
  process.exit(1);
}
const flatsqlVersion = JSON.parse(fs.readFileSync(flatsqlPkgPath, 'utf8')).version;
if (!versionSatisfiesPin(flatsqlVersion, flatsqlPin)) {
  console.error(
    `[build-dashboard] installed flatsql ${flatsqlVersion} does not satisfy the sdn-js pin ${flatsqlPin} — ` +
      'the embedded engine must equal the pin (embed == pin law); reinstall before building'
  );
  process.exit(1);
}
const engineWasmSrc = path.resolve(__dirname, '../node_modules/flatsql/wasm/flatsql.wasm');
const serverEngineWasmPath = path.resolve(__dirname, '../../sdn-server/internal/flatsqlrt/flatsql.wasm');
const engineDir = path.join(embedDir, 'sdn-js');
const engineWasm = fs.readFileSync(engineWasmSrc);
const serverEngineWasm = fs.readFileSync(serverEngineWasmPath);
const engineSha = createHash('sha256').update(engineWasm).digest('hex');
const serverEngineSha = createHash('sha256').update(serverEngineWasm).digest('hex');
if (engineSha !== serverEngineSha) {
  console.error(
    `[build-dashboard] sdn-server/internal/flatsqlrt/flatsql.wasm (sha256 ${serverEngineSha}) ` +
      `does not match installed flatsql ${flatsqlVersion} (sha256 ${engineSha}) — ` +
      'conjunction_ui serves flatsqlrt.P4ThreadsWasm() directly (single embedded engine copy, embed == pin law)'
  );
  process.exit(1);
}
fs.mkdirSync(engineDir, { recursive: true });
fs.rmSync(path.join(engineDir, 'flatsql.wasm'), { force: true });
// The unified browser host starts these module scripts from the same origin.
const runtimeDir = path.join(engineDir, 'runtime');
fs.mkdirSync(runtimeDir, { recursive: true });
for (const file of ['browser-guest.mjs', 'wasiThreadBrowserWorker.mjs', 'opfsIoWorker.mjs', 'LICENSE.sdk.txt', 'NOTICE.txt']) {
  fs.copyFileSync(path.resolve(__dirname, '../node_modules/flatsql/wasm/runtime', file), path.join(runtimeDir, file));
}
fs.rmSync(path.join(engineDir, 'integrity.json'), { force: true });
console.log(
  `[build-dashboard] verified single embedded engine ${path.relative(process.cwd(), serverEngineWasmPath)} ` +
    `(flatsql ${flatsqlVersion}, ${engineWasm.byteLength} bytes, sha256 ${engineSha})`
);

/**
 * Exact / caret / tilde pin check for the flatsql dependency — the only range
 * forms package.json uses here. Anything else is refused loudly rather than
 * guessed at.
 */
function versionSatisfiesPin(version, pin) {
  const parse = (value) => {
    const m = /^(\d+)\.(\d+)\.(\d+)$/.exec(String(value).trim());
    if (!m) throw new Error(`[build-dashboard] unsupported flatsql version/pin form: ${value}`);
    return m.slice(1).map(Number);
  };
  const range = String(pin).trim();
  const op = /^[\^~=]/.test(range) ? range[0] : '';
  const base = parse(op ? range.slice(1) : range);
  const actual = parse(version);
  const cmp = actual[0] - base[0] || actual[1] - base[1] || actual[2] - base[2];
  if (op === '^') return actual[0] === base[0] && cmp >= 0;
  if (op === '~') return actual[0] === base[0] && actual[1] === base[1] && cmp >= 0;
  return cmp === 0;
}

// --- 1. Build ---------------------------------------------------------------
/**
 * The CSP source for every non-empty inline <script> in a built page, so the
 * page runs under script-src 'self' plus exactly these hashes.
 */
function inlineScriptHashes(page) {
  const inlineScript = /<script(?![^>]*\bsrc=)[^>]*>([\s\S]*?)<\/script>/gi;
  const out = [];
  let m;
  while ((m = inlineScript.exec(page)) !== null) {
    const body = m[1];
    if (body.trim().length === 0) continue;
    out.push(`'sha256-${createHash('sha256').update(body, 'utf8').digest('base64')}'`);
  }
  return out;
}

const viteBin = path.resolve(__dirname, '../node_modules/vite/bin/vite.js');
const build = spawnSync(process.execPath, [viteBin, 'build'], {
  cwd: __dirname,
  stdio: 'inherit'
});
if (build.status !== 0) {
  console.error('[build-dashboard] vite build failed');
  process.exit(build.status ?? 1);
}

// --- 2. Hash the inline scripts --------------------------------------------
const html = fs.readFileSync(distHtml, 'utf8');
const hashes = inlineScriptHashes(html);
if (hashes.length === 0) {
  console.error('[build-dashboard] no inline scripts found — CSP would block nothing to run');
  process.exit(1);
}

// The import map is an INLINE script too (contract §11.4): hd-wallet-ui's
// modules import the bare specifier "hd-wallet-wasm" and only the map can
// resolve it. Its hash is in `hashes` above by construction — this asserts it,
// because a map dropped by a future bundler change would break sign-in at
// runtime with a CSP refusal and nothing else.
const importMap = /<script[^>]*type=["']importmap["'][^>]*>([\s\S]*?)<\/script>/i.exec(html);
if (!importMap) {
  console.error('[build-dashboard] the hd-wallet-wasm import map is missing from the built page');
  process.exit(1);
}
// A cache-busting query (?v=2.0.29 on a restage) is fine; an absolute URL is
// not. The point of the check is the ORIGIN, not the exact string.
if (!/"hd-wallet-wasm"\s*:\s*"\/wallet-wasm\/runtime\/index\.mjs(\?[^"]*)?"/.test(importMap[1])) {
  console.error('[build-dashboard] the import map must resolve hd-wallet-wasm to this node, not an external origin');
  process.exit(1);
}
const mapHash = `'sha256-${createHash('sha256').update(importMap[1], 'utf8').digest('base64')}'`;
if (!hashes.includes(mapHash)) {
  console.error('[build-dashboard] the import map hash is not in script-src — it would be blocked');
  process.exit(1);
}

// --- 3. Compose the CSP -----------------------------------------------------
// appSurfaceCSP-grade (Iris ruling in graph/tasks/nst-dashboard-serve.md), with
// the built page's inline-script hash(es) so a strict script-src 'self' can run
// the single-file bundle. Fonts/WS/records are same-origin ('self'); wss:/https:
// let the same file connect to a remote node's feed when opened cross-origin.
//
// font-src ALSO admits data:, deliberately (sdn-dashboard-csp-data-font-20261024).
// The single-file build inlines every asset the page imports, by contract
// (viteSingleFile; vite.config.mjs lets only .wasm and .mp4 stay files): the 28
// @fontsource Inter faces are data: URLs in the page, and ag-grid's stylesheet
// embeds its icon font (agGridQuartz) the same way. A data: URL carries its own
// bytes and names no origin, so admitting it widens nothing the node's own bytes
// do not already hold; the fonts the node serves stay 'self' (/fonts/*.woff2).
// Dropping data: here would refuse all of them and ag-grid's icons. The CLIENT
// build (spaceaware-ui, font-src 'self') has no such contract: it lifts its
// stylesheets' inline fonts into files instead (src/vite.config.ts,
// extractInlineCssFonts), so its policy did not change.
const csp = [
  "default-src 'self'",
  "base-uri 'none'",
  "object-src 'none'",
  "frame-ancestors 'none'",
  "form-action 'none'",
  `script-src 'self' 'wasm-unsafe-eval' ${hashes.join(' ')}`,
  "worker-src 'self' blob:",
  // The CONSOLE tab frames the SpaceAware console on its own origin, where the
  // OrbPro engine key is licensed (the node never holds one). 'self' keeps the
  // node's own module app pages frameable.
  "frame-src 'self' https://spaceaware.io",
  "connect-src 'self' wss: https:",
  "style-src 'self' 'unsafe-inline'",
  "font-src 'self' data:",
  "img-src 'self' data:"
].join('; ');

// --- 4. Emit ----------------------------------------------------------------
fs.mkdirSync(embedDir, { recursive: true });
fs.writeFileSync(outHtml, html);
fs.writeFileSync(outCsp, csp + '\n');

// Buffer.byteLength, NOT html.length: a JS string's length counts UTF-16 code
// units, and this page is full of multi-byte characters (· › ‹ … ⚙ ◉ ◍), so
// html.length under-reports the artifact by ~216 bytes. Byte provenance is the
// discipline this whole surface is verified with — a build step that prints a
// byte count must print the real one, or it sends the next agent hunting a
// phantom delta between "what the build said" and what the node serves.
console.log(
  `[build-dashboard] wrote ${path.relative(process.cwd(), outHtml)} (${Buffer.byteLength(html, 'utf8')} bytes,` +
    ` sha256 ${createHash('sha256').update(html, 'utf8').digest('hex')})`
);
console.log(`[build-dashboard] wrote ${path.relative(process.cwd(), outCsp)} (${hashes.length} inline-script hash(es))`);
console.log(`[build-dashboard] CSP: ${csp}`);

// --- 4b. Media the page plays ------------------------------------------------
// Video never rides in the page (vite.config.mjs): Vite emits it to
// dist/media/<name>-<hash>, and the node embeds that folder and serves it at
// /media/ (conjunction_ui.go), so it ships in the binary and loads only when
// a reader opens it (owner 2026-10-07: the Node Directory explainer).
const mediaDist = path.resolve(__dirname, 'dist/media');
const mediaOut = path.join(embedDir, 'media');
fs.rmSync(mediaOut, { recursive: true, force: true });
fs.mkdirSync(mediaOut, { recursive: true });
for (const name of fs.existsSync(mediaDist) ? fs.readdirSync(mediaDist) : []) {
  fs.copyFileSync(path.join(mediaDist, name), path.join(mediaOut, name));
  console.log(`[build-dashboard] staged media/${name} (${fs.statSync(path.join(mediaOut, name)).size} bytes)`);
}

// --- 5. Owner-ruled copy, AFTER the build -----------------------------------
// The source scan can pass while the artifact still carries the copy — via a
// consumer-side rule, an inlined vendor chunk, or a path the scan does not
// cover. This is the scope that actually proves it did not reach the user, so
// it runs on the emitted bytes, last.
guard('--artifact');

// --- The node's public homepage ---------------------------------------------
// The same build of the `home` app: the page a node serves at
// https://<peer-label>.spacedatanetwork.org and at /home/ (owner 2026-10-05).
// It reads only its own origin (the operator's document and the node's EPM
// card), so its policy carries no wasm, worker, frame or remote connect source.
const homeBuild = spawnSync(process.execPath, [viteBin, 'build'], {
  cwd: __dirname,
  stdio: 'inherit',
  env: { ...process.env, SDN_DASHBOARD_APP: 'home' }
});
if (homeBuild.status !== 0) {
  console.error('[build-dashboard] homepage build failed');
  process.exit(homeBuild.status ?? 1);
}
const homeHtml = fs.readFileSync(path.resolve(__dirname, 'dist/home/index.html'), 'utf8');
const homeHashes = inlineScriptHashes(homeHtml);
if (homeHashes.length === 0) {
  console.error('[build-dashboard] the homepage has no inline script — CSP would block nothing to run');
  process.exit(1);
}
const homeCsp = [
  "default-src 'self'",
  "base-uri 'none'",
  "object-src 'none'",
  "frame-ancestors 'none'",
  "form-action 'none'",
  // The 3D models (three.js): the meshopt decoder compiles WebAssembly, and
  // the glTF loader hands embedded textures over as blob: URLs it makes itself.
  `script-src 'self' 'wasm-unsafe-eval' ${homeHashes.join(' ')}`,
  "connect-src 'self' blob:",
  "style-src 'self' 'unsafe-inline'",
  // data: for the same reason as the dashboard's: the single-file build inlines the page's fonts.
  "font-src 'self' data:",
  "img-src 'self' data: blob:"
].join('; ');
fs.writeFileSync(path.join(embedDir, 'homepage.html'), homeHtml);
fs.writeFileSync(path.join(embedDir, 'homepage.csp'), homeCsp + '\n');
console.log(
  `[build-dashboard] wrote homepage.html (${Buffer.byteLength(homeHtml, 'utf8')} bytes,` +
    ` sha256 ${createHash('sha256').update(homeHtml, 'utf8').digest('hex')}) and homepage.csp`
);

// --- 6. Update committed-outputs provenance manifest (stack #3348 Item 19) ---
const repoRoot = path.resolve(__dirname, '../..');
const uiHead = spawnSync('git', ['-C', path.resolve(__dirname, '../spaceaware-ui'), 'rev-parse', 'HEAD'], { encoding: 'utf8' });
const spaceawareUiCommit = uiHead.status === 0 ? uiHead.stdout.trim() : null;
const outputsManifest = readCommittedOutputsManifest(repoRoot);
outputsManifest.outputs.dashboard = buildDashboardEntry(repoRoot, { spaceawareUiCommit });
writeCommittedOutputsManifest(repoRoot, outputsManifest);
console.log('[build-dashboard] updated scripts/committed-outputs.manifest.json');

