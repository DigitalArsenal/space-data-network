/**
 * The requester $EPM an allowlisted paid-module grant needs (module-delivery
 * gate, owner 2026-10-01: "Production, wallet-gated"; "Wallet signs grant").
 *
 * The licensing key server proves the requester holds the session ML-DSA-65
 * key through the challenge signature. For a module with ALLOWED_XPUBS it also
 * needs this EPM: signed (pure ML-DSA-65) by that same session key, carrying
 * the account xpub key, and carrying the account key's ChainProof(s) matching
 * modules/common/epm/epm_key_proof.cpp:
 *
 * 1. Direct session lease (5 LF-terminated lines, wallet secp256k1 ECDSA-DER):
 *      sdn-module-delivery-key/2\n
 *      ml-dsa-65:<3904 lowercase hex, the 1952-byte session public key>\n
 *      xpub:<account xpub>\n
 *      origin:<page origin>\n
 *      expires:<unix seconds>\n
 *
 * 2. Direct wallet-signed module-scoped scenario lease (6 LF-terminated lines,
 *    wallet secp256k1 ECDSA-DER):
 *      sdn-module-delivery-key/3\n
 *      ml-dsa-65:<3904 lowercase hex, the 1952-byte temporary public key>\n
 *      xpub:<author account xpub>\n
 *      origin:<page origin>\n
 *      expires:<unix seconds>\n
 *      modules:<sorted, deduped, comma-separated module IDs>\n
 *
 * 3. Zero-prompt session-delegated scenario lease (ChainProof B, pure ML-DSA-65
 *    by the author's wallet-authorized session key, chained to ChainProof A /2):
 *      sdn-module-delivery-delegation/1\n
 *      ml-dsa-65:<3904 lowercase hex, the 1952-byte temporary public key>\n
 *      xpub:<author account xpub>\n
 *      origin:<page origin>\n
 *      expires:<unix seconds>\n
 *      modules:<sorted, deduped, comma-separated module IDs>\n
 *
 * Version 1 statements (an ed25519 session key) are refused by the key server
 * and here.
 *
 * The signed bytes are the RFC 8785 (JCS) canonical JSON of the EPM content,
 * built exactly as modules/common/epm/epm_content.cpp builds it.
 */
import * as flatbuffers from 'flatbuffers';
import { ChainProofT } from 'spacedatastandards.org/lib/js/EPM/ChainProof.js';
import { CryptoKeyT } from 'spacedatastandards.org/lib/js/EPM/CryptoKey.js';
import { EPMT } from 'spacedatastandards.org/lib/js/EPM/EPM.js';
import { EntityType } from 'spacedatastandards.org/lib/js/EPM/EntityType.js';
import { KeyType } from 'spacedatastandards.org/lib/js/EPM/KeyType.js';
import {
  MLDSA65_PUBLIC_KEY_SIZE,
  MLDSA65_SIGNATURE_SIZE,
  MLDSA_SEED_SIZE,
  ClassicalRefusedError,
  sign,
} from './crypto/hd-wallet';

/** The account key statement header for direct session leases (version 1 is refused). */
export const MODULE_DELIVERY_KEY_STATEMENT_HEADER = 'sdn-module-delivery-key/2';
/** The account key statement header for direct wallet-signed module-scoped scenario leases. */
export const MODULE_DELIVERY_KEY_STATEMENT_V3_HEADER = 'sdn-module-delivery-key/3';
/** ChainProof.CHAIN identifier for session-delegated scenario leases. */
export const MODULE_DELIVERY_DELEGATION_CHAIN = 'sdn-module-delivery-delegation';
/** Statement header and ChainProof.KEY_PATH for zero-prompt session-delegated scenario leases. */
export const MODULE_DELIVERY_DELEGATION_STATEMENT_HEADER = 'sdn-module-delivery-delegation/1';
/** The longest direct session statement validity the key server accepts: 24 h + 5 min skew. */
export const MODULE_DELIVERY_KEY_MAX_VALIDITY_SECONDS = 24 * 3600 + 5 * 60;
/** The longest wallet-signed module-scoped scenario lease validity: 7 d + 5 min skew. */
export const MODULE_DELIVERY_SCENARIO_LEASE_MAX_VALIDITY_SECONDS = 7 * 24 * 3600 + 5 * 60;

