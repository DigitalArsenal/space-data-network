/**
 * CAP-310: Enterprise Identity Management
 * - OAuth 2.0 Authorization Code + PKCE (RFC 6749, RFC 7636)
 * - OpenID Connect 1.0 Core (Discovery, JWKS with rotation, RS256/ES256/EdDSA JWT verification)
 * - SAML 2.0 Web Browser SSO (OASIS SAML 2.0 Core, HTTP-Redirect DEFLATE+Base64,
 *   W3C Exclusive XML Canonicalization + XML Digital Signature RSA-SHA256/ECDSA-SHA256,
 *   X.509 trust verification, anti-replay cache, and XSW protection)
 */

import crypto from 'node:crypto';
import zlib from 'node:zlib';

export const STANDARD_SDN_ROLES = Object.freeze([
  'ORG_ADMIN',
  'OPERATOR',
  'ANALYST',
  'VIEWER',
  'SERVICE_PUBLISHER',
]);

export const SAML2_NAMESPACES = Object.freeze({
  SAMLP: 'urn:oasis:names:tc:SAML:2.0:protocol',
  SAML: 'urn:oasis:names:tc:SAML:2.0:assertion',
  DS: 'http://www.w3.org/2000/09/xmldsig#',
  EXC_C14N: 'http://www.w3.org/2001/10/xml-exc-c14n#',
  ENVELOPED_SIG: 'http://www.w3.org/2000/09/xmldsig#enveloped-signature',
  DIGEST_SHA256: 'http://www.w3.org/2001/04/xmlenc#sha256',
  SIG_RSA_SHA256: 'http://www.w3.org/2001/04/xmldsig-more#rsa-sha256',
  SIG_ECDSA_SHA256: 'http://www.w3.org/2001/04/xmldsig-more#ecdsa-sha256',
  BINDING_HTTP_POST: 'urn:oasis:names:tc:SAML:2.0:bindings:HTTP-POST',
  BINDING_HTTP_REDIRECT: 'urn:oasis:names:tc:SAML:2.0:bindings:HTTP-Redirect',
  STATUS_SUCCESS: 'urn:oasis:names:tc:SAML:2.0:status:Success',
  CM_BEARER: 'urn:oasis:names:tc:SAML:2.0:cm:bearer',
  NAMEID_EMAIL: 'urn:oasis:names:tc:SAML:1.1:nameid-format:emailAddress',
  AUTHN_PASSWORD_PROTECTED: 'urn:oasis:names:tc:SAML:2.0:ac:classes:PasswordProtectedTransport',
});

const DEFAULT_ROLE_LOOKUP = Object.freeze({
  org_admin: 'ORG_ADMIN',
  'org-admin': 'ORG_ADMIN',
  orgadmin: 'ORG_ADMIN',
  admin: 'ORG_ADMIN',
  administrator: 'ORG_ADMIN',
  tenant_admin: 'ORG_ADMIN',
  'tenant-admin': 'ORG_ADMIN',
  'sdn-admin': 'ORG_ADMIN',
  sdn_admin: 'ORG_ADMIN',
  operator: 'OPERATOR',
  'mission-operator': 'OPERATOR',
  mission_operator: 'OPERATOR',
  'flight-operator': 'OPERATOR',
  'sdn-operator': 'OPERATOR',
  sdn_operator: 'OPERATOR',
  ops: 'OPERATOR',
  analyst: 'ANALYST',
  'ssa-analyst': 'ANALYST',
  ssa_analyst: 'ANALYST',
  'conjunction-analyst': 'ANALYST',
  'sdn-analyst': 'ANALYST',
  sdn_analyst: 'ANALYST',
  viewer: 'VIEWER',
  readonly: 'VIEWER',
  'read-only': 'VIEWER',
  observer: 'VIEWER',
  'sdn-viewer': 'VIEWER',
  sdn_viewer: 'VIEWER',
  service_publisher: 'SERVICE_PUBLISHER',
  'service-publisher': 'SERVICE_PUBLISHER',
  publisher: 'SERVICE_PUBLISHER',
  'ingest-service': 'SERVICE_PUBLISHER',
  'sdn-publisher': 'SERVICE_PUBLISHER',
  sdn_publisher: 'SERVICE_PUBLISHER',
});

const JWT_ALGORITHMS = Object.freeze({
  RS256: Object.freeze({ digest: 'sha256', kty: 'RSA', asymmetricKeyTypes: ['rsa', 'rsa-pss'] }),
  RS384: Object.freeze({ digest: 'sha384', kty: 'RSA', asymmetricKeyTypes: ['rsa', 'rsa-pss'] }),
  RS512: Object.freeze({ digest: 'sha512', kty: 'RSA', asymmetricKeyTypes: ['rsa', 'rsa-pss'] }),
  ES256: Object.freeze({ digest: 'sha256', kty: 'EC', namedCurve: 'P-256', dsaEncoding: 'ieee-p1363', asymmetricKeyTypes: ['ec'] }),
  ES384: Object.freeze({ digest: 'sha384', kty: 'EC', namedCurve: 'P-384', dsaEncoding: 'ieee-p1363', asymmetricKeyTypes: ['ec'] }),
  ES512: Object.freeze({ digest: 'sha512', kty: 'EC', namedCurve: 'P-521', dsaEncoding: 'ieee-p1363', asymmetricKeyTypes: ['ec'] }),
  EdDSA: Object.freeze({ digest: null, kty: 'OKP', asymmetricKeyTypes: ['ed25519', 'ed448'] }),
});

const PKCE_VERIFIER_RE = /^[A-Za-z0-9\-._~]{43,128}$/;
const BASE64URL_RE = /^[A-Za-z0-9_-]+$/;

export class EnterpriseAuthError extends Error {
  constructor(code, message, details = {}) {
    super(message);
    this.name = 'EnterpriseAuthError';
    this.code = code;
    this.details = details;
  }
}

// ---------------------------------------------------------------------------
// Encoding & constant-time comparison helpers
// ---------------------------------------------------------------------------

export function base64UrlEncode(input) {
  const buf = Buffer.isBuffer(input)
    ? input
    : input instanceof Uint8Array
      ? Buffer.from(input.buffer, input.byteOffset, input.byteLength)
      : Buffer.from(String(input), 'utf8');
  return buf.toString('base64url');
}

export function base64UrlDecode(str) {
  if (typeof str !== 'string' || str.length === 0 || !BASE64URL_RE.test(str)) {
    throw new EnterpriseAuthError('INVALID_BASE64URL', 'Invalid base64url segment');
  }
  return Buffer.from(str, 'base64url');
}

export function timingSafeStringEqual(a, b) {
  if (typeof a !== 'string' || typeof b !== 'string') return false;
  const bufA = Buffer.from(a, 'utf8');
  const bufB = Buffer.from(b, 'utf8');
  if (bufA.length !== bufB.length) return false;
  return crypto.timingSafeEqual(bufA, bufB);
}

// ---------------------------------------------------------------------------
// OAuth 2.0 PKCE (RFC 7636) & Authorization URL
// ---------------------------------------------------------------------------

export function generatePkceVerifier(byteLength = 32) {
  if (!Number.isInteger(byteLength) || byteLength < 32 || byteLength > 96) {
    throw new EnterpriseAuthError('INVALID_PKCE_LENGTH', 'PKCE verifier byteLength must be an integer between 32 and 96');
  }
  return crypto.randomBytes(byteLength).toString('base64url');
}

export function derivePkceChallengeS256(codeVerifier) {
  if (typeof codeVerifier !== 'string' || !PKCE_VERIFIER_RE.test(codeVerifier)) {
    throw new EnterpriseAuthError(
      'INVALID_PKCE_VERIFIER',
      'PKCE code_verifier must be 43-128 characters from RFC 7636 unreserved set [A-Za-z0-9-._~]',
    );
  }
  return crypto.createHash('sha256').update(codeVerifier, 'ascii').digest('base64url');
}

export function generatePkcePair(byteLength = 32) {
  const codeVerifier = generatePkceVerifier(byteLength);
  const codeChallenge = derivePkceChallengeS256(codeVerifier);
  return {
    codeVerifier,
    codeChallenge,
    codeChallengeMethod: 'S256',
  };
}

export function verifyPkceS256(codeVerifier, expectedChallenge) {
  if (typeof codeVerifier !== 'string' || !PKCE_VERIFIER_RE.test(codeVerifier)) {
    return false;
  }
  if (typeof expectedChallenge !== 'string' || !BASE64URL_RE.test(expectedChallenge)) {
    return false;
  }
  const derived = derivePkceChallengeS256(codeVerifier);
  return timingSafeStringEqual(derived, expectedChallenge);
}

export function buildAuthorizationUrl({
  authorizationEndpoint,
  clientId,
  redirectUri,
  scope = 'openid profile email',
  state,
  nonce,
  codeChallenge,
  codeChallengeMethod = 'S256',
  extraParams = {},
}) {
  if (!authorizationEndpoint || !clientId || !redirectUri || !codeChallenge) {
    throw new EnterpriseAuthError(
      'INVALID_AUTH_REQUEST',
      'authorizationEndpoint, clientId, redirectUri, and codeChallenge are required',
    );
  }
  if (codeChallengeMethod !== 'S256') {
    throw new EnterpriseAuthError('UNSUPPORTED_PKCE_METHOD', 'Only PKCE S256 is permitted');
  }
  const url = new URL(authorizationEndpoint);
  url.searchParams.set('response_type', 'code');
  url.searchParams.set('client_id', clientId);
  url.searchParams.set('redirect_uri', redirectUri);
  url.searchParams.set('scope', scope);
  url.searchParams.set('code_challenge', codeChallenge);
  url.searchParams.set('code_challenge_method', codeChallengeMethod);
  if (state) url.searchParams.set('state', state);
  if (nonce) url.searchParams.set('nonce', nonce);
  for (const [key, value] of Object.entries(extraParams)) {
    if (value !== undefined && value !== null) {
      url.searchParams.set(key, String(value));
    }
  }
  return url.toString();
}

// ---------------------------------------------------------------------------
// OIDC Discovery & JWKS Key Store (with live key rotation support)
// ---------------------------------------------------------------------------

