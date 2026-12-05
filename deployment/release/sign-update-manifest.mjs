import { mkdir, readFile, writeFile } from 'node:fs/promises';
import { createRequire } from 'node:module';
import { dirname, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const require = createRequire(import.meta.url);
const crypto = require('crypto');
// Shared with the verification side so signing and verification always agree
// on the canonical manifest bytes (sorted keys, signing.signature omitted).
const {
  UPDATE_MANIFEST_STATEMENT_DOMAIN: STATEMENT_DOMAIN,
  UPDATE_SIGNATURE_ALGORITHM,
  UPDATE_SIGNING_KEY_TYPE,
  canonicalManifestBytes,
  decodeTrustedRoot,
  rootKeyId,
  sha256Hex,
  signatureStatement,
} = require('./sdn-updater/manifest');

export const MANIFEST_SCHEMA = 'org.spacedatanetwork.update.v1';
export const SIGNING_KEY_ENV = 'SDN_UPDATE_SIGNING_KEY_PEM';

export function normalizeSigningKey(privateKey) {
  if (!privateKey) {
    throw new Error('privateKey is required');
  }
  const keyObject = privateKey instanceof crypto.KeyObject
    ? privateKey
    : crypto.createPrivateKey(privateKey);
  // #1629: ML-DSA-65 only. An Ed25519 (or any classical) key is refused:
  // every node refuses what it would sign.
  if (keyObject.type !== 'private' || keyObject.asymmetricKeyType !== UPDATE_SIGNING_KEY_TYPE) {
    throw new Error(`update signing key must be an ML-DSA-65 private key, not ${keyObject.asymmetricKeyType} (classical keys are refused)`);
  }
  return keyObject;
}

export function publicKeyBase64(publicKey) {
  if (typeof publicKey === 'string') {
    return publicKey;
  }
  const keyObject = publicKey instanceof crypto.KeyObject && publicKey.type === 'public'
    ? publicKey
    : crypto.createPublicKey(publicKey);
  if (keyObject.asymmetricKeyType !== UPDATE_SIGNING_KEY_TYPE) {
    throw new Error(`update signing public key must be an ML-DSA-65 key, not ${keyObject.asymmetricKeyType}`);
  }
  return keyObject.export({ type: 'spki', format: 'der' }).toString('base64');
}

export function buildUpdateManifest(options) {
  const updateId = requiredString(options.updateId, 'updateId');
  const version = requiredString(options.version, 'version');
  const channel = requiredString(options.channel, 'channel');
  const platform = requiredString(options.platform, 'platform');
  const arch = requiredString(options.arch, 'arch');
  const kind = requiredString(options.kind, 'kind');
  const keyId = requiredString(options.keyId, 'keyId');
  const createdAt = requiredTimestamp(options.createdAt, 'createdAt');
  const expiresAt = requiredTimestamp(options.expiresAt, 'expiresAt');
  // The bundle is given as bytes, or as the digest a job without the key
  // computed: { hash, size }.
  const bundle = options.bundleDigest === undefined
    ? digestOf(requiredBytes(options.bundleBytes, 'bundleBytes'))
    : requiredDigest(options.bundleDigest, 'bundleDigest');
  const wasmBytes = requiredBytes(options.wasmBytes, 'wasmBytes');
  if (!Number.isInteger(options.sequence)) {
    throw new Error('sequence must be an integer');
  }

  const manifest = {
    schema: MANIFEST_SCHEMA,
    update_id: updateId,
    version,
    sequence: options.sequence,
    channel,
    created_at: createdAt,
    expires_at: expiresAt,
    target: { platform, arch, kind },
    bundle: {
      hash: bundle.hash,
      size: bundle.size,
      format: options.format || 'tar.gz',
    },
    wasm: { hash: sha256Hex(wasmBytes) },
    signing: {
      key_id: keyId,
      algorithm: UPDATE_SIGNATURE_ALGORITHM,
      // REQUIRED since #1629, and set before signing: the domain lives inside
      // the canonical bytes, so the signature covers it.
      statement_domain: STATEMENT_DOMAIN,
    },
  };
  if (options.publicKey) {
    manifest.signing.public_key = publicKeyBase64(options.publicKey);
  }
  // Optional provenance, carried INSIDE the signed document (canonicalization
  // covers the whole generic JSON doc on both the Go and JS verification
  // sides, so adding a field is signature-compatible and cannot be attached
  // after signing). It exists because on 2026-08-09 the only way to tell the
  // feed's artifact from the operator's build was to download and unpack the
  // carrier; echoing the source binary's sha256 and size makes that a string
  // comparison against a published field.
  if (options.provenance) {
    if (typeof options.provenance !== 'object' || Array.isArray(options.provenance)) {
      throw new Error('provenance must be an object');
    }
    manifest.provenance = { ...options.provenance };
  }
  if (options.rollback) {
    const previousSequence = options.rollback.previous_sequence ?? options.rollback.previousSequence;
    if (!Number.isInteger(previousSequence)) {
      throw new Error('rollback.previousSequence must be an integer');
    }
    manifest.rollback = {
      previous_sequence: previousSequence,
      reason: requiredString(options.rollback.reason, 'rollback.reason'),
    };
  }
  return manifest;
}

export function signUpdateManifest({ manifest, privateKey }) {
  if (!manifest || typeof manifest !== 'object') {
    throw new Error('manifest is required');
  }
  const keyObject = normalizeSigningKey(privateKey);
  // Pure ML-DSA-65 (empty context) over
  //   SDN-UPDATE-MANIFEST-V1 || 0x00 || sha256(canonical manifest bytes).
  // The domain and algorithm are pinned on the document before the canonical
  // bytes are taken, so they are covered by the signature.
  const unsigned = {
    ...manifest,
    signing: {
      ...manifest.signing,
      algorithm: UPDATE_SIGNATURE_ALGORITHM,
      statement_domain: STATEMENT_DOMAIN,
    },
  };
  delete unsigned.signing.signature;
  const signature = crypto
    .sign(null, signatureStatement(STATEMENT_DOMAIN, canonicalManifestBytes(unsigned)), keyObject)
    .toString('base64');
  return {
    ...unsigned,
    signing: {
      ...unsigned.signing,
      signature,
    },
  };
}

// ---------------------------------------------------------------------------
// THE EXPLICIT LEGACY Ed25519 BRIDGE (never the default; owner 2026-12-05: the
// post-quantum cutover lands on every running v1.1.x node through the update
// channel). sdn-server/internal/update/legacy_bridge.go is the verifier:
//
//   Hop 1  signUpdateManifestLegacyBridge({ manifest, legacyPrivateKey }):
//          Ed25519 by the fleet's legacy root (12cb25de07c0), NO trust_roots,
//          so unmodified v1.1.x nodes install the PQ binary.
//   Hop 2  ... plus pqCoSignKey: trust_roots must name ML-DSA-65/87 keys only,
//          among them the co-signing key; the manifest is Ed25519-signed AND
//          co-signed (signing.pq_signature / pq_key_id / pq_algorithm) by the
//          ML-DSA key over the same SDN-UPDATE-MANIFEST-V1 statement. A PQ node
//          on legacy roots installs it and is ML-DSA-rooted from then on.
//
// signLegacyBridgeSignal signs the pub/sub signal for either hop with the
// legacy root, byte-compatible with the Go feed signer's
// --legacy-ed25519-bridge.
export const LEGACY_BRIDGE_ALGORITHM = 'Ed25519';
export const SIGNAL_SCHEMA = 'org.spacedatanetwork.update.signal.v1';
export const SIGNAL_STATEMENT_DOMAIN = 'SDN-UPDATE-SIGNAL-V1';

function legacyKeyObject(privateKey) {
  if (!privateKey) {
    throw new Error('legacyPrivateKey is required for the legacy Ed25519 bridge');
  }
  const keyObject = privateKey instanceof crypto.KeyObject ? privateKey : crypto.createPrivateKey(privateKey);
  if (keyObject.type !== 'private' || keyObject.asymmetricKeyType !== 'ed25519') {
    throw new Error(`the legacy Ed25519 bridge key must be the Ed25519 key of a legacy update root, not ${keyObject.asymmetricKeyType}`);
  }
  return keyObject;
}

function rawKeyId(publicKeyObject) {
  return rootKeyId(publicKeyObject);
}

export function legacyBridgeKeyId(privateKey) {
  return rawKeyId(crypto.createPublicKey(legacyKeyObject(privateKey)));
}

export function signUpdateManifestLegacyBridge({ manifest, legacyPrivateKey, pqCoSignKey }) {
  if (!manifest || typeof manifest !== 'object') {
    throw new Error('manifest is required');
  }
  const legacy = legacyKeyObject(legacyPrivateKey);
  const legacyPublic = crypto.createPublicKey(legacy);
  const unsigned = {
    ...manifest,
    signing: {
      ...manifest.signing,
      key_id: rawKeyId(legacyPublic),
      algorithm: LEGACY_BRIDGE_ALGORITHM,
      public_key: legacyPublic.export({ type: 'spki', format: 'der' }).toString('base64'),
      statement_domain: STATEMENT_DOMAIN,
    },
  };
  delete unsigned.signing.signature;
  delete unsigned.signing.pq_signature;
  delete unsigned.signing.pq_key_id;
  delete unsigned.signing.pq_algorithm;
  let cosign = null;
  if (pqCoSignKey) {
    cosign = normalizeSigningKey(pqCoSignKey);
    const cosignId = rawKeyId(crypto.createPublicKey(cosign));
    const roots = unsigned.trust_roots;
    if (!roots || typeof roots !== 'object' || !Object.keys(roots).length) {
      throw new Error('legacy bridge Hop 2 must carry trust_roots naming the ML-DSA-65/87 roots');
    }
    for (const [id, encoded] of Object.entries(roots)) {
      const key = decodeTrustedRoot(encoded); // refuses a classical root
      if (rawKeyId(key) !== id) {
        throw new Error(`trust_roots ${id} is listed under the wrong key id (its key id is ${rawKeyId(key)})`);
      }
    }
    if (!roots[cosignId]) {
      throw new Error(`the ML-DSA co-signing key ${cosignId} is not one of the manifest's trust_roots`);
    }
    unsigned.signing.pq_key_id = cosignId;
    unsigned.signing.pq_algorithm = UPDATE_SIGNATURE_ALGORITHM;
  } else if (unsigned.trust_roots !== undefined) {
    throw new Error('legacy bridge Hop 1 carries no trust_roots: replacing the roots needs an ML-DSA co-signing key (Hop 2)');
  }
  const statement = signatureStatement(STATEMENT_DOMAIN, canonicalManifestBytes(unsigned));
  const signed = {
    ...unsigned,
    signing: { ...unsigned.signing, signature: crypto.sign(null, statement, legacy).toString('base64') },
  };
  if (cosign) {
    signed.signing.pq_signature = crypto.sign(null, statement, cosign).toString('base64');
  }
  return signed;
}

// canonicalJSON is the Go canonical form of a signal (sorted keys, compact, no
// HTML escaping, signing.signature omitted).
function canonicalJSON(value) {
  if (Array.isArray(value)) {
    return `[${value.map(canonicalJSON).join(',')}]`;
  }
  if (value && typeof value === 'object') {
    return `{${Object.keys(value).sort().map((key) => `${JSON.stringify(key)}:${canonicalJSON(value[key])}`).join(',')}}`;
  }
  return JSON.stringify(value);
}

// signLegacyBridgeSignal builds and signs the signal for a served feed index
// entry, as update.SignalFromFeedEntry + the Go feed signer do.
export function signLegacyBridgeSignal({ entry, feedBaseUrl, legacyPrivateKey, rolloutWindowSeconds, now = new Date() }) {
  const legacy = legacyKeyObject(legacyPrivateKey);
  const legacyPublic = crypto.createPublicKey(legacy);
  const published = new Date(Math.floor(now.getTime() / 1000) * 1000);
  const rfc3339 = (date) => date.toISOString().replace(/\.\d{3}Z$/, 'Z');
  const signal = {
    schema: SIGNAL_SCHEMA,
    update_id: requiredString(entry?.update_id, 'entry.update_id'),
    version: requiredString(entry.version, 'entry.version'),
    sequence: entry.sequence,
    channel: requiredString(entry.channel, 'entry.channel'),
    target: { platform: entry.target.platform, arch: entry.target.arch, kind: entry.target.kind },
    feed_base_url: requiredString(feedBaseUrl, 'feedBaseUrl').trim(),
    manifest_url: requiredString(entry.manifest_url, 'entry.manifest_url'),
    carrier_url: requiredString(entry.carrier_url, 'entry.carrier_url'),
    published_at: rfc3339(published),
    expires_at: rfc3339(new Date(published.getTime() + 7 * 24 * 3600 * 1000)),
    signing: {
      key_id: rawKeyId(legacyPublic),
      public_key: legacyPublic.export({ type: 'spki', format: 'der' }).toString('base64'),
      algorithm: LEGACY_BRIDGE_ALGORITHM,
      statement_domain: SIGNAL_STATEMENT_DOMAIN,
    },
  };
  for (const field of ['bundle_hash', 'bundle_size', 'wasm_hash', 'wasm_size']) {
    if (entry[field]) signal[field] = entry[field];
  }
  if (rolloutWindowSeconds !== undefined && rolloutWindowSeconds !== null) {
    if (!Number.isInteger(rolloutWindowSeconds) || rolloutWindowSeconds < 0) {
      throw new Error('rolloutWindowSeconds must be a non-negative integer');
    }
    signal.rollout_window_seconds = rolloutWindowSeconds;
  }
  const canonical = Buffer.from(canonicalJSON(signal));
  const statement = signatureStatement(SIGNAL_STATEMENT_DOMAIN, canonical);
  signal.signing.signature = crypto.sign(null, statement, legacy).toString('base64');
  return signal;
}

// ---------------------------------------------------------------------------
// NODE-SIGNED RELEASES — the lane that actually ships.
//
// OWNER RULING 2026-07-30: the publisher key IS the node key, trusted through
// the Adversarial-Security bond on its derived chain addresses. That key is
// encrypted at rest with a machine-derived key and CANNOT leave host-01, while
// build-locally-ship-binaries says the release is built here and never there.
// So the bytes travel to the key: this function POSTs the manifest DOCUMENT to
// the node's content-bound endpoint, the node canonicalizes and hashes it
// itself, signs the domain-separated statement, and returns a detached
// signature. `signUpdateManifest` above (a local ML-DSA-65 key) serves the
// CI feed lane and tests; it signs the same domain-separated statement.

export const UPDATE_MANIFEST_STATEMENT_DOMAIN = STATEMENT_DOMAIN;
export const UPDATE_MANIFEST_SIGNING_PATH = '/api/v1/admin/updates/sign-manifest';

/**
 * Sign a manifest with the node's bonded key.
 *
 * The manifest is submitted WITH signing.statement_domain already set and
 * WITHOUT signing.signature. That ordering is not cosmetic: the domain lives
 * inside the canonical bytes, so it is covered by the signature it authorizes.
 * If the caller could add it afterwards, it would be an unsigned assertion
 * about a signed document.
 *
 * @param {object}  args.manifest  unsigned manifest (buildUpdateManifest output)
 * @param {string}  args.nodeUrl   e.g. https://sdn.spaceaware.io
 * @param {string}  args.token     admin session bearer token
 * @param {Function} [args.fetchImpl] injected for tests
 */
export async function signUpdateManifestWithNode({ manifest, nodeUrl, token, fetchImpl = fetch }) {
  if (!manifest || typeof manifest !== 'object') {
    throw new Error('manifest is required');
  }
  const base = new URL(requiredString(nodeUrl, 'nodeUrl'));
  if (base.protocol !== 'https:' && base.hostname !== 'localhost' && base.hostname !== '127.0.0.1') {
    // A bearer token for the bonded publisher key must not cross a cleartext
    // hop. Loopback is exempt because there is no hop.
    throw new Error('node URL must use HTTPS (or loopback) to carry an admin session token');
  }
  requiredString(token, 'token');

  const submitted = {
    ...manifest,
    signing: {
      ...manifest.signing,
      statement_domain: UPDATE_MANIFEST_STATEMENT_DOMAIN,
    },
  };
  delete submitted.signing.signature;

  const endpoint = new URL(UPDATE_MANIFEST_SIGNING_PATH, base).toString();
  const response = await fetchImpl(endpoint, {
    method: 'POST',
    headers: {
      // NOT application/json: the endpoint's digest guard rejects the digest
      // header/query positions, and the body is a manifest document. The
      // content type is declared plainly so a proxy cannot re-encode it.
      'Content-Type': 'application/json',
      Authorization: `Bearer ${token}`,
    },
    body: JSON.stringify(submitted),
  });

  const text = await response.text();
  if (!response.ok) {
    throw new Error(`node refused to sign the update manifest (${response.status}): ${text.slice(0, 400)}`);
  }

  let result;
  try {
    result = JSON.parse(text);
  } catch (error) {
    throw new Error(`node signing response was not JSON: ${error.message}`);
  }
  if (result.statement_domain !== UPDATE_MANIFEST_STATEMENT_DOMAIN) {
    throw new Error(`node signed under an unexpected statement domain: ${result.statement_domain}`);
  }
  if (typeof result.signature !== 'string' || result.signature.length === 0) {
    throw new Error('node signing response carried no signature');
  }

  const signed = {
    ...submitted,
    signing: { ...submitted.signing, signature: result.signature },
  };

  // VERIFY BEFORE RETURNING. The producer must never publish a manifest it has
  // not itself confirmed verifiable: a release that fails at the client is
  // indistinguishable, from the fleet's side, from an outage. This re-derives
  // the statement locally and checks the signature against the key the node
  // reported, so a canonicalization drift between producer and node is caught
  // here rather than on every box in the cluster.
  assertNodeSignatureVerifies(signed, result.public_key);

  return { manifest: signed, signing: result };
}

function assertNodeSignatureVerifies(signed, publicKeyB64) {
  if (typeof publicKeyB64 !== 'string' || publicKeyB64.length === 0) {
    throw new Error('node signing response carried no public key to verify against');
  }
  const canonical = canonicalManifestBytes(signed);
  const statement = Buffer.concat([
    Buffer.from(UPDATE_MANIFEST_STATEMENT_DOMAIN, 'ascii'),
    Buffer.from([0x00]),
    Buffer.from(sha256Hex(canonical), 'hex'),
  ]);
  // decodeTrustedRoot refuses a classical (Ed25519) node key outright.
  const publicKey = decodeTrustedRoot(publicKeyB64);
  if (publicKey.asymmetricKeyType !== UPDATE_SIGNING_KEY_TYPE) {
    throw new Error(`node signed with a ${publicKey.asymmetricKeyType} key; update manifests are ${UPDATE_SIGNATURE_ALGORITHM} only`);
  }
  const ok = crypto.verify(null, statement, publicKey, Buffer.from(signed.signing.signature, 'base64'));
  if (!ok) {
    throw new Error(
      'the signature returned by the node does not verify over the manifest we submitted — ' +
      'producer and node disagree about the canonical bytes; do NOT publish this release'
    );
  }
}

function requiredString(value, name) {
  if (typeof value !== 'string' || value.length === 0) {
    throw new Error(`${name} is required`);
  }
  return value;
}

function requiredTimestamp(value, name) {
  requiredString(value, name);
  if (!Number.isFinite(Date.parse(value))) {
    throw new Error(`${name} must be an RFC 3339 timestamp`);
  }
  return value;
}

function digestOf(bytes) {
  return { hash: sha256Hex(bytes), size: bytes.length };
}

function requiredDigest(value, name) {
  if (!value || typeof value !== 'object' || Array.isArray(value)) {
    throw new Error(`${name} must be { hash, size }`);
  }
  if (typeof value.hash !== 'string' || !/^[0-9a-f]{64}$/.test(value.hash)) {
    throw new Error(`${name}.hash must be a lowercase sha256 hex digest`);
  }
  if (!Number.isSafeInteger(value.size) || value.size <= 0) {
    throw new Error(`${name}.size must be a positive integer`);
  }
  return { hash: value.hash, size: value.size };
}

function requiredBytes(value, name) {
  if (Buffer.isBuffer(value)) {
    return value;
  }
  if (value instanceof Uint8Array) {
    return Buffer.from(value.buffer, value.byteOffset, value.byteLength);
  }
  if (value instanceof ArrayBuffer) {
    return Buffer.from(value);
  }
  throw new Error(`${name} must be a Buffer, Uint8Array, or ArrayBuffer`);
}

function parseArgs(argv) {
  const options = {};
  for (let index = 0; index < argv.length; index += 1) {
    const key = argv[index];
    const value = argv[index + 1];
    if (!key.startsWith('--') || !value) {
      throw new Error(`Invalid argument near ${key}`);
    }
    options[key.slice(2).replace(/-([a-z])/g, (_, letter) => letter.toUpperCase())] = value;
    index += 1;
  }
  return options;
}

export async function resolveSigningKeyPem(keyPath, env = process.env) {
  if (keyPath) {
    return readFile(resolve(keyPath), 'utf8');
  }
  const pem = env[SIGNING_KEY_ENV];
  if (!pem) {
    throw new Error(`signing key is required: pass --key key.pem or set ${SIGNING_KEY_ENV}`);
  }
  return pem;
}

if (process.argv[1] === fileURLToPath(import.meta.url)) {
  const options = parseArgs(process.argv.slice(2));
  if (!options.manifest) {
    throw new Error('--manifest is required');
  }
  if (!options.out) {
    throw new Error('--out is required');
  }
  const manifest = JSON.parse(await readFile(resolve(options.manifest), 'utf8'));
  let signed;
  if (options.legacyEd25519Bridge) {
    // --legacy-ed25519-bridge <ed25519.pem> [--pq-cosign-key <ml-dsa-65.pem>]:
    // the explicit one-way migration (Hop 1 alone, Hop 2 with the co-signer).
    const legacyPrivateKey = await readFile(resolve(options.legacyEd25519Bridge), 'utf8');
    const pqCoSignKey = options.pqCosignKey ? await readFile(resolve(options.pqCosignKey), 'utf8') : undefined;
    signed = signUpdateManifestLegacyBridge({ manifest, legacyPrivateKey, pqCoSignKey });
  } else {
    if (options.pqCosignKey) {
      throw new Error('--pq-cosign-key belongs to --legacy-ed25519-bridge; the default signs pure ML-DSA-65');
    }
    const privateKey = await resolveSigningKeyPem(options.key);
    signed = signUpdateManifest({ manifest, privateKey });
  }
  const outPath = resolve(options.out);
  await mkdir(dirname(outPath), { recursive: true });
  await writeFile(outPath, `${JSON.stringify(signed, null, 2)}\n`);
  console.log(outPath);
}
