/**
 * The requester $EPM an allowlisted paid-module grant needs (module-delivery
 * gate, owner 2026-10-01: "Production, wallet-gated"; "Wallet signs grant").
 *
 * The licensing key server proves the requester holds the session ML-DSA-65
 * key through the challenge signature. For a module with ALLOWED_XPUBS it also
 * needs this EPM: signed (pure ML-DSA-65) by that same session key, carrying
 * the account xpub key, and carrying the account key's own ChainProof over the
 * version 2 statement (modules common/epm/epm_key_proof.h):
 *
 *   sdn-module-delivery-key/2\n
 *   ml-dsa-65:<3904 lowercase hex, the 1952-byte session public key>\n
 *   xpub:<account xpub>\n
 *   origin:<page origin>\n
 *   expires:<unix seconds>\n
 *
 * signed ECDSA-DER over sha256(statement) by the secp256k1 account key. A
 * copied xpub therefore cannot pass an allowlist. Version 1 statements (an
 * ed25519 session key) are refused by the key server and here.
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
  MLDSA_SEED_SIZE,
  ClassicalRefusedError,
  sign,
} from './crypto/hd-wallet';

/** The account key statement header the key server accepts (version 1 is refused). */
export const MODULE_DELIVERY_KEY_STATEMENT_HEADER = 'sdn-module-delivery-key/2';
/** The longest statement validity the key server accepts: 24 h + 5 min skew. */
export const MODULE_DELIVERY_KEY_MAX_VALIDITY_SECONDS = 24 * 3600 + 5 * 60;

/**
 * The account key's ChainProof fields, as hd-wallet `signModuleDeliveryKey`
 * returns them; `signedPayloadHex` is the version 2 statement
 * ({@link buildModuleDeliveryKeyStatement}).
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

type Json = string | number | Json[] | { [key: string]: Json };

function hex(bytes: Uint8Array): string {
  let out = '';
  for (const byte of bytes) out += byte.toString(16).padStart(2, '0');
  return out;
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
  if (options.sessionPublicKey.length !== MLDSA65_PUBLIC_KEY_SIZE) {
    throw new ClassicalRefusedError(
      `a ${options.sessionPublicKey.length}-byte session key (the statement names a ${MLDSA65_PUBLIC_KEY_SIZE}-byte ML-DSA-65 key)`,
    );
  }
  const xpub = options.accountXpub.trim();
  const origin = options.origin.trim();
  const expires = Math.trunc(options.expiresAtSeconds);
  if (!xpub || /[\r\n]/.test(xpub)) throw new Error('module delivery key statement needs a one-line account xpub');
  if (!origin || /[\r\n]/.test(origin)) throw new Error('module delivery key statement needs a one-line origin');
  if (!Number.isSafeInteger(expires) || expires <= 0) throw new Error('module delivery key statement needs a positive expiry');
  return new TextEncoder().encode(
    `${MODULE_DELIVERY_KEY_STATEMENT_HEADER}\n` +
      `ml-dsa-65:${hex(options.sessionPublicKey)}\n` +
      `xpub:${xpub}\n` +
      `origin:${origin}\n` +
      `expires:${expires}\n`,
  );
}

/**
 * Check that a wallet's ChainProof is a version 2 statement for this session
 * key and account xpub; the key server refuses anything else, so refuse it
 * before dialing. Version 1 (ed25519) statements raise ClassicalRefusedError.
 */
export function assertModuleDeliveryKeyProof(
  proof: ModuleDeliveryKeyProof,
  sessionPublicKey: Uint8Array,
): void {
  const hexPayload = proof.signedPayloadHex.trim();
  if (!/^(?:[0-9a-fA-F]{2})+$/.test(hexPayload)) {
    throw new Error('module delivery key proof statement is not hex');
  }
  const bytes = new Uint8Array(hexPayload.length / 2);
  for (let i = 0; i < bytes.length; i += 1) bytes[i] = parseInt(hexPayload.slice(i * 2, i * 2 + 2), 16);
  const statement = new TextDecoder().decode(bytes);
  if (!statement.endsWith('\n')) throw new Error('module delivery key proof statement is malformed');
  const lines = statement.slice(0, -1).split('\n');
  if (lines[0] === 'sdn-module-delivery-key/1' || (lines[1] ?? '').startsWith('ed25519:')) {
    throw new ClassicalRefusedError('a version 1 (ed25519) module delivery key statement');
  }
  if (lines.length !== 5 || lines[0] !== MODULE_DELIVERY_KEY_STATEMENT_HEADER) {
    throw new Error(`module delivery key proof statement must be ${MODULE_DELIVERY_KEY_STATEMENT_HEADER}`);
  }
  if (lines[1] !== `ml-dsa-65:${hex(sessionPublicKey)}`) {
    throw new Error('module delivery key proof names another session key');
  }
  if (lines[2] !== `xpub:${proof.accountXpub.trim()}`) {
    throw new Error('module delivery key proof names another xpub');
  }
  if (!lines[3].startsWith('origin:') || !/^expires:\d+$/.test(lines[4])) {
    throw new Error('module delivery key proof statement is malformed');
  }
}

