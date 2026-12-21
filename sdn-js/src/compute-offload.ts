/**
 * Subscription Compute Offload Client ($PIV -> $TMX / $COA / $DCO / $QRP).
 *
 * Encodes schema-tagged $PIV requests over FlatBuffers streams and consumes
 * progressive size-prefixed FlatBuffer responses from POST /api/v1/compute/invoke.
 * Zero JSON parsing or serialization on the data path.
 */

import * as flatbuffers from 'flatbuffers';
import {
  FlatBufferTypeRefT,
  PIV,
  PIVRequestT,
  PIVT,
  TABT,
  bufferMutability,
  bufferOwnership,
  payloadWireFormat,
} from 'spacedatastandards.org/lib/js/PIV/main.js';
import { QRP, qrpKind, qrpStatus, qrpValueKind } from 'spacedatastandards.org/lib/js/QRP/main.js';
import { TMX, TMXT } from 'spacedatastandards.org/lib/js/TMX/main.js';
import { COA, COAT } from 'spacedatastandards.org/lib/js/COA/main.js';
import { DCO, DCOT } from 'spacedatastandards.org/lib/js/DCO/main.js';
import {
  FLATBUFFER_STREAM_CONTENT_TYPE,
  iterateSizePrefixedFrameStream,
  iterateSizePrefixedFrames,
} from './transport/http';

export const COMPUTE_INVOKE_PATH = '/api/v1/compute/invoke';
export const COMPUTE_MODULES_PATH = '/api/v1/compute/modules';
export const COMPUTE_FALLBACK_HEADER = 'X-SDN-Compute-Fallback';
export const COMPUTE_MODULE_ID_HEADER = 'X-SDN-Module-ID';
export const COMPUTE_WASM_SHA256_HEADER = 'X-SDN-Wasm-Sha256';
export const COMPUTE_FALLBACK_BROWSER_LOCAL = 'browser-local';

export type ComputeExecutionHost = 'SDN_COMPUTE_NODE' | 'BROWSER_LOCAL';

export interface ComputeInputFrame {
  portId?: string;
  schemaName?: string;
  fileIdentifier?: string;
  rootType?: string;
  payload?: Uint8Array;
  frameId?: bigint;
  wireFormat?: payloadWireFormat;
  alignment?: number;
  byteLength?: number;
  fixedStringLength?: number;
}

export interface RemoteComputeModuleCapability {
  moduleId: string;
  version: string;
  family: string;
  wasmSha256: string;
  methods: string[];
  entitled: boolean;
  reason: string;
  fallback: string | null;
}

export interface ListRemoteComputeModulesOptions {
  baseUrl: string;
  headers?: HeadersInit;
  fetchFn?: typeof fetch;
  signal?: AbortSignal;
}

export interface RemoteComputeCapabilitiesResult {
  nodeUrl: string;
  status: number;
  fallback: string | null;
  entitled: boolean;
  modules: RemoteComputeModuleCapability[];
}

export interface ComputeNodeAttempt {
  nodeUrl: string;
  status: number | null;
  errorCode: string | null;
  message: string;
  fallback: string | null;
}

export interface OffloadModuleRunOptions {
  nodes: readonly string[];
  moduleId?: string;
  methodId: string;
  inputs: readonly ComputeInputFrame[];
  traceId?: bigint;
  outputStreamCap?: number;
  preferRemote?: boolean;
  discoverCapabilities?: boolean;
  headers?: HeadersInit;
  authorizeRequest?: (req: {
    nodeUrl: string;
    method: string;
    path: string;
    body: Uint8Array;
  }) => HeadersInit | Promise<HeadersInit>;
  fetchFn?: typeof fetch;
  signal?: AbortSignal;
  onFrame?: (frame: ComputeOutputFrame) => void | Promise<void>;
  localFallback?: () =>
    | readonly (ComputeOutputFrame | Uint8Array)[]
    | Promise<readonly (ComputeOutputFrame | Uint8Array)[]>;
}

