/**
 * Libp2p request/response transport for proxied sources (stack #2388).
 *
 * Protocol: `/sdn/source/1`
 * Wire framing (pure FlatBuffers, zero JSON):
 *   request:  [u32le len][$HTQ HttpRequest]
 *   response: [u32le len][$HTR HttpResponse]
 *
 * Implements `SourceTransport` so `new SourceClient(new Libp2pSourceTransport(...), { publisherKey })`
 * runs `getSources`, `getSource`, and `querySource` (GET, POST `$QRP`, `If-None-Match` 304,
 * and `$SSG` Stream Signature verification) directly over a peer's `/sdn/source/1` stream
 * with byte-identical answers to the peer's HTTP source routes.
 */

import * as flatbuffers from 'flatbuffers';
import { SDNTransportError } from './http';
import type { SourceTransport } from './sources';

/** Libp2p protocol ID for proxied source `$DSR` and `data_proxy` `$QRP` reads. */
export const SOURCE_PROTOCOL_ID = '/sdn/source/1';

const HTQ_IDENTIFIER = '$HTQ';
const HTR_IDENTIFIER = '$HTR';

// Field vtable offsets matching space-data-module-sdk HttpRequestAbi.fbs / HttpResponseAbi.fbs
// and sdn-server/internal/httpabi/httpabi.go.
const HTR_FIELD_STATUS = 4;
const HTR_FIELD_HEADERS = 6;
const HTR_FIELD_BODY = 8;
const HEADER_FIELD_NAME = 4;
const HEADER_FIELD_VALUE = 6;

const ALLOWED_REQUEST_HEADERS = new Set(['accept', 'content-type', 'if-none-match']);

/** Any libp2p dialer (such as `SDNNode`) that can perform one request/response stream exchange. */
export interface Libp2pSourceDialer {
  dialProtocol(
    targetPeerId: string,
    protocolId: string,
    payload: Uint8Array,
    candidateAddrs?: string[],
  ): Promise<Uint8Array>;
}

/** Options for `Libp2pSourceTransport`. */
export interface Libp2pSourceTransportOptions {
  /** Optional peer multiaddrs to dial when the peer is not already connected. */
  candidateAddrs?: string[];
}

/** One canonical lower-cased HTTP header entry in `$HTQ` / `$HTR`. */
export interface SourceProtocolHeader {
  name: string;
  value: string;
}

/** Canonical `$HTQ` request carried on `/sdn/source/1`. */
export interface SourceProtocolRequest {
  method: string;
  path: string;
  query?: string;
  headers?: SourceProtocolHeader[];
  body?: Uint8Array;
  remote?: string;
}

/** Canonical `$HTR` response returned on `/sdn/source/1`. */
export interface SourceProtocolResponse {
  status: number;
  headers: SourceProtocolHeader[];
  body: Uint8Array;
}

function compareUtf8Bytes(a: string, b: string): number {
  const enc = new TextEncoder();
  const ab = enc.encode(a);
  const bb = enc.encode(b);
  const len = Math.min(ab.length, bb.length);
  for (let i = 0; i < len; i += 1) {
    if (ab[i] !== bb[i]) return ab[i] - bb[i];
  }
  return ab.length - bb.length;
}

/** Encodes a size-prefixed `$HTQ` HttpRequest frame for `/sdn/source/1`. */
export function encodeSourceProtocolRequest(req: SourceProtocolRequest): Uint8Array {
  const body = req.body ?? new Uint8Array(0);
  const builder = new flatbuffers.Builder(256 + body.byteLength);

  let headersVec = 0;
  if (req.headers && req.headers.length > 0) {
    const sorted = req.headers
      .map((h) => ({ name: h.name.toLowerCase(), value: h.value }))
      .sort((a, b) => compareUtf8Bytes(a.name, b.name));
    const offsets: number[] = new Array(sorted.length);
    for (let i = 0; i < sorted.length; i += 1) {
      const nameOff = builder.createString(sorted[i].name);
      const valueOff = builder.createString(sorted[i].value);
      builder.startObject(2);
      builder.addFieldOffset(0, nameOff, 0);
      builder.addFieldOffset(1, valueOff, 0);
      offsets[i] = builder.endObject();
    }
    builder.startVector(4, offsets.length, 4);
    for (let i = offsets.length - 1; i >= 0; i -= 1) {
      builder.addOffset(offsets[i]);
    }
    headersVec = builder.endVector();
  }

  const bodyVec = body.byteLength > 0 ? builder.createByteVector(body) : 0;
  const methodOff = builder.createString(req.method);
  const pathOff = builder.createString(req.path);
  const queryOff = builder.createString(req.query ?? '');
  const remoteOff = builder.createString(req.remote ?? '');

  builder.startObject(6);
  builder.addFieldOffset(0, methodOff, 0);
  builder.addFieldOffset(1, pathOff, 0);
  builder.addFieldOffset(2, queryOff, 0);
  builder.addFieldOffset(3, headersVec, 0);
  builder.addFieldOffset(4, bodyVec, 0);
  builder.addFieldOffset(5, remoteOff, 0);
  const root = builder.endObject();
  builder.finishSizePrefixed(root, HTQ_IDENTIFIER);
  return builder.asUint8Array().slice();
}

