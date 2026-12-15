/**
 * Proxied sources (stack #2360, #2365): an SDN node serves an external source
 * through a data_proxy flow, which passes the request through to the upstream
 * and stores none of its records. The node keeps one `$DSR` per source: who
 * publishes it, its terms and attribution, the record types served, the
 * upstream revision and freshness, health and limits.
 *
 *   GET  /api/v1/source               every source's `$DSR`
 *   GET  /api/v1/source/<id>          one source's `$DSR`
 *   GET  /api/v1/source/<id>/records  a `$QRP` request in the query string
 *   POST /api/v1/source/<id>/records  a size-prefixed `$QRP` request body
 *
 * A records answer is the `$QRP` Page header, then its RECORD_COUNT
 * size-prefixed SDS records, then the node's `$SSG` Stream Signature over all
 * of them, the request-target and the signing time (stack #2414,
 * stream-signature.ts). A SourceClient verifies that signature before it
 * decodes anything, under the node publisher key it was given, and refuses an
 * answer that is unsigned, tampered or signed for another request.
 * Everything here is FlatBuffers: no JSON, no base64.
 */

import * as flatbuffers from 'flatbuffers';
import { DSR, DSRT } from 'spacedatastandards.org/lib/js/DSR/DSR.js';
import { QRP, QRPT } from 'spacedatastandards.org/lib/js/QRP/QRP.js';
import { QRPFilterT } from 'spacedatastandards.org/lib/js/QRP/QRPFilter.js';
import { qrpFilterOp } from 'spacedatastandards.org/lib/js/QRP/qrpFilterOp.js';
import { qrpKind } from 'spacedatastandards.org/lib/js/QRP/qrpKind.js';
import { publisherKeyBytes, StreamSignatureError, verifyStreamSignature, withoutStreamSignature, type VerifiedStream } from './stream-signature.js';

export {
  DEFAULT_MAX_SIGNATURE_AGE_MS,
  STREAM_SIGNATURE_DOMAIN,
  StreamSignatureError,
  streamSignatureStatement,
  verifyStreamSignature,
} from './stream-signature.js';
export type { VerifiedStream } from './stream-signature.js';

/** The transport surface a SourceClient needs (HttpTransport.request). */
export interface SourceTransport {
  request(path: string, init?: RequestInit, opts?: { allowStatuses?: number[] }): Promise<Response>;
}

const STREAM = 'application/vnd.sdn.flatbuffers.stream';

/** Route class of proxied sources. */
export const SOURCE_ROUTE_PREFIX = '/api/v1/source';

/** One `$QRP` filter, IDL field names. OP is a qrpFilterOp (default Eq). */
export interface SourceRecordsFilter {
  FIELD: string;
  OP?: qrpFilterOp;
  VALUE: string;
}

/**
 * A records request: exactly the `$QRP` fields of the data_proxy request
 * grammar (space-data-module-sdk docs/data-proxy.md, "Request grammar"),
 * with their IDL names. SCHEMA_NAME is one SERVED_TYPES SCHEMA_CODE of the
 * source's `$DSR`; an absent or zero number is the source's default.
 */
export interface SourceRecordsRequest {
  SCHEMA_NAME: string;
  FROM_EPOCH_MS?: bigint | number;
  TO_EPOCH_MS?: bigint | number;
  LIMIT?: number;
  CURSOR?: string;
  FILTERS?: SourceRecordsFilter[];
}

/** One page of a source's records. */
export interface SourceRecordsPage {
  status: number;
  /** True on a 304 for `ifNoneMatch`: keep the page held for that ETag. */
  notModified: boolean;
  etag: string | null;
  cacheControl: string | null;
  /** The `$QRP` Page header; null on a 304. */
  page: QRPT | null;
  /** The records, each its unprefixed SDS root buffer (views into the body). */
  records: Uint8Array[];
  /**
   * When the node signed this answer (Unix ms), once its signature verified; a cached replay keeps its original time.
   * Null on a 304 and for a client given no publisher key, which reads without verifying.
   */
  signedAtMs: number | null;
}

