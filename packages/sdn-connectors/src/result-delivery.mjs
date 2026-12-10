/**
 * CAP-327: External Result Push Destinations
 *
 * Per-run delivery fan-out pushing analysis outputs to all three outside destinations:
 *   1. S3-Compatible Object Storage — real AWS Signature Version 4 (SigV4) signed PUT
 *      uploader (HMAC-SHA256 chain AWS4 -> date -> region -> service -> aws4_request,
 *      x-amz-content-sha256, x-amz-date).
 *   2. Metrics Dashboards — Prometheus Pushgateway exposition text 0.0.4
 *      (PUT /metrics/job/...) AND OTLP/HTTP JSON metrics export (POST /v1/metrics).
 *   3. Signed Webhooks — POST delivery with HMAC-SHA256 X-SDN-Signature-256: sha256=...
 *      verification header, deterministic retry on 5xx, and delivery receipt ledger.
 */

import crypto from 'node:crypto';

function sha256Hex(data) {
  return crypto.createHash('sha256').update(data).digest('hex');
}

function hmacSha256(key, data) {
  return crypto.createHmac('sha256', key).update(data, 'utf8').digest();
}

function hmacSha256Hex(key, data) {
  return crypto.createHmac('sha256', key).update(data, 'utf8').digest('hex');
}

function toBuffer(body) {
  if (body === undefined || body === null) return Buffer.alloc(0);
  if (Buffer.isBuffer(body)) return body;
  if (body instanceof Uint8Array) return Buffer.from(body.buffer, body.byteOffset, body.byteLength);
  if (typeof body === 'string') return Buffer.from(body, 'utf8');
  return Buffer.from(JSON.stringify(body), 'utf8');
}

// ---------------------------------------------------------------------------
// 1. AWS Signature Version 4 (SigV4) & S3-Compatible Object Storage Deliverer
// ---------------------------------------------------------------------------

/**
 * RFC 3986 URI encoding required by AWS SigV4.
 * @param {string} input
 * @param {boolean} [encodeSlash=true]
 */
export function awsUriEncode(input, encodeSlash = true) {
  const bytes = Buffer.from(String(input), 'utf8');
  let out = '';
  for (const byte of bytes) {
    const isUnreserved = (byte >= 0x41 && byte <= 0x5a) // A-Z
      || (byte >= 0x61 && byte <= 0x7a) // a-z
      || (byte >= 0x30 && byte <= 0x39) // 0-9
      || byte === 0x2d // -
      || byte === 0x5f // _
      || byte === 0x2e // .
      || byte === 0x7e; // ~
    if (isUnreserved || (!encodeSlash && byte === 0x2f)) {
      out += String.fromCharCode(byte);
    } else {
      out += `%${byte.toString(16).toUpperCase().padStart(2, '0')}`;
    }
  }
  return out;
}

export function formatAmzDate(date = new Date()) {
  const d = date instanceof Date ? date : new Date(date);
  if (Number.isNaN(d.getTime())) {
    throw new Error(`Invalid SigV4 signing date: ${date}`);
  }
  const iso = d.toISOString(); // YYYY-MM-DDTHH:mm:ss.sssZ
  const amzDate = `${iso.slice(0, 4)}${iso.slice(5, 7)}${iso.slice(8, 10)}T${iso.slice(11, 13)}${iso.slice(14, 16)}${iso.slice(17, 19)}Z`;
  const dateStamp = amzDate.slice(0, 8);
  return { amzDate, dateStamp };
}

export function canonicalizeQueryString(rawQuery) {
  if (!rawQuery) return '';
  const query = rawQuery.startsWith('?') ? rawQuery.slice(1) : rawQuery;
  if (!query) return '';
  const pairs = query.split('&').filter(Boolean).map((segment) => {
    const eqIdx = segment.indexOf('=');
    const rawKey = eqIdx >= 0 ? segment.slice(0, eqIdx) : segment;
    const rawVal = eqIdx >= 0 ? segment.slice(eqIdx + 1) : '';
    const decodedKey = decodeURIComponent(rawKey.replace(/\+/g, '%20'));
    const decodedVal = decodeURIComponent(rawVal.replace(/\+/g, '%20'));
    return [awsUriEncode(decodedKey, true), awsUriEncode(decodedVal, true)];
  });
  pairs.sort((a, b) => {
    if (a[0] < b[0]) return -1;
    if (a[0] > b[0]) return 1;
    if (a[1] < b[1]) return -1;
    if (a[1] > b[1]) return 1;
    return 0;
  });
  return pairs.map(([k, v]) => `${k}=${v}`).join('&');
}

