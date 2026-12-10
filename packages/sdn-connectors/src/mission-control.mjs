/**
 * CAP-326: Mission-Control Connectors (alongside packages/sdn-xtce Yamcs gateway)
 *
 * Implements the three remaining mission-control adapters (CS-23 / OEL-081):
 *   1. OpenMctAdapter      — NASA Open MCT telemetry dictionary (dictionary.json),
 *                            historical query endpoint (GET /history/:pointId?start=...&end=...),
 *                            and live RFC 6455 WebSocket + SSE telemetry frame streaming.
 *   2. OpenC3CosmosAdapter — OpenC3 COSMOS 5.x JSON-RPC 2.0 cmd / tlm / get_tlm_packet bridge
 *                            with deterministic idempotent command receipt ledger.
 *   3. AndurilLatticeAdapter — Lattice Entity Manager REST/gRPC-gateway entity upsert
 *                            (PUT /api/v1/entities/:entityId) with WGS-84 kinematics,
 *                            milView, ontology, provenance, expiry validation, and tasking status.
 */

import crypto from 'node:crypto';
import fs from 'node:fs';
import http from 'node:http';
import path from 'node:path';

const WS_MAGIC_GUID = '258EAFA5-E914-47DA-95CA-C5AB0DC85B11';
const SAFE_IDENT_RE = /^[A-Za-z0-9_.-]+$/;

function sha256Hex(data) {
  return crypto.createHash('sha256').update(data).digest('hex');
}

// ---------------------------------------------------------------------------
// Minimal RFC 6455 WebSocket framing (pure Node, zero external deps)
// ---------------------------------------------------------------------------

export function computeWebSocketAccept(secWebSocketKey) {
  return crypto
    .createHash('sha1')
    .update(`${secWebSocketKey.trim()}${WS_MAGIC_GUID}`)
    .digest('base64');
}

export function encodeWebSocketFrame(payload, opcode = 0x1, mask = false) {
  const data = typeof payload === 'string'
    ? Buffer.from(payload, 'utf8')
    : Buffer.from(payload);
  const len = data.length;
  let headerLen = 2;
  if (len >= 126 && len < 65536) headerLen += 2;
  else if (len >= 65536) headerLen += 8;
  const maskKey = mask ? crypto.randomBytes(4) : null;
  const frame = Buffer.alloc(headerLen + (mask ? 4 : 0) + len);
  frame[0] = 0x80 | (opcode & 0x0f);

  let offset = 2;
  if (len < 126) {
    frame[1] = (mask ? 0x80 : 0) | len;
  } else if (len < 65536) {
    frame[1] = (mask ? 0x80 : 0) | 126;
    frame.writeUInt16BE(len, 2);
    offset = 4;
  } else {
    frame[1] = (mask ? 0x80 : 0) | 127;
    frame.writeBigUInt64BE(BigInt(len), 2);
    offset = 10;
  }

  if (maskKey) {
    maskKey.copy(frame, offset);
    offset += 4;
    for (let i = 0; i < len; i += 1) {
      frame[offset + i] = data[i] ^ maskKey[i % 4];
    }
  } else {
    data.copy(frame, offset);
  }
  return frame;
}

export function decodeWebSocketFrames(buffer) {
  const frames = [];
  let offset = 0;
  while (offset + 2 <= buffer.length) {
    const b0 = buffer[offset];
    const b1 = buffer[offset + 1];
    const opcode = b0 & 0x0f;
    const masked = (b1 & 0x80) !== 0;
    let payloadLen = b1 & 0x7f;
    let cursor = offset + 2;

    if (payloadLen === 126) {
      if (cursor + 2 > buffer.length) break;
      payloadLen = buffer.readUInt16BE(cursor);
      cursor += 2;
    } else if (payloadLen === 127) {
      if (cursor + 8 > buffer.length) break;
      payloadLen = Number(buffer.readBigUInt64BE(cursor));
      cursor += 8;
    }

    const maskLen = masked ? 4 : 0;
    if (cursor + maskLen + payloadLen > buffer.length) break;

    let payload;
    if (masked) {
      const maskKey = buffer.subarray(cursor, cursor + 4);
      cursor += 4;
      payload = Buffer.alloc(payloadLen);
      for (let i = 0; i < payloadLen; i += 1) {
        payload[i] = buffer[cursor + i] ^ maskKey[i % 4];
      }
    } else {
      payload = Buffer.from(buffer.subarray(cursor, cursor + payloadLen));
    }

    frames.push({ opcode, payload });
    offset = cursor + payloadLen;
  }
  return { frames, remaining: buffer.subarray(offset) };
}

