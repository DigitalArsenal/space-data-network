/**
 * CAP-330: Hosted Multi-Organization Isolation, RBAC, Per-Tenant Encryption & Tamper-Evident Audit Logging
 * - Multi-organization tenant isolation HTTP/JSON SDN host (zero cross-tenant read/write/list/delete/stream leakage)
 * - Declarative least-privilege RBAC matrix (ORG_ADMIN, OPERATOR, ANALYST, VIEWER, SERVICE_PUBLISHER) with default-deny
 * - Per-tenant envelope encryption at rest via RFC 5869 HKDF-SHA-256 + AES-256-GCM with tenant-bound AAD & key rotation
 * - Tamper-evident per-tenant SHA-256 hash-chained & Ed25519-signed audit log with independent chain verifier
 */

import crypto from 'node:crypto';
import http from 'node:http';
import {
  EnterpriseAuthError,
  exportPublicJwk,
  signJwt,
  verifyJwt,
} from './enterprise-identity.mjs';

export const GENESIS_AUDIT_HASH = '0'.repeat(64);

export const RBAC_PERMISSIONS = Object.freeze({
  RECORD_READ: 'record:read',
  RECORD_QUERY: 'record:query',
  RECORD_PUBLISH: 'record:publish',
  RECORD_DELETE: 'record:delete',
  STREAM_SUBSCRIBE: 'stream:subscribe',
  ACTION_APPROVE: 'action:approve',
  KEYS_MANAGE: 'keys:manage',
  AUDIT_READ: 'audit:read',
});

const ALL_PERMISSIONS = new Set(Object.values(RBAC_PERMISSIONS));

export const RBAC_ROLE_MATRIX = Object.freeze({
  VIEWER: Object.freeze([
    RBAC_PERMISSIONS.RECORD_READ,
    RBAC_PERMISSIONS.STREAM_SUBSCRIBE,
  ]),
  ANALYST: Object.freeze([
    RBAC_PERMISSIONS.RECORD_READ,
    RBAC_PERMISSIONS.RECORD_QUERY,
    RBAC_PERMISSIONS.STREAM_SUBSCRIBE,
  ]),
  SERVICE_PUBLISHER: Object.freeze([
    RBAC_PERMISSIONS.RECORD_PUBLISH,
  ]),
  OPERATOR: Object.freeze([
    RBAC_PERMISSIONS.RECORD_READ,
    RBAC_PERMISSIONS.RECORD_QUERY,
    RBAC_PERMISSIONS.RECORD_PUBLISH,
    RBAC_PERMISSIONS.RECORD_DELETE,
    RBAC_PERMISSIONS.STREAM_SUBSCRIBE,
    RBAC_PERMISSIONS.ACTION_APPROVE,
  ]),
  ORG_ADMIN: Object.freeze([
    RBAC_PERMISSIONS.RECORD_READ,
    RBAC_PERMISSIONS.RECORD_QUERY,
    RBAC_PERMISSIONS.RECORD_PUBLISH,
    RBAC_PERMISSIONS.RECORD_DELETE,
    RBAC_PERMISSIONS.STREAM_SUBSCRIBE,
    RBAC_PERMISSIONS.ACTION_APPROVE,
    RBAC_PERMISSIONS.KEYS_MANAGE,
    RBAC_PERMISSIONS.AUDIT_READ,
  ]),
});

// ---------------------------------------------------------------------------
// Declarative Default-Deny RBAC Evaluator
// ---------------------------------------------------------------------------

export function authorizeRbac(identity, permission, { targetOrgId = null, roleMatrix = RBAC_ROLE_MATRIX } = {}) {
  if (!identity || typeof identity !== 'object' || !identity.subject) {
    return { allowed: false, reason: 'UNAUTHENTICATED', permission, targetOrgId };
  }
  if (!identity.orgId || typeof identity.orgId !== 'string') {
    return { allowed: false, reason: 'MISSING_TENANT_CLAIM', permission, targetOrgId };
  }
  if (targetOrgId && targetOrgId !== identity.orgId) {
    return {
      allowed: false,
      reason: 'CROSS_TENANT_FORBIDDEN',
      permission,
      actorOrgId: identity.orgId,
      targetOrgId,
    };
  }
  if (!ALL_PERMISSIONS.has(permission)) {
    return { allowed: false, reason: 'UNKNOWN_PERMISSION', permission, orgId: identity.orgId };
  }
  const roles = Array.isArray(identity.roles) ? identity.roles : [];
  if (roles.length === 0) {
    return { allowed: false, reason: 'NO_ASSIGNED_ROLES', permission, orgId: identity.orgId };
  }
  const matchedRoles = roles.filter((role) => {
    const allowedPerms = roleMatrix[role];
    return Array.isArray(allowedPerms) && allowedPerms.includes(permission);
  });
  if (matchedRoles.length === 0) {
    return {
      allowed: false,
      reason: 'RBAC_DENIED',
      permission,
      orgId: identity.orgId,
      roles,
    };
  }
  return {
    allowed: true,
    reason: 'ALLOWED',
    permission,
    orgId: identity.orgId,
    matchedRoles,
  };
}

// ---------------------------------------------------------------------------
// Per-Tenant Envelope Encryption at Rest (RFC 5869 HKDF-SHA-256 + AES-256-GCM)
// ---------------------------------------------------------------------------

function assertNoNullByte(value, label) {
  if (typeof value !== 'string' || !value || value.includes('\0')) {
    throw new EnterpriseAuthError('INVALID_ENVELOPE_METADATA', `${label} must be a non-empty string without null bytes`);
  }
}

export function buildTenantRecordAad(orgId, recordId, schema) {
  assertNoNullByte(orgId, 'orgId');
  assertNoNullByte(recordId, 'recordId');
  assertNoNullByte(schema, 'schema');
  return Buffer.from(`${orgId}\0${recordId}\0${schema}`, 'utf8');
}