/**
 * The account key's ChainProof fields, as hd-wallet `signModuleDeliveryKey`
 * returns them; `signedPayloadHex` is either the version 2 statement
 * ({@link buildModuleDeliveryKeyStatement}) or the version 3 module-scoped
 * scenario lease statement ({@link moduleDeliveryKeyStatementV3}).
 */
export interface ModuleDeliveryKeyProof {
  keyPath: string;
  accountXpub: string;
  publicKeyHex: string;
  signedPayloadHex: string;
  signatureHex: string;
  algorithm: 'secp256k1';
  encoding: 'der';
}

/**
 * The author session key's ML-DSA-65 delegation ChainProof (Proof B) chaining
 * a temporary scenario signing key to the author's wallet-authorized session
 * key ({@link moduleDeliveryDelegationStatement}).
 */
export interface ModuleDeliveryDelegationProof {
  chain: typeof MODULE_DELIVERY_DELEGATION_CHAIN;
  keyPath: typeof MODULE_DELIVERY_DELEGATION_STATEMENT_HEADER;
  publicKeyHex: string;
  signedPayloadHex: string;
  signatureHex: string;
  algorithm: 'ml-dsa-65';
  encoding: 'raw-ml-dsa-65';
}

export interface ModuleDeliveryKeyStatementV3Options {
  sessionPublicKey: Uint8Array;
  accountXpub: string;
  origin: string;
  expiresAtSeconds: number;
  modules: readonly string[];
}

export interface ModuleDeliveryDelegationStatementOptions {
  delegatePublicKey: Uint8Array;
  accountXpub: string;
  origin: string;
  expiresAtSeconds: number;
  modules: readonly string[];
}

export interface SignModuleDeliveryDelegationProofOptions
  extends ModuleDeliveryDelegationStatementOptions {
  authorSigningKey: { privateKey: Uint8Array; publicKey: Uint8Array };
}

export interface BuildModuleDeliveryRequesterEpmOptions {
  signingKey: { privateKey: Uint8Array; publicKey: Uint8Array };
  proof: ModuleDeliveryKeyProof;
  delegationProof?: ModuleDeliveryDelegationProof;
  timestampSeconds?: number;
  sizePrefixed?: boolean;
}

type Json = string | number | Json[] | { [key: string]: Json };

function hex(bytes: Uint8Array): string {
  let out = '';
  for (const byte of bytes) out += byte.toString(16).padStart(2, '0');
  return out;
}

function decodeHex(value: string, label: string): Uint8Array {
  const hexPayload = value.trim();
  if (!/^(?:[0-9a-fA-F]{2})+$/.test(hexPayload)) {
    throw new Error(`${label} is not hex`);
  }
  const bytes = new Uint8Array(hexPayload.length / 2);
  for (let i = 0; i < bytes.length; i += 1) {
    bytes[i] = parseInt(hexPayload.slice(i * 2, i * 2 + 2), 16);
  }
  return bytes;
}

function compareUtf16(a: string, b: string): number {
  return a < b ? -1 : a > b ? 1 : 0;
}

function normalizeModuleDeliveryLeaseModules(
  modules: readonly string[],
  label: string,
): string[] {
  if (!Array.isArray(modules) || modules.length === 0) {
    throw new Error(`${label} needs at least one module id`);
  }
  const unique = new Set<string>();
  for (const raw of modules) {
    if (typeof raw !== 'string' || raw.length === 0) {
      throw new Error(`${label} module id must be a non-empty string`);
    }
    if (/[\s,*\x00-\x1f\x7f]/.test(raw)) {
      throw new Error(`${label} rejects invalid module id`);
    }
    unique.add(raw);
  }
  return [...unique].sort(compareUtf16);
}

