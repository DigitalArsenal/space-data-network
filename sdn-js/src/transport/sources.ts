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
 * A records answer is the `$QRP` Page header followed by its RECORD_COUNT
 * size-prefixed SDS records. Everything here is FlatBuffers: no JSON, no
 * base64.
 */

import * as flatbuffers from 'flatbuffers';
import { DSR, DSRT } from 'spacedatastandards.org/lib/js/DSR/DSR.js';
import { QRP, QRPT } from 'spacedatastandards.org/lib/js/QRP/QRP.js';
import { QRPFilterT } from 'spacedatastandards.org/lib/js/QRP/QRPFilter.js';
import { qrpFilterOp } from 'spacedatastandards.org/lib/js/QRP/qrpFilterOp.js';
import { qrpKind } from 'spacedatastandards.org/lib/js/QRP/qrpKind.js';

/** The transport surface a SourceClient needs (HttpTransport.request). */
export interface SourceTransport {
  request(path: string, init?: RequestInit, opts?: { allowStatuses?: number[] }): Promise<Response>;
}

const STREAM = 'application/vnd.sdn.flatbuffers.stream';

/** Route class of proxied sources. */
export const SOURCE_ROUTE_PREFIX = '/api/v1/source';

/** One `$QRP` filter, IDL field names. */
export interface SourceRecordsFilter {
  FIELD: string;
  OP?: qrpFilterOp;
  VALUE: string;
}

/**
 * The `$QRP` request fields a proxy honours, with the IDL's own names. SCHEMA_NAME
 * is one SERVED_TYPES SCHEMA_CODE of the source's `$DSR`.
 */
export interface SourceRecordsRequest {
  SCHEMA_NAME: string;
  LIMIT?: number;
  PAGE?: number;
  CURSOR?: string;
  SEARCH?: string;
  FILTERS?: SourceRecordsFilter[];
  SORT_FIELD?: string;
  SORT_DESC?: boolean;
  FROM_EPOCH_MS?: bigint;
  TO_EPOCH_MS?: bigint;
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

/**
 * The request as the records route's query string (the GET form, stack #2364):
 * each parameter is the lowercase `$QRP` field name; `filters` repeats once
 * per filter, in order, as `FIELD:op:VALUE` with `op` the lowercase
 * qrpFilterOp (`in` values comma-separated); integers decimal, booleans
 * `true|false`; form-urlencoded. The data_proxy flow parses it, never the host.
 */
export function sourceRecordsQuery(request: SourceRecordsRequest): string {
  const query = new URLSearchParams();
  query.set('schema_name', request.SCHEMA_NAME);
  if (request.LIMIT !== undefined) query.set('limit', String(request.LIMIT));
  if (request.PAGE !== undefined) query.set('page', String(request.PAGE));
  if (request.CURSOR !== undefined) query.set('cursor', request.CURSOR);
  if (request.FROM_EPOCH_MS !== undefined) query.set('from_epoch_ms', request.FROM_EPOCH_MS.toString());
  if (request.TO_EPOCH_MS !== undefined) query.set('to_epoch_ms', request.TO_EPOCH_MS.toString());
  if (request.SEARCH !== undefined) query.set('search', request.SEARCH);
  if (request.SORT_FIELD !== undefined) query.set('sort_field', request.SORT_FIELD);
  if (request.SORT_DESC !== undefined) query.set('sort_desc', request.SORT_DESC ? 'true' : 'false');
  for (const filter of request.FILTERS ?? []) {
    const op = qrpFilterOp[filter.OP ?? qrpFilterOp.Eq];
    if (op === undefined) throw new RangeError(`unknown qrpFilterOp ${filter.OP}`);
    query.append('filters', `${filter.FIELD}:${op.toLowerCase()}:${filter.VALUE}`);
  }
  return query.toString();
}

/** The request as a size-prefixed `$QRP{KIND=Request}`, the POST body. */
export function encodeSourceRecordsRequest(request: SourceRecordsRequest): Uint8Array {
  const qrp = new QRPT();
  qrp.KIND = qrpKind.Request;
  qrp.SCHEMA_NAME = request.SCHEMA_NAME;
  if (request.LIMIT !== undefined) qrp.LIMIT = request.LIMIT;
  if (request.PAGE !== undefined) qrp.PAGE = request.PAGE;
  if (request.CURSOR !== undefined) qrp.CURSOR = request.CURSOR;
  if (request.SEARCH !== undefined) qrp.SEARCH = request.SEARCH;
  if (request.SORT_FIELD !== undefined) qrp.SORT_FIELD = request.SORT_FIELD;
  if (request.SORT_DESC !== undefined) qrp.SORT_DESC = request.SORT_DESC;
  if (request.FROM_EPOCH_MS !== undefined) qrp.FROM_EPOCH_MS = request.FROM_EPOCH_MS;
  if (request.TO_EPOCH_MS !== undefined) qrp.TO_EPOCH_MS = request.TO_EPOCH_MS;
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
 * Reads a node's proxied sources over a transport: `new SourceClient(http)`.
 * Kept out of HttpTransport so the HTTP reader bundle carries no SDS
 * bindings.
 */
export class SourceClient {
  constructor(private readonly transport: SourceTransport) {}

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
   * body. A `$QRP{KIND=Error}` answer throws SourceQueryError.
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
    if (resp.status === 304) return { status: 304, notModified: true, etag, cacheControl, page: null, records: [] };
    const { page, records } = decodeSourceRecordsPage(resp.status, new Uint8Array(await resp.arrayBuffer()));
    return { status: resp.status, notModified: false, etag, cacheControl, page, records };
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
