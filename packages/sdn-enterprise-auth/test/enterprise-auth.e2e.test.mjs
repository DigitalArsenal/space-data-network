import assert from 'node:assert/strict';
import crypto from 'node:crypto';
import http from 'node:http';
import test from 'node:test';

import {
  EnterpriseAuthError,
  GENESIS_AUDIT_HASH,
  RBAC_PERMISSIONS,
  SAML2_NAMESPACES,
  authorizeRbac,
  base64UrlEncode,
  canonicalizeExclusiveXml,
  computeAuditEntryHash,
  createJwksKeyStore,
  createMultiTenantHost,
  createOidcClient,
  createSamlServiceProvider,
  createSelfSignedX509Certificate,
  createTenantKeyManager,
  decodeSamlRedirectRequest,
  derivePkceChallengeS256,
  exportPublicJwk,
  fetchOidcDiscovery,
  parseXml,
  signJwt,
  signSamlResponse,
  verifyAuditChain,
  verifyJwt,
  verifyPkceS256,
} from '../src/index.mjs';

// ---------------------------------------------------------------------------
// Live Loopback OIDC / OAuth 2.0 Identity Provider Harness (in-memory keys)
// ---------------------------------------------------------------------------

async function startLoopbackOidcIdp({ audience = 'sdn-console-client' } = {}) {
  const rsaKey1 = crypto.generateKeyPairSync('rsa', { modulusLength: 2048 });
  const ecKey1 = crypto.generateKeyPairSync('ec', { namedCurve: 'P-256' });
  const edKey1 = crypto.generateKeyPairSync('ed25519');

  let activeSigningKeys = new Map([
    ['rsa-k1', { alg: 'RS256', kid: 'rsa-k1', ...rsaKey1 }],
    ['ec-k1', { alg: 'ES256', kid: 'ec-k1', ...ecKey1 }],
    ['ed-k1', { alg: 'EdDSA', kid: 'ed-k1', ...edKey1 }],
  ]);

  const authCodes = new Map();
  const userInfoByAccessToken = new Map();
  let baseUrl = '';

  const server = http.createServer(async (req, res) => {
    const url = new URL(req.url || '/', baseUrl || 'http://127.0.0.1');
    const json = (status, body) => {
      const text = JSON.stringify(body);
      res.writeHead(status, {
        'content-type': 'application/json; charset=utf-8',
        'content-length': Buffer.byteLength(text),
      });
      res.end(text);
    };

    if (req.method === 'GET' && url.pathname === '/.well-known/openid-configuration') {
      return json(200, {
        issuer: baseUrl,
        authorization_endpoint: `${baseUrl}/authorize`,
        token_endpoint: `${baseUrl}/token`,
        userinfo_endpoint: `${baseUrl}/userinfo`,
        jwks_uri: `${baseUrl}/.well-known/jwks.json`,
        response_types_supported: ['code'],
        grant_types_supported: ['authorization_code'],
        code_challenge_methods_supported: ['S256'],
        id_token_signing_alg_values_supported: ['RS256', 'ES256', 'EdDSA'],
      });
    }

    if (req.method === 'GET' && url.pathname === '/.well-known/jwks.json') {
      const keys = [...activeSigningKeys.values()].map((k) =>
        exportPublicJwk(k.publicKey, { kid: k.kid, alg: k.alg, use: 'sig' }),
      );
      return json(200, { keys });
    }

    if (req.method === 'GET' && url.pathname === '/authorize') {
      const clientId = url.searchParams.get('client_id');
      const redirectUri = url.searchParams.get('redirect_uri');
      const state = url.searchParams.get('state');
      const nonce = url.searchParams.get('nonce');
      const codeChallenge = url.searchParams.get('code_challenge');
      const method = url.searchParams.get('code_challenge_method');
      const userSub = url.searchParams.get('test_sub') || 'alice@alpha.space';
      const userOrg = url.searchParams.get('test_org') || 'org-alpha';
      const userRoles = (url.searchParams.get('test_roles') || 'ORG_ADMIN').split(',');
      const userGroups = (url.searchParams.get('test_groups') || 'sdn:org-admin').split(',');
      const kid = url.searchParams.get('test_kid') || 'rsa-k1';

      if (method !== 'S256' || !codeChallenge) {
        return json(400, { error: 'invalid_request', error_description: 'PKCE S256 required' });
      }
      const code = crypto.randomBytes(16).toString('base64url');
      authCodes.set(code, {
        clientId,
        redirectUri,
        nonce,
        codeChallenge,
        userSub,
        userOrg,
        userRoles,
        userGroups,
        kid,
      });
      return json(200, { code, state, redirect_uri: redirectUri });
    }

    if (req.method === 'POST' && url.pathname === '/token') {
      const chunks = [];
      for await (const chunk of req) chunks.push(chunk);
      const params = new URLSearchParams(Buffer.concat(chunks).toString('utf8'));
      const code = params.get('code');
      const codeVerifier = params.get('code_verifier');
      const redirectUri = params.get('redirect_uri');
      const clientId = params.get('client_id');

      const record = authCodes.get(code);
      if (!record) {
        return json(400, { error: 'invalid_grant', error_description: 'Unknown or consumed authorization code' });
      }
      if (record.clientId !== clientId || record.redirectUri !== redirectUri) {
        return json(400, { error: 'invalid_grant', error_description: 'client_id or redirect_uri mismatch' });
      }
      if (!verifyPkceS256(codeVerifier, record.codeChallenge)) {
        return json(400, { error: 'invalid_grant', error_description: 'PKCE S256 code_verifier mismatch' });
      }
      authCodes.delete(code);

      const signing = activeSigningKeys.get(record.kid);
      const nowSec = Math.floor(Date.now() / 1000);
      const claims = {
        iss: baseUrl,
        sub: record.userSub,
        aud: clientId,
        nonce: record.nonce,
        org_id: record.userOrg,
        roles: record.userRoles,
        groups: record.userGroups,
        email: record.userSub,
        name: `User ${record.userSub}`,
        iat: nowSec,
        nbf: nowSec - 2,
        exp: nowSec + 600,
      };
      const idToken = signJwt(claims, {
        privateKey: signing.privateKey,
        alg: signing.alg,
        kid: signing.kid,
      });
      const accessToken = signJwt(
        { ...claims, aud: audience, token_use: 'access' },
        { privateKey: signing.privateKey, alg: signing.alg, kid: signing.kid },
      );
      userInfoByAccessToken.set(accessToken, {
        sub: record.userSub,
        email: record.userSub,
        org_id: record.userOrg,
        groups: record.userGroups,
      });
      return json(200, {
        token_type: 'Bearer',
        expires_in: 600,
        id_token: idToken,
        access_token: accessToken,
      });
    }

    if (req.method === 'GET' && url.pathname === '/userinfo') {
      const auth = String(req.headers.authorization || '');
      const token = auth.startsWith('Bearer ') ? auth.slice(7).trim() : '';
      const info = userInfoByAccessToken.get(token);
      if (!info) return json(401, { error: 'invalid_token' });
      return json(200, info);
    }

    return json(404, { error: 'not_found' });
  });

  await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
  const addr = server.address();
  baseUrl = `http://${addr.address}:${addr.port}`;

  return {
    issuer: baseUrl,
    jwksUri: `${baseUrl}/.well-known/jwks.json`,
    issueToken({ sub, orgId, roles = [], groups = [], aud = audience, kid = 'rsa-k1', extra = {} }) {
      const signing = activeSigningKeys.get(kid);
      const nowSec = Math.floor(Date.now() / 1000);
      return signJwt(
        {
          iss: baseUrl,
          sub,
          aud,
          org_id: orgId,
          roles,
          groups,
          email: sub,
          iat: nowSec,
          nbf: nowSec - 2,
          exp: nowSec + 600,
          ...extra,
        },
        {
          privateKey: signing.privateKey,
          alg: signing.alg,
          kid: signing.kid,
        },
      );
    },
    rotateRsaKey(newKid = 'rsa-k2') {
      const fresh = crypto.generateKeyPairSync('rsa', { modulusLength: 2048 });
      activeSigningKeys.set(newKid, { alg: 'RS256', kid: newKid, ...fresh });
      return activeSigningKeys.get(newKid);
    },
    getSigningKey(kid) {
      return activeSigningKeys.get(kid);
    },
    async close() {
      if (typeof server.closeAllConnections === 'function') server.closeAllConnections();
      await new Promise((resolve) => server.close(() => resolve()));
    },
  };
}