function assertModulesLine(line: string, label: string): string[] {
  if (!line.startsWith('modules:')) {
    throw new Error(`${label} statement is malformed`);
  }
  const csv = line.slice('modules:'.length);
  if (!csv) {
    throw new Error(`${label} statement needs at least one module id`);
  }
  const rawIds = csv.split(',');
  const unique = new Set<string>();
  for (const id of rawIds) {
    if (!id || /[\s,*\x00-\x1f\x7f]/.test(id)) {
      throw new Error(`${label} statement contains an invalid module id`);
    }
    unique.add(id);
  }
  return [...unique].sort(compareUtf16);
}

function originHost(origin: string): string {
  const scheme = origin.indexOf('://');
  if (scheme < 0) return '';
  const start = scheme + 3;
  let end = start;
  while (end < origin.length && origin[end] !== ':' && origin[end] !== '/') end += 1;
  return origin.slice(start, end).toLowerCase();
}

function validateStatementCommonFields(options: {
  publicKey: Uint8Array;
  accountXpub: string;
  origin: string;
  expiresAtSeconds: number;
  label: string;
  requireOriginHost?: boolean;
}): {
  publicKeyHex: string;
  xpub: string;
  origin: string;
  expires: number;
} {
  if (options.publicKey.length !== MLDSA65_PUBLIC_KEY_SIZE) {
    throw new ClassicalRefusedError(
      `a ${options.publicKey.length}-byte session key (the statement names a ${MLDSA65_PUBLIC_KEY_SIZE}-byte ML-DSA-65 key)`,
    );
  }
  const xpub = options.accountXpub.trim();
  const origin = options.origin.trim();
  const expires = Math.trunc(options.expiresAtSeconds);
  if (!xpub || /[\r\n]/.test(xpub)) throw new Error(`${options.label} needs a one-line account xpub`);
  if (!origin || /[\r\n]/.test(origin)) throw new Error(`${options.label} needs a one-line origin`);
  if (options.requireOriginHost && !originHost(origin)) {
    throw new Error(`${options.label} needs a valid origin URL`);
  }
  if (!Number.isSafeInteger(expires) || expires <= 0) {
    throw new Error(`${options.label} needs a positive expiry`);
  }
  return {
    publicKeyHex: hex(options.publicKey),
    xpub,
    origin,
    expires,
  };
}

/**
 * The exact version 2 account key statement bytes (five LF-terminated lines)
 * the wallet's secp256k1 account key signs for an ML-DSA-65 session key.
 */
export function buildModuleDeliveryKeyStatement(options: {
  sessionPublicKey: Uint8Array;
  accountXpub: string;
  origin: string;
  expiresAtSeconds: number;
}): Uint8Array {
  const { publicKeyHex, xpub, origin, expires } = validateStatementCommonFields({
    publicKey: options.sessionPublicKey,
    accountXpub: options.accountXpub,
    origin: options.origin,
    expiresAtSeconds: options.expiresAtSeconds,
    label: 'module delivery key statement',
  });
  return new TextEncoder().encode(
    `${MODULE_DELIVERY_KEY_STATEMENT_HEADER}\n` +
      `ml-dsa-65:${publicKeyHex}\n` +
      `xpub:${xpub}\n` +
      `origin:${origin}\n` +
      `expires:${expires}\n`,
  );
}

/**
 * The exact version 3 account key statement bytes (six LF-terminated lines)
 * the wallet's secp256k1 account key signs for a direct module-scoped scenario
 * lease. Rejects empty `modules`, wildcards (`*`), and module IDs containing
 * whitespace, newlines, or commas; module IDs are canonically sorted and
 * deduplicated.
 */