// ---------------------------------------------------------------------------
// 1. NASA Open MCT Adapter
// ---------------------------------------------------------------------------

export class OpenMctAdapter {
  /**
   * @param {{
   *   namespace?: string,
   *   name?: string,
   *   measurements?: Array<{
   *     key: string,
   *     name: string,
   *     units?: string,
   *     format?: string,
   *     min?: number,
   *     max?: number,
   *   }>,
   *   maxHistoryPerPoint?: number,
   * }} [options]
   */
  constructor(options = {}) {
    this.namespace = options.namespace ?? 'sdn.telemetry';
    this.name = options.name ?? 'Space Data Network Telemetry';
    this.maxHistoryPerPoint = Math.max(16, Number(options.maxHistoryPerPoint ?? 10000));

    /** @type {Map<string, { key: string, name: string, units?: string, format: string, min?: number, max?: number }>} */
    this.measurements = new Map();
    /** @type {Map<string, Array<{ id: string, timestamp: number, value: number|string|boolean, unit?: string, meta?: Record<string, any> }>>} */
    this.history = new Map();
    /** @type {Set<{ socket: import('node:net').Socket, subscriptions: Set<string>, buffer: Buffer }>} */
    this.wsClients = new Set();
    /** @type {Set<{ res: import('node:http').ServerResponse, subscriptions: Set<string>|null }>} */
    this.sseClients = new Set();

    for (const m of options.measurements ?? []) {
      this.registerMeasurement(m);
    }
  }

  registerMeasurement(spec) {
    if (!spec?.key || !spec?.name) {
      throw new Error('Open MCT measurement requires key and name');
    }
    this.measurements.set(spec.key, {
      key: String(spec.key),
      name: String(spec.name),
      units: spec.units,
      format: spec.format ?? 'float',
      min: spec.min,
      max: spec.max,
    });
    if (!this.history.has(spec.key)) {
      this.history.set(spec.key, []);
    }
  }

  /**
   * Generate a NASA Open MCT telemetry dictionary (dictionary.json).
   */
  getDictionary() {
    return {
      name: this.name,
      key: this.namespace,
      measurements: Array.from(this.measurements.values()).map((m) => ({
        name: m.name,
        key: m.key,
        values: [
          {
            key: 'value',
            name: m.name,
            ...(m.units ? { units: m.units } : {}),
            format: m.format,
            ...(m.min !== undefined ? { min: m.min } : {}),
            ...(m.max !== undefined ? { max: m.max } : {}),
            hints: { range: 1 },
          },
          {
            key: 'utc',
            source: 'timestamp',
            name: 'Timestamp',
            format: 'utc',
            hints: { domain: 1 },
          },
        ],
      })),
    };
  }

  /**
   * Record a telemetry point and immediately broadcast to subscribed WS & SSE clients.
   */
  recordTelemetry(pointId, value, timestampMs = Date.now(), meta = undefined) {
    const id = String(pointId);
    if (!this.measurements.has(id)) {
      this.registerMeasurement({ key: id, name: id });
    }
    const ts = typeof timestampMs === 'string' ? Date.parse(timestampMs) : Number(timestampMs);
    const point = {
      id,
      timestamp: Number.isFinite(ts) ? ts : Date.now(),
      value,
      ...(meta ? { meta } : {}),
    };
    const series = this.history.get(id);
    series.push(point);
    if (series.length > this.maxHistoryPerPoint) {
      series.shift();
    }
    this.#broadcastPoint(point);
    return point;
  }

