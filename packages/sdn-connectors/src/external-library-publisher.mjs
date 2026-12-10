/**
 * CAP-291: Simulation Over Live Data and Publishing to Outside Data Libraries
 *
 * Customer-authorized outside data-library publisher supporting UDL (Unified Data
 * Library) canonical REST ingest endpoints:
 *   - POST /udl/elset
 *   - POST /udl/statevector
 *   - POST /udl/eoobservation
 *   - POST /udl/rfobservation
 *   - POST /udl/conjunction
 *
 * Security & compliance invariants:
 *   - NEVER reads credentials or key files from disk (~/.sdn-keys, ~/credentials, etc.).
 *   - Requires explicit caller-supplied Authorization header or authProvider callback;
 *     refuses unauthenticated publish with AUTHORIZATION_REQUIRED unless dryRun: true.
 *   - Enforces mandatory UDL markings (classificationMarking, dataMode, source) and
 *     per-endpoint schema validation before any network call.
 *   - Emits deterministic hash-chained publish audit receipts (payloadSha256, receiptSha256).
 */

import crypto from 'node:crypto';

export const UDL_ENDPOINTS = Object.freeze({
  elset: '/udl/elset',
  statevector: '/udl/statevector',
  eoobservation: '/udl/eoobservation',
  rfobservation: '/udl/rfobservation',
  conjunction: '/udl/conjunction',
});

export const ALLOWED_UDL_DATA_MODES = Object.freeze([
  'SIMULATED',
  'TEST',
  'REAL',
  'EXERCISE',
]);

const ALLOWED_DATA_MODE_SET = new Set(ALLOWED_UDL_DATA_MODES);
const ISO_8601_RE = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$/;

function sha256Hex(data) {
  return crypto.createHash('sha256').update(data).digest('hex');
}

export class AuthorizationRequiredError extends Error {
  constructor(message = 'Explicit customer authorization is required to publish to an external data library (set dryRun: true for offline preview)') {
    super(message);
    this.name = 'AuthorizationRequiredError';
    this.code = 'AUTHORIZATION_REQUIRED';
  }
}

export class UdlValidationError extends Error {
  constructor(recordType, errors) {
    super(`UDL ${recordType} validation failed: ${errors.join('; ')}`);
    this.name = 'UdlValidationError';
    this.code = 'UDL_VALIDATION_FAILED';
    this.recordType = recordType;
    this.errors = errors;
  }
}

function isFiniteNumber(v) {
  return typeof v === 'number' && Number.isFinite(v);
}

function isValidIsoTimestamp(v) {
  return typeof v === 'string' && ISO_8601_RE.test(v) && !Number.isNaN(Date.parse(v));
}

/**
 * Validate a UDL record against mandatory envelope markings and endpoint-specific fields.
 * @param {'elset'|'statevector'|'eoobservation'|'rfobservation'|'conjunction'} recordType
 * @param {Record<string, any>} record
 */