export interface OffloadModuleRunResult {
  ok: boolean;
  executionHost: ComputeExecutionHost | null;
  nodeUrl: string | null;
  moduleId: string | null;
  methodId: string;
  wasmSha256: string | null;
  frames: ComputeOutputFrame[];
  rawFrames: Uint8Array[];
  fallbackReason: string | null;
  attempts: ComputeNodeAttempt[];
}

export interface ComputePivotRequestOptions {
  methodId: string;
  inputs: readonly ComputeInputFrame[];
  traceId?: bigint;
  outputStreamCap?: number;
}

export interface QrpErrorSummary {
  kind: qrpKind;
  status: qrpStatus;
  errorCode: string;
  message: string;
  retryAfterMs: number;
}

export interface ComputeOutputFrame {
  fileIdentifier: string;
  bytes: Uint8Array;
}

export interface ComputeInvokeOptions {
  baseUrl: string;
  methodId: string;
  moduleId?: string;
  inputs: readonly ComputeInputFrame[];
  traceId?: bigint;
  outputStreamCap?: number;
  headers?: HeadersInit;
  fetchFn?: typeof fetch;
  signal?: AbortSignal;
  onFrame?: (frame: ComputeOutputFrame) => void | Promise<void>;
}

export interface ComputeInvokeResult {
  ok: boolean;
  status: number;
  fallback: typeof COMPUTE_FALLBACK_BROWSER_LOCAL | null;
  errorCode: string | null;
  message: string | null;
  frames: ComputeOutputFrame[];
  rawFrames: Uint8Array[];
  moduleId: string | null;
  wasmSha256: string | null;
}

export class ComputeOffloadError extends Error {
  readonly status: number;
  readonly errorCode: string | null;
  readonly fallback: string | null;

  constructor(
    message: string,
    status: number,
    errorCode: string | null = null,
    fallback: string | null = null,
  ) {
    super(message);
    this.name = 'ComputeOffloadError';
    this.status = status;
    this.errorCode = errorCode;
    this.fallback = fallback;
  }
}

export function extractFlatBufferFileIdentifier(bytes: Uint8Array): string {
  if (bytes.length < 8) {
    return '';
  }
  let end = 8;
  while (end > 4 && bytes[end - 1] === 0) {
    end--;
  }
  return String.fromCharCode(...bytes.subarray(4, end));
}

export function encodeComputePivotRequest(options: ComputePivotRequestOptions): Uint8Array {
  let totalArenaBytes = 0;
  const offsets: number[] = [];
  const alignments: number[] = [];
  const payloads: Uint8Array[] = [];

  for (const input of options.inputs) {
    const payload = input.payload ?? new Uint8Array(0);
    const alignment = input.alignment && input.alignment > 0 ? input.alignment : 8;
    const rem = totalArenaBytes % alignment;
    if (rem !== 0) {
      totalArenaBytes += alignment - rem;
    }
    offsets.push(totalArenaBytes);
    alignments.push(alignment);
    payloads.push(payload);
    totalArenaBytes += payload.byteLength;
  }

  const arena = new Uint8Array(totalArenaBytes);
  const tabs: TABT[] = [];

  options.inputs.forEach((input, idx) => {
    const offset = offsets[idx];
    const alignment = alignments[idx];
    const payload = payloads[idx];
    const wireFormat = input.wireFormat ?? payloadWireFormat.FLATBUFFER;
    if (payload.byteLength > 0) {
      arena.set(payload, offset);
    }
    const inferredFid =
      input.fileIdentifier ??
      (wireFormat === payloadWireFormat.FLATBUFFER ? extractFlatBufferFileIdentifier(payload) : '');
    const typeRef = new FlatBufferTypeRefT(
      input.schemaName ?? null,
      inferredFid || null,
      null,
      input.rootType ?? null,
      [],
      false,
      wireFormat,
      (input.fixedStringLength ?? 0) >>> 0,
      (input.byteLength ?? 0) >>> 0,
      alignment >>> 0,
    );
    tabs.push(
      new TABT(
        offset >>> 0,
        payload.byteLength >>> 0,
        alignment >>> 0,
        wireFormat,
        typeRef,
        bufferMutability.IMMUTABLE,
        bufferOwnership.HOST_OWNED,
        input.frameId ?? BigInt(idx + 1),
        input.portId ?? null,
      ),
    );
  });

  const pivReq = new PIVRequestT(
    options.methodId,
    tabs,
    Array.from(arena),
    options.traceId ?? 0n,
    (options.outputStreamCap ?? 0) >>> 0,
  );
  const piv = new PIVT(pivReq, null);
  const builder = new flatbuffers.Builder(1024 + totalArenaBytes);
  const rootOffset = piv.pack(builder);
  PIV.finishPIVBuffer(builder, rootOffset);
  return builder.asUint8Array().slice();
}