/**
 * Derive the AWS SigV4 signing key via the 4-step HMAC-SHA256 chain:
 *   AWS4<secret> -> dateStamp -> region -> service -> aws4_request
 */
export function deriveAwsV4SigningKey(secretAccessKey, dateStamp, region, service) {
  const kDate = hmacSha256(`AWS4${secretAccessKey}`, dateStamp);
  const kRegion = hmacSha256(kDate, region);
  const kService = hmacSha256(kRegion, service);
  return hmacSha256(kService, 'aws4_request');
}

/**
 * Sign an HTTP request with AWS Signature Version 4 (AWS4-HMAC-SHA256).
 *
 * @param {{
 *   method: string,
 *   url: string,
 *   headers?: Record<string, string>,
 *   body?: string | Uint8Array | Buffer,
 *   accessKeyId: string,
 *   secretAccessKey: string,
 *   sessionToken?: string,
 *   region: string,
 *   service: string,
 *   amzDate?: string,
 *   date?: Date | string,
 *   includeContentSha256Header?: boolean,
 * }} params
 */
export function signAwsV4(params) {
  const method = String(params.method || 'GET').toUpperCase();
  const parsedUrl = new URL(params.url);
  const region = String(params.region || 'us-east-1');
  const service = String(params.service || 's3');
  const accessKeyId = String(params.accessKeyId ?? '');
  const secretAccessKey = String(params.secretAccessKey ?? '');
  if (!accessKeyId || !secretAccessKey) {
    throw new Error('AWS SigV4 requires accessKeyId and secretAccessKey');
  }

  let amzDate = params.amzDate;
  let dateStamp;
  if (amzDate) {
    if (!/^\d{8}T\d{6}Z$/.test(amzDate)) {
      throw new Error(`Invalid amzDate "${amzDate}", expected YYYYMMDDTHHMMSSZ`);
    }
    dateStamp = amzDate.slice(0, 8);
  } else {
    const formatted = formatAmzDate(params.date ?? new Date());
    amzDate = formatted.amzDate;
    dateStamp = formatted.dateStamp;
  }

  const bodyBuf = toBuffer(params.body);
  const payloadHash = sha256Hex(bodyBuf);

  // Normalize headers into lowercase key -> trimmed values
  const normalizedHeaders = new Map();
  const addHeader = (k, v) => {
    const lk = String(k).toLowerCase().trim();
    const cleaned = String(v).trim().replace(/[ \t]+/g, ' ');
    if (normalizedHeaders.has(lk)) {
      normalizedHeaders.get(lk).push(cleaned);
    } else {
      normalizedHeaders.set(lk, [cleaned]);
    }
  };

  for (const [k, v] of Object.entries(params.headers ?? {})) {
    if (v === undefined || v === null) continue;
    if (k.toLowerCase() === 'authorization') continue;
    addHeader(k, v);
  }

  if (!normalizedHeaders.has('host')) {
    addHeader('host', parsedUrl.host);
  }
  if (!normalizedHeaders.has('x-amz-date')) {
    addHeader('x-amz-date', amzDate);
  }
  const includeContentSha = params.includeContentSha256Header ?? (service === 's3');
  if (includeContentSha && !normalizedHeaders.has('x-amz-content-sha256')) {
    addHeader('x-amz-content-sha256', payloadHash);
  }
  if (params.sessionToken && !normalizedHeaders.has('x-amz-security-token')) {
    addHeader('x-amz-security-token', params.sessionToken);
  }

  const sortedHeaderKeys = Array.from(normalizedHeaders.keys()).sort();
  const canonicalHeaders = sortedHeaderKeys
    .map((k) => `${k}:${normalizedHeaders.get(k).join(',')}\n`)
    .join('');
  const signedHeaders = sortedHeaderKeys.join(';');

  const rawPathname = parsedUrl.pathname || '/';
  const canonicalUri = rawPathname
    .split('/')
    .map((seg) => awsUriEncode(decodeURIComponent(seg), true))
    .join('/') || '/';
  const canonicalQuery = canonicalizeQueryString(parsedUrl.search);

  const canonicalRequest = [
    method,
    canonicalUri,
    canonicalQuery,
    canonicalHeaders,
    signedHeaders,
    payloadHash,
  ].join('\n');

  const credentialScope = `${dateStamp}/${region}/${service}/aws4_request`;
  const stringToSign = [
    'AWS4-HMAC-SHA256',
    amzDate,
    credentialScope,
    sha256Hex(canonicalRequest),
  ].join('\n');

  const signingKey = deriveAwsV4SigningKey(secretAccessKey, dateStamp, region, service);
  const signature = hmacSha256Hex(signingKey, stringToSign);
  const authorization = `AWS4-HMAC-SHA256 Credential=${accessKeyId}/${credentialScope}, SignedHeaders=${signedHeaders}, Signature=${signature}`;

  const headers = {};
  for (const key of sortedHeaderKeys) {
    headers[key] = normalizedHeaders.get(key).join(',');
  }
  headers.authorization = authorization;

  return {
    authorization,
    signature,
    amzDate,
    dateStamp,
    credentialScope,
    signedHeaders,
    payloadHash,
    canonicalRequest,
    stringToSign,
    headers,
  };
}

