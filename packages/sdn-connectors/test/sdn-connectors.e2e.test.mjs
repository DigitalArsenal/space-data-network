/**
 * Comprehensive End-to-End Test Suite for @sdn/connectors (P22 — stack #759)
 *
 * Spins up real local 127.0.0.1 ephemeral-port HTTP & RFC 6455 WebSocket
 * loopback servers (every server & temp directory cleaned up in finally blocks)
 * and verifies all 5 remaining P22 capabilities end-to-end:
 *   1. CAP-325: Ground-segment telemetry intake ($RFO / $LKS / $TMF -> SDN node)
 *   2. CAP-326: Mission-control connectors (Open MCT, OpenC3 COSMOS, Anduril Lattice)
 *   3. CAP-327: External result delivery (S3 SigV4 + official AWS vectors, Prometheus 0.0.4, OTLP/HTTP, Signed Webhooks)
 *   4. CAP-289: Relational SQL / ODBC bridge (ODBC DSN parser + parameterized SQL <-> SDS + SQLi protection)
 *   5. CAP-291: External data-library publisher (UDL auth gate, dryRun zero-network preview, live endpoints & audit receipts)
 */

import assert from 'node:assert/strict';
import crypto from 'node:crypto';
import fs from 'node:fs';
import http from 'node:http';
import net from 'node:net';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';

import {
  // SDS FlatBuffers
  SDN_STREAM_CONTENT_TYPE,
  decodeSdsFlatBuffer,
  encodeSdsFlatBuffer,
  readSdsFileIdentifier,
  // CAP-325
  GroundTelemetryIntakeAgent,
  computeCcsdsCrc16,
  // CAP-326
  AndurilLatticeAdapter,
  OpenC3CosmosAdapter,
  OpenMctAdapter,
  computeWebSocketAccept,
  decodeWebSocketFrames,
  encodeWebSocketFrame,
  // CAP-327
  OtlpHttpMetricsDeliverer,
  PrometheusPushgatewayDeliverer,
  ResultDeliveryFanout,
  S3ResultDeliverer,
  SignedWebhookDeliverer,
  signAwsV4,
  verifyWebhookSignature,
  // CAP-289
  SqlOdbcBridge,
  formatOdbcConnectionString,
  parseOdbcConnectionString,
  // CAP-291
  AuthorizationRequiredError,
  ExternalLibraryPublisher,
  UdlValidationError,
  fromSdsOmmToUdlElset,
  fromSdsRfoToUdlRfObservation,
  fromSdsTrkToUdlStateVector,
} from '../src/index.mjs';

function readBodyBuffer(req) {
  return new Promise((resolve, reject) => {
    const chunks = [];
    req.on('data', (chunk) => chunks.push(chunk));
    req.on('end', () => resolve(Buffer.concat(chunks)));
    req.on('error', reject);
  });
}

function listenEphemeral(server) {
  return new Promise((resolve, reject) => {
    server.once('error', reject);
    server.listen(0, '127.0.0.1', () => {
      const addr = server.address();
      resolve({
        port: addr.port,
        baseUrl: `http://127.0.0.1:${addr.port}`,
      });
    });
  });
}

function closeServer(server) {
  return new Promise((resolve) => {
    server.close(() => resolve());
    server.closeAllConnections?.();
  });
}

function sha256Hex(data) {
  return crypto.createHash('sha256').update(data).digest('hex');
}

/**
 * Construct a valid CCSDS 132.0-B-2 TM Transfer Frame with 6-byte primary header,
 * payload data, 4-byte OCF trailer, and 2-byte CRC-16-CCITT FECF.
 */
function buildRawCcsdsTmFrame({
  version = 0,
  spacecraftId = 421,
  virtualChannelId = 3,
  ocfFlag = true,
  masterFrameCount = 19,
  virtualFrameCount = 7,
  secHdrFlag = false,
  synchFlag = false,
  packetOrderFlag = false,
  segmentLengthId = 3,
  firstHdrPointer = 0,
  data = Uint8Array.from([0x18, 0x01, 0xc0, 0x00, 0x00, 0x05, 0xde, 0xad, 0xbe, 0xef]),
  ocf = Uint8Array.from([0x01, 0x02, 0x03, 0x04]),
}) {
  const ocfBytes = ocfFlag ? ocf : new Uint8Array(0);
  const bodyLen = 6 + data.length + ocfBytes.length;
  const full = new Uint8Array(bodyLen + 2);
  const view = new DataView(full.buffer);

  const word0 = ((version & 0x03) << 14)
    | ((spacecraftId & 0x03ff) << 4)
    | ((virtualChannelId & 0x07) << 1)
    | (ocfFlag ? 1 : 0);
  const word2 = ((secHdrFlag ? 1 : 0) << 15)
    | ((synchFlag ? 1 : 0) << 14)
    | ((packetOrderFlag ? 1 : 0) << 13)
    | ((segmentLengthId & 0x03) << 11)
    | (firstHdrPointer & 0x07ff);

  view.setUint16(0, word0, false);
  view.setUint8(2, masterFrameCount & 0xff);
  view.setUint8(3, virtualFrameCount & 0xff);
  view.setUint16(4, word2, false);
  full.set(data, 6);
  if (ocfFlag) {
    full.set(ocfBytes, 6 + data.length);
  }
  const crc = computeCcsdsCrc16(full.subarray(0, bodyLen));
  view.setUint16(bodyLen, crc, false);
  return { rawFrame: full, crc };
}

/**
 * Minimal pure-Node RFC 6455 WebSocket client for loopback E2E verification.
 */
function connectWebSocketClient(port, wsPath) {
  return new Promise((resolve, reject) => {
    const key = crypto.randomBytes(16).toString('base64');
    const expectedAccept = computeWebSocketAccept(key);
    const socket = net.connect({ host: '127.0.0.1', port }, () => {
      socket.write(
        `GET ${wsPath} HTTP/1.1\r\n`
        + `Host: 127.0.0.1:${port}\r\n`
        + 'Upgrade: websocket\r\n'
        + 'Connection: Upgrade\r\n'
        + `Sec-WebSocket-Key: ${key}\r\n`
        + 'Sec-WebSocket-Version: 13\r\n\r\n',
      );
    });

    let handshakeDone = false;
    let rawBuf = Buffer.alloc(0);
    const receivedMessages = [];
    const waiters = [];

    const flushWaiters = () => {
      while (waiters.length > 0 && receivedMessages.length > 0) {
        const nextWaiter = waiters.shift();
        nextWaiter(receivedMessages.shift());
      }
    };

    socket.on('error', reject);
    socket.on('data', (chunk) => {
      rawBuf = Buffer.concat([rawBuf, chunk]);
      if (!handshakeDone) {
        const headerEnd = rawBuf.indexOf('\r\n\r\n');
        if (headerEnd < 0) return;
        const headerText = rawBuf.subarray(0, headerEnd).toString('utf8');
        if (!headerText.includes('101 Switching Protocols') || !headerText.includes(expectedAccept)) {
          reject(new Error(`WebSocket handshake rejected: ${headerText}`));
          socket.destroy();
          return;
        }
        handshakeDone = true;
        rawBuf = rawBuf.subarray(headerEnd + 4);
        resolve({
          send(text) {
            socket.write(encodeWebSocketFrame(text, 0x1, true));
          },
          nextMessage(timeoutMs = 3000) {
            if (receivedMessages.length > 0) {
              return Promise.resolve(receivedMessages.shift());
            }
            return new Promise((res, rej) => {
              const timer = setTimeout(() => rej(new Error('WebSocket message timeout')), timeoutMs);
              waiters.push((msg) => {
                clearTimeout(timer);
                res(msg);
              });
            });
          },
          close() {
            socket.end(encodeWebSocketFrame(Buffer.alloc(0), 0x8, true));
            socket.destroy();
          },
        });
      }

      if (handshakeDone && rawBuf.length > 0) {
        const { frames, remaining } = decodeWebSocketFrames(rawBuf);
        rawBuf = remaining;
        for (const frame of frames) {
          if (frame.opcode === 0x1) {
            receivedMessages.push(frame.payload.toString('utf8'));
          }
        }
        flushWaiters();
      }
    });
  });
}