export function areComputeFramesByteEqual(
  left: readonly (ComputeOutputFrame | Uint8Array)[],
  right: readonly (ComputeOutputFrame | Uint8Array)[],
): boolean {
  if (left.length !== right.length) {
    return false;
  }
  for (let i = 0; i < left.length; i += 1) {
    const a = left[i] instanceof Uint8Array ? (left[i] as Uint8Array) : (left[i] as ComputeOutputFrame).bytes;
    const b = right[i] instanceof Uint8Array ? (right[i] as Uint8Array) : (right[i] as ComputeOutputFrame).bytes;
    if (a.byteLength !== b.byteLength) {
      return false;
    }
    for (let j = 0; j < a.byteLength; j += 1) {
      if (a[j] !== b[j]) {
        return false;
      }
    }
  }
  return true;
}

function normalizeNodeBaseUrl(baseUrl: string): string {
  let end = baseUrl.length;
  while (end > 0 && baseUrl.charCodeAt(end - 1) === 47) {
    end -= 1;
  }
  return baseUrl.slice(0, end);
}

function decodeQrpTableRows(rawBytes: Uint8Array): Map<string, string | boolean | number | Uint8Array | null>[] {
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
  const rows: Map<string, string | boolean | number | Uint8Array | null>[] = [];
  for (const frame of frames) {
    const bb = new flatbuffers.ByteBuffer(frame);
    if (!QRP.bufferHasIdentifier(bb)) {
      continue;
    }
    const qrp = QRP.getRootAsQRP(bb);
    if (qrp.KIND() === qrpKind.Error) {
      throw new ComputeOffloadError(
        qrp.MESSAGE() || `Remote compute capability query error (${qrp.ERROR_CODE() || 'error'})`,
        500,
        qrp.ERROR_CODE() || null,
        null,
      );
    }
    const colNames: string[] = [];
    for (let c = 0; c < qrp.columnsLength(); c += 1) {
      colNames.push(qrp.COLUMNS(c)?.NAME() ?? `col_${c}`);
    }
    for (let r = 0; r < qrp.rowsLength(); r += 1) {
      const qrpRow = qrp.ROWS(r);
      if (!qrpRow) continue;
      const entry = new Map<string, string | boolean | number | Uint8Array | null>();
      for (let c = 0; c < colNames.length && c < qrpRow.cellsLength(); c += 1) {
        const cell = qrpRow.CELLS(c);
        if (!cell) {
          entry.set(colNames[c], null);
          continue;
        }
        switch (cell.KIND()) {
          case qrpValueKind.Bool:
            entry.set(colNames[c], cell.BOOL_VALUE());
            break;
          case qrpValueKind.Int:
            entry.set(colNames[c], Number(cell.INT_VALUE()));
            break;
          case qrpValueKind.Float:
            entry.set(colNames[c], cell.FLOAT_VALUE());
            break;
          case qrpValueKind.Text:
            entry.set(colNames[c], cell.TEXT_VALUE() ?? '');
            break;
          case qrpValueKind.Bytes:
            entry.set(colNames[c], cell.bytesValueArray() ?? new Uint8Array(0));
            break;
          default:
            entry.set(colNames[c], null);
            break;
        }
      }
      rows.push(entry);
    }
  }
  return rows;
}