export function moduleDeliveryKeyStatementV3(
  options: ModuleDeliveryKeyStatementV3Options,
): Uint8Array {
  const { publicKeyHex, xpub, origin, expires } = validateStatementCommonFields({
    publicKey: options.sessionPublicKey,
    accountXpub: options.accountXpub,
    origin: options.origin,
    expiresAtSeconds: options.expiresAtSeconds,
    label: 'module delivery key v3 statement',
    requireOriginHost: true,
  });
  const modules = normalizeModuleDeliveryLeaseModules(
    options.modules,
    'module delivery key v3 statement',
  );
  return new TextEncoder().encode(
    `${MODULE_DELIVERY_KEY_STATEMENT_V3_HEADER}\n` +
      `ml-dsa-65:${publicKeyHex}\n` +
      `xpub:${xpub}\n` +
      `origin:${origin}\n` +
      `expires:${expires}\n` +
      `modules:${modules.join(',')}\n`,
  );
}

/**
 * The exact delegation statement bytes (six LF-terminated lines) the author's
 * wallet-authorized session ML-DSA-65 key signs to delegate module-scoped
 * access to a temporary scenario ML-DSA-65 key without a wallet prompt.
 * Rejects empty `modules`, wildcards (`*`), and module IDs containing
 * whitespace, newlines, or commas; module IDs are canonically sorted and
 * deduplicated.
 */
export function moduleDeliveryDelegationStatement(
  options: ModuleDeliveryDelegationStatementOptions,
): Uint8Array {
  const { publicKeyHex, xpub, origin, expires } = validateStatementCommonFields({
    publicKey: options.delegatePublicKey,
    accountXpub: options.accountXpub,
    origin: options.origin,
    expiresAtSeconds: options.expiresAtSeconds,
    label: 'module delivery delegation statement',
    requireOriginHost: true,
  });
  const modules = normalizeModuleDeliveryLeaseModules(
    options.modules,
    'module delivery delegation statement',
  );
  return new TextEncoder().encode(
    `${MODULE_DELIVERY_DELEGATION_STATEMENT_HEADER}\n` +
      `ml-dsa-65:${publicKeyHex}\n` +
      `xpub:${xpub}\n` +
      `origin:${origin}\n` +
      `expires:${expires}\n` +
      `modules:${modules.join(',')}\n`,
  );
}

/**
 * Sign a zero-prompt session-delegated scenario lease ChainProof (Proof B)
 * using the author's ML-DSA-65 session key. The returned proof pairs with the
 * author's existing `sdn-module-delivery-key/2` wallet proof (Proof A) inside
 * {@link buildModuleDeliveryRequesterEpm}.
 */
export async function signModuleDeliveryDelegationProof(
  options: SignModuleDeliveryDelegationProofOptions,
): Promise<ModuleDeliveryDelegationProof> {
  const {
    authorSigningKey,
    delegatePublicKey,
    accountXpub,
    origin,
    expiresAtSeconds,
    modules,
  } = options;
  if (
    authorSigningKey.privateKey.length !== MLDSA_SEED_SIZE ||
    authorSigningKey.publicKey.length !== MLDSA65_PUBLIC_KEY_SIZE
  ) {
    throw new ClassicalRefusedError(
      `a ${authorSigningKey.publicKey.length}-byte author session signing key (delegation requires ML-DSA-65)`,
    );
  }
  const statementBytes = moduleDeliveryDelegationStatement({
    delegatePublicKey,
    accountXpub,
    origin,
    expiresAtSeconds,
    modules,
  });
  const signature = await sign(authorSigningKey.privateKey, statementBytes);
  if (signature.length !== MLDSA65_SIGNATURE_SIZE) {
    throw new Error(
      `module delivery delegation signature must be ${MLDSA65_SIGNATURE_SIZE} bytes, got ${signature.length}`,
    );
  }
  return {
    chain: MODULE_DELIVERY_DELEGATION_CHAIN,
    keyPath: MODULE_DELIVERY_DELEGATION_STATEMENT_HEADER,
    publicKeyHex: hex(authorSigningKey.publicKey),
    signedPayloadHex: hex(statementBytes),
    signatureHex: hex(signature),
    algorithm: 'ml-dsa-65',
    encoding: 'raw-ml-dsa-65',
  };
}

