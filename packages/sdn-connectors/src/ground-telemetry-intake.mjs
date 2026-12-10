/**
 * CAP-325: Ground-Segment Telemetry Intake Agent
 *
 * Maps ground-station modem & antenna telemetry (Es/N0, Eb/N0, carrier lock,
 * AGC/carrier power, noise floor, noise power density, antenna az/el pointing
 * errors) and pass execution logs into canonical SDS FlatBuffer records
 * ($LKS, $RFO, $TMF) and publishes them to an SDN node publish endpoint
 * (/api/v1/pubsub/publish or /api/v1/publish) with idempotent sequence keys,
 * local deduplication, and bounded local buffering with retry recovery.
 */

import crypto from 'node:crypto';
import fs from 'node:fs';
import path from 'node:path';
import {
  SDN_STREAM_CONTENT_TYPE,
  SDN_STREAM_FORMAT,
  encodeSdsFlatBuffer,
  decodeSdsFlatBuffer,
} from './sds-flatbuffer.mjs';

/**
 * CCSDS 132.0-B-2 Frame Error Control Field (CRC-16-CCITT-FALSE, poly 0x1021, init 0xFFFF).
 * @param {Uint8Array} bytes
 * @returns {number}
 */
export function computeCcsdsCrc16(bytes) {
  const arr = bytes instanceof Uint8Array ? bytes : new Uint8Array(bytes);
  let crc = 0xffff;
  for (let i = 0; i < arr.length; i += 1) {
    crc ^= arr[i] << 8;
    for (let bit = 0; bit < 8; bit += 1) {
      if ((crc & 0x8000) !== 0) {
        crc = ((crc << 1) ^ 0x1021) & 0xffff;
      } else {
        crc = (crc << 1) & 0xffff;
      }
    }
  }
  return crc;
}

function sha256Hex(data) {
  return crypto.createHash('sha256').update(data).digest('hex');
}

function finiteOrUndefined(v) {
  if (v === undefined || v === null || v === '') return undefined;
  const n = Number(v);
  return Number.isFinite(n) ? n : undefined;
}

/**
 * Map a ground-station modem & antenna telemetry sample into a canonical SDS $RFO record
 * and its binary size-prefixed FlatBuffer frame.
 *
 * @param {Record<string, any>} sample
 * @param {Record<string, any>} [defaults]
 * @returns {{ schema: 'RFO', fileId: '$RFO', sequenceKey: string, record: Record<string, any>, frame: Uint8Array }}
 */