export function validateUdlRecord(recordType, record) {
  const type = String(recordType ?? '').toLowerCase();
  if (!Object.prototype.hasOwnProperty.call(UDL_ENDPOINTS, type)) {
    throw new UdlValidationError(type, [`Unsupported UDL record type "${recordType}"`]);
  }
  const errors = [];
  if (!record || typeof record !== 'object' || Array.isArray(record)) {
    throw new UdlValidationError(type, ['Record must be a plain object']);
  }

  // Mandatory UDL security/provenance markings
  if (typeof record.classificationMarking !== 'string' || record.classificationMarking.trim().length === 0) {
    errors.push('classificationMarking must be a non-empty string');
  }
  if (!ALLOWED_DATA_MODE_SET.has(record.dataMode)) {
    errors.push(`dataMode must be one of ${ALLOWED_UDL_DATA_MODES.join(', ')}`);
  }
  if (typeof record.source !== 'string' || record.source.trim().length === 0) {
    errors.push('source must be a non-empty string');
  }

  switch (type) {
    case 'elset':
      if (!isValidIsoTimestamp(record.epoch)) errors.push('epoch must be a valid ISO-8601 UTC timestamp');
      if (!isFiniteNumber(record.meanMotion) || record.meanMotion <= 0) errors.push('meanMotion must be a positive finite number');
      if (!isFiniteNumber(record.eccentricity) || record.eccentricity < 0 || record.eccentricity >= 1) {
        errors.push('eccentricity must be in [0, 1)');
      }
      if (!isFiniteNumber(record.inclination) || record.inclination < 0 || record.inclination > 180) {
        errors.push('inclination must be in [0, 180] degrees');
      }
      if (!isFiniteNumber(record.raan)) errors.push('raan must be a finite number');
      if (!isFiniteNumber(record.argOfPerigee)) errors.push('argOfPerigee must be a finite number');
      if (!isFiniteNumber(record.meanAnomaly)) errors.push('meanAnomaly must be a finite number');
      break;

    case 'statevector':
      if (!isValidIsoTimestamp(record.epoch)) errors.push('epoch must be a valid ISO-8601 UTC timestamp');
      for (const f of ['xpos', 'ypos', 'zpos', 'xvel', 'yvel', 'zvel']) {
        if (!isFiniteNumber(record[f])) errors.push(`${f} must be a finite number`);
      }
      break;

    case 'eoobservation':
      if (!isValidIsoTimestamp(record.obTime)) errors.push('obTime must be a valid ISO-8601 UTC timestamp');
      if (!isFiniteNumber(record.ra) || record.ra < 0 || record.ra > 360) errors.push('ra must be in [0, 360] degrees');
      if (!isFiniteNumber(record.declination) || record.declination < -90 || record.declination > 90) {
        errors.push('declination must be in [-90, 90] degrees');
      }
      break;

    case 'rfobservation':
      if (!isValidIsoTimestamp(record.obTime)) errors.push('obTime must be a valid ISO-8601 UTC timestamp');
      if (!isFiniteNumber(record.frequency) || record.frequency <= 0) errors.push('frequency must be a positive finite number');
      break;

    case 'conjunction':
      if (!isValidIsoTimestamp(record.tca)) errors.push('tca must be a valid ISO-8601 UTC timestamp');
      if (!isFiniteNumber(record.missDistance) || record.missDistance < 0) errors.push('missDistance must be a non-negative finite number');
      if (record.satNo1 === undefined && !record.idOnOrbit1) errors.push('satNo1 or idOnOrbit1 is required');
      if (record.satNo2 === undefined && !record.idOnOrbit2) errors.push('satNo2 or idOnOrbit2 is required');
      if (record.collisionProbability !== undefined) {
        if (!isFiniteNumber(record.collisionProbability) || record.collisionProbability < 0 || record.collisionProbability > 1) {
          errors.push('collisionProbability must be in [0, 1]');
        }
      }
      break;
    default:
      break;
  }

  if (errors.length > 0) {
    throw new UdlValidationError(type, errors);
  }
  return true;
}

// ---------------------------------------------------------------------------
// Canonical SDS -> UDL Simulation / Live Data Converters
// ---------------------------------------------------------------------------

export function fromSdsOmmToUdlElset(omm, markings) {
  return {
    classificationMarking: markings.classificationMarking,
    dataMode: markings.dataMode ?? 'SIMULATED',
    source: markings.source,
    satNo: omm.NORAD_CAT_ID,
    origObjectId: omm.OBJECT_ID,
    epoch: omm.EPOCH,
    meanMotion: omm.MEAN_MOTION,
    eccentricity: omm.ECCENTRICITY,
    inclination: omm.INCLINATION,
    raan: omm.RA_OF_ASC_NODE,
    argOfPerigee: omm.ARG_OF_PERICENTER,
    meanAnomaly: omm.MEAN_ANOMALY,
    bStar: omm.BSTAR ?? 0,
    meanMotionDot: omm.MEAN_MOTION_DOT ?? 0,
    meanMotionDDot: omm.MEAN_MOTION_DDOT ?? 0,
    revNo: omm.REV_AT_EPOCH !== undefined ? Math.trunc(omm.REV_AT_EPOCH) : undefined,
    ephemerisType: 0,
  };
}

