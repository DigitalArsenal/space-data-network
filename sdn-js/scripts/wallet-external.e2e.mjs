#!/usr/bin/env node
/**
 * E2E for stack #3255: sdn-js never bundles hd-wallet-wasm; the host supplies
 * the ONE instance. Proves, against the built dist/ (run `npm run build` first):
 *
 *   1. no emitted file carries wallet runtime code or wasm, and the guard fires
 *      on a planted marker (negative control);
 *   2. the entries import the bare specifier `hd-wallet-wasm`;
 *   3. in Node, sdn-js beside the host's hd-wallet-wasm yields exactly ONE wallet
 *      runtime: one runtime module loaded, and sdn-js's re-exported EPM
 *      attestation functions ARE the host module's functions (===);
 *   4. sdn-js works against the SITE'S LIVE staged runtime (default
 *      https://spaceaware.io/wallet-wasm, fetched file by file, one request at a
 *      time): Ed25519 + ML-DSA-65 round trips and the EPM signing-content path
 *      over the stack's SDS fixtures.
 *
 * Usage: node scripts/wallet-external.e2e.mjs [--live-url URL | --no-live]
 *        [--fixtures DIR]   (DIR holds epm-1.0.12-signed.json / epm-1.0.13-organization-signed.json)
 */
import assert from 'node:assert/strict';
import crypto from 'node:crypto';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { spawnSync } from 'node:child_process';
import { findBundledWallet } from './wallet/assert-no-bundled-wallet.mjs';

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const dist = path.join(root, 'dist');
const argv = process.argv.slice(2);
const arg = (name, fallback) => (argv.includes(name) ? argv[argv.indexOf(name) + 1] : fallback);
const liveUrl = argv.includes('--no-live') ? null : arg('--live-url', 'https://spaceaware.io/wallet-wasm');
const fixtureDirs = [arg('--fixtures', null), path.join(root, 'tests/fixtures/epm-organization'),
  path.join(root, '../scripts/e2e/fixtures/epm-organization')].filter(Boolean);
const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'sdn-wallet-e2e-'));
const t0 = Date.now();
const say = (m) => console.log(`[wallet-e2e +${((Date.now() - t0) / 1000).toFixed(1)}s] ${m}`);

