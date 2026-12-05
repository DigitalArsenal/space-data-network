/**
 * SDN unified cross-runtime ECIES (docs/UNIFIED_ECIES.md) — JS/browser side.
 *
 * Consumes/produces the same SDS `$ENC` header + `$KMF` payload as the Go
 * reference (sdn-server internal/ecies) and the C++/WASM path.
 *
 * POST-QUANTUM (DigitalArsenal/spacedatanetwork-stack#1629): KEY_EXCHANGE
 * X25519_MLKEM768 (3) is the network contract — $RPC and multi-recipient
 * delivery accept nothing else (eciesWrapForRecipients refuses classical
 * recipients). Byte-identical to sdn-server internal/ecies/pq.go:
 *
 *   ss     = X-Wing(X25519 + ML-KEM-768)
 *   K      = HKDF-SHA256(ikm = ss, salt = ∅, info = CONTEXT)
 *   aad    = "sdn-enc-field-v1" || 0x00 || be16(fieldID) || RECIPIENT_KEY_ID
 *   ct,tag = AES-256-GCM(K, nonce = NONCE_START (12 B), aad, plaintext)
 *
 * The classical X25519/Secp256k1 single-recipient path (HKDF-SHA256 +
 * AES-256-CTR) remains only for the module-delivery grant lane.
 *
 * All crypto goes through the wasm wallet (native/WASM crypto boundary — no
 * WebCrypto, per the repo policy).
 */

import * as flatbuffers from 'flatbuffers';
import { ENC } from 'spacedatastandards.org/lib/js/ENC/ENC.js';
import { KMF } from 'spacedatastandards.org/lib/js/KMF/KMF.js';
import {
  x25519ECDH,
  x25519PublicKey,
  secp256k1ECDH,
  secp256k1PublicKey,
  hkdfSha256,
  aesCtrDecryptWithIv,
  aesGcmEncryptWithIv,
  aesGcmDecryptWithIv,
  randomBytes,
  hybridEncapsulate,
  hybridDecapsulate,
  ClassicalRefusedError,
  X25519_SIZE,
  MLKEM768_CIPHERTEXT_SIZE,
  HYBRID_CIPHERTEXT_SIZE,
} from './crypto/hd-wallet';

const textEncoder = new TextEncoder();

/** Grant domain separator — matches the Go/C++ kGrantPayloadContext default. */
export const DEFAULT_GRANT_CONTEXT = 'space-data-network/module-delivery/grant/v1';

export enum EciesKeyExchange {
  X25519 = 0,
  Secp256k1 = 1,
  P256 = 2,
  X25519_MLKEM768 = 3,
}

/** SDS SymmetricAlgo values. */
export const AES_256_CTR = 0;
export const AES_256_GCM = 1;

/** GCM additional-data label of a post-quantum field (Go ecies.FieldAADLabel). */
export const FIELD_AAD_LABEL = 'sdn-enc-field-v1';
const GCM_NONCE_BYTES = 12;
const GCM_TAG_BYTES = 16;

/** Refuse every key exchange but X25519_MLKEM768 (Go ecies.RequirePQ). */
export function requirePQ(kx: EciesKeyExchange): void {
  if (kx !== EciesKeyExchange.X25519_MLKEM768) {
    throw new ClassicalRefusedError(`$ENC KEY_EXCHANGE ${EciesKeyExchange[kx] ?? kx}`);
  }
}

/** GCM additional data for field fieldId (Go ecies.FieldAAD). */
export function fieldAAD(fieldId: number, recipientKeyId?: Uint8Array): Uint8Array<ArrayBuffer> {
  return concat(textEncoder.encode(FIELD_AAD_LABEL), new Uint8Array([0]), be16(fieldId), recipientKeyId ?? new Uint8Array(0));
}

const KMF_KEY_BYTES_FIELD_ID = 4;
const KMF_KEY_BYTES_RECORD_INDEX = 0;
const AES_KEY_BYTES = 32;
const CTR_IV_BYTES = 16;
const CONTENT_KEY_BYTES = 32;