export async function fetchOidcDiscovery(issuerUrl, { fetchImpl = globalThis.fetch } = {}) {
  if (typeof issuerUrl !== 'string' || !issuerUrl.trim()) {
    throw new EnterpriseAuthError('INVALID_ISSUER', 'issuerUrl is required');
  }
  const normalizedIssuer = issuerUrl.replace(/\/+$/, '');
  const discoveryUrl = `${normalizedIssuer}/.well-known/openid-configuration`;
  const res = await fetchImpl(discoveryUrl, {
    method: 'GET',
    headers: { accept: 'application/json' },
  });
  if (!res.ok) {
    throw new EnterpriseAuthError(
      'OIDC_DISCOVERY_FAILED',
      `OIDC discovery failed with HTTP ${res.status}`,
      { status: res.status, discoveryUrl },
    );
  }
  const doc = await res.json();
  if (!doc || typeof doc !== 'object') {
    throw new EnterpriseAuthError('OIDC_DISCOVERY_INVALID', 'OIDC discovery response must be a JSON object');
  }
  const docIssuer = typeof doc.issuer === 'string' ? doc.issuer.replace(/\/+$/, '') : '';
  if (docIssuer !== normalizedIssuer) {
    throw new EnterpriseAuthError(
      'OIDC_ISSUER_MISMATCH',
      `OIDC discovery issuer "${doc.issuer}" does not match expected "${normalizedIssuer}"`,
    );
  }
  for (const field of ['authorization_endpoint', 'token_endpoint', 'jwks_uri']) {
    if (typeof doc[field] !== 'string' || !doc[field]) {
      throw new EnterpriseAuthError('OIDC_DISCOVERY_INVALID', `Missing required discovery field: ${field}`);
    }
  }
  return doc;
}

export function exportPublicJwk(publicKey, { kid, alg, use = 'sig' } = {}) {
  const keyObj = publicKey instanceof crypto.KeyObject ? publicKey : crypto.createPublicKey(publicKey);
  const jwk = keyObj.export({ format: 'jwk' });
  return {
    ...jwk,
    ...(kid ? { kid } : {}),
    ...(alg ? { alg } : {}),
    use,
  };
}

function parseJwkSet(jwksDoc) {
  if (!jwksDoc || !Array.isArray(jwksDoc.keys)) {
    throw new EnterpriseAuthError('INVALID_JWKS', 'JWKS document must contain a keys array');
  }
  const keysByKid = new Map();
  for (const jwk of jwksDoc.keys) {
    if (!jwk || typeof jwk !== 'object') continue;
    if (jwk.use && jwk.use !== 'sig') continue;
    if (typeof jwk.kid !== 'string' || !jwk.kid) continue;
    if (!['RSA', 'EC', 'OKP'].includes(jwk.kty)) continue;
    const keyObject = crypto.createPublicKey({ key: jwk, format: 'jwk' });
    keysByKid.set(jwk.kid, {
      kid: jwk.kid,
      kty: jwk.kty,
      crv: jwk.crv || null,
      alg: jwk.alg || null,
      use: jwk.use || 'sig',
      keyObject,
    });
  }
  return keysByKid;
}

export function createJwksKeyStore({
  jwksUri = null,
  staticJwks = null,
  cacheTtlMs = 300_000,
  minRefreshIntervalMs = 0,
  fetchImpl = globalThis.fetch,
  now = () => Date.now(),
} = {}) {
  let keysByKid = staticJwks ? parseJwkSet(staticJwks) : new Map();
  let lastRefreshedAt = staticJwks ? now() : 0;
  let refreshCount = 0;

  async function refresh({ force = false } = {}) {
    if (!jwksUri) {
      return keysByKid;
    }
    const ts = now();
    if (!force && lastRefreshedAt > 0 && ts - lastRefreshedAt < cacheTtlMs) {
      return keysByKid;
    }
    if (force && minRefreshIntervalMs > 0 && lastRefreshedAt > 0 && ts - lastRefreshedAt < minRefreshIntervalMs) {
      return keysByKid;
    }
    const res = await fetchImpl(jwksUri, {
      method: 'GET',
      headers: { accept: 'application/json' },
    });
    if (!res.ok) {
      throw new EnterpriseAuthError(
        'JWKS_FETCH_FAILED',
        `JWKS fetch failed with HTTP ${res.status}`,
        { status: res.status, jwksUri },
      );
    }
    const jwksDoc = await res.json();
    keysByKid = parseJwkSet(jwksDoc);
    lastRefreshedAt = now();
    refreshCount += 1;
    return keysByKid;
  }

  async function getVerificationKey(kid, alg) {
    if (typeof kid !== 'string' || !kid) {
      throw new EnterpriseAuthError('MISSING_KID', 'JWT header is missing required kid');
    }
    const ts = now();
    if (jwksUri && (lastRefreshedAt === 0 || ts - lastRefreshedAt >= cacheTtlMs)) {
      await refresh({ force: false });
    }
    let entry = keysByKid.get(kid);
    if (!entry && jwksUri) {
      // Automatic JWKS refresh on unknown kid supports seamless IdP key rotation.
      await refresh({ force: true });
      entry = keysByKid.get(kid);
    }
    if (!entry) {
      throw new EnterpriseAuthError('UNKNOWN_KID', `No JWKS signing key found for kid "${kid}"`, { kid });
    }
    const algSpec = JWT_ALGORITHMS[alg];
    if (!algSpec) {
      throw new EnterpriseAuthError('UNSUPPORTED_ALG', `Unsupported JWT algorithm "${alg}"`);
    }
    if (entry.alg && entry.alg !== alg) {
      throw new EnterpriseAuthError(
        'KEY_ALG_MISMATCH',
        `JWK "${kid}" restricts alg to "${entry.alg}", got "${alg}"`,
      );
    }
    if (entry.kty !== algSpec.kty) {
      throw new EnterpriseAuthError(
        'KEY_TYPE_MISMATCH',
        `JWK "${kid}" key type "${entry.kty}" does not match algorithm "${alg}" (${algSpec.kty})`,
      );
    }
    if (algSpec.namedCurve && entry.crv && entry.crv !== algSpec.namedCurve) {
      throw new EnterpriseAuthError(
        'KEY_CURVE_MISMATCH',
        `JWK "${kid}" curve "${entry.crv}" does not match algorithm "${alg}" (${algSpec.namedCurve})`,
      );
    }
    return entry.keyObject;
  }

  function setStaticJwks(jwksDoc) {
    keysByKid = parseJwkSet(jwksDoc);
    lastRefreshedAt = now();
  }

  return {
    refresh,
    getVerificationKey,
    setStaticJwks,
    listKids: () => [...keysByKid.keys()],
    getStats: () => ({ refreshCount, lastRefreshedAt, keyCount: keysByKid.size }),
  };
}

// ---------------------------------------------------------------------------
// Cryptographic JWT Signing & Verification (RS256 / ES256 / EdDSA)
// ---------------------------------------------------------------------------

function verifyKeyMatchesAlg(keyObject, algSpec, alg) {
  const keyType = keyObject.asymmetricKeyType;
  if (!algSpec.asymmetricKeyTypes.includes(keyType)) {
    throw new EnterpriseAuthError(
      'KEY_TYPE_MISMATCH',
      `Public key type "${keyType}" is incompatible with JWT algorithm "${alg}"`,
    );
  }
  if (algSpec.namedCurve) {
    const details = keyObject.asymmetricKeyDetails || {};
    const expectedOpenSslCurve =
      algSpec.namedCurve === 'P-256'
        ? 'prime256v1'
        : algSpec.namedCurve === 'P-384'
          ? 'secp384r1'
          : 'secp521r1';
    if (details.namedCurve && details.namedCurve !== expectedOpenSslCurve && details.namedCurve !== algSpec.namedCurve) {
      throw new EnterpriseAuthError(
        'KEY_CURVE_MISMATCH',
        `EC public key curve "${details.namedCurve}" does not match "${alg}"`,
      );
    }
  }
}

export function signJwt(payload, { privateKey, alg = 'RS256', kid, typ = 'JWT', headerExtra = {} }) {
  if (!alg || String(alg).toLowerCase() === 'none') {
    throw new EnterpriseAuthError('ALG_NONE_REJECTED', 'Signing with alg="none" is prohibited');
  }
  const algSpec = JWT_ALGORITHMS[alg];
  if (!algSpec) {
    throw new EnterpriseAuthError('UNSUPPORTED_ALG', `Unsupported JWT signing algorithm "${alg}"`);
  }
  const keyObj = privateKey instanceof crypto.KeyObject ? privateKey : crypto.createPrivateKey(privateKey);
  verifyKeyMatchesAlg(keyObj, algSpec, alg);

  const header = {
    alg,
    typ,
    ...(kid ? { kid } : {}),
    ...headerExtra,
  };
  const headerB64 = base64UrlEncode(JSON.stringify(header));
  const payloadB64 = base64UrlEncode(JSON.stringify(payload));
  const signingInput = Buffer.from(`${headerB64}.${payloadB64}`, 'ascii');

  const signTarget = algSpec.dsaEncoding ? { key: keyObj, dsaEncoding: algSpec.dsaEncoding } : keyObj;
  const sig = crypto.sign(algSpec.digest, signingInput, signTarget);
  return `${headerB64}.${payloadB64}.${sig.toString('base64url')}`;
}