  /**
   * Map canonical SDS $RFO / $LKS telemetry records directly into Open MCT points.
   */
  ingestSdsRecord(record) {
    const emitted = [];
    const schema = record?.$schema;
    if (schema === '$RFO') {
      const ts = record.OB_TIME ? Date.parse(record.OB_TIME) : Date.now();
      const prefix = `${record.ID_SENSOR ?? 'station'}.${record.SAT_NO ?? 0}`;
      if (record.SYMBOL_TO_NOISE_RATIO !== undefined) {
        emitted.push(this.recordTelemetry(`${prefix}.es_n0_db`, record.SYMBOL_TO_NOISE_RATIO, ts));
      }
      if (record.SNR !== undefined) {
        emitted.push(this.recordTelemetry(`${prefix}.snr_db`, record.SNR, ts));
      }
      if (record.ELEVATION !== undefined) {
        emitted.push(this.recordTelemetry(`${prefix}.elevation_deg`, record.ELEVATION, ts));
      }
      if (record.AZIMUTH !== undefined) {
        emitted.push(this.recordTelemetry(`${prefix}.azimuth_deg`, record.AZIMUTH, ts));
      }
    } else if (schema === '$LKS') {
      const ts = record.LINK_START_TIME ? Date.parse(record.LINK_START_TIME) : Date.now();
      const prefix = `${record.END_POINT1_NAME ?? 'link'}.${record.SAT_NO1 ?? 0}`;
      if (record.DATA_RATE1_TO2 !== undefined) {
        emitted.push(this.recordTelemetry(`${prefix}.downlink_mbps`, record.DATA_RATE1_TO2, ts));
      }
    }
    return emitted;
  }

  /**
   * Query historical telemetry samples for a pointId within [start, end] epoch ms.
   */
  queryHistory(pointId, { start = -Infinity, end = Infinity, limit = undefined } = {}) {
    const series = this.history.get(String(pointId)) ?? [];
    const startMs = Number.isFinite(Number(start)) ? Number(start) : -Infinity;
    const endMs = Number.isFinite(Number(end)) ? Number(end) : Infinity;
    const filtered = series.filter((pt) => pt.timestamp >= startMs && pt.timestamp <= endMs);
    if (limit !== undefined && Number.isFinite(Number(limit)) && Number(limit) > 0) {
      return filtered.slice(-Number(limit));
    }
    return filtered;
  }

  /**
   * Handle Open MCT HTTP endpoints:
   *   GET /dictionary.json
   *   GET /history/:pointId?start=...&end=...
   *   GET /realtime/sse?ids=a,b
   */
  handleRequest(req, res) {
    const url = new URL(req.url ?? '/', 'http://127.0.0.1');
    const pathname = url.pathname;

    if (req.method === 'GET' && pathname === '/dictionary.json') {
      const body = JSON.stringify(this.getDictionary());
      res.writeHead(200, {
        'Content-Type': 'application/json; charset=utf-8',
        'Cache-Control': 'no-cache',
      });
      res.end(body);
      return;
    }

    if (req.method === 'GET' && pathname.startsWith('/history/')) {
      const pointId = decodeURIComponent(pathname.slice('/history/'.length));
      if (!this.measurements.has(pointId)) {
        res.writeHead(404, { 'Content-Type': 'application/json; charset=utf-8' });
        res.end(JSON.stringify({ error: `Unknown telemetry point "${pointId}"` }));
        return;
      }
      const start = url.searchParams.has('start') ? Number(url.searchParams.get('start')) : -Infinity;
      const end = url.searchParams.has('end') ? Number(url.searchParams.get('end')) : Infinity;
      const limit = url.searchParams.has('limit') ? Number(url.searchParams.get('limit')) : undefined;
      const points = this.queryHistory(pointId, { start, end, limit });
      res.writeHead(200, { 'Content-Type': 'application/json; charset=utf-8' });
      res.end(JSON.stringify(points));
      return;
    }

    if (req.method === 'GET' && pathname === '/realtime/sse') {
      const idsParam = url.searchParams.get('ids');
      const subscriptions = idsParam
        ? new Set(idsParam.split(',').map((s) => s.trim()).filter(Boolean))
        : null;
      res.writeHead(200, {
        'Content-Type': 'text/event-stream; charset=utf-8',
        'Cache-Control': 'no-cache',
        Connection: 'keep-alive',
      });
      res.write(': connected\n\n');
      const client = { res, subscriptions };
      this.sseClients.add(client);
      req.on('close', () => {
        this.sseClients.delete(client);
      });
      return;
    }

    res.writeHead(404, { 'Content-Type': 'application/json; charset=utf-8' });
    res.end(JSON.stringify({ error: 'Not Found' }));
  }

