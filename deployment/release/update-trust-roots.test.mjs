// The update roots the release lane signs for, and the checks the release
// workflow runs on its signing key and on the feed it builds.
//
// SECURITY FINDING (2026-11-15): fleet-trust-roots.json shipped one root,
// d4a971a7e534, whose raw key 0d80e1fd…fc8c is the SEC-001 leaked node key
// (derived from a published seed). It is replaced by the demo root.
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { createHash, createPublicKey, generateKeyPairSync } from 'node:crypto';
import { createRequire } from 'node:module';
import { mkdir, mkdtemp, readFile, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';
import { buildCliUpdatePayload } from './build-cli-update-payload.mjs';
import { buildCarrier } from './build-update-carrier.mjs';
import { checkUpdateSigningKey, loadSec001Keys, rootKeyId } from './check-update-signing-key.mjs';
import { buildUpdateManifest, signUpdateManifest } from './sign-update-manifest.mjs';
import { verifyCliUpdateFeed } from './verify-cli-update-feed.mjs';

const require = createRequire(import.meta.url);
const { decodeTrustedRoot } = require('./sdn-updater/manifest');
const here = dirname(fileURLToPath(import.meta.url));
const repoRoot = resolve(here, '..', '..');
// The legacy Ed25519 demo root (fleet root until #1629 Hop 2): a fixture for
// the classical-refusal checks.
const DEMO_ROOT_ID = '12cb25de07c0';
const DEMO_ROOT = { [DEMO_ROOT_ID]: 'MCowBQYDK2VwAyEAi0cVzY4ICSRzddR7HYHKgEPXmXXFh1uvFizfMb/V5ZM=' };
// The ML-DSA-65 fleet update root (public SPKI), live since #1629 Hop 2.
const FLEET_ROOT_ID = '77e5c18bb45c';
const FLEET_ROOT = {
  [FLEET_ROOT_ID]:
    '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',
};
const LEAKED_ID = 'd4a971a7e534';
const LEAKED_SPKI = 'MCowBQYDK2VwAyEADYDh/V+aTjTf3zag4VK9maZc//i8xsqydXtISuRC/Iw=';

function spkiBase64(publicKey) {
  return publicKey.export({ type: 'spki', format: 'der' }).toString('base64');
}

function pemOf(privateKey) {
  return privateKey.export({ type: 'pkcs8', format: 'pem' });
}

test('fleet-trust-roots.json is exactly the ML-DSA-65 fleet root, and the compiled-in roots are the same bytes', async () => {
  const fleetBytes = await readFile(join(here, 'fleet-trust-roots.json'));
  assert.deepEqual(JSON.parse(fleetBytes), FLEET_ROOT);
  assert.equal(Object.hasOwn(JSON.parse(fleetBytes), LEAKED_ID), false, 'the SEC-001 root is gone');
  // #1629 Hop 2 rotated the fleet off the Ed25519 demo root for good.
  assert.equal(Object.hasOwn(JSON.parse(fleetBytes), DEMO_ROOT_ID), false, 'the Ed25519 demo root is gone');
  const compiled = await readFile(join(repoRoot, 'sdn-server', 'internal', 'update', 'default_update_roots.json'));
  assert.deepEqual(compiled, fleetBytes);
  // Listed under its own key id, and it decodes as an ML-DSA-65 verifier.
  const publicKey = createPublicKey({ key: Buffer.from(FLEET_ROOT[FLEET_ROOT_ID], 'base64'), format: 'der', type: 'spki' });
  assert.equal(publicKey.asymmetricKeyType, 'ml-dsa-65');
  assert.equal(rootKeyId(publicKey), FLEET_ROOT_ID);
  assert.doesNotThrow(() => decodeTrustedRoot(FLEET_ROOT[FLEET_ROOT_ID]));
  // The legacy Ed25519 demo root (kept here as a fixture) is still listed
  // under its own id and still refused as classical.
  const raw = Buffer.from(DEMO_ROOT[DEMO_ROOT_ID], 'base64').subarray(-32);
  assert.equal(createHash('sha256').update(raw).digest('hex').slice(0, 12), DEMO_ROOT_ID);
  assert.throws(() => decodeTrustedRoot(DEMO_ROOT[DEMO_ROOT_ID]), /classical update root refused/);
});

test('the fleet and UI publishers default to the ML-DSA-65 fleet root', async () => {
  for (const script of ['publish-fleet-update.mjs', 'publish-ui-update.mjs']) {
    const text = await readFile(join(here, script), 'utf8');
    const defaults = [...text.matchAll(/arg\('key-id', '([^']*)'\)/g)].map((m) => m[1]);
    assert.deepEqual(defaults, [FLEET_ROOT_ID], `${script} --key-id default`);
    assert.doesNotMatch(text, new RegExp(LEAKED_ID), `${script} still names the SEC-001 root`);
  }
});

test('the SEC-001 denylist the release lane reads names the leaked node key', async () => {
  const denied = await loadSec001Keys();
  assert.ok(denied.has('0d80e1fd5f9a4e34dfdf36a0e152bd99a65cfff8bcc6cab2757b484ae442fc8c'));
  assert.equal(denied.size, 3);
});

test('check-update-signing-key: a stable release without the key fails; a beta warns', async () => {
  const denied = await loadSec001Keys();
  await assert.rejects(checkUpdateSigningKey({ pem: '', keyId: '', maturity: 'stable', roots: DEMO_ROOT, denied }), /stable release must ship its signed self-upgrade feed/);
  const beta = await checkUpdateSigningKey({ pem: undefined, keyId: '', maturity: 'beta', roots: DEMO_ROOT, denied });
  assert.equal(beta.available, false);
  assert.match(beta.warning, /no self-upgrade feed/);
  await assert.rejects(checkUpdateSigningKey({ pem: '', maturity: 'nightly', roots: DEMO_ROOT, denied }), /--maturity must be stable or beta/);
});

test('check-update-signing-key: the key id is derived from the PEM, must equal SDN_UPDATE_KEY_ID, and must be a fleet root', async () => {
  const denied = await loadSec001Keys();
  const { privateKey, publicKey } = generateKeyPairSync('ml-dsa-65');
  const id = rootKeyId(publicKey);
  const roots = { [id]: spkiBase64(publicKey) };
  const pem = pemOf(privateKey);

  assert.deepEqual(await checkUpdateSigningKey({ pem, keyId: id, maturity: 'stable', roots, denied }), { available: true, keyId: id });
  await assert.rejects(checkUpdateSigningKey({ pem, keyId: '', maturity: 'stable', roots, denied }), /SDN_UPDATE_KEY_ID is not set[\s\S]*no fallback/);
  await assert.rejects(checkUpdateSigningKey({ pem, keyId: 'sdn-beta-release', maturity: 'beta', roots, denied }), new RegExp(`is sdn-beta-release, but the signing key's id is ${id}`));
  const other = generateKeyPairSync('ml-dsa-65');
  await assert.rejects(checkUpdateSigningKey({ pem, keyId: id, maturity: 'stable', roots: { [rootKeyId(other.publicKey)]: spkiBase64(other.publicKey) }, denied }), /is not an update root in fleet-trust-roots\.json/);
  // The fleet's Ed25519 demo root is classical: refused, whatever else is listed.
  await assert.rejects(checkUpdateSigningKey({ pem, keyId: id, maturity: 'stable', roots: DEMO_ROOT, denied }), /12cb25de07c0, a classical \(Ed25519\) root: classical root refused/);
  await assert.rejects(checkUpdateSigningKey({ pem, keyId: id, maturity: 'stable', roots: { ...roots, ...DEMO_ROOT }, denied }), /classical root refused/);
  await assert.rejects(checkUpdateSigningKey({ pem, keyId: id, maturity: 'stable', roots: { [id]: spkiBase64(other.publicKey) }, denied }), /different public key/);
  await assert.rejects(checkUpdateSigningKey({ pem: 'not a key', keyId: id, maturity: 'stable', roots, denied }), /not a readable private key/);
  const rsa = generateKeyPairSync('rsa', { modulusLength: 1024 });
  await assert.rejects(checkUpdateSigningKey({ pem: pemOf(rsa.privateKey), keyId: id, maturity: 'stable', roots, denied }), /ML-DSA-65 only/);
  const ed = generateKeyPairSync('ed25519');
  await assert.rejects(checkUpdateSigningKey({ pem: pemOf(ed.privateKey), keyId: id, maturity: 'stable', roots, denied }), /is a ed25519 key; update manifests are signed with ML-DSA-65 only \(classical keys are refused\)/);
});

test('check-update-signing-key: a SEC-001 key is refused as the signer and as a root', async () => {
  const { privateKey, publicKey } = generateKeyPairSync('ml-dsa-65');
  const id = rootKeyId(publicKey);
  const raw = publicKey.export({ type: 'spki', format: 'der' }).subarray(22).toString('hex');
  // The leaked key's private half is not used here (it must not be); a
  // throwaway key stands in by being added to the denylist.
  await assert.rejects(
    checkUpdateSigningKey({ pem: pemOf(privateKey), keyId: id, maturity: 'stable', roots: { [id]: spkiBase64(publicKey) }, denied: new Set([raw]) }),
    /SEC-001/,
  );
  await assert.rejects(
    checkUpdateSigningKey({ pem: pemOf(privateKey), keyId: id, maturity: 'stable', roots: { [id]: spkiBase64(publicKey), [LEAKED_ID]: LEAKED_SPKI }, denied: await loadSec001Keys() }),
    /fleet-trust-roots\.json lists d4a971a7e534, a key of the SEC-001 leaked identity/,
  );
});

test('check-update-signing-key CLI never prints the key and writes its outputs', async () => {
  const root = await mkdtemp(join(tmpdir(), 'sdn-signing-key-check-'));
  const { privateKey, publicKey } = generateKeyPairSync('ml-dsa-65');
  const id = rootKeyId(publicKey);
  const rootsPath = join(root, 'roots.json');
  await writeFile(rootsPath, JSON.stringify({ [id]: spkiBase64(publicKey) }));
  const outputPath = join(root, 'github-output');
  const pem = pemOf(privateKey);
  const run = (env, maturity) => new Promise((resolvePromise) => {
    const child = spawn(process.execPath, [join(here, 'check-update-signing-key.mjs'), '--maturity', maturity, '--roots', rootsPath, '--github-output', outputPath], {
      env: { PATH: process.env.PATH, ...env }, stdio: ['ignore', 'pipe', 'pipe'],
    });
    let text = '';
    child.stdout.on('data', (chunk) => { text += chunk; });
    child.stderr.on('data', (chunk) => { text += chunk; });
    child.on('close', (code) => resolvePromise({ code, text }));
  });
  const ok = await run({ SDN_UPDATE_SIGNING_KEY_PEM: pem, SDN_UPDATE_KEY_ID: id }, 'stable');
  assert.equal(ok.code, 0, ok.text);
  assert.match(await readFile(outputPath, 'utf8'), new RegExp(`available=true\\nkey_id=${id}\\n`));
  const mismatch = await run({ SDN_UPDATE_SIGNING_KEY_PEM: pem, SDN_UPDATE_KEY_ID: 'sdn-beta-release' }, 'stable');
  assert.equal(mismatch.code, 1);
  const missing = await run({}, 'stable');
  assert.equal(missing.code, 1);
  assert.match(missing.text, /::error title=Update signing key::/);
  for (const { text } of [ok, mismatch, missing]) {
    assert.equal(text.includes(pem.split('\n')[1]), false, 'the key material was printed');
  }
});

async function makeArchive(root, name, { trust }) {
  const tree = join(root, `tree-${name}`);
  await mkdir(join(tree, name, 'bin'), { recursive: true });
  await writeFile(join(tree, name, 'bin', 'spacedatanetwork'), 'daemon');
  await writeFile(join(tree, name, 'manifest.json'), '{"schema":"org.spacedatanetwork.bundle.v1"}\n');
  if (trust) {
    await mkdir(join(tree, name, 'trust'), { recursive: true });
    await writeFile(join(tree, name, 'trust', 'update-roots.json'), JSON.stringify(DEMO_ROOT));
  }
  const archive = join(root, `${name}.tar.gz`);
  await new Promise((resolvePromise, reject) => {
    const child = spawn('tar', ['-czf', archive, '-C', tree, name], { env: { ...process.env, COPYFILE_DISABLE: '1' } });
    child.on('close', (code) => (code === 0 ? resolvePromise() : reject(new Error(`tar exited ${code}`))));
  });
  return archive;
}

async function writeFeed(root, payloads) {
  const feedDir = join(root, 'update-feed');
  const args = [join(here, 'build-sdn-update-feed.js'), '--out-dir', feedDir, '--generated-at', '2026-11-15T00:00:00.000Z'];
  for (const p of payloads) {
    args.push('--entry', `${p.manifestPath}:${p.carrierPath}`);
  }
  await new Promise((resolvePromise, reject) => {
    const child = spawn(process.execPath, args, { stdio: ['ignore', 'ignore', 'pipe'] });
    let stderr = '';
    child.stderr.on('data', (chunk) => { stderr += chunk; });
    child.on('close', (code) => (code === 0 ? resolvePromise() : reject(new Error(stderr))));
  });
  return feedDir;
}

test('verify-cli-update-feed: a feed the release lane builds verifies against the roots that sign it, and only those', async () => {
  const root = await mkdtemp(join(tmpdir(), 'sdn-feed-verify-'));
  const { privateKey, publicKey } = generateKeyPairSync('ml-dsa-65');
  const id = rootKeyId(publicKey);
  const denied = await loadSec001Keys();
  const payloads = [];
  for (const [platform, arch] of [['linux', 'amd64'], ['darwin', 'arm64']]) {
    const archive = await makeArchive(root, `spacedatanetwork-1.1.2-${platform}-${arch}`, { trust: true });
    payloads.push(await buildCliUpdatePayload({
      bundleArchive: archive, version: '1.1.2', sequence: 90, channel: 'release', platform, arch,
      keyId: id, privateKey, createdAt: new Date().toISOString(), outDir: join(root, `payload-${platform}-${arch}`),
    }));
  }
  const feedDir = await writeFeed(root, payloads);
  const verified = await verifyCliUpdateFeed({ feedDir, roots: { [id]: spkiBase64(publicKey) }, denied, expectVersion: '1.1.2', expectCount: 2 });
  assert.equal(verified.length, 2);
  assert.ok(verified.every((v) => v.keyId === id));

  await assert.rejects(verifyCliUpdateFeed({ feedDir, roots: DEMO_ROOT, denied }), /untrusted update signing key/);
  await assert.rejects(verifyCliUpdateFeed({ feedDir, roots: { [id]: spkiBase64(publicKey) }, denied, expectCount: 5 }), /verified 2 manifests, want 5/);
  await assert.rejects(verifyCliUpdateFeed({ feedDir, roots: { [id]: spkiBase64(publicKey), [LEAKED_ID]: LEAKED_SPKI }, denied }), /SEC-001/);
});

test('verify-cli-update-feed: a payload that carries trust/ is refused', async () => {
  const root = await mkdtemp(join(tmpdir(), 'sdn-feed-verify-trust-'));
  const { privateKey, publicKey } = generateKeyPairSync('ml-dsa-65');
  const id = rootKeyId(publicKey);
  // Wrapped without the payload builder, the way the feed used to be built.
  const archive = await makeArchive(root, 'spacedatanetwork-1.1.2-linux-amd64', { trust: true });
  const bundleBytes = await readFile(archive);
  const wasmBytes = buildCarrier(bundleBytes);
  const manifest = signUpdateManifest({
    privateKey,
    manifest: buildUpdateManifest({
      updateId: 'cli-bundle-release-linux-amd64-1.1.2', version: '1.1.2', sequence: 90, channel: 'release',
      platform: 'linux', arch: 'amd64', kind: 'cli-bundle', format: 'tar.gz', bundleBytes, wasmBytes,
      keyId: id, publicKey, createdAt: new Date().toISOString(), expiresAt: new Date(Date.now() + 86400000).toISOString(),
    }),
  });
  const manifestPath = join(root, 'manifest.json');
  const carrierPath = join(root, 'update.wasm');
  await writeFile(manifestPath, JSON.stringify(manifest));
  await writeFile(carrierPath, wasmBytes);
  const feedDir = await writeFeed(root, [{ manifestPath, carrierPath }]);
  await assert.rejects(
    verifyCliUpdateFeed({ feedDir, roots: { [id]: spkiBase64(publicKey) }, denied: await loadSec001Keys() }),
    /carries spacedatanetwork-1\.1\.2-linux-amd64\/trust, which every node refuses/,
  );
});