/** How a SourceClient checks the node's signature on a records answer. */
export interface SourceClientOptions {
  /**
   * The node's ML-DSA-65 publisher key, hex or 1952 bytes: the
   * `publisher_key` that `GET /api/v1/id` reports, or a key pinned out of
   * band. Given one, every records answer must carry the node's `$SSG`
   * signature under it. Without one, querySource reads records unverified,
   * from a signed node (its `$SSG` trailer dropped) or an unsigned one alike:
   * the rollout of stack #2414, while nodes start signing and consoles start
   * passing the key. Requiring the key is the rollout's last step.
   */
  publisherKey?: string | Uint8Array;
  /** The oldest signing time accepted, ms (default DEFAULT_MAX_SIGNATURE_AGE_MS). */
  maxSignatureAgeMs?: number;
  /** The clock, Unix ms (default Date.now). */
  now?: () => number;
}

/** One source's `$DSR`. */
export interface SourceMetadata {
  /** The `$DSR` root buffer (a view into the body). */
  record: Uint8Array;
  dsr: DSRT;
}

/** The node's `$DSR` set, or one source's. */
export interface SourceMetadataResult {
  status: number;
  notModified: boolean;
  etag: string | null;
  cacheControl: string | null;
  sources: SourceMetadata[];
}

/** Error answered by a source route as a `$QRP{KIND=Error}` frame. */
export class SourceQueryError extends Error {
  readonly status: number;
  readonly code: string;
  readonly retryAfterMs: number;

  constructor(status: number, code: string, message: string, retryAfterMs: number) {
    super(message || code || `source request failed with HTTP ${status}`);
    this.name = 'SourceQueryError';
    this.status = status;
    this.code = code;
    this.retryAfterMs = retryAfterMs;
  }
}

/** Path of a source's `$DSR`, or of the whole set when sourceId is omitted. */
export function sourcePath(sourceId?: string): string {
  return sourceId === undefined ? SOURCE_ROUTE_PREFIX : `${SOURCE_ROUTE_PREFIX}/${encodeURIComponent(sourceId)}`;
}

/** Path of a source's records route. */
export function sourceRecordsPath(sourceId: string): string {
  return `${sourcePath(sourceId)}/records`;
}

const QUERY_PARAMETERS = ['SCHEMA_NAME', 'FROM_EPOCH_MS', 'TO_EPOCH_MS', 'LIMIT', 'CURSOR', 'FILTERS'];
const FILTER_OPS = ['Eq', 'Ne', 'Lt', 'Lte', 'Gt', 'Gte', 'Contains', 'In'];
const SCHEMA_CODE = /^[A-Z0-9]{3}$/;
const FIELD_NAME = /^[A-Z][A-Z0-9_]*$/;
const KEEP = /[A-Za-z0-9\-._~:]/;
const INT64_MIN = -(2n ** 63n);
const INT64_MAX = 2n ** 63n - 1n;
const UINT32_MAX = 2n ** 32n - 1n;

function percentEncode(value: string): string {
  let out = '';
  for (const byte of new TextEncoder().encode(value)) {
    const ch = String.fromCharCode(byte);
    out += byte < 0x80 && KEEP.test(ch) ? ch : `%${byte.toString(16).toUpperCase().padStart(2, '0')}`;
  }
  return out;
}

function canonicalInteger(name: string, value: bigint | number | undefined, min: bigint, max: bigint): string | null {
  if (value === undefined || value === null) return null;
  let big: bigint;
  if (typeof value === 'bigint') big = value;
  else if (typeof value === 'number' && Number.isSafeInteger(value)) big = BigInt(value);
  else throw new TypeError(`${name} must be an integer (number or bigint), not ${String(value)}.`);
  if (big < min || big > max) throw new RangeError(`${name} ${big} is out of range.`);
  return big === 0n ? null : big.toString();
}

function optionalText(name: string, value: unknown): string | null {
  if (value === undefined || value === null || value === '') return null;
  if (typeof value !== 'string') throw new TypeError(`${name} must be a string.`);
  return value;
}

/**
 * The request as the records route's query string, no leading `?` (the GET
 * form): the data_proxy request grammar's one canonical spelling, byte for
 * byte what space-data-module-sdk/proxy encodeProxyQuery writes, so two
 * clients asking for the same records send the same URL and a shared cache
 * keys them once. IDL parameter names in the order SCHEMA_NAME,
 * FROM_EPOCH_MS, TO_EPOCH_MS, LIMIT, CURSOR, then each FILTERS
 * `FIELD:Op:VALUE` in order; zero or absent values omitted; canonical
 * decimal; UTF-8 percent-encoded except A-Z a-z 0-9 - . _ ~ and ':'.
 * The data_proxy flow parses it, never the host.
 */