  /**
   * Handle Open MCT WebSocket upgrade on /realtime (RFC 6455).
   * Supports Open MCT protocol messages:
   *   "subscribe <pointId>"
   *   "unsubscribe <pointId>"
   */
  handleUpgrade(req, socket, head) {
    const key = req.headers['sec-websocket-key'];
    if (!key) {
      socket.write('HTTP/1.1 400 Bad Request\r\n\r\n');
      socket.destroy();
      return;
    }
    const accept = computeWebSocketAccept(String(key));
    socket.write(
      'HTTP/1.1 101 Switching Protocols\r\n'
      + 'Upgrade: websocket\r\n'
      + 'Connection: Upgrade\r\n'
      + `Sec-WebSocket-Accept: ${accept}\r\n\r\n`,
    );

    const client = {
      socket,
      subscriptions: new Set(),
      buffer: head && head.length ? Buffer.from(head) : Buffer.alloc(0),
    };
    this.wsClients.add(client);

    const processBuffer = () => {
      const { frames, remaining } = decodeWebSocketFrames(client.buffer);
      client.buffer = remaining;
      for (const frame of frames) {
        if (frame.opcode === 0x8) {
          socket.end(encodeWebSocketFrame(Buffer.alloc(0), 0x8, false));
          this.wsClients.delete(client);
          return;
        }
        if (frame.opcode === 0x9) {
          socket.write(encodeWebSocketFrame(frame.payload, 0xa, false));
          continue;
        }
        if (frame.opcode === 0x1) {
          const text = frame.payload.toString('utf8').trim();
          const [action, ...rest] = text.split(/\s+/);
          const pointId = rest.join(' ');
          if (action === 'subscribe' && pointId) {
            client.subscriptions.add(pointId);
            socket.write(encodeWebSocketFrame(JSON.stringify({ type: 'subscribed', id: pointId }), 0x1, false));
          } else if (action === 'unsubscribe' && pointId) {
            client.subscriptions.delete(pointId);
            socket.write(encodeWebSocketFrame(JSON.stringify({ type: 'unsubscribed', id: pointId }), 0x1, false));
          }
        }
      }
    };

    if (client.buffer.length > 0) {
      processBuffer();
    }
    socket.on('data', (chunk) => {
      client.buffer = Buffer.concat([client.buffer, chunk]);
      processBuffer();
    });
    socket.on('close', () => {
      this.wsClients.delete(client);
    });
    socket.on('error', () => {
      this.wsClients.delete(client);
    });
  }

  /**
   * Create an HTTP + WebSocket server bound to this adapter (caller owns listen/close).
   */
  createServer() {
    const server = http.createServer((req, res) => this.handleRequest(req, res));
    server.on('upgrade', (req, socket, head) => this.handleUpgrade(req, socket, head));
    return server;
  }

  closeAllClients() {
    for (const client of this.wsClients) {
      try {
        client.socket.destroy();
      } catch {
        // ignore close error
      }
    }
    this.wsClients.clear();
    for (const client of this.sseClients) {
      try {
        client.res.end();
      } catch {
        // ignore close error
      }
    }
    this.sseClients.clear();
  }

  #broadcastPoint(point) {
    const payload = JSON.stringify(point);
    for (const client of this.wsClients) {
      if (client.subscriptions.has(point.id) || client.subscriptions.has('*')) {
        if (!client.socket.destroyed) {
          client.socket.write(encodeWebSocketFrame(payload, 0x1, false));
        }
      }
    }
    for (const client of this.sseClients) {
      if (!client.subscriptions || client.subscriptions.has(point.id) || client.subscriptions.has('*')) {
        if (!client.res.writableEnded) {
          client.res.write(`event: telemetry\ndata: ${payload}\n\n`);
        }
      }
    }
  }
}

// ---------------------------------------------------------------------------
// 2. OpenC3 COSMOS 5.x JSON-RPC 2.0 Adapter
// ---------------------------------------------------------------------------

function formatCosmosArgValue(value) {
  if (typeof value === 'number') {
    if (!Number.isFinite(value)) throw new Error('COSMOS numeric argument must be finite');
    return String(value);
  }
  if (typeof value === 'boolean') {
    return value ? 'TRUE' : 'FALSE';
  }
  const str = String(value);
  if (/^[A-Za-z0-9_.-]+$/.test(str)) {
    return str;
  }
  return `'${str.replace(/\\/g, '\\\\').replace(/'/g, "\\'")}'`;
}

