/**
 * The node's signature on a proxied source's records answer (stack #2414): the
 * answer stream ends in one SDS `$SSG` Stream Signature frame. The node signs
 * every byte before that frame, the request-target it answered, and the time
 * it signed, with its ML-DSA-65 publication key (the `publisher_key` that
 * `GET /api/v1/id` reports). No HTTP header is involved, so the signature
 * survives an edge cache, and a cached replay still verifies with its
 * original signing time.
 *
 * The node vouches that it served these bytes for this request at this time.
 * It does not vouch for the upstream's records.
 */

import * as flatbuffers from 'flatbuffers';
import { sha256 } from '@noble/hashes/sha2.js';
import { ml_dsa65 } from '@noble/post-quantum/ml-dsa.js';
import { SSG } from 'spacedatastandards.org/lib/js/SSG/SSG.js';

/** The first line of the signed statement, which no other SDN signature begins with. */
export const STREAM_SIGNATURE_DOMAIN = 'SDN-STREAM-SIGNATURE-V1';
/** The only `$SSG` SIGNATURE_ALGORITHM a node uses. */
export const STREAM_SIGNATURE_ALGORITHM = 'ml-dsa-65';
/**
 * The oldest signature accepted by default: 30 days. An edge cache keeps the
 * bytes it stored, original signature included, for as long as the node
 * revalidates them with 304, so a cached page's signature can be older than
 * any max-age. Pass `maxSignatureAgeMs` to accept less.
 */
export const DEFAULT_MAX_SIGNATURE_AGE_MS = 30 * 86_400_000;
/** How far in the future a signing time may be: clock skew. */
export const MAX_SIGNATURE_FUTURE_MS = 600_000;

const ML_DSA_65_PUBLIC_KEY_BYTES = 1952;
const ML_DSA_65_SIGNATURE_BYTES = 3309;

/** Why an answer's signature was refused (`reason`: unsigned, malformed, target, key, signature, stale). */
export class StreamSignatureError extends Error {
  constructor(
    readonly reason: 'unsigned' | 'malformed' | 'target' | 'key' | 'signature' | 'stale',
    message: string,
  ) {
    super(message);
    this.name = 'StreamSignatureError';
  }
}

/** A verified answer: the bytes before its `$SSG` trailer, and when it was signed. */
export interface VerifiedStream {
  covered: Uint8Array;
  signedAtMs: number;
}

const hex = (bytes: Uint8Array): string => Array.from(bytes, (b) => b.toString(16).padStart(2, '0')).join('');

function equalBytes(a: Uint8Array, b: Uint8Array): boolean {
  if (a.length !== b.length) return false;
  let diff = 0;
  for (let i = 0; i < a.length; i += 1) diff |= a[i] ^ b[i];
  return diff === 0;
}

/** A request-target a node signs: origin-form, octets 0x21-0x7E. */
function validTarget(target: string): boolean {
  if (!target.startsWith('/')) return false;
  for (let i = 0; i < target.length; i += 1) {
    const c = target.charCodeAt(i);
    if (c < 0x21 || c > 0x7e) return false;
  }
  return true;
}

/** The `$SSG` canonical statement: ASCII, every line LF-terminated. */
export function streamSignatureStatement(target: string, signedAtMs: bigint, length: bigint, streamSha256: Uint8Array, keySha256: Uint8Array): Uint8Array {
  return new TextEncoder().encode(
    `${STREAM_SIGNATURE_DOMAIN}\ntarget:${target}\nsigned-at-ms:${signedAtMs}\nlength:${length}\nsha256:${hex(streamSha256)}\n` +
      `algorithm:${STREAM_SIGNATURE_ALGORITHM}\nkey-sha256:${hex(keySha256)}\n`,
  );
}

/** The node's ML-DSA-65 publisher key as bytes, from hex or bytes. */
export function publisherKeyBytes(key: string | Uint8Array): Uint8Array {
  const bytes = typeof key === 'string' && /^[0-9a-fA-F]*$/.test(key) && key.length % 2 === 0
    ? Uint8Array.from(key.match(/../g) ?? [], (pair) => parseInt(pair, 16))
    : key;
  if (!(bytes instanceof Uint8Array) || bytes.length !== ML_DSA_65_PUBLIC_KEY_BYTES) {
    throw new StreamSignatureError('key', `a publisher key is ${ML_DSA_65_PUBLIC_KEY_BYTES} ML-DSA-65 public key bytes (hex or bytes)`);
  }
  return bytes;
}

/**
 * Verifies an answer stream that ends in a `$SSG` frame (the SDS verification
 * steps): the frame walk, the covered length and SHA-256, the request-target
 * the caller sent, the trusted key, the signature, and the signing time's age.
 */