export async function verifyJwt(
  token,
  {
    keyStore = null,
    publicKey = null,
    issuer = null,
    audience = null,
    nonce = null,
    clockSkewSec = 30,
    nowSec = null,
    allowedAlgs = ['RS256', 'ES256', 'EdDSA'],
    requireKid = true,
    requireExp = true,
    roleMapping = null,
  } = {},
) {
  if (typeof token !== 'string' || !token.trim()) {
    throw new EnterpriseAuthError('MALFORMED_JWT', 'JWT token must be a non-empty string');
  }
  const parts = token.split('.');
  if (parts.length !== 3) {
    throw new EnterpriseAuthError('MALFORMED_JWT', 'JWT must have exactly 3 dot-separated segments');
  }
  const [headerB64, payloadB64, sigB64] = parts;
  if (!headerB64 || !payloadB64) {
    throw new EnterpriseAuthError('MALFORMED_JWT', 'JWT header and payload must be non-empty');
  }

  let header;
  try {
    header = JSON.parse(base64UrlDecode(headerB64).toString('utf8'));
  } catch (err) {
    throw new EnterpriseAuthError('MALFORMED_JWT_HEADER', `Invalid JWT header: ${err.message}`);
  }
  if (!header || typeof header !== 'object' || Array.isArray(header)) {
    throw new EnterpriseAuthError('MALFORMED_JWT_HEADER', 'JWT header must be a JSON object');
  }
  if (typeof header.alg !== 'string' || header.alg.trim().toLowerCase() === 'none') {
    throw new EnterpriseAuthError('ALG_NONE_REJECTED', 'JWT alg="none" is strictly rejected');
  }
  if (!allowedAlgs.includes(header.alg) || !JWT_ALGORITHMS[header.alg]) {
    throw new EnterpriseAuthError('UNSUPPORTED_ALG', `JWT algorithm "${header.alg}" is not allowed`);
  }
  if (Array.isArray(header.crit) && header.crit.length > 0) {
    throw new EnterpriseAuthError('UNSUPPORTED_CRIT', `Unsupported JWT critical header(s): ${header.crit.join(', ')}`);
  }
  if (!sigB64) {
    throw new EnterpriseAuthError('MISSING_SIGNATURE', 'JWT signature segment is empty');
  }
  if (requireKid && (typeof header.kid !== 'string' || !header.kid)) {
    throw new EnterpriseAuthError('MISSING_KID', 'JWT header is missing required kid');
  }

  const algSpec = JWT_ALGORITHMS[header.alg];
  let verificationKey;
  if (keyStore) {
    verificationKey = await keyStore.getVerificationKey(header.kid, header.alg);
  } else if (publicKey) {
    verificationKey = publicKey instanceof crypto.KeyObject ? publicKey : crypto.createPublicKey(publicKey);
  } else {
    throw new EnterpriseAuthError('NO_VERIFICATION_KEY', 'Either keyStore or publicKey must be provided');
  }

  verifyKeyMatchesAlg(verificationKey, algSpec, header.alg);

  const signingInput = Buffer.from(`${headerB64}.${payloadB64}`, 'ascii');
  const signature = base64UrlDecode(sigB64);
  const verifyTarget = algSpec.dsaEncoding
    ? { key: verificationKey, dsaEncoding: algSpec.dsaEncoding }
    : verificationKey;

  const sigOk = crypto.verify(algSpec.digest, signingInput, verifyTarget, signature);
  if (!sigOk) {
    throw new EnterpriseAuthError('INVALID_SIGNATURE', 'JWT cryptographic signature verification failed');
  }

  let payload;
  try {
    payload = JSON.parse(base64UrlDecode(payloadB64).toString('utf8'));
  } catch (err) {
    throw new EnterpriseAuthError('MALFORMED_JWT_PAYLOAD', `Invalid JWT payload: ${err.message}`);
  }
  if (!payload || typeof payload !== 'object' || Array.isArray(payload)) {
    throw new EnterpriseAuthError('MALFORMED_JWT_PAYLOAD', 'JWT payload must be a JSON object');
  }

  const now = typeof nowSec === 'number' ? nowSec : Math.floor(Date.now() / 1000);

  if (issuer !== null && issuer !== undefined) {
    const expectedIss = String(issuer).replace(/\/+$/, '');
    const actualIss = typeof payload.iss === 'string' ? payload.iss.replace(/\/+$/, '') : '';
    if (!actualIss || actualIss !== expectedIss) {
      throw new EnterpriseAuthError(
        'INVALID_ISSUER',
        `JWT iss "${payload.iss}" does not match expected "${expectedIss}"`,
      );
    }
  }

  if (audience !== null && audience !== undefined) {
    const allowedAudiences = Array.isArray(audience) ? audience : [audience];
    const tokenAud = Array.isArray(payload.aud) ? payload.aud : typeof payload.aud === 'string' ? [payload.aud] : [];
    const matched = tokenAud.some((a) => allowedAudiences.includes(a));
    if (!matched) {
      throw new EnterpriseAuthError(
        'INVALID_AUDIENCE',
        `JWT aud "${JSON.stringify(payload.aud)}" does not match expected audience`,
      );
    }
    if (tokenAud.length > 1 && payload.azp !== undefined && !allowedAudiences.includes(payload.azp)) {
      throw new EnterpriseAuthError('INVALID_AZP', `JWT azp "${payload.azp}" does not match expected audience`);
    }
  }

  if (requireExp) {
    if (typeof payload.exp !== 'number' || !Number.isFinite(payload.exp)) {
      throw new EnterpriseAuthError('MISSING_EXP', 'JWT is missing numeric exp claim');
    }
    if (now > payload.exp + clockSkewSec) {
      throw new EnterpriseAuthError('TOKEN_EXPIRED', 'JWT has expired', { exp: payload.exp, now });
    }
  } else if (payload.exp !== undefined) {
    if (typeof payload.exp !== 'number' || !Number.isFinite(payload.exp)) {
      throw new EnterpriseAuthError('INVALID_EXP', 'JWT exp claim must be finite number');
    }
    if (now > payload.exp + clockSkewSec) {
      throw new EnterpriseAuthError('TOKEN_EXPIRED', 'JWT has expired', { exp: payload.exp, now });
    }
  }

  if (payload.nbf !== undefined) {
    if (typeof payload.nbf !== 'number' || !Number.isFinite(payload.nbf)) {
      throw new EnterpriseAuthError('INVALID_NBF', 'JWT nbf claim must be finite number');
    }
    if (now + clockSkewSec < payload.nbf) {
      throw new EnterpriseAuthError('TOKEN_NOT_YET_VALID', 'JWT is not yet valid (nbf)', { nbf: payload.nbf, now });
    }
  }

  if (payload.iat !== undefined) {
    if (typeof payload.iat !== 'number' || !Number.isFinite(payload.iat)) {
      throw new EnterpriseAuthError('INVALID_IAT', 'JWT iat claim must be finite number');
    }
    if (payload.iat > now + clockSkewSec) {
      throw new EnterpriseAuthError('INVALID_IAT', 'JWT iat claim is in the future', { iat: payload.iat, now });
    }
  }

  if (nonce !== null && nonce !== undefined) {
    if (typeof payload.nonce !== 'string' || !timingSafeStringEqual(payload.nonce, String(nonce))) {
      throw new EnterpriseAuthError('INVALID_NONCE', 'JWT nonce does not match expected nonce');
    }
  }

  if (typeof payload.sub !== 'string' || !payload.sub.trim()) {
    throw new EnterpriseAuthError('MISSING_SUBJECT', 'JWT is missing non-empty sub claim');
  }

  const identity = extractEnterpriseIdentity(payload, { source: 'oidc', roleMapping });
  return { header, payload, identity };
}

// ---------------------------------------------------------------------------
// Standard OIDC / SAML Claim -> SDN Tenant RBAC Role Extraction
// ---------------------------------------------------------------------------

function normalizeRoleCandidate(raw, roleMapping) {
  if (typeof raw !== 'string') return null;
  const trimmed = raw.trim();
  if (!trimmed) return null;

  if (typeof roleMapping === 'function') {
    const mapped = roleMapping(trimmed);
    if (mapped && STANDARD_SDN_ROLES.includes(mapped)) return mapped;
  } else if (roleMapping && typeof roleMapping === 'object') {
    const direct = roleMapping[trimmed] ?? roleMapping[trimmed.toLowerCase()];
    if (direct && STANDARD_SDN_ROLES.includes(direct)) return direct;
  }

  const upper = trimmed.toUpperCase();
  if (STANDARD_SDN_ROLES.includes(upper)) return upper;

  // Strip common IdP group/role prefixes (e.g., "sdn:", "role:", "/orgs/org-alpha/").
  const tail = trimmed.includes('/')
    ? trimmed.slice(trimmed.lastIndexOf('/') + 1)
    : trimmed.includes(':')
      ? trimmed.slice(trimmed.lastIndexOf(':') + 1)
      : trimmed;

  const lowerFull = trimmed.toLowerCase();
  const lowerTail = tail.toLowerCase();
  return DEFAULT_ROLE_LOOKUP[lowerFull] || DEFAULT_ROLE_LOOKUP[lowerTail] || null;
}

function toStringArray(value) {
  if (Array.isArray(value)) {
    return value.flatMap((v) => toStringArray(v));
  }
  if (typeof value === 'string') {
    const trimmed = value.trim();
    if (!trimmed) return [];
    if (trimmed.includes(',') && !trimmed.includes(' ')) {
      return trimmed.split(',').map((s) => s.trim()).filter(Boolean);
    }
    return [trimmed];
  }
  return [];
}

export function extractEnterpriseIdentity(
  claims,
  {
    source = 'oidc',
    roleMapping = null,
    orgClaimNames = ['org_id', 'orgId', 'tenant_id', 'organization', 'org'],
  } = {},
) {
  if (!claims || typeof claims !== 'object') {
    throw new EnterpriseAuthError('INVALID_CLAIMS', 'Claims must be an object');
  }
  const subject = String(claims.sub || claims.nameId || claims.nameID || '').trim();
  let orgId = null;
  for (const key of orgClaimNames) {
    const val = claims[key];
    if (typeof val === 'string' && val.trim()) {
      orgId = val.trim();
      break;
    }
    if (Array.isArray(val) && typeof val[0] === 'string' && val[0].trim()) {
      orgId = val[0].trim();
      break;
    }
  }

  const rawGroups = toStringArray(claims.groups);
  const rawRoles = toStringArray(claims.roles);
  const realmRoles = claims.realm_access && Array.isArray(claims.realm_access.roles)
    ? toStringArray(claims.realm_access.roles)
    : [];
  const allCandidates = [...rawRoles, ...rawGroups, ...realmRoles];

  const mappedRoleSet = new Set();
  for (const candidate of allCandidates) {
    const mapped = normalizeRoleCandidate(candidate, roleMapping);
    if (mapped) mappedRoleSet.add(mapped);
  }

  return {
    subject,
    orgId,
    email: typeof claims.email === 'string' ? claims.email : Array.isArray(claims.email) ? claims.email[0] || null : null,
    name: typeof claims.name === 'string'
      ? claims.name
      : typeof claims.displayName === 'string'
        ? claims.displayName
        : null,
    roles: [...mappedRoleSet],
    rawGroups,
    rawRoles,
    authMethod: source,
    issuer: typeof claims.iss === 'string' ? claims.iss : null,
    issuedAt: typeof claims.iat === 'number' ? claims.iat : null,
    expiresAt: typeof claims.exp === 'number' ? claims.exp : null,
  };
}

// ---------------------------------------------------------------------------
// OAuth 2.0 Token Exchange, UserInfo & High-Level OIDC Relying Party Client
// ---------------------------------------------------------------------------