export function mapModemTelemetryToRFO(sample, defaults = {}) {
  if (!sample || typeof sample !== 'object') {
    throw new Error('Modem telemetry sample must be an object');
  }
  const stationId = sample.stationId ?? defaults.stationId ?? 'STATION-UNKNOWN';
  const obTime = sample.obTime ?? sample.timestampUtc ?? new Date().toISOString();
  const satNo = finiteOrUndefined(sample.satNo ?? defaults.satNo);
  const carrierLock = sample.carrierLock !== undefined ? Boolean(sample.carrierLock) : true;
  const esNoDb = finiteOrUndefined(sample.esNoDb ?? sample.symbolToNoiseRatioDb);
  const ebNoDb = finiteOrUndefined(sample.ebNoDb);
  const snrDb = finiteOrUndefined(sample.snrDb ?? ebNoDb ?? esNoDb);
  const frequencyMHz = finiteOrUndefined(sample.frequencyMHz);
  const nominalFrequencyMHz = finiteOrUndefined(sample.nominalFrequencyMHz);
  const dopplerShiftMHz = finiteOrUndefined(sample.dopplerShiftMHz)
    ?? (frequencyMHz !== undefined && nominalFrequencyMHz !== undefined
      ? Number((frequencyMHz - nominalFrequencyMHz).toFixed(9))
      : undefined);

  const id = sample.id
    || `rfo:${stationId}:${satNo ?? 'unk'}:${sample.sequenceNumber ?? obTime}`;

  const tags = [
    ...(Array.isArray(sample.tags) ? sample.tags : []),
    `station:${stationId}`,
    carrierLock ? 'carrier:locked' : 'carrier:unlocked',
  ];
  if (ebNoDb !== undefined) {
    tags.push(`eb_n0_db:${ebNoDb}`);
  }
  if (sample.modemId) {
    tags.push(`modem:${sample.modemId}`);
  }

  const record = {
    $schema: '$RFO',
    ID: id,
    OB_TIME: String(obTime),
    ID_SENSOR: String(stationId),
    ORIG_SENSOR_ID: String(sample.modemId ?? sample.antennaName ?? stationId),
    OBS_TYPE: sample.obsType ?? 'TELEMETRY',
    SAT_NO: satNo ?? 0,
    ORIG_OBJECT_ID: sample.origObjectId ?? defaults.origObjectId,
    ON_ORBIT: sample.onOrbit ?? (satNo ? String(satNo) : undefined),
    UCT: Boolean(sample.uct ?? false),
    TASK_ID: sample.passId ?? sample.taskId,
    TRANSACTION_ID: sample.transactionId ?? (sample.sequenceNumber !== undefined ? String(sample.sequenceNumber) : undefined),
    TRACK_ID: sample.trackId ?? sample.passId,
    DETECTION_STATUS: sample.detectionStatus ?? (carrierLock ? 'CONFIRMED' : 'LOST'),
    AZIMUTH: finiteOrUndefined(sample.azimuthDeg ?? sample.azDeg),
    AZIMUTH_UNC: finiteOrUndefined(sample.azPointingErrorDeg ?? sample.azimuthUncDeg),
    AZIMUTH_RATE: finiteOrUndefined(sample.azRateDegPerSec),
    ELEVATION: finiteOrUndefined(sample.elevationDeg ?? sample.elDeg),
    ELEVATION_UNC: finiteOrUndefined(sample.elPointingErrorDeg ?? sample.elevationUncDeg),
    ELEVATION_RATE: finiteOrUndefined(sample.elRateDegPerSec),
    RANGE: finiteOrUndefined(sample.slantRangeKm ?? sample.rangeKm),
    RANGE_RATE: finiteOrUndefined(sample.rangeRateKmPerSec),
    SENLAT: finiteOrUndefined(sample.senLat ?? defaults.stationLat),
    SENLON: finiteOrUndefined(sample.senLon ?? defaults.stationLon),
    SENALT: finiteOrUndefined(sample.senAlt ?? defaults.stationAltKm),
    ANTENNA_NAME: sample.antennaName ?? defaults.antennaName,
    COLLECTION_MODE: sample.collectionMode ?? 'TRACKING',
    FREQUENCY: frequencyMHz,
    NOMINAL_FREQUENCY: nominalFrequencyMHz,
    FREQUENCY_SHIFT: dopplerShiftMHz,
    BANDWIDTH: finiteOrUndefined(sample.bandwidthMHz),
    NOMINAL_BANDWIDTH: finiteOrUndefined(sample.nominalBandwidthMHz),
    RELATIVE_CARRIER_POWER: finiteOrUndefined(sample.agcDbm ?? sample.carrierPowerDbm),
    RELATIVE_NOISE_FLOOR: finiteOrUndefined(sample.noisePowerDbm ?? sample.noiseFloorDbm),
    NOISE_PWR_DENSITY: finiteOrUndefined(sample.noisePowerDensityDbmHz),
    SNR: snrDb,
    NOMINAL_SNR: finiteOrUndefined(sample.nominalSnrDb),
    POWER_OVER_NOISE: finiteOrUndefined(sample.powerOverNoiseDb ?? ebNoDb),
    POLARITY_TYPE: sample.polarityType ?? defaults.polarityType,
    BAUD_RATE: finiteOrUndefined(sample.baudRate),
    SYMBOL_TO_NOISE_RATIO: esNoDb,
    BIT_ERROR_RATE: finiteOrUndefined(sample.ber ?? sample.bitErrorRate),
    INCOMING: sample.incoming !== undefined ? Boolean(sample.incoming) : true,
    CONFIDENCE: finiteOrUndefined(sample.confidence) ?? (carrierLock ? 0.99 : 0.1),
    CARRIER_STANDARD: sample.carrierStandard ?? defaults.carrierStandard,
    MODULATION: sample.modulation ?? defaults.modulation,
    DESCRIPTOR: sample.descriptor ?? (carrierLock ? 'CARRIER_LOCK' : 'CARRIER_LOSS'),
    TAGS: [...new Set(tags)],
  };

  for (const key of Object.keys(record)) {
    if (record[key] === undefined) delete record[key];
  }

  const frame = encodeSdsFlatBuffer('RFO', record, { sizePrefixed: true });
  const sequenceKey = sample.sequenceKey
    || `RFO:${stationId}:${sample.passId ?? 'nopass'}:${sample.sequenceNumber ?? id}`;

  return { schema: 'RFO', fileId: '$RFO', sequenceKey, record, frame };
}