export function formatCosmosCommandString(target, commandName, params = {}) {
  const t = String(target ?? '').trim();
  const c = String(commandName ?? '').trim();
  if (!SAFE_IDENT_RE.test(t) || !SAFE_IDENT_RE.test(c)) {
    throw new Error(`Invalid COSMOS target/command identifier: "${t}" "${c}"`);
  }
  const entries = Object.entries(params ?? {});
  if (entries.length === 0) {
    return `${t} ${c}`;
  }
  const formatted = entries.map(([k, v]) => {
    if (!SAFE_IDENT_RE.test(k)) {
      throw new Error(`Invalid COSMOS parameter name: "${k}"`);
    }
    return `${k} ${formatCosmosArgValue(v)}`;
  });
  return `${t} ${c} with ${formatted.join(', ')}`;
}

export class OpenC3CosmosAdapter {
  /**
   * @param {{
   *   baseUrl: string,
   *   apiPath?: string,
   *   scope?: string,
   *   authToken?: string,
   *   ledgerPath?: string,
   *   fetchImpl?: typeof fetch,
   * }} options
   */
  constructor(options) {
    if (!options?.baseUrl) {
      throw new Error('OpenC3CosmosAdapter requires options.baseUrl');
    }
    this.baseUrl = String(options.baseUrl).replace(/\/+$/, '');
    this.apiPath = options.apiPath ?? '/openc3-api/api';
    this.scope = options.scope ?? 'DEFAULT';
    this.authToken = options.authToken ?? null;
    this.ledgerPath = options.ledgerPath ?? null;
    this.fetchImpl = options.fetchImpl ?? globalThis.fetch;
    this.nextRpcId = 1;

    /** @type {Map<string, Record<string, any>>} */
    this.receiptLedger = new Map();
    if (this.ledgerPath && fs.existsSync(this.ledgerPath)) {
      this.#loadLedger();
    }
  }

  get rpcUrl() {
    const clean = this.apiPath.startsWith('/') ? this.apiPath : `/${this.apiPath}`;
    return `${this.baseUrl}${clean}`;
  }

  async #rpc(method, params, scope = this.scope) {
    const id = this.nextRpcId++;
    const payload = {
      jsonrpc: '2.0',
      method,
      params,
      keyword_params: { scope },
      id,
    };
    const headers = { 'Content-Type': 'application/json' };
    if (this.authToken) {
      headers.Authorization = this.authToken;
    }