export function fromSdsTrkToUdlStateVector(trk, markings) {
  const pos = Array.isArray(trk.ECEF_POS) && trk.ECEF_POS.length >= 3 ? trk.ECEF_POS : [0, 0, 0];
  const vel = Array.isArray(trk.ECEF_VEL) && trk.ECEF_VEL.length >= 3 ? trk.ECEF_VEL : [0, 0, 0];
  return {
    classificationMarking: markings.classificationMarking,
    dataMode: markings.dataMode ?? 'SIMULATED',
    source: markings.source,
    origObjectId: trk.OBJ_ID ?? trk.ID,
    epoch: trk.TS ?? trk.MSG_TS,
    referenceFrame: markings.referenceFrame ?? 'ITRF',
    xpos: Number(pos[0]),
    ypos: Number(pos[1]),
    zpos: Number(pos[2]),
    xvel: Number(vel[0]),
    yvel: Number(vel[1]),
    zvel: Number(vel[2]),
    ...(Array.isArray(trk.COV) && trk.COV.length > 0 ? { cov: trk.COV } : {}),
  };
}

export function fromSdsRfoToUdlRfObservation(rfo, markings) {
  return {
    classificationMarking: markings.classificationMarking,
    dataMode: markings.dataMode ?? 'SIMULATED',
    source: markings.source,
    obTime: rfo.OB_TIME,
    idSensor: rfo.ID_SENSOR,
    satNo: rfo.SAT_NO,
    frequency: rfo.FREQUENCY,
    bandwidth: rfo.BANDWIDTH,
    azimuth: rfo.AZIMUTH,
    elevation: rfo.ELEVATION,
    snr: rfo.SNR,
    polarityType: rfo.POLARITY_TYPE,
  };
}

// ---------------------------------------------------------------------------
// Customer-Authorized UDL Publisher with Deterministic Audit Receipts
// ---------------------------------------------------------------------------

export class ExternalLibraryPublisher {
  /**
   * @param {{
   *   baseUrl: string,
   *   authorization?: string,
   *   authProvider?: () => (string | Promise<string>),
   *   defaultMarkings?: { classificationMarking?: string, dataMode?: string, source?: string },
   *   fetchImpl?: typeof fetch,
   * }} options
   */
  constructor(options) {
    if (!options?.baseUrl) {
      throw new Error('ExternalLibraryPublisher requires options.baseUrl');
    }
    this.baseUrl = String(options.baseUrl).replace(/\/+$/, '');
    this.authorization = options.authorization ?? null;
    this.authProvider = typeof options.authProvider === 'function' ? options.authProvider : null;
    this.defaultMarkings = options.defaultMarkings ?? {};
    this.fetchImpl = options.fetchImpl ?? globalThis.fetch;

    /** @type {Array<Record<string, any>>} */
    this.auditLedger = [];
    this.lastAuditHash = '0'.repeat(64);
  }