function be16(value: number): Uint8Array {
  return new Uint8Array([(value >> 8) & 0xff, value & 0xff]);
}
function be32(value: number): Uint8Array {
  return new Uint8Array([
    (value >>> 24) & 0xff,
    (value >>> 16) & 0xff,
    (value >>> 8) & 0xff,
    value & 0xff,
  ]);
}
function concat(...parts: Uint8Array[]): Uint8Array<ArrayBuffer> {
  let total = 0;
  for (const p of parts) total += p.length;
  const out = new Uint8Array(total);
  let off = 0;
  for (const p of parts) {
    out.set(p, off);
    off += p.length;
  }
  return out;
}

async function ecdh(
  kx: EciesKeyExchange,
  privateKey: Uint8Array,
  publicKey: Uint8Array,
): Promise<Uint8Array> {
  switch (kx) {
    case EciesKeyExchange.X25519:
      return x25519ECDH(privateKey, publicKey);
    case EciesKeyExchange.Secp256k1:
      // Raw X coordinate (RFC 5903), matching Go decred GenerateSharedSecret
      // and CryptoPP ECDH<ECP>.Agree.
      return secp256k1ECDH(privateKey, publicKey);
    default:
      throw new Error(`ecies: unsupported key exchange ${kx}`);
  }
}

/** HKDF-SHA256 with an empty salt (RFC 5869 zero-salt), matching Go/C++. */
async function hkdf(ikm: Uint8Array, info: Uint8Array, length: number): Promise<Uint8Array> {
  return hkdfSha256(ikm, new Uint8Array(0), info, length);
}

async function deriveMasterKey(shared: Uint8Array, context: string): Promise<Uint8Array> {
  return hkdf(shared, textEncoder.encode(context), AES_KEY_BYTES);
}

async function fieldCipherXOR(master: Uint8Array, data: Uint8Array): Promise<Uint8Array> {
  const fieldKey = await hkdf(
    master,
    concat(textEncoder.encode('flatbuffers-field'), be16(KMF_KEY_BYTES_FIELD_ID), be32(KMF_KEY_BYTES_RECORD_INDEX)),
    AES_KEY_BYTES,
  );
  const fieldIV = await hkdf(
    master,
    concat(textEncoder.encode('flatbuffers-iv'), be16(KMF_KEY_BYTES_FIELD_ID), be32(KMF_KEY_BYTES_RECORD_INDEX)),
    CTR_IV_BYTES,
  );
  // AES-256-CTR is its own inverse; decrypt(key, data, iv) == the XOR transform,
  // so it serves both wrap (over plaintext) and unwrap (over ciphertext).
  return aesCtrDecryptWithIv(fieldKey, data, fieldIV);
}

export interface EciesWrapResult {
  encBytes: Uint8Array;
  kmfBytes: Uint8Array;
}

/** Unwrap a content key from an `$ENC` header + `$KMF` payload. */
export async function eciesUnwrap(
  recipientPrivateKey: Uint8Array,
  encBytes: Uint8Array,
  kmfBytes: Uint8Array,
  context?: string,
): Promise<Uint8Array> {
  const header = ENC.getRootAsENC(new flatbuffers.ByteBuffer(encBytes));
  const kx = header.KEY_EXCHANGE() as number as EciesKeyExchange;
  if (kx === EciesKeyExchange.X25519_MLKEM768) {
    const h = headerFromENC(header);
    if (context && h.context !== context) throw new Error(`ecies: sealed for "${h.context}", not "${context}"`);
    const wrapped = KMF.getRootAsKMF(new flatbuffers.ByteBuffer(kmfBytes)).keyBytesArray();
    if (!wrapped || wrapped.length !== CONTENT_KEY_BYTES) {
      throw new Error(`ecies: KMF KEY_BYTES must be ${CONTENT_KEY_BYTES} bytes`);
    }
    return openFieldPQ(recipientPrivateKey, h, new Uint8Array(wrapped), KMF_KEY_BYTES_FIELD_ID);
  }
  const ephPub = header.ephemeralPublicKeyArray();
  if (!ephPub || ephPub.length === 0) {
    throw new Error('ecies: ENC missing ephemeral public key');
  }
  const shared = await ecdh(kx, recipientPrivateKey, ephPub);
  const ctx = context ?? header.CONTEXT() ?? DEFAULT_GRANT_CONTEXT;
  const master = await deriveMasterKey(shared, ctx);

  const km = KMF.getRootAsKMF(new flatbuffers.ByteBuffer(kmfBytes));
  const wrapped = km.keyBytesArray();
  if (!wrapped || wrapped.length !== CONTENT_KEY_BYTES) {
    throw new Error(`ecies: KMF KEY_BYTES must be ${CONTENT_KEY_BYTES} bytes`);
  }
  return fieldCipherXOR(master, new Uint8Array(wrapped));
}