/**
 * Map a ground-station pass execution log into a canonical SDS $LKS record
 * and its binary size-prefixed FlatBuffer frame.
 *
 * @param {Record<string, any>} passLog
 * @param {Record<string, any>} [defaults]
 * @returns {{ schema: 'LKS', fileId: '$LKS', sequenceKey: string, record: Record<string, any>, frame: Uint8Array }}
 */
export function mapPassLogToLKS(passLog, defaults = {}) {
  if (!passLog || typeof passLog !== 'object') {
    throw new Error('Pass execution log must be an object');
  }
  const stationId = passLog.stationId ?? defaults.stationId ?? 'STATION-UNKNOWN';
  const passId = passLog.passId ?? passLog.id ?? `pass:${stationId}:${passLog.aosTime ?? Date.now()}`;
  const satNo = finiteOrUndefined(passLog.satNo ?? defaults.satNo) ?? 0;

  let linkState = passLog.linkState;
  if (!linkState) {
    const rawStatus = String(passLog.status ?? '').toUpperCase();
    if (rawStatus === 'COMPLETE' || rawStatus === 'COMPLETED' || rawStatus === 'TERMINATED') {
      linkState = 'TERMINATED';
    } else if (rawStatus === 'DEGRADED' || (passLog.esNoDb !== undefined && passLog.esNoDb < (passLog.minEsNoDb ?? 3))) {
      linkState = 'DEGRADED';
    } else if (rawStatus === 'INTERRUPTED' || rawStatus === 'FAILED' || passLog.carrierLock === false) {
      linkState = 'INTERRUPTED';
    } else if (rawStatus === 'SCHEDULED' || rawStatus === 'PLANNED') {
      linkState = 'PLANNED';
    } else {
      linkState = 'ESTABLISHED';
    }
  }

  const record = {
    $schema: '$LKS',
    ID: String(passId),
    ID_ON_ORBIT1: String(passLog.spacecraftId ?? passLog.onOrbit ?? (satNo || 'UNKNOWN')),
    SAT_NO1: satNo,
    ID_ON_ORBIT2: passLog.relayId,
    SAT_NO2: finiteOrUndefined(passLog.relaySatNo) ?? 0,
    CONSTELLATION: passLog.constellation ?? defaults.constellation,
    LINK_NAME: passLog.linkName ?? `${stationId}<->${passLog.spacecraftName ?? satNo}`,
    LINK_TYPE: passLog.linkType ?? 'DOWNLINK',
    LINK_STATE: linkState,
    BAND: passLog.band ?? defaults.band ?? 'X-BAND',
    LINK_START_TIME: String(passLog.aosTime ?? passLog.linkStartTime ?? new Date().toISOString()),
    LINK_STOP_TIME: passLog.losTime ?? passLog.linkStopTime,
    ID_BEAM1: String(passLog.antennaId ?? passLog.antennaName ?? stationId),
    END_POINT1_NAME: String(passLog.stationName ?? defaults.stationName ?? stationId),
    END_POINT1_LAT: finiteOrUndefined(passLog.stationLat ?? defaults.stationLat),
    END_POINT1_LON: finiteOrUndefined(passLog.stationLon ?? defaults.stationLon),
    ID_BEAM2: passLog.spacecraftBeamId,
    END_POINT2_NAME: passLog.spacecraftName ?? defaults.spacecraftName,
    END_POINT2_LAT: finiteOrUndefined(passLog.subSatLat),
    END_POINT2_LON: finiteOrUndefined(passLog.subSatLon),
    DATA_RATE1_TO2: finiteOrUndefined(passLog.downlinkMbps ?? passLog.dataRateMbps),
    DATA_RATE2_TO1: finiteOrUndefined(passLog.uplinkMbps),
    SYS_CAP: passLog.sysCap ?? (passLog.framesReceived !== undefined ? `RX_FRAMES=${passLog.framesReceived}` : 'NOMINAL'),
    OPS_CAP: passLog.opsCap ?? (passLog.status ? String(passLog.status).toUpperCase() : 'NOMINAL'),
  };

  for (const key of Object.keys(record)) {
    if (record[key] === undefined) delete record[key];
  }

  const frame = encodeSdsFlatBuffer('LKS', record, { sizePrefixed: true });
  const sequenceKey = passLog.sequenceKey || `LKS:${stationId}:${passId}:${linkState}`;

  return { schema: 'LKS', fileId: '$LKS', sequenceKey, record, frame };
}