export async function listRemoteComputeModules(
  options: ListRemoteComputeModulesOptions,
): Promise<RemoteComputeCapabilitiesResult> {
  const fetchFn = options.fetchFn ?? globalThis.fetch;
  if (typeof fetchFn !== 'function') {
    throw new Error('fetch is unavailable for remote compute capability discovery');
  }
  const nodeUrl = normalizeNodeBaseUrl(options.baseUrl);
  const headers = new Headers(options.headers);
  if (!headers.has('Accept')) {
    headers.set('Accept', FLATBUFFER_STREAM_CONTENT_TYPE);
  }
  const response = await fetchFn(`${nodeUrl}${COMPUTE_MODULES_PATH}`, {
    method: 'GET',
    headers,
    signal: options.signal,
  });
  const fallback = response.headers.get(COMPUTE_FALLBACK_HEADER);
  const rawBytes = new Uint8Array(await response.arrayBuffer());
  if (!response.ok) {
    const qrp = parseQrpFromFrameBytes(rawBytes);
    throw new ComputeOffloadError(
      qrp?.message || `Remote compute capability query failed with HTTP ${response.status}`,
      response.status,
      qrp?.errorCode || null,
      fallback,
    );
  }
  const rows = decodeQrpTableRows(rawBytes);
  const modules: RemoteComputeModuleCapability[] = rows.map((row) => {
    const methodsRaw = String(row.get('methods') ?? '').trim();
    const methods = methodsRaw ? methodsRaw.split(',').map((m) => m.trim()).filter(Boolean) : [];
    const modFallback = String(row.get('fallback') ?? '').trim();
    return {
      moduleId: String(row.get('module_id') ?? ''),
      version: String(row.get('version') ?? ''),
      family: String(row.get('family') ?? ''),
      wasmSha256: String(row.get('wasm_sha256') ?? ''),
      methods,
      entitled: row.get('entitled') === true,
      reason: String(row.get('reason') ?? ''),
      fallback: modFallback || null,
    };
  });
  const entitled = fallback !== COMPUTE_FALLBACK_BROWSER_LOCAL && modules.some((m) => m.entitled);
  return {
    nodeUrl,
    status: response.status,
    fallback,
    entitled,
    modules,
  };
}

function mergeRequestHeaders(base?: HeadersInit, extra?: HeadersInit): Headers {
  const merged = new Headers(base);
  if (extra) {
    const additional = new Headers(extra);
    additional.forEach((value, key) => {
      merged.set(key, value);
    });
  }
  return merged;
}

function normalizeLocalFrames(
  local: readonly (ComputeOutputFrame | Uint8Array)[],
): { frames: ComputeOutputFrame[]; rawFrames: Uint8Array[] } {
  const frames: ComputeOutputFrame[] = [];
  const rawFrames: Uint8Array[] = [];
  for (const item of local) {
    if (item instanceof Uint8Array) {
      rawFrames.push(item);
      frames.push(decodeComputeOutputFrame(item));
    } else {
      rawFrames.push(item.bytes);
      frames.push(item);
    }
  }
  return { frames, rawFrames };
}

/**
 * Offloads any allowed analysis/propagator/parser module run to the first
 * capable, subscribed SDN compute node, reporting execution provenance
 * (executionHost, nodeUrl, moduleId, wasmSha256) and automatically falling
 * back to browser-local WASM execution when unsubscribed, denied, or offline.
 */