/** Decodes a size-prefixed `$HTR` HttpResponse frame from `/sdn/source/1`. */
export function decodeSourceProtocolResponse(bytes: Uint8Array): SourceProtocolResponse {
  if (bytes.byteLength < 12) {
    throw new Error(`invalid /sdn/source/1 response: too small (${bytes.byteLength} bytes)`);
  }
  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  const frameLen = view.getUint32(0, true);
  if (frameLen < 8 || frameLen !== bytes.byteLength - 4) {
    throw new Error(`invalid /sdn/source/1 response: length prefix ${frameLen} disagrees with payload ${bytes.byteLength - 4}`);
  }
  const payload = bytes.subarray(4);
  const bb = new flatbuffers.ByteBuffer(payload);
  if (!bb.__has_identifier(HTR_IDENTIFIER)) {
    throw new Error(`invalid /sdn/source/1 response: expected ${HTR_IDENTIFIER} identifier`);
  }
  const rootPos = bb.readInt32(0);

  const statusOff = bb.__offset(rootPos, HTR_FIELD_STATUS);
  const status = statusOff ? bb.readUint16(rootPos + statusOff) : 0;

  const headers: SourceProtocolHeader[] = [];
  const headersOff = bb.__offset(rootPos, HTR_FIELD_HEADERS);
  if (headersOff) {
    const count = bb.__vector_len(rootPos + headersOff);
    const vecStart = bb.__vector(rootPos + headersOff);
    for (let i = 0; i < count; i += 1) {
      const hPos = bb.__indirect(vecStart + i * 4);
      const nameOff = bb.__offset(hPos, HEADER_FIELD_NAME);
      const valOff = bb.__offset(hPos, HEADER_FIELD_VALUE);
      const name = nameOff ? String(bb.__string(hPos + nameOff)) : '';
      const value = valOff ? String(bb.__string(hPos + valOff)) : '';
      if (name) {
        headers.push({ name, value });
      }
    }
  }

  let body: Uint8Array = new Uint8Array(0);
  const bodyOff = bb.__offset(rootPos, HTR_FIELD_BODY);
  if (bodyOff) {
    const len = bb.__vector_len(rootPos + bodyOff);
    const start = bb.__vector(rootPos + bodyOff);
    body = payload.subarray(start, start + len);
  }

  return { status, headers, body };
}

function normalizeRequestHeaders(raw?: HeadersInit): SourceProtocolHeader[] {
  if (!raw) return [];
  const out: SourceProtocolHeader[] = [];
  const push = (k: string, v: string) => {
    const lower = k.trim().toLowerCase();
    if (ALLOWED_REQUEST_HEADERS.has(lower)) {
      out.push({ name: lower, value: v });
    }
  };
  if (raw instanceof Headers) {
    raw.forEach((value, key) => push(key, value));
  } else if (Array.isArray(raw)) {
    for (const [key, value] of raw) push(key, value);
  } else {
    for (const [key, value] of Object.entries(raw)) {
      if (value !== undefined) push(key, String(value));
    }
  }
  return out;
}

function normalizeRequestBody(body?: BodyInit | null): Uint8Array {
  if (body === undefined || body === null) return new Uint8Array(0);
  if (body instanceof Uint8Array) return body;
  if (ArrayBuffer.isView(body)) {
    return new Uint8Array(body.buffer, body.byteOffset, body.byteLength);
  }
  if (body instanceof ArrayBuffer) return new Uint8Array(body);
  if (typeof body === 'string') return new TextEncoder().encode(body);
  throw new TypeError('Libp2pSourceTransport request body must be a Uint8Array, ArrayBuffer, or string');
}

/**
 * `SourceTransport` over libp2p `/sdn/source/1` (stack #2388).
 *
 * Example:
 * ```ts
 * const client = new SourceClient(
 *   new Libp2pSourceTransport(node, targetPeerId, { candidateAddrs }),
 *   { publisherKey },
 * );
 * const list = await client.getSources();
 * const one = await client.getSource('test-proxy');
 * const page = await client.querySource('test-proxy', { SCHEMA_NAME: 'OMM', LIMIT: 3 });
 * ```
 */
export class Libp2pSourceTransport implements SourceTransport {
  constructor(
    private readonly dialer: Libp2pSourceDialer,
    private readonly targetPeerId: string,
    private readonly options: Libp2pSourceTransportOptions = {},
  ) {
    if (!targetPeerId || targetPeerId.trim().length === 0) {
      throw new TypeError('Libp2pSourceTransport requires a non-empty targetPeerId');
    }
  }

  async request(
    path: string,
    init?: RequestInit,
    opts?: { allowStatuses?: number[] },
  ): Promise<Response> {
    const qIdx = path.indexOf('?');
    const reqPath = qIdx >= 0 ? path.slice(0, qIdx) : path;
    const reqQuery = qIdx >= 0 ? path.slice(qIdx + 1) : '';
    const method = (init?.method ?? 'GET').toUpperCase();
    const requestFrame = encodeSourceProtocolRequest({
      method,
      path: reqPath,
      query: reqQuery,
      headers: normalizeRequestHeaders(init?.headers),
      body: normalizeRequestBody(init?.body),
    });

    const responseBytes = await this.dialer.dialProtocol(
      this.targetPeerId,
      SOURCE_PROTOCOL_ID,
      requestFrame,
      this.options.candidateAddrs,
    );
    const decoded = decodeSourceProtocolResponse(responseBytes);

    const headers = new Headers();
    for (const h of decoded.headers) {
      headers.append(h.name, h.value);
    }

    const nullBodyStatus = decoded.status === 204 || decoded.status === 205 || decoded.status === 304;
    const responseBody = nullBodyStatus ? null : new Uint8Array(decoded.body);
    const resp = new Response(responseBody, {
      status: decoded.status,
      headers,
    });

    if (!resp.ok && !opts?.allowStatuses?.includes(resp.status)) {
      const text = await resp.text().catch(() => '');
      throw new SDNTransportError(
        resp.status,
        text,
        `libp2p://${this.targetPeerId}${SOURCE_PROTOCOL_ID}${path}`,
      );
    }
    return resp;
  }
}