export class S3ResultDeliverer {
  /**
   * @param {{
   *   endpoint: string,
   *   region?: string,
   *   accessKeyId: string,
   *   secretAccessKey: string,
   *   sessionToken?: string,
   *   bucket?: string,
   *   fetchImpl?: typeof fetch,
   * }} options
   */
  constructor(options) {
    if (!options?.endpoint) {
      throw new Error('S3ResultDeliverer requires options.endpoint');
    }
    this.endpoint = String(options.endpoint).replace(/\/+$/, '');
    this.region = options.region ?? 'us-east-1';
    this.accessKeyId = options.accessKeyId;
    this.secretAccessKey = options.secretAccessKey;
    this.sessionToken = options.sessionToken;
    this.defaultBucket = options.bucket;
    this.fetchImpl = options.fetchImpl ?? globalThis.fetch;
  }

  /**
   * Upload an object to S3-compatible object storage using a SigV4-signed PUT request.
   */
  async putObject({ bucket = this.defaultBucket, key, body, contentType = 'application/octet-stream', metadata = {}, date = undefined }) {
    if (!bucket || !key) {
      throw new Error('S3ResultDeliverer.putObject requires bucket and key');
    }
    const cleanKey = String(key).replace(/^\/+/, '');
    const encodedPath = `/${encodeURIComponent(bucket)}/${cleanKey.split('/').map(encodeURIComponent).join('/')}`;
    const url = `${this.endpoint}${encodedPath}`;
    const bodyBuf = toBuffer(body);

    const requestHeaders = {
      'content-type': contentType,
    };
    for (const [mk, mv] of Object.entries(metadata ?? {})) {
      requestHeaders[`x-amz-meta-${String(mk).toLowerCase()}`] = String(mv);
    }

    const signed = signAwsV4({
      method: 'PUT',
      url,
      headers: requestHeaders,
      body: bodyBuf,
      accessKeyId: this.accessKeyId,
      secretAccessKey: this.secretAccessKey,
      sessionToken: this.sessionToken,
      region: this.region,
      service: 's3',
      date,
      includeContentSha256Header: true,
    });

    // Omit explicit 'host' header when handing to undici/fetch so fetch sets it from URL cleanly,
    // while keeping x-amz-date, x-amz-content-sha256, authorization, and custom headers intact.
    const wireHeaders = { ...signed.headers };
    delete wireHeaders.host;

    const response = await this.fetchImpl(url, {
      method: 'PUT',
      headers: wireHeaders,
      body: bodyBuf,
    });
    const text = await response.text().catch(() => '');
    if (!response.ok) {
      throw new Error(`S3 PUT ${encodedPath} failed HTTP ${response.status}: ${text.slice(0, 200)}`);
    }

    return {
      ok: true,
      status: response.status,
      bucket,
      key: cleanKey,
      url,
      etag: response.headers.get('etag') ?? `"${crypto.createHash('md5').update(bodyBuf).digest('hex')}"`,
      payloadSha256: signed.payloadHash,
      amzDate: signed.amzDate,
      signature: signed.signature,
      authorization: signed.authorization,
      bytes: bodyBuf.byteLength,
    };
  }
}

