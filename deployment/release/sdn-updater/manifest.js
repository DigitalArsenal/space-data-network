// Moved from desktop/src/sdn-updater when the desktop app stopped carrying its
// own updater (2026-09-15). The fleet update lane (publish-fleet-update.mjs,
// sign-update-manifest.mjs, build-sdn-update-feed.js) and its tests are the
// consumers; the node's Go updater verifies what these functions produce.
const crypto = require('crypto')

function canonicalize (value) {
  if (Array.isArray(value)) {
    return value.map(canonicalize)
  }

  if (value && typeof value === 'object') {
    return Object.keys(value)
      .sort()
      .reduce((next, key) => {
        if (key === 'signature' && value === value.signing) {
          return next
        }
        next[key] = canonicalize(value[key])
        return next
      }, {})
  }

  return value
}

// signing.pq_signature is the ML-DSA co-signature of the one-way Ed25519 ->
// ML-DSA root rotation (sdn-server/internal/update/legacy_bridge.go): both
// signatures of a rotation cover the same statement, so it is omitted like
// signing.signature. The Go verifier refuses it on a pure ML-DSA manifest.
function manifestWithoutSignature (manifest) {
  return {
    ...manifest,
    signing: Object.keys(manifest.signing || {})
      .filter(key => key !== 'signature' && key !== 'pq_signature')
      .sort()
      .reduce((next, key) => {
        next[key] = manifest.signing[key]
        return next
      }, {})
  }
}

function canonicalManifestBytes (manifest) {
  return Buffer.from(JSON.stringify(canonicalize(manifestWithoutSignature(manifest))))
}

function assertString (value, message) {
  if (typeof value !== 'string' || value.length === 0) {
    throw new Error(message)
  }
}

function assertHash (value, message) {
  if (typeof value !== 'string' || !/^[a-f0-9]{64}$/i.test(value)) {
    throw new Error(message)
  }
}

function sha256Hex (bytes) {
  return crypto.createHash('sha256').update(bytes).digest('hex')
}

function normalizeBytes (value, message) {
  if (Buffer.isBuffer(value)) {
    return value
  }
  if (value instanceof Uint8Array) {
    return Buffer.from(value.buffer, value.byteOffset, value.byteLength)
  }
  if (value instanceof ArrayBuffer) {
    return Buffer.from(value)
  }

  throw new Error(message)
}

// #1629: update manifests are signed with pure ML-DSA-65 (FIPS 204, empty
// context) over the domain-separated statement, and nothing else. There is no
// classical fallback: an Ed25519 root, key or signature is refused.
const UPDATE_SIGNATURE_ALGORITHM = 'ML-DSA-65'
const UPDATE_SIGNING_KEY_TYPE = 'ml-dsa-65'

// RFC 9881 SubjectPublicKeyInfo prefixes (22 bytes each) for raw ML-DSA keys.
const MLDSA_SPKI_PREFIX = {
  1952: Buffer.from('308207b2300b0609608648016503040312038207a100', 'hex'), // ML-DSA-65
  2592: Buffer.from('30820a32300b060960864801650304031303820a2100', 'hex') // ML-DSA-87
}

// decodeTrustedRoot turns a trust-root value into a public KeyObject. Like the
// Go verifier (update.decodeTrustedPublicKey) it accepts base64 SPKI, base64 raw
// or hex raw ML-DSA keys. A classical key (Ed25519, raw 32 bytes, anything not
// ML-DSA) is refused, never verified against.
function decodeTrustedRoot (encoded) {
  const text = String(encoded || '').trim()
  let der
  if (/^[0-9a-f]+$/i.test(text) && MLDSA_SPKI_PREFIX[text.length / 2]) {
    der = Buffer.from(text, 'hex')
  } else {
    der = Buffer.from(text, 'base64')
  }
  if (der.length === 32) {
    throw new Error('classical update root refused: a raw 32-byte (Ed25519) key cannot verify an update')
  }
  if (MLDSA_SPKI_PREFIX[der.length]) {
    der = Buffer.concat([MLDSA_SPKI_PREFIX[der.length], der])
  }
  let key
  try {
    key = crypto.createPublicKey({ key: der, type: 'spki', format: 'der' })
  } catch {
    throw new Error('invalid trusted update root encoding')
  }
  if (key.asymmetricKeyType !== 'ml-dsa-65' && key.asymmetricKeyType !== 'ml-dsa-87') {
    throw new Error(`classical update root refused: a ${key.asymmetricKeyType} key cannot verify an update`)
  }
  return key
}

