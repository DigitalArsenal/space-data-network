/**
 * Multi-node open-lane record publishing and zero-trust CID retrieval (#2805).
 *
 * Uses GET /api/v1/data/publish/capabilities ($QRP FlatBuffer table, zero JSON)
 * to discover which configured SDN node(s) accept open publishing and IPFS
 * raw-block pinning for a schema (e.g. REC.fbs for sealed scenario shares),
 * publishes without leaking referrer URLs, and verifies CIDv1 raw sha2-256
 * hashes locally on every read across HTTP nodes and optional IPFS fallback.
 *
 * ZERO JSON parsing/serialization, ZERO WebCrypto.
 */

import * as flatbuffers from 'flatbuffers';
import { CID } from 'multiformats/cid';
import * as rawCodec from 'multiformats/codecs/raw';
import { sha256 } from 'multiformats/hashes/sha2';
import { QRP, qrpKind, qrpValueKind } from 'spacedatastandards.org/lib/js/QRP/main.js';
import {
  FLATBUFFER_STREAM_CONTENT_TYPE,
  iterateSizePrefixedFrames,
} from './transport/http';

export const PUBLISH_CAPABILITIES_PATH = '/api/v1/data/publish/capabilities';
export const OPEN_PUBLISH_PATH_PREFIX = '/api/v1/data/publish/';
export const RAW_RECORD_PATH_PREFIX = '/api/v1/data/records/';
export const DEFAULT_OPEN_MAX_RECORD_BYTES = 1 << 20;

export interface OpenPublishSchemaCapability {
  schemaName: string;
  openPublish: boolean;
  ipfsPublish: boolean;
  requireSignature: boolean;
  maxRecordBytes: number;
}

export interface NodeOpenPublishCapabilities {
  nodeUrl: string;
  status: number;
  schemas: OpenPublishSchemaCapability[];
}

export interface ListOpenPublishCapabilitiesOptions {
  baseUrl: string;
  headers?: HeadersInit;
  fetchFn?: typeof fetch;
  signal?: AbortSignal;
}

export interface OpenShareAttempt {
  nodeUrl: string;
  status: number | null;
  message: string;
}

export interface PublishOpenRecordOptions {
  nodes: readonly string[];
  schema: string;
  bytes: Uint8Array;
  discoverCapabilities?: boolean;
  headers?: HeadersInit;
  credentials?: RequestCredentials;
  fetchFn?: typeof fetch;
  signal?: AbortSignal;
}

export interface PublishOpenRecordResult {
  cid: string;
  nodeUrl: string;
  schema: string;
  ipfs: {
    pinned: boolean;
    provided: boolean;
  } | null;
  attempts: OpenShareAttempt[];
}

export interface ReadOpenRecordByCidOptions {
  nodes: readonly string[];
  schema: string;
  cid: string;
  maxBytes?: number;
  headers?: HeadersInit;
  credentials?: RequestCredentials;
  fetchFn?: typeof fetch;
  signal?: AbortSignal;
  ipfsFallback?: (cid: string) => Promise<Uint8Array>;
}

export interface ReadOpenRecordByCidResult {
  bytes: Uint8Array;
  cid: string;
  from: string;
  source: string;
  attempts: OpenShareAttempt[];
}

function normalizeBaseUrl(baseUrl: string): string {
  let end = baseUrl.length;
  while (end > 0 && baseUrl.charCodeAt(end - 1) === 47) {
    end -= 1;
  }
  return baseUrl.slice(0, end);
}

function canonicalSchemaName(schema: string): string {
  const trimmed = schema.trim();
  if (!trimmed) return '';
  return trimmed.includes('.') ? trimmed : `${trimmed}.fbs`;
}

function isExactSizePrefixed(bytes: Uint8Array): boolean {
  if (bytes.byteLength < 12) {
    return false;
  }
  const dv = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  return dv.getUint32(0, true) === bytes.byteLength - 4;
}

/**
 * Computes the canonical CIDv1 raw sha2-256 base32 identifier matching
 * sdn-server's storage.ComputeCID and Kubo raw blocks.
 */
export async function computeRawRecordCidV1(bytes: Uint8Array): Promise<string> {
  const digest = await sha256.digest(bytes);
  return CID.createV1(rawCodec.code, digest).toString();
}