/** Wrap a 32-byte content key for a recipient, producing `$ENC` + `$KMF`. */
export async function eciesWrap(
  recipientPublicKey: Uint8Array,
  contentKey: Uint8Array,
  options: {
    keyExchange: EciesKeyExchange;
    context?: string;
    ephemeralPrivateKey?: Uint8Array;
    recipientKeyId?: Uint8Array;
    nonceStart?: Uint8Array;
    /** 64 B: makes a post-quantum wrap deterministic, for known-answer tests only. */
    encapsulationSeed?: Uint8Array;
  },
): Promise<EciesWrapResult> {
  if (contentKey.length !== CONTENT_KEY_BYTES) {
    throw new Error(`ecies: content key must be ${CONTENT_KEY_BYTES} bytes`);
  }
  const context = options.context ?? DEFAULT_GRANT_CONTEXT;

  if (options.keyExchange === EciesKeyExchange.X25519_MLKEM768) {
    const { header, ciphertext } = await sealFieldPQ(recipientPublicKey, contentKey, KMF_KEY_BYTES_FIELD_ID, {
      context,
      recipientKeyId: options.recipientKeyId,
      encapsulationSeed: options.encapsulationSeed,
      nonceStart: options.nonceStart,
    });
    return { encBytes: buildENC(header), kmfBytes: buildKMFBytes(ciphertext) };
  }

  let ephPriv: Uint8Array;
  let ephPub: Uint8Array;
  switch (options.keyExchange) {
    case EciesKeyExchange.X25519:
      ephPriv = options.ephemeralPrivateKey ?? randomBytes(32);
      ephPub = await x25519PublicKey(ephPriv);
      break;
    case EciesKeyExchange.Secp256k1:
      ephPriv = options.ephemeralPrivateKey ?? randomBytes(32);
      ephPub = await secp256k1PublicKey(ephPriv);
      break;
    default:
      throw new Error(`ecies: wrap unsupported key exchange ${options.keyExchange}`);
  }

  const shared = await ecdh(options.keyExchange, ephPriv, recipientPublicKey);
  const master = await deriveMasterKey(shared, context);
  const wrapped = await fieldCipherXOR(master, new Uint8Array(contentKey));

  const nonceStart = options.nonceStart ?? randomBytes(12);

  const encBuilder = new flatbuffers.Builder(128);
  const ephOff = ENC.createEphemeralPublicKeyVector(encBuilder, ephPub);
  const nonceOff = ENC.createNonceStartVector(encBuilder, nonceStart);
  const ridOff = options.recipientKeyId
    ? ENC.createRecipientKeyIdVector(encBuilder, options.recipientKeyId)
    : 0;
  const ctxOff = encBuilder.createString(context);
  ENC.startENC(encBuilder);
  ENC.addVersion(encBuilder, 1);
  ENC.addKeyExchange(encBuilder, options.keyExchange as number);
  ENC.addSymmetric(encBuilder, 0 /* AES_256_CTR */);
  ENC.addKeyDerivation(encBuilder, 0 /* HKDF_SHA256 */);
  ENC.addEphemeralPublicKey(encBuilder, ephOff);
  ENC.addNonceStart(encBuilder, nonceOff);
  if (ridOff) ENC.addRecipientKeyId(encBuilder, ridOff);
  ENC.addContext(encBuilder, ctxOff);
  ENC.finishENCBuffer(encBuilder, ENC.endENC(encBuilder));

  return {
    encBytes: encBuilder.asUint8Array().slice(),
    kmfBytes: buildKMFBytes(wrapped),
  };
}