// ===========================================================================
// 1. CAP-325: Ground-Segment Telemetry Intake ($RFO, $LKS, $TMF -> SDN Node)
// ===========================================================================

test('CAP-325: ground-segment telemetry intake maps $RFO/$LKS/$TMF FlatBuffers, deduplicates idempotently, and recovers from transient 503 + local disk buffer', async () => {
  const receivedFrames = [];
  const seenIdempotencyKeys = new Set();
  let transient503Remaining = 2;
  let forceOutage = false;

  const sdnMockServer = http.createServer(async (req, res) => {
    const body = await readBodyBuffer(req);
    if (req.method !== 'POST' || req.url !== '/api/v1/pubsub/publish') {
      res.writeHead(404);
      res.end('not found');
      return;
    }
    if (req.headers.authorization !== 'Bearer test-loopback-token') {
      res.writeHead(401);
      res.end('unauthorized');
      return;
    }
    if (req.headers['content-type'] !== SDN_STREAM_CONTENT_TYPE) {
      res.writeHead(415);
      res.end('unsupported media type');
      return;
    }

    const fileId = readSdsFileIdentifier(body, { sizePrefixed: true });
    if (forceOutage) {
      res.writeHead(503);
      res.end('simulated node outage');
      return;
    }
    if (fileId === '$LKS' && transient503Remaining > 0) {
      transient503Remaining -= 1;
      res.writeHead(503);
      res.end('transient overload');
      return;
    }

    const idempotencyKey = String(req.headers['x-sdn-idempotency-key'] ?? '');
    const decoded = decodeSdsFlatBuffer(body, { sizePrefixed: true });
    receivedFrames.push({
      idempotencyKey,
      schemaHeader: req.headers['x-sdn-schema'],
      stationId: req.headers['x-sdn-station-id'],
      payloadSha256: req.headers['x-sdn-payload-sha256'],
      actualSha256: sha256Hex(body),
      fileId,
      decoded,
    });
    seenIdempotencyKeys.add(idempotencyKey);

    res.writeHead(200, { 'Content-Type': SDN_STREAM_CONTENT_TYPE });
    res.end(body.subarray(0, 12));
  });

  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), 'sdn-cap325-'));
  const bufferPath = path.join(tmpDir, 'station-buffer.json');

  try {
    const { baseUrl } = await listenEphemeral(sdnMockServer);
    const agent = new GroundTelemetryIntakeAgent({
      nodeUrl: baseUrl,
      publishPath: '/api/v1/pubsub/publish',
      stationId: 'SVAL-GS-01',
      stationName: 'Svalbard SatStation',
      stationLat: 78.2297,
      stationLon: 15.4078,
      stationAltKm: 0.458,
      antennaName: 'SG3-13M',
      authToken: 'test-loopback-token',
      maxRetries: 4,
      retryDelayMs: 5,
      bufferPath,
    });

    // 1a. Modem & antenna telemetry -> canonical $RFO
    const rfoSample = {
      passId: 'PASS-20261210-25544-01',
      sequenceNumber: 101,
      satNo: 25544,
      obTime: '2026-12-10T16:30:00.000Z',
      modemId: 'CORTEX-HDR-2',
      esNoDb: 11.4,
      ebNoDb: 14.2,
      carrierLock: true,
      agcDbm: -74.5,
      noisePowerDbm: -102.3,
      noisePowerDensityDbmHz: -168.4,
      azimuthDeg: 148.25,
      azPointingErrorDeg: 0.04,
      elevationDeg: 41.75,
      elPointingErrorDeg: 0.03,
      frequencyMHz: 8212.5042,
      nominalFrequencyMHz: 8212.5,
      bandwidthMHz: 45.0,
      baudRate: 30000000,
      ber: 1.2e-7,
      modulation: '8PSK',
      carrierStandard: 'DVB-S2',
      polarityType: 'RHCP',
    };
    const rfoRes = await agent.ingestModemTelemetry(rfoSample);
    assert.equal(rfoRes.duplicate, false);
    assert.equal(rfoRes.buffered, false);
    assert.equal(rfoRes.receipt.status, 200);
    assert.equal(rfoRes.receipt.fileId, '$RFO');

    // Idempotent duplicate replay must NOT re-POST to SDN node
    const dupRes = await agent.ingestModemTelemetry(rfoSample);
    assert.equal(dupRes.duplicate, true);
    assert.equal(receivedFrames.length, 1);

    // 1b. Pass execution log -> canonical $LKS with simulated 503 -> 503 -> 200 retry recovery
    const lksRes = await agent.ingestPassLog({
      passId: 'PASS-20261210-25544-01',
      satNo: 25544,
      spacecraftName: 'ISS (ZARYA)',
      constellation: 'LEO-STATION',
      band: 'X-BAND',
      linkType: 'DOWNLINK',
      status: 'COMPLETED',
      aosTime: '2026-12-10T16:25:00.000Z',
      losTime: '2026-12-10T16:36:12.000Z',
      downlinkMbps: 150.5,
      uplinkMbps: 2.0,
      framesReceived: 48210,
    });
    assert.equal(lksRes.buffered, false);
    assert.equal(lksRes.receipt.attempts, 3, 'LKS should succeed on attempt 3 after two 503 responses');
    assert.equal(transient503Remaining, 0);

    // 1c. Raw CCSDS 132.0-B-2 transfer frame -> canonical $TMF with CRC-16 validation
    const { rawFrame, crc } = buildRawCcsdsTmFrame({
      spacecraftId: 421,
      virtualChannelId: 3,
      masterFrameCount: 19,
      virtualFrameCount: 7,
      ocfFlag: true,
    });
    const tmfRes = await agent.ingestTransferFrame({ rawFrame });
    assert.equal(tmfRes.mapped.crcValid, true);
    assert.equal(tmfRes.receipt.status, 200);
    assert.equal(tmfRes.receipt.fileId, '$TMF');

    // 1d. Persistent local disk buffering during sustained outage + recovery on restart
    forceOutage = true;
    const outageAgent = new GroundTelemetryIntakeAgent({
      nodeUrl: baseUrl,
      stationId: 'SVAL-GS-01',
      authToken: 'test-loopback-token',
      maxRetries: 1,
      retryDelayMs: 0,
      bufferPath,
    });
    const bufferedRes = await outageAgent.ingestModemTelemetry({
      ...rfoSample,
      sequenceNumber: 102,
      carrierLock: false,
      esNoDb: 1.1,
    });
    assert.equal(bufferedRes.buffered, true);
    assert.equal(outageAgent.buffer.length, 1);

    // Node recovers; new agent instance reloads persisted buffer and flushes cleanly
    forceOutage = false;
    const recoveredAgent = new GroundTelemetryIntakeAgent({
      nodeUrl: baseUrl,
      stationId: 'SVAL-GS-01',
      authToken: 'test-loopback-token',
      maxRetries: 2,
      retryDelayMs: 5,
      bufferPath,
    });
    assert.equal(recoveredAgent.buffer.length, 1);
    const flushRes = await recoveredAgent.flush();
    assert.equal(flushRes.publishedCount, 1);
    assert.equal(flushRes.bufferedCount, 0);

    // Assert exact decoded fields received by SDN node across all 4 published frames
    assert.equal(receivedFrames.length, 4);
    for (const f of receivedFrames) {
      assert.equal(f.payloadSha256, f.actualSha256);
    }

    const rfoRec = receivedFrames[0].decoded.record;
    assert.equal(rfoRec.$schema, '$RFO');
    assert.equal(rfoRec.SAT_NO, 25544);
    assert.equal(rfoRec.DETECTION_STATUS, 'CONFIRMED');
    assert.equal(rfoRec.SYMBOL_TO_NOISE_RATIO, 11.4);
    assert.equal(rfoRec.SNR, 14.2);
    assert.equal(rfoRec.RELATIVE_CARRIER_POWER, -74.5);
    assert.equal(rfoRec.RELATIVE_NOISE_FLOOR, -102.3);
    assert.equal(rfoRec.NOISE_PWR_DENSITY, -168.4);
    assert.equal(rfoRec.AZIMUTH, 148.25);
    assert.equal(rfoRec.AZIMUTH_UNC, 0.04);
    assert.equal(rfoRec.ELEVATION, 41.75);
    assert.equal(rfoRec.ELEVATION_UNC, 0.03);
    assert.ok(Math.abs(rfoRec.FREQUENCY_SHIFT - 0.0042) < 1e-9);

    const lksRec = receivedFrames[1].decoded.record;
    assert.equal(lksRec.$schema, '$LKS');
    assert.equal(lksRec.SAT_NO1, 25544);
    assert.equal(lksRec.LINK_TYPE, 'DOWNLINK');
    assert.equal(lksRec.LINK_STATE, 'TERMINATED');
    assert.equal(lksRec.BAND, 'X-BAND');
    assert.equal(lksRec.DATA_RATE1_TO2, 150.5);
    assert.equal(lksRec.END_POINT1_NAME, 'Svalbard SatStation');

    const tmfRec = receivedFrames[2].decoded.record;
    assert.equal(tmfRec.$schema, '$TMF');
    assert.equal(tmfRec.SPACECRAFT_ID, 421);
    assert.equal(tmfRec.VIRTUAL_CHANNEL_ID, 3);
    assert.equal(tmfRec.OCF_FLAG, true);
    assert.equal(tmfRec.MASTER_FRAME_COUNT, 19);
    assert.equal(tmfRec.VIRTUAL_FRAME_COUNT, 7);
    assert.equal(tmfRec.FECF, crc);
    assert.deepEqual(Array.from(tmfRec.OCF), [1, 2, 3, 4]);

    const unlockedRfoRec = receivedFrames[3].decoded.record;
    assert.equal(unlockedRfoRec.DETECTION_STATUS, 'LOST');
  } finally {
    await closeServer(sdnMockServer);
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});