export function sourceRecordsQuery(request: SourceRecordsRequest): string {
  for (const key of Object.keys(request)) {
    if (!QUERY_PARAMETERS.includes(key)) {
      throw new TypeError(`${key} is not a data_proxy query parameter (${QUERY_PARAMETERS.join(', ')}).`);
    }
  }
  const schema = optionalText('SCHEMA_NAME', request.SCHEMA_NAME);
  if (!schema || !SCHEMA_CODE.test(schema)) throw new TypeError('SCHEMA_NAME is an SDS code without \'$\', e.g. "SPW".');
  const pairs: Array<[string, string]> = [['SCHEMA_NAME', schema]];
  const from = canonicalInteger('FROM_EPOCH_MS', request.FROM_EPOCH_MS, INT64_MIN, INT64_MAX);
  const to = canonicalInteger('TO_EPOCH_MS', request.TO_EPOCH_MS, INT64_MIN, INT64_MAX);
  if (from !== null && to !== null && BigInt(from) > BigInt(to)) throw new RangeError('FROM_EPOCH_MS is after TO_EPOCH_MS.');
  if (from !== null) pairs.push(['FROM_EPOCH_MS', from]);
  if (to !== null) pairs.push(['TO_EPOCH_MS', to]);
  const limit = canonicalInteger('LIMIT', request.LIMIT, 0n, UINT32_MAX);
  if (limit !== null) pairs.push(['LIMIT', limit]);
  const cursor = optionalText('CURSOR', request.CURSOR);
  if (cursor !== null) pairs.push(['CURSOR', cursor]);
  for (const filter of request.FILTERS ?? []) {
    const field = optionalText('FILTERS FIELD', filter?.FIELD);
    if (!field || !FIELD_NAME.test(field)) throw new TypeError(`FILTERS FIELD "${String(filter?.FIELD)}" is not an IDL field name.`);
    const op = FILTER_OPS[filter.OP ?? qrpFilterOp.Eq];
    if (op === undefined) throw new TypeError(`FILTERS OP "${String(filter.OP)}" is not a qrpFilterOp.`);
    const value = optionalText('FILTERS VALUE', filter.VALUE);
    if (value === null) throw new TypeError('FILTERS VALUE is empty.');
    pairs.push(['FILTERS', `${field}:${op}:${value}`]);
  }
  return pairs.map(([name, value]) => `${name}=${percentEncode(value)}`).join('&');
}

/** The request as a size-prefixed `$QRP{KIND=Request}`, the POST body. */
export function encodeSourceRecordsRequest(request: SourceRecordsRequest): Uint8Array {
  sourceRecordsQuery(request); // the same names and values the GET form admits
  const qrp = new QRPT();
  qrp.KIND = qrpKind.Request;
  qrp.SCHEMA_NAME = request.SCHEMA_NAME;
  if (request.FROM_EPOCH_MS !== undefined) qrp.FROM_EPOCH_MS = BigInt(request.FROM_EPOCH_MS);
  if (request.TO_EPOCH_MS !== undefined) qrp.TO_EPOCH_MS = BigInt(request.TO_EPOCH_MS);
  if (request.LIMIT !== undefined) qrp.LIMIT = request.LIMIT;
  if (request.CURSOR !== undefined) qrp.CURSOR = request.CURSOR;
  qrp.FILTERS = (request.FILTERS ?? []).map((f) => new QRPFilterT(f.FIELD, f.OP ?? qrpFilterOp.Eq, f.VALUE));
  const builder = new flatbuffers.Builder(256);
  builder.finishSizePrefixed(qrp.pack(builder), '$QRP');
  return builder.asUint8Array();
}

/** Splits an aligned size-prefixed stream into its frames (views, no copy). */
function frames(body: Uint8Array): Uint8Array[] {
  const view = new DataView(body.buffer, body.byteOffset, body.byteLength);
  const out: Uint8Array[] = [];
  let at = 0;
  while (at < body.byteLength) {
    if (at + 4 > body.byteLength) throw new Error(`truncated frame length at byte ${at}`);
    const size = view.getUint32(at, true);
    if (size === 0 || at + 4 + size > body.byteLength) throw new Error(`frame at byte ${at} declares ${size} bytes past the end`);
    out.push(body.subarray(at + 4, at + 4 + size));
    at += 4 + size;
  }
  return out;
}