/**
 * Map a CCSDS 132.0-B-2 telemetry transfer frame (structured fields or raw frame bytes)
 * into a canonical SDS $TMF record and its binary size-prefixed FlatBuffer frame.
 *
 * @param {Record<string, any>} input
 * @returns {{ schema: 'TMF', fileId: '$TMF', sequenceKey: string, record: Record<string, any>, frame: Uint8Array, crcValid?: boolean }}
 */
export function mapTransferFrameToTMF(input) {
  if (!input || typeof input !== 'object') {
    throw new Error('Transfer frame input must be an object');
  }

  let record;
  let crcValid;

  if (input.rawFrame instanceof Uint8Array || Buffer.isBuffer(input.rawFrame)) {
    const raw = input.rawFrame instanceof Uint8Array ? input.rawFrame : new Uint8Array(input.rawFrame);
    if (raw.byteLength < 8) {
      throw new Error(`CCSDS TM transfer frame must be at least 8 bytes, got ${raw.byteLength}`);
    }
    const view = new DataView(raw.buffer, raw.byteOffset, raw.byteLength);
    const word0 = view.getUint16(0, false);
    const version = (word0 >>> 14) & 0x03;
    const spacecraftId = (word0 >>> 4) & 0x03ff;
    const virtualChannelId = (word0 >>> 1) & 0x07;
    const ocfFlag = (word0 & 0x01) === 1;
    const masterFrameCount = view.getUint8(2);
    const virtualFrameCount = view.getUint8(3);
    const word2 = view.getUint16(4, false);
    const secHdrFlag = ((word2 >>> 15) & 0x01) === 1;
    const synchFlag = ((word2 >>> 14) & 0x01) === 1;
    const packetOrderFlag = ((word2 >>> 13) & 0x01) === 1;
    const segmentLengthId = (word2 >>> 11) & 0x03;
    const firstHdrPointer = word2 & 0x07ff;

    const hasFecf = input.hasFecf !== false;
    const trailerFecfBytes = hasFecf ? 2 : 0;
    const trailerOcfBytes = ocfFlag ? 4 : 0;
    if (raw.byteLength < 6 + trailerOcfBytes + trailerFecfBytes) {
      throw new Error('CCSDS TM transfer frame truncated before trailer');
    }
    const dataEnd = raw.byteLength - trailerOcfBytes - trailerFecfBytes;
    const data = raw.slice(6, dataEnd);
    const ocf = ocfFlag ? raw.slice(dataEnd, dataEnd + 4) : undefined;
    const fecf = hasFecf ? view.getUint16(raw.byteLength - 2, false) : 0;
    if (hasFecf) {
      crcValid = computeCcsdsCrc16(raw.subarray(0, raw.byteLength - 2)) === fecf;
    }

    record = {
      $schema: '$TMF',
      VERSION: version,
      SPACECRAFT_ID: spacecraftId,
      VIRTUAL_CHANNEL_ID: virtualChannelId,
      OCF_FLAG: ocfFlag,
      MASTER_FRAME_COUNT: masterFrameCount,
      VIRTUAL_FRAME_COUNT: virtualFrameCount,
      SEC_HDR_FLAG: secHdrFlag,
      SYNCH_FLAG: synchFlag,
      PACKET_ORDER_FLAG: packetOrderFlag,
      SEGMENT_LENGTH_ID: segmentLengthId,
      FIRST_HDR_POINTER: firstHdrPointer,
      DATA: data,
      ...(ocf ? { OCF: ocf } : {}),
      FECF: fecf,
    };
  } else {
    const data = input.data instanceof Uint8Array
      ? input.data
      : Uint8Array.from(input.data ?? []);
    const ocf = input.ocf !== undefined
      ? (input.ocf instanceof Uint8Array ? input.ocf : Uint8Array.from(input.ocf))
      : undefined;
    const fecf = input.fecf !== undefined ? Number(input.fecf) : computeCcsdsCrc16(data);

    record = {
      $schema: '$TMF',
      VERSION: Number(input.version ?? 0),
      SPACECRAFT_ID: Number(input.spacecraftId ?? 0),
      VIRTUAL_CHANNEL_ID: Number(input.virtualChannelId ?? 0),
      OCF_FLAG: Boolean(input.ocfFlag ?? (ocf !== undefined && ocf.length > 0)),
      MASTER_FRAME_COUNT: Number(input.masterFrameCount ?? 0) & 0xff,
      VIRTUAL_FRAME_COUNT: Number(input.virtualFrameCount ?? 0) & 0xff,
      SEC_HDR_FLAG: Boolean(input.secHdrFlag ?? false),
      SYNCH_FLAG: Boolean(input.synchFlag ?? false),
      PACKET_ORDER_FLAG: Boolean(input.packetOrderFlag ?? false),
      SEGMENT_LENGTH_ID: Number(input.segmentLengthId ?? 3) & 0x03,
      FIRST_HDR_POINTER: Number(input.firstHdrPointer ?? 0) & 0x07ff,
      DATA: data,
      ...(ocf ? { OCF: ocf } : {}),
      FECF: fecf & 0xffff,
    };
  }

  const frame = encodeSdsFlatBuffer('TMF', record, { sizePrefixed: true });
  const sequenceKey = input.sequenceKey
    || `TMF:sc=${record.SPACECRAFT_ID}:vc=${record.VIRTUAL_CHANNEL_ID}:mc=${record.MASTER_FRAME_COUNT}:vcnt=${record.VIRTUAL_FRAME_COUNT}:${sha256Hex(record.DATA).slice(0, 12)}`;

  return { schema: 'TMF', fileId: '$TMF', sequenceKey, record, frame, crcValid };
}