export async function exchangeAuthorizationCode({
  tokenEndpoint,
  clientId,
  clientSecret = null,
  code,
  redirectUri,
  codeVerifier,
  fetchImpl = globalThis.fetch,
}) {
  if (!tokenEndpoint || !clientId || !code || !redirectUri || !codeVerifier) {
    throw new EnterpriseAuthError(
      'INVALID_TOKEN_REQUEST',
      'tokenEndpoint, clientId, code, redirectUri, and codeVerifier are required',
    );
  }
  const form = new URLSearchParams({
    grant_type: 'authorization_code',
    code,
    redirect_uri: redirectUri,
    client_id: clientId,
    code_verifier: codeVerifier,
  });
  if (clientSecret) {
    form.set('client_secret', clientSecret);
  }

  const res = await fetchImpl(tokenEndpoint, {
    method: 'POST',
    headers: {
      'content-type': 'application/x-www-form-urlencoded',
      accept: 'application/json',
    },
    body: form.toString(),
  });
  const bodyText = await res.text();
  let data;
  try {
    data = JSON.parse(bodyText);
  } catch {
    data = { error: 'invalid_response', raw: bodyText };
  }
  if (!res.ok) {
    throw new EnterpriseAuthError(
      'TOKEN_EXCHANGE_FAILED',
      `Token exchange failed (${res.status}): ${data.error_description || data.error || 'unknown error'}`,
      { status: res.status, error: data.error },
    );
  }
  return data;
}

export async function fetchOidcUserInfo({ userinfoEndpoint, accessToken, fetchImpl = globalThis.fetch }) {
  if (!userinfoEndpoint || !accessToken) {
    throw new EnterpriseAuthError('INVALID_USERINFO_REQUEST', 'userinfoEndpoint and accessToken are required');
  }
  const res = await fetchImpl(userinfoEndpoint, {
    method: 'GET',
    headers: {
      authorization: `Bearer ${accessToken}`,
      accept: 'application/json',
    },
  });
  if (!res.ok) {
    throw new EnterpriseAuthError(
      'USERINFO_FETCH_FAILED',
      `OIDC userinfo request failed with HTTP ${res.status}`,
      { status: res.status },
    );
  }
  const data = await res.json();
  if (!data || typeof data !== 'object' || typeof data.sub !== 'string' || !data.sub) {
    throw new EnterpriseAuthError('USERINFO_INVALID', 'OIDC userinfo response is missing required sub claim');
  }
  return data;
}

export function createOidcClient({
  issuer,
  clientId,
  clientSecret = null,
  redirectUri,
  discovery = null,
  keyStore = null,
  allowedAlgs = ['RS256', 'ES256', 'EdDSA'],
  clockSkewSec = 30,
  roleMapping = null,
  fetchImpl = globalThis.fetch,
} = {}) {
  let cachedDiscovery = discovery;
  let activeKeyStore = keyStore;

  async function ensureDiscovered() {
    if (!cachedDiscovery) {
      cachedDiscovery = await fetchOidcDiscovery(issuer, { fetchImpl });
    }
    if (!activeKeyStore) {
      activeKeyStore = createJwksKeyStore({
        jwksUri: cachedDiscovery.jwks_uri,
        fetchImpl,
      });
    }
    return cachedDiscovery;
  }

  async function beginLogin({ scope = 'openid profile email', state = null, nonce = null, extraParams = {} } = {}) {
    const disc = await ensureDiscovered();
    const pkce = generatePkcePair();
    const finalState = state || crypto.randomBytes(16).toString('base64url');
    const finalNonce = nonce || crypto.randomBytes(16).toString('base64url');
    const authorizationUrl = buildAuthorizationUrl({
      authorizationEndpoint: disc.authorization_endpoint,
      clientId,
      redirectUri,
      scope,
      state: finalState,
      nonce: finalNonce,
      codeChallenge: pkce.codeChallenge,
      codeChallengeMethod: pkce.codeChallengeMethod,
      extraParams,
    });
    return {
      authorizationUrl,
      state: finalState,
      nonce: finalNonce,
      codeVerifier: pkce.codeVerifier,
      codeChallenge: pkce.codeChallenge,
      codeChallengeMethod: pkce.codeChallengeMethod,
    };
  }

  async function completeLogin({
    code,
    state,
    expectedState,
    codeVerifier,
    expectedNonce,
    fetchUserInfo = false,
    nowSec = null,
  }) {
    if (expectedState !== undefined && !timingSafeStringEqual(String(state || ''), String(expectedState))) {
      throw new EnterpriseAuthError('INVALID_STATE', 'OAuth 2.0 state parameter mismatch');
    }
    const disc = await ensureDiscovered();
    const tokenResponse = await exchangeAuthorizationCode({
      tokenEndpoint: disc.token_endpoint,
      clientId,
      clientSecret,
      code,
      redirectUri,
      codeVerifier,
      fetchImpl,
    });

    if (!tokenResponse.id_token) {
      throw new EnterpriseAuthError('MISSING_ID_TOKEN', 'OIDC token response did not include id_token');
    }

    const verifiedIdToken = await verifyJwt(tokenResponse.id_token, {
      keyStore: activeKeyStore,
      issuer: disc.issuer,
      audience: clientId,
      nonce: expectedNonce,
      clockSkewSec,
      nowSec,
      allowedAlgs,
      roleMapping,
    });

    let verifiedAccessToken = null;
    if (tokenResponse.access_token && tokenResponse.access_token.split('.').length === 3) {
      verifiedAccessToken = await verifyJwt(tokenResponse.access_token, {
        keyStore: activeKeyStore,
        issuer: disc.issuer,
        audience: null,
        clockSkewSec,
        nowSec,
        allowedAlgs,
        roleMapping,
      });
    }

    let userInfo = null;
    if (fetchUserInfo && disc.userinfo_endpoint && tokenResponse.access_token) {
      userInfo = await fetchOidcUserInfo({
        userinfoEndpoint: disc.userinfo_endpoint,
        accessToken: tokenResponse.access_token,
        fetchImpl,
      });
      if (userInfo.sub !== verifiedIdToken.payload.sub) {
        throw new EnterpriseAuthError(
          'USERINFO_SUB_MISMATCH',
          'OIDC userinfo sub does not match verified id_token sub',
        );
      }
    }

    return {
      tokenResponse,
      idToken: verifiedIdToken,
      accessToken: verifiedAccessToken,
      userInfo,
      identity: verifiedIdToken.identity,
    };
  }

  async function verifyAccessToken(token, { audience = clientId, nowSec = null } = {}) {
    const disc = await ensureDiscovered();
    return verifyJwt(token, {
      keyStore: activeKeyStore,
      issuer: disc.issuer,
      audience,
      clockSkewSec,
      nowSec,
      allowedAlgs,
      roleMapping,
    });
  }

  return {
    discover: ensureDiscovered,
    beginLogin,
    completeLogin,
    verifyAccessToken,
    getKeyStore: () => activeKeyStore,
  };
}

// ---------------------------------------------------------------------------
// Minimal RFC 5280 Self-Signed X.509 v3 Certificate Generator (pure node:crypto)
// ---------------------------------------------------------------------------

function derLength(len) {
  if (len < 0x80) return Buffer.from([len]);
  const bytes = [];
  let n = len;
  while (n > 0) {
    bytes.unshift(n & 0xff);
    n >>>= 8;
  }
  return Buffer.from([0x80 | bytes.length, ...bytes]);
}

function derTag(tag, content) {
  const buf = Buffer.isBuffer(content) ? content : Buffer.concat(content);
  return Buffer.concat([Buffer.from([tag]), derLength(buf.length), buf]);
}

function derSequence(items) {
  return derTag(0x30, items);
}

function derSet(items) {
  return derTag(0x31, items);
}

function derInteger(bufOrNum) {
  let bytes;
  if (typeof bufOrNum === 'number') {
    if (bufOrNum === 0) {
      bytes = Buffer.from([0]);
    } else {
      const arr = [];
      let n = bufOrNum;
      while (n > 0) {
        arr.unshift(n & 0xff);
        n = Math.floor(n / 256);
      }
      bytes = Buffer.from(arr);
    }
  } else {
    bytes = Buffer.from(bufOrNum);
  }
  while (bytes.length > 1 && bytes[0] === 0x00) {
    bytes = bytes.subarray(1);
  }
  if (bytes[0] & 0x80) {
    bytes = Buffer.concat([Buffer.from([0x00]), bytes]);
  }
  return derTag(0x02, bytes);
}

function derOid(oidStr) {
  const parts = oidStr.split('.').map(Number);
  const out = [parts[0] * 40 + parts[1]];
  for (let i = 2; i < parts.length; i += 1) {
    let val = parts[i];
    const enc = [val & 0x7f];
    val >>>= 7;
    while (val > 0) {
      enc.unshift((val & 0x7f) | 0x80);
      val >>>= 7;
    }
    out.push(...enc);
  }
  return derTag(0x06, Buffer.from(out));
}

function derBitString(buf) {
  return derTag(0x03, Buffer.concat([Buffer.from([0x00]), buf]));
}

function derTime(date) {
  const pad = (n) => String(n).padStart(2, '0');
  const year = date.getUTCFullYear();
  const rest =
    pad(date.getUTCMonth() + 1) +
    pad(date.getUTCDate()) +
    pad(date.getUTCHours()) +
    pad(date.getUTCMinutes()) +
    pad(date.getUTCSeconds()) +
    'Z';
  if (year >= 1950 && year <= 2049) {
    return derTag(0x17, Buffer.from(String(year % 100).padStart(2, '0') + rest, 'ascii'));
  }
  return derTag(0x18, Buffer.from(String(year).padStart(4, '0') + rest, 'ascii'));
}

function derName(cn, org = 'Space Data Network') {
  const attrs = [
    derSet([derSequence([derOid('2.5.4.10'), derTag(0x0c, Buffer.from(org, 'utf8'))])]),
    derSet([derSequence([derOid('2.5.4.3'), derTag(0x0c, Buffer.from(cn, 'utf8'))])]),
  ];
  return derSequence(attrs);
}

/**
 * Generates an RFC 5280 self-signed X.509 v3 certificate in PEM format from an in-memory
 * RSA or EC keypair, verified natively by Node's crypto.X509Certificate.
 */