function isQrp(frame: Uint8Array): boolean {
  return frame.byteLength >= 8 && QRP.bufferHasIdentifier(new flatbuffers.ByteBuffer(frame));
}

function errorOf(status: number, frame: Uint8Array): SourceQueryError | null {
  if (!isQrp(frame)) return null;
  const header = QRP.getRootAsQRP(new flatbuffers.ByteBuffer(frame));
  if (header.KIND() !== qrpKind.Error) return null;
  return new SourceQueryError(status, header.ERROR_CODE() ?? '', header.MESSAGE() ?? '', header.RETRY_AFTER_MS());
}

/** The SourceQueryError of a body that is exactly one `$QRP{KIND=Error}` frame, else null. */
function unsignedErrorOf(status: number, body: Uint8Array): SourceQueryError | null {
  try {
    const all = frames(body);
    return all.length === 1 ? errorOf(status, all[0]) : null;
  } catch {
    return null;
  }
}

/**
 * Decodes a records answer: the `$QRP` Page header, then exactly RECORD_COUNT
 * records. A `$QRP{KIND=Error}` answer throws SourceQueryError.
 */
export function decodeSourceRecordsPage(status: number, body: Uint8Array): { page: QRPT; records: Uint8Array[] } {
  const all = frames(body);
  if (all.length === 0) throw new SourceQueryError(status, 'empty', 'the source answered no $QRP page header', 0);
  const failure = errorOf(status, all[0]);
  if (failure) throw failure;
  if (!isQrp(all[0])) throw new SourceQueryError(status, 'malformed', 'the first frame of a records answer is not a $QRP page header', 0);
  const page = QRP.getRootAsQRP(new flatbuffers.ByteBuffer(all[0])).unpack();
  const records = all.slice(1);
  if (page.KIND !== qrpKind.Page || records.length !== page.RECORD_COUNT) {
    throw new SourceQueryError(status, 'malformed', `a $QRP page announcing ${page.RECORD_COUNT} records arrived with ${records.length}`, 0);
  }
  return { page, records };
}

/** Decodes a `$DSR` answer. A `$QRP{KIND=Error}` answer throws SourceQueryError. */
export function decodeSourceMetadata(status: number, body: Uint8Array): SourceMetadata[] {
  const all = frames(body);
  if (all.length === 1) {
    const failure = errorOf(status, all[0]);
    if (failure) throw failure;
  }
  return all.map((record) => {
    const buffer = new flatbuffers.ByteBuffer(record);
    if (!DSR.bufferHasIdentifier(buffer)) throw new SourceQueryError(status, 'malformed', 'a source answer frame is not a $DSR', 0);
    return { record, dsr: DSR.getRootAsDSR(buffer).unpack() };
  });
}

/**
 * Reads a node's proxied sources over a transport:
 * `new SourceClient(http, { publisherKey })`. Kept out of HttpTransport so the
 * HTTP reader bundle carries no SDS bindings.
 */
export class SourceClient {
  private readonly publicKey: Uint8Array | null;

  constructor(
    private readonly transport: SourceTransport,
    private readonly options: SourceClientOptions = {},
  ) {
    this.publicKey = options.publisherKey === undefined ? null : publisherKeyBytes(options.publisherKey);
  }

  /**
   * The `$DSR` of every source the node proxies (`GET /api/v1/source`). Pass
   * `ifNoneMatch` with a previous `etag` to revalidate; a 304 comes back as
   * `notModified: true` with no sources.
   */
  async getSources(opts: { ifNoneMatch?: string } = {}): Promise<SourceMetadataResult> {
    return (await this.readMetadata(sourcePath(), opts.ifNoneMatch, false)) as SourceMetadataResult;
  }

  /**
   * One source's `$DSR` (`GET /api/v1/source/<id>`): identity, terms and
   * attribution, served types, upstream revision and freshness, health and
   * limits. Null when the node serves no such source.
   */
  async getSource(sourceId: string, opts: { ifNoneMatch?: string } = {}): Promise<SourceMetadataResult | null> {
    return this.readMetadata(sourcePath(sourceId), opts.ifNoneMatch, true);
  }