export function createTenantKeyManager({
  masterKey = crypto.randomBytes(32),
  salt = crypto.createHash('sha256').update('sdn-enterprise-multi-tenant-hkdf-salt:v1').digest(),
  now = () => new Date().toISOString(),
} = {}) {
  const masterKeyBuf = Buffer.isBuffer(masterKey) ? Buffer.from(masterKey) : Buffer.from(masterKey);
  if (masterKeyBuf.length < 32) {
    throw new EnterpriseAuthError('WEAK_MASTER_KEY', 'Master key must be at least 32 bytes (256 bits)');
  }
  const saltBuf = Buffer.isBuffer(salt) ? Buffer.from(salt) : Buffer.from(salt);

  // Per-org key version metadata: orgId -> { activeVersion, versions: Map<version, meta> }
  const tenantKeyState = new Map();

  function ensureTenantState(orgId) {
    assertNoNullByte(orgId, 'orgId');
    let state = tenantKeyState.get(orgId);
    if (!state) {
      state = {
        activeVersion: 1,
        versions: new Map([
          [1, { version: 1, status: 'active', createdAt: now(), rotatedBy: 'system' }],
        ]),
      };
      tenantKeyState.set(orgId, state);
    }
    return state;
  }

  /**
   * Derives a 256-bit per-tenant Data Encryption Key (DEK) via RFC 5869 HKDF-SHA-256.
   * info = "sdn-tenant-dek:v1:" + orgId + ":" + keyVersion
   */
  function deriveTenantDek(orgId, keyVersion) {
    assertNoNullByte(orgId, 'orgId');
    if (!Number.isInteger(keyVersion) || keyVersion < 1) {
      throw new EnterpriseAuthError('INVALID_KEY_VERSION', 'keyVersion must be a positive integer');
    }
    const info = Buffer.from(`sdn-tenant-dek:v1:${orgId}:${keyVersion}`, 'utf8');
    const derived = crypto.hkdfSync('sha256', masterKeyBuf, saltBuf, info, 32);
    return Buffer.from(derived);
  }

  function encryptRecord({ orgId, recordId, schema, plaintext, keyVersion = null }) {
    const state = ensureTenantState(orgId);
    const version = keyVersion ?? state.activeVersion;
    if (!state.versions.has(version)) {
      throw new EnterpriseAuthError('UNKNOWN_KEY_VERSION', `Unknown key version ${version} for tenant "${orgId}"`);
    }
    const aad = buildTenantRecordAad(orgId, recordId, schema);
    const dek = deriveTenantDek(orgId, version);
    const iv = crypto.randomBytes(12);
    const ptBuf = Buffer.isBuffer(plaintext)
      ? plaintext
      : plaintext instanceof Uint8Array
        ? Buffer.from(plaintext.buffer, plaintext.byteOffset, plaintext.byteLength)
        : Buffer.from(typeof plaintext === 'string' ? plaintext : JSON.stringify(plaintext), 'utf8');

    const cipher = crypto.createCipheriv('aes-256-gcm', dek, iv);
    cipher.setAAD(aad);
    const ciphertext = Buffer.concat([cipher.update(ptBuf), cipher.final()]);
    const authTag = cipher.getAuthTag();
    dek.fill(0);

    return {
      alg: 'AES-256-GCM',
      kdf: 'HKDF-SHA-256',
      hkdfInfoPrefix: `sdn-tenant-dek:v1:${orgId}:${version}`,
      orgId,
      recordId,
      schema,
      keyVersion: version,
      iv: iv.toString('base64url'),
      authTag: authTag.toString('base64url'),
      ciphertext: ciphertext.toString('base64url'),
    };
  }

  /**
   * Decrypts an encrypted envelope strictly under the caller-asserted { orgId, recordId, schema }.
   * Any cross-tenant DEK mismatch, swapped recordId/schema AAD mismatch, or ciphertext tamper
   * fails AES-256-GCM authentication cryptographically.
   */
  function decryptRecord(envelope, { orgId, recordId, schema } = {}) {
    if (!envelope || typeof envelope !== 'object') {
      throw new EnterpriseAuthError('INVALID_ENVELOPE', 'Encrypted envelope must be an object');
    }
    if (envelope.alg !== 'AES-256-GCM' || envelope.kdf !== 'HKDF-SHA-256') {
      throw new EnterpriseAuthError('UNSUPPORTED_ENVELOPE_ALG', 'Unsupported envelope algorithm');
    }
    const effectiveOrgId = orgId ?? envelope.orgId;
    const effectiveRecordId = recordId ?? envelope.recordId;
    const effectiveSchema = schema ?? envelope.schema;

    const aad = buildTenantRecordAad(effectiveOrgId, effectiveRecordId, effectiveSchema);
    const dek = deriveTenantDek(effectiveOrgId, envelope.keyVersion);
    const iv = Buffer.from(envelope.iv, 'base64url');
    const authTag = Buffer.from(envelope.authTag, 'base64url');
    const ciphertext = Buffer.from(envelope.ciphertext, 'base64url');

    try {
      const decipher = crypto.createDecipheriv('aes-256-gcm', dek, iv);
      decipher.setAAD(aad);
      decipher.setAuthTag(authTag);
      return Buffer.concat([decipher.update(ciphertext), decipher.final()]);
    } catch (err) {
      throw new EnterpriseAuthError(
        'ENVELOPE_AUTH_FAILED',
        `AES-256-GCM decryption/authentication failed for tenant "${effectiveOrgId}" record "${effectiveRecordId}": ${err.message}`,
      );
    } finally {
      dek.fill(0);
    }
  }

  function rotateTenantKey(orgId, { actor = 'system' } = {}) {
    const state = ensureTenantState(orgId);
    const previousVersion = state.activeVersion;
    const prevMeta = state.versions.get(previousVersion);
    if (prevMeta) {
      prevMeta.status = 'retired-decrypt-only';
      prevMeta.retiredAt = now();
    }
    const nextVersion = previousVersion + 1;
    state.activeVersion = nextVersion;
    state.versions.set(nextVersion, {
      version: nextVersion,
      status: 'active',
      createdAt: now(),
      rotatedBy: actor,
    });
    return {
      orgId,
      previousVersion,
      activeVersion: nextVersion,
    };
  }

  function reencryptRecord(envelope, { orgId, recordId, schema, targetVersion = null }) {
    const state = ensureTenantState(orgId);
    const nextVersion = targetVersion ?? state.activeVersion;
    const plaintext = decryptRecord(envelope, { orgId, recordId, schema });
    return encryptRecord({
      orgId,
      recordId,
      schema,
      plaintext,
      keyVersion: nextVersion,
    });
  }

  function getTenantKeyStatus(orgId) {
    const state = ensureTenantState(orgId);
    return {
      orgId,
      activeVersion: state.activeVersion,
      versions: [...state.versions.values()].map((v) => ({ ...v })),
    };
  }

  return {
    deriveTenantDek,
    encryptRecord,
    decryptRecord,
    rotateTenantKey,
    reencryptRecord,
    getTenantKeyStatus,
  };
}