export function createSelfSignedX509Certificate({
  publicKey,
  privateKey,
  commonName = 'sdn-idp.local',
  organization = 'Space Data Network Test IdP',
  notBefore = new Date(Date.now() - 60_000),
  notAfter = new Date(Date.now() + 86_400_000),
}) {
  const pubObj = publicKey instanceof crypto.KeyObject ? publicKey : crypto.createPublicKey(publicKey);
  const privObj = privateKey instanceof crypto.KeyObject ? privateKey : crypto.createPrivateKey(privateKey);

  let algId;
  if (privObj.asymmetricKeyType === 'rsa') {
    // sha256WithRSAEncryption (1.2.840.113549.1.1.11) + NULL
    algId = derSequence([derOid('1.2.840.113549.1.1.11'), Buffer.from([0x05, 0x00])]);
  } else if (privObj.asymmetricKeyType === 'ec') {
    // ecdsa-with-SHA256 (1.2.840.10045.4.3.2), parameters omitted per RFC 5758
    algId = derSequence([derOid('1.2.840.10045.4.3.2')]);
  } else {
    throw new EnterpriseAuthError('UNSUPPORTED_CERT_KEY', `Unsupported certificate key type: ${privObj.asymmetricKeyType}`);
  }

  const serialBytes = crypto.randomBytes(12);
  serialBytes[0] &= 0x7f;
  if (serialBytes[0] === 0) serialBytes[0] = 1;

  const subjectName = derName(commonName, organization);
  const spkiDer = pubObj.export({ type: 'spki', format: 'der' });

  const tbsCertificate = derSequence([
    derTag(0xa0, derInteger(2)), // v3
    derInteger(serialBytes),
    algId,
    subjectName, // issuer
    derSequence([derTime(notBefore), derTime(notAfter)]),
    subjectName, // subject
    spkiDer,
  ]);

  const signature = crypto.sign('sha256', tbsCertificate, privObj);
  const certDer = derSequence([tbsCertificate, algId, derBitString(signature)]);
  const b64 = certDer.toString('base64');
  const lines = b64.match(/.{1,64}/g) || [];
  const pem = `-----BEGIN CERTIFICATE-----\n${lines.join('\n')}\n-----END CERTIFICATE-----\n`;

  // Sanity-check using Node's native OpenSSL X.509 parser.
  const x509 = new crypto.X509Certificate(pem);
  return {
    pem,
    der: certDer,
    base64: b64,
    fingerprint256: x509.fingerprint256,
    x509,
  };
}

// ---------------------------------------------------------------------------
// Strict Zero-Dependency XML Parser + W3C Exclusive C14N (xml-exc-c14n#)
// ---------------------------------------------------------------------------

function escapeXmlText(str) {
  return String(str)
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/\r/g, '&#xD;');
}

function escapeXmlAttr(str) {
  return String(str)
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/"/g, '&quot;')
    .replace(/\t/g, '&#x9;')
    .replace(/\n/g, '&#xA;')
    .replace(/\r/g, '&#xD;');
}

function unescapeXml(str) {
  return str.replace(/&(#x[0-9a-fA-F]+|#[0-9]+|amp|lt|gt|quot|apos);/g, (_, ent) => {
    if (ent === 'amp') return '&';
    if (ent === 'lt') return '<';
    if (ent === 'gt') return '>';
    if (ent === 'quot') return '"';
    if (ent === 'apos') return "'";
    if (ent.startsWith('#x')) return String.fromCodePoint(parseInt(ent.slice(2), 16));
    if (ent.startsWith('#')) return String.fromCodePoint(parseInt(ent.slice(1), 10));
    return `&${ent};`;
  });
}

function splitQName(qname) {
  const idx = qname.indexOf(':');
  if (idx < 0) return { prefix: '', localName: qname };
  return { prefix: qname.slice(0, idx), localName: qname.slice(idx + 1) };
}

export function parseXml(xmlInput) {
  if (typeof xmlInput !== 'string' || !xmlInput.trim()) {
    throw new EnterpriseAuthError('INVALID_XML', 'XML input must be a non-empty string');
  }
  const xml = xmlInput.replace(/\r\n?/g, '\n');

  // Strict XXE / entity-expansion prevention: reject DOCTYPE and ENTITY declarations outright.
  if (/<!\s*(DOCTYPE|ENTITY)\b/i.test(xml)) {
    throw new EnterpriseAuthError('XML_DOCTYPE_FORBIDDEN', 'XML DOCTYPE/ENTITY declarations are strictly forbidden');
  }

  let i = 0;
  const len = xml.length;
  const stack = [];
  let root = null;

  const skipWs = () => {
    while (i < len && /\s/.test(xml[i])) i += 1;
  };

  const readName = () => {
    const start = i;
    while (i < len && /[A-Za-z0-9_.:-]/.test(xml[i])) i += 1;
    if (i === start) {
      throw new EnterpriseAuthError('INVALID_XML', `Expected XML name at offset ${i}`);
    }
    return xml.slice(start, i);
  };

  while (i < len) {
    if (xml[i] === '<') {
      if (xml.startsWith('<?', i)) {
        const end = xml.indexOf('?>', i + 2);
        if (end < 0) throw new EnterpriseAuthError('INVALID_XML', 'Unterminated XML processing instruction');
        i = end + 2;
        continue;
      }
      if (xml.startsWith('<!--', i)) {
        const end = xml.indexOf('-->', i + 4);
        if (end < 0) throw new EnterpriseAuthError('INVALID_XML', 'Unterminated XML comment');
        i = end + 3;
        continue;
      }
      if (xml.startsWith('<![CDATA[', i)) {
        const end = xml.indexOf(']]>', i + 9);
        if (end < 0) throw new EnterpriseAuthError('INVALID_XML', 'Unterminated CDATA section');
        const text = xml.slice(i + 9, end);
        if (stack.length > 0) {
          stack[stack.length - 1].children.push({ type: 'text', value: text });
        }
        i = end + 3;
        continue;
      }
      if (xml.startsWith('</', i)) {
        i += 2;
        const closeName = readName();
        skipWs();
        if (xml[i] !== '>') {
          throw new EnterpriseAuthError('INVALID_XML', `Expected ">" closing tag </${closeName}>`);
        }
        i += 1;
        const open = stack.pop();
        if (!open || open.tag !== closeName) {
          throw new EnterpriseAuthError(
            'INVALID_XML',
            `Mismatched closing tag </${closeName}> (expected </${open ? open.tag : 'EOF'}>)`,
          );
        }
        continue;
      }

      // Opening tag
      i += 1;
      const tag = readName();
      const rawAttrs = [];
      const seenAttrNames = new Set();

      while (i < len) {
        skipWs();
        if (xml.startsWith('/>', i) || xml[i] === '>') break;
        const attrName = readName();
        if (seenAttrNames.has(attrName)) {
          throw new EnterpriseAuthError('INVALID_XML', `Duplicate attribute "${attrName}" on <${tag}>`);
        }
        seenAttrNames.add(attrName);
        skipWs();
        if (xml[i] !== '=') {
          throw new EnterpriseAuthError('INVALID_XML', `Expected "=" after attribute "${attrName}"`);
        }
        i += 1;
        skipWs();
        const quote = xml[i];
        if (quote !== '"' && quote !== "'") {
          throw new EnterpriseAuthError('INVALID_XML', `Expected quoted attribute value for "${attrName}"`);
        }
        i += 1;
        const valStart = i;
        while (i < len && xml[i] !== quote) i += 1;
        if (i >= len) {
          throw new EnterpriseAuthError('INVALID_XML', `Unterminated attribute value for "${attrName}"`);
        }
        const attrValue = unescapeXml(xml.slice(valStart, i));
        i += 1;
        rawAttrs.push({ name: attrName, value: attrValue });
      }

      let selfClosing = false;
      if (xml.startsWith('/>', i)) {
        selfClosing = true;
        i += 2;
      } else if (xml[i] === '>') {
        i += 1;
      } else {
        throw new EnterpriseAuthError('INVALID_XML', `Unterminated start tag <${tag}>`);
      }

      const parent = stack.length > 0 ? stack[stack.length - 1] : null;
      const nsScope = new Map(parent ? parent.nsScope : []);
      const attrs = [];

      for (const a of rawAttrs) {
        if (a.name === 'xmlns') {
          nsScope.set('', a.value);
        } else if (a.name.startsWith('xmlns:')) {
          nsScope.set(a.name.slice(6), a.value);
        } else {
          attrs.push(a);
        }
      }

      const { prefix, localName } = splitQName(tag);
      const namespaceURI = nsScope.get(prefix) || '';
      const resolvedAttrs = attrs.map((a) => {
        const q = splitQName(a.name);
        return {
          name: a.name,
          prefix: q.prefix,
          localName: q.localName,
          namespaceURI: q.prefix ? (nsScope.get(q.prefix) || '') : '',
          value: a.value,
        };
      });

      const node = {
        type: 'element',
        tag,
        prefix,
        localName,
        namespaceURI,
        attrs: resolvedAttrs,
        nsScope,
        children: [],
      };

      if (parent) {
        parent.children.push(node);
      } else {
        if (root) {
          throw new EnterpriseAuthError('INVALID_XML', 'XML document must have a single root element');
        }
        root = node;
      }

      if (!selfClosing) {
        stack.push(node);
      }
    } else {
      const nextTag = xml.indexOf('<', i);
      const rawText = nextTag < 0 ? xml.slice(i) : xml.slice(i, nextTag);
      i = nextTag < 0 ? len : nextTag;
      if (stack.length > 0) {
        stack[stack.length - 1].children.push({ type: 'text', value: unescapeXml(rawText) });
      } else if (rawText.trim()) {
        throw new EnterpriseAuthError('INVALID_XML', 'Unexpected non-whitespace text outside root element');
      }
    }
  }

  if (stack.length > 0 || !root) {
    throw new EnterpriseAuthError('INVALID_XML', 'Malformed or incomplete XML document');
  }
  return root;
}

/**
 * W3C Exclusive XML Canonicalization 1.0 (http://www.w3.org/2001/10/xml-exc-c14n#).
 */