  /**
   * One page of a proxied source's records. The node passes the `$QRP`
   * request through the source's data_proxy flow to the upstream and stores
   * nothing. `method: 'GET'` (the default) sends it in the query string,
   * which a shared cache can answer; `'POST'` sends a size-prefixed `$QRP`
   * body. Given a publisher key, the answer's `$SSG` signature is verified
   * first: an unsigned, tampered or misdirected answer throws
   * StreamSignatureError. Given none, the records are read unverified (a
   * trailing `$SSG` is dropped) and `signedAtMs` is null. A
   * `$QRP{KIND=Error}` answer throws SourceQueryError.
   */
  async querySource(
    sourceId: string,
    request: SourceRecordsRequest,
    opts: { method?: 'GET' | 'POST'; ifNoneMatch?: string } = {},
  ): Promise<SourceRecordsPage> {
    const headers: Record<string, string> = { Accept: STREAM };
    if (opts.ifNoneMatch) headers['If-None-Match'] = opts.ifNoneMatch;
    const init: RequestInit = { headers };
    let path = sourceRecordsPath(sourceId);
    if (opts.method === 'POST') {
      headers['Content-Type'] = STREAM;
      init.method = 'POST';
      init.body = encodeSourceRecordsRequest(request) as BodyInit;
    } else {
      path += `?${sourceRecordsQuery(request)}`;
    }
    const resp = await this.transport.request(path, init, { allowStatuses: [304, 400, 404, 429, 502, 503, 504] });
    const etag = resp.headers?.get?.('etag') ?? null;
    const cacheControl = resp.headers?.get?.('cache-control') ?? null;
    if (resp.status === 304) return { status: 304, notModified: true, etag, cacheControl, page: null, records: [], signedAtMs: null };
    const contentType = resp.headers?.get?.('content-type') ?? '';
    if (contentType.split(';')[0].trim().toLowerCase() !== STREAM) {
      throw new SourceQueryError(resp.status, 'not-a-stream', `the node answered HTTP ${resp.status} ${contentType || 'without a Content-Type'}, not a records stream`, 0);
    }
    const body = new Uint8Array(await resp.arrayBuffer());
    if (!this.publicKey) {
      // No key: read unverified, from a signed node or an unsigned one (stack #2414 rollout).
      const { page, records } = decodeSourceRecordsPage(resp.status, withoutStreamSignature(body));
      return { status: resp.status, notModified: false, etag, cacheControl, page, records, signedAtMs: null };
    }
    let verified: VerifiedStream;
    try {
      verified = verifyStreamSignature(body, {
        target: path,
        publicKey: this.publicKey,
        nowMs: this.options.now?.(),
        maxAgeMs: this.options.maxSignatureAgeMs,
      });
    } catch (error) {
      // An error the node answered itself, with no data_proxy behind it (a source it does not serve, a store still
      // warming), carries no trailer. It is thrown as the SourceQueryError it is: an error carries no records, and a
      // records answer is never accepted unsigned.
      if (error instanceof StreamSignatureError && error.reason === 'unsigned' && resp.status >= 400) {
        const failure = unsignedErrorOf(resp.status, body);
        if (failure) throw failure;
      }
      throw error;
    }
    const { page, records } = decodeSourceRecordsPage(resp.status, verified.covered);
    return { status: resp.status, notModified: false, etag, cacheControl, page, records, signedAtMs: verified.signedAtMs };
  }

  private async readMetadata(path: string, ifNoneMatch: string | undefined, allowMissing: boolean): Promise<SourceMetadataResult | null> {
    const headers: Record<string, string> = { Accept: STREAM };
    if (ifNoneMatch) headers['If-None-Match'] = ifNoneMatch;
    const resp = await this.transport.request(path, { headers }, { allowStatuses: allowMissing ? [304, 404] : [304] });
    const etag = resp.headers?.get?.('etag') ?? null;
    const cacheControl = resp.headers?.get?.('cache-control') ?? null;
    if (resp.status === 404) return null;
    if (resp.status === 304) return { status: 304, notModified: true, etag, cacheControl, sources: [] };
    const sources = decodeSourceMetadata(resp.status, new Uint8Array(await resp.arrayBuffer()));
    return { status: resp.status, notModified: false, etag, cacheControl, sources };
  }
}