function buildKMFBytes(wrapped: Uint8Array): Uint8Array {
  const kmfBuilder = new flatbuffers.Builder(128);
  const keyOff = KMF.createKeyBytesVector(kmfBuilder, wrapped);
  KMF.startKMF(kmfBuilder);
  KMF.addKeyBytes(kmfBuilder, keyOff);
  KMF.finishKMFBuffer(kmfBuilder, KMF.endKMF(kmfBuilder));
  return kmfBuilder.asUint8Array().slice();
}

/** One wrap target for a one-to-many content-key delivery. */
export interface EciesRecipient {
  /** The 1216-byte X25519+ML-KEM-768 public key: one-to-many delivery is post-quantum only (#1629). */
  publicKey: Uint8Array;
  keyExchange: EciesKeyExchange;
  /** Optional RECIPIENT_KEY_ID stamped into `$ENC` and echoed on the result. */
  keyId?: Uint8Array;
}

/** One recipient's wrapped-key envelope produced by {@link eciesWrapForRecipients}. */
export interface EciesRecipientEnvelope {
  keyId?: Uint8Array;
  encBytes: Uint8Array;
  kmfBytes: Uint8Array;
}

/**
 * Unified ECIES one-to-many primitive (mirror of the Go `WrapForRecipients`):
 * the caller encrypts the content ONCE with `contentKey`, then this wraps that
 * single 32-byte content key independently for each recipient. Returns one
 * per-recipient `$ENC`/`$KMF` envelope; every envelope `eciesUnwrap`s to the
 * SAME `contentKey`, each recipient uses only its own envelope + private key,
 * and recipients may mix curves. This is the storefront/channel group-delivery
 * shape — encrypt-once content + N wrapped-key rows, no per-buyer re-encryption.
 */
export async function eciesWrapForRecipients(
  contentKey: Uint8Array,
  recipients: EciesRecipient[],
  context?: string,
): Promise<EciesRecipientEnvelope[]> {
  if (contentKey.length !== CONTENT_KEY_BYTES) {
    throw new Error(`ecies: content key must be ${CONTENT_KEY_BYTES} bytes`);
  }
  if (recipients.length === 0) {
    throw new Error('ecies: wrapForRecipients requires at least one recipient');
  }
  const out: EciesRecipientEnvelope[] = [];
  for (let i = 0; i < recipients.length; i++) {
    const r = recipients[i];
    if (!r.publicKey || r.publicKey.length === 0) {
      throw new Error(`ecies: recipient ${i} has no public key`);
    }
    requirePQ(r.keyExchange);
    const { encBytes, kmfBytes } = await eciesWrap(r.publicKey, contentKey, {
      keyExchange: r.keyExchange,
      context,
      recipientKeyId: r.keyId,
    });
    out.push({ keyId: r.keyId, encBytes, kmfBytes });
  }
  return out;
}

// ---------------------------------------------------------------------------
// Whole-field sealing (Go twin: sdn-server internal/ecies/field.go). The same
// derivation as the content-key wrap above, keyed by an arbitrary field id, for
// records such as $RPC whose one encrypted field is the payload itself.
// AES-CTR carries no integrity: sign the sealed record (encrypt-then-sign).
// ---------------------------------------------------------------------------

/** The content of an `$ENC` table for one sealed field. */
export interface EciesFieldHeader {
  keyExchange: EciesKeyExchange;
  ephemeralPublicKey: Uint8Array;
  nonceStart: Uint8Array;
  context: string;
  recipientKeyId?: Uint8Array;
  /** SDS SymmetricAlgo: AES_256_GCM (1) on the post-quantum path. */
  symmetric?: number;
  /** ML-KEM-768 ciphertext (1088 B), post-quantum only. */
  kemCiphertext?: Uint8Array;
  /** AES-256-GCM tag (16 B), post-quantum only. */
  authTag?: Uint8Array;
}