function decodePublishCapabilitiesQrp(rawBytes: Uint8Array): OpenPublishSchemaCapability[] {
  const frames: Uint8Array[] = [];
  if (rawBytes.byteLength >= 8) {
    const directBb = new flatbuffers.ByteBuffer(rawBytes);
    if (QRP.bufferHasIdentifier(directBb)) {
      frames.push(rawBytes);
    } else {
      for (const frame of iterateSizePrefixedFrames(rawBytes)) {
        frames.push(frame);
      }
    }
  }
  const out: OpenPublishSchemaCapability[] = [];
  for (const frame of frames) {
    const bb = new flatbuffers.ByteBuffer(frame);
    if (!QRP.bufferHasIdentifier(bb)) {
      continue;
    }
    const qrp = QRP.getRootAsQRP(bb);
    if (qrp.KIND() === qrpKind.Error) {
      throw new Error(qrp.MESSAGE() || `publish capabilities error (${qrp.ERROR_CODE() || 'error'})`);
    }
    const colNames: string[] = [];
    for (let c = 0; c < qrp.columnsLength(); c += 1) {
      colNames.push(qrp.COLUMNS(c)?.NAME() ?? `col_${c}`);
    }
    for (let r = 0; r < qrp.rowsLength(); r += 1) {
      const row = qrp.ROWS(r);
      if (!row) continue;
      const values = new Map<string, string | boolean | number | null>();
      for (let c = 0; c < colNames.length && c < row.cellsLength(); c += 1) {
        const cell = row.CELLS(c);
        if (!cell) continue;
        switch (cell.KIND()) {
          case qrpValueKind.Bool:
            values.set(colNames[c], cell.BOOL_VALUE());
            break;
          case qrpValueKind.Int:
            values.set(colNames[c], Number(cell.INT_VALUE()));
            break;
          case qrpValueKind.Text:
            values.set(colNames[c], cell.TEXT_VALUE() ?? '');
            break;
          default:
            values.set(colNames[c], null);
            break;
        }
      }
      const schemaName = String(values.get('schema_name') ?? '').trim();
      if (!schemaName) continue;
      out.push({
        schemaName,
        openPublish: values.get('open_publish') === true,
        ipfsPublish: values.get('ipfs_publish') === true,
        requireSignature: values.get('require_signature') === true,
        maxRecordBytes: Number(values.get('max_record_bytes') ?? DEFAULT_OPEN_MAX_RECORD_BYTES),
      });
    }
  }
  return out;
}

export async function listOpenPublishCapabilities(
  options: ListOpenPublishCapabilitiesOptions,
): Promise<NodeOpenPublishCapabilities> {
  const fetchFn = options.fetchFn ?? globalThis.fetch;
  if (typeof fetchFn !== 'function') {
    throw new Error('fetch is unavailable for open publish capability discovery');
  }
  const nodeUrl = normalizeBaseUrl(options.baseUrl);
  const headers = new Headers(options.headers);
  if (!headers.has('Accept')) {
    headers.set('Accept', FLATBUFFER_STREAM_CONTENT_TYPE);
  }
  const response = await fetchFn(`${nodeUrl}${PUBLISH_CAPABILITIES_PATH}`, {
    method: 'GET',
    headers,
    referrerPolicy: 'no-referrer',
    signal: options.signal,
  });
  const rawBytes = new Uint8Array(await response.arrayBuffer());
  if (!response.ok) {
    throw new Error(`publish capabilities on ${nodeUrl} returned HTTP ${response.status}`);
  }
  return {
    nodeUrl,
    status: response.status,
    schemas: decodePublishCapabilitiesQrp(rawBytes),
  };
}

export interface SelectedOpenPublishNode {
  nodeUrl: string;
  capability: OpenPublishSchemaCapability;
}

/**
 * Probes candidate SDN nodes and returns those that accept open publishing of
 * `schema`, preferring nodes that also pin & provide raw blocks in IPFS.
 */
export async function selectOpenPublishNodes(
  nodes: readonly string[],
  schema: string,
  options: Omit<ListOpenPublishCapabilitiesOptions, 'baseUrl'> = {},
): Promise<SelectedOpenPublishNode[]> {
  const want = canonicalSchemaName(schema).toLowerCase();
  const normalized = nodes.map((u) => normalizeBaseUrl(u.trim())).filter(Boolean);
  const results = await Promise.all(
    normalized.map(async (nodeUrl): Promise<SelectedOpenPublishNode | null> => {
      try {
        const caps = await listOpenPublishCapabilities({ ...options, baseUrl: nodeUrl });
        const match = caps.schemas.find(
          (entry) => entry.openPublish && entry.schemaName.toLowerCase() === want,
        );
        return match ? { nodeUrl, capability: match } : null;
      } catch {
        return null;
      }
    }),
  );
  const found = results.filter((item): item is SelectedOpenPublishNode => item !== null);
  found.sort((a, b) => Number(b.capability.ipfsPublish) - Number(a.capability.ipfsPublish));
  return found;
}