export async function offloadModuleRun(options: OffloadModuleRunOptions): Promise<OffloadModuleRunResult> {
  const attempts: ComputeNodeAttempt[] = [];
  const normalizedNodes = options.nodes
    .map((u) => normalizeNodeBaseUrl(u.trim()))
    .filter((u) => u.length > 0);
  const preferRemote = options.preferRemote !== false;

  if (preferRemote && normalizedNodes.length > 0) {
    const pivBytes = encodeComputePivotRequest({
      methodId: options.methodId,
      inputs: options.inputs,
      traceId: options.traceId,
      outputStreamCap: options.outputStreamCap,
    });

    for (const nodeUrl of normalizedNodes) {
      if (options.discoverCapabilities) {
        try {
          const capHeaders = options.authorizeRequest
            ? mergeRequestHeaders(
                options.headers,
                await options.authorizeRequest({
                  nodeUrl,
                  method: 'GET',
                  path: COMPUTE_MODULES_PATH,
                  body: new Uint8Array(0),
                }),
              )
            : options.headers;
          const caps = await listRemoteComputeModules({
            baseUrl: nodeUrl,
            headers: capHeaders,
            fetchFn: options.fetchFn,
            signal: options.signal,
          });
          const match = caps.modules.find((m) => {
            if (options.moduleId && m.moduleId !== options.moduleId) {
              return false;
            }
            return m.methods.includes(options.methodId);
          });
          if (!match) {
            attempts.push({
              nodeUrl,
              status: caps.status,
              errorCode: 'module_not_found',
              message: `Node does not advertise ${options.moduleId ?? '*'}:${options.methodId}`,
              fallback: caps.fallback,
            });
            continue;
          }
          if (!match.entitled) {
            attempts.push({
              nodeUrl,
              status: 402,
              errorCode: match.reason || 'subscription_required',
              message: `Remote compute not entitled for ${match.moduleId} (${match.reason || 'subscription_required'})`,
              fallback: match.fallback ?? caps.fallback,
            });
            continue;
          }
        } catch (err) {
          attempts.push({
            nodeUrl,
            status: err instanceof ComputeOffloadError ? err.status : null,
            errorCode: err instanceof ComputeOffloadError ? err.errorCode : 'discovery_failed',
            message: err instanceof Error ? err.message : String(err),
            fallback: err instanceof ComputeOffloadError ? err.fallback : null,
          });
          continue;
        }
      }

      try {
        const invokeHeaders = options.authorizeRequest
          ? mergeRequestHeaders(
              options.headers,
              await options.authorizeRequest({
                nodeUrl,
                method: 'POST',
                path: COMPUTE_INVOKE_PATH,
                body: pivBytes,
              }),
            )
          : options.headers;

        const res = await invokeRemoteCompute({
          baseUrl: nodeUrl,
          moduleId: options.moduleId,
          methodId: options.methodId,
          inputs: options.inputs,
          traceId: options.traceId,
          outputStreamCap: options.outputStreamCap,
          headers: invokeHeaders,
          fetchFn: options.fetchFn,
          signal: options.signal,
          onFrame: options.onFrame,
        });

        if (res.ok) {
          return {
            ok: true,
            executionHost: 'SDN_COMPUTE_NODE',
            nodeUrl,
            moduleId: res.moduleId ?? options.moduleId ?? null,
            methodId: options.methodId,
            wasmSha256: res.wasmSha256,
            frames: res.frames,
            rawFrames: res.rawFrames,
            fallbackReason: null,
            attempts,
          };
        }

        attempts.push({
          nodeUrl,
          status: res.status,
          errorCode: res.errorCode,
          message: res.message ?? `Remote compute returned HTTP ${res.status}`,
          fallback: res.fallback,
        });
      } catch (err) {
        attempts.push({
          nodeUrl,
          status: err instanceof ComputeOffloadError ? err.status : null,
          errorCode: err instanceof ComputeOffloadError ? err.errorCode : 'network_error',
          message: err instanceof Error ? err.message : String(err),
          fallback: err instanceof ComputeOffloadError ? err.fallback : null,
        });
      }
    }
  }

  const fallbackReason =
    !preferRemote
      ? 'browser_local_preferred'
      : attempts.length > 0
        ? attempts[attempts.length - 1].errorCode || attempts[attempts.length - 1].message
        : 'no_remote_nodes_configured';

  if (options.localFallback) {
    const localOut = await options.localFallback();
    const { frames, rawFrames } = normalizeLocalFrames(localOut);
    if (options.onFrame) {
      for (const frame of frames) {
        await options.onFrame(frame);
      }
    }
    return {
      ok: true,
      executionHost: 'BROWSER_LOCAL',
      nodeUrl: null,
      moduleId: options.moduleId ?? null,
      methodId: options.methodId,
      wasmSha256: null,
      frames,
      rawFrames,
      fallbackReason,
      attempts,
    };
  }

  return {
    ok: false,
    executionHost: null,
    nodeUrl: null,
    moduleId: options.moduleId ?? null,
    methodId: options.methodId,
    wasmSha256: null,
    frames: [],
    rawFrames: [],
    fallbackReason,
    attempts,
  };
}