/**
 * Check that a wallet's ChainProof is a version 2 (direct session) or version 3
 * (wallet-signed module-scoped scenario lease) statement for this session key
 * and account xpub; the key server refuses anything else, so refuse it before
 * dialing. Version 1 (ed25519) statements raise ClassicalRefusedError.
 */
export function assertModuleDeliveryKeyProof(
  proof: ModuleDeliveryKeyProof,
  sessionPublicKey: Uint8Array,
  options?: { allowV3?: boolean },
): void {
  if (sessionPublicKey.length !== MLDSA65_PUBLIC_KEY_SIZE) {
    throw new ClassicalRefusedError(
      `a ${sessionPublicKey.length}-byte session key (module delivery requires ML-DSA-65)`,
    );
  }
  const bytes = decodeHex(proof.signedPayloadHex, 'module delivery key proof statement');
  const statement = new TextDecoder().decode(bytes);
  if (!statement.endsWith('\n')) throw new Error('module delivery key proof statement is malformed');
  const lines = statement.slice(0, -1).split('\n');
  if (lines[0] === 'sdn-module-delivery-key/1' || (lines[1] ?? '').startsWith('ed25519:')) {
    throw new ClassicalRefusedError('a version 1 (ed25519) module delivery key statement');
  }
  const allowV3 = options?.allowV3 !== false;
  const isV2 = lines.length === 5 && lines[0] === MODULE_DELIVERY_KEY_STATEMENT_HEADER;
  const isV3 = allowV3 && lines.length === 6 && lines[0] === MODULE_DELIVERY_KEY_STATEMENT_V3_HEADER;
  if (!isV2 && !isV3) {
    throw new Error(
      allowV3
        ? `module delivery key proof statement must be ${MODULE_DELIVERY_KEY_STATEMENT_HEADER} or ${MODULE_DELIVERY_KEY_STATEMENT_V3_HEADER}`
        : `module delivery key proof statement must be ${MODULE_DELIVERY_KEY_STATEMENT_HEADER}`,
    );
  }
  if (lines[1] !== `ml-dsa-65:${hex(sessionPublicKey)}`) {
    throw new Error('module delivery key proof names another session key');
  }
  if (lines[2] !== `xpub:${proof.accountXpub.trim()}`) {
    throw new Error('module delivery key proof names another xpub');
  }
  if (
    !lines[3].startsWith('origin:') ||
    lines[3].length <= 'origin:'.length ||
    /\r/.test(lines[3]) ||
    !/^expires:\d+$/.test(lines[4]) ||
    Number(lines[4].slice('expires:'.length)) <= 0
  ) {
    throw new Error('module delivery key proof statement is malformed');
  }
  if (isV3) {
    if (!originHost(lines[3].slice('origin:'.length))) {
      throw new Error('module delivery key proof origin is malformed');
    }
    assertModulesLine(lines[5], 'module delivery key proof');
  }
}

function parseStatementOriginAndExpiry(
  signedPayloadHex: string,
  label: string,
): { originHost: string; expiresAtSeconds: number } {
  const statement = new TextDecoder().decode(decodeHex(signedPayloadHex, label));
  const lines = statement.slice(0, -1).split('\n');
  return {
    originHost: originHost(lines[3].slice('origin:'.length)),
    expiresAtSeconds: Number(lines[4].slice('expires:'.length)),
  };
}

/**
 * Check that a delegation ChainProof (Proof B) is a well-formed
 * `sdn-module-delivery-delegation/1` ML-DSA-65 proof authorizing
 * `delegatePublicKey` for `accountXpub` and an explicit non-wildcard module set.
 */