/**
 * Station-side intake agent that buffers, deduplicates, retries, and publishes
 * canonical SDS FlatBuffer frames ($LKS, $RFO, $TMF) to an SDN node HTTP API.
 */
export class GroundTelemetryIntakeAgent {
  /**
   * @param {{
   *   nodeUrl: string,
   *   publishPath?: string,
   *   stationId?: string,
   *   stationName?: string,
   *   stationLat?: number,
   *   stationLon?: number,
   *   stationAltKm?: number,
   *   authToken?: string,
   *   maxRetries?: number,
   *   retryDelayMs?: number,
   *   maxBufferSize?: number,
   *   bufferPath?: string,
   *   fetchImpl?: typeof fetch,
   * }} options
   */
  constructor(options) {
    if (!options?.nodeUrl) {
      throw new Error('GroundTelemetryIntakeAgent requires options.nodeUrl');
    }
    this.nodeUrl = String(options.nodeUrl).replace(/\/+$/, '');
    this.publishPath = options.publishPath ?? '/api/v1/pubsub/publish';
    this.stationId = options.stationId ?? 'STATION-01';
    this.defaults = {
      stationId: this.stationId,
      stationName: options.stationName ?? this.stationId,
      stationLat: options.stationLat,
      stationLon: options.stationLon,
      stationAltKm: options.stationAltKm,
      antennaName: options.antennaName,
      band: options.band,
      constellation: options.constellation,
      polarityType: options.polarityType,
      carrierStandard: options.carrierStandard,
      modulation: options.modulation,
    };
    this.authToken = options.authToken ?? null;
    this.maxRetries = Math.max(1, Number(options.maxRetries ?? 3));
    this.retryDelayMs = Math.max(0, Number(options.retryDelayMs ?? 25));
    this.maxBufferSize = Math.max(1, Number(options.maxBufferSize ?? 4096));
    this.bufferPath = options.bufferPath ?? null;
    this.fetchImpl = options.fetchImpl ?? globalThis.fetch;

    /** @type {Map<string, { idempotencyKey: string, schema: string, fileId: string, frameSha256: string, attempts: number, status: number, publishedAt: string }>} */
    this.publishedLedger = new Map();
    /** @type {Array<{ idempotencyKey: string, sequenceKey: string, schema: string, fileId: string, frame: Uint8Array, frameSha256: string, enqueuedAt: string, lastError?: string }>} */
    this.buffer = [];

    if (this.bufferPath && fs.existsSync(this.bufferPath)) {
      this.#loadBufferFromDisk();
    }
  }