async function apiFetch(baseUrl, path, { method = 'GET', token = null, headers = {}, body = null } = {}) {
  const reqHeaders = { accept: 'application/json', ...headers };
  if (token) reqHeaders.authorization = `Bearer ${token}`;
  let payload;
  if (body !== null && body !== undefined) {
    if (typeof body === 'string') {
      payload = body;
    } else {
      reqHeaders['content-type'] = 'application/json';
      payload = JSON.stringify(body);
    }
  }
  const res = await fetch(`${baseUrl}${path}`, { method, headers: reqHeaders, body: payload });
  const text = await res.text();
  return {
    status: res.status,
    body: text ? JSON.parse(text) : null,
  };
}

// ---------------------------------------------------------------------------
// 1. CAP-310: RFC 7636 PKCE Appendix B + Live OAuth 2.0 / OIDC Flow & Attacks
// ---------------------------------------------------------------------------

test('CAP-310 OAuth 2.0 PKCE (RFC 7636 Appendix B) + live loopback OIDC Discovery, JWKS rotation, RS256/ES256/EdDSA & attack rejections', async () => {
  // Authoritative RFC 7636 Appendix B exact test vector (0 char diff).
  const rfc7636Octets = Uint8Array.from([
    116, 24, 223, 180, 151, 153, 224, 37, 79, 250, 96, 125, 216, 173, 187, 186,
    22, 212, 37, 77, 105, 214, 191, 240, 91, 88, 5, 88, 83, 132, 141, 121,
  ]);
  const rfcVerifier = base64UrlEncode(rfc7636Octets);
  assert.equal(rfcVerifier, 'dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk');
  const rfcChallenge = derivePkceChallengeS256(rfcVerifier);
  assert.equal(rfcChallenge, 'E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM');
  assert.equal(verifyPkceS256(rfcVerifier, rfcChallenge), true);
  assert.equal(verifyPkceS256(`${rfcVerifier}X`, rfcChallenge), false);

  const idp = await startLoopbackOidcIdp({ audience: 'sdn-api' });
  try {
    const clientId = 'sdn-console-client';
    const redirectUri = 'http://127.0.0.1/callback';

    // OIDC Discovery validation against live loopback IdP.
    const discovery = await fetchOidcDiscovery(idp.issuer);
    assert.equal(discovery.issuer, idp.issuer);
    assert.equal(discovery.jwks_uri, idp.jwksUri);

    const oidc = createOidcClient({
      issuer: idp.issuer,
      clientId,
      redirectUri,
    });

    // Full Authorization Code + PKCE S256 flow with RS256 ID Token + /userinfo.
    const loginRs = await oidc.beginLogin({
      extraParams: {
        test_sub: 'alice@alpha.space',
        test_org: 'org-alpha',
        test_roles: 'ORG_ADMIN',
        test_groups: '/orgs/org-alpha/sdn-admin,unrecognized-group',
        test_kid: 'rsa-k1',
      },
    });
    const authResRs = await fetch(loginRs.authorizationUrl);
    assert.equal(authResRs.status, 200);
    const authJsonRs = await authResRs.json();
    assert.equal(authJsonRs.state, loginRs.state);

    // Wrong PKCE verifier must be rejected by the token endpoint!
    await assert.rejects(
      () =>
        oidc.completeLogin({
          code: authJsonRs.code,
          state: authJsonRs.state,
          expectedState: loginRs.state,
          codeVerifier: 'wrong-verifier-that-is-at-least-43-characters-long-000',
          expectedNonce: loginRs.nonce,
        }),
      (err) => err instanceof EnterpriseAuthError && err.code === 'TOKEN_EXCHANGE_FAILED',
    );

    // Correct PKCE verifier succeeds and verifies RS256 signature + nonce + aud + iss + /userinfo.
    const completedRs = await oidc.completeLogin({
      code: authJsonRs.code,
      state: authJsonRs.state,
      expectedState: loginRs.state,
      codeVerifier: loginRs.codeVerifier,
      expectedNonce: loginRs.nonce,
      fetchUserInfo: true,
    });
    assert.equal(completedRs.idToken.header.alg, 'RS256');
    assert.equal(completedRs.identity.subject, 'alice@alpha.space');
    assert.equal(completedRs.identity.orgId, 'org-alpha');
    assert.deepEqual(completedRs.identity.roles, ['ORG_ADMIN']);
    assert.equal(completedRs.userInfo.sub, 'alice@alpha.space');

    // Full Authorization Code + PKCE flow with ES256 (ECDSA P-256 IEEE P1363) JWT!
    const loginEs = await oidc.beginLogin({
      extraParams: {
        test_sub: 'analyst@alpha.space',
        test_org: 'org-alpha',
        test_roles: 'ANALYST',
        test_groups: 'ssa-analyst',
        test_kid: 'ec-k1',
      },
    });
    const authJsonEs = await (await fetch(loginEs.authorizationUrl)).json();
    const completedEs = await oidc.completeLogin({
      code: authJsonEs.code,
      state: authJsonEs.state,
      expectedState: loginEs.state,
      codeVerifier: loginEs.codeVerifier,
      expectedNonce: loginEs.nonce,
    });
    assert.equal(completedEs.idToken.header.alg, 'ES256');
    assert.deepEqual(completedEs.identity.roles, ['ANALYST']);

    // EdDSA (Ed25519) JWT verification against live JWKS.
    const edToken = idp.issueToken({
      sub: 'svc@gamma.space',
      orgId: 'org-gamma',
      roles: ['SERVICE_PUBLISHER'],
      kid: 'ed-k1',
    });
    const verifiedEd = await oidc.verifyAccessToken(edToken, { audience: 'sdn-api' });
    assert.equal(verifiedEd.header.alg, 'EdDSA');
    assert.equal(verifiedEd.identity.orgId, 'org-gamma');
    assert.deepEqual(verifiedEd.identity.roles, ['SERVICE_PUBLISHER']);

    // Live JWKS key rotation: IdP adds rsa-k2; cached JWKS automatically refreshes on unknown kid!
    idp.rotateRsaKey('rsa-k2');
    const rotatedToken = idp.issueToken({
      sub: 'rotated@alpha.space',
      orgId: 'org-alpha',
      roles: ['OPERATOR'],
      kid: 'rsa-k2',
    });
    const verifiedRotated = await oidc.verifyAccessToken(rotatedToken, { audience: 'sdn-api' });
    assert.equal(verifiedRotated.header.kid, 'rsa-k2');
    assert.equal(verifiedRotated.identity.subject, 'rotated@alpha.space');
    assert.ok(oidc.getKeyStore().getStats().refreshCount >= 2);

    // Negative JWT security checks:
    const keyStore = oidc.getKeyStore();
    const nowSec = Math.floor(Date.now() / 1000);

    // (a) alg: "none" unsigned token MUST be rejected.
    const noneJwt =
      `${base64UrlEncode(JSON.stringify({ alg: 'none', typ: 'JWT', kid: 'rsa-k1' }))}.` +
      `${base64UrlEncode(JSON.stringify({ iss: idp.issuer, sub: 'attacker', aud: 'sdn-api', exp: nowSec + 300 }))}.`;
    await assert.rejects(
      () => verifyJwt(noneJwt, { keyStore, issuer: idp.issuer, audience: 'sdn-api' }),
      (err) => err instanceof EnterpriseAuthError && err.code === 'ALG_NONE_REJECTED',
    );

    // (b) Expired JWT rejected.
    const expiredJwt = idp.issueToken({
      sub: 'expired@alpha.space',
      orgId: 'org-alpha',
      roles: ['VIEWER'],
      extra: { iat: nowSec - 400, exp: nowSec - 120 },
    });
    await assert.rejects(
      () => verifyJwt(expiredJwt, { keyStore, issuer: idp.issuer, audience: 'sdn-api', clockSkewSec: 10 }),
      (err) => err instanceof EnterpriseAuthError && err.code === 'TOKEN_EXPIRED',
    );

    // (c) Future nbf JWT rejected.
    const futureNbfJwt = idp.issueToken({
      sub: 'early@alpha.space',
      orgId: 'org-alpha',
      roles: ['VIEWER'],
      extra: { nbf: nowSec + 300 },
    });
    await assert.rejects(
      () => verifyJwt(futureNbfJwt, { keyStore, issuer: idp.issuer, audience: 'sdn-api', clockSkewSec: 10 }),
      (err) => err instanceof EnterpriseAuthError && err.code === 'TOKEN_NOT_YET_VALID',
    );

    // (d) Wrong audience rejected.
    const wrongAudJwt = idp.issueToken({
      sub: 'alice@alpha.space',
      orgId: 'org-alpha',
      roles: ['ORG_ADMIN'],
      aud: 'different-audience',
    });
    await assert.rejects(
      () => verifyJwt(wrongAudJwt, { keyStore, issuer: idp.issuer, audience: 'sdn-api' }),
      (err) => err instanceof EnterpriseAuthError && err.code === 'INVALID_AUDIENCE',
    );

    // (e) Wrong nonce rejected.
    const wrongNonceJwt = idp.issueToken({
      sub: 'alice@alpha.space',
      orgId: 'org-alpha',
      roles: ['ORG_ADMIN'],
      extra: { nonce: 'nonce-A' },
    });
    await assert.rejects(
      () => verifyJwt(wrongNonceJwt, { keyStore, issuer: idp.issuer, audience: 'sdn-api', nonce: 'nonce-B' }),
      (err) => err instanceof EnterpriseAuthError && err.code === 'INVALID_NONCE',
    );

    // (f) Tampered payload rejected.
    const validJwt = idp.issueToken({
      sub: 'viewer@alpha.space',
      orgId: 'org-alpha',
      roles: ['VIEWER'],
    });
    const [hB64, pB64, sB64] = validJwt.split('.');
    const escalatedPayload = JSON.parse(Buffer.from(pB64, 'base64url').toString('utf8'));
    escalatedPayload.roles = ['ORG_ADMIN'];
    const tamperedJwt = `${hB64}.${base64UrlEncode(JSON.stringify(escalatedPayload))}.${sB64}`;
    await assert.rejects(
      () => verifyJwt(tamperedJwt, { keyStore, issuer: idp.issuer, audience: 'sdn-api' }),
      (err) => err instanceof EnterpriseAuthError && err.code === 'INVALID_SIGNATURE',
    );

    // (g) Unknown kid rejected.
    const rogueKey = crypto.generateKeyPairSync('rsa', { modulusLength: 2048 });
    const unknownKidJwt = signJwt(
      { iss: idp.issuer, sub: 'rogue', aud: 'sdn-api', iat: nowSec, exp: nowSec + 300 },
      { privateKey: rogueKey.privateKey, alg: 'RS256', kid: 'non-existent-kid' },
    );
    await assert.rejects(
      () => verifyJwt(unknownKidJwt, { keyStore, issuer: idp.issuer, audience: 'sdn-api' }),
      (err) => err instanceof EnterpriseAuthError && err.code === 'UNKNOWN_KID',
    );
  } finally {
    await idp.close();
  }
});