/**
 * Publishes a self-contained record (such as a sealed scenario `$REC`) to the
 * first capable open-lane SDN node from `nodes`, verifying the returned CIDv1
 * matches the published bytes locally and never leaking the page URL.
 */
export async function publishOpenRecord(
  options: PublishOpenRecordOptions,
): Promise<PublishOpenRecordResult> {
  const fetchFn = options.fetchFn ?? globalThis.fetch;
  if (typeof fetchFn !== 'function') {
    throw new Error('fetch is unavailable for open record publishing');
  }
  const schema = canonicalSchemaName(options.schema);
  if (!schema) {
    throw new Error('schema is required for open record publishing');
  }

  const attempts: OpenShareAttempt[] = [];
  const normalizedNodes = options.nodes.map((u) => normalizeBaseUrl(u.trim())).filter(Boolean);
  if (normalizedNodes.length === 0) {
    throw new Error('no SDN nodes configured for open record publishing');
  }

  let targets: Array<{ nodeUrl: string; maxRecordBytes: number }> = [];
  if (options.discoverCapabilities !== false) {
    const selected = await selectOpenPublishNodes(normalizedNodes, schema, {
      headers: options.headers,
      fetchFn,
      signal: options.signal,
    });
    const selectedSet = new Set(selected.map((s) => s.nodeUrl));
    for (const nodeUrl of normalizedNodes) {
      if (!selectedSet.has(nodeUrl)) {
        attempts.push({
          nodeUrl,
          status: null,
          message: `open ${schema} lane not advertised`,
        });
      }
    }
    targets = selected.map((s) => ({
      nodeUrl: s.nodeUrl,
      maxRecordBytes: s.capability.maxRecordBytes || DEFAULT_OPEN_MAX_RECORD_BYTES,
    }));
  } else {
    targets = normalizedNodes.map((nodeUrl) => ({
      nodeUrl,
      maxRecordBytes: DEFAULT_OPEN_MAX_RECORD_BYTES,
    }));
  }

  if (targets.length === 0) {
    throw new Error(`no configured SDN node advertises an open ${schema} publishing lane`);
  }

  const canonicalBytes = isExactSizePrefixed(options.bytes)
    ? options.bytes.subarray(4)
    : options.bytes;
  const expectedBareCid = await computeRawRecordCidV1(canonicalBytes);
  const expectedRawCid =
    canonicalBytes === options.bytes ? expectedBareCid : await computeRawRecordCidV1(options.bytes);

  for (const target of targets) {
    if (options.bytes.byteLength > target.maxRecordBytes) {
      attempts.push({
        nodeUrl: target.nodeUrl,
        status: 413,
        message: `record size ${options.bytes.byteLength} exceeds node limit ${target.maxRecordBytes}`,
      });
      continue;
    }

    const headers = new Headers(options.headers);
    if (!headers.has('Content-Type')) {
      headers.set('Content-Type', 'application/octet-stream');
    }
    const body = new Uint8Array(options.bytes.byteLength);
    body.set(options.bytes);

    try {
      const response = await fetchFn(
        `${target.nodeUrl}${OPEN_PUBLISH_PATH_PREFIX}${encodeURIComponent(schema)}`,
        {
          method: 'POST',
          credentials: options.credentials ?? 'omit',
          referrerPolicy: 'no-referrer',
          headers,
          body,
          signal: options.signal,
        },
      );
      if (!response.ok) {
        attempts.push({
          nodeUrl: target.nodeUrl,
          status: response.status,
          message: `HTTP ${response.status}`,
        });
        continue;
      }
      const cid = (response.headers.get('X-SDN-Record-ID') ?? '').trim();
      if (!cid) {
        attempts.push({
          nodeUrl: target.nodeUrl,
          status: response.status,
          message: 'missing X-SDN-Record-ID header',
        });
        continue;
      }
      if (cid !== expectedBareCid && cid !== expectedRawCid) {
        attempts.push({
          nodeUrl: target.nodeUrl,
          status: response.status,
          message: `CID mismatch: server returned ${cid}, expected ${expectedBareCid}`,
        });
        continue;
      }
      const pinnedRaw = response.headers.get('X-SDN-IPFS-Pinned');
      const providedRaw = response.headers.get('X-SDN-IPFS-Provided');
      const ipfs =
        pinnedRaw !== null || providedRaw !== null
          ? { pinned: pinnedRaw === 'true', provided: providedRaw === 'true' }
          : null;
      return {
        cid,
        nodeUrl: target.nodeUrl,
        schema,
        ipfs,
        attempts,
      };
    } catch (err) {
      attempts.push({
        nodeUrl: target.nodeUrl,
        status: null,
        message: err instanceof Error ? err.message : String(err),
      });
    }
  }

  throw new Error(
    `failed to publish ${schema} to any SDN node: ${attempts
      .map((a) => `${a.nodeUrl} (${a.message})`)
      .join('; ')}`,
  );
}