    const res = await this.fetchImpl(this.rpcUrl, {
      method: 'POST',
      headers,
      body: JSON.stringify(payload),
    });
    if (!res.ok) {
      const text = await res.text().catch(() => '');
      throw new Error(`COSMOS JSON-RPC HTTP ${res.status}: ${text.slice(0, 200)}`);
    }
    const body = await res.json();
    if (body.error) {
      const err = new Error(`COSMOS JSON-RPC error ${body.error.code}: ${body.error.message}`);
      err.rpcError = body.error;
      throw err;
    }
    return { id, result: body.result, requestPayload: payload };
  }

  /**
   * Dispatch a COSMOS command via JSON-RPC 2.0 `cmd` with idempotent receipt ledger.
   */
  async sendCommand({
    commandId,
    target,
    commandName,
    params = {},
    bypassHazardousCheck = false,
    scope = this.scope,
  }) {
    if (!commandId) {
      throw new Error('COSMOS sendCommand requires a unique commandId for idempotency');
    }
    if (this.receiptLedger.has(commandId)) {
      return {
        ...this.receiptLedger.get(commandId),
        duplicate: true,
      };
    }

    const commandString = formatCosmosCommandString(target, commandName, params);
    const method = bypassHazardousCheck ? 'cmd_no_hazardous_check' : 'cmd';
    const rpc = await this.#rpc(method, [commandString], scope);
    const receipt = {
      commandId,
      duplicate: false,
      method,
      scope,
      target,
      commandName,
      commandString,
      commandSha256: sha256Hex(`${scope}|${method}|${commandString}`),
      rpcId: rpc.id,
      result: rpc.result,
      dispatchedAtUtc: new Date().toISOString(),
    };
    this.receiptLedger.set(commandId, receipt);
    this.#appendLedger(receipt);
    return receipt;
  }

  /**
   * Map an SDN analysis/action dispatch into a COSMOS command.
   */
  async dispatchAnalysisAction(action) {
    if (!action?.actionId || !action?.target || !action?.commandName) {
      throw new Error('SDN analysis action requires actionId, target, and commandName');
    }
    return this.sendCommand({
      commandId: action.actionId,
      target: action.target,
      commandName: action.commandName,
      params: action.arguments ?? action.params ?? {},
      bypassHazardousCheck: Boolean(action.bypassHazardousCheck),
      scope: action.scope ?? this.scope,
    });
  }

  /**
   * Query a single COSMOS telemetry value via JSON-RPC 2.0 `tlm`.
   */
  async getTelemetryValue(target, packet, item, { valueType = 'CONVERTED', scope = this.scope } = {}) {
    if (!SAFE_IDENT_RE.test(target) || !SAFE_IDENT_RE.test(packet) || !SAFE_IDENT_RE.test(item)) {
      throw new Error('Invalid COSMOS telemetry identifier');
    }
    const rpc = await this.#rpc('tlm', [`${target} ${packet} ${item}`, valueType], scope);
    return {
      target,
      packet,
      item,
      valueType,
      value: rpc.result,
      rpcId: rpc.id,
    };
  }

  /**
   * Query an entire COSMOS telemetry packet via JSON-RPC 2.0 `get_tlm_packet`.
   */
  async getTelemetryPacket(target, packet, { staleTime = 30, valueType = 'CONVERTED', scope = this.scope } = {}) {
    if (!SAFE_IDENT_RE.test(target) || !SAFE_IDENT_RE.test(packet)) {
      throw new Error('Invalid COSMOS target/packet identifier');
    }
    const rpc = await this.#rpc('get_tlm_packet', [`${target} ${packet}`, staleTime, valueType], scope);
    const rows = Array.isArray(rpc.result) ? rpc.result : [];
    const items = rows.map((row) => ({
      name: row[0],
      value: row[1],
      limitsState: row[2] ?? 'UNKNOWN',
    }));
    const itemMap = Object.fromEntries(items.map((it) => [it.name, it.value]));
    return {
      target,
      packet,
      scope,
      items,
      itemMap,
      raw: rows,
      rpcId: rpc.id,
      receivedAtUtc: new Date().toISOString(),
    };
  }

  #loadLedger() {
    const lines = fs.readFileSync(this.ledgerPath, 'utf8').split(/\r?\n/).filter(Boolean);
    for (const line of lines) {
      const entry = JSON.parse(line);
      if (entry?.commandId) {
        this.receiptLedger.set(entry.commandId, entry);
      }
    }
  }

  #appendLedger(receipt) {
    if (!this.ledgerPath) return;
    fs.mkdirSync(path.dirname(this.ledgerPath), { recursive: true });
    fs.appendFileSync(this.ledgerPath, `${JSON.stringify(receipt)}\n`, 'utf8');
  }
}

// ---------------------------------------------------------------------------
// 3. Anduril Lattice Entity Manager Adapter
// ---------------------------------------------------------------------------

const LATTICE_MAX_EXPIRY_MS = 30 * 24 * 60 * 60 * 1000;
const LATTICE_TASK_STATUSES = new Set([
  'TASK_STATUS_CREATED',
  'TASK_STATUS_ACCEPTED',
  'TASK_STATUS_EXECUTING',
  'TASK_STATUS_COMPLETE',
  'TASK_STATUS_FAILED',
  'TASK_STATUS_CANCELLED',
]);

export class AndurilLatticeAdapter {
  /**
   * @param {{
   *   baseUrl: string,
   *   authToken?: string,
   *   integrationName?: string,
   *   dataType?: string,
   *   defaultExpirySeconds?: number,
   *   fetchImpl?: typeof fetch,
   * }} options
   */
  constructor(options) {
    if (!options?.baseUrl) {
      throw new Error('AndurilLatticeAdapter requires options.baseUrl');
    }
    this.baseUrl = String(options.baseUrl).replace(/\/+$/, '');
    this.authToken = options.authToken ?? null;
    this.integrationName = options.integrationName ?? 'space-data-network';
    this.dataType = options.dataType ?? 'sdn_space_track';
    this.defaultExpirySeconds = Number(options.defaultExpirySeconds ?? 3600);
    this.fetchImpl = options.fetchImpl ?? globalThis.fetch;
  }