// ---------------------------------------------------------------------------
// 2. CAP-310: SAML 2.0 Web Browser SSO (AuthnRequest, XMLDSig, X.509 & Attacks)
// ---------------------------------------------------------------------------

test('CAP-310 SAML 2.0 SSO: HTTP-Redirect DEFLATE AuthnRequest, X.509 RSA-SHA256 & ECDSA-SHA256 XMLDSig, anti-replay & attack rejections', () => {
  const idpRsaKeys = crypto.generateKeyPairSync('rsa', { modulusLength: 2048 });
  const idpCert = createSelfSignedX509Certificate({
    publicKey: idpRsaKeys.publicKey,
    privateKey: idpRsaKeys.privateKey,
    commonName: 'idp.beta.space',
    organization: 'Beta Enterprise IdP',
  });
  // Confirm generated X.509 certificate self-verifies in OpenSSL via Node crypto.X509Certificate.
  assert.equal(idpCert.x509.verify(idpCert.x509.publicKey), true);

  const sp = createSamlServiceProvider({
    entityId: 'https://sdn.local/sp/metadata',
    acsUrl: 'http://127.0.0.1/auth/saml/acs',
    idpIssuer: 'https://idp.beta.space/saml2',
    idpCertificate: idpCert.pem,
    clockSkewSec: 15,
  });

  // 1. AuthnRequest + HTTP-Redirect DEFLATE + Base64 round-trip.
  const authnReq = sp.createAuthnRequest({
    destination: 'https://idp.beta.space/sso/redirect',
    relayState: '/orgs/org-beta/console',
  });
  assert.ok(authnReq.id.startsWith('_'));
  const redirectUrl = new URL(authnReq.redirectUrl);
  assert.equal(redirectUrl.searchParams.get('RelayState'), '/orgs/org-beta/console');
  const decodedReq = decodeSamlRedirectRequest(redirectUrl.searchParams.get('SAMLRequest'));
  assert.equal(decodedReq.id, authnReq.id);
  assert.equal(decodedReq.issuer, sp.entityId);
  assert.equal(decodedReq.assertionConsumerServiceUrl, sp.acsUrl);

  // 2. Valid signed SAML 2.0 Response verified against trusted IdP X.509 certificate.
  const signedResp = signSamlResponse({
    idpIssuer: sp.idpIssuer,
    idpPrivateKey: idpRsaKeys.privateKey,
    idpCertificate: idpCert,
    audience: sp.entityId,
    recipient: sp.acsUrl,
    inResponseTo: authnReq.id,
    nameId: 'bob@beta.space',
    attributes: {
      org_id: 'org-beta',
      roles: ['OPERATOR'],
      groups: ['sdn-operator', 'ops-team'],
      email: 'bob@beta.space',
    },
  });

  const verified = sp.verifySamlResponse(signedResp.samlResponseBase64, {
    expectedInResponseTo: authnReq.id,
  });
  assert.equal(verified.assertionId, signedResp.assertionId);
  assert.equal(verified.nameId, 'bob@beta.space');
  assert.equal(verified.identity.orgId, 'org-beta');
  assert.deepEqual(verified.identity.roles, ['OPERATOR']);
  assert.equal(verified.identity.authMethod, 'saml2');

  // 3. Anti-replay: resubmitting exact same valid AssertionID MUST be rejected!
  assert.throws(
    () => sp.verifySamlResponse(signedResp.samlResponseBase64, { expectedInResponseTo: authnReq.id }),
    (err) => err instanceof EnterpriseAuthError && err.code === 'SAML_ASSERTION_REPLAY',
  );

  // 4. Tampered role attribute (elevating VIEWER -> ORG_ADMIN) fails SHA-256 digest verification!
  const viewerResp = signSamlResponse({
    idpIssuer: sp.idpIssuer,
    idpPrivateKey: idpRsaKeys.privateKey,
    idpCertificate: idpCert,
    audience: sp.entityId,
    recipient: sp.acsUrl,
    inResponseTo: authnReq.id,
    nameId: 'carol@beta.space',
    attributes: { org_id: 'org-beta', roles: ['VIEWER'] },
  });
  const tamperedAttrXml = viewerResp.xml.replace(
    '<saml:AttributeValue>VIEWER</saml:AttributeValue>',
    '<saml:AttributeValue>ORG_ADMIN</saml:AttributeValue>',
  );
  assert.throws(
    () => sp.verifySamlResponse(Buffer.from(tamperedAttrXml, 'utf8').toString('base64'), { expectedInResponseTo: authnReq.id }),
    (err) => err instanceof EnterpriseAuthError && err.code === 'SAML_DIGEST_MISMATCH',
  );

  // 5. Tampered attribute + attacker-recomputed matching DigestValue fails RSA-SHA256 XML Signature!
  const tamperedDoc = parseXml(tamperedAttrXml);
  const tamperedAssertion = tamperedDoc.children.find((c) => c.type === 'element' && c.localName === 'Assertion');
  const tamperedSig = tamperedAssertion.children.find((c) => c.type === 'element' && c.localName === 'Signature');
  const recomputedTamperedDigest = crypto
    .createHash('sha256')
    .update(canonicalizeExclusiveXml(tamperedAssertion, { excludePredicate: (el) => el === tamperedSig }), 'utf8')
    .digest('base64');
  const forgedDigestAndAttrXml = tamperedAttrXml.replace(
    `<ds:DigestValue>${viewerResp.digestValue}</ds:DigestValue>`,
    `<ds:DigestValue>${recomputedTamperedDigest}</ds:DigestValue>`,
  );
  assert.throws(
    () => sp.verifySamlResponse(forgedDigestAndAttrXml, { expectedInResponseTo: authnReq.id }),
    (err) => err instanceof EnterpriseAuthError && err.code === 'SAML_SIGNATURE_INVALID',
  );

  // 5b. Future NotBefore and wrong InResponseTo rejected.
  const futureResp = signSamlResponse({
    idpIssuer: sp.idpIssuer,
    idpPrivateKey: idpRsaKeys.privateKey,
    idpCertificate: idpCert,
    audience: sp.entityId,
    recipient: sp.acsUrl,
    inResponseTo: authnReq.id,
    nameId: 'future@beta.space',
    attributes: { org_id: 'org-beta', roles: ['VIEWER'] },
    notBefore: new Date(Date.now() + 300_000).toISOString(),
    notOnOrAfter: new Date(Date.now() + 600_000).toISOString(),
  });
  assert.throws(
    () => sp.verifySamlResponse(futureResp.samlResponseBase64, { expectedInResponseTo: authnReq.id }),
    (err) => err instanceof EnterpriseAuthError && err.code === 'SAML_NOT_YET_VALID',
  );
  assert.throws(
    () => sp.verifySamlResponse(viewerResp.samlResponseBase64, { expectedInResponseTo: '_wrong_request_id' }),
    (err) => err instanceof EnterpriseAuthError && err.code === 'SAML_IN_RESPONSE_TO_MISMATCH',
  );

  // 5c. Exclusive C14N invariance: reordering attributes on <saml:Assertion> preserves canonical digest & signature!
  const reorderedAttrXml = viewerResp.xml.replace(
    `ID="${viewerResp.assertionId}" IssueInstant=`,
    `Version="2.0" ID="${viewerResp.assertionId}" IssueInstant=`,
  ).replace('" Version="2.0">', '">');
  const verifiedReordered = sp.verifySamlResponse(reorderedAttrXml, { expectedInResponseTo: authnReq.id });
  assert.equal(verifiedReordered.assertionId, viewerResp.assertionId);
  assert.deepEqual(verifiedReordered.identity.roles, ['VIEWER']);

  // 6. Rogue IdP key/cert rejected.
  const rogueKeys = crypto.generateKeyPairSync('rsa', { modulusLength: 2048 });
  const rogueCert = createSelfSignedX509Certificate({
    publicKey: rogueKeys.publicKey,
    privateKey: rogueKeys.privateKey,
    commonName: 'rogue.idp.local',
  });
  const rogueResp = signSamlResponse({
    idpIssuer: sp.idpIssuer,
    idpPrivateKey: rogueKeys.privateKey,
    idpCertificate: rogueCert,
    audience: sp.entityId,
    recipient: sp.acsUrl,
    inResponseTo: authnReq.id,
    nameId: 'eve@beta.space',
    attributes: { org_id: 'org-beta', roles: ['ORG_ADMIN'] },
  });
  assert.throws(
    () => sp.verifySamlResponse(rogueResp.samlResponseBase64, { expectedInResponseTo: authnReq.id }),
    (err) => err instanceof EnterpriseAuthError && err.code === 'SAML_UNTRUSTED_CERT',
  );

  // 7. Expired NotOnOrAfter rejected.
  const expiredResp = signSamlResponse({
    idpIssuer: sp.idpIssuer,
    idpPrivateKey: idpRsaKeys.privateKey,
    idpCertificate: idpCert,
    audience: sp.entityId,
    recipient: sp.acsUrl,
    inResponseTo: authnReq.id,
    nameId: 'bob@beta.space',
    attributes: { org_id: 'org-beta', roles: ['OPERATOR'] },
    notBefore: new Date(Date.now() - 600_000).toISOString(),
    notOnOrAfter: new Date(Date.now() - 120_000).toISOString(),
  });
  assert.throws(
    () => sp.verifySamlResponse(expiredResp.samlResponseBase64, { expectedInResponseTo: authnReq.id }),
    (err) => err instanceof EnterpriseAuthError && err.code === 'SAML_EXPIRED',
  );

  // 8. Wrong Audience rejected.
  const wrongAudResp = signSamlResponse({
    idpIssuer: sp.idpIssuer,
    idpPrivateKey: idpRsaKeys.privateKey,
    idpCertificate: idpCert,
    audience: 'https://other-sp.local/metadata',
    recipient: sp.acsUrl,
    inResponseTo: authnReq.id,
    nameId: 'bob@beta.space',
    attributes: { org_id: 'org-beta', roles: ['OPERATOR'] },
  });
  assert.throws(
    () => sp.verifySamlResponse(wrongAudResp.samlResponseBase64, { expectedInResponseTo: authnReq.id }),
    (err) => err instanceof EnterpriseAuthError && err.code === 'SAML_AUDIENCE_MISMATCH',
  );

  // 9. XML Signature Wrapping (duplicate injected unsigned Assertion) rejected.
  const xswXml = viewerResp.xml.replace(
    '</samlp:Response>',
    `<saml:Assertion xmlns:saml="${SAML2_NAMESPACES.SAML}" ID="_evil" Version="2.0" IssueInstant="${new Date().toISOString()}"></saml:Assertion></samlp:Response>`,
  );
  assert.throws(
    () => sp.verifySamlResponse(xswXml, { expectedInResponseTo: authnReq.id }),
    (err) => err instanceof EnterpriseAuthError && err.code === 'SAML_ASSERTION_COUNT_INVALID',
  );

  // 10. XXE / DOCTYPE injection rejected.
  assert.throws(
    () => sp.verifySamlResponse('<!DOCTYPE foo [<!ENTITY xxe "bad">]><samlp:Response/>'),
    (err) => err instanceof EnterpriseAuthError && err.code === 'XML_DOCTYPE_FORBIDDEN',
  );

  // 11. ECDSA-SHA256 X.509 SAML signing + verification works too.
  const idpEcKeys = crypto.generateKeyPairSync('ec', { namedCurve: 'P-256' });
  const idpEcCert = createSelfSignedX509Certificate({
    publicKey: idpEcKeys.publicKey,
    privateKey: idpEcKeys.privateKey,
    commonName: 'ec-idp.beta.space',
  });
  const ecSp = createSamlServiceProvider({
    entityId: 'https://sdn.local/sp/ec',
    acsUrl: 'http://127.0.0.1/auth/saml/acs',
    idpIssuer: 'https://ec-idp.beta.space/saml2',
    idpCertificate: idpEcCert.pem,
  });
  const ecResp = signSamlResponse({
    idpIssuer: ecSp.idpIssuer,
    idpPrivateKey: idpEcKeys.privateKey,
    idpCertificate: idpEcCert,
    audience: ecSp.entityId,
    recipient: ecSp.acsUrl,
    nameId: 'ec-user@beta.space',
    attributes: { org_id: 'org-beta', roles: ['ANALYST'] },
  });
  const verifiedEc = ecSp.verifySamlResponse(ecResp.samlResponseBase64);
  assert.equal(verifiedEc.identity.subject, 'ec-user@beta.space');
  assert.deepEqual(verifiedEc.identity.roles, ['ANALYST']);
});

