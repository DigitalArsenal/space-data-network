# `@spacedatanetwork/sdn-enterprise-auth`

Zero-dependency enterprise identity management (`CAP-310`) and hosted multi-organization tenant isolation (`CAP-330`) for Space Data Network (`DigitalArsenal/spacedatanetwork-stack#761`, Parity Build-Out Package P24).

## Capabilities

### 1. Enterprise Identity Management (`src/enterprise-identity.mjs` — `CAP-310`)
- **OAuth 2.0 Authorization Code + PKCE (`RFC 6749`, `RFC 7636`)**:
  - `S256` verifier/challenge generation & constant-time verification (`BASE64URL(SHA256(ASCII(verifier)))`, verified against RFC 7636 Appendix B).
- **OpenID Connect 1.0 Core**:
  - OIDC Discovery (`/.well-known/openid-configuration`) with strict issuer validation.
  - JWKS (`/.well-known/jwks.json`) key-set loader with automatic refresh on unknown `kid` for live key rotation.
  - Cryptographic `RS256`, `ES256` (IEEE P1363), and `EdDSA` JWT verification via `node:crypto` (`iss`, `aud`, `exp`, `nbf`, `iat`, `nonce`, `kid`, rejecting `alg: "none"`, tampered signatures, expired/future tokens, wrong audience/nonce, or unknown `kid`).
  - Standard OIDC group/role/org claim extraction (`groups`, `roles`, `org_id`) mapped to canonical SDN tenant RBAC roles.
- **SAML 2.0 Web Browser SSO (`OASIS SAML 2.0 Core`, `W3C XMLDSig`, `xml-exc-c14n#`)**:
  - `<samlp:AuthnRequest>` generation and HTTP-Redirect binding (RFC 1951 raw DEFLATE + Base64).
  - Enveloped XML Digital Signature (`RSA-SHA256` / `ECDSA-SHA256`) over Exclusive-C14N `<ds:SignedInfo>` and SHA-256 `<ds:DigestValue>` over `<saml:Assertion>`, verified against a pinned trusted IdP X.509 certificate.
  - Strict enforcement of `Issuer`, `AudienceRestriction`, `NotBefore`/`NotOnOrAfter` clock-skew window, `InResponseTo`, XML Signature Wrapping (XSW) defenses, XXE/DOCTYPE rejection, and an Assertion ID anti-replay cache.

### 2. Hosted Multi-Organization Isolation (`src/multi-tenant-host.mjs` — `CAP-330`)
- **Multi-Organization Tenant Isolation Host (`createMultiTenantHost`)**:
  - Hosts multiple organizations simultaneously on a single live HTTP/JSON SDN server with partitioned storage keys, streams, subscriptions, and queries, rejecting cross-tenant access and spoofed `X-Org-Id` / `X-Tenant-Id` headers with `403 Forbidden`.
- **Least-Privilege Default-Deny RBAC**:
  - Declarative role matrix (`ORG_ADMIN`, `OPERATOR`, `ANALYST`, `VIEWER`, `SERVICE_PUBLISHER`) gating `record:read`, `record:query`, `record:publish`, `record:delete`, `stream:subscribe`, `action:approve`, `keys:manage`, and `audit:read`.
- **Per-Tenant Envelope Encryption at Rest (`RFC 5869 HKDF-SHA-256` + `AES-256-GCM`)**:
  - Isolated per-tenant DEKs derived with `info = "sdn-tenant-dek:v1:" + orgId + ":" + keyVersion` and tenant-bound AAD (`orgId || recordId || schema`), with zero-downtime key rotation (`v1 -> v2`) and optional eager re-encryption.
- **Tamper-Evident Per-Tenant Audit Log**:
  - Per-tenant SHA-256 hash chain (`entryHash = SHA256(prevHash || "\n" || canonicalEntry)`) signed with Ed25519, with an independent `verifyAuditChain` verifier detecting single-byte tampering, deletion, reordering, or cross-tenant splicing.

## Running Verification

```bash
node --test packages/sdn-enterprise-auth/test/enterprise-auth.e2e.test.mjs
```