/** Post-quantum seal of one field (Go ecies.sealFieldPQ). */
async function sealFieldPQ(
  recipientPublicKey: Uint8Array,
  plaintext: Uint8Array,
  fieldId: number,
  options: { context: string; recipientKeyId?: Uint8Array; encapsulationSeed?: Uint8Array; nonceStart?: Uint8Array },
): Promise<{ header: EciesFieldHeader; ciphertext: Uint8Array }> {
  if (!options.context) throw new Error('ecies: a post-quantum seal needs an explicit context');
  const { ciphertext: kemCt, sharedSecret } = await hybridEncapsulate(recipientPublicKey, options.encapsulationSeed);
  const key = await deriveMasterKey(sharedSecret, options.context);
  sharedSecret.fill(0);
  const nonce = options.nonceStart ?? randomBytes(GCM_NONCE_BYTES);
  const rid = options.recipientKeyId ? options.recipientKeyId.slice() : undefined;
  const sealed = await aesGcmEncryptWithIv(key, plaintext, nonce, fieldAAD(fieldId, rid));
  key.fill(0);
  return {
    header: {
      keyExchange: EciesKeyExchange.X25519_MLKEM768,
      symmetric: AES_256_GCM,
      ephemeralPublicKey: kemCt.slice(0, X25519_SIZE),
      kemCiphertext: kemCt.slice(X25519_SIZE),
      nonceStart: nonce,
      authTag: sealed.slice(sealed.length - GCM_TAG_BYTES),
      context: options.context,
      recipientKeyId: rid,
    },
    ciphertext: sealed.slice(0, sealed.length - GCM_TAG_BYTES),
  };
}

/** Post-quantum open of one field (Go ecies.openFieldPQ). */
async function openFieldPQ(
  recipientSeed: Uint8Array,
  header: EciesFieldHeader,
  ciphertext: Uint8Array,
  fieldId: number,
): Promise<Uint8Array> {
  if (header.symmetric !== AES_256_GCM) throw new Error('ecies: X25519_MLKEM768 requires AES_256_GCM');
  if (header.ephemeralPublicKey.length !== X25519_SIZE || header.kemCiphertext?.length !== MLKEM768_CIPHERTEXT_SIZE) {
    throw new Error('ecies: X25519_MLKEM768 header needs a 32-byte EPHEMERAL_PUBLIC_KEY and a 1088-byte KEM_CIPHERTEXT');
  }
  if (header.nonceStart.length !== GCM_NONCE_BYTES || header.authTag?.length !== GCM_TAG_BYTES) {
    throw new Error('ecies: AES_256_GCM header needs a 12-byte NONCE_START and a 16-byte AUTH_TAG');
  }
  const ct = concat(header.ephemeralPublicKey, header.kemCiphertext);
  if (ct.length !== HYBRID_CIPHERTEXT_SIZE) throw new Error('ecies: bad hybrid ciphertext');
  const ss = await hybridDecapsulate(recipientSeed, ct);
  const key = await deriveMasterKey(ss, header.context);
  ss.fill(0);
  try {
    return await aesGcmDecryptWithIv(key, concat(ciphertext, header.authTag), header.nonceStart, fieldAAD(fieldId, header.recipientKeyId));
  } finally {
    key.fill(0);
  }
}

/** Read an `$ENC` table into a field header (Go ecies.HeaderFromENC). */
export function headerFromENC(enc: ENC): EciesFieldHeader {
  return {
    keyExchange: enc.KEY_EXCHANGE() as number as EciesKeyExchange,
    symmetric: enc.SYMMETRIC() as number,
    ephemeralPublicKey: (enc.ephemeralPublicKeyArray() ?? new Uint8Array()).slice(),
    nonceStart: (enc.nonceStartArray() ?? new Uint8Array()).slice(),
    context: enc.CONTEXT() ?? '',
    recipientKeyId: enc.recipientKeyIdArray()?.slice(),
    kemCiphertext: enc.kemCiphertextArray()?.slice(),
    authTag: enc.authTagArray()?.slice(),
  };
}

