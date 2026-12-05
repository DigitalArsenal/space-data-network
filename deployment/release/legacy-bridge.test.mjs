// The explicit legacy Ed25519 bridge of the JS release tooling (never the
// default). sdn-server/internal/update/legacy_bridge_fixture_test.go checks
// that the Go verifier accepts fixtures-legacy-bridge.json, which this signer
// wrote; these tests pin the signer's own rules. Keys are generated here.
import assert from 'node:assert/strict';
import crypto from 'node:crypto';
import { readFileSync } from 'node:fs';
import { createRequire } from 'node:module';
import { test } from 'node:test';

import {
  buildUpdateManifest,
  legacyBridgeKeyId,
  signLegacyBridgeSignal,
  signUpdateManifest,
  signUpdateManifestLegacyBridge,
} from './sign-update-manifest.mjs';

const require = createRequire(import.meta.url);
const {
  canonicalManifestBytes,
  rootKeyId,
  signatureStatement,
  validateUpdateManifest,
} = require('./sdn-updater/manifest');

const ed = crypto.generateKeyPairSync('ed25519');
const pq = crypto.generateKeyPairSync('ml-dsa-65');
const spki = (key) => key.export({ type: 'spki', format: 'der' }).toString('base64');

function manifest(extra = {}) {
  return {
    ...buildUpdateManifest({
      updateId: 'bridge-test',
      version: '1.2.0',
      channel: 'beta',
      platform: 'linux',
      arch: 'amd64',
      kind: 'cli-bundle',
      keyId: 'placeholder',
      sequence: 1200,
      createdAt: '2026-12-05T00:00:00Z',
      expiresAt: '2099-01-01T00:00:00Z',
      bundleBytes: Buffer.from('bundle'),
      wasmBytes: Buffer.from('carrier'),
    }),
    ...extra,
  };
}

test('the default signer stays pure ML-DSA-65: an Ed25519 key is refused', () => {
  assert.throws(() => signUpdateManifest({ manifest: manifest(), privateKey: ed.privateKey }), /ML-DSA-65/);
});

test('Hop 1: Ed25519 by the legacy root, no trust_roots, no pq_* fields', () => {
  const signed = signUpdateManifestLegacyBridge({ manifest: manifest(), legacyPrivateKey: ed.privateKey });
  assert.equal(signed.signing.algorithm, 'Ed25519');
  assert.equal(signed.signing.key_id, legacyBridgeKeyId(ed.privateKey));
  assert.equal(signed.signing.key_id, rootKeyId(ed.publicKey));
  assert.equal(signed.signing.pq_signature, undefined);
  assert.equal(signed.trust_roots, undefined);
  // What an unmodified v1.1.x node verifies: Ed25519 over the domain
  // statement of the canonical bytes without signing.signature.
  const statement = signatureStatement('SDN-UPDATE-MANIFEST-V1', canonicalManifestBytes(signed));
  assert.ok(crypto.verify(null, statement, ed.publicKey, Buffer.from(signed.signing.signature, 'base64')));
  // The JS verifier is post-quantum only and refuses it.
  assert.throws(() => validateUpdateManifest(signed, {
    platform: 'linux', arch: 'amd64', currentSequence: 0, bundleHash: signed.bundle.hash,
    trustedRoots: { [signed.signing.key_id]: spki(ed.publicKey) },
  }), /ML-DSA-65|classical/);
  assert.throws(() => signUpdateManifestLegacyBridge({
    manifest: manifest({ trust_roots: { [rootKeyId(pq.publicKey)]: spki(pq.publicKey) } }),
    legacyPrivateKey: ed.privateKey,
  }), /Hop 1 carries no trust_roots/);
});