export function assertModuleDeliveryDelegationProof(
  delegationProof: ModuleDeliveryDelegationProof,
  options: {
    delegatePublicKey: Uint8Array;
    accountXpub?: string;
  },
): void {
  if (options.delegatePublicKey.length !== MLDSA65_PUBLIC_KEY_SIZE) {
    throw new ClassicalRefusedError(
      `a ${options.delegatePublicKey.length}-byte delegate key (module delivery requires ML-DSA-65)`,
    );
  }
  if (delegationProof.chain !== MODULE_DELIVERY_DELEGATION_CHAIN) {
    throw new Error(
      `module delivery delegation proof chain must be ${MODULE_DELIVERY_DELEGATION_CHAIN}`,
    );
  }
  if (delegationProof.keyPath !== MODULE_DELIVERY_DELEGATION_STATEMENT_HEADER) {
    throw new Error(
      `module delivery delegation proof keyPath must be ${MODULE_DELIVERY_DELEGATION_STATEMENT_HEADER}`,
    );
  }
  if (delegationProof.algorithm !== 'ml-dsa-65' || delegationProof.encoding !== 'raw-ml-dsa-65') {
    throw new Error('module delivery delegation proof must be a raw ML-DSA-65 signature');
  }
  const authorPubKey = decodeHex(
    delegationProof.publicKeyHex,
    'module delivery delegation proof public key',
  );
  if (authorPubKey.length === 32 || authorPubKey.length === 33 || authorPubKey.length === 65) {
    throw new ClassicalRefusedError(
      `a ${authorPubKey.length}-byte delegation author key (module delivery requires ML-DSA-65)`,
    );
  }
  if (authorPubKey.length !== MLDSA65_PUBLIC_KEY_SIZE) {
    throw new Error(
      `module delivery delegation proof public key must be ${MLDSA65_PUBLIC_KEY_SIZE} bytes`,
    );
  }
  const signatureBytes = decodeHex(
    delegationProof.signatureHex,
    'module delivery delegation proof signature',
  );
  if (signatureBytes.length === 64) {
    throw new ClassicalRefusedError('a 64-byte classical delegation signature');
  }
  if (signatureBytes.length !== MLDSA65_SIGNATURE_SIZE) {
    throw new Error(
      `module delivery delegation proof signature must be ${MLDSA65_SIGNATURE_SIZE} bytes`,
    );
  }
  const bytes = decodeHex(
    delegationProof.signedPayloadHex,
    'module delivery delegation proof statement',
  );
  const statement = new TextDecoder().decode(bytes);
  if (!statement.endsWith('\n')) {
    throw new Error('module delivery delegation proof statement is malformed');
  }
  const lines = statement.slice(0, -1).split('\n');
  if ((lines[1] ?? '').startsWith('ed25519:')) {
    throw new ClassicalRefusedError('an ed25519 module delivery delegation statement');
  }
  if (lines.length !== 6 || lines[0] !== MODULE_DELIVERY_DELEGATION_STATEMENT_HEADER) {
    throw new Error(
      `module delivery delegation proof statement must be ${MODULE_DELIVERY_DELEGATION_STATEMENT_HEADER}`,
    );
  }
  if (lines[1] !== `ml-dsa-65:${hex(options.delegatePublicKey)}`) {
    throw new Error('module delivery delegation proof names another delegate key');
  }
  if (options.accountXpub !== undefined) {
    if (lines[2] !== `xpub:${options.accountXpub.trim()}`) {
      throw new Error('module delivery delegation proof names another xpub');
    }
  } else if (!lines[2].startsWith('xpub:') || lines[2].length <= 'xpub:'.length || /\r/.test(lines[2])) {
    throw new Error('module delivery delegation proof statement is malformed');
  }
  if (
    !lines[3].startsWith('origin:') ||
    lines[3].length <= 'origin:'.length ||
    /\r/.test(lines[3]) ||
    !originHost(lines[3].slice('origin:'.length)) ||
    !/^expires:\d+$/.test(lines[4]) ||
    Number(lines[4].slice('expires:'.length)) <= 0
  ) {
    throw new Error('module delivery delegation proof statement is malformed');
  }
  assertModulesLine(lines[5], 'module delivery delegation proof');
}

/** RFC 8785 for the values an EPM carries: strings, integers, arrays, objects. */
function canonicalJson(value: Json): string {
  if (Array.isArray(value)) return `[${value.map(canonicalJson).join(',')}]`;
  if (typeof value === 'object') {
    const keys = Object.keys(value).sort(compareUtf16);
    return `{${keys.map((key) => `${JSON.stringify(key)}:${canonicalJson(value[key])}`).join(',')}}`;
  }
  return JSON.stringify(value);
}

