import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { generateKeyPairSync, verify } from 'node:crypto';
import { mkdtemp, readFile, writeFile } from 'node:fs/promises';
import { createRequire } from 'node:module';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';
import {
  SIGNING_KEY_ENV,
  buildUpdateManifest,
  publicKeyBase64,
  signUpdateManifest,
} from './sign-update-manifest.mjs';

const require = createRequire(import.meta.url);
const { UPDATE_MANIFEST_STATEMENT_DOMAIN, canonicalManifestBytes, sha256Hex, signatureStatement } = require('./sdn-updater/manifest');

// The one preimage (#1629): SDN-UPDATE-MANIFEST-V1 || 0x00 || sha256(canonical).
function statementOf(manifest) {
  return signatureStatement(UPDATE_MANIFEST_STATEMENT_DOMAIN, canonicalManifestBytes(manifest));
}

const cliPath = fileURLToPath(new URL('./sign-update-manifest.mjs', import.meta.url));

function fixtureManifest(keys) {
  const bundleBytes = Buffer.from('fixture bundle bytes');
  const wasmBytes = Buffer.from('fixture carrier bytes');
  const manifest = buildUpdateManifest({
    updateId: 'cli-bundle-beta-linux-amd64-1.2.3',
    version: '1.2.3',
    sequence: 7,
    channel: 'beta',
    platform: 'linux',
    arch: 'amd64',
    kind: 'cli-bundle',
    bundleBytes,
    wasmBytes,
    keyId: 'sdn-test-root',
    publicKey: keys.publicKey,
    createdAt: '2026-06-10T00:00:00.000Z',
    expiresAt: '2026-09-08T00:00:00.000Z',
  });
  return { manifest, bundleBytes, wasmBytes };
}

test('buildUpdateManifest computes hashes, sizes, and schema fields', () => {
  const keys = generateKeyPairSync('ml-dsa-65');
  const { manifest, bundleBytes, wasmBytes } = fixtureManifest(keys);

  assert.equal(manifest.schema, 'org.spacedatanetwork.update.v1');
  assert.equal(manifest.update_id, 'cli-bundle-beta-linux-amd64-1.2.3');
  assert.equal(manifest.sequence, 7);
  assert.deepEqual(manifest.target, { platform: 'linux', arch: 'amd64', kind: 'cli-bundle' });
  assert.equal(manifest.bundle.hash, sha256Hex(bundleBytes));
  assert.equal(manifest.bundle.size, bundleBytes.length);
  assert.equal(manifest.bundle.format, 'tar.gz');
  assert.equal(manifest.wasm.hash, sha256Hex(wasmBytes));
  assert.equal(manifest.signing.key_id, 'sdn-test-root');
  assert.equal(manifest.signing.algorithm, 'ML-DSA-65');
  assert.equal(manifest.signing.statement_domain, 'SDN-UPDATE-MANIFEST-V1');
  assert.equal(manifest.signing.public_key, publicKeyBase64(keys.publicKey));
  assert.equal(manifest.signing.signature, undefined);
});

test('signUpdateManifest signature is ML-DSA-65 over the domain-separated statement', () => {
  const keys = generateKeyPairSync('ml-dsa-65');
  const { manifest } = fixtureManifest(keys);
  const signed = signUpdateManifest({ manifest, privateKey: keys.privateKey });

  assert.equal(typeof signed.signing.signature, 'string');
  assert.equal(Buffer.from(signed.signing.signature, 'base64').length, 3309);
  // The bare canonical bytes (the old Ed25519 form) are NOT what is signed.
  assert.equal(verify(null, canonicalManifestBytes(signed), keys.publicKey, Buffer.from(signed.signing.signature, 'base64')), false);
  const valid = verify(
    null,
    statementOf(signed),
    keys.publicKey,
    Buffer.from(signed.signing.signature, 'base64'),
  );
  assert.equal(valid, true);

  const tampered = { ...signed, version: '9.9.9' };
  const tamperedValid = verify(
    null,
    statementOf(tampered),
    keys.publicKey,
    Buffer.from(tampered.signing.signature, 'base64'),
  );
  assert.equal(tamperedValid, false);
});