  get endpointUrl() {
    const cleanPath = this.publishPath.startsWith('/') ? this.publishPath : `/${this.publishPath}`;
    return `${this.nodeUrl}${cleanPath}`;
  }

  computeIdempotencyKey(schema, sequenceKey) {
    return sha256Hex(`${this.stationId}|${schema}|${sequenceKey}`);
  }

  /**
   * Enqueue a mapped SDS item ($RFO, $LKS, or $TMF) with idempotent deduplication.
   * @param {{ schema: string, fileId: string, sequenceKey: string, record: Record<string, any>, frame: Uint8Array }} mapped
   */
  enqueue(mapped) {
    const idempotencyKey = this.computeIdempotencyKey(mapped.schema, mapped.sequenceKey);
    if (this.publishedLedger.has(idempotencyKey)) {
      return {
        enqueued: false,
        duplicate: true,
        idempotencyKey,
        receipt: this.publishedLedger.get(idempotencyKey),
      };
    }
    if (this.buffer.some((item) => item.idempotencyKey === idempotencyKey)) {
      return {
        enqueued: false,
        duplicate: true,
        buffered: true,
        idempotencyKey,
      };
    }

    // FIFO eviction only when buffer reaches hard maxBufferSize
    if (this.buffer.length >= this.maxBufferSize) {
      this.buffer.shift();
    }

    const entry = {
      idempotencyKey,
      sequenceKey: mapped.sequenceKey,
      schema: mapped.schema,
      fileId: mapped.fileId,
      frame: mapped.frame,
      frameSha256: sha256Hex(mapped.frame),
      enqueuedAt: new Date().toISOString(),
    };
    this.buffer.push(entry);
    this.#persistBuffer();
    return {
      enqueued: true,
      duplicate: false,
      idempotencyKey,
      frameSha256: entry.frameSha256,
    };
  }

  async ingestModemTelemetry(sample, { flush = true } = {}) {
    const mapped = mapModemTelemetryToRFO(sample, this.defaults);
    const queued = this.enqueue(mapped);
    if (!flush || queued.duplicate) {
      return { ...queued, mapped };
    }
    const flushResult = await this.flush();
    return {
      ...queued,
      mapped,
      receipt: this.publishedLedger.get(queued.idempotencyKey) ?? null,
      buffered: !this.publishedLedger.has(queued.idempotencyKey),
      flushResult,
    };
  }

  async ingestPassLog(passLog, { flush = true } = {}) {
    const mapped = mapPassLogToLKS(passLog, this.defaults);
    const queued = this.enqueue(mapped);
    if (!flush || queued.duplicate) {
      return { ...queued, mapped };
    }
    const flushResult = await this.flush();
    return {
      ...queued,
      mapped,
      receipt: this.publishedLedger.get(queued.idempotencyKey) ?? null,
      buffered: !this.publishedLedger.has(queued.idempotencyKey),
      flushResult,
    };
  }

  async ingestTransferFrame(frameInput, { flush = true } = {}) {
    const mapped = mapTransferFrameToTMF(frameInput);
    const queued = this.enqueue(mapped);
    if (!flush || queued.duplicate) {
      return { ...queued, mapped };
    }
    const flushResult = await this.flush();
    return {
      ...queued,
      mapped,
      receipt: this.publishedLedger.get(queued.idempotencyKey) ?? null,
      buffered: !this.publishedLedger.has(queued.idempotencyKey),
      flushResult,
    };
  }