export function decodeQrpErrorFrame(bytes: Uint8Array): QrpErrorSummary | null {
  const bb = new flatbuffers.ByteBuffer(bytes);
  if (!QRP.bufferHasIdentifier(bb)) {
    return null;
  }
  const qrp = QRP.getRootAsQRP(bb);
  return {
    kind: qrp.KIND(),
    status: qrp.STATUS(),
    errorCode: qrp.ERROR_CODE() ?? '',
    message: qrp.MESSAGE() ?? '',
    retryAfterMs: qrp.RETRY_AFTER_MS(),
  };
}

export function decodeComputeOutputFrame(bytes: Uint8Array): ComputeOutputFrame {
  return {
    fileIdentifier: extractFlatBufferFileIdentifier(bytes),
    bytes,
  };
}

export function decodeTmxFrame(bytes: Uint8Array): TMXT {
  const bb = new flatbuffers.ByteBuffer(bytes);
  if (!TMX.bufferHasIdentifier(bb)) {
    throw new Error('Expected $TMX FlatBuffer frame');
  }
  return TMX.getRootAsTMX(bb).unpack();
}

export function decodeCoaFrame(bytes: Uint8Array): COAT {
  const bb = new flatbuffers.ByteBuffer(bytes);
  if (!COA.bufferHasIdentifier(bb)) {
    throw new Error('Expected $COA FlatBuffer frame');
  }
  return COA.getRootAsCOA(bb).unpack();
}

export function decodeDcoFrame(bytes: Uint8Array): DCOT {
  const bb = new flatbuffers.ByteBuffer(bytes);
  if (!DCO.bufferHasIdentifier(bb)) {
    throw new Error('Expected $DCO FlatBuffer frame');
  }
  return DCO.getRootAsDCO(bb).unpack();
}

function parseQrpFromFrameBytes(raw: Uint8Array): QrpErrorSummary | null {
  if (raw.byteLength === 0) {
    return null;
  }
  // Check raw frame or size-prefixed frame(s).
  const direct = decodeQrpErrorFrame(raw);
  if (direct) {
    return direct;
  }
  try {
    for (const frame of iterateSizePrefixedFrames(raw)) {
      const qrp = decodeQrpErrorFrame(frame);
      if (qrp) {
        return qrp;
      }
    }
  } catch {
    return null;
  }
  return null;
}