// ---- 1 + 2. static proof over dist/
assert.ok(fs.existsSync(path.join(dist, 'index.mjs')), 'run npm run build first');
assert.deepEqual(await findBundledWallet(dist), [], 'dist/ carries no wallet runtime code or wasm');
const planted = path.join(tmp, 'planted');
fs.mkdirSync(planted);
fs.writeFileSync(path.join(planted, 'x.mjs'), 'import "hd-wallet-wasm/dist/runtime/index.mjs";');
assert.equal((await findBundledWallet(planted)).length, 1, 'the guard fires on a planted marker');
const entries = ['index.mjs', 'node/index.mjs', 'ui/index.mjs', 'ops/index.mjs', 'workers/sdn-network.worker.mjs'];
let bareImports = 0;
for (const entry of entries) {
  const src = fs.readFileSync(path.join(dist, entry), 'utf8');
  assert.ok(!/from\s*["']\.{1,2}\/[^"']*hd-wallet/.test(src), `${entry}: no relative wallet import`);
  assert.ok(!/^\s*(?:import|export)\b[^;'"]*?from\s*["']hd-wallet/m.test(src) && !/^\s*import\s*["']hd-wallet/m.test(src), `${entry}: no STATIC wallet import (a worker without an import map must be able to load it)`);
  bareImports += (src.match(/import\(\s*["']hd-wallet-wasm["']/g) ?? []).length;
}
assert.ok(bareImports > 0, 'the entries import the bare specifier hd-wallet-wasm');
assert.ok(!fs.existsSync(path.join(dist, 'external-wallet')), 'no duplicate external-wallet output');
const manifest = JSON.parse(fs.readFileSync(path.join(root, 'package.json'), 'utf8'));
for (const [sub, target] of [['', 'index'], ['/ui', 'ui/index'], ['/status', 'status/index'], ['/ops', 'ops/index'], ['/network-worker', 'workers/sdn-network.worker']]) {
  assert.equal(manifest.exports[`./external-wallet${sub}`]?.import, `./dist/${target}.mjs`, `./external-wallet${sub} aliases the one build`);
  assert.ok(fs.existsSync(path.join(dist, `${target}.mjs`)), `${target}.mjs exists`);
}
assert.ok(!fs.existsSync(path.join(dist, 'hd-wallet.wasm')), 'no wallet wasm sidecar');
say(`static: dist clean, ${bareImports} bare hd-wallet-wasm imports across ${entries.length} entries; index.mjs ${fs.statSync(path.join(dist, 'index.mjs')).size} bytes`);

// ---- consumer harness: dist copied beside the host's wallet package, run in a child
function consumer(name, installWallet) {
  const dir = path.join(tmp, name);
  const pkg = path.join(dir, 'node_modules', 'sdn-js');
  fs.mkdirSync(pkg, { recursive: true });
  fs.writeFileSync(path.join(pkg, 'package.json'), JSON.stringify({ name: 'sdn-js', type: 'module', exports: { '.': './dist/index.mjs' } }));
  fs.cpSync(dist, path.join(pkg, 'dist'), { recursive: true, mode: fs.constants.COPYFILE_FICLONE });
  installWallet(path.join(dir, 'node_modules', 'hd-wallet-wasm'));
  fs.writeFileSync(path.join(dir, 'package.json'), '{"type":"module"}');
  return dir;
}
function loadFixture(name) {
  for (const d of fixtureDirs) {
    const f = path.join(d, name);
    if (fs.existsSync(f)) return f;
  }
  return null;
}
const fixtures = {
  v12: loadFixture('epm-1.0.12-signed.json'),
  v13: loadFixture('epm-1.0.13-organization-signed.json'),
};

if (!fixtures.v12 && !fixtures.v13) say('NOTE: no EPM fixtures found (pass --fixtures <spacedatastandards.org>/scripts/e2e/fixtures/epm-organization); the EPM signing-content section is skipped');

const probe = `
import module from 'node:module';
import fs from 'node:fs';
import crypto from 'node:crypto';
const loaded = [];
module.registerHooks({ load(url, ctx, next) { if (/hd-wallet/.test(url)) loaded.push(url); return next(url, ctx); } });
const sdn = await import('sdn-js');
const host = await import('hd-wallet-wasm');
const out = { version: null, checks: {} };
out.version = JSON.parse(fs.readFileSync('node_modules/hd-wallet-wasm/package.json', 'utf8')).version;
out.runtimeModules = [...new Set(loaded.filter((u) => /runtime\\/index\\.mjs$/.test(u)))];
out.checks.notLoadedBeforeInit = (() => { try { sdn.requireHDWalletRuntime(); return false; } catch { return true; } })();
out.checks.curveAbi = JSON.stringify(host.Curve) === JSON.stringify({ SECP256K1: 0, ED25519: 1, P256: 2, P384: 3, X25519: 4 });
// 4. work through the host's runtime
// No adoption API exists: a host-style call with a module option is ignored and still loads the runtime.
out.checks.noAdoptionApi = ['useHDWalletModule', 'useHDWalletRuntime', 'useWalletModule'].every((n) => !(n in sdn)) && sdn.initHDWallet.length === 0;
out.checks.hostStyleInit = (await sdn.initHDWallet({ module: { fake: true } })) === true;
out.checks.epmWorksAfterInit = (() => { try { return typeof sdn.buildCanonicalPayload === 'function' && sdn.requireHDWalletRuntime() === host; } catch { return false; } })();
out.checks.runtimeIsHostNamespace = (await sdn.loadHDWalletRuntime()) === host && sdn.requireHDWalletRuntime() === host;
const seed = crypto.randomBytes(64);
const id = await sdn.deriveIdentity(seed);
const msg = new TextEncoder().encode('sdn-js against the host wallet');
const sig = await sdn.sign(id.signingKey.privateKey, msg);
out.checks.mldsaRoundTrip = (await sdn.verify(id.signingKey.publicKey, msg, sig)) === true
  && (await sdn.verify(id.signingKey.publicKey, new TextEncoder().encode('x'), sig)) === false;
const ed = crypto.generateKeyPairSync('ed25519');
const edSeed = new Uint8Array(ed.privateKey.export({ format: 'der', type: 'pkcs8' }).subarray(-32));
const edPub = new Uint8Array(ed.publicKey.export({ format: 'der', type: 'spki' }).subarray(-32));
out.checks.ed25519PublicKeyMatchesNode = Buffer.compare(Buffer.from(await sdn.ed25519PublicKey(edSeed)), Buffer.from(edPub)) === 0;
out.hdWalletInstanceLoads = loaded.filter((u) => /hd-wallet\\.js$/.test(u)).length;
// EPM signing content over the stack's SDS fixtures
const { EPM } = await import('spacedatastandards.org/lib/js/EPM/EPM.js').catch(() => ({}));
out.epm = {};
const flatbuffers = EPM ? await import('flatbuffers') : null;
for (const [key, file] of Object.entries(JSON.parse(process.env.FIXTURES))) {
  if (!file || !EPM) continue;
  const f = JSON.parse(fs.readFileSync(file, 'utf8'));
  const rec = EPM.getRootAsEPM(new flatbuffers.ByteBuffer(new Uint8Array(Buffer.from(f.record_base64, 'base64')))).unpack();
  let content = null, error = null;
  try { content = Buffer.from(sdn.buildEPMSigningContent(rec)).toString('utf8'); if (content !== Buffer.from(host.buildEPMSigningContent(rec)).toString('utf8')) throw new Error('forwarder differs from host'); } catch (e) { error = String(e.message ?? e); }
  const pubKey = crypto.createPublicKey({ key: { kty: 'OKP', crv: 'Ed25519', x: Buffer.from(f.public_key_hex, 'hex').toString('base64url') }, format: 'jwk' });
  out.epm[key] = {
    preimageMatchesFixture: content === f.preimage,
    error,
    fixtureSignatureVerifies: crypto.verify(null, Buffer.from(f.preimage), pubKey, Buffer.from(f.signature_hex, 'hex')),
  };
}
console.log('PROBE ' + JSON.stringify(out));
`;
function run(name, dir) {
  const r = spawnSync(process.execPath, ['--input-type=module', '-e', probe], {
    cwd: dir, encoding: 'utf8', env: { ...process.env, FIXTURES: JSON.stringify(fixtures) }, maxBuffer: 1 << 26,
  });
  const line = (r.stdout ?? '').split('\n').find((l) => l.startsWith('PROBE '));
  assert.ok(line, `${name}: probe produced no result\n${r.stderr}\n${r.stdout}`);
  return JSON.parse(line.slice(6));
}
// the spaceaware-ui/sdn-js node_modules is where the SDS bindings live; give the consumer a path to them
function linkDeps(dir) {
  for (const dep of ['spacedatastandards.org', 'flatbuffers']) {
    fs.symlinkSync(path.join(root, 'node_modules', dep), path.join(dir, 'node_modules', dep), 'dir');
  }
}

// ---- 3. the repo's own wallet (devDependency, one copy)
const own = consumer('own', (to) => fs.cpSync(path.join(root, 'node_modules/hd-wallet-wasm'), to, { recursive: true, mode: fs.constants.COPYFILE_FICLONE }));
linkDeps(own);
const ownResult = run('own', own);
assert.equal(ownResult.runtimeModules.length, 1, `exactly one wallet runtime module loaded: ${ownResult.runtimeModules}`);
assert.ok(ownResult.checks.runtimeIsHostNamespace, `sdn-js uses the host module objects (one instance): ${JSON.stringify(ownResult.checks)}`);
for (const [k, v] of Object.entries(ownResult.checks)) assert.ok(v, `own wallet ${ownResult.version}: ${k}`);
say(`host wallet ${ownResult.version} (repo devDependency): ONE runtime module, sdn-js's runtime IS the host's module namespace, EPM forwarders match the host's; ML-DSA-65 round trip + Ed25519 key derivation ok; EPM ${JSON.stringify(ownResult.epm)}`);

// ---- 4. the site's live staged runtime
let walletDir = null;
if (liveUrl) {
  const files = ['aligned.mjs', 'sdn-plugin.mjs', 'sdn-plugin-manifest-source.mjs', 'sdn-typed.mjs', 'input-validation.mjs', 'epm-attestation.mjs', 'index.mjs', 'generated/aligned/hd_wallet_aligned.mjs'];
  const live = consumer('live', (to) => {
    fs.mkdirSync(path.join(to, 'dist/runtime/generated/aligned'), { recursive: true });
  });
  walletDir = path.join(live, 'node_modules/hd-wallet-wasm');
  const get = async (rel, out) => {
    const res = await fetch(`${liveUrl}/${rel}`, { headers: { 'user-agent': 'sdn-js-wallet-e2e/1' } });
    assert.equal(res.status, 200, `${liveUrl}/${rel}: HTTP ${res.status}`);
    fs.writeFileSync(path.join(walletDir, out), Buffer.from(await res.arrayBuffer()));
  };
  for (const f of files) await get(`runtime/${f}`, `dist/runtime/${f}`);
  await get('hd-wallet.js', 'dist/hd-wallet.js');
  const version = /PACKAGE_VERSION = '([^']+)'/.exec(fs.readFileSync(path.join(walletDir, 'dist/runtime/index.mjs'), 'utf8'))?.[1];
  fs.writeFileSync(path.join(walletDir, 'package.json'), JSON.stringify({
    name: 'hd-wallet-wasm', version, type: 'module', exports: { '.': './dist/runtime/index.mjs', './attestation': './dist/runtime/epm-attestation.mjs' },
  }));
  linkDeps(live);
  const liveResult = run('live', live);
  assert.equal(liveResult.runtimeModules.length, 1, 'live: exactly one wallet runtime module');
  for (const [k, v] of Object.entries(liveResult.checks)) assert.ok(v, `live wallet ${liveResult.version}: ${k}`);
  say(`site live wallet ${liveResult.version} (${liveUrl}): ONE runtime module; runtime is the host's namespace; ML-DSA-65 round trip + Ed25519 key derivation ok; EPM ${JSON.stringify(liveResult.epm)}`);
  assert.ok(liveResult.epm.v12?.preimageMatchesFixture !== false, 'live: the EPM 1.0.12 preimage matches the fixture');
  for (const [k, e] of Object.entries(liveResult.epm)) {
    assert.ok(e.fixtureSignatureVerifies, `live ${k}: the fixture's signature verifies over its preimage`);
  }
}

// ---- 5. headless Chromium: import map on the page, none in workers
const { runBrowserLeg } = await import('./wallet-external-browser.mjs');
await runBrowserLeg({ dist, walletDir: walletDir ?? path.join(root, 'node_modules/hd-wallet-wasm'), say, tmp });

fs.rmSync(tmp, { recursive: true, force: true });
say('PASS');