test('signUpdateManifest accepts a PEM string and refuses classical keys', () => {
  const keys = generateKeyPairSync('ml-dsa-65');
  const { manifest } = fixtureManifest(keys);
  const pem = keys.privateKey.export({ type: 'pkcs8', format: 'pem' });
  const signed = signUpdateManifest({ manifest, privateKey: pem });
  assert.equal(
    verify(null, statementOf(signed), keys.publicKey, Buffer.from(signed.signing.signature, 'base64')),
    true,
  );

  const rsa = generateKeyPairSync('rsa', { modulusLength: 2048 });
  assert.throws(
    () => signUpdateManifest({ manifest, privateKey: rsa.privateKey }),
    /ML-DSA-65 private key[\s\S]*classical keys are refused/,
  );
  const ed = generateKeyPairSync('ed25519');
  assert.throws(
    () => signUpdateManifest({ manifest, privateKey: ed.privateKey }),
    /ML-DSA-65 private key, not ed25519/,
  );
  assert.throws(() => publicKeyBase64(ed.publicKey), /ML-DSA-65 key, not ed25519/);
});

test('signed manifest passes the desktop verifier and rollback fields round-trip', () => {
  const keys = generateKeyPairSync('ml-dsa-65');
  const { validateUpdateManifest } = require('./sdn-updater/manifest');
  const { manifest, bundleBytes } = fixtureManifest(keys);
  const rollback = buildUpdateManifest({
    updateId: manifest.update_id,
    version: manifest.version,
    sequence: manifest.sequence,
    channel: manifest.channel,
    platform: manifest.target.platform,
    arch: manifest.target.arch,
    kind: manifest.target.kind,
    bundleBytes,
    wasmBytes: Buffer.from('fixture carrier bytes'),
    keyId: manifest.signing.key_id,
    createdAt: manifest.created_at,
    expiresAt: manifest.expires_at,
    rollback: { previousSequence: 5, reason: 'bad release' },
  });
  assert.deepEqual(rollback.rollback, { previous_sequence: 5, reason: 'bad release' });

  const signed = signUpdateManifest({ manifest, privateKey: keys.privateKey });
  const result = validateUpdateManifest(signed, {
    platform: 'linux',
    arch: 'amd64',
    currentSequence: 6,
    bundleHash: signed.bundle.hash,
    trustedRoots: { 'sdn-test-root': publicKeyBase64(keys.publicKey) },
    now: new Date('2026-06-11T00:00:00.000Z'),
  });
  assert.equal(result.ok, true);
  assert.equal(result.targetKind, 'cli-bundle');
});

test('CLI signs an unsigned manifest using --key and env fallback', async () => {
  const keys = generateKeyPairSync('ml-dsa-65');
  const { manifest } = fixtureManifest(keys);
  const root = await mkdtemp(join(tmpdir(), 'sdn-sign-manifest-'));
  const unsignedPath = join(root, 'unsigned.json');
  const keyPath = join(root, 'key.pem');
  const pem = keys.privateKey.export({ type: 'pkcs8', format: 'pem' });
  await writeFile(unsignedPath, JSON.stringify(manifest, null, 2));
  await writeFile(keyPath, pem);

  const outPath = join(root, 'manifest.json');
  await runNode([cliPath, '--manifest', unsignedPath, '--key', keyPath, '--out', outPath]);
  const signed = JSON.parse(await readFile(outPath, 'utf8'));
  assert.equal(
    verify(null, statementOf(signed), keys.publicKey, Buffer.from(signed.signing.signature, 'base64')),
    true,
  );

  const envOutPath = join(root, 'manifest-env.json');
  await runNode([cliPath, '--manifest', unsignedPath, '--out', envOutPath], {
    env: { ...process.env, [SIGNING_KEY_ENV]: pem },
  });
  const envSigned = JSON.parse(await readFile(envOutPath, 'utf8'));
  // OpenSSL's ML-DSA is hedged (randomized), so the two signatures differ;
  // both must verify over the same statement.
  assert.equal(statementOf(envSigned).equals(statementOf(signed)), true);
  assert.equal(
    verify(null, statementOf(envSigned), keys.publicKey, Buffer.from(envSigned.signing.signature, 'base64')),
    true,
  );
});

function runNode(args, options) {
  return new Promise((resolve, reject) => {
    const child = spawn(process.execPath, args, { ...options, stdio: ['ignore', 'pipe', 'pipe'] });
    let stdout = '';
    let stderr = '';
    child.stdout.on('data', (chunk) => {
      stdout += chunk;
    });
    child.stderr.on('data', (chunk) => {
      stderr += chunk;
    });
    child.on('error', reject);
    child.on('close', (code) => {
      if (code === 0) {
        resolve(stdout);
        return;
      }
      reject(new Error(`node exited ${code}: ${stderr.trim()}`));
    });
  });
}