  /**
   * Flush all buffered SDS frames to the SDN node publish endpoint with retry recovery.
   */
  async flush() {
    const published = [];
    const failed = [];
    const remaining = [];

    for (const item of this.buffer) {
      const outcome = await this.#publishWithRetry(item);
      if (outcome.ok) {
        const receipt = {
          idempotencyKey: item.idempotencyKey,
          sequenceKey: item.sequenceKey,
          schema: item.schema,
          fileId: item.fileId,
          frameSha256: item.frameSha256,
          attempts: outcome.attempts,
          status: outcome.status,
          publishedAt: new Date().toISOString(),
        };
        this.publishedLedger.set(item.idempotencyKey, receipt);
        published.push(receipt);
      } else {
        item.lastError = outcome.error;
        remaining.push(item);
        failed.push({
          idempotencyKey: item.idempotencyKey,
          schema: item.schema,
          attempts: outcome.attempts,
          status: outcome.status,
          error: outcome.error,
        });
      }
    }

    this.buffer = remaining;
    this.#persistBuffer();
    return {
      publishedCount: published.length,
      bufferedCount: this.buffer.length,
      published,
      failed,
    };
  }

  async #publishWithRetry(item) {
    let lastStatus = 0;
    let lastError = '';

    for (let attempt = 1; attempt <= this.maxRetries; attempt += 1) {
      try {
        const headers = {
          'Content-Type': SDN_STREAM_CONTENT_TYPE,
          'X-SDN-Schema': `${item.schema}.fbs`,
          'X-SDN-Stream-Format': SDN_STREAM_FORMAT,
          'X-SDN-Idempotency-Key': item.idempotencyKey,
          'X-SDN-Station-Id': this.stationId,
          'X-SDN-Payload-SHA256': item.frameSha256,
        };
        if (this.authToken) {
          headers.Authorization = this.authToken.startsWith('Bearer ')
            ? this.authToken
            : `Bearer ${this.authToken}`;
        }

        const response = await this.fetchImpl(this.endpointUrl, {
          method: 'POST',
          headers,
          body: item.frame,
        });
        lastStatus = response.status;

        if (response.ok) {
          return { ok: true, status: response.status, attempts: attempt };
        }

        const errText = await response.text().catch(() => '');
        lastError = `HTTP ${response.status}: ${errText.slice(0, 200)}`;
        const retryable = response.status >= 500 || response.status === 429;
        if (!retryable) {
          return { ok: false, status: response.status, attempts: attempt, error: lastError };
        }
      } catch (err) {
        lastError = err instanceof Error ? err.message : String(err);
      }

      if (attempt < this.maxRetries && this.retryDelayMs > 0) {
        await new Promise((resolve) => setTimeout(resolve, this.retryDelayMs * attempt));
      }
    }

    return { ok: false, status: lastStatus, attempts: this.maxRetries, error: lastError };
  }

  #persistBuffer() {
    if (!this.bufferPath) return;
    fs.mkdirSync(path.dirname(this.bufferPath), { recursive: true });
    const serialized = this.buffer.map((entry) => ({
      idempotencyKey: entry.idempotencyKey,
      sequenceKey: entry.sequenceKey,
      schema: entry.schema,
      fileId: entry.fileId,
      frameBase64: Buffer.from(entry.frame).toString('base64'),
      frameSha256: entry.frameSha256,
      enqueuedAt: entry.enqueuedAt,
      lastError: entry.lastError,
    }));
    fs.writeFileSync(this.bufferPath, `${JSON.stringify(serialized, null, 2)}\n`, 'utf8');
  }

  #loadBufferFromDisk() {
    const raw = fs.readFileSync(this.bufferPath, 'utf8').trim();
    if (!raw) return;
    const parsed = JSON.parse(raw);
    if (!Array.isArray(parsed)) return;
    for (const entry of parsed) {
      if (!entry?.idempotencyKey || !entry?.frameBase64) continue;
      this.buffer.push({
        idempotencyKey: entry.idempotencyKey,
        sequenceKey: entry.sequenceKey,
        schema: entry.schema,
        fileId: entry.fileId,
        frame: new Uint8Array(Buffer.from(entry.frameBase64, 'base64')),
        frameSha256: entry.frameSha256,
        enqueuedAt: entry.enqueuedAt,
        lastError: entry.lastError,
      });
    }
  }
}

export { decodeSdsFlatBuffer };