// ===========================================================================
// 2. CAP-326: Mission-Control Connectors (Open MCT, OpenC3 COSMOS, Lattice)
// ===========================================================================

test('CAP-326: Open MCT (dictionary + history + WS/SSE live frames), OpenC3 COSMOS (JSON-RPC 2.0 cmd/tlm/get_tlm_packet + idempotency), and Anduril Lattice (entity upsert + tasking status)', async () => {
  // --- 2a. Open MCT loopback server ---
  const openMct = new OpenMctAdapter({
    namespace: 'sdn.ops',
    name: 'SDN Orbital Ops Telemetry',
    measurements: [
      { key: 'sat.25544.es_n0_db', name: 'Downlink Es/N0', units: 'dB', min: 0, max: 25 },
      { key: 'sat.25544.battery_v', name: 'Bus Battery Voltage', units: 'V', min: 22, max: 32 },
    ],
  });
  const mctServer = openMct.createServer();

  // --- 2b. OpenC3 COSMOS 5.x JSON-RPC 2.0 loopback mock ---
  const cosmosRpcLog = [];
  const cosmosServer = http.createServer(async (req, res) => {
    const raw = (await readBodyBuffer(req)).toString('utf8');
    if (req.method !== 'POST' || req.url !== '/openc3-api/api') {
      res.writeHead(404);
      res.end('not found');
      return;
    }
    if (req.headers.authorization !== 'Bearer test-loopback-token') {
      res.writeHead(401);
      res.end('unauthorized');
      return;
    }
    const rpc = JSON.parse(raw);
    cosmosRpcLog.push(rpc);

    if (rpc.method === 'cmd') {
      res.writeHead(200, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ jsonrpc: '2.0', result: { accepted: true, cmd: rpc.params[0] }, id: rpc.id }));
      return;
    }
    if (rpc.method === 'tlm') {
      res.writeHead(200, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ jsonrpc: '2.0', result: 28.4, id: rpc.id }));
      return;
    }
    if (rpc.method === 'get_tlm_packet') {
      res.writeHead(200, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({
        jsonrpc: '2.0',
        result: [
          ['BUS_VOLTAGE', 28.4, 'GREEN'],
          ['PROP_PRESSURE_BAR', 14.2, 'GREEN'],
          ['ADCS_MODE', 'NADIR_POINTING', 'NORMAL'],
        ],
        id: rpc.id,
      }));
      return;
    }
    res.writeHead(200, { 'Content-Type': 'application/json' });
    res.end(JSON.stringify({ jsonrpc: '2.0', error: { code: -32601, message: 'Method not found' }, id: rpc.id }));
  });

  // --- 2c. Anduril Lattice Entity Manager loopback mock ---
  const latticeEntities = new Map();
  const latticeTaskUpdates = [];
  const latticeServer = http.createServer(async (req, res) => {
    const raw = (await readBodyBuffer(req)).toString('utf8');
    if (req.headers.authorization !== 'Bearer test-loopback-token') {
      res.writeHead(401);
      res.end('unauthorized');
      return;
    }
    if (req.method === 'PUT' && req.url?.startsWith('/api/v1/entities/')) {
      const entityId = decodeURIComponent(req.url.slice('/api/v1/entities/'.length));
      const body = JSON.parse(raw);
      latticeEntities.set(entityId, body);
      res.writeHead(200, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ entityId, accepted: true }));
      return;
    }
    if (req.method === 'POST' && req.url?.startsWith('/api/v1/tasks/') && req.url.endsWith('/status')) {
      const body = JSON.parse(raw);
      latticeTaskUpdates.push(body);
      res.writeHead(200, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ taskId: body.taskId, status: body.status }));
      return;
    }
    res.writeHead(404);
    res.end('not found');
  });

  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), 'sdn-cap326-'));
  let wsClient = null;
  let sseController = null;

  try {
    const mctAddr = await listenEphemeral(mctServer);
    const cosmosAddr = await listenEphemeral(cosmosServer);
    const latticeAddr = await listenEphemeral(latticeServer);

    // ---- Verify Open MCT ----
    const dictRes = await fetch(`${mctAddr.baseUrl}/dictionary.json`);
    assert.equal(dictRes.status, 200);
    const dict = await dictRes.json();
    assert.equal(dict.key, 'sdn.ops');
    assert.equal(dict.measurements.length, 2);
    assert.equal(dict.measurements[0].values[1].hints.domain, 1);

    const t0 = 1796918400000;
    openMct.recordTelemetry('sat.25544.es_n0_db', 9.5, t0);
    openMct.recordTelemetry('sat.25544.es_n0_db', 11.2, t0 + 10000);
    openMct.recordTelemetry('sat.25544.es_n0_db', 12.8, t0 + 20000);

    const histRes = await fetch(
      `${mctAddr.baseUrl}/history/sat.25544.es_n0_db?start=${t0 + 5000}&end=${t0 + 25000}`,
    );
    assert.equal(histRes.status, 200);
    const hist = await histRes.json();
    assert.equal(hist.length, 2);
    assert.equal(hist[0].value, 11.2);
    assert.equal(hist[1].value, 12.8);

    // Live RFC 6455 WebSocket streaming verification
    wsClient = await connectWebSocketClient(mctAddr.port, '/realtime');
    wsClient.send('subscribe sat.25544.es_n0_db');
    const subAck = JSON.parse(await wsClient.nextMessage());
    assert.equal(subAck.type, 'subscribed');
    assert.equal(subAck.id, 'sat.25544.es_n0_db');

    // Live SSE streaming verification in parallel
    sseController = new AbortController();
    const sseRes = await fetch(`${mctAddr.baseUrl}/realtime/sse?ids=sat.25544.es_n0_db`, {
      signal: sseController.signal,
    });
    assert.equal(sseRes.status, 200);
    const sseReader = sseRes.body.getReader();
    const sseFirstChunk = await sseReader.read();
    assert.match(Buffer.from(sseFirstChunk.value).toString('utf8'), /: connected/);

    // Emit live sample and verify BOTH WS and SSE receive it immediately
    openMct.recordTelemetry('sat.25544.es_n0_db', 14.6, t0 + 30000);
    const wsFrame = JSON.parse(await wsClient.nextMessage());
    assert.equal(wsFrame.id, 'sat.25544.es_n0_db');
    assert.equal(wsFrame.value, 14.6);

    const sseEventChunk = await sseReader.read();
    const sseText = Buffer.from(sseEventChunk.value).toString('utf8');
    assert.match(sseText, /event: telemetry/);
    assert.match(sseText, /"value":14\.6/);
    await sseReader.cancel().catch(() => {});
    sseController.abort();

    // Also verify direct SDS $RFO ingestion into Open MCT dictionary & history
    const sdsPoints = openMct.ingestSdsRecord({
      $schema: '$RFO',
      ID_SENSOR: 'SVAL-GS-01',
      SAT_NO: 25544,
      OB_TIME: '2026-12-10T16:31:00.000Z',
      SYMBOL_TO_NOISE_RATIO: 13.7,
      ELEVATION: 42.1,
    });
    assert.equal(sdsPoints.length, 2);
    assert.equal(openMct.queryHistory('SVAL-GS-01.25544.es_n0_db').length, 1);

    // ---- Verify OpenC3 COSMOS ----
    const ledgerPath = path.join(tmpDir, 'cosmos-ledger.jsonl');
    const cosmos = new OpenC3CosmosAdapter({
      baseUrl: cosmosAddr.baseUrl,
      scope: 'DEFAULT',
      authToken: 'Bearer test-loopback-token',
      ledgerPath,
    });

    const cmdReceipt = await cosmos.dispatchAnalysisAction({
      actionId: 'ACT-CONJ-20261210-001',
      target: 'SAT_BUS',
      commandName: 'DELTA_V_BURN',
      arguments: { DV_MPS: 0.42, FRAME: 'RIC' },
    });
    assert.equal(cmdReceipt.duplicate, false);
    assert.equal(cmdReceipt.commandString, 'SAT_BUS DELTA_V_BURN with DV_MPS 0.42, FRAME RIC');
    assert.equal(cosmosRpcLog.length, 1);
    assert.equal(cosmosRpcLog[0].jsonrpc, '2.0');
    assert.equal(cosmosRpcLog[0].method, 'cmd');
    assert.deepEqual(cosmosRpcLog[0].keyword_params, { scope: 'DEFAULT' });

    // Duplicate commandId replay (even after adapter reload from disk ledger) is idempotent
    const cosmosReloaded = new OpenC3CosmosAdapter({
      baseUrl: cosmosAddr.baseUrl,
      scope: 'DEFAULT',
      authToken: 'Bearer test-loopback-token',
      ledgerPath,
    });
    const dupCmd = await cosmosReloaded.dispatchAnalysisAction({
      actionId: 'ACT-CONJ-20261210-001',
      target: 'SAT_BUS',
      commandName: 'DELTA_V_BURN',
      arguments: { DV_MPS: 0.42, FRAME: 'RIC' },
    });
    assert.equal(dupCmd.duplicate, true);
    assert.equal(dupCmd.commandSha256, cmdReceipt.commandSha256);
    assert.equal(cosmosRpcLog.length, 1, 'Idempotent replay must not re-transmit JSON-RPC cmd');

    const tlmVal = await cosmos.getTelemetryValue('SAT_BUS', 'HEALTH_STATUS', 'BUS_VOLTAGE');
    assert.equal(tlmVal.value, 28.4);

    const tlmPkt = await cosmos.getTelemetryPacket('SAT_BUS', 'HEALTH_STATUS');
    assert.equal(tlmPkt.items.length, 3);
    assert.equal(tlmPkt.itemMap.BUS_VOLTAGE, 28.4);
    assert.equal(tlmPkt.itemMap.ADCS_MODE, 'NADIR_POINTING');
    assert.equal(tlmPkt.items[0].limitsState, 'GREEN');

    // ---- Verify Anduril Lattice ----
    const lattice = new AndurilLatticeAdapter({
      baseUrl: latticeAddr.baseUrl,
      authToken: 'test-loopback-token',
      integrationName: 'sdn-ssa-bridge',
    });

    const futureExpiry = new Date(Date.now() + 3600 * 1000).toISOString();
    const upsertRes = await lattice.upsertEntity({
      entityId: 'sdn-track-25544',
      expiryTime: futureExpiry,
      location: {
        latitudeDegrees: 51.6416,
        longitudeDegrees: -104.8214,
        altitudeHaeMeters: 420500,
      },
      velocity: { e: 5210.5, n: 5580.2, u: -12.4 },
      milView: {
        disposition: 'DISPOSITION_FRIENDLY',
        environment: 'ENVIRONMENT_SPACE',
        nationality: 'US',
      },
      ontology: {
        template: 'TEMPLATE_TRACK',
        platformType: 'SpaceStation',
        specificType: 'ISS',
      },
    });
    assert.equal(upsertRes.ok, true);
    assert.equal(upsertRes.status, 200);
    const storedEntity = latticeEntities.get('sdn-track-25544');
    assert.equal(storedEntity.location.position.latitudeDegrees, 51.6416);
    assert.equal(storedEntity.location.position.longitudeDegrees, -104.8214);
    assert.equal(storedEntity.location.position.altitudeHaeMeters, 420500);
    assert.equal(storedEntity.velocity.e, 5210.5);
    assert.equal(storedEntity.milView.environment, 'ENVIRONMENT_SPACE');
    assert.equal(storedEntity.ontology.template, 'TEMPLATE_TRACK');
    assert.equal(storedEntity.provenance.integrationName, 'sdn-ssa-bridge');
    assert.equal(storedEntity.expiryTime, futureExpiry);

    // Reject expired entity timestamp
    await assert.rejects(
      () => lattice.upsertEntity({
        entityId: 'expired-track',
        expiryTime: '2020-01-01T00:00:00Z',
        location: { latitudeDegrees: 0, longitudeDegrees: 0, altitudeHaeMeters: 0 },
      }),
      /future RFC 3339/,
    );

    // Also verify canonical SDS $TRK -> Lattice entity upsert
    const fromTrkRes = await lattice.upsertFromSdsTrack({
      ID: 'sdn-trk-48274',
      TRK_STAT: 'CONFIRMED',
      ENVIRONMENT: 'SPACE',
      OBJ_NAT: 'CN',
      OBJ_PLAT: 'SpaceStation',
      OBJ_SPEC: 'CSS',
      LAT: 41.5,
      LON: 112.3,
      ALT: 390.2,
      SPD: 7.68,
      HDNG: 65.0,
      CALL_SIGN: 'TIANGONG',
      TS: new Date().toISOString(),
    });
    assert.equal(fromTrkRes.ok, true);
    assert.equal(latticeEntities.get('sdn-trk-48274').location.position.altitudeHaeMeters, 390200);
    assert.equal(latticeEntities.get('sdn-trk-48274').aliases.name, 'TIANGONG');

    // Tasking status update
    const taskRes = await lattice.updateTaskingStatus('TASK-SSA-009', {
      status: 'TASK_STATUS_EXECUTING',
      entityId: 'sdn-track-25544',
      message: 'Optical sensor slew engaged',
      progress: 0.5,
    });
    assert.equal(taskRes.ok, true);
    assert.equal(latticeTaskUpdates.length, 1);
    assert.equal(latticeTaskUpdates[0].status, 'TASK_STATUS_EXECUTING');
    assert.equal(latticeTaskUpdates[0].entityId, 'sdn-track-25544');
  } finally {
    if (wsClient) wsClient.close();
    if (sseController) sseController.abort();
    openMct.closeAllClients();
    await Promise.all([
      closeServer(mctServer),
      closeServer(cosmosServer),
      closeServer(latticeServer),
    ]);
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});