/** A standalone `$ENC` buffer for a header (Go ecies.BuildENC). */
export function buildENC(h: EciesFieldHeader): Uint8Array {
  const b = new flatbuffers.Builder(256 + (h.kemCiphertext?.length ?? 0));
  const eph = ENC.createEphemeralPublicKeyVector(b, h.ephemeralPublicKey);
  const nonce = ENC.createNonceStartVector(b, h.nonceStart);
  const rid = h.recipientKeyId?.length ? ENC.createRecipientKeyIdVector(b, h.recipientKeyId) : 0;
  const ctx = b.createString(h.context);
  const kem = h.kemCiphertext?.length ? ENC.createKemCiphertextVector(b, h.kemCiphertext) : 0;
  const tag = h.authTag?.length ? ENC.createAuthTagVector(b, h.authTag) : 0;
  ENC.startENC(b);
  ENC.addVersion(b, 1);
  ENC.addKeyExchange(b, h.keyExchange as number);
  ENC.addSymmetric(b, h.symmetric ?? AES_256_CTR);
  ENC.addKeyDerivation(b, 0 /* HKDF_SHA256 */);
  ENC.addEphemeralPublicKey(b, eph);
  ENC.addNonceStart(b, nonce);
  if (rid) ENC.addRecipientKeyId(b, rid);
  ENC.addContext(b, ctx);
  if (kem) ENC.addKemCiphertext(b, kem);
  if (tag) ENC.addAuthTag(b, tag);
  ENC.finishENCBuffer(b, ENC.endENC(b));
  return b.asUint8Array().slice();
}

async function fieldXOR(master: Uint8Array, fieldId: number, data: Uint8Array): Promise<Uint8Array> {
  const fieldKey = await hkdf(master, concat(textEncoder.encode('flatbuffers-field'), be16(fieldId), be32(0)), AES_KEY_BYTES);
  const fieldIV = await hkdf(master, concat(textEncoder.encode('flatbuffers-iv'), be16(fieldId), be32(0)), CTR_IV_BYTES);
  return aesCtrDecryptWithIv(fieldKey, data, fieldIV);
}

/** Seal plaintext for a recipient as field `fieldId` (record 0). */
export async function eciesSealField(
  recipientPublicKey: Uint8Array,
  plaintext: Uint8Array,
  fieldId: number,
  options: {
    keyExchange: EciesKeyExchange;
    context: string;
    ephemeralPrivateKey?: Uint8Array;
    recipientKeyId?: Uint8Array;
    encapsulationSeed?: Uint8Array;
    nonceStart?: Uint8Array;
  },
): Promise<{ header: EciesFieldHeader; ciphertext: Uint8Array }> {
  if (!options.context) throw new Error('ecies: eciesSealField needs an explicit context');
  if (options.keyExchange === EciesKeyExchange.X25519_MLKEM768) {
    return sealFieldPQ(recipientPublicKey, plaintext, fieldId, options);
  }
  const ephPriv = options.ephemeralPrivateKey ?? randomBytes(32);
  const ephPub = options.keyExchange === EciesKeyExchange.X25519
    ? await x25519PublicKey(ephPriv)
    : await secp256k1PublicKey(ephPriv);
  const shared = await ecdh(options.keyExchange, ephPriv, recipientPublicKey);
  const master = await deriveMasterKey(shared, options.context);
  const ciphertext = await fieldXOR(master, fieldId, new Uint8Array(plaintext));
  return {
    header: { keyExchange: options.keyExchange, ephemeralPublicKey: ephPub, nonceStart: randomBytes(12), context: options.context },
    ciphertext,
  };
}

/** Open a field sealed by eciesSealField (or Go's ecies.SealField). */
export async function eciesOpenField(
  recipientPrivateKey: Uint8Array,
  header: EciesFieldHeader,
  ciphertext: Uint8Array,
  fieldId: number,
  wantContext?: string,
): Promise<Uint8Array> {
  if (wantContext !== undefined && header.context !== wantContext) {
    throw new Error(`ecies: sealed for "${header.context}", not "${wantContext}"`);
  }
  if (!header.context) throw new Error('ecies: sealed field has no context');
  if (header.keyExchange === EciesKeyExchange.X25519_MLKEM768) {
    return openFieldPQ(recipientPrivateKey, header, ciphertext, fieldId);
  }
  const shared = await ecdh(header.keyExchange, recipientPrivateKey, header.ephemeralPublicKey);
  const master = await deriveMasterKey(shared, header.context);
  return fieldXOR(master, fieldId, new Uint8Array(ciphertext));
}