function compareUtf16(a: string, b: string): number {
  return a < b ? -1 : a > b ? 1 : 0;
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

function contentKey(key: ContentKey): Json {
  const entry: { [k: string]: Json } = { PUBLIC_KEY: key.PUBLIC_KEY };
  if (key.XPUB) entry.XPUB = key.XPUB;
  entry.KEY_TYPE = key.KEY_TYPE;
  if (key.KEY_PATH) entry.KEY_PATH = key.KEY_PATH;
  entry.ALGORITHM = key.ALGORITHM;
  return entry;
}

/**
 * Build and sign the requester $EPM for a module-delivery challenge.
 * `signingKey` is the session ML-DSA-65 key the challenge is signed with
 * (32-byte seed, 1952-byte public key); the EPM signature is pure ML-DSA-65.
 */
export async function buildModuleDeliveryRequesterEpm(options: {
  signingKey: { privateKey: Uint8Array; publicKey: Uint8Array };
  proof: ModuleDeliveryKeyProof;
  timestampSeconds?: number;
  sizePrefixed?: boolean;
}): Promise<Uint8Array> {
  const { signingKey, proof } = options;
  if (proof.algorithm !== 'secp256k1' || proof.encoding !== 'der') {
    throw new Error('module delivery key proof must be a secp256k1 DER signature');
  }
  if (signingKey.privateKey.length !== MLDSA_SEED_SIZE || signingKey.publicKey.length !== MLDSA65_PUBLIC_KEY_SIZE) {
    throw new ClassicalRefusedError(
      `a ${signingKey.publicKey.length}-byte session signing key (module delivery requires ML-DSA-65)`,
    );
  }
  assertModuleDeliveryKeyProof(proof, signingKey.publicKey);
  const timestamp = Math.floor(options.timestampSeconds ?? Date.now() / 1000);
  const sessionKey: ContentKey = {
    PUBLIC_KEY: hex(signingKey.publicKey),
    KEY_TYPE: 'Signing',
    ALGORITHM: 'ml-dsa-65',
  };
  const accountKey: ContentKey = {
    PUBLIC_KEY: proof.publicKeyHex,
    XPUB: proof.accountXpub,
    KEY_TYPE: 'Signing',
    KEY_PATH: proof.keyPath,
    ALGORITHM: 'secp256k1',
  };
  const chainProof = {
    PUBLIC_KEY: proof.publicKeyHex,
    KEY_PATH: proof.keyPath,
    SIGNATURE: proof.signatureHex,
    SIGNED_PAYLOAD: proof.signedPayloadHex,
    ALGORITHM: proof.algorithm,
    ENCODING: proof.encoding,
  };
  const content: Json = {
    KEYS: [contentKey(sessionKey), contentKey(accountKey)],
    ENTITY_TYPE: 'User',
    SIGNATURE_TIMESTAMP: timestamp,
    SIGNATURE_ALGORITHM: 'ml-dsa-65',
    CHAIN_PROOFS: [chainProof],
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
  epm.CHAIN_PROOFS = [
    new ChainProofT(
      null,
      null,
      chainProof.PUBLIC_KEY,
      chainProof.KEY_PATH,
      chainProof.SIGNATURE,
      chainProof.SIGNED_PAYLOAD,
      chainProof.ALGORITHM,
      chainProof.ENCODING,
    ),
  ];
  const builder = new flatbuffers.Builder(8192);
  if (options.sizePrefixed) {
    builder.finishSizePrefixed(epm.pack(builder), '$EPM');
  } else {
    builder.finish(epm.pack(builder), '$EPM');
  }
  return builder.asUint8Array().slice();
}