// rawPublicKey is the raw public key inside a KeyObject's SPKI: the 1952/2592
// bytes of an ML-DSA key, the 32 bytes of an Ed25519 key (the latter only so
// the SEC-001 denylist can recognise a leaked classical root).
function rawPublicKey (keyObject) {
  const der = keyObject.export({ type: 'spki', format: 'der' })
  switch (keyObject.asymmetricKeyType) {
    case 'ml-dsa-65':
    case 'ml-dsa-87':
      return der.subarray(22)
    case 'ed25519':
      return der.subarray(-32)
    default:
      throw new Error(`unsupported update key type ${keyObject.asymmetricKeyType}`)
  }
}

// rootKeyId is update.RootKeyID: sha256(raw public key), first 12 hex.
function rootKeyId (keyObject) {
  return crypto.createHash('sha256').update(rawPublicKey(keyObject)).digest('hex').slice(0, 12)
}

function assertRequiredShape (manifest) {
  if (!manifest || typeof manifest !== 'object') {
    throw new Error('missing update manifest')
  }
  if (manifest.schema !== 'org.spacedatanetwork.update.v1') {
    throw new Error('unsupported update manifest schema')
  }
  assertString(manifest.update_id, 'missing update id')
  assertString(manifest.version, 'missing update version')
  if (!Number.isInteger(manifest.sequence)) {
    throw new Error('missing update sequence')
  }
  assertString(manifest.channel, 'missing update channel')
  assertString(manifest.created_at, 'missing update creation time')
  assertString(manifest.expires_at, 'missing update expiration')
  assertString(manifest.target?.platform, 'missing update target platform')
  assertString(manifest.target?.arch, 'missing update target arch')
  assertString(manifest.target?.kind, 'missing update target kind')
  assertHash(manifest.bundle?.hash, 'missing update bundle hash')
  if (!Number.isInteger(manifest.bundle?.size) || manifest.bundle.size < 0) {
    throw new Error('missing update bundle size')
  }
  assertString(manifest.bundle?.format, 'missing update bundle format')
  assertHash(manifest.wasm?.hash, 'missing update wasm hash')
  assertString(manifest.signing?.key_id, 'missing update signing key id')
  if (manifest.signing?.algorithm !== UPDATE_SIGNATURE_ALGORITHM) {
    throw new Error(`unsupported update signing algorithm ${JSON.stringify(manifest.signing?.algorithm)}: update manifests are ${UPDATE_SIGNATURE_ALGORITHM} only (classical signatures are refused)`)
  }
  assertString(manifest.signing?.signature, 'missing update signature')
}

function assertTarget (manifest, options) {
  if (manifest.target.platform !== options.platform) {
    throw new Error('update target platform mismatch')
  }
  if (manifest.target.arch !== options.arch) {
    throw new Error('update target arch mismatch')
  }
}

function assertExpiration (manifest, now) {
  const expiresAt = Date.parse(manifest.expires_at)
  if (!Number.isFinite(expiresAt)) {
    throw new Error('invalid update expiration')
  }
  if (expiresAt <= now.getTime()) {
    throw new Error('update manifest expired')
  }
}

function assertSequence (manifest, currentSequence) {
  if (manifest.sequence > currentSequence) {
    return
  }

  if (!manifest.rollback?.reason || !Number.isInteger(manifest.rollback?.previous_sequence)) {
    throw new Error('update sequence rejected')
  }

  if (manifest.sequence < manifest.rollback.previous_sequence) {
    throw new Error('update rollback sequence rejected')
  }
}

// The ONE statement domain this lane may use. It mirrors
// sigdomain.DomainUpdateManifestV1 (sdn-server/internal/sigdomain/sigdomain.go)
// and is matched by EQUALITY, never by membership in the domain registry:
// accepting any registered domain here would admit a module-publication
// signature as an update manifest, which is the exact cross-protocol replay the
// registry exists to prevent.
const UPDATE_MANIFEST_STATEMENT_DOMAIN = 'SDN-UPDATE-MANIFEST-V1'