// ===========================================================================
// 3. CAP-327: External Result Delivery (S3 SigV4, Prometheus, OTLP, Webhooks)
// ===========================================================================

test('CAP-327: AWS SigV4 matches published AWS reference vectors (0 char diff), live S3 PUT verified, Prometheus 0.0.4 + OTLP/HTTP pushed, signed webhook verified with 503->200 retry', async () => {
  // --- 3a. Official AWS Published Reference Test Vectors (0 char diff) ---
  // Reference 1: AWS General Reference "Signature Version 4 Signing Process" (IAM ListUsers)
  const iamVector = signAwsV4({
    method: 'GET',
    url: 'https://iam.amazonaws.com/?Action=ListUsers&Version=2010-05-08',
    headers: {
      'Content-Type': 'application/x-www-form-urlencoded; charset=utf-8',
    },
    body: '',
    accessKeyId: 'AKIDEXAMPLE',
    secretAccessKey: 'wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY',
    region: 'us-east-1',
    service: 'iam',
    amzDate: '20150830T123600Z',
    includeContentSha256Header: false,
  });
  assert.equal(
    iamVector.signature,
    '5d672d79c15b13162d9279b0855cfba6789a8edb4c82c400e06b5924a6f2b5d7',
    'AWS General Reference IAM SigV4 test vector must match with 0 char diff',
  );
  assert.equal(
    iamVector.authorization,
    'AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/iam/aws4_request, SignedHeaders=content-type;host;x-amz-date, Signature=5d672d79c15b13162d9279b0855cfba6789a8edb4c82c400e06b5924a6f2b5d7',
  );

  // Reference 2: Official aws-sig-v4-test-suite "get-vanilla"
  const getVanillaVector = signAwsV4({
    method: 'GET',
    url: 'https://example.amazonaws.com/',
    body: '',
    accessKeyId: 'AKIDEXAMPLE',
    secretAccessKey: 'wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY',
    region: 'us-east-1',
    service: 'service',
    amzDate: '20150830T123600Z',
    includeContentSha256Header: false,
  });
  assert.equal(
    getVanillaVector.signature,
    '5fa00fa31553b73ebf1942676e86291e8372ff2a2260956d9b8aae1d763fbf31',
    'aws-sig-v4-test-suite get-vanilla vector must match with 0 char diff',
  );

  // --- 3b. Live Loopback S3 + Prometheus + OTLP + Webhook Receiver ---
  const s3TestAccessKey = 'TESTLOOPBACKKEY';
  const s3TestSecret = 'test-loopback-s3-signing-secret-v4';
  const webhookSecret = 'test-loopback-webhook-hmac-secret';

  const captured = {
    s3: null,
    prometheus: null,
    otlp: null,
    webhookAttempts: [],
  };
  let webhookFailFirst = true;

  const deliveryServer = http.createServer(async (req, res) => {
    const body = await readBodyBuffer(req);

    // S3 PUT handler with independent server-side SigV4 verification
    if (req.method === 'PUT' && req.url?.startsWith('/sdn-results/')) {
      const auth = String(req.headers.authorization ?? '');
      const amzDate = String(req.headers['x-amz-date'] ?? '');
      const contentSha = String(req.headers['x-amz-content-sha256'] ?? '');
      const actualSha = sha256Hex(body);
      if (contentSha !== actualSha) {
        res.writeHead(400);
        res.end('x-amz-content-sha256 mismatch');
        return;
      }

      // Extract SignedHeaders from Authorization and recompute SigV4 server-side
      const signedMatch = /SignedHeaders=([^,\s]+)/.exec(auth);
      const signedHeaderNames = signedMatch ? signedMatch[1].split(';') : [];
      const headersToVerify = {};
      for (const h of signedHeaderNames) {
        headersToVerify[h] = req.headers[h];
      }
      const recomputed = signAwsV4({
        method: 'PUT',
        url: `http://${req.headers.host}${req.url}`,
        headers: headersToVerify,
        body,
        accessKeyId: s3TestAccessKey,
        secretAccessKey: s3TestSecret,
        region: 'us-east-1',
        service: 's3',
        amzDate,
        includeContentSha256Header: true,
      });

      if (auth !== recomputed.authorization) {
        res.writeHead(403);
        res.end('SignatureDoesNotMatch');
        return;
      }

      captured.s3 = {
        url: req.url,
        bytes: body.byteLength,
        sha256: actualSha,
        authorization: auth,
        verifiedSigV4: true,
      };
      res.writeHead(200, { ETag: `"${crypto.createHash('md5').update(body).digest('hex')}"` });
      res.end();
      return;
    }

    // Prometheus Pushgateway handler
    if (req.method === 'PUT' && req.url?.startsWith('/metrics/job/')) {
      captured.prometheus = {
        url: req.url,
        contentType: req.headers['content-type'],
        text: body.toString('utf8'),
      };
      res.writeHead(200);
      res.end();
      return;
    }

    // OTLP/HTTP metrics handler
    if (req.method === 'POST' && req.url === '/v1/metrics') {
      captured.otlp = {
        contentType: req.headers['content-type'],
        payload: JSON.parse(body.toString('utf8')),
      };
      res.writeHead(200, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ partialSuccess: {} }));
      return;
    }

    // Signed Webhook handler (returns 503 on first attempt, 200 on retry)
    if (req.method === 'POST' && req.url === '/webhooks/sdn') {
      const sig = String(req.headers['x-sdn-signature-256'] ?? '');
      const valid = verifyWebhookSignature(body, sig, webhookSecret);
      captured.webhookAttempts.push({
        attempt: Number(req.headers['x-sdn-attempt']),
        deliveryId: req.headers['x-sdn-delivery-id'],
        event: req.headers['x-sdn-event'],
        signature: sig,
        signatureValid: valid,
        bodyText: body.toString('utf8'),
      });
      if (!valid) {
        res.writeHead(401);
        res.end('invalid signature');
        return;
      }
      if (webhookFailFirst) {
        webhookFailFirst = false;
        res.writeHead(503);
        res.end('downstream busy');
        return;
      }
      res.writeHead(200, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ received: true }));
      return;
    }

    res.writeHead(404);
    res.end('not found');
  });

  try {
    const { baseUrl } = await listenEphemeral(deliveryServer);

    const fanout = new ResultDeliveryFanout({
      s3: new S3ResultDeliverer({
        endpoint: baseUrl,
        region: 'us-east-1',
        accessKeyId: s3TestAccessKey,
        secretAccessKey: s3TestSecret,
        bucket: 'sdn-results',
      }),
      prometheus: new PrometheusPushgatewayDeliverer({ baseUrl }),
      otlp: new OtlpHttpMetricsDeliverer({ baseUrl, serviceName: 'sdn-conjunction-runner' }),
      webhook: new SignedWebhookDeliverer({
        secret: webhookSecret,
        maxAttempts: 3,
        retryDelayMs: 5,
      }),
    });

    const samplePayload = encodeSdsFlatBuffer('LKS', {
      ID: 'run-42-summary',
      SAT_NO1: 25544,
      LINK_TYPE: 'DOWNLINK',
      LINK_STATE: 'ESTABLISHED',
      DATA_RATE1_TO2: 125.0,
    }, { sizePrefixed: true });

    const fanoutResult = await fanout.deliverRun({
      runId: 'run-20261210-042',
      s3Object: {
        key: 'runs/run-20261210-042/link-summary.fb',
        body: samplePayload,
        contentType: SDN_STREAM_CONTENT_TYPE,
        metadata: { run_id: 'run-20261210-042' },
      },
      prometheusJob: 'sdn_conjunction_screening',
      metrics: [
        {
          name: 'sdn_conjunction_min_miss_km',
          type: 'gauge',
          help: 'Minimum miss distance in km for the screening run',
          value: 0.842,
          labels: { primary: '25544', regime: 'LEO' },
          unit: 'km',
        },
        {
          name: 'sdn_screened_pairs_total',
          type: 'counter',
          help: 'Total satellite pairs screened',
          value: 14280,
          labels: { regime: 'LEO' },
          asInt: true,
        },
      ],
      webhooks: [
        {
          url: `${baseUrl}/webhooks/sdn`,
          eventType: 'sdn.conjunction.completed',
          deliveryId: 'dlv-run-042',
          payload: {
            runId: 'run-20261210-042',
            minMissKm: 0.842,
            pc: 1.4e-4,
          },
        },
      ],
    });

    assert.equal(fanoutResult.ok, true);

    // Assert S3 SigV4 verified server-side
    assert.equal(captured.s3.verifiedSigV4, true);
    assert.equal(captured.s3.bytes, samplePayload.byteLength);
    assert.equal(fanoutResult.s3.payloadSha256, sha256Hex(samplePayload));

    // Assert Prometheus 0.0.4 exposition text
    assert.equal(captured.prometheus.contentType, 'text/plain; version=0.0.4; charset=utf-8');
    assert.match(captured.prometheus.text, /^# HELP sdn_conjunction_min_miss_km /m);
    assert.match(captured.prometheus.text, /^# TYPE sdn_conjunction_min_miss_km gauge$/m);
    assert.match(captured.prometheus.text, /^sdn_conjunction_min_miss_km\{primary="25544",regime="LEO"\} 0\.842$/m);
    assert.match(captured.prometheus.text, /^# TYPE sdn_screened_pairs_total counter$/m);
    assert.match(captured.prometheus.text, /^sdn_screened_pairs_total\{regime="LEO"\} 14280$/m);

    // Assert OTLP/HTTP JSON metrics structure
    const rm = captured.otlp.payload.resourceMetrics[0];
    const otlpMetrics = rm.scopeMetrics[0].metrics;
    assert.equal(otlpMetrics.length, 2);
    assert.equal(otlpMetrics[0].name, 'sdn_conjunction_min_miss_km');
    assert.equal(otlpMetrics[0].gauge.dataPoints[0].asDouble, 0.842);
    assert.match(otlpMetrics[0].gauge.dataPoints[0].timeUnixNano, /^\d{19}$/);
    assert.equal(otlpMetrics[1].sum.dataPoints[0].asInt, '14280');

    // Assert Signed Webhook 503 -> 200 retry + signature verification + tamper rejection
    assert.equal(captured.webhookAttempts.length, 2);
    assert.equal(captured.webhookAttempts[0].attempt, 1);
    assert.equal(captured.webhookAttempts[1].attempt, 2);
    assert.equal(captured.webhookAttempts[1].signatureValid, true);
    assert.equal(fanoutResult.webhooks[0].ok, true);
    assert.equal(fanoutResult.webhooks[0].status, 200);
    assert.equal(fanoutResult.webhooks[0].attempts, 2);
    assert.equal(fanout.webhook.receiptLedger.length, 1);
    assert.equal(
      verifyWebhookSignature('{"tampered":true}', captured.webhookAttempts[1].signature, webhookSecret),
      false,
      'Tampered webhook payload must fail HMAC-SHA256 verification',
    );
  } finally {
    await closeServer(deliveryServer);
  }
});

// ===========================================================================
// 4. CAP-289: Relational Database Access by SQL / ODBC
// ===========================================================================

test('CAP-289: ODBC DSN parser, real SQLite relational round-trip for $OMM/$SIT/$TRK/$LKS, and strict prepared-statement SQL injection defense', () => {
  // --- 4a. ODBC DSN parser across PostgreSQL, SQL Server, and SQLite ---
  const pgDsn = parseOdbcConnectionString(
    'Driver={PostgreSQL Unicode};Server=ssa-db.internal;Port=5432;Database=orbital_catalog;Uid=analyst;Pwd={pass;with}}braces};SSLMode=require',
  );
  assert.equal(pgDsn.dialect, 'postgresql');
  assert.equal(pgDsn.driver, 'PostgreSQL Unicode');
  assert.equal(pgDsn.server, 'ssa-db.internal');
  assert.equal(pgDsn.port, 5432);
  assert.equal(pgDsn.database, 'orbital_catalog');
  assert.equal(pgDsn.uid, 'analyst');
  assert.equal(pgDsn.pwd, 'pass;with}braces');
  assert.equal(pgDsn.sslMode, 'require');

  const redacted = formatOdbcConnectionString(pgDsn.params, { redactSecrets: true });
  assert.match(redacted, /Pwd=\*\*\*/);
  assert.doesNotMatch(redacted, /braces/);

  const mssqlDsn = parseOdbcConnectionString(
    'Driver={ODBC Driver 18 for SQL Server};Server=sql.corp.local;Port=1433;Database=MissionOps;Uid=ops;Encrypt=yes',
  );
  assert.equal(mssqlDsn.dialect, 'mssql');
  assert.equal(mssqlDsn.port, 1433);

  // --- 4b. Real relational SQL database via node:sqlite + bidirectional SDS round-trip ---
  const bridge = new SqlOdbcBridge('Driver={SQLite3 ODBC Driver};Database=:memory:');
  try {
    assert.equal(bridge.connectionConfig.dialect, 'sqlite');

    const ommInput = {
      NORAD_CAT_ID: 25544,
      OBJECT_NAME: 'ISS (ZARYA)',
      OBJECT_ID: '1998-067A',
      CENTER_NAME: 'EARTH',
      TIME_SYSTEM: 'UTC',
      MEAN_ELEMENT_THEORY: 'SGP4',
      EPOCH: '2026-12-10T12:00:00.000Z',
      MEAN_MOTION: 15.49812345,
      ECCENTRICITY: 0.0005123,
      INCLINATION: 51.6416,
      RA_OF_ASC_NODE: 120.4521,
      ARG_OF_PERICENTER: 45.1234,
      MEAN_ANOMALY: 314.9876,
      BSTAR: 0.0001245,
      ELEMENT_SET_NO: 999,
      REV_AT_EPOCH: 48512,
      CLASSIFICATION_TYPE: 'U',
      ORIGINATOR: 'SDN',
      COVARIANCE: [1.05, 0.02, 1.12, -0.01, 0.03, 0.98],
    };

    const sitInput = {
      ID: 'SIT-SVAL-01',
      NAME: 'Svalbard SatStation',
      ABBREVIATION: 'SVAL',
      SITE_TYPE: 'SATELLITE_GROUND_STATION',
      NETWORK: 'KSAT',
      LATITUDE: 78.2297,
      LONGITUDE: 15.4078,
      ALTITUDE: 458.0,
      TASKABLE: true,
      OPERATIONAL_STATUS: 'ACTIVE',
      LIFECYCLE_STATUS: 'OPERATING',
      CENTER_NAME: 'EARTH',
    };

    const trkInput = {
      ID: 'TRK-25544-01',
      TRK_ID: '25544-LEO',
      TS: '2026-12-10T12:05:00.000Z',
      SENSOR_ID: 'SVAL-GS-01',
      OBJ_ID: '25544',
      TRK_STAT: 'CONFIRMED',
      ENVIRONMENT: 'SPACE',
      TRK_CONF: 0.98,
      LAT: 51.64,
      LON: -104.82,
      ALT: 420.5,
      SPD: 7.66,
      HDNG: 42.5,
      MULTI_SOURCE: true,
      ECEF_POS: [-1234.5, 4567.8, 5123.4],
      ECEF_VEL: [5.12, -3.45, 4.67],
      SRC_IDS: ['SVAL-GS-01', 'RADAR-02'],
    };

    const lksFrame = encodeSdsFlatBuffer('LKS', {
      ID: 'LKS-PASS-01',
      SAT_NO1: 25544,
      LINK_TYPE: 'DOWNLINK',
      LINK_STATE: 'ESTABLISHED',
      BAND: 'X-BAND',
      LINK_START_TIME: '2026-12-10T12:00:00.000Z',
      END_POINT1_NAME: 'Svalbard',
      DATA_RATE1_TO2: 150.0,
    }, { sizePrefixed: true });

    // Export both plain SDS records and a binary FlatBuffer frame into SQL tables
    assert.equal(bridge.exportSDSToSQL('OMM', [ommInput]).exportedCount, 1);
    assert.equal(bridge.exportSDSToSQL('SIT', [sitInput]).exportedCount, 1);
    assert.equal(bridge.exportSDSToSQL('TRK', [trkInput]).exportedCount, 1);
    assert.equal(bridge.exportSDSToSQL('LKS', [lksFrame]).exportedCount, 1);

    // Parameterized SQL query check
    const sqlRows = bridge.query(
      'SELECT NORAD_CAT_ID, OBJECT_NAME, INCLINATION FROM sds_omm WHERE NORAD_CAT_ID = ? AND INCLINATION > ?',
      [25544, 50.0],
    );
    assert.equal(sqlRows.length, 1);
    assert.equal(sqlRows[0].OBJECT_NAME, 'ISS (ZARYA)');

    // Round-trip ingestTableToSDS field-for-field + binary FlatBuffer encoding
    const ommOut = bridge.ingestTableToSDS('OMM', {
      whereSql: 'NORAD_CAT_ID = ?',
      params: [25544],
      encodeFlatBuffers: true,
    });
    assert.equal(ommOut.count, 1);
    for (const [k, v] of Object.entries(ommInput)) {
      assert.deepEqual(ommOut.records[0][k], v, `OMM field ${k} must round-trip identically`);
    }
    const decodedOmmFb = decodeSdsFlatBuffer(ommOut.frames[0], { sizePrefixed: true });
    assert.equal(decodedOmmFb.record.NORAD_CAT_ID, 25544);
    assert.deepEqual(decodedOmmFb.record.COVARIANCE, ommInput.COVARIANCE);

    const sitOut = bridge.ingestTableToSDS('SIT');
    assert.equal(sitOut.records[0].TASKABLE, true);
    assert.equal(sitOut.records[0].SITE_TYPE, 'SATELLITE_GROUND_STATION');
    assert.equal(sitOut.records[0].LATITUDE, 78.2297);

    const trkOut = bridge.ingestTableToSDS('TRK');
    assert.equal(trkOut.records[0].MULTI_SOURCE, true);
    assert.deepEqual(trkOut.records[0].ECEF_POS, trkInput.ECEF_POS);
    assert.deepEqual(trkOut.records[0].SRC_IDS, trkInput.SRC_IDS);

    const lksOut = bridge.ingestTableToSDS('LKS');
    assert.equal(lksOut.records[0].ID, 'LKS-PASS-01');
    assert.equal(lksOut.records[0].DATA_RATE1_TO2, 150.0);

    // --- 4c. Strict SQL injection defense ---
    const sqliPayload = "ISS' OR '1'='1'; DROP TABLE sds_omm; --";
    bridge.exportSDSToSQL('OMM', [{ ...ommInput, NORAD_CAT_ID: 99999, OBJECT_NAME: sqliPayload }]);

    // Injection string bound as parameter matches ONLY the exact literal row and never drops the table
    const sqliRows = bridge.query('SELECT NORAD_CAT_ID, OBJECT_NAME FROM sds_omm WHERE OBJECT_NAME = ?', [sqliPayload]);
    assert.equal(sqliRows.length, 1);
    assert.equal(sqliRows[0].NORAD_CAT_ID, 99999);
    assert.equal(sqliRows[0].OBJECT_NAME, sqliPayload);

    const totalRowsAfter = bridge.query('SELECT COUNT(*) AS cnt FROM sds_omm');
    assert.equal(totalRowsAfter[0].cnt, 2, 'Table must remain completely intact after parameterized SQLi string');

    // Stacked multi-statement SQL injection in query text MUST be rejected
    assert.throws(
      () => bridge.query('SELECT * FROM sds_omm; DROP TABLE sds_omm'),
      /Stacked multi-statement SQL is prohibited/,
    );
  } finally {
    bridge.close();
  }
});

// ===========================================================================
// 5. CAP-291: External Data-Library Publisher (UDL REST + Auth Gate + Audit)
// ===========================================================================

test('CAP-291: UDL publisher refuses unauthenticated live publish, supports zero-network dryRun preview, validates schema/markings, and publishes elset/statevector/conjunction with hash-chained audit receipts', async () => {
  const receivedUdl = [];
  const udlMockServer = http.createServer(async (req, res) => {
    const bodyText = (await readBodyBuffer(req)).toString('utf8');
    if (req.headers.authorization !== 'Bearer test-loopback-token') {
      res.writeHead(401, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ error: 'unauthorized' }));
      return;
    }
    receivedUdl.push({
      method: req.method,
      path: req.url,
      payloadShaHeader: req.headers['x-sdn-payload-sha256'],
      actualSha256: sha256Hex(bodyText),
      body: JSON.parse(bodyText),
    });
    res.writeHead(201, { 'Content-Type': 'application/json' });
    res.end(JSON.stringify({ id: `udl-srv-${receivedUdl.length}`, accepted: true }));
  });

  try {
    const { baseUrl } = await listenEphemeral(udlMockServer);

    const sampleElset = fromSdsOmmToUdlElset(
      {
        NORAD_CAT_ID: 25544,
        OBJECT_ID: '1998-067A',
        EPOCH: '2026-12-10T12:00:00.000Z',
        MEAN_MOTION: 15.4981,
        ECCENTRICITY: 0.00051,
        INCLINATION: 51.6416,
        RA_OF_ASC_NODE: 120.45,
        ARG_OF_PERICENTER: 45.12,
        MEAN_ANOMALY: 314.98,
        BSTAR: 0.00012,
        REV_AT_EPOCH: 48512,
      },
      { classificationMarking: 'U', dataMode: 'SIMULATED', source: 'SDN-SIM-LAB' },
    );

    // 5a. Unauthenticated live publish MUST be refused with zero network calls
    const unauthPublisher = new ExternalLibraryPublisher({ baseUrl });
    await assert.rejects(
      () => unauthPublisher.publishElset(sampleElset),
      (err) => err instanceof AuthorizationRequiredError && err.code === 'AUTHORIZATION_REQUIRED',
    );
    assert.equal(receivedUdl.length, 0, 'Unauthenticated publish must never hit the network');

    // 5b. dryRun preview works offline with ZERO network calls and deterministic receipt SHA-256
    const dryRunReceipt = await unauthPublisher.publishElset(sampleElset, {
      dryRun: true,
      timestampUtc: '2026-12-10T17:00:00.000Z',
    });
    assert.equal(dryRunReceipt.dryRun, true);
    assert.equal(dryRunReceipt.httpStatus, 0);
    assert.equal(dryRunReceipt.endpoint, '/udl/elset');
    assert.equal(dryRunReceipt.payloadSha256, sha256Hex(JSON.stringify(sampleElset)));
    assert.match(dryRunReceipt.receiptSha256, /^[0-9a-f]{64}$/);
    assert.equal(receivedUdl.length, 0, 'dryRun must make zero network requests');

    // 5c. Schema & marking validation rejects bad dataMode or missing classificationMarking
    await assert.rejects(
      () => unauthPublisher.publishElset(
        { ...sampleElset, dataMode: 'INVALID_MODE', classificationMarking: '' },
        { dryRun: true },
      ),
      (err) => err instanceof UdlValidationError && err.errors.length >= 2,
    );

    // 5d. Customer-authorized live publish to /udl/elset, /udl/statevector, /udl/rfobservation, /udl/eoobservation, /udl/conjunction
    const publisher = new ExternalLibraryPublisher({
      baseUrl,
      authorization: 'Bearer test-loopback-token',
      defaultMarkings: {
        classificationMarking: 'U',
        dataMode: 'SIMULATED',
        source: 'SDN-SIM-LAB',
      },
    });

    const elsetReceipt = await publisher.publishElset(sampleElset);
    assert.equal(elsetReceipt.httpStatus, 201);
    assert.equal(elsetReceipt.dryRun, false);
    assert.equal(elsetReceipt.previousReceiptHash, '0'.repeat(64));

    const svRecord = fromSdsTrkToUdlStateVector(
      {
        OBJ_ID: '25544',
        TS: '2026-12-10T12:05:00.000Z',
        ECEF_POS: [-1234.5, 4567.8, 5123.4],
        ECEF_VEL: [5.12, -3.45, 4.67],
      },
      { classificationMarking: 'U', dataMode: 'SIMULATED', source: 'SDN-SIM-LAB' },
    );
    const svReceipt = await publisher.publishStateVector(svRecord);
    assert.equal(svReceipt.httpStatus, 201);
    assert.equal(svReceipt.previousReceiptHash, elsetReceipt.receiptSha256);

    const conjReceipt = await publisher.publishConjunction({
      tca: '2026-12-11T04:18:22.500Z',
      missDistance: 842.5,
      satNo1: 25544,
      satNo2: 48274,
      collisionProbability: 1.4e-4,
      screenVolumeRadius: 5000,
    });
    assert.equal(conjReceipt.httpStatus, 201);
    assert.equal(conjReceipt.previousReceiptHash, svReceipt.receiptSha256);

    const rfoUdl = fromSdsRfoToUdlRfObservation(
      {
        OB_TIME: '2026-12-10T12:10:00.000Z',
        ID_SENSOR: 'SVAL-GS-01',
        SAT_NO: 25544,
        FREQUENCY: 8212.5,
        BANDWIDTH: 45.0,
        AZIMUTH: 148.2,
        ELEVATION: 41.7,
        SNR: 14.2,
        POLARITY_TYPE: 'RHCP',
      },
      { classificationMarking: 'U', dataMode: 'TEST', source: 'SDN-SIM-LAB' },
    );
    const rfReceipt = await publisher.publishRfObservation(rfoUdl);
    assert.equal(rfReceipt.httpStatus, 201);

    const eoReceipt = await publisher.publishEoObservation({
      obTime: '2026-12-10T12:15:00.000Z',
      ra: 185.42,
      declination: -12.34,
      idSensor: 'OPTICAL-01',
      satNo: 25544,
    });
    assert.equal(eoReceipt.httpStatus, 201);

    assert.equal(receivedUdl.length, 5);
    assert.deepEqual(
      receivedUdl.map((r) => r.path),
      ['/udl/elset', '/udl/statevector', '/udl/conjunction', '/udl/rfobservation', '/udl/eoobservation'],
    );
    for (const req of receivedUdl) {
      assert.equal(req.payloadShaHeader, req.actualSha256);
      assert.equal(req.body.classificationMarking, 'U');
      assert.equal(req.body.source, 'SDN-SIM-LAB');
    }
    assert.equal(publisher.auditLedger.length, 5);
    assert.equal(publisher.lastAuditHash, eoReceipt.receiptSha256);
  } finally {
    await closeServer(udlMockServer);
  }
});