  /**
   * Build and validate a Lattice Entity Manager entity payload.
   */
  buildEntity(input) {
    if (!input?.entityId) {
      throw new Error('Lattice entity requires entityId');
    }
    const nowMs = Date.now();
    const expiryTime = input.expiryTime
      ?? new Date(nowMs + this.defaultExpirySeconds * 1000).toISOString();
    const expiryMs = Date.parse(expiryTime);
    if (!Number.isFinite(expiryMs) || expiryMs <= nowMs) {
      throw new Error(`Lattice expiryTime must be a valid future RFC 3339 timestamp, got "${expiryTime}"`);
    }
    if (expiryMs - nowMs > LATTICE_MAX_EXPIRY_MS) {
      throw new Error('Lattice expiryTime cannot exceed 30 days in the future');
    }

    const pos = input.location?.position ?? input.location ?? {};
    const lat = Number(pos.latitudeDegrees ?? pos.lat);
    const lon = Number(pos.longitudeDegrees ?? pos.lon);
    const altMeters = Number(pos.altitudeHaeMeters ?? pos.altMeters ?? 0);
    if (!Number.isFinite(lat) || lat < -90 || lat > 90) {
      throw new Error(`Invalid WGS-84 latitudeDegrees: ${lat}`);
    }
    if (!Number.isFinite(lon) || lon < -180 || lon > 180) {
      throw new Error(`Invalid WGS-84 longitudeDegrees: ${lon}`);
    }

    const vel = input.velocity ?? input.location?.velocityEnu ?? {};
    const velocity = {
      e: Number(vel.e ?? vel.eastMps ?? 0),
      n: Number(vel.n ?? vel.northMps ?? 0),
      u: Number(vel.u ?? vel.upMps ?? 0),
      ...(vel.frame ? { frame: vel.frame } : { frame: 'ENU' }),
    };
    const speedMps = input.speedMps !== undefined
      ? Number(input.speedMps)
      : Math.hypot(velocity.e, velocity.n, velocity.u);

    const payload = {
      entityId: String(input.entityId),
      isLive: input.isLive !== false,
      expiryTime,
      location: {
        position: {
          latitudeDegrees: lat,
          longitudeDegrees: lon,
          altitudeHaeMeters: altMeters,
        },
        velocityEnu: {
          e: velocity.e,
          n: velocity.n,
          u: velocity.u,
        },
        speedMps,
      },
      velocity,
      milView: {
        disposition: input.milView?.disposition ?? 'DISPOSITION_NEUTRAL',
        environment: input.milView?.environment ?? 'ENVIRONMENT_SPACE',
        ...(input.milView?.nationality ? { nationality: input.milView.nationality } : {}),
      },
      ontology: {
        template: input.ontology?.template ?? 'TEMPLATE_TRACK',
        platformType: input.ontology?.platformType ?? 'Spacecraft',
        ...(input.ontology?.specificType ? { specificType: input.ontology.specificType } : {}),
      },
      provenance: {
        integrationName: input.provenance?.integrationName ?? this.integrationName,
        dataType: input.provenance?.dataType ?? this.dataType,
        sourceUpdateTime: input.provenance?.sourceUpdateTime ?? new Date(nowMs).toISOString(),
      },
      ...(input.aliases ? { aliases: input.aliases } : {}),
      ...(input.taskStatus ? { taskStatus: input.taskStatus } : {}),
    };

    return payload;
  }

  /**
   * Upsert a Lattice entity via PUT /api/v1/entities/:entityId.
   */
  async upsertEntity(input) {
    const payload = this.buildEntity(input);
    const bodyText = JSON.stringify(payload);
    const headers = { 'Content-Type': 'application/json' };
    if (this.authToken) {
      headers.Authorization = this.authToken.startsWith('Bearer ')
        ? this.authToken
        : `Bearer ${this.authToken}`;
    }

    const url = `${this.baseUrl}/api/v1/entities/${encodeURIComponent(payload.entityId)}`;
    const res = await this.fetchImpl(url, {
      method: 'PUT',
      headers,
      body: bodyText,
    });
    const text = await res.text().catch(() => '');
    if (!res.ok) {
      throw new Error(`Lattice entity upsert HTTP ${res.status}: ${text.slice(0, 200)}`);
    }

    return {
      ok: true,
      status: res.status,
      entityId: payload.entityId,
      expiryTime: payload.expiryTime,
      payloadSha256: sha256Hex(bodyText),
      entity: payload,
      response: text ? JSON.parse(text) : {},
    };
  }