export function canonicalizeExclusiveXml(node, { excludePredicate = null, inclusivePrefixes = [] } = {}) {
  const inclusiveSet = new Set(inclusivePrefixes);

  function renderNode(el, renderedNs) {
    if (el.type === 'text') {
      return escapeXmlText(el.value);
    }
    if (excludePredicate && excludePredicate(el)) {
      return '';
    }

    const nextRenderedNs = new Map(renderedNs);
    const visiblyUtilized = new Set();
    visiblyUtilized.add(el.prefix);
    for (const a of el.attrs) {
      if (a.prefix) visiblyUtilized.add(a.prefix);
    }
    for (const p of inclusiveSet) {
      if (el.nsScope.has(p)) visiblyUtilized.add(p);
    }

    const nsDecls = [];
    const sortedPrefixes = [...visiblyUtilized].sort((a, b) => (a < b ? -1 : a > b ? 1 : 0));
    for (const prefix of sortedPrefixes) {
      const uri = el.nsScope.get(prefix);
      if (prefix === '' && !uri && !nextRenderedNs.has('')) continue;
      if (uri === undefined) continue;
      if (nextRenderedNs.get(prefix) !== uri) {
        nsDecls.push(prefix === '' ? `xmlns="${escapeXmlAttr(uri)}"` : `xmlns:${prefix}="${escapeXmlAttr(uri)}"`);
        nextRenderedNs.set(prefix, uri);
      }
    }

    const sortedAttrs = [...el.attrs].sort((a, b) => {
      if (a.namespaceURI !== b.namespaceURI) {
        return a.namespaceURI < b.namespaceURI ? -1 : 1;
      }
      return a.localName < b.localName ? -1 : a.localName > b.localName ? 1 : 0;
    });
    const attrStrs = sortedAttrs.map((a) => `${a.name}="${escapeXmlAttr(a.value)}"`);

    const allParts = [el.tag, ...nsDecls, ...attrStrs];
    const childrenXml = el.children.map((c) => renderNode(c, nextRenderedNs)).join('');
    return `<${allParts.join(' ')}>${childrenXml}</${el.tag}>`;
  }

  return renderNode(node, new Map());
}

function getAttr(el, localName) {
  const found = el.attrs.find((a) => a.localName === localName);
  return found ? found.value : null;
}

function childElements(el, localName = null, namespaceURI = null) {
  return el.children.filter(
    (c) =>
      c.type === 'element' &&
      (localName === null || c.localName === localName) &&
      (namespaceURI === null || c.namespaceURI === namespaceURI),
  );
}

function textContent(el) {
  let out = '';
  for (const c of el.children) {
    if (c.type === 'text') out += c.value;
    else if (c.type === 'element') out += textContent(c);
  }
  return out;
}

function collectAllIds(node, counts = new Map()) {
  if (node.type !== 'element') return counts;
  const id = getAttr(node, 'ID');
  if (id) counts.set(id, (counts.get(id) || 0) + 1);
  for (const child of node.children) {
    collectAllIds(child, counts);
  }
  return counts;
}

// ---------------------------------------------------------------------------
// SAML 2.0 Web Browser SSO (AuthnRequest, Enveloped XMLDSig Sign & Verify)
// ---------------------------------------------------------------------------

export function createSamlAuthnRequest({
  issuer,
  assertionConsumerServiceUrl,
  destination,
  id = `_${crypto.randomBytes(16).toString('hex')}`,
  issueInstant = new Date().toISOString(),
  nameIdFormat = SAML2_NAMESPACES.NAMEID_EMAIL,
  relayState = null,
}) {
  if (!issuer || !assertionConsumerServiceUrl || !destination) {
    throw new EnterpriseAuthError(
      'INVALID_SAML_REQUEST',
      'issuer, assertionConsumerServiceUrl, and destination are required',
    );
  }
  const xml =
    `<samlp:AuthnRequest xmlns:samlp="${SAML2_NAMESPACES.SAMLP}" xmlns:saml="${SAML2_NAMESPACES.SAML}" ` +
    `ID="${escapeXmlAttr(id)}" Version="2.0" IssueInstant="${escapeXmlAttr(issueInstant)}" ` +
    `Destination="${escapeXmlAttr(destination)}" ProtocolBinding="${SAML2_NAMESPACES.BINDING_HTTP_POST}" ` +
    `AssertionConsumerServiceURL="${escapeXmlAttr(assertionConsumerServiceUrl)}">` +
    `<saml:Issuer>${escapeXmlText(issuer)}</saml:Issuer>` +
    `<samlp:NameIDPolicy Format="${escapeXmlAttr(nameIdFormat)}" AllowCreate="true"/>` +
    `</samlp:AuthnRequest>`;

  // SAML 2.0 Bindings §3.4.4.1 HTTP-Redirect: raw DEFLATE (RFC 1951) + Base64 + URL-encode.
  const deflated = zlib.deflateRawSync(Buffer.from(xml, 'utf8'));
  const samlRequest = deflated.toString('base64');
  const redirectUrl = new URL(destination);
  redirectUrl.searchParams.set('SAMLRequest', samlRequest);
  if (relayState) {
    redirectUrl.searchParams.set('RelayState', relayState);
  }

  return {
    id,
    issueInstant,
    xml,
    samlRequest,
    redirectUrl: redirectUrl.toString(),
  };
}

export function decodeSamlRedirectRequest(samlRequestBase64) {
  if (typeof samlRequestBase64 !== 'string' || !samlRequestBase64) {
    throw new EnterpriseAuthError('INVALID_SAML_REQUEST', 'SAMLRequest parameter is required');
  }
  const raw = Buffer.from(samlRequestBase64, 'base64');
  const xml = zlib.inflateRawSync(raw).toString('utf8');
  const root = parseXml(xml);
  if (root.localName !== 'AuthnRequest' || root.namespaceURI !== SAML2_NAMESPACES.SAMLP) {
    throw new EnterpriseAuthError('INVALID_SAML_REQUEST', 'Decoded XML is not a SAML 2.0 AuthnRequest');
  }
  const issuerEl = childElements(root, 'Issuer', SAML2_NAMESPACES.SAML)[0];
  return {
    xml,
    id: getAttr(root, 'ID'),
    issueInstant: getAttr(root, 'IssueInstant'),
    destination: getAttr(root, 'Destination'),
    assertionConsumerServiceUrl: getAttr(root, 'AssertionConsumerServiceURL'),
    issuer: issuerEl ? textContent(issuerEl).trim() : null,
  };
}

export function signSamlResponse({
  idpIssuer,
  idpPrivateKey,
  idpCertificate,
  audience,
  recipient,
  inResponseTo = null,
  nameId,
  nameIdFormat = SAML2_NAMESPACES.NAMEID_EMAIL,
  attributes = {},
  responseId = `_${crypto.randomBytes(16).toString('hex')}`,
  assertionId = `_${crypto.randomBytes(16).toString('hex')}`,
  issueInstant = new Date().toISOString(),
  notBefore = new Date(Date.now() - 5_000).toISOString(),
  notOnOrAfter = new Date(Date.now() + 300_000).toISOString(),
}) {
  const privObj = idpPrivateKey instanceof crypto.KeyObject ? idpPrivateKey : crypto.createPrivateKey(idpPrivateKey);
  const sigAlgUri =
    privObj.asymmetricKeyType === 'rsa'
      ? SAML2_NAMESPACES.SIG_RSA_SHA256
      : privObj.asymmetricKeyType === 'ec'
        ? SAML2_NAMESPACES.SIG_ECDSA_SHA256
        : null;
  if (!sigAlgUri) {
    throw new EnterpriseAuthError('UNSUPPORTED_SAML_KEY', `Unsupported SAML signing key type: ${privObj.asymmetricKeyType}`);
  }

  const certBase64 =
    typeof idpCertificate === 'string'
      ? idpCertificate.replace(/-----BEGIN CERTIFICATE-----|-----END CERTIFICATE-----|\s+/g, '')
      : idpCertificate instanceof crypto.X509Certificate
        ? idpCertificate.raw.toString('base64')
        : idpCertificate.base64;

  const attrXml = Object.entries(attributes)
    .map(([name, val]) => {
      const values = Array.isArray(val) ? val : [val];
      const valsXml = values
        .filter((v) => v !== undefined && v !== null)
        .map((v) => `<saml:AttributeValue>${escapeXmlText(String(v))}</saml:AttributeValue>`)
        .join('');
      return `<saml:Attribute Name="${escapeXmlAttr(name)}">${valsXml}</saml:Attribute>`;
    })
    .join('');

  const inRespAttr = inResponseTo ? ` InResponseTo="${escapeXmlAttr(inResponseTo)}"` : '';
  const unsignedAssertionXml =
    `<saml:Assertion xmlns:saml="${SAML2_NAMESPACES.SAML}" ID="${escapeXmlAttr(assertionId)}" ` +
    `IssueInstant="${escapeXmlAttr(issueInstant)}" Version="2.0">` +
    `<saml:Issuer>${escapeXmlText(idpIssuer)}</saml:Issuer>` +
    `<saml:Subject>` +
    `<saml:NameID Format="${escapeXmlAttr(nameIdFormat)}">${escapeXmlText(nameId)}</saml:NameID>` +
    `<saml:SubjectConfirmation Method="${SAML2_NAMESPACES.CM_BEARER}">` +
    `<saml:SubjectConfirmationData${inRespAttr} NotOnOrAfter="${escapeXmlAttr(notOnOrAfter)}" Recipient="${escapeXmlAttr(recipient)}"/>` +
    `</saml:SubjectConfirmation>` +
    `</saml:Subject>` +
    `<saml:Conditions NotBefore="${escapeXmlAttr(notBefore)}" NotOnOrAfter="${escapeXmlAttr(notOnOrAfter)}">` +
    `<saml:AudienceRestriction><saml:Audience>${escapeXmlText(audience)}</saml:Audience></saml:AudienceRestriction>` +
    `</saml:Conditions>` +
    `<saml:AuthnStatement AuthnInstant="${escapeXmlAttr(issueInstant)}" SessionIndex="${escapeXmlAttr(assertionId)}">` +
    `<saml:AuthnContext><saml:AuthnContextClassRef>${SAML2_NAMESPACES.AUTHN_PASSWORD_PROTECTED}</saml:AuthnContextClassRef></saml:AuthnContext>` +
    `</saml:AuthnStatement>` +
    `<saml:AttributeStatement>${attrXml}</saml:AttributeStatement>` +
    `</saml:Assertion>`;

  // 1. Canonicalize unsigned <saml:Assertion> via xml-exc-c14n# and compute SHA-256 DigestValue.
  const assertionNode = parseXml(unsignedAssertionXml);
  const canonicalAssertion = canonicalizeExclusiveXml(assertionNode);
  const digestValue = crypto.createHash('sha256').update(canonicalAssertion, 'utf8').digest('base64');

  // 2. Construct <ds:SignedInfo> and canonicalize via xml-exc-c14n#.
  const signedInfoXml =
    `<ds:SignedInfo xmlns:ds="${SAML2_NAMESPACES.DS}">` +
    `<ds:CanonicalizationMethod Algorithm="${SAML2_NAMESPACES.EXC_C14N}"/>` +
    `<ds:SignatureMethod Algorithm="${sigAlgUri}"/>` +
    `<ds:Reference URI="#${escapeXmlAttr(assertionId)}">` +
    `<ds:Transforms>` +
    `<ds:Transform Algorithm="${SAML2_NAMESPACES.ENVELOPED_SIG}"/>` +
    `<ds:Transform Algorithm="${SAML2_NAMESPACES.EXC_C14N}"/>` +
    `</ds:Transforms>` +
    `<ds:DigestMethod Algorithm="${SAML2_NAMESPACES.DIGEST_SHA256}"/>` +
    `<ds:DigestValue>${digestValue}</ds:DigestValue>` +
    `</ds:Reference>` +
    `</ds:SignedInfo>`;

  const signedInfoNode = parseXml(signedInfoXml);
  const canonicalSignedInfo = canonicalizeExclusiveXml(signedInfoNode);
  const signTarget = privObj.asymmetricKeyType === 'ec' ? { key: privObj, dsaEncoding: 'ieee-p1363' } : privObj;
  const sigValue = crypto.sign('sha256', Buffer.from(canonicalSignedInfo, 'utf8'), signTarget).toString('base64');

  // 3. Embed enveloped <ds:Signature> inside <saml:Assertion> right after <saml:Issuer>.
  const signatureXml =
    `<ds:Signature xmlns:ds="${SAML2_NAMESPACES.DS}">` +
    signedInfoXml.replace(` xmlns:ds="${SAML2_NAMESPACES.DS}"`, '') +
    `<ds:SignatureValue>${sigValue}</ds:SignatureValue>` +
    `<ds:KeyInfo><ds:X509Data><ds:X509Certificate>${certBase64}</ds:X509Certificate></ds:X509Data></ds:KeyInfo>` +
    `</ds:Signature>`;

  const issuerClose = '</saml:Issuer>';
  const issuerCloseIdx = unsignedAssertionXml.indexOf(issuerClose);
  const signedAssertionXml =
    unsignedAssertionXml.slice(0, issuerCloseIdx + issuerClose.length) +
    signatureXml +
    unsignedAssertionXml.slice(issuerCloseIdx + issuerClose.length);

  const responseXml =
    `<samlp:Response xmlns:samlp="${SAML2_NAMESPACES.SAMLP}" xmlns:saml="${SAML2_NAMESPACES.SAML}" ` +
    `ID="${escapeXmlAttr(responseId)}"${inRespAttr} Version="2.0" IssueInstant="${escapeXmlAttr(issueInstant)}" ` +
    `Destination="${escapeXmlAttr(recipient)}">` +
    `<saml:Issuer>${escapeXmlText(idpIssuer)}</saml:Issuer>` +
    `<samlp:Status><samlp:StatusCode Value="${SAML2_NAMESPACES.STATUS_SUCCESS}"/></samlp:Status>` +
    signedAssertionXml +
    `</samlp:Response>`;

  return {
    xml: responseXml,
    samlResponseBase64: Buffer.from(responseXml, 'utf8').toString('base64'),
    responseId,
    assertionId,
    digestValue,
  };
}