interface ContentKey {
  PUBLIC_KEY: string;
  XPUB?: string;
  KEY_TYPE: 'Signing';
  KEY_PATH?: string;
  ALGORITHM: string;
}

interface ContentChainProof {
  CHAIN?: string;
  PUBLIC_KEY: string;
  KEY_PATH: string;
  SIGNATURE: string;
  SIGNED_PAYLOAD: string;
  ALGORITHM: string;
  ENCODING: string;
}

function contentKey(key: ContentKey): Json {
  const entry: { [k: string]: Json } = { PUBLIC_KEY: key.PUBLIC_KEY };
  if (key.XPUB) entry.XPUB = key.XPUB;
  entry.KEY_TYPE = key.KEY_TYPE;
  if (key.KEY_PATH) entry.KEY_PATH = key.KEY_PATH;
  entry.ALGORITHM = key.ALGORITHM;
  return entry;
}

function contentChainProof(proof: ContentChainProof): Json {
  const entry: { [k: string]: Json } = {};
  if (proof.CHAIN) entry.CHAIN = proof.CHAIN;
  entry.PUBLIC_KEY = proof.PUBLIC_KEY;
  entry.KEY_PATH = proof.KEY_PATH;
  entry.SIGNATURE = proof.SIGNATURE;
  entry.SIGNED_PAYLOAD = proof.SIGNED_PAYLOAD;
  entry.ALGORITHM = proof.ALGORITHM;
  entry.ENCODING = proof.ENCODING;
  return entry;
}

/**
 * Build and sign the requester $EPM for a module-delivery challenge.
 * `signingKey` is the ML-DSA-65 key the challenge is signed with (32-byte
 * seed, 1952-byte public key); the EPM signature is pure ML-DSA-65.
 *
 * Supports all three proof shapes accepted by `common/epm/epm_key_proof.cpp`:
 * - Direct session lease (`sdn-module-delivery-key/2`, `CHAIN_PROOFS = [proof]`).
 * - Direct wallet-signed scenario lease (`sdn-module-delivery-key/3`, `CHAIN_PROOFS = [proof]`).
 * - Zero-prompt session-delegated scenario lease (`sdn-module-delivery-delegation/1`,
 *   `CHAIN_PROOFS = [proof, delegationProof]`, where `proof` is the author's `/2`
 *   wallet proof for `delegationProof.publicKeyHex` and `delegationProof`
 *   delegates to `signingKey.publicKey`).
 */