  /**
   * Convert a canonical SDS $TRK record into a Lattice Entity and upsert it.
   */
  async upsertFromSdsTrack(trkRecord, options = {}) {
    const entityId = options.entityId ?? trkRecord.ID ?? trkRecord.TRK_ID;
    const speedMps = (trkRecord.SPD ?? 0) * 1000;
    const headingRad = ((trkRecord.HDNG ?? 0) * Math.PI) / 180;
    const velocity = options.velocity ?? {
      e: Number((speedMps * Math.sin(headingRad)).toFixed(6)),
      n: Number((speedMps * Math.cos(headingRad)).toFixed(6)),
      u: 0,
    };

    return this.upsertEntity({
      entityId,
      isLive: trkRecord.TRK_STAT !== 'DROPPED' && trkRecord.TRK_STAT !== 'DEAD',
      expiryTime: options.expiryTime,
      location: {
        latitudeDegrees: trkRecord.LAT,
        longitudeDegrees: trkRecord.LON,
        altitudeHaeMeters: (trkRecord.ALT ?? 0) * 1000,
      },
      velocity,
      speedMps,
      milView: {
        disposition: options.disposition ?? 'DISPOSITION_NEUTRAL',
        environment: `ENVIRONMENT_${String(trkRecord.ENVIRONMENT ?? 'SPACE').toUpperCase()}`,
        nationality: trkRecord.OBJ_NAT,
      },
      ontology: {
        template: options.template ?? 'TEMPLATE_TRACK',
        platformType: trkRecord.OBJ_PLAT ?? trkRecord.OBJ_TYPE ?? 'Spacecraft',
        specificType: trkRecord.OBJ_SPEC,
      },
      provenance: {
        integrationName: options.integrationName ?? this.integrationName,
        dataType: options.dataType ?? 'sds_trk',
        sourceUpdateTime: trkRecord.TS ?? trkRecord.MSG_TS ?? new Date().toISOString(),
      },
      aliases: trkRecord.CALL_SIGN ? { name: trkRecord.CALL_SIGN } : undefined,
    });
  }

  /**
   * Update Lattice tasking execution status via POST /api/v1/tasks/:taskId/status.
   */
  async updateTaskingStatus(taskId, { status, entityId, message = '', progress = undefined, updatedAtUtc = undefined }) {
    if (!taskId) {
      throw new Error('Lattice updateTaskingStatus requires taskId');
    }
    const normalized = String(status ?? '').toUpperCase();
    if (!LATTICE_TASK_STATUSES.has(normalized)) {
      throw new Error(`Invalid Lattice task status "${status}". Expected one of: ${[...LATTICE_TASK_STATUSES].join(', ')}`);
    }

    const payload = {
      taskId: String(taskId),
      ...(entityId ? { entityId: String(entityId) } : {}),
      status: normalized,
      message,
      ...(progress !== undefined ? { progress: Number(progress) } : {}),
      updatedAt: updatedAtUtc ?? new Date().toISOString(),
      provenance: {
        integrationName: this.integrationName,
        dataType: 'sdn_task_status',
      },
    };
    const bodyText = JSON.stringify(payload);
    const headers = { 'Content-Type': 'application/json' };
    if (this.authToken) {
      headers.Authorization = this.authToken.startsWith('Bearer ')
        ? this.authToken
        : `Bearer ${this.authToken}`;
    }

    const url = `${this.baseUrl}/api/v1/tasks/${encodeURIComponent(taskId)}/status`;
    const res = await this.fetchImpl(url, {
      method: 'POST',
      headers,
      body: bodyText,
    });
    const text = await res.text().catch(() => '');
    if (!res.ok) {
      throw new Error(`Lattice task status HTTP ${res.status}: ${text.slice(0, 200)}`);
    }
    return {
      ok: true,
      status: res.status,
      taskId: payload.taskId,
      taskStatus: payload.status,
      payloadSha256: sha256Hex(bodyText),
      response: text ? JSON.parse(text) : {},
    };
  }
}