export function createSamlServiceProvider({
  entityId,
  acsUrl,
  idpIssuer,
  idpCertificate,
  clockSkewSec = 30,
  roleMapping = null,
  replayCacheTtlMs = 3_600_000,
  now = () => Date.now(),
}) {
  if (!entityId || !acsUrl || !idpIssuer || !idpCertificate) {
    throw new EnterpriseAuthError(
      'INVALID_SAML_SP_CONFIG',
      'entityId, acsUrl, idpIssuer, and idpCertificate are required',
    );
  }
  const trustedX509 =
    idpCertificate instanceof crypto.X509Certificate
      ? idpCertificate
      : new crypto.X509Certificate(idpCertificate);
  const trustedPublicKey = trustedX509.publicKey;
  const trustedFingerprint = trustedX509.fingerprint256;

  // Anti-replay cache: assertionId -> expiresAtMs
  const replayCache = new Map();

  function pruneReplayCache(nowMs) {
    for (const [id, expMs] of replayCache.entries()) {
      if (expMs <= nowMs) replayCache.delete(id);
    }
  }

  function createAuthnRequest({ destination, relayState = null, nameIdFormat = SAML2_NAMESPACES.NAMEID_EMAIL }) {
    return createSamlAuthnRequest({
      issuer: entityId,
      assertionConsumerServiceUrl: acsUrl,
      destination,
      relayState,
      nameIdFormat,
    });
  }

  function verifySamlResponse(samlResponseInput, { expectedInResponseTo = null, nowMs = now() } = {}) {
    pruneReplayCache(nowMs);

    if (typeof samlResponseInput !== 'string' || !samlResponseInput.trim()) {
      throw new EnterpriseAuthError('INVALID_SAML_RESPONSE', 'SAMLResponse must be a non-empty string');
    }
    const trimmed = samlResponseInput.trim();
    const xml = trimmed.startsWith('<') ? trimmed : Buffer.from(trimmed, 'base64').toString('utf8');
    const root = parseXml(xml);

    if (root.localName !== 'Response' || root.namespaceURI !== SAML2_NAMESPACES.SAMLP) {
      throw new EnterpriseAuthError('INVALID_SAML_RESPONSE', 'Root XML element is not a SAML 2.0 Response');
    }

    const responseId = getAttr(root, 'ID');
    const destination = getAttr(root, 'Destination');
    const responseInResponseTo = getAttr(root, 'InResponseTo');

    if (destination && destination !== acsUrl) {
      throw new EnterpriseAuthError(
        'SAML_DESTINATION_MISMATCH',
        `SAML Response Destination "${destination}" does not match ACS URL "${acsUrl}"`,
      );
    }
    if (expectedInResponseTo && responseInResponseTo !== expectedInResponseTo) {
      throw new EnterpriseAuthError(
        'SAML_IN_RESPONSE_TO_MISMATCH',
        `SAML Response InResponseTo "${responseInResponseTo}" does not match expected "${expectedInResponseTo}"`,
      );
    }

    const statusEl = childElements(root, 'Status', SAML2_NAMESPACES.SAMLP)[0];
    const statusCodeEl = statusEl ? childElements(statusEl, 'StatusCode', SAML2_NAMESPACES.SAMLP)[0] : null;
    const statusValue = statusCodeEl ? getAttr(statusCodeEl, 'Value') : null;
    if (statusValue !== SAML2_NAMESPACES.STATUS_SUCCESS) {
      throw new EnterpriseAuthError('SAML_STATUS_FAILED', `SAML status is not Success: ${statusValue}`);
    }

    // XSW protection: require exactly ONE direct child <saml:Assertion>.
    const assertions = childElements(root, 'Assertion', SAML2_NAMESPACES.SAML);
    if (assertions.length !== 1) {
      throw new EnterpriseAuthError(
        'SAML_ASSERTION_COUNT_INVALID',
        `Expected exactly 1 SAML Assertion, found ${assertions.length}`,
      );
    }
    const assertion = assertions[0];
    const assertionId = getAttr(assertion, 'ID');
    if (!assertionId) {
      throw new EnterpriseAuthError('SAML_MISSING_ASSERTION_ID', 'SAML Assertion is missing required ID attribute');
    }

    // XSW protection: ensure assertionId is globally unique in the XML document.
    const allIds = collectAllIds(root);
    if ((allIds.get(assertionId) || 0) !== 1) {
      throw new EnterpriseAuthError('SAML_DUPLICATE_ID', `Duplicate XML ID "${assertionId}" detected`);
    }

    // Enforce trusted IdP X.509 certificate validity window.
    const certValidFrom = Date.parse(trustedX509.validFrom);
    const certValidTo = Date.parse(trustedX509.validTo);
    if (nowMs < certValidFrom || nowMs > certValidTo) {
      throw new EnterpriseAuthError('SAML_IDP_CERT_EXPIRED', 'Trusted IdP X.509 certificate is outside its validity period');
    }

    // Verify enveloped XML Digital Signature directly on <saml:Assertion>.
    const sigEls = childElements(assertion, 'Signature', SAML2_NAMESPACES.DS);
    if (sigEls.length !== 1) {
      throw new EnterpriseAuthError('SAML_MISSING_SIGNATURE', 'SAML Assertion must contain exactly 1 ds:Signature');
    }
    const sigEl = sigEls[0];

    // If KeyInfo embeds an X509Certificate, verify it matches the pinned trusted IdP cert.
    const keyInfoEl = childElements(sigEl, 'KeyInfo', SAML2_NAMESPACES.DS)[0];
    if (keyInfoEl) {
      const x509DataEl = childElements(keyInfoEl, 'X509Data', SAML2_NAMESPACES.DS)[0];
      const embeddedCertEl = x509DataEl ? childElements(x509DataEl, 'X509Certificate', SAML2_NAMESPACES.DS)[0] : null;
      if (embeddedCertEl) {
        const embeddedB64 = textContent(embeddedCertEl).replace(/\s+/g, '');
        const embeddedPem = `-----BEGIN CERTIFICATE-----\n${(embeddedB64.match(/.{1,64}/g) || []).join('\n')}\n-----END CERTIFICATE-----\n`;
        const embeddedX509 = new crypto.X509Certificate(embeddedPem);
        if (embeddedX509.fingerprint256 !== trustedFingerprint) {
          throw new EnterpriseAuthError(
            'SAML_UNTRUSTED_CERT',
            'Embedded X.509 certificate does not match trusted IdP certificate',
          );
        }
      }
    }

    const signedInfoEl = childElements(sigEl, 'SignedInfo', SAML2_NAMESPACES.DS)[0];
    const sigValueEl = childElements(sigEl, 'SignatureValue', SAML2_NAMESPACES.DS)[0];
    if (!signedInfoEl || !sigValueEl) {
      throw new EnterpriseAuthError('SAML_MALFORMED_SIGNATURE', 'ds:Signature is missing SignedInfo or SignatureValue');
    }

    const c14nEl = childElements(signedInfoEl, 'CanonicalizationMethod', SAML2_NAMESPACES.DS)[0];
    const sigMethodEl = childElements(signedInfoEl, 'SignatureMethod', SAML2_NAMESPACES.DS)[0];
    const refEls = childElements(signedInfoEl, 'Reference', SAML2_NAMESPACES.DS);

    if (!c14nEl || getAttr(c14nEl, 'Algorithm') !== SAML2_NAMESPACES.EXC_C14N) {
      throw new EnterpriseAuthError('SAML_UNSUPPORTED_C14N', 'SAML signature must use xml-exc-c14n# canonicalization');
    }

    const sigMethodAlg = sigMethodEl ? getAttr(sigMethodEl, 'Algorithm') : null;
    if (sigMethodAlg !== SAML2_NAMESPACES.SIG_RSA_SHA256 && sigMethodAlg !== SAML2_NAMESPACES.SIG_ECDSA_SHA256) {
      throw new EnterpriseAuthError(
        'SAML_UNSUPPORTED_SIG_ALG',
        `Unsupported SAML SignatureMethod: ${sigMethodAlg}`,
      );
    }

    if (refEls.length !== 1) {
      throw new EnterpriseAuthError('SAML_INVALID_REFERENCE', 'SignedInfo must contain exactly one Reference');
    }
    const refEl = refEls[0];
    if (getAttr(refEl, 'URI') !== `#${assertionId}`) {
      throw new EnterpriseAuthError(
        'SAML_REFERENCE_MISMATCH',
        `SignedInfo Reference URI "${getAttr(refEl, 'URI')}" does not target assertion "#${assertionId}"`,
      );
    }

    const transformsEl = childElements(refEl, 'Transforms', SAML2_NAMESPACES.DS)[0];
    const transformAlgs = transformsEl
      ? childElements(transformsEl, 'Transform', SAML2_NAMESPACES.DS).map((t) => getAttr(t, 'Algorithm'))
      : [];
    if (!transformAlgs.includes(SAML2_NAMESPACES.ENVELOPED_SIG) || !transformAlgs.includes(SAML2_NAMESPACES.EXC_C14N)) {
      throw new EnterpriseAuthError(
        'SAML_INVALID_TRANSFORMS',
        'SAML Reference must declare enveloped-signature and xml-exc-c14n# transforms',
      );
    }

    const digestMethodEl = childElements(refEl, 'DigestMethod', SAML2_NAMESPACES.DS)[0];
    const digestValueEl = childElements(refEl, 'DigestValue', SAML2_NAMESPACES.DS)[0];
    if (!digestMethodEl || getAttr(digestMethodEl, 'Algorithm') !== SAML2_NAMESPACES.DIGEST_SHA256 || !digestValueEl) {
      throw new EnterpriseAuthError('SAML_UNSUPPORTED_DIGEST', 'SAML Reference must use SHA-256 DigestMethod');
    }

    // 1. Recompute SHA-256 DigestValue over canonicalized <saml:Assertion> excluding enveloped <ds:Signature>.
    const canonicalAssertion = canonicalizeExclusiveXml(assertion, {
      excludePredicate: (el) => el === sigEl,
    });
    const computedDigest = crypto.createHash('sha256').update(canonicalAssertion, 'utf8').digest('base64');
    const declaredDigest = textContent(digestValueEl).replace(/\s+/g, '');
    if (!timingSafeStringEqual(computedDigest, declaredDigest)) {
      throw new EnterpriseAuthError('SAML_DIGEST_MISMATCH', 'SAML Assertion SHA-256 digest mismatch (tampered XML)');
    }

    // 2. Cryptographically verify SignatureValue over canonicalized <ds:SignedInfo> against trusted IdP cert.
    const canonicalSignedInfo = canonicalizeExclusiveXml(signedInfoEl);
    const sigBytes = Buffer.from(textContent(sigValueEl).replace(/\s+/g, ''), 'base64');
    const verifyTarget =
      sigMethodAlg === SAML2_NAMESPACES.SIG_ECDSA_SHA256
        ? { key: trustedPublicKey, dsaEncoding: 'ieee-p1363' }
        : trustedPublicKey;
    const sigOk = crypto.verify('sha256', Buffer.from(canonicalSignedInfo, 'utf8'), verifyTarget, sigBytes);
    if (!sigOk) {
      throw new EnterpriseAuthError('SAML_SIGNATURE_INVALID', 'SAML XML Digital Signature verification failed');
    }

    // 3. Validate Issuer, Conditions (NotBefore, NotOnOrAfter, AudienceRestriction), SubjectConfirmationData.
    const assertionIssuerEl = childElements(assertion, 'Issuer', SAML2_NAMESPACES.SAML)[0];
    const assertionIssuer = assertionIssuerEl ? textContent(assertionIssuerEl).trim() : null;
    if (assertionIssuer !== idpIssuer) {
      throw new EnterpriseAuthError(
        'SAML_ISSUER_MISMATCH',
        `SAML Assertion Issuer "${assertionIssuer}" does not match trusted IdP "${idpIssuer}"`,
      );
    }

    const conditionsEl = childElements(assertion, 'Conditions', SAML2_NAMESPACES.SAML)[0];
    if (!conditionsEl) {
      throw new EnterpriseAuthError('SAML_MISSING_CONDITIONS', 'SAML Assertion is missing required Conditions');
    }
    const skewMs = clockSkewSec * 1000;
    const notBeforeStr = getAttr(conditionsEl, 'NotBefore');
    const notOnOrAfterStr = getAttr(conditionsEl, 'NotOnOrAfter');
    if (!notBeforeStr || !notOnOrAfterStr) {
      throw new EnterpriseAuthError('SAML_MISSING_VALIDITY', 'SAML Conditions must specify NotBefore and NotOnOrAfter');
    }
    const notBeforeMs = Date.parse(notBeforeStr);
    const notOnOrAfterMs = Date.parse(notOnOrAfterStr);
    if (!Number.isFinite(notBeforeMs) || !Number.isFinite(notOnOrAfterMs)) {
      throw new EnterpriseAuthError('SAML_INVALID_TIMESTAMPS', 'Invalid SAML Conditions timestamps');
    }
    if (nowMs + skewMs < notBeforeMs) {
      throw new EnterpriseAuthError('SAML_NOT_YET_VALID', 'SAML Assertion is not yet valid (NotBefore)');
    }
    if (nowMs - skewMs >= notOnOrAfterMs) {
      throw new EnterpriseAuthError('SAML_EXPIRED', 'SAML Assertion has expired (NotOnOrAfter)');
    }

    const audRestrictions = childElements(conditionsEl, 'AudienceRestriction', SAML2_NAMESPACES.SAML);
    const audiences = audRestrictions.flatMap((ar) =>
      childElements(ar, 'Audience', SAML2_NAMESPACES.SAML).map((a) => textContent(a).trim()),
    );
    if (!audiences.includes(entityId)) {
      throw new EnterpriseAuthError(
        'SAML_AUDIENCE_MISMATCH',
        `SAML AudienceRestriction "${audiences.join(',')}" does not include SP entityId "${entityId}"`,
      );
    }

    const subjectEl = childElements(assertion, 'Subject', SAML2_NAMESPACES.SAML)[0];
    const nameIdEl = subjectEl ? childElements(subjectEl, 'NameID', SAML2_NAMESPACES.SAML)[0] : null;
    const nameId = nameIdEl ? textContent(nameIdEl).trim() : null;
    if (!nameId) {
      throw new EnterpriseAuthError('SAML_MISSING_NAMEID', 'SAML Assertion Subject is missing NameID');
    }

    const subjConfEl = childElements(subjectEl, 'SubjectConfirmation', SAML2_NAMESPACES.SAML)[0];
    const subjConfDataEl = subjConfEl
      ? childElements(subjConfEl, 'SubjectConfirmationData', SAML2_NAMESPACES.SAML)[0]
      : null;
    if (subjConfDataEl) {
      const confRecipient = getAttr(subjConfDataEl, 'Recipient');
      if (confRecipient && confRecipient !== acsUrl) {
        throw new EnterpriseAuthError('SAML_RECIPIENT_MISMATCH', 'SubjectConfirmationData Recipient mismatch');
      }
      const confNotOnOrAfter = getAttr(subjConfDataEl, 'NotOnOrAfter');
      if (confNotOnOrAfter && nowMs - skewMs >= Date.parse(confNotOnOrAfter)) {
        throw new EnterpriseAuthError('SAML_EXPIRED', 'SubjectConfirmationData NotOnOrAfter has expired');
      }
      const confInResponseTo = getAttr(subjConfDataEl, 'InResponseTo');
      if (expectedInResponseTo && confInResponseTo !== expectedInResponseTo) {
        throw new EnterpriseAuthError(
          'SAML_IN_RESPONSE_TO_MISMATCH',
          'SubjectConfirmationData InResponseTo mismatch',
        );
      }
    }

    // 4. Anti-replay enforcement: reject replayed AssertionID.
    if (replayCache.has(assertionId)) {
      throw new EnterpriseAuthError(
        'SAML_ASSERTION_REPLAY',
        `SAML Assertion ID "${assertionId}" has already been consumed (replay rejected)`,
      );
    }
    replayCache.set(assertionId, Math.max(notOnOrAfterMs + skewMs, nowMs + replayCacheTtlMs));

    // 5. Extract AttributeStatement claims and map to SDN tenant RBAC roles.
    const attributes = {};
    const attrStatements = childElements(assertion, 'AttributeStatement', SAML2_NAMESPACES.SAML);
    for (const stmt of attrStatements) {
      for (const attrEl of childElements(stmt, 'Attribute', SAML2_NAMESPACES.SAML)) {
        const attrName = getAttr(attrEl, 'Name');
        if (!attrName) continue;
        const vals = childElements(attrEl, 'AttributeValue', SAML2_NAMESPACES.SAML).map((v) => textContent(v).trim());
        attributes[attrName] = vals.length === 1 ? vals[0] : vals;
      }
    }

    const identity = extractEnterpriseIdentity(
      {
        sub: nameId,
        iss: assertionIssuer,
        email: attributes.email || (nameId.includes('@') ? nameId : undefined),
        ...attributes,
        iat: Math.floor(nowMs / 1000),
        exp: Math.floor(notOnOrAfterMs / 1000),
      },
      { source: 'saml2', roleMapping },
    );

    return {
      responseId,
      assertionId,
      inResponseTo: responseInResponseTo,
      issuer: assertionIssuer,
      nameId,
      attributes,
      identity,
    };
  }

  return {
    entityId,
    acsUrl,
    idpIssuer,
    trustedFingerprint,
    createAuthnRequest,
    verifySamlResponse,
    getReplayCacheSize: () => replayCache.size,
  };
}