export async function invokeRemoteCompute(options: ComputeInvokeOptions): Promise<ComputeInvokeResult> {
  const fetchFn = options.fetchFn ?? globalThis.fetch;
  if (typeof fetchFn !== 'function') {
    throw new Error('fetch is unavailable for remote compute invocation');
  }

  let baseEnd = options.baseUrl.length;
  while (baseEnd > 0 && options.baseUrl.charCodeAt(baseEnd - 1) === 47) {
    baseEnd--;
  }
  const normalizedBase = options.baseUrl.slice(0, baseEnd);
  const url = `${normalizedBase}${COMPUTE_INVOKE_PATH}`;
  const pivBytes = encodeComputePivotRequest({
    methodId: options.methodId,
    inputs: options.inputs,
    traceId: options.traceId,
    outputStreamCap: options.outputStreamCap,
  });

  const headers = new Headers(options.headers);
  if (!headers.has('Content-Type')) {
    headers.set('Content-Type', FLATBUFFER_STREAM_CONTENT_TYPE);
  }
  if (!headers.has('Accept')) {
    headers.set('Accept', FLATBUFFER_STREAM_CONTENT_TYPE);
  }
  if (options.moduleId) {
    headers.set('X-SDN-Module-Id', options.moduleId);
  }

  const body = new Uint8Array(pivBytes.byteLength);
  body.set(pivBytes);

  const response = await fetchFn(url, {
    method: 'POST',
    headers,
    body,
    signal: options.signal,
  });

  const fallbackHeader = response.headers.get(COMPUTE_FALLBACK_HEADER);
  const moduleId = response.headers.get(COMPUTE_MODULE_ID_HEADER);
  const wasmSha256 = response.headers.get(COMPUTE_WASM_SHA256_HEADER);

  if (
    response.status === 402 ||
    fallbackHeader === COMPUTE_FALLBACK_BROWSER_LOCAL
  ) {
    const rawErrorBytes = new Uint8Array(await response.arrayBuffer());
    const qrp = parseQrpFromFrameBytes(rawErrorBytes);
    return {
      ok: false,
      status: response.status,
      fallback: COMPUTE_FALLBACK_BROWSER_LOCAL,
      errorCode: qrp?.errorCode || 'subscription_required',
      message: qrp?.message || 'Active compute offload subscription required; run locally in browser WASM.',
      frames: [],
      rawFrames: [],
      moduleId,
      wasmSha256,
    };
  }

  if (!response.ok) {
    const rawErrorBytes = new Uint8Array(await response.arrayBuffer());
    const qrp = parseQrpFromFrameBytes(rawErrorBytes);
    throw new ComputeOffloadError(
      qrp?.message || `Remote compute failed with HTTP ${response.status}`,
      response.status,
      qrp?.errorCode || null,
      fallbackHeader,
    );
  }

  const frames: ComputeOutputFrame[] = [];
  const rawFrames: Uint8Array[] = [];

  if (response.body) {
    for await (const frameBytes of iterateSizePrefixedFrameStream(response.body)) {
      const qrp = decodeQrpErrorFrame(frameBytes);
      if (qrp && qrp.kind === qrpKind.Error) {
        throw new ComputeOffloadError(
          qrp.message || `Remote compute stream error (${qrp.errorCode || 'error'})`,
          response.status,
          qrp.errorCode || null,
          fallbackHeader,
        );
      }
      const frame = decodeComputeOutputFrame(frameBytes);
      frames.push(frame);
      rawFrames.push(frameBytes);
      if (options.onFrame) {
        await options.onFrame(frame);
      }
    }
  } else {
    const rawBytes = new Uint8Array(await response.arrayBuffer());
    for (const frameBytes of iterateSizePrefixedFrames(rawBytes)) {
      const qrp = decodeQrpErrorFrame(frameBytes);
      if (qrp && qrp.kind === qrpKind.Error) {
        throw new ComputeOffloadError(
          qrp.message || `Remote compute stream error (${qrp.errorCode || 'error'})`,
          response.status,
          qrp.errorCode || null,
          fallbackHeader,
        );
      }
      const frame = decodeComputeOutputFrame(frameBytes);
      frames.push(frame);
      rawFrames.push(frameBytes);
      if (options.onFrame) {
        await options.onFrame(frame);
      }
    }
  }

  return {
    ok: true,
    status: response.status,
    fallback: null,
    errorCode: null,
    message: null,
    frames,
    rawFrames,
    moduleId,
    wasmSha256,
  };
}