// ---------------------------------------------------------------------------
// 3. CAP-330: Live Multi-Org Isolation, RBAC, HKDF+AES-256-GCM & Audit Chain
// ---------------------------------------------------------------------------

test('CAP-330 Live multi-organization host: org-alpha vs org-beta vs org-gamma isolation, RBAC, HKDF-SHA-256 + AES-256-GCM key rotation & tamper-evident audit chain', async () => {
  const idp = await startLoopbackOidcIdp({ audience: 'sdn-multi-tenant-api' });
  const samlIdpKeys = crypto.generateKeyPairSync('rsa', { modulusLength: 2048 });
  const samlIdpCert = createSelfSignedX509Certificate({
    publicKey: samlIdpKeys.publicKey,
    privateKey: samlIdpKeys.privateKey,
    commonName: 'saml-idp.enterprise.local',
  });

  const masterKey = crypto.randomBytes(32);
  const hkdfSalt = crypto.randomBytes(32);
  const keyManager = createTenantKeyManager({ masterKey, salt: hkdfSalt });

  let host;
  try {
    const jwksStore = createJwksKeyStore({ jwksUri: idp.jwksUri });
    await jwksStore.refresh({ force: true });

    // Start ONE hosted multi-tenant server serving org-alpha, org-beta, and org-gamma simultaneously.
    const hostOidcClient = createOidcClient({
      issuer: idp.issuer,
      clientId: 'sdn-host-rp',
      redirectUri: 'http://127.0.0.1/callback',
      keyStore: jwksStore,
    });
    const samlSpPlaceholder = { sp: null };
    host = createMultiTenantHost({
      organizations: ['org-alpha', 'org-beta', 'org-gamma'],
      oidcClient: hostOidcClient,
      oidcProviders: [
        {
          issuer: idp.issuer,
          audience: 'sdn-multi-tenant-api',
          keyStore: jwksStore,
        },
      ],
      samlProviders: [
        {
          name: 'enterprise-saml',
          get sp() {
            return samlSpPlaceholder.sp;
          },
        },
      ],
      keyManager,
    });

    const { url: hostUrl } = await host.start();

    // Unauthenticated & forged alg="none" bearer requests rejected with 401.
    assert.equal((await apiFetch(hostUrl, '/api/v1/orgs/org-alpha/records')).status, 401);
    const forgedNoneToken =
      `${base64UrlEncode(JSON.stringify({ alg: 'none', typ: 'JWT', kid: 'rsa-k1' }))}.` +
      `${base64UrlEncode(JSON.stringify({ iss: idp.issuer, sub: 'eve', org_id: 'org-alpha', roles: ['ORG_ADMIN'], aud: 'sdn-multi-tenant-api', exp: Math.floor(Date.now() / 1000) + 300 }))}.`;
    assert.equal((await apiFetch(hostUrl, '/api/v1/orgs/org-alpha/records', { token: forgedNoneToken })).status, 401);

    // Live OIDC Authorization Code + PKCE login exchanged through host /auth/oidc/exchange -> org-alpha ADMIN token!
    const alphaLogin = await hostOidcClient.beginLogin({
      extraParams: {
        test_sub: 'admin@alpha.space',
        test_org: 'org-alpha',
        test_roles: 'ORG_ADMIN',
        test_groups: 'sdn:org-admin',
        test_kid: 'rsa-k1',
      },
    });
    const alphaAuthCode = await (await fetch(alphaLogin.authorizationUrl)).json();
    const alphaExchangeRes = await apiFetch(hostUrl, '/auth/oidc/exchange', {
      method: 'POST',
      body: {
        code: alphaAuthCode.code,
        state: alphaAuthCode.state,
        expectedState: alphaLogin.state,
        codeVerifier: alphaLogin.codeVerifier,
        expectedNonce: alphaLogin.nonce,
        fetchUserInfo: true,
      },
    });
    assert.equal(alphaExchangeRes.status, 200);
    assert.equal(alphaExchangeRes.body.identity.orgId, 'org-alpha');
    assert.deepEqual(alphaExchangeRes.body.identity.roles, ['ORG_ADMIN']);
    const alphaAdminToken = alphaExchangeRes.body.accessToken;

    samlSpPlaceholder.sp = createSamlServiceProvider({
      entityId: `${hostUrl}/sp/metadata`,
      acsUrl: `${hostUrl}/auth/saml/acs`,
      idpIssuer: 'https://saml-idp.enterprise.local/sso',
      idpCertificate: samlIdpCert.pem,
    });

    // Authenticate remaining org-alpha personas via OIDC (RS256, ES256 & EdDSA JWTs).
    const alphaOpToken = idp.issueToken({ sub: 'op@alpha.space', orgId: 'org-alpha', roles: ['OPERATOR'], kid: 'ec-k1' });
    const alphaAnalystToken = idp.issueToken({ sub: 'analyst@alpha.space', orgId: 'org-alpha', roles: ['ANALYST'], kid: 'rsa-k1' });
    const alphaViewerToken = idp.issueToken({ sub: 'viewer@alpha.space', orgId: 'org-alpha', roles: ['VIEWER'], kid: 'ec-k1' });
    const alphaPublisherToken = idp.issueToken({ sub: 'ingest@alpha.space', orgId: 'org-alpha', roles: ['SERVICE_PUBLISHER'], kid: 'ed-k1' });
    const alphaNoRoleToken = idp.issueToken({ sub: 'guest@alpha.space', orgId: 'org-alpha', roles: [], groups: ['unmapped-group'], kid: 'rsa-k1' });

    // Authenticate org-beta personas via LIVE SAML 2.0 POST /auth/saml/acs!
    const betaLoginReq = samlSpPlaceholder.sp.createAuthnRequest({
      destination: 'https://saml-idp.enterprise.local/sso/redirect',
    });
    const betaAdminSaml = signSamlResponse({
      idpIssuer: samlSpPlaceholder.sp.idpIssuer,
      idpPrivateKey: samlIdpKeys.privateKey,
      idpCertificate: samlIdpCert,
      audience: samlSpPlaceholder.sp.entityId,
      recipient: samlSpPlaceholder.sp.acsUrl,
      inResponseTo: betaLoginReq.id,
      nameId: 'admin@beta.space',
      attributes: { org_id: 'org-beta', roles: ['ORG_ADMIN'], email: 'admin@beta.space' },
    });
    const betaAcsRes = await apiFetch(hostUrl, '/auth/saml/acs', {
      method: 'POST',
      body: { samlResponse: betaAdminSaml.samlResponseBase64, expectedInResponseTo: betaLoginReq.id },
    });
    assert.equal(betaAcsRes.status, 200);
    assert.equal(betaAcsRes.body.identity.orgId, 'org-beta');
    assert.equal(betaAcsRes.body.identity.authMethod, 'saml2');
    const betaAdminToken = betaAcsRes.body.sessionToken;

    // Replaying the same SAML assertion to /auth/saml/acs MUST fail with 403 SAML_ASSERTION_REPLAY!
    const betaReplayRes = await apiFetch(hostUrl, '/auth/saml/acs', {
      method: 'POST',
      body: { samlResponse: betaAdminSaml.samlResponseBase64, expectedInResponseTo: betaLoginReq.id },
    });
    assert.equal(betaReplayRes.status, 403);
    assert.equal(betaReplayRes.body.error, 'SAML_ASSERTION_REPLAY');

    // Authenticate org-gamma via OIDC EdDSA.
    const gammaAdminToken = idp.issueToken({ sub: 'admin@gamma.space', orgId: 'org-gamma', roles: ['ORG_ADMIN'], kid: 'ed-k1' });

    // Subscribe BOTH org-alpha and org-beta to the exact same topic name "conjunctions".
    assert.equal(
      (await apiFetch(hostUrl, '/api/v1/orgs/org-alpha/streams/subscribe', {
        method: 'POST',
        token: alphaViewerToken,
        body: { topic: 'conjunctions' },
      })).status,
      201,
    );
    assert.equal(
      (await apiFetch(hostUrl, '/api/v1/orgs/org-beta/streams/subscribe', {
        method: 'POST',
        token: betaAdminToken,
        body: { topic: 'conjunctions' },
      })).status,
      201,
    );

    // Write confidential records for org-alpha (OPERATOR) and org-beta (SAML ORG_ADMIN).
    const alphaSecretPayload = {
      noradId: 55001,
      classification: 'ALPHA-PROPRIETARY-EPHEMERIS',
      deltaV_m_s: 1.42,
    };
    const alphaWriteRes = await apiFetch(hostUrl, '/api/v1/orgs/org-alpha/records', {
      method: 'POST',
      token: alphaOpToken,
      body: {
        recordId: 'alpha-ocm-001',
        schema: '$OCM',
        tags: ['conjunction', 'leo'],
        topic: 'conjunctions',
        payload: alphaSecretPayload,
      },
    });
    assert.equal(alphaWriteRes.status, 201);
    assert.equal(alphaWriteRes.body.keyVersion, 1);

    const betaSecretPayload = {
      noradId: 77002,
      classification: 'BETA-CLASSIFIED-ORBIT',
      maneuverWindow: '2026-12-11T04:00:00Z',
    };
    const betaWriteRes = await apiFetch(hostUrl, '/api/v1/orgs/org-beta/records', {
      method: 'POST',
      token: betaAdminToken,
      body: {
        recordId: 'beta-ocm-001',
        schema: '$OCM',
        tags: ['conjunction', 'geo'],
        topic: 'conjunctions',
        payload: betaSecretPayload,
      },
    });
    assert.equal(betaWriteRes.status, 201);

    // -----------------------------------------------------------------------
    // A. ZERO CROSS-TENANT LEAKAGE PROOF (GET, LIST, QUERY, DELETE, STREAM, HEADER SPOOF)
    // -----------------------------------------------------------------------

    // 1. org-beta listing /records sees ONLY org-beta records (0% org-alpha leakage).
    const betaList = await apiFetch(hostUrl, '/api/v1/orgs/org-beta/records', { token: betaAdminToken });
    assert.equal(betaList.status, 200);
    assert.deepEqual(
      betaList.body.records.map((r) => r.recordId),
      ['beta-ocm-001'],
    );

    // 2. org-beta querying $OCM sees ONLY org-beta records.
    const betaQuery = await apiFetch(hostUrl, '/api/v1/orgs/org-beta/query', {
      method: 'POST',
      token: betaAdminToken,
      body: { schema: '$OCM' },
    });
    assert.equal(betaQuery.status, 200);
    assert.equal(betaQuery.body.count, 1);
    assert.equal(betaQuery.body.records[0].recordId, 'beta-ocm-001');

    // 3. org-beta trying direct GET of org-alpha's recordId inside /org-beta -> 404 (not in beta store).
    const betaMissingAlpha = await apiFetch(hostUrl, '/api/v1/orgs/org-beta/records/alpha-ocm-001', {
      token: betaAdminToken,
    });
    assert.equal(betaMissingAlpha.status, 404);

    // 4. org-beta trying direct GET, POST, DELETE against /orgs/org-alpha -> 403 CROSS_TENANT_FORBIDDEN!
    const crossGet = await apiFetch(hostUrl, '/api/v1/orgs/org-alpha/records/alpha-ocm-001', {
      token: betaAdminToken,
    });
    assert.equal(crossGet.status, 403);
    assert.equal(crossGet.body.error, 'CROSS_TENANT_FORBIDDEN');

    const crossWrite = await apiFetch(hostUrl, '/api/v1/orgs/org-alpha/records', {
      method: 'POST',
      token: betaAdminToken,
      body: { recordId: 'injected', schema: '$OMM', payload: { spoof: true } },
    });
    assert.equal(crossWrite.status, 403);
    assert.equal(crossWrite.body.error, 'CROSS_TENANT_FORBIDDEN');

    const crossDelete = await apiFetch(hostUrl, '/api/v1/orgs/org-alpha/records/alpha-ocm-001', {
      method: 'DELETE',
      token: betaAdminToken,
    });
    assert.equal(crossDelete.status, 403);
    assert.equal(crossDelete.body.error, 'CROSS_TENANT_FORBIDDEN');

    // 5. Tenant-header spoofing (X-Org-Id: org-alpha with org-beta token) -> 403 TENANT_SPOOFING_REJECTED!
    const spoofedHeaderSameRoute = await apiFetch(hostUrl, '/api/v1/orgs/org-beta/records', {
      token: betaAdminToken,
      headers: { 'x-org-id': 'org-alpha' },
    });
    assert.equal(spoofedHeaderSameRoute.status, 403);
    assert.equal(spoofedHeaderSameRoute.body.error, 'TENANT_SPOOFING_REJECTED');

    const spoofedHeaderCrossRoute = await apiFetch(hostUrl, '/api/v1/orgs/org-alpha/records', {
      token: betaAdminToken,
      headers: { 'x-org-id': 'org-alpha' },
    });
    assert.equal(spoofedHeaderCrossRoute.status, 403);
    assert.equal(spoofedHeaderCrossRoute.body.error, 'TENANT_SPOOFING_REJECTED');

    // 6. Stream topic isolation ("conjunctions" in org-alpha vs org-beta have zero cross-delivery).
    const alphaStream = await apiFetch(hostUrl, '/api/v1/orgs/org-alpha/streams/conjunctions/events', {
      token: alphaViewerToken,
    });
    assert.equal(alphaStream.status, 200);
    assert.deepEqual(
      alphaStream.body.events.map((e) => e.recordId),
      ['alpha-ocm-001'],
    );
    const betaStream = await apiFetch(hostUrl, '/api/v1/orgs/org-beta/streams/conjunctions/events', {
      token: betaAdminToken,
    });
    assert.equal(betaStream.status, 200);
    assert.deepEqual(
      betaStream.body.events.map((e) => e.recordId),
      ['beta-ocm-001'],
    );

    // 7. Third tenant org-gamma sees 0 records from org-alpha or org-beta.
    const gammaList = await apiFetch(hostUrl, '/api/v1/orgs/org-gamma/records', { token: gammaAdminToken });
    assert.equal(gammaList.status, 200);
    assert.equal(gammaList.body.records.length, 0);

    // -----------------------------------------------------------------------
    // B. LEAST-PRIVILEGE DEFAULT-DENY RBAC MATRIX VERIFICATION
    // -----------------------------------------------------------------------

    // VIEWER: allowed read, DENIED write, query, approve, key-rotate, audit.
    assert.equal((await apiFetch(hostUrl, '/api/v1/orgs/org-alpha/records/alpha-ocm-001', { token: alphaViewerToken })).status, 200);
    assert.equal(
      (await apiFetch(hostUrl, '/api/v1/orgs/org-alpha/records', {
        method: 'POST',
        token: alphaViewerToken,
        body: { recordId: 'viewer-denied', schema: '$OMM', payload: {} },
      })).status,
      403,
    );
    assert.equal(
      (await apiFetch(hostUrl, '/api/v1/orgs/org-alpha/query', {
        method: 'POST',
        token: alphaViewerToken,
        body: { schema: '$OCM' },
      })).status,
      403,
    );
    assert.equal((await apiFetch(hostUrl, '/api/v1/orgs/org-alpha/audit', { token: alphaViewerToken })).status, 403);
    assert.equal((await apiFetch(hostUrl, '/api/v1/orgs/org-alpha/keys/rotate', { method: 'POST', token: alphaViewerToken, body: {} })).status, 403);

    // ANALYST: allowed query, DENIED write, approve, audit.
    const analystQuery = await apiFetch(hostUrl, '/api/v1/orgs/org-alpha/query', {
      method: 'POST',
      token: alphaAnalystToken,
      body: { schema: '$OCM', tag: 'leo' },
    });
    assert.equal(analystQuery.status, 200);
    assert.equal(analystQuery.body.count, 1);
    assert.equal(
      (await apiFetch(hostUrl, '/api/v1/orgs/org-alpha/records', {
        method: 'POST',
        token: alphaAnalystToken,
        body: { recordId: 'analyst-denied', schema: '$OMM', payload: {} },
      })).status,
      403,
    );
    assert.equal(
      (await apiFetch(hostUrl, '/api/v1/orgs/org-alpha/actions/approve', {
        method: 'POST',
        token: alphaAnalystToken,
        body: { actionId: 'burn-1' },
      })).status,
      403,
    );

    // SERVICE_PUBLISHER: allowed publish, DENIED read/audit/keys (least privilege).
    assert.equal(
      (await apiFetch(hostUrl, '/api/v1/orgs/org-alpha/records', {
        method: 'POST',
        token: alphaPublisherToken,
        body: { recordId: 'alpha-omm-feed-1', schema: '$OMM', tags: ['feed'], payload: { objectName: 'ALPHA-SAT-1' } },
      })).status,
      201,
    );
    assert.equal((await apiFetch(hostUrl, '/api/v1/orgs/org-alpha/records', { token: alphaPublisherToken })).status, 403);
    assert.equal((await apiFetch(hostUrl, '/api/v1/orgs/org-alpha/audit', { token: alphaPublisherToken })).status, 403);

    // OPERATOR: allowed publish + approve-action + delete, DENIED key-rotate & audit.
    assert.equal(
      (await apiFetch(hostUrl, '/api/v1/orgs/org-alpha/actions/approve', {
        method: 'POST',
        token: alphaOpToken,
        body: { actionId: 'cola-burn-42', decision: 'APPROVED' },
      })).status,
      200,
    );
    assert.equal(
      (await apiFetch(hostUrl, '/api/v1/orgs/org-alpha/records', {
        method: 'POST',
        token: alphaOpToken,
        body: { recordId: 'alpha-ephemeral-del', schema: '$OMM', payload: { temp: true } },
      })).status,
      201,
    );
    assert.equal(
      (await apiFetch(hostUrl, '/api/v1/orgs/org-alpha/records/alpha-ephemeral-del', {
        method: 'DELETE',
        token: alphaViewerToken,
      })).status,
      403,
    );
    assert.equal(
      (await apiFetch(hostUrl, '/api/v1/orgs/org-alpha/records/alpha-ephemeral-del', {
        method: 'DELETE',
        token: alphaOpToken,
      })).status,
      200,
    );
    assert.equal(
      (await apiFetch(hostUrl, '/api/v1/orgs/org-alpha/records/alpha-ephemeral-del', {
        token: alphaAdminToken,
      })).status,
      404,
    );
    assert.equal((await apiFetch(hostUrl, '/api/v1/orgs/org-alpha/keys/rotate', { method: 'POST', token: alphaOpToken, body: {} })).status, 403);
    assert.equal((await apiFetch(hostUrl, '/api/v1/orgs/org-alpha/audit', { token: alphaOpToken })).status, 403);

    // Default-deny for unmapped role (empty roles array) & unknown permission.
    assert.equal((await apiFetch(hostUrl, '/api/v1/orgs/org-alpha/records', { token: alphaNoRoleToken })).status, 403);
    assert.equal(
      authorizeRbac({ subject: 'admin@alpha.space', orgId: 'org-alpha', roles: ['ORG_ADMIN'] }, 'unknown:perm').allowed,
      false,
    );

    // -----------------------------------------------------------------------
    // C. PER-TENANT HKDF-SHA-256 + AES-256-GCM ENVELOPE ISOLATION & KEY ROTATION
    // -----------------------------------------------------------------------

    // Confirm RFC 5869 HKDF-SHA-256 derivation exactness & key isolation between orgs.
    const alphaDekV1 = keyManager.deriveTenantDek('org-alpha', 1);
    const betaDekV1 = keyManager.deriveTenantDek('org-beta', 1);
    const expectedAlphaDekV1 = Buffer.from(
      crypto.hkdfSync('sha256', masterKey, hkdfSalt, Buffer.from('sdn-tenant-dek:v1:org-alpha:1', 'utf8'), 32),
    );
    assert.equal(Buffer.compare(alphaDekV1, expectedAlphaDekV1), 0);
    assert.notEqual(Buffer.compare(alphaDekV1, betaDekV1), 0);

    // Inspect raw encrypted envelope at rest: zero plaintext leakage!
    const rawAlphaEnvelope = host.inspectRawEncryptedEnvelope('org-alpha', 'alpha-ocm-001');
    assert.equal(rawAlphaEnvelope.alg, 'AES-256-GCM');
    assert.equal(rawAlphaEnvelope.kdf, 'HKDF-SHA-256');
    assert.equal(rawAlphaEnvelope.keyVersion, 1);
    assert.equal(rawAlphaEnvelope.ciphertext.includes('ALPHA-PROPRIETARY'), false);

    // Proof: org-alpha's ciphertext CANNOT be decrypted under org-beta's key (GCM auth tag fails!).
    assert.throws(
      () =>
        keyManager.decryptRecord(rawAlphaEnvelope, {
          orgId: 'org-beta',
          recordId: 'alpha-ocm-001',
          schema: '$OCM',
        }),
      (err) => err instanceof EnterpriseAuthError && err.code === 'ENVELOPE_AUTH_FAILED',
    );

    // Proof: swapping ciphertext to a different recordId or schema fails tenant-bound AAD auth!
    assert.throws(
      () =>
        keyManager.decryptRecord(rawAlphaEnvelope, {
          orgId: 'org-alpha',
          recordId: 'different-record-id',
          schema: '$OCM',
        }),
      (err) => err instanceof EnterpriseAuthError && err.code === 'ENVELOPE_AUTH_FAILED',
    );
    assert.throws(
      () =>
        keyManager.decryptRecord(rawAlphaEnvelope, {
          orgId: 'org-alpha',
          recordId: 'alpha-ocm-001',
          schema: '$OMM',
        }),
      (err) => err instanceof EnterpriseAuthError && err.code === 'ENVELOPE_AUTH_FAILED',
    );

    // Proof: 1-bit ciphertext flip fails GCM auth tag!
    const ctBuf = Buffer.from(rawAlphaEnvelope.ciphertext, 'base64url');
    ctBuf[0] ^= 0x01;
    assert.throws(
      () =>
        keyManager.decryptRecord(
          { ...rawAlphaEnvelope, ciphertext: ctBuf.toString('base64url') },
          { orgId: 'org-alpha', recordId: 'alpha-ocm-001', schema: '$OCM' },
        ),
      (err) => err instanceof EnterpriseAuthError && err.code === 'ENVELOPE_AUTH_FAILED',
    );

    // Zero-downtime key rotation (v1 -> v2) via ORG_ADMIN:
    const rotate1 = await apiFetch(hostUrl, '/api/v1/orgs/org-alpha/keys/rotate', {
      method: 'POST',
      token: alphaAdminToken,
      body: { reencrypt: false },
    });
    assert.equal(rotate1.status, 200);
    assert.equal(rotate1.body.previousVersion, 1);
    assert.equal(rotate1.body.activeVersion, 2);

    // Existing v1 record STILL decrypts seamlessly with zero downtime!
    const alphaReadOldAfterRotate = await apiFetch(hostUrl, '/api/v1/orgs/org-alpha/records/alpha-ocm-001', {
      token: alphaAdminToken,
    });
    assert.equal(alphaReadOldAfterRotate.status, 200);
    assert.equal(alphaReadOldAfterRotate.body.keyVersion, 1);
    assert.deepEqual(alphaReadOldAfterRotate.body.payload, alphaSecretPayload);

    // New record writes under keyVersion === 2 while org-beta remains independently at v1!
    const alphaWriteV2 = await apiFetch(hostUrl, '/api/v1/orgs/org-alpha/records', {
      method: 'POST',
      token: alphaOpToken,
      body: { recordId: 'alpha-ocm-002', schema: '$OCM', payload: { epoch: '2026-12-10T18:00:00Z' } },
    });
    assert.equal(alphaWriteV2.status, 201);
    assert.equal(alphaWriteV2.body.keyVersion, 2);

    const betaKeyStatus = await apiFetch(hostUrl, '/api/v1/orgs/org-beta/keys/status', { token: betaAdminToken });
    assert.equal(betaKeyStatus.status, 200);
    assert.equal(betaKeyStatus.body.activeVersion, 1);

    // Eager re-encryption rotation (v2 -> v3): all org-alpha stored envelopes upgrade to v3!
    const rotate2 = await apiFetch(hostUrl, '/api/v1/orgs/org-alpha/keys/rotate', {
      method: 'POST',
      token: alphaAdminToken,
      body: { reencrypt: true },
    });
    assert.equal(rotate2.status, 200);
    assert.equal(rotate2.body.activeVersion, 3);
    assert.equal(rotate2.body.reencryptedCount, 3);
    assert.equal(host.inspectRawEncryptedEnvelope('org-alpha', 'alpha-ocm-001').keyVersion, 3);
    const alphaReadAfterReencrypt = await apiFetch(hostUrl, '/api/v1/orgs/org-alpha/records/alpha-ocm-001', {
      token: alphaAdminToken,
    });
    assert.equal(alphaReadAfterReencrypt.status, 200);
    assert.deepEqual(alphaReadAfterReencrypt.body.payload, alphaSecretPayload);

    // -----------------------------------------------------------------------
    // D. TAMPER-EVIDENT SHA-256 HASH-CHAINED & ED25519-SIGNED AUDIT LOG PROOF
    // -----------------------------------------------------------------------

    const alphaAuditRes = await apiFetch(hostUrl, '/api/v1/orgs/org-alpha/audit', { token: alphaAdminToken });
    assert.equal(alphaAuditRes.status, 200);
    assert.equal(alphaAuditRes.body.verification.valid, true);
    const alphaEntries = alphaAuditRes.body.entries;
    assert.ok(alphaEntries.length >= 10);
    assert.equal(alphaEntries[0].prevHash, GENESIS_AUDIT_HASH);

    // Verify expected event types recorded in org-alpha's audit chain (and zero org-beta events).
    const alphaEventTypes = new Set(alphaEntries.map((e) => e.eventType));
    assert.ok(alphaEventTypes.has('AUTH_OIDC_LOGIN'));
    assert.ok(alphaEventTypes.has('DATA_WRITE'));
    assert.ok(alphaEventTypes.has('DATA_READ'));
    assert.ok(alphaEventTypes.has('DATA_QUERY'));
    assert.ok(alphaEventTypes.has('RBAC_DECISION'));
    assert.ok(alphaEventTypes.has('ACTION_APPROVE'));
    assert.ok(alphaEventTypes.has('KEY_ROTATE'));
    assert.equal(alphaEntries.every((e) => e.orgId === 'org-alpha'), true);

    // Confirm RFC 5869 Appendix A.1 HKDF-SHA-256 test vector matches Node's HKDF primitive used by TenantKeyManager.
    const rfc5869Ikm = Buffer.from('0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b', 'hex');
    const rfc5869Salt = Buffer.from('000102030405060708090a0b0c', 'hex');
    const rfc5869Info = Buffer.from('f0f1f2f3f4f5f6f7f8f9', 'hex');
    const rfc5869Okm = Buffer.from(crypto.hkdfSync('sha256', rfc5869Ikm, rfc5869Salt, rfc5869Info, 42)).toString('hex');
    assert.equal(
      rfc5869Okm,
      '3cb25f25faacd57a90434f64d0362f2a2d2d0a90cf1a5a4c5db02d56ecc4c5bf34007208d5b887185865',
    );

    // Verify org-beta's audit chain records SAML login + cross-tenant/spoofing denials independently!
    const betaAuditRes = await apiFetch(hostUrl, '/api/v1/orgs/org-beta/audit', { token: betaAdminToken });
    assert.equal(betaAuditRes.status, 200);
    assert.equal(betaAuditRes.body.verification.valid, true);
    const betaEventTypes = new Set(betaAuditRes.body.entries.map((e) => e.eventType));
    assert.ok(betaEventTypes.has('AUTH_SAML_LOGIN'));
    assert.ok(betaEventTypes.has('CROSS_TENANT_FORBIDDEN'));
    assert.ok(betaEventTypes.has('TENANT_SPOOFING_REJECTED'));
    assert.equal(betaAuditRes.body.entries.every((e) => e.orgId === 'org-beta'), true);

    // Independent verifier using exported Ed25519 public JWK passes intact.
    const auditPublicKey = crypto.createPublicKey({ key: alphaAuditRes.body.signingPublicJwk, format: 'jwk' });
    const intactCheck = verifyAuditChain(alphaEntries, { publicKey: auditPublicKey, expectedOrgId: 'org-alpha' });
    assert.equal(intactCheck.valid, true);
    assert.equal(intactCheck.count, alphaEntries.length);

    // Tamper test 1: 1-character modification in a historical entry -> caught immediately!
    const tamperedContent = structuredClone(alphaEntries);
    tamperedContent[3].outcome = tamperedContent[3].outcome === 'ALLOW' ? 'DENY' : 'ALLOW';
    const contentCheck = verifyAuditChain(tamperedContent, { publicKey: auditPublicKey, expectedOrgId: 'org-alpha' });
    assert.equal(contentCheck.valid, false);
    assert.equal(contentCheck.failedIndex, 3);
    assert.equal(contentCheck.reason, 'ENTRY_HASH_TAMPERED');

    // Tamper test 2: Record deletion from the middle -> caught immediately!
    const deletedRecord = alphaEntries.filter((_, idx) => idx !== 2);
    const deleteCheck = verifyAuditChain(deletedRecord, { publicKey: auditPublicKey, expectedOrgId: 'org-alpha' });
    assert.equal(deleteCheck.valid, false);
    assert.equal(deleteCheck.failedIndex, 2);
    assert.equal(deleteCheck.reason, 'SEQUENCE_GAP_OR_REORDER');

    // Tamper test 3: Reordering two entries -> caught immediately!
    const reordered = structuredClone(alphaEntries);
    [reordered[1], reordered[2]] = [reordered[2], reordered[1]];
    const reorderCheck = verifyAuditChain(reordered, { publicKey: auditPublicKey, expectedOrgId: 'org-alpha' });
    assert.equal(reorderCheck.valid, false);
    assert.equal(reorderCheck.reason, 'SEQUENCE_GAP_OR_REORDER');

    // Tamper test 4: Attacker recomputes SHA-256 chain hashes after editing an entry (without Ed25519 private key) -> caught by signature check!
    const rehashed = structuredClone(alphaEntries);
    rehashed[2].actor = 'forged@alpha.space';
    for (let idx = 2; idx < rehashed.length; idx += 1) {
      rehashed[idx].prevHash = idx === 0 ? GENESIS_AUDIT_HASH : rehashed[idx - 1].entryHash;
      rehashed[idx].entryHash = computeAuditEntryHash(rehashed[idx]);
    }
    const forgedHashCheck = verifyAuditChain(rehashed, { publicKey: auditPublicKey, expectedOrgId: 'org-alpha' });
    assert.equal(forgedHashCheck.valid, false);
    assert.equal(forgedHashCheck.failedIndex, 2);
    assert.equal(forgedHashCheck.reason, 'SIGNATURE_INVALID');

    // Verify RBAC_PERMISSIONS exported & intact.
    assert.equal(Object.keys(RBAC_PERMISSIONS).length, 8);
  } finally {
    if (host) await host.close();
    await idp.close();
  }
});