// signatureStatement builds the domain-separated preimage:
//
//   domain || 0x00 || sha256(canonicalManifestBytes)
//
// Byte-identical to sigdomain.Statement in the Go tree — signer, fleet verifier
// and desktop verifier all commit to the same construction, so they cannot
// drift.
function signatureStatement (domain, canonicalBytes) {
  return Buffer.concat([
    Buffer.from(domain, 'ascii'),
    Buffer.from([0x00]),
    crypto.createHash('sha256').update(canonicalBytes).digest()
  ])
}

// ONE ACCEPTED FORM (#1629), selected by a field that is itself signed.
//
// signing.statement_domain lives INSIDE the canonical bytes (canonicalization
// removes only signing.signature), so it is covered by the signature it
// describes. It must be EXACTLY the update domain and the ML-DSA-65 signature
// covers the statement. The old bare-canonical form (no statement_domain) was
// only ever signed with Ed25519 and is refused with it.
function assertSignature (manifest, trustedRoots) {
  const trustedPublicKey = trustedRoots?.[manifest.signing.key_id]
  if (!trustedPublicKey) {
    throw new Error('untrusted update signing key')
  }
  if (manifest.signing.public_key && manifest.signing.public_key !== trustedPublicKey) {
    throw new Error('update signing key mismatch')
  }

  const statementDomain = typeof manifest.signing.statement_domain === 'string'
    ? manifest.signing.statement_domain.trim()
    : ''
  if (statementDomain === '') {
    throw new Error('update manifest names no statement_domain: the bare-canonical form was Ed25519-only and is refused')
  }
  if (statementDomain !== UPDATE_MANIFEST_STATEMENT_DOMAIN) {
    throw new Error('unsupported update signature statement domain')
  }

  const publicKey = decodeTrustedRoot(trustedPublicKey)
  if (publicKey.asymmetricKeyType !== UPDATE_SIGNING_KEY_TYPE) {
    throw new Error(`update root ${manifest.signing.key_id} is ${publicKey.asymmetricKeyType}, but the manifest is signed with ${UPDATE_SIGNATURE_ALGORITHM}`)
  }
  const preimage = signatureStatement(UPDATE_MANIFEST_STATEMENT_DOMAIN, canonicalManifestBytes(manifest))
  let valid = false
  try {
    valid = crypto.verify(null, preimage, publicKey, Buffer.from(manifest.signing.signature, 'base64'))
  } catch {
    valid = false
  }

  if (!valid) {
    throw new Error('invalid update signature')
  }
}

function validateUpdateManifest (manifest, options) {
  assertRequiredShape(manifest)
  assertTarget(manifest, options)
  assertExpiration(manifest, options.now || new Date())
  assertSequence(manifest, options.currentSequence)

  if (manifest.bundle.hash !== options.bundleHash) {
    throw new Error('update bundle hash mismatch')
  }

  assertSignature(manifest, options.trustedRoots)

  return {
    ok: true,
    updateId: manifest.update_id,
    sequence: manifest.sequence,
    targetKind: manifest.target.kind
  }
}

function verifyDownloadedUpdatePayload ({ manifest, wasmBytes, bundleBytes, ...options }) {
  const normalizedWasmBytes = normalizeBytes(wasmBytes, 'missing update wasm payload')
  const normalizedBundleBytes = normalizeBytes(bundleBytes, 'missing update bundle payload')
  const bundleHash = sha256Hex(normalizedBundleBytes)
  const wasmHash = sha256Hex(normalizedWasmBytes)

  const result = validateUpdateManifest(manifest, {
    ...options,
    bundleHash
  })

  if (manifest.wasm.hash !== wasmHash) {
    throw new Error('update wasm hash mismatch')
  }

  if (manifest.bundle.size !== normalizedBundleBytes.byteLength) {
    throw new Error('update bundle size mismatch')
  }

  return {
    ...result,
    bundleHash,
    wasmHash,
    bundleSize: normalizedBundleBytes.byteLength
  }
}

module.exports = {
  UPDATE_MANIFEST_STATEMENT_DOMAIN,
  UPDATE_SIGNATURE_ALGORITHM,
  UPDATE_SIGNING_KEY_TYPE,
  canonicalManifestBytes,
  decodeTrustedRoot,
  rawPublicKey,
  rootKeyId,
  sha256Hex,
  signatureStatement,
  validateUpdateManifest,
  verifyDownloadedUpdatePayload
}