export async function buildModuleDeliveryRequesterEpm(
  options: BuildModuleDeliveryRequesterEpmOptions,
): Promise<Uint8Array> {
  const { signingKey, proof, delegationProof } = options;
  if (proof.algorithm !== 'secp256k1' || proof.encoding !== 'der') {
    throw new Error('module delivery key proof must be a secp256k1 DER signature');
  }
  if (
    signingKey.privateKey.length !== MLDSA_SEED_SIZE ||
    signingKey.publicKey.length !== MLDSA65_PUBLIC_KEY_SIZE
  ) {
    throw new ClassicalRefusedError(
      `a ${signingKey.publicKey.length}-byte session signing key (module delivery requires ML-DSA-65)`,
    );
  }

  const parentChainProof: ContentChainProof = {
    PUBLIC_KEY: proof.publicKeyHex.trim(),
    KEY_PATH: proof.keyPath.trim(),
    SIGNATURE: proof.signatureHex.trim(),
    SIGNED_PAYLOAD: proof.signedPayloadHex.trim(),
    ALGORITHM: proof.algorithm,
    ENCODING: proof.encoding,
  };
  const chainProofs: ContentChainProof[] = [parentChainProof];

  if (delegationProof) {
    assertModuleDeliveryDelegationProof(delegationProof, {
      delegatePublicKey: signingKey.publicKey,
      accountXpub: proof.accountXpub,
    });
    const authorSessionPublicKey = decodeHex(
      delegationProof.publicKeyHex,
      'module delivery delegation proof public key',
    );
    assertModuleDeliveryKeyProof(proof, authorSessionPublicKey, { allowV3: false });
    const parentMeta = parseStatementOriginAndExpiry(
      proof.signedPayloadHex,
      'module delivery key proof statement',
    );
    const delMeta = parseStatementOriginAndExpiry(
      delegationProof.signedPayloadHex,
      'module delivery delegation proof statement',
    );
    if (!parentMeta.originHost || !delMeta.originHost || delMeta.originHost !== parentMeta.originHost) {
      throw new Error('module delivery delegation proof is for another origin');
    }
    if (delMeta.expiresAtSeconds > parentMeta.expiresAtSeconds) {
      throw new Error('module delivery delegation proof outlives account key proof');
    }
    chainProofs.push({
      CHAIN: delegationProof.chain,
      PUBLIC_KEY: delegationProof.publicKeyHex.trim().toLowerCase(),
      KEY_PATH: delegationProof.keyPath,
      SIGNATURE: delegationProof.signatureHex.trim().toLowerCase(),
      SIGNED_PAYLOAD: delegationProof.signedPayloadHex.trim().toLowerCase(),
      ALGORITHM: delegationProof.algorithm,
      ENCODING: delegationProof.encoding,
    });
  } else {
    assertModuleDeliveryKeyProof(proof, signingKey.publicKey);
  }

  const timestamp = Math.floor(options.timestampSeconds ?? Date.now() / 1000);
  if (!Number.isSafeInteger(timestamp) || timestamp <= 0) {
    throw new Error('module delivery requester EPM needs a positive timestamp');
  }
  const sessionKey: ContentKey = {
    PUBLIC_KEY: hex(signingKey.publicKey),
    KEY_TYPE: 'Signing',
    ALGORITHM: 'ml-dsa-65',
  };
  const accountKey: ContentKey = {
    PUBLIC_KEY: proof.publicKeyHex.trim(),
    XPUB: proof.accountXpub.trim(),
    KEY_TYPE: 'Signing',
    KEY_PATH: proof.keyPath.trim(),
    ALGORITHM: 'secp256k1',
  };
  const content: Json = {
    KEYS: [contentKey(sessionKey), contentKey(accountKey)],
    ENTITY_TYPE: 'User',
    SIGNATURE_TIMESTAMP: timestamp,
    SIGNATURE_ALGORITHM: 'ml-dsa-65',
    CHAIN_PROOFS: chainProofs.map(contentChainProof),
  };
  const signature = await sign(
    signingKey.privateKey,
    new TextEncoder().encode(canonicalJson(content)),
  );

  const epm = new EPMT();
  epm.KEYS = [sessionKey, accountKey].map(
    (key) =>
      new CryptoKeyT(
        key.PUBLIC_KEY,
        key.XPUB ?? null,
        null,
        null,
        null,
        null,
        KeyType.Signing,
        key.KEY_PATH ?? null,
        key.ALGORITHM,
        null,
      ),
  );
  epm.ENTITY_TYPE = EntityType.User;
  epm.SIGNATURE_TIMESTAMP = BigInt(timestamp);
  epm.SIGNATURE_ALGORITHM = 'ml-dsa-65';
  epm.SIGNATURE = hex(signature);
  epm.CHAIN_PROOFS = chainProofs.map(
    (cp) =>
      new ChainProofT(
        cp.CHAIN ?? null,
        null,
        cp.PUBLIC_KEY,
        cp.KEY_PATH,
        cp.SIGNATURE,
        cp.SIGNED_PAYLOAD,
        cp.ALGORITHM,
        cp.ENCODING,
      ),
  );
  const builder = new flatbuffers.Builder(delegationProof ? 49152 : 16384);
  if (options.sizePrefixed) {
    builder.finishSizePrefixed(epm.pack(builder), '$EPM');
  } else {
    builder.finish(epm.pack(builder), '$EPM');
  }
  return builder.asUint8Array().slice();
}