/**
 * Fetches a shared record by CID across all candidate SDN nodes (including
 * cross-node Kubo blockstore fallback on each node), verifying exact CIDv1 raw
 * sha2-256 content-hash integrity before returning bytes, with optional direct
 * IPFS/Helia fallback.
 */
export async function readOpenRecordByCid(
  options: ReadOpenRecordByCidOptions,
): Promise<ReadOpenRecordByCidResult> {
  const fetchFn = options.fetchFn ?? globalThis.fetch;
  const schema = canonicalSchemaName(options.schema);
  const cid = options.cid.trim();
  const maxBytes = options.maxBytes ?? DEFAULT_OPEN_MAX_RECORD_BYTES;
  if (!schema || !cid) {
    throw new Error('schema and cid are required');
  }

  const attempts: OpenShareAttempt[] = [];
  const normalizedNodes = options.nodes.map((u) => normalizeBaseUrl(u.trim())).filter(Boolean);

  for (const nodeUrl of normalizedNodes) {
    if (typeof fetchFn !== 'function') break;
    try {
      const response = await fetchFn(
        `${nodeUrl}${RAW_RECORD_PATH_PREFIX}${encodeURIComponent(schema)}/${encodeURIComponent(cid)}`,
        {
          method: 'GET',
          credentials: options.credentials ?? 'omit',
          cache: 'no-store',
          referrerPolicy: 'no-referrer',
          headers: options.headers,
          signal: options.signal,
        },
      );
      if (!response.ok) {
        attempts.push({
          nodeUrl,
          status: response.status,
          message: `HTTP ${response.status}`,
        });
        continue;
      }
      const bytes = new Uint8Array(await response.arrayBuffer());
      if (bytes.byteLength === 0 || bytes.byteLength > maxBytes) {
        attempts.push({
          nodeUrl,
          status: response.status,
          message: `invalid payload size ${bytes.byteLength}`,
        });
        continue;
      }
      const computedCid = await computeRawRecordCidV1(bytes);
      if (computedCid !== cid) {
        attempts.push({
          nodeUrl,
          status: response.status,
          message: `integrity mismatch: got ${computedCid}, want ${cid}`,
        });
        continue;
      }
      return {
        bytes,
        cid,
        from: nodeUrl,
        source: response.headers.get('X-SDN-Source') ?? 'local-store',
        attempts,
      };
    } catch (err) {
      attempts.push({
        nodeUrl,
        status: null,
        message: err instanceof Error ? err.message : String(err),
      });
    }
  }

  if (options.ipfsFallback) {
    try {
      const bytes = await options.ipfsFallback(cid);
      if (bytes.byteLength === 0 || bytes.byteLength > maxBytes) {
        throw new Error(`invalid IPFS payload size ${bytes.byteLength}`);
      }
      const computedCid = await computeRawRecordCidV1(bytes);
      if (computedCid !== cid) {
        throw new Error(`IPFS integrity mismatch: got ${computedCid}, want ${cid}`);
      }
      return {
        bytes,
        cid,
        from: 'ipfs',
        source: 'ipfs-bitswap',
        attempts,
      };
    } catch (err) {
      attempts.push({
        nodeUrl: 'ipfs',
        status: null,
        message: err instanceof Error ? err.message : String(err),
      });
    }
  }

  throw new Error(
    `unable to fetch ${schema}/${cid}: ${attempts.map((a) => `${a.nodeUrl} (${a.message})`).join('; ')}`,
  );
}