export function verifyStreamSignature(
  body: Uint8Array,
  opts: { target: string; publicKey: Uint8Array; nowMs?: number; maxAgeMs?: number },
): VerifiedStream {
  const view = new DataView(body.buffer, body.byteOffset, body.byteLength);
  const frames: Uint8Array[] = [];
  let last = -1;
  for (let at = 0; at < body.byteLength; ) {
    if (at + 4 > body.byteLength) throw new StreamSignatureError('malformed', `a size prefix is cut short at byte ${at}`);
    const size = view.getUint32(at, true);
    if (size === 0 || at + 4 + size > body.byteLength) throw new StreamSignatureError('malformed', `the frame at byte ${at} declares ${size} bytes past the end`);
    if (last >= 0) frames.push(body.subarray(last + 4, at));
    last = at;
    at += 4 + size;
  }
  // frames: every frame before the last one.
  const trailer = last >= 0 ? body.subarray(last + 4) : new Uint8Array(0);
  if (trailer.byteLength < 8 || !SSG.bufferHasIdentifier(new flatbuffers.ByteBuffer(trailer))) {
    throw new StreamSignatureError('unsigned', 'the answer does not end in a $SSG stream signature');
  }
  if (frames.some((frame) => frame.byteLength >= 8 && SSG.bufferHasIdentifier(new flatbuffers.ByteBuffer(frame)))) {
    throw new StreamSignatureError('malformed', 'a $SSG frame is not the last frame');
  }
  let record: { target: string; signedAtMs: bigint; length: bigint; sum: Uint8Array; algorithm: string; keySum: Uint8Array; signature: Uint8Array };
  try {
    const ssg = SSG.getRootAsSSG(new flatbuffers.ByteBuffer(trailer));
    record = {
      target: ssg.REQUEST_TARGET() ?? '',
      signedAtMs: ssg.SIGNED_AT_MS(),
      length: ssg.STREAM_LENGTH(),
      sum: ssg.streamSha256Array() ?? new Uint8Array(0),
      algorithm: ssg.SIGNATURE_ALGORITHM() ?? '',
      keySum: ssg.signerKeySha256Array() ?? new Uint8Array(0),
      signature: ssg.signatureArray() ?? new Uint8Array(0),
    };
  } catch (cause) {
    throw new StreamSignatureError('malformed', `the $SSG frame does not decode: ${(cause as Error).message}`);
  }
  if (record.length !== BigInt(last)) {
    throw new StreamSignatureError('malformed', `STREAM_LENGTH ${record.length}, but the trailer starts at byte ${last}`);
  }
  if (record.sum.length !== 32 || !equalBytes(record.sum, sha256(body.subarray(0, last)))) {
    throw new StreamSignatureError('signature', 'STREAM_SHA256 does not match the bytes before the trailer');
  }
  if (!validTarget(record.target) || record.target !== opts.target) {
    throw new StreamSignatureError('target', `the answer was signed for "${record.target}", not "${opts.target}"`);
  }
  if (record.algorithm !== STREAM_SIGNATURE_ALGORITHM || record.signature.length !== ML_DSA_65_SIGNATURE_BYTES) {
    throw new StreamSignatureError('signature', `algorithm "${record.algorithm}" with a ${record.signature.length}-byte signature is not ${STREAM_SIGNATURE_ALGORITHM}`);
  }
  if (record.keySum.length !== 32 || !equalBytes(record.keySum, sha256(opts.publicKey))) {
    throw new StreamSignatureError('key', 'the answer is signed by a key other than the node publisher key');
  }
  const signedAtMs = Number(record.signedAtMs);
  if (!(signedAtMs > 0)) throw new StreamSignatureError('malformed', 'SIGNED_AT_MS is not positive');
  const statement = streamSignatureStatement(record.target, record.signedAtMs, record.length, record.sum, record.keySum);
  if (!ml_dsa65.verify(record.signature, statement, opts.publicKey)) {
    throw new StreamSignatureError('signature', 'the $SSG signature does not verify under the node publisher key');
  }
  const now = opts.nowMs ?? Date.now();
  const maxAge = opts.maxAgeMs ?? DEFAULT_MAX_SIGNATURE_AGE_MS;
  if (now - signedAtMs > maxAge || signedAtMs - now > MAX_SIGNATURE_FUTURE_MS) {
    throw new StreamSignatureError('stale', `signed at ${new Date(signedAtMs).toISOString()}, outside ${maxAge} ms of now`);
  }
  return { covered: body.subarray(0, last), signedAtMs };
}

/**
 * The bytes before an answer's `$SSG` trailer, NOT verified: a client that
 * holds no publisher key reads a signed node's answer and an unsigned node's
 * alike (the whole body when the last frame is not a `$SSG`). A malformed
 * frame walk is left to the records decoder.
 */
export function withoutStreamSignature(body: Uint8Array): Uint8Array {
  const view = new DataView(body.buffer, body.byteOffset, body.byteLength);
  let last = -1;
  for (let at = 0; at < body.byteLength; ) {
    if (at + 4 > body.byteLength) return body;
    const size = view.getUint32(at, true);
    if (size === 0 || at + 4 + size > body.byteLength) return body;
    last = at;
    at += 4 + size;
  }
  if (last < 0) return body;
  const trailer = body.subarray(last + 4);
  return trailer.byteLength >= 8 && SSG.bufferHasIdentifier(new flatbuffers.ByteBuffer(trailer)) ? body.subarray(0, last) : body;
}