  async #resolveAuthorization(overrideAuth) {
    if (typeof overrideAuth === 'string' && overrideAuth.trim().length > 0) {
      return overrideAuth.trim();
    }
    if (this.authProvider) {
      const provided = await this.authProvider();
      if (typeof provided === 'string' && provided.trim().length > 0) {
        return provided.trim();
      }
    }
    if (typeof this.authorization === 'string' && this.authorization.trim().length > 0) {
      return this.authorization.trim();
    }
    return null;
  }

  /**
   * Publish one or more validated records to a UDL REST ingest endpoint.
   * Refuses unauthenticated live publish; supports offline zero-network dryRun preview.
   *
   * @param {'elset'|'statevector'|'eoobservation'|'rfobservation'|'conjunction'} recordType
   * @param {Record<string, any> | Array<Record<string, any>>} recordOrBatch
   * @param {{
   *   dryRun?: boolean,
   *   authorization?: string,
   *   timestampUtc?: string,
   * }} [options]
   */
  async publish(recordType, recordOrBatch, options = {}) {
    const type = String(recordType ?? '').toLowerCase();
    const endpointPath = UDL_ENDPOINTS[type];
    if (!endpointPath) {
      throw new UdlValidationError(type, [`Unsupported UDL endpoint type "${recordType}"`]);
    }

    const dryRun = Boolean(options.dryRun);
    const isBatch = Array.isArray(recordOrBatch);
    const rawItems = isBatch ? recordOrBatch : [recordOrBatch];
    if (rawItems.length === 0) {
      throw new UdlValidationError(type, ['At least one record is required']);
    }

    const enriched = rawItems.map((item) => {
      const merged = {
        ...(this.defaultMarkings.classificationMarking ? { classificationMarking: this.defaultMarkings.classificationMarking } : {}),
        ...(this.defaultMarkings.dataMode ? { dataMode: this.defaultMarkings.dataMode } : {}),
        ...(this.defaultMarkings.source ? { source: this.defaultMarkings.source } : {}),
        ...item,
      };
      validateUdlRecord(type, merged);
      return merged;
    });

    const authHeader = await this.#resolveAuthorization(options.authorization);
    if (!dryRun && !authHeader) {
      throw new AuthorizationRequiredError();
    }

    const payloadObject = isBatch ? enriched : enriched[0];
    const bodyText = JSON.stringify(payloadObject);
    const payloadSha256 = sha256Hex(bodyText);
    const url = `${this.baseUrl}${endpointPath}`;
    const timestampUtc = options.timestampUtc ?? new Date().toISOString();

    let httpStatus = 0;
    let serverResponse = null;

    if (!dryRun) {
      const res = await this.fetchImpl(url, {
        method: 'POST',
        headers: {
          'Content-Type': 'application/json',
          Authorization: authHeader,
          'X-SDN-Payload-SHA256': payloadSha256,
        },
        body: bodyText,
      });
      httpStatus = res.status;
      const text = await res.text().catch(() => '');
      if (!res.ok) {
        throw new Error(`UDL ${endpointPath} publish HTTP ${res.status}: ${text.slice(0, 200)}`);
      }
      serverResponse = text ? JSON.parse(text) : { status: 'accepted' };
    }

    const previousReceiptHash = this.lastAuditHash;
    const receiptCore = {
      recordType: type,
      endpoint: endpointPath,
      url,
      recordCount: enriched.length,
      classificationMarking: enriched[0].classificationMarking,
      dataMode: enriched[0].dataMode,
      source: enriched[0].source,
      dryRun,
      httpStatus,
      payloadSha256,
      previousReceiptHash,
      timestampUtc,
    };
    const receiptSha256 = sha256Hex(JSON.stringify(receiptCore));
    const receipt = {
      receiptId: `udl-${type}-${receiptSha256.slice(0, 16)}`,
      ...receiptCore,
      receiptSha256,
      ...(dryRun ? { previewPayload: payloadObject } : { serverResponse }),
    };

    this.lastAuditHash = receiptSha256;
    this.auditLedger.push(receipt);
    return receipt;
  }

  publishElset(record, options = {}) {
    return this.publish('elset', record, options);
  }

  publishStateVector(record, options = {}) {
    return this.publish('statevector', record, options);
  }

  publishEoObservation(record, options = {}) {
    return this.publish('eoobservation', record, options);
  }

  publishRfObservation(record, options = {}) {
    return this.publish('rfobservation', record, options);
  }

  publishConjunction(record, options = {}) {
    return this.publish('conjunction', record, options);
  }
}