test('Hop 2: ML-DSA trust_roots, Ed25519 signature and ML-DSA co-signature over one statement', () => {
  const pqId = rootKeyId(pq.publicKey);
  const signed = signUpdateManifestLegacyBridge({
    manifest: manifest({ trust_roots: { [pqId]: spki(pq.publicKey) } }),
    legacyPrivateKey: ed.privateKey,
    pqCoSignKey: pq.privateKey,
  });
  assert.equal(signed.signing.pq_key_id, pqId);
  assert.equal(signed.signing.pq_algorithm, 'ML-DSA-65');
  const canonical = canonicalManifestBytes(signed);
  assert.ok(!canonical.toString().includes('pq_signature'), 'pq_signature is outside the canonical bytes');
  assert.ok(canonical.toString().includes('"pq_key_id"'), 'pq_key_id is covered by both signatures');
  const statement = signatureStatement('SDN-UPDATE-MANIFEST-V1', canonical);
  assert.ok(crypto.verify(null, statement, ed.publicKey, Buffer.from(signed.signing.signature, 'base64')));
  assert.ok(crypto.verify(null, statement, pq.publicKey, Buffer.from(signed.signing.pq_signature, 'base64')));
});

test('Hop 2 refuses an Ed25519 trust root and a co-signer outside trust_roots', () => {
  assert.throws(() => signUpdateManifestLegacyBridge({
    manifest: manifest({ trust_roots: { [rootKeyId(ed.publicKey)]: spki(ed.publicKey) } }),
    legacyPrivateKey: ed.privateKey,
    pqCoSignKey: pq.privateKey,
  }), /classical|Ed25519/);
  const other = crypto.generateKeyPairSync('ml-dsa-65');
  assert.throws(() => signUpdateManifestLegacyBridge({
    manifest: manifest({ trust_roots: { [rootKeyId(other.publicKey)]: spki(other.publicKey) } }),
    legacyPrivateKey: ed.privateKey,
    pqCoSignKey: pq.privateKey,
  }), /not one of the manifest's trust_roots/);
  assert.throws(() => signUpdateManifestLegacyBridge({ manifest: manifest(), legacyPrivateKey: pq.privateKey }), /Ed25519 key of a legacy update root/);
});

test('the bridge signal is Ed25519 over SDN-UPDATE-SIGNAL-V1 of the Go canonical form', () => {
  const entry = {
    update_id: 'bridge-test', version: '1.2.0', sequence: 1200, channel: 'beta',
    target: { platform: 'linux', arch: 'amd64', kind: 'cli-bundle' },
    manifest_url: 'https://sdn.example/updates/m.json', carrier_url: 'https://sdn.example/updates/u.wasm',
  };
  const signal = signLegacyBridgeSignal({ entry, feedBaseUrl: 'https://sdn.example/updates', legacyPrivateKey: ed.privateKey, rolloutWindowSeconds: 0 });
  assert.equal(signal.signing.algorithm, 'Ed25519');
  assert.equal(signal.rollout_window_seconds, 0);
  const { signature, ...signing } = signal.signing;
  const sorted = (value) => (value && typeof value === 'object' && !Array.isArray(value)
    ? Object.fromEntries(Object.keys(value).sort().map((key) => [key, sorted(value[key])]))
    : value);
  const canonical = Buffer.from(JSON.stringify(sorted({ ...signal, signing })));
  assert.ok(crypto.verify(null, signatureStatement('SDN-UPDATE-SIGNAL-V1', canonical), ed.publicKey, Buffer.from(signature, 'base64')));
});

test('the committed cross-language fixture holds public halves only', () => {
  const text = readFileSync(new URL('./fixtures-legacy-bridge.json', import.meta.url), 'utf8');
  assert.ok(!/PRIVATE KEY/.test(text));
  const fixture = JSON.parse(text);
  const [[legacyId, legacySpki]] = Object.entries(fixture.legacy_roots);
  assert.equal(rootKeyId(crypto.createPublicKey({ key: Buffer.from(legacySpki, 'base64'), format: 'der', type: 'spki' })), legacyId);
  assert.equal(fixture.hop1_manifest.signing.key_id, legacyId);
  assert.equal(fixture.hop2_manifest.signing.key_id, legacyId);
  assert.ok(fixture.hop2_manifest.trust_roots[fixture.hop2_manifest.signing.pq_key_id]);
});