// ---------------------------------------------------------------------------
// Tamper-Evident Per-Tenant SHA-256 Hash-Chained + Ed25519-Signed Audit Log
// ---------------------------------------------------------------------------

export function canonicalJson(value) {
  if (value === null || typeof value !== 'object') {
    return JSON.stringify(value);
  }
  if (Array.isArray(value)) {
    return `[${value.map((item) => canonicalJson(item)).join(',')}]`;
  }
  const keys = Object.keys(value).sort();
  const pairs = [];
  for (const key of keys) {
    if (value[key] === undefined) continue;
    pairs.push(`${JSON.stringify(key)}:${canonicalJson(value[key])}`);
  }
  return `{${pairs.join(',')}}`;
}

function buildAuditBody(entry) {
  return {
    seq: entry.seq,
    timestamp: entry.timestamp,
    orgId: entry.orgId,
    eventType: entry.eventType,
    outcome: entry.outcome,
    actor: entry.actor,
    authMethod: entry.authMethod,
    action: entry.action,
    resource: entry.resource,
    details: entry.details,
    prevHash: entry.prevHash,
  };
}

export function computeAuditEntryHash(entry) {
  const body = buildAuditBody(entry);
  return crypto
    .createHash('sha256')
    .update(`${body.prevHash}\n${canonicalJson(body)}`, 'utf8')
    .digest('hex');
}

export function verifyAuditChain(entries, { publicKey = null, expectedOrgId = null } = {}) {
  if (!Array.isArray(entries)) {
    return { valid: false, failedIndex: -1, reason: 'ENTRIES_NOT_ARRAY' };
  }
  const pubObj = publicKey
    ? publicKey instanceof crypto.KeyObject
      ? publicKey
      : crypto.createPublicKey(publicKey)
    : null;

  let prevHash = GENESIS_AUDIT_HASH;
  for (let idx = 0; idx < entries.length; idx += 1) {
    const entry = entries[idx];
    if (!entry || typeof entry !== 'object') {
      return { valid: false, failedIndex: idx, reason: 'INVALID_ENTRY_OBJECT' };
    }
    if (entry.seq !== idx) {
      return {
        valid: false,
        failedIndex: idx,
        reason: 'SEQUENCE_GAP_OR_REORDER',
        expected: idx,
        actual: entry.seq,
      };
    }
    if (expectedOrgId && entry.orgId !== expectedOrgId) {
      return {
        valid: false,
        failedIndex: idx,
        reason: 'ORG_ID_MISMATCH',
        expected: expectedOrgId,
        actual: entry.orgId,
      };
    }
    if (entry.prevHash !== prevHash) {
      return {
        valid: false,
        failedIndex: idx,
        reason: 'PREV_HASH_MISMATCH',
        expected: prevHash,
        actual: entry.prevHash,
      };
    }
    const recomputed = computeAuditEntryHash(entry);
    if (entry.entryHash !== recomputed) {
      return {
        valid: false,
        failedIndex: idx,
        reason: 'ENTRY_HASH_TAMPERED',
        expected: recomputed,
        actual: entry.entryHash,
      };
    }
    if (pubObj) {
      if (typeof entry.signature !== 'string' || !entry.signature) {
        return { valid: false, failedIndex: idx, reason: 'MISSING_SIGNATURE' };
      }
      const sigOk = crypto.verify(
        null,
        Buffer.from(entry.entryHash, 'ascii'),
        pubObj,
        Buffer.from(entry.signature, 'base64url'),
      );
      if (!sigOk) {
        return { valid: false, failedIndex: idx, reason: 'SIGNATURE_INVALID' };
      }
    }
    prevHash = entry.entryHash;
  }

  return {
    valid: true,
    count: entries.length,
    headHash: prevHash,
  };
}

export function createAuditLog({
  signingKeyPair = crypto.generateKeyPairSync('ed25519'),
  signingKeyId = 'audit-ed25519-v1',
  now = () => new Date().toISOString(),
} = {}) {
  const chains = new Map();

  function getChain(orgId) {
    let chain = chains.get(orgId);
    if (!chain) {
      chain = [];
      chains.set(orgId, chain);
    }
    return chain;
  }

  function append({
    orgId,
    eventType,
    outcome,
    actor = 'anonymous',
    authMethod = 'none',
    action = '',
    resource = '',
    details = {},
  }) {
    const chain = getChain(orgId);
    const prevHash = chain.length === 0 ? GENESIS_AUDIT_HASH : chain[chain.length - 1].entryHash;
    const body = {
      seq: chain.length,
      timestamp: now(),
      orgId,
      eventType,
      outcome,
      actor,
      authMethod,
      action,
      resource,
      details,
      prevHash,
    };
    const entryHash = computeAuditEntryHash(body);
    const signature = crypto
      .sign(null, Buffer.from(entryHash, 'ascii'), signingKeyPair.privateKey)
      .toString('base64url');
    const record = Object.freeze({
      ...body,
      entryHash,
      signature,
      signingKeyId,
    });
    chain.push(record);
    return record;
  }

  function getEntries(orgId) {
    const chain = chains.get(orgId) || [];
    return chain.map((e) => ({ ...e, details: { ...e.details } }));
  }

  function verify(orgId) {
    return verifyAuditChain(getEntries(orgId), {
      publicKey: signingKeyPair.publicKey,
      expectedOrgId: orgId,
    });
  }

  return {
    append,
    getEntries,
    verify,
    publicKey: signingKeyPair.publicKey,
    publicJwk: exportPublicJwk(signingKeyPair.publicKey, { kid: signingKeyId, alg: 'EdDSA' }),
    signingKeyId,
  };
}