// ---------------------------------------------------------------------------
// 2. Metrics Dashboards: Prometheus Pushgateway (0.0.4) & OTLP/HTTP Metrics
// ---------------------------------------------------------------------------

const PROM_NAME_RE = /^[a-zA-Z_:][a-zA-Z0-9_:]*$/;
const PROM_LABEL_RE = /^[a-zA-Z_][a-zA-Z0-9_]*$/;

function escapePromHelp(text) {
  return String(text ?? '').replace(/\\/g, '\\\\').replace(/\n/g, '\\n');
}

function escapePromLabelValue(val) {
  return String(val ?? '')
    .replace(/\\/g, '\\\\')
    .replace(/"/g, '\\"')
    .replace(/\n/g, '\\n');
}

/**
 * Format metrics in Prometheus text exposition format 0.0.4.
 * @param {Array<{
 *   name: string,
 *   type?: 'gauge' | 'counter' | 'untyped',
 *   help?: string,
 *   value: number,
 *   labels?: Record<string, string | number>,
 *   timestampMs?: number,
 * }>} metrics
 */
export function formatPrometheusExposition(metrics) {
  if (!Array.isArray(metrics) || metrics.length === 0) {
    throw new Error('Prometheus exposition requires at least one metric');
  }
  const byName = new Map();
  for (const m of metrics) {
    if (!PROM_NAME_RE.test(m.name)) {
      throw new Error(`Invalid Prometheus metric name "${m.name}"`);
    }
    if (!Number.isFinite(Number(m.value))) {
      throw new Error(`Metric "${m.name}" value must be finite`);
    }
    if (!byName.has(m.name)) {
      byName.set(m.name, {
        name: m.name,
        type: m.type ?? 'gauge',
        help: m.help ?? `${m.name} metric exported by Space Data Network`,
        samples: [],
      });
    }
    byName.get(m.name).samples.push(m);
  }

  const lines = [];
  for (const group of byName.values()) {
    lines.push(`# HELP ${group.name} ${escapePromHelp(group.help)}`);
    lines.push(`# TYPE ${group.name} ${group.type}`);
    for (const s of group.samples) {
      const labelPairs = Object.entries(s.labels ?? {}).map(([k, v]) => {
        if (!PROM_LABEL_RE.test(k)) {
          throw new Error(`Invalid Prometheus label name "${k}"`);
        }
        return `${k}="${escapePromLabelValue(v)}"`;
      });
      const labelStr = labelPairs.length > 0 ? `{${labelPairs.join(',')}}` : '';
      const tsSuffix = s.timestampMs !== undefined && Number.isFinite(Number(s.timestampMs))
        ? ` ${Math.trunc(Number(s.timestampMs))}`
        : '';
      lines.push(`${group.name}${labelStr} ${Number(s.value)}${tsSuffix}`);
    }
  }
  return `${lines.join('\n')}\n`;
}

export class PrometheusPushgatewayDeliverer {
  constructor(options) {
    if (!options?.baseUrl) {
      throw new Error('PrometheusPushgatewayDeliverer requires options.baseUrl');
    }
    this.baseUrl = String(options.baseUrl).replace(/\/+$/, '');
    this.authHeader = options.authHeader ?? null;
    this.fetchImpl = options.fetchImpl ?? globalThis.fetch;
  }

  async push({ job, instance = undefined, groupingLabels = {}, metrics }) {
    if (!job) {
      throw new Error('PrometheusPushgatewayDeliverer.push requires job');
    }
    const body = formatPrometheusExposition(metrics);
    const segments = [`/metrics/job/${encodeURIComponent(job)}`];
    if (instance) {
      segments.push(`/instance/${encodeURIComponent(instance)}`);
    }
    for (const [k, v] of Object.entries(groupingLabels ?? {})) {
      segments.push(`/${encodeURIComponent(k)}/${encodeURIComponent(String(v))}`);
    }
    const url = `${this.baseUrl}${segments.join('')}`;
    const headers = {
      'Content-Type': 'text/plain; version=0.0.4; charset=utf-8',
    };
    if (this.authHeader) {
      headers.Authorization = this.authHeader;
    }

    const res = await this.fetchImpl(url, {
      method: 'PUT',
      headers,
      body,
    });
    const text = await res.text().catch(() => '');
    if (!res.ok) {
      throw new Error(`Prometheus Pushgateway HTTP ${res.status}: ${text.slice(0, 200)}`);
    }
    return {
      ok: true,
      status: res.status,
      url,
      job,
      instance,
      sampleCount: metrics.length,
      expositionText: body,
    };
  }
}

function toOtlpAttribute(key, value) {
  if (typeof value === 'boolean') return { key, value: { boolValue: value } };
  if (typeof value === 'number') {
    return Number.isInteger(value)
      ? { key, value: { intValue: String(value) } }
      : { key, value: { doubleValue: value } };
  }
  return { key, value: { stringValue: String(value) } };
}

/**
 * Build an OpenTelemetry OTLP/HTTP JSON /v1/metrics payload.
 */
export function buildOtlpMetricsPayload({
  serviceName = 'space-data-network',
  serviceVersion = '1.0.0',
  scopeName = 'sdn.connectors.result_delivery',
  scopeVersion = '1.0.0',
  resourceAttributes = {},
  metrics,
}) {
  if (!Array.isArray(metrics) || metrics.length === 0) {
    throw new Error('OTLP metrics export requires at least one metric');
  }
  const nowNano = (BigInt(Date.now()) * 1000000n).toString();
  const otlpMetrics = metrics.map((m) => {
    const tsNano = m.timestampMs !== undefined
      ? (BigInt(Math.trunc(Number(m.timestampMs))) * 1000000n).toString()
      : nowNano;
    const dataPoint = {
      attributes: Object.entries(m.labels ?? {}).map(([k, v]) => toOtlpAttribute(k, v)),
      timeUnixNano: tsNano,
      ...(m.asInt ? { asInt: String(Math.trunc(Number(m.value))) } : { asDouble: Number(m.value) }),
    };

    if (m.type === 'counter' || m.type === 'sum') {
      return {
        name: m.name,
        description: m.help ?? m.description ?? '',
        unit: m.unit ?? '1',
        sum: {
          dataPoints: [{ ...dataPoint, startTimeUnixNano: m.startTimeUnixNano ?? tsNano }],
          aggregationTemporality: 2, // CUMULATIVE
          isMonotonic: true,
        },
      };
    }

    return {
      name: m.name,
      description: m.help ?? m.description ?? '',
      unit: m.unit ?? '1',
      gauge: {
        dataPoints: [dataPoint],
      },
    };
  });

  return {
    resourceMetrics: [
      {
        resource: {
          attributes: [
            toOtlpAttribute('service.name', serviceName),
            toOtlpAttribute('service.version', serviceVersion),
            ...Object.entries(resourceAttributes).map(([k, v]) => toOtlpAttribute(k, v)),
          ],
        },
        scopeMetrics: [
          {
            scope: {
              name: scopeName,
              version: scopeVersion,
            },
            metrics: otlpMetrics,
          },
        ],
      },
    ],
  };
}

export class OtlpHttpMetricsDeliverer {
  constructor(options) {
    if (!options?.baseUrl) {
      throw new Error('OtlpHttpMetricsDeliverer requires options.baseUrl');
    }
    this.baseUrl = String(options.baseUrl).replace(/\/+$/, '');
    this.metricsPath = options.metricsPath ?? '/v1/metrics';
    this.authHeader = options.authHeader ?? null;
    this.serviceName = options.serviceName ?? 'space-data-network';
    this.serviceVersion = options.serviceVersion ?? '1.0.0';
    this.fetchImpl = options.fetchImpl ?? globalThis.fetch;
  }

  async push({ metrics, resourceAttributes = {} }) {
    const payload = buildOtlpMetricsPayload({
      serviceName: this.serviceName,
      serviceVersion: this.serviceVersion,
      resourceAttributes,
      metrics,
    });
    const cleanPath = this.metricsPath.startsWith('/') ? this.metricsPath : `/${this.metricsPath}`;
    const url = `${this.baseUrl}${cleanPath}`;
    const body = JSON.stringify(payload);
    const headers = { 'Content-Type': 'application/json' };
    if (this.authHeader) {
      headers.Authorization = this.authHeader;
    }

    const res = await this.fetchImpl(url, {
      method: 'POST',
      headers,
      body,
    });
    const text = await res.text().catch(() => '');
    if (!res.ok) {
      throw new Error(`OTLP HTTP ${res.status}: ${text.slice(0, 200)}`);
    }
    return {
      ok: true,
      status: res.status,
      url,
      metricCount: metrics.length,
      payloadSha256: sha256Hex(body),
      payload,
    };
  }
}

// ---------------------------------------------------------------------------
// 3. HMAC-SHA256 Signed Webhooks with Deterministic 5xx Retry & Receipt Ledger
// ---------------------------------------------------------------------------

/**
 * Compute canonical `X-SDN-Signature-256: sha256=<hex>` HMAC-SHA256 signature header.
 */
export function computeWebhookSignature(rawBody, secret) {
  if (!secret) {
    throw new Error('Webhook signing requires a non-empty secret');
  }
  const buf = toBuffer(rawBody);
  const digest = crypto.createHmac('sha256', String(secret)).update(buf).digest('hex');
  return `sha256=${digest}`;
}

/**
 * Constant-time verification of `X-SDN-Signature-256` against raw request bytes.
 */
export function verifyWebhookSignature(rawBody, signatureHeader, secret) {
  if (!signatureHeader || typeof signatureHeader !== 'string' || !signatureHeader.startsWith('sha256=')) {
    return false;
  }
  const expected = computeWebhookSignature(rawBody, secret);
  const a = Buffer.from(signatureHeader, 'utf8');
  const b = Buffer.from(expected, 'utf8');
  if (a.length !== b.length) return false;
  return crypto.timingSafeEqual(a, b);
}

export class SignedWebhookDeliverer {
  /**
   * @param {{
   *   secret?: string,
   *   maxAttempts?: number,
   *   retryDelayMs?: number,
   *   fetchImpl?: typeof fetch,
   * }} [options]
   */
  constructor(options = {}) {
    this.defaultSecret = options.secret ?? null;
    this.maxAttempts = Math.max(1, Number(options.maxAttempts ?? 4));
    this.retryDelayMs = Math.max(0, Number(options.retryDelayMs ?? 20));
    this.fetchImpl = options.fetchImpl ?? globalThis.fetch;
    /** @type {Array<Record<string, any>>} */
    this.receiptLedger = [];
  }

  async deliver({
    url,
    eventType = 'sdn.analysis.completed',
    payload,
    deliveryId = undefined,
    secret = this.defaultSecret,
    timestampUtc = undefined,
  }) {
    if (!url) throw new Error('SignedWebhookDeliverer.deliver requires url');
    if (!secret) throw new Error('SignedWebhookDeliverer.deliver requires signing secret');

    const rawBody = typeof payload === 'string' ? payload : JSON.stringify(payload);
    const payloadSha256 = sha256Hex(rawBody);
    const id = deliveryId ?? `wh-${payloadSha256.slice(0, 16)}`;
    const ts = timestampUtc ?? new Date().toISOString();
    const signature = computeWebhookSignature(rawBody, secret);

    const attemptHistory = [];
    let ok = false;
    let finalStatus = 0;
    let finalError = null;

    for (let attempt = 1; attempt <= this.maxAttempts; attempt += 1) {
      const attemptRecord = { attempt, status: 0, ok: false, timestampUtc: new Date().toISOString() };
      try {
        const res = await this.fetchImpl(url, {
          method: 'POST',
          headers: {
            'Content-Type': 'application/json',
            'X-SDN-Signature-256': signature,
            'X-SDN-Delivery-Id': id,
            'X-SDN-Event': eventType,
            'X-SDN-Timestamp': ts,
            'X-SDN-Attempt': String(attempt),
          },
          body: rawBody,
        });
        attemptRecord.status = res.status;
        finalStatus = res.status;

        if (res.ok) {
          attemptRecord.ok = true;
          attemptHistory.push(attemptRecord);
          ok = true;
          finalError = null;
          break;
        }
        const errText = await res.text().catch(() => '');
        attemptRecord.error = `HTTP ${res.status}: ${errText.slice(0, 200)}`;
        attemptHistory.push(attemptRecord);
        finalError = attemptRecord.error;

        const retryable = res.status >= 500 || res.status === 429;
        if (!retryable) {
          break;
        }
      } catch (err) {
        attemptRecord.error = err instanceof Error ? err.message : String(err);
        attemptHistory.push(attemptRecord);
        finalError = attemptRecord.error;
      }

      if (attempt < this.maxAttempts && this.retryDelayMs > 0) {
        await new Promise((resolve) => setTimeout(resolve, this.retryDelayMs * attempt));
      }
    }

    const receipt = {
      deliveryId: id,
      url,
      eventType,
      ok,
      status: finalStatus,
      attempts: attemptHistory.length,
      attemptHistory,
      payloadSha256,
      signature,
      timestampUtc: ts,
      deliveredAtUtc: new Date().toISOString(),
      ...(finalError ? { error: finalError } : {}),
    };
    this.receiptLedger.push(receipt);
    return receipt;
  }
}

// ---------------------------------------------------------------------------
// 4. Per-Run Result Delivery Fan-Out Orchestrator
// ---------------------------------------------------------------------------

export class ResultDeliveryFanout {
  /**
   * @param {{
   *   s3?: S3ResultDeliverer,
   *   prometheus?: PrometheusPushgatewayDeliverer,
   *   otlp?: OtlpHttpMetricsDeliverer,
   *   webhook?: SignedWebhookDeliverer,
   * }} destinations
   */
  constructor(destinations = {}) {
    this.s3 = destinations.s3 ?? null;
    this.prometheus = destinations.prometheus ?? null;
    this.otlp = destinations.otlp ?? null;
    this.webhook = destinations.webhook ?? null;
  }

  /**
   * Fan out one analysis run's artifact, metrics, and webhook notifications.
   */
  async deliverRun({
    runId,
    s3Object = null,
    metrics = [],
    prometheusJob = 'sdn_analysis',
    prometheusInstance = undefined,
    webhooks = [],
  }) {
    const results = {
      runId: String(runId ?? `run-${Date.now()}`),
      deliveredAtUtc: new Date().toISOString(),
      s3: null,
      prometheus: null,
      otlp: null,
      webhooks: [],
      ok: true,
    };

    const tasks = [];

    if (this.s3 && s3Object) {
      tasks.push(
        this.s3.putObject(s3Object).then((r) => {
          results.s3 = r;
        }),
      );
    }

    if (this.prometheus && metrics.length > 0) {
      tasks.push(
        this.prometheus.push({
          job: prometheusJob,
          instance: prometheusInstance ?? results.runId,
          metrics,
        }).then((r) => {
          results.prometheus = r;
        }),
      );
    }

    if (this.otlp && metrics.length > 0) {
      tasks.push(
        this.otlp.push({
          metrics,
          resourceAttributes: { 'sdn.run_id': results.runId },
        }).then((r) => {
          results.otlp = r;
        }),
      );
    }

    if (this.webhook && webhooks.length > 0) {
      for (const hook of webhooks) {
        tasks.push(
          this.webhook.deliver(hook).then((r) => {
            results.webhooks.push(r);
            if (!r.ok) results.ok = false;
          }),
        );
      }
    }

    await Promise.all(tasks);
    return results;
  }
}