// ---------------------------------------------------------------------------
// Live Multi-Organization SDN Host Server (HTTP/JSON + Strict Tenant Isolation)
// ---------------------------------------------------------------------------

async function readRequestBody(req, maxBytes = 1024 * 1024) {
  const chunks = [];
  let total = 0;
  for await (const chunk of req) {
    total += chunk.length;
    if (total > maxBytes) {
      throw new EnterpriseAuthError('PAYLOAD_TOO_LARGE', 'Request payload exceeds limit');
    }
    chunks.push(chunk);
  }
  return Buffer.concat(chunks).toString('utf8');
}

function sendJson(res, statusCode, payload) {
  const body = JSON.stringify(payload);
  res.writeHead(statusCode, {
    'content-type': 'application/json; charset=utf-8',
    'content-length': Buffer.byteLength(body),
    'cache-control': 'no-store',
  });
  res.end(body);
}

export function createMultiTenantHost({
  organizations = [],
  oidcProviders = [],
  oidcClient = null,
  samlProviders = [],
  hostIssuer = 'https://sdn-host.local',
  hostAudience = 'sdn-multi-tenant-api',
  sessionTtlSec = 900,
  keyManager = createTenantKeyManager(),
  auditLog = createAuditLog(),
  sessionKeyPair = crypto.generateKeyPairSync('ed25519'),
  sessionKid = 'host-session-ed25519-v1',
  roleMatrix = RBAC_ROLE_MATRIX,
} = {}) {
  const allowedOrgs = new Set(organizations);
  // Strictly partitioned storage namespaces per tenant.
  const tenantStores = new Map();
  // Strictly partitioned pub/sub stream namespaces per tenant: orgId -> Map<topic, Array<event>>
  const tenantStreams = new Map();
  // Strictly partitioned operational approval logs per tenant.
  const tenantApprovals = new Map();

  for (const orgId of allowedOrgs) {
    tenantStores.set(orgId, new Map());
    tenantStreams.set(orgId, new Map());
    tenantApprovals.set(orgId, []);
  }

  function ensureTenantBuckets(orgId) {
    if (!allowedOrgs.has(orgId)) {
      throw new EnterpriseAuthError('UNKNOWN_TENANT', `Unknown organization "${orgId}"`);
    }
    return {
      store: tenantStores.get(orgId),
      streams: tenantStreams.get(orgId),
      approvals: tenantApprovals.get(orgId),
    };
  }

  function mintSessionToken(identity, extraClaims = {}) {
    const nowSec = Math.floor(Date.now() / 1000);
    return signJwt(
      {
        iss: hostIssuer,
        sub: identity.subject,
        aud: hostAudience,
        org_id: identity.orgId,
        roles: identity.roles,
        email: identity.email,
        auth_method: identity.authMethod,
        iat: nowSec,
        exp: nowSec + sessionTtlSec,
        ...extraClaims,
      },
      {
        privateKey: sessionKeyPair.privateKey,
        alg: 'EdDSA',
        kid: sessionKid,
      },
    );
  }

  async function authenticateBearer(authHeader) {
    if (!authHeader || !authHeader.startsWith('Bearer ')) {
      throw new EnterpriseAuthError('MISSING_BEARER_TOKEN', 'Authorization Bearer token is required');
    }
    const token = authHeader.slice(7).trim();
    if (!token) {
      throw new EnterpriseAuthError('MISSING_BEARER_TOKEN', 'Authorization Bearer token is empty');
    }

    // Peek header kid to route cleanly between host-minted SAML session JWTs and external OIDC JWTs.
    let header = null;
    try {
      const firstPart = token.split('.')[0];
      header = JSON.parse(Buffer.from(firstPart, 'base64url').toString('utf8'));
    } catch {
      throw new EnterpriseAuthError('MALFORMED_JWT', 'Malformed bearer JWT');
    }

    if (header && header.kid === sessionKid) {
      const verified = await verifyJwt(token, {
        publicKey: sessionKeyPair.publicKey,
        issuer: hostIssuer,
        audience: hostAudience,
        allowedAlgs: ['EdDSA'],
        requireKid: true,
      });
      const authMethod = verified.payload.auth_method || 'saml2';
      return {
        ...verified.identity,
        authMethod,
      };
    }

    // Try configured OIDC providers.
    let lastErr = null;
    for (const provider of oidcProviders) {
      try {
        const verified = await verifyJwt(token, {
          keyStore: provider.keyStore,
          issuer: provider.issuer,
          audience: provider.audience ?? hostAudience,
          allowedAlgs: provider.allowedAlgs || ['RS256', 'ES256', 'EdDSA'],
          clockSkewSec: provider.clockSkewSec ?? 30,
          roleMapping: provider.roleMapping || null,
        });
        return verified.identity;
      } catch (err) {
        lastErr = err;
      }
    }

    throw lastErr || new EnterpriseAuthError('UNTRUSTED_TOKEN', 'No trusted OIDC provider could verify the token');
  }

  function parseOrgRoute(pathname) {
    const match = pathname.match(/^\/api\/v1\/orgs\/([^/]+)(\/.*)?$/);
    if (!match) return null;
    return {
      orgId: decodeURIComponent(match[1]),
      subpath: match[2] || '/',
    };
  }

  async function handleRequest(req, res) {
    const url = new URL(req.url || '/', 'http://127.0.0.1');
    const method = req.method || 'GET';

    try {
      if (method === 'GET' && url.pathname === '/health') {
        return sendJson(res, 200, {
          ok: true,
          tenants: [...allowedOrgs],
          auditSigningKeyId: auditLog.signingKeyId,
        });
      }

      // SAML 2.0 Assertion Consumer Service
      if (method === 'POST' && url.pathname === '/auth/saml/acs') {
        const rawBody = await readRequestBody(req);
        const contentType = String(req.headers['content-type'] || '').toLowerCase();
        let samlResponse = null;
        let expectedInResponseTo = null;
        let providerName = null;

        if (contentType.includes('application/x-www-form-urlencoded')) {
          const params = new URLSearchParams(rawBody);
          samlResponse = params.get('SAMLResponse');
          expectedInResponseTo = params.get('expectedInResponseTo') || null;
          providerName = params.get('provider') || null;
        } else {
          const parsed = rawBody ? JSON.parse(rawBody) : {};
          samlResponse = parsed.samlResponse || parsed.SAMLResponse;
          expectedInResponseTo = parsed.expectedInResponseTo || null;
          providerName = parsed.provider || null;
        }

        const provider = providerName
          ? samlProviders.find((p) => p.name === providerName || p.sp.idpIssuer === providerName)
          : samlProviders[0];
        if (!provider) {
          return sendJson(res, 400, { error: 'NO_SAML_PROVIDER', message: 'No SAML provider configured' });
        }

        try {
          const verified = provider.sp.verifySamlResponse(samlResponse, { expectedInResponseTo });
          const { identity } = verified;
          if (!identity.orgId || !allowedOrgs.has(identity.orgId)) {
            auditLog.append({
              orgId: '__auth__',
              eventType: 'AUTH_SAML_LOGIN',
              outcome: 'DENY',
              actor: identity.subject || 'unknown',
              authMethod: 'saml2',
              action: 'auth:saml:acs',
              resource: '/auth/saml/acs',
              details: { reason: 'UNKNOWN_TENANT', orgId: identity.orgId || null },
            });
            return sendJson(res, 403, { error: 'UNKNOWN_TENANT', message: 'SAML assertion tenant is not registered' });
          }

          const sessionToken = mintSessionToken(identity, { saml_assertion_id: verified.assertionId });
          auditLog.append({
            orgId: identity.orgId,
            eventType: 'AUTH_SAML_LOGIN',
            outcome: 'ALLOW',
            actor: identity.subject,
            authMethod: 'saml2',
            action: 'auth:saml:acs',
            resource: `/orgs/${identity.orgId}`,
            details: {
              assertionId: verified.assertionId,
              issuer: verified.issuer,
              roles: identity.roles,
            },
          });

          return sendJson(res, 200, {
            tokenType: 'Bearer',
            sessionToken,
            assertionId: verified.assertionId,
            identity,
          });
        } catch (err) {
          const code = err instanceof EnterpriseAuthError ? err.code : 'SAML_VERIFICATION_FAILED';
          const isReplay = code === 'SAML_ASSERTION_REPLAY';
          auditLog.append({
            orgId: '__auth__',
            eventType: isReplay ? 'AUTH_SAML_REPLAY_REJECTED' : 'AUTH_SAML_LOGIN',
            outcome: 'DENY',
            actor: 'anonymous',
            authMethod: 'saml2',
            action: 'auth:saml:acs',
            resource: '/auth/saml/acs',
            details: { reason: code, message: err.message },
          });
          return sendJson(res, isReplay ? 403 : 401, { error: code, message: err.message });
        }
      }

      // Optional OIDC PKCE callback exchange endpoint
      if (method === 'POST' && url.pathname === '/auth/oidc/exchange') {
        if (!oidcClient) {
          return sendJson(res, 400, { error: 'NO_OIDC_CLIENT', message: 'OIDC client not configured on host' });
        }
        const parsed = JSON.parse((await readRequestBody(req)) || '{}');
        try {
          const result = await oidcClient.completeLogin({
            code: parsed.code,
            state: parsed.state,
            expectedState: parsed.expectedState,
            codeVerifier: parsed.codeVerifier,
            expectedNonce: parsed.expectedNonce,
            fetchUserInfo: Boolean(parsed.fetchUserInfo),
          });
          const orgId = result.identity.orgId;
          if (!orgId || !allowedOrgs.has(orgId)) {
            auditLog.append({
              orgId: '__auth__',
              eventType: 'AUTH_OIDC_LOGIN',
              outcome: 'DENY',
              actor: result.identity.subject,
              authMethod: 'oidc',
              action: 'auth:oidc:exchange',
              resource: '/auth/oidc/exchange',
              details: { reason: 'UNKNOWN_TENANT', orgId: orgId || null },
            });
            return sendJson(res, 403, { error: 'UNKNOWN_TENANT', message: 'OIDC token tenant is not registered' });
          }
          auditLog.append({
            orgId,
            eventType: 'AUTH_OIDC_LOGIN',
            outcome: 'ALLOW',
            actor: result.identity.subject,
            authMethod: 'oidc',
            action: 'auth:oidc:exchange',
            resource: `/orgs/${orgId}`,
            details: { issuer: result.identity.issuer, roles: result.identity.roles },
          });
          return sendJson(res, 200, {
            accessToken: result.tokenResponse.access_token,
            idToken: result.tokenResponse.id_token,
            identity: result.identity,
            userInfo: result.userInfo,
          });
        } catch (err) {
          const code = err instanceof EnterpriseAuthError ? err.code : 'OIDC_EXCHANGE_FAILED';
          auditLog.append({
            orgId: '__auth__',
            eventType: 'AUTH_OIDC_LOGIN',
            outcome: 'DENY',
            actor: 'anonymous',
            authMethod: 'oidc',
            action: 'auth:oidc:exchange',
            resource: '/auth/oidc/exchange',
            details: { reason: code, message: err.message },
          });
          return sendJson(res, 401, { error: code, message: err.message });
        }
      }

      // Tenant-scoped API surface: /api/v1/orgs/:orgId/...
      const route = parseOrgRoute(url.pathname);
      if (!route) {
        return sendJson(res, 404, { error: 'NOT_FOUND', message: `Unknown route ${method} ${url.pathname}` });
      }

      // 1. Cryptographically authenticate caller.
      let identity;
      try {
        identity = await authenticateBearer(req.headers.authorization);
      } catch (err) {
        const code = err instanceof EnterpriseAuthError ? err.code : 'UNAUTHORIZED';
        auditLog.append({
          orgId: '__auth__',
          eventType: 'AUTH_BEARER_REJECTED',
          outcome: 'DENY',
          actor: 'anonymous',
          authMethod: 'bearer',
          action: `${method} ${url.pathname}`,
          resource: url.pathname,
          details: { reason: code, message: err.message },
        });
        return sendJson(res, 401, { error: code, message: err.message });
      }

      // 2. Enforce strict tenant isolation & reject spoofed tenant headers!
      const headerOrgId = req.headers['x-org-id'] || req.headers['x-tenant-id'];
      if (headerOrgId && (String(headerOrgId) !== identity.orgId || String(headerOrgId) !== route.orgId)) {
        const auditBucket = allowedOrgs.has(identity.orgId) ? identity.orgId : '__auth__';
        auditLog.append({
          orgId: auditBucket,
          eventType: 'TENANT_SPOOFING_REJECTED',
          outcome: 'DENY',
          actor: identity.subject,
          authMethod: identity.authMethod,
          action: `${method} ${route.subpath}`,
          resource: url.pathname,
          details: {
            tokenOrgId: identity.orgId,
            routeOrgId: route.orgId,
            spoofedHeaderOrgId: String(headerOrgId),
          },
        });
        return sendJson(res, 403, {
          error: 'TENANT_SPOOFING_REJECTED',
          message: 'Tenant header spoofing or mismatch against authenticated organization claim rejected',
        });
      }

      if (identity.orgId !== route.orgId) {
        const auditBucket = allowedOrgs.has(identity.orgId) ? identity.orgId : '__auth__';
        auditLog.append({
          orgId: auditBucket,
          eventType: 'CROSS_TENANT_FORBIDDEN',
          outcome: 'DENY',
          actor: identity.subject,
          authMethod: identity.authMethod,
          action: `${method} ${route.subpath}`,
          resource: url.pathname,
          details: {
            tokenOrgId: identity.orgId,
            attemptedOrgId: route.orgId,
          },
        });
        return sendJson(res, 403, {
          error: 'CROSS_TENANT_FORBIDDEN',
          message: `Token for organization "${identity.orgId}" cannot access "${route.orgId}"`,
        });
      }

      if (!allowedOrgs.has(route.orgId)) {
        return sendJson(res, 404, { error: 'UNKNOWN_TENANT', message: `Organization "${route.orgId}" does not exist` });
      }

      const buckets = ensureTenantBuckets(route.orgId);

      // Helper to enforce RBAC and write audit record on denial.
      const requirePermission = (permission) => {
        const decision = authorizeRbac(identity, permission, {
          targetOrgId: route.orgId,
          roleMatrix,
        });
        if (!decision.allowed) {
          auditLog.append({
            orgId: route.orgId,
            eventType: 'RBAC_DECISION',
            outcome: 'DENY',
            actor: identity.subject,
            authMethod: identity.authMethod,
            action: permission,
            resource: url.pathname,
            details: { reason: decision.reason, roles: identity.roles },
          });
          sendJson(res, 403, {
            error: decision.reason,
            message: `Role(s) [${identity.roles.join(', ')}] denied permission "${permission}"`,
          });
          return false;
        }
        return true;
      };

      // POST /api/v1/orgs/:orgId/records (publish encrypted record)
      if (method === 'POST' && route.subpath === '/records') {
        if (!requirePermission(RBAC_PERMISSIONS.RECORD_PUBLISH)) return;
        const body = JSON.parse((await readRequestBody(req)) || '{}');
        const recordId = String(body.recordId || crypto.randomUUID());
        const schema = String(body.schema || '$OMM');
        const tags = Array.isArray(body.tags) ? body.tags.map(String) : [];
        const topic = body.topic ? String(body.topic) : null;
        const payloadJson = JSON.stringify(body.payload ?? {});

        const envelope = keyManager.encryptRecord({
          orgId: route.orgId,
          recordId,
          schema,
          plaintext: Buffer.from(payloadJson, 'utf8'),
        });

        const storedEntry = {
          recordId,
          orgId: route.orgId,
          schema,
          tags,
          createdAt: new Date().toISOString(),
          createdBy: identity.subject,
          envelope,
        };
        // Partitioned storage key strictly prefixed by tenant ID inside tenant-specific Map.
        const storageKey = `${route.orgId}::${recordId}`;
        buckets.store.set(storageKey, storedEntry);

        // Deliver event ONLY to subscribers inside this tenant's isolated stream namespace.
        if (topic && buckets.streams.has(topic)) {
          buckets.streams.get(topic).push({
            orgId: route.orgId,
            topic,
            recordId,
            schema,
            publishedBy: identity.subject,
            publishedAt: storedEntry.createdAt,
          });
        }

        auditLog.append({
          orgId: route.orgId,
          eventType: 'DATA_WRITE',
          outcome: 'ALLOW',
          actor: identity.subject,
          authMethod: identity.authMethod,
          action: RBAC_PERMISSIONS.RECORD_PUBLISH,
          resource: `/orgs/${route.orgId}/records/${recordId}`,
          details: { schema, keyVersion: envelope.keyVersion, topic },
        });

        return sendJson(res, 201, {
          orgId: route.orgId,
          recordId,
          schema,
          tags,
          keyVersion: envelope.keyVersion,
          alg: envelope.alg,
          kdf: envelope.kdf,
          createdAt: storedEntry.createdAt,
        });
      }

      // GET /api/v1/orgs/:orgId/records (list metadata within tenant)
      if (method === 'GET' && route.subpath === '/records') {
        if (!requirePermission(RBAC_PERMISSIONS.RECORD_READ)) return;
        const records = [...buckets.store.values()].map((entry) => ({
          recordId: entry.recordId,
          orgId: entry.orgId,
          schema: entry.schema,
          tags: entry.tags,
          keyVersion: entry.envelope.keyVersion,
          createdAt: entry.createdAt,
          createdBy: entry.createdBy,
        }));
        auditLog.append({
          orgId: route.orgId,
          eventType: 'DATA_LIST',
          outcome: 'ALLOW',
          actor: identity.subject,
          authMethod: identity.authMethod,
          action: RBAC_PERMISSIONS.RECORD_READ,
          resource: `/orgs/${route.orgId}/records`,
          details: { count: records.length },
        });
        return sendJson(res, 200, { orgId: route.orgId, records });
      }

      // GET/DELETE /api/v1/orgs/:orgId/records/:recordId
      const recordMatch = route.subpath.match(/^\/records\/([^/]+)$/);
      if (recordMatch) {
        const recordId = decodeURIComponent(recordMatch[1]);
        const storageKey = `${route.orgId}::${recordId}`;

        if (method === 'GET') {
          if (!requirePermission(RBAC_PERMISSIONS.RECORD_READ)) return;
          const entry = buckets.store.get(storageKey);
          if (!entry) {
            return sendJson(res, 404, { error: 'RECORD_NOT_FOUND', message: `Record "${recordId}" not found` });
          }
          const plaintext = keyManager.decryptRecord(entry.envelope, {
            orgId: route.orgId,
            recordId: entry.recordId,
            schema: entry.schema,
          });
          auditLog.append({
            orgId: route.orgId,
            eventType: 'DATA_READ',
            outcome: 'ALLOW',
            actor: identity.subject,
            authMethod: identity.authMethod,
            action: RBAC_PERMISSIONS.RECORD_READ,
            resource: `/orgs/${route.orgId}/records/${recordId}`,
            details: { schema: entry.schema, keyVersion: entry.envelope.keyVersion },
          });
          return sendJson(res, 200, {
            orgId: entry.orgId,
            recordId: entry.recordId,
            schema: entry.schema,
            tags: entry.tags,
            keyVersion: entry.envelope.keyVersion,
            payload: JSON.parse(plaintext.toString('utf8')),
          });
        }

        if (method === 'DELETE') {
          if (!requirePermission(RBAC_PERMISSIONS.RECORD_DELETE)) return;
          const existed = buckets.store.delete(storageKey);
          if (!existed) {
            return sendJson(res, 404, { error: 'RECORD_NOT_FOUND', message: `Record "${recordId}" not found` });
          }
          auditLog.append({
            orgId: route.orgId,
            eventType: 'DATA_DELETE',
            outcome: 'ALLOW',
            actor: identity.subject,
            authMethod: identity.authMethod,
            action: RBAC_PERMISSIONS.RECORD_DELETE,
            resource: `/orgs/${route.orgId}/records/${recordId}`,
            details: {},
          });
          return sendJson(res, 200, { deleted: true, orgId: route.orgId, recordId });
        }
      }

      // POST /api/v1/orgs/:orgId/query
      if (method === 'POST' && route.subpath === '/query') {
        if (!requirePermission(RBAC_PERMISSIONS.RECORD_QUERY)) return;
        const filter = JSON.parse((await readRequestBody(req)) || '{}');
        const matches = [];
        for (const entry of buckets.store.values()) {
          if (filter.schema && entry.schema !== filter.schema) continue;
          if (filter.tag && !entry.tags.includes(filter.tag)) continue;
          if (filter.recordIdPrefix && !entry.recordId.startsWith(filter.recordIdPrefix)) continue;
          const plaintext = keyManager.decryptRecord(entry.envelope, {
            orgId: route.orgId,
            recordId: entry.recordId,
            schema: entry.schema,
          });
          matches.push({
            orgId: entry.orgId,
            recordId: entry.recordId,
            schema: entry.schema,
            tags: entry.tags,
            keyVersion: entry.envelope.keyVersion,
            payload: JSON.parse(plaintext.toString('utf8')),
          });
        }
        auditLog.append({
          orgId: route.orgId,
          eventType: 'DATA_QUERY',
          outcome: 'ALLOW',
          actor: identity.subject,
          authMethod: identity.authMethod,
          action: RBAC_PERMISSIONS.RECORD_QUERY,
          resource: `/orgs/${route.orgId}/query`,
          details: { filter, matchCount: matches.length },
        });
        return sendJson(res, 200, { orgId: route.orgId, count: matches.length, records: matches });
      }

      // POST /api/v1/orgs/:orgId/streams/subscribe
      if (method === 'POST' && route.subpath === '/streams/subscribe') {
        if (!requirePermission(RBAC_PERMISSIONS.STREAM_SUBSCRIBE)) return;
        const body = JSON.parse((await readRequestBody(req)) || '{}');
        const topic = String(body.topic || '').trim();
        if (!topic) {
          return sendJson(res, 400, { error: 'INVALID_TOPIC', message: 'topic is required' });
        }
        if (!buckets.streams.has(topic)) {
          buckets.streams.set(topic, []);
        }
        auditLog.append({
          orgId: route.orgId,
          eventType: 'STREAM_SUBSCRIBE',
          outcome: 'ALLOW',
          actor: identity.subject,
          authMethod: identity.authMethod,
          action: RBAC_PERMISSIONS.STREAM_SUBSCRIBE,
          resource: `/orgs/${route.orgId}/streams/${topic}`,
          details: { topic },
        });
        return sendJson(res, 201, { orgId: route.orgId, topic, subscribed: true });
      }

      // GET /api/v1/orgs/:orgId/streams/:topic/events
      const streamMatch = route.subpath.match(/^\/streams\/([^/]+)\/events$/);
      if (method === 'GET' && streamMatch) {
        if (!requirePermission(RBAC_PERMISSIONS.STREAM_SUBSCRIBE)) return;
        const topic = decodeURIComponent(streamMatch[1]);
        const events = buckets.streams.get(topic) || [];
        return sendJson(res, 200, { orgId: route.orgId, topic, events });
      }

      // POST /api/v1/orgs/:orgId/actions/approve
      if (method === 'POST' && route.subpath === '/actions/approve') {
        if (!requirePermission(RBAC_PERMISSIONS.ACTION_APPROVE)) return;
        const body = JSON.parse((await readRequestBody(req)) || '{}');
        const approval = {
          approvalId: crypto.randomUUID(),
          orgId: route.orgId,
          actionId: String(body.actionId || ''),
          decision: String(body.decision || 'APPROVED'),
          approvedBy: identity.subject,
          approvedAt: new Date().toISOString(),
        };
        buckets.approvals.push(approval);
        auditLog.append({
          orgId: route.orgId,
          eventType: 'ACTION_APPROVE',
          outcome: 'ALLOW',
          actor: identity.subject,
          authMethod: identity.authMethod,
          action: RBAC_PERMISSIONS.ACTION_APPROVE,
          resource: `/orgs/${route.orgId}/actions/${approval.actionId}`,
          details: { approvalId: approval.approvalId, decision: approval.decision },
        });
        return sendJson(res, 200, approval);
      }

      // POST /api/v1/orgs/:orgId/keys/rotate
      if (method === 'POST' && route.subpath === '/keys/rotate') {
        if (!requirePermission(RBAC_PERMISSIONS.KEYS_MANAGE)) return;
        const body = JSON.parse((await readRequestBody(req)) || '{}');
        const rotation = keyManager.rotateTenantKey(route.orgId, { actor: identity.subject });
        let reencryptedCount = 0;
        if (body.reencrypt === true) {
          for (const entry of buckets.store.values()) {
            if (entry.envelope.keyVersion !== rotation.activeVersion) {
              entry.envelope = keyManager.reencryptRecord(entry.envelope, {
                orgId: route.orgId,
                recordId: entry.recordId,
                schema: entry.schema,
                targetVersion: rotation.activeVersion,
              });
              reencryptedCount += 1;
            }
          }
        }
        auditLog.append({
          orgId: route.orgId,
          eventType: 'KEY_ROTATE',
          outcome: 'ALLOW',
          actor: identity.subject,
          authMethod: identity.authMethod,
          action: RBAC_PERMISSIONS.KEYS_MANAGE,
          resource: `/orgs/${route.orgId}/keys`,
          details: {
            previousVersion: rotation.previousVersion,
            activeVersion: rotation.activeVersion,
            reencryptedCount,
          },
        });
        return sendJson(res, 200, { ...rotation, reencryptedCount });
      }

      // GET /api/v1/orgs/:orgId/keys/status
      if (method === 'GET' && route.subpath === '/keys/status') {
        if (!requirePermission(RBAC_PERMISSIONS.KEYS_MANAGE)) return;
        return sendJson(res, 200, keyManager.getTenantKeyStatus(route.orgId));
      }

      // GET /api/v1/orgs/:orgId/audit
      if (method === 'GET' && route.subpath === '/audit') {
        if (!requirePermission(RBAC_PERMISSIONS.AUDIT_READ)) return;
        const entries = auditLog.getEntries(route.orgId);
        const verification = verifyAuditChain(entries, {
          publicKey: auditLog.publicKey,
          expectedOrgId: route.orgId,
        });
        return sendJson(res, 200, {
          orgId: route.orgId,
          verification,
          signingPublicJwk: auditLog.publicJwk,
          entries,
        });
      }

      return sendJson(res, 404, { error: 'NOT_FOUND', message: `Unsupported route ${method} ${url.pathname}` });
    } catch (err) {
      const code = err instanceof EnterpriseAuthError ? err.code : 'INTERNAL_ERROR';
      const status = err instanceof EnterpriseAuthError ? 400 : 500;
      return sendJson(res, status, { error: code, message: err.message });
    }
  }

  const server = http.createServer((req, res) => {
    handleRequest(req, res).catch((err) => {
      sendJson(res, 500, { error: 'UNHANDLED_ERROR', message: err.message });
    });
  });

  async function start({ host = '127.0.0.1', port = 0 } = {}) {
    await new Promise((resolve, reject) => {
      server.once('error', reject);
      server.listen(port, host, () => {
        server.off('error', reject);
        resolve();
      });
    });
    const addr = server.address();
    return {
      host: addr.address,
      port: addr.port,
      url: `http://${addr.address}:${addr.port}`,
    };
  }

  async function close() {
    if (typeof server.closeAllConnections === 'function') {
      server.closeAllConnections();
    }
    await new Promise((resolve) => server.close(() => resolve()));
  }

  function inspectRawEncryptedEnvelope(orgId, recordId) {
    const store = tenantStores.get(orgId);
    if (!store) return null;
    const entry = store.get(`${orgId}::${recordId}`);
    return entry ? structuredClone(entry.envelope) : null;
  }

  return {
    server,
    start,
    close,
    keyManager,
    auditLog,
    inspectRawEncryptedEnvelope,
    mintSessionToken,
  };
}
