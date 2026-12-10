/**
 * Zero-dependency binary FlatBuffers encoder/decoder and SDN stream framer
 * for canonical Space Data Standards (SDS) schemas:
 *   - $LKS (Link Status, v0.0.4)
 *   - $RFO (RF Observation, v0.0.5)
 *   - $TMF (Telemetry Transfer Frame CCSDS 132.0-B-2, v0.0.2)
 *   - $OMM (Orbit Mean Elements Message, v2.0.8)
 *   - $SIT (Site Information Message, v1.2.0)
 *   - $TRK (Track, v2.0.3)
 *
 * Wire layout matches Google FlatBuffers and sdn-server/internal/syncwire:
 *   - Unframed root buffer: [u32le rootTableOffset][4-byte ASCII file_identifier][...]
 *   - Size-prefixed stream frame (application/vnd.sdn.flatbuffers.stream):
 *       [u32le payloadByteLength][u32le rootTableOffset][4-byte ASCII file_identifier][...]
 */

export const SDN_STREAM_CONTENT_TYPE = 'application/vnd.sdn.flatbuffers.stream';
export const SDN_STREAM_FORMAT = 'flatsql-size-prefixed-le-u32';

const textEncoder = new TextEncoder();
const textDecoder = new TextDecoder();

// ---------------------------------------------------------------------------
// Canonical SDS Enum Tables (matching spacedatastandards.org/schema/*/main.fbs)
// ---------------------------------------------------------------------------

export const LinkCategory = Object.freeze({
  UPLINK: 0,
  DOWNLINK: 1,
  CROSSLINK: 2,
  INTER_SATELLITE: 3,
  GROUND_TO_GROUND: 4,
  RELAY: 5,
});

export const LinkCondition = Object.freeze({
  ESTABLISHED: 0,
  DEGRADED: 1,
  INTERRUPTED: 2,
  PLANNED: 3,
  TERMINATED: 4,
  UNKNOWN: 5,
});

export const RfObsType = Object.freeze({
  EMISSION: 0,
  TRANSPONDER: 1,
  INTERFERENCE: 2,
  BEACON: 3,
  TELEMETRY: 4,
  UNKNOWN: 5,
});

export const RfDetectionStatus = Object.freeze({
  DETECTED: 0,
  CONFIRMED: 1,
  TENTATIVE: 2,
  LOST: 3,
  INTERFERENCE_ONLY: 4,
});

export const TimingStandard = Object.freeze({
  GMST: 0,
  GPS: 1,
  MET: 2,
  MRT: 3,
  SCLK: 4,
  TAI: 5,
  TCB: 6,
  TDB: 7,
  TCG: 8,
  TT: 9,
  UT1: 10,
  UTC: 11,
  GLONASS: 12,
  GST: 13,
  QZSS: 14,
  BDT: 15,
  NAVIC: 16,
  SBAS: 17,
  A1: 18,
});

export const MeanElementSource = Object.freeze({
  SGP4: 0,
  SGP4XP: 1,
  DSST: 2,
  USM: 3,
  AP: 5,
  UNSPECIFIED: 6,
});

export const EphemerisFormat = Object.freeze({
  SGP: 0,
  SGP4: 1,
  SDP4: 2,
  SGP8: 3,
  SDP8: 4,
});

export const SiteType = Object.freeze({
  LAUNCH_SITE: 0,
  OBSERVATION_STATION: 1,
  HOBBYIST_OBSERVER: 2,
  RESEARCH_FACILITY: 3,
  SATELLITE_GROUND_STATION: 4,
  SPACEPORT: 5,
  MILITARY_BASE: 6,
  WEATHER_STATION: 7,
  ASTRONOMICAL_OBSERVATORY: 8,
  EDUCATIONAL_INSTITUTE: 9,
  COMMUNICATION_HUB: 10,
  POWER_PLANT: 11,
  INDUSTRIAL_COMPLEX: 12,
  TRANSPORTATION_HUB: 13,
  URBAN_AREA: 14,
  NATIONAL_PARK: 15,
  HISTORICAL_SITE: 16,
  OTHER: 17,
  LANDING_SITE: 18,
  IMPACT_SITE: 19,
  CANDIDATE_REGION: 20,
  SURFACE_FEATURE: 21,
});

export const SiteLifecycleStatus = Object.freeze({
  UNSPECIFIED: 0,
  PLANNED: 1,
  UNDER_CONSTRUCTION: 2,
  CONSTRUCTION_SUSPENDED: 3,
  OPERATING: 4,
  LONG_TERM_SHUTDOWN: 5,
  PERMANENT_SHUTDOWN: 6,
  DECOMMISSIONING: 7,
  DECOMMISSIONED: 8,
  CANCELLED: 9,
  UNVERIFIED: 10,
});

export const TrkTrackStatus = Object.freeze({
  ACTIVE: 0,
  DROPPED: 1,
  TENTATIVE: 2,
  CONFIRMED: 3,
  COASTED: 4,
  DEAD: 5,
});

export const TrackEnvironment = Object.freeze({
  SPACE: 0,
  AIR: 1,
  SURFACE: 2,
  SUBSURFACE: 3,
  LAND: 4,
  UNKNOWN: 5,
});

function reverseEnum(enumMap) {
  const rev = {};
  for (const [k, v] of Object.entries(enumMap)) {
    rev[v] = k;
  }
  return Object.freeze(rev);
}

const ENUM_REVERSE = {
  LinkCategory: reverseEnum(LinkCategory),
  LinkCondition: reverseEnum(LinkCondition),
  RfObsType: reverseEnum(RfObsType),
  RfDetectionStatus: reverseEnum(RfDetectionStatus),
  TimingStandard: reverseEnum(TimingStandard),
  MeanElementSource: reverseEnum(MeanElementSource),
  EphemerisFormat: reverseEnum(EphemerisFormat),
  SiteType: reverseEnum(SiteType),
  SiteLifecycleStatus: reverseEnum(SiteLifecycleStatus),
  TrkTrackStatus: reverseEnum(TrkTrackStatus),
  TrackEnvironment: reverseEnum(TrackEnvironment),
};

function resolveEnumValue(enumMap, value, defaultVal = 0) {
  if (value === undefined || value === null) return defaultVal;
  if (typeof value === 'number' && Number.isInteger(value)) return value;
  const key = String(value).trim().toUpperCase().replace(/[\s-]+/g, '_');
  if (Object.prototype.hasOwnProperty.call(enumMap, key)) {
    return enumMap[key];
  }
  return defaultVal;
}

// ---------------------------------------------------------------------------
// Minimal spec-compliant FlatBufferBuilder (right-to-left) & FlatBufferReader
// ---------------------------------------------------------------------------

export class FlatBufferBuilder {
  constructor(initialSize = 1024) {
    this.buf = new Uint8Array(initialSize);
    this.view = new DataView(this.buf.buffer);
    this.space = initialSize;
    this.minalign = 1;
    this.vtable = null;
    this.objectStart = 0;
  }

  offset() {
    return this.buf.length - this.space;
  }

  grow(minExtra = 0) {
    const oldSize = this.buf.length;
    let newSize = oldSize * 2;
    while (newSize - oldSize < minExtra) {
      newSize *= 2;
    }
    const next = new Uint8Array(newSize);
    next.set(this.buf.subarray(this.space), newSize - (oldSize - this.space));
    this.space += newSize - oldSize;
    this.buf = next;
    this.view = new DataView(this.buf.buffer);
  }

  prep(size, additionalBytes) {
    if (size > this.minalign) {
      this.minalign = size;
    }
    const alignSize = (~(this.buf.length - this.space + additionalBytes) + 1) & (size - 1);
    while (this.space < alignSize + size + additionalBytes) {
      this.grow(alignSize + size + additionalBytes);
    }
    if (alignSize > 0) {
      this.space -= alignSize;
      this.buf.fill(0, this.space, this.space + alignSize);
    }
  }

  writeInt8(v) {
    this.space -= 1;
    this.view.setInt8(this.space, v);
  }

  writeUint8(v) {
    this.space -= 1;
    this.view.setUint8(this.space, v & 0xff);
  }

  writeUint16(v) {
    this.space -= 2;
    this.view.setUint16(this.space, v & 0xffff, true);
  }

  writeInt32(v) {
    this.space -= 4;
    this.view.setInt32(this.space, v | 0, true);
  }

  writeUint32(v) {
    this.space -= 4;
    this.view.setUint32(this.space, v >>> 0, true);
  }

  writeFloat32(v) {
    this.space -= 4;
    this.view.setFloat32(this.space, v, true);
  }

  writeFloat64(v) {
    this.space -= 8;
    this.view.setFloat64(this.space, v, true);
  }

  addOffset(off) {
    this.prep(4, 0);
    const rel = this.offset() - off + 4;
    this.writeUint32(rel);
  }

  createString(str) {
    const bytes = textEncoder.encode(String(str));
    this.prep(1, 0);
    this.writeUint8(0);
    this.prep(4, bytes.length);
    this.space -= bytes.length;
    this.buf.set(bytes, this.space);
    this.writeUint32(bytes.length);
    return this.offset();
  }

  createByteVector(bytes) {
    const arr = bytes instanceof Uint8Array ? bytes : Uint8Array.from(bytes);
    this.prep(4, arr.length);
    this.space -= arr.length;
    this.buf.set(arr, this.space);
    this.writeUint32(arr.length);
    return this.offset();
  }

  createFloat64Vector(values) {
    this.prep(4, values.length * 8);
    this.prep(8, values.length * 8);
    for (let i = values.length - 1; i >= 0; i -= 1) {
      this.writeFloat64(Number(values[i]));
    }
    this.writeUint32(values.length);
    return this.offset();
  }

  createFloat32Vector(values) {
    this.prep(4, values.length * 4);
    for (let i = values.length - 1; i >= 0; i -= 1) {
      this.writeFloat32(Number(values[i]));
    }
    this.writeUint32(values.length);
    return this.offset();
  }

  createStringVector(strings) {
    const offsets = strings.map((s) => this.createString(s));
    this.prep(4, offsets.length * 4);
    for (let i = offsets.length - 1; i >= 0; i -= 1) {
      this.addOffset(offsets[i]);
    }
    this.writeUint32(offsets.length);
    return this.offset();
  }

  startObject(numFields) {
    this.vtable = new Int32Array(numFields);
    this.objectStart = this.offset();
  }

  addFieldBool(slot, value) {
    const boolVal = Boolean(value);
    this.prep(1, 0);
    this.writeInt8(boolVal ? 1 : 0);
    this.vtable[slot] = this.offset();
  }

  addFieldInt8(slot, value) {
    this.prep(1, 0);
    this.writeInt8(value);
    this.vtable[slot] = this.offset();
  }

  addFieldUint8(slot, value) {
    this.prep(1, 0);
    this.writeUint8(value);
    this.vtable[slot] = this.offset();
  }

  addFieldUint16(slot, value) {
    this.prep(2, 0);
    this.writeUint16(value);
    this.vtable[slot] = this.offset();
  }

  addFieldUint32(slot, value) {
    this.prep(4, 0);
    this.writeUint32(value);
    this.vtable[slot] = this.offset();
  }

  addFieldFloat32(slot, value) {
    this.prep(4, 0);
    this.writeFloat32(value);
    this.vtable[slot] = this.offset();
  }

  addFieldFloat64(slot, value) {
    this.prep(8, 0);
    this.writeFloat64(value);
    this.vtable[slot] = this.offset();
  }

  addFieldOffset(slot, off) {
    if (off === 0) return;
    this.addOffset(off);
    this.vtable[slot] = this.offset();
  }

  endObject() {
    this.prep(4, 0);
    this.writeInt32(0);
    const vtableloc = this.offset();

    let trimmed = this.vtable.length;
    while (trimmed > 0 && this.vtable[trimmed - 1] === 0) {
      trimmed -= 1;
    }

    for (let i = trimmed - 1; i >= 0; i -= 1) {
      const off = this.vtable[i] !== 0 ? vtableloc - this.vtable[i] : 0;
      this.prep(2, 0);
      this.writeUint16(off);
    }

    const objectSize = vtableloc - this.objectStart;
    this.prep(2, 0);
    this.writeUint16(objectSize);

    const vtableSize = (trimmed + 2) * 2;
    this.prep(2, 0);
    this.writeUint16(vtableSize);

    const tablePos = this.buf.length - vtableloc;
    const vtablePos = this.space;
    this.view.setInt32(tablePos, tablePos - vtablePos, true);

    this.vtable = null;
    return vtableloc;
  }

  finish(rootTable, fileIdentifier, sizePrefix = false) {
    if (fileIdentifier !== undefined && fileIdentifier !== null) {
      if (typeof fileIdentifier !== 'string' || fileIdentifier.length !== 4) {
        throw new Error(`FlatBuffer file identifier must be 4 ASCII chars, got ${fileIdentifier}`);
      }
      this.prep(this.minalign, 4 + 4 + (sizePrefix ? 4 : 0));
      for (let i = 3; i >= 0; i -= 1) {
        this.writeUint8(fileIdentifier.charCodeAt(i));
      }
    } else {
      this.prep(this.minalign, 4 + (sizePrefix ? 4 : 0));
    }
    this.addOffset(rootTable);
    if (sizePrefix) {
      const payloadSize = this.offset();
      this.prep(4, 0);
      this.writeUint32(payloadSize);
    }
    return this.buf.slice(this.space);
  }
}

class FlatBufferReader {
  constructor(bytes, baseOffset = 0) {
    this.bytes = bytes instanceof Uint8Array ? bytes : new Uint8Array(bytes);
    this.view = new DataView(this.bytes.buffer, this.bytes.byteOffset + baseOffset, this.bytes.byteLength - baseOffset);
    this.base = baseOffset;
  }

  rootPos() {
    return this.view.getUint32(0, true);
  }

  fileIdentifier() {
    if (this.view.byteLength < 8) return '';
    return String.fromCharCode(
      this.view.getUint8(4),
      this.view.getUint8(5),
      this.view.getUint8(6),
      this.view.getUint8(7),
    );
  }

  fieldOffset(tablePos, vtableByteOffset) {
    const vtablePos = tablePos - this.view.getInt32(tablePos, true);
    const vtableSize = this.view.getUint16(vtablePos, true);
    if (vtableByteOffset >= vtableSize) return 0;
    return this.view.getUint16(vtablePos + vtableByteOffset, true);
  }

  readString(tablePos, vtableByteOffset) {
    const off = this.fieldOffset(tablePos, vtableByteOffset);
    if (!off) return undefined;
    const strPos = tablePos + off + this.view.getUint32(tablePos + off, true);
    const len = this.view.getUint32(strPos, true);
    return textDecoder.decode(
      new Uint8Array(this.bytes.buffer, this.bytes.byteOffset + this.base + strPos + 4, len),
    );
  }

  readBool(tablePos, vtableByteOffset, def = false) {
    const off = this.fieldOffset(tablePos, vtableByteOffset);
    return off ? this.view.getInt8(tablePos + off) !== 0 : def;
  }

  readInt8(tablePos, vtableByteOffset, def = 0) {
    const off = this.fieldOffset(tablePos, vtableByteOffset);
    return off ? this.view.getInt8(tablePos + off) : def;
  }

  readUint8(tablePos, vtableByteOffset, def = 0) {
    const off = this.fieldOffset(tablePos, vtableByteOffset);
    return off ? this.view.getUint8(tablePos + off) : def;
  }

  readUint16(tablePos, vtableByteOffset, def = 0) {
    const off = this.fieldOffset(tablePos, vtableByteOffset);
    return off ? this.view.getUint16(tablePos + off, true) : def;
  }

  readUint32(tablePos, vtableByteOffset, def = 0) {
    const off = this.fieldOffset(tablePos, vtableByteOffset);
    return off ? this.view.getUint32(tablePos + off, true) : def;
  }

  readFloat32(tablePos, vtableByteOffset, def = 0) {
    const off = this.fieldOffset(tablePos, vtableByteOffset);
    return off ? this.view.getFloat32(tablePos + off, true) : def;
  }

  readFloat64(tablePos, vtableByteOffset, def = 0) {
    const off = this.fieldOffset(tablePos, vtableByteOffset);
    return off ? this.view.getFloat64(tablePos + off, true) : def;
  }

  readByteVector(tablePos, vtableByteOffset) {
    const off = this.fieldOffset(tablePos, vtableByteOffset);
    if (!off) return undefined;
    const vecPos = tablePos + off + this.view.getUint32(tablePos + off, true);
    const len = this.view.getUint32(vecPos, true);
    return this.bytes.slice(this.base + vecPos + 4, this.base + vecPos + 4 + len);
  }

  readFloat64Vector(tablePos, vtableByteOffset) {
    const off = this.fieldOffset(tablePos, vtableByteOffset);
    if (!off) return undefined;
    const vecPos = tablePos + off + this.view.getUint32(tablePos + off, true);
    const len = this.view.getUint32(vecPos, true);
    const out = new Array(len);
    for (let i = 0; i < len; i += 1) {
      out[i] = this.view.getFloat64(vecPos + 4 + i * 8, true);
    }
    return out;
  }

  readFloat32Vector(tablePos, vtableByteOffset) {
    const off = this.fieldOffset(tablePos, vtableByteOffset);
    if (!off) return undefined;
    const vecPos = tablePos + off + this.view.getUint32(tablePos + off, true);
    const len = this.view.getUint32(vecPos, true);
    const out = new Array(len);
    for (let i = 0; i < len; i += 1) {
      out[i] = this.view.getFloat32(vecPos + 4 + i * 4, true);
    }
    return out;
  }

  readStringVector(tablePos, vtableByteOffset) {
    const off = this.fieldOffset(tablePos, vtableByteOffset);
    if (!off) return undefined;
    const vecPos = tablePos + off + this.view.getUint32(tablePos + off, true);
    const len = this.view.getUint32(vecPos, true);
    const out = new Array(len);
    for (let i = 0; i < len; i += 1) {
      const elemPos = vecPos + 4 + i * 4;
      const strPos = elemPos + this.view.getUint32(elemPos, true);
      const strLen = this.view.getUint32(strPos, true);
      out[i] = textDecoder.decode(
        new Uint8Array(this.bytes.buffer, this.bytes.byteOffset + this.base + strPos + 4, strLen),
      );
    }
    return out;
  }
}

// ---------------------------------------------------------------------------
// Schema Definitions (exact vtable slot indices from spacedatastandards.org)
// slot = (vtableByteOffset - 4) / 2
// ---------------------------------------------------------------------------

export const SDS_SCHEMAS = Object.freeze({
  LKS: {
    fileId: '$LKS',
    schemaName: 'LKS.fbs',
    numFields: 24,
    fields: [
      { slot: 0, name: 'ID', type: 'string' },
      { slot: 1, name: 'ID_ON_ORBIT1', type: 'string' },
      { slot: 2, name: 'SAT_NO1', type: 'uint32', def: 0 },
      { slot: 3, name: 'ID_ON_ORBIT2', type: 'string' },
      { slot: 4, name: 'SAT_NO2', type: 'uint32', def: 0 },
      { slot: 5, name: 'CONSTELLATION', type: 'string' },
      { slot: 6, name: 'LINK_NAME', type: 'string' },
      { slot: 7, name: 'LINK_TYPE', type: 'enum', enumMap: LinkCategory, enumName: 'LinkCategory', def: 0 },
      { slot: 8, name: 'LINK_STATE', type: 'enum', enumMap: LinkCondition, enumName: 'LinkCondition', def: 0 },
      { slot: 9, name: 'BAND', type: 'string' },
      { slot: 10, name: 'LINK_START_TIME', type: 'string' },
      { slot: 11, name: 'LINK_STOP_TIME', type: 'string' },
      { slot: 12, name: 'ID_BEAM1', type: 'string' },
      { slot: 13, name: 'END_POINT1_NAME', type: 'string' },
      { slot: 14, name: 'END_POINT1_LAT', type: 'float64', def: 0 },
      { slot: 15, name: 'END_POINT1_LON', type: 'float64', def: 0 },
      { slot: 16, name: 'ID_BEAM2', type: 'string' },
      { slot: 17, name: 'END_POINT2_NAME', type: 'string' },
      { slot: 18, name: 'END_POINT2_LAT', type: 'float64', def: 0 },
      { slot: 19, name: 'END_POINT2_LON', type: 'float64', def: 0 },
      { slot: 20, name: 'DATA_RATE1_TO2', type: 'float64', def: 0 },
      { slot: 21, name: 'DATA_RATE2_TO1', type: 'float64', def: 0 },
      { slot: 22, name: 'SYS_CAP', type: 'string' },
      { slot: 23, name: 'OPS_CAP', type: 'string' },
    ],
  },
  RFO: {
    fileId: '$RFO',
    schemaName: 'RFO.fbs',
    numFields: 80,
    fields: [
      { slot: 0, name: 'ID', type: 'string' },
      { slot: 1, name: 'OB_TIME', type: 'string' },
      { slot: 2, name: 'ID_SENSOR', type: 'string' },
      { slot: 3, name: 'ORIG_SENSOR_ID', type: 'string' },
      { slot: 4, name: 'OBS_TYPE', type: 'enum', enumMap: RfObsType, enumName: 'RfObsType', def: 0 },
      { slot: 5, name: 'SAT_NO', type: 'uint32', def: 0 },
      { slot: 6, name: 'ORIG_OBJECT_ID', type: 'string' },
      { slot: 7, name: 'ON_ORBIT', type: 'string' },
      { slot: 8, name: 'UCT', type: 'bool', def: false },
      { slot: 9, name: 'TASK_ID', type: 'string' },
      { slot: 10, name: 'TRANSACTION_ID', type: 'string' },
      { slot: 11, name: 'TRACK_ID', type: 'string' },
      { slot: 12, name: 'TRANSPONDER', type: 'string' },
      { slot: 13, name: 'DETECTION_STATUS', type: 'enum', enumMap: RfDetectionStatus, enumName: 'RfDetectionStatus', def: 0 },
      { slot: 14, name: 'AZIMUTH', type: 'float64', def: 0 },
      { slot: 15, name: 'AZIMUTH_UNC', type: 'float64', def: 0 },
      { slot: 16, name: 'AZIMUTH_RATE', type: 'float64', def: 0 },
      { slot: 17, name: 'ELEVATION', type: 'float64', def: 0 },
      { slot: 18, name: 'ELEVATION_UNC', type: 'float64', def: 0 },
      { slot: 19, name: 'ELEVATION_RATE', type: 'float64', def: 0 },
      { slot: 20, name: 'RANGE', type: 'float64', def: 0 },
      { slot: 21, name: 'RANGE_UNC', type: 'float64', def: 0 },
      { slot: 22, name: 'RANGE_RATE', type: 'float64', def: 0 },
      { slot: 23, name: 'RANGE_RATE_UNC', type: 'float64', def: 0 },
      { slot: 24, name: 'TRACK_RANGE', type: 'float64', def: 0 },
      { slot: 25, name: 'SENLAT', type: 'float64', def: 0 },
      { slot: 26, name: 'SENLON', type: 'float64', def: 0 },
      { slot: 27, name: 'SENALT', type: 'float64', def: 0 },
      { slot: 28, name: 'ELNOT', type: 'string' },
      { slot: 29, name: 'ANTENNA_NAME', type: 'string' },
      { slot: 30, name: 'COLLECTION_MODE', type: 'string' },
      { slot: 31, name: 'FREQUENCY', type: 'float64', def: 0 },
      { slot: 32, name: 'NOMINAL_FREQUENCY', type: 'float64', def: 0 },
      { slot: 33, name: 'START_FREQUENCY', type: 'float64', def: 0 },
      { slot: 34, name: 'END_FREQUENCY', type: 'float64', def: 0 },
      { slot: 35, name: 'FREQUENCY_SHIFT', type: 'float64', def: 0 },
      { slot: 36, name: 'BANDWIDTH', type: 'float64', def: 0 },
      { slot: 37, name: 'NOMINAL_BANDWIDTH', type: 'float64', def: 0 },
      { slot: 38, name: 'RESOLUTION_BANDWIDTH', type: 'float64', def: 0 },
      { slot: 39, name: 'VIDEO_BANDWIDTH', type: 'float64', def: 0 },
      { slot: 40, name: 'RELATIVE_CARRIER_POWER', type: 'float64', def: 0 },
      { slot: 41, name: 'SPECTRUM_ANALYZER_POWER', type: 'float64', def: 0 },
      { slot: 42, name: 'RELATIVE_NOISE_FLOOR', type: 'float64', def: 0 },
      { slot: 43, name: 'REFERENCE_LEVEL', type: 'float64', def: 0 },
      { slot: 44, name: 'NOISE_PWR_DENSITY', type: 'float64', def: 0 },
      { slot: 45, name: 'PGRI', type: 'float64', def: 0 },
      { slot: 46, name: 'EIRP', type: 'float64', def: 0 },
      { slot: 47, name: 'NOMINAL_EIRP', type: 'float64', def: 0 },
      { slot: 48, name: 'MIN_PSD', type: 'float64', def: 0 },
      { slot: 49, name: 'MAX_PSD', type: 'float64', def: 0 },
      { slot: 50, name: 'SNR', type: 'float64', def: 0 },
      { slot: 51, name: 'NOMINAL_SNR', type: 'float64', def: 0 },
      { slot: 52, name: 'POWER_OVER_NOISE', type: 'float64', def: 0 },
      { slot: 53, name: 'NOMINAL_POWER_OVER_NOISE', type: 'float64', def: 0 },
      { slot: 54, name: 'POLARITY', type: 'float64', def: 0 },
      { slot: 55, name: 'POLARITY_TYPE', type: 'string' },
      { slot: 56, name: 'CHANNEL', type: 'uint16', def: 0 },
      { slot: 57, name: 'BAUD_RATE', type: 'float64', def: 0 },
      { slot: 58, name: 'SYMBOL_TO_NOISE_RATIO', type: 'float64', def: 0 },
      { slot: 59, name: 'BIT_ERROR_RATE', type: 'float64', def: 0 },
      { slot: 60, name: 'PEAK', type: 'bool', def: false },
      { slot: 61, name: 'INCOMING', type: 'bool', def: false },
      { slot: 62, name: 'SWITCH_POINT', type: 'uint16', def: 0 },
      { slot: 63, name: 'CONFIDENCE', type: 'float64', def: 0 },
      { slot: 64, name: 'CARRIER_STANDARD', type: 'string' },
      { slot: 65, name: 'MODULATION', type: 'string' },
      { slot: 66, name: 'INNER_CODING_RATE', type: 'uint8', def: 0 },
      { slot: 67, name: 'OUTER_CODING_RATE', type: 'uint8', def: 0 },
      { slot: 68, name: 'TRANSMIT_FILTER_TYPE', type: 'string' },
      { slot: 69, name: 'TRANSMIT_FILTER_ROLL_OFF', type: 'float64', def: 0 },
      { slot: 70, name: 'RAW_FILE_URI', type: 'string' },
      { slot: 71, name: 'DESCRIPTOR', type: 'string' },
      { slot: 72, name: 'URL', type: 'string' },
      { slot: 73, name: 'TAGS', type: 'string_vec' },
      { slot: 74, name: 'CORR_MAHALANOBIS_SQ', type: 'float64', def: 0 },
      { slot: 75, name: 'CORR_DOF', type: 'uint8', def: 0 },
      { slot: 76, name: 'CORR_GATE', type: 'float64', def: 0 },
      { slot: 77, name: 'CORR_P_VALUE', type: 'float64', def: 0 },
      { slot: 78, name: 'CORR_AMBIGUOUS', type: 'bool', def: false },
      { slot: 79, name: 'FREQUENCY_UNC', type: 'float64', def: 0 },
    ],
  },
  TMF: {
    fileId: '$TMF',
    schemaName: 'TMF.fbs',
    numFields: 14,
    fields: [
      { slot: 0, name: 'VERSION', type: 'uint8', def: 0 },
      { slot: 1, name: 'SPACECRAFT_ID', type: 'uint16', def: 0 },
      { slot: 2, name: 'VIRTUAL_CHANNEL_ID', type: 'uint8', def: 0 },
      { slot: 3, name: 'OCF_FLAG', type: 'bool', def: false },
      { slot: 4, name: 'MASTER_FRAME_COUNT', type: 'uint8', def: 0 },
      { slot: 5, name: 'VIRTUAL_FRAME_COUNT', type: 'uint8', def: 0 },
      { slot: 6, name: 'SEC_HDR_FLAG', type: 'bool', def: false },
      { slot: 7, name: 'SYNCH_FLAG', type: 'bool', def: false },
      { slot: 8, name: 'PACKET_ORDER_FLAG', type: 'bool', def: false },
      { slot: 9, name: 'SEGMENT_LENGTH_ID', type: 'uint8', def: 0 },
      { slot: 10, name: 'FIRST_HDR_POINTER', type: 'uint16', def: 0 },
      { slot: 11, name: 'DATA', type: 'byte_vec' },
      { slot: 12, name: 'OCF', type: 'byte_vec' },
      { slot: 13, name: 'FECF', type: 'uint16', def: 0 },
    ],
  },
  OMM: {
    fileId: '$OMM',
    schemaName: 'OMM.fbs',
    numFields: 47,
    fields: [
      { slot: 0, name: 'CCSDS_OMM_VERS', type: 'float64', def: 0 },
      { slot: 1, name: 'CREATION_DATE', type: 'string' },
      { slot: 2, name: 'ORIGINATOR', type: 'string' },
      { slot: 3, name: 'OBJECT_NAME', type: 'string' },
      { slot: 4, name: 'OBJECT_ID', type: 'string' },
      { slot: 5, name: 'CENTER_NAME', type: 'string' },
      // slot 6: REFERENCE_FRAME (table RFM, omitted when scalar-only)
      { slot: 7, name: 'REFERENCE_FRAME_EPOCH', type: 'string' },
      { slot: 8, name: 'TIME_SYSTEM', type: 'enum', enumMap: TimingStandard, enumName: 'TimingStandard', def: TimingStandard.UTC },
      { slot: 9, name: 'MEAN_ELEMENT_THEORY', type: 'enum', enumMap: MeanElementSource, enumName: 'MeanElementSource', def: MeanElementSource.SGP4 },
      { slot: 10, name: 'COMMENT', type: 'string' },
      { slot: 11, name: 'EPOCH', type: 'string' },
      { slot: 12, name: 'SEMI_MAJOR_AXIS', type: 'float64', def: 0 },
      { slot: 13, name: 'MEAN_MOTION', type: 'float64', def: 0 },
      { slot: 14, name: 'ECCENTRICITY', type: 'float64', def: 0 },
      { slot: 15, name: 'INCLINATION', type: 'float64', def: 0 },
      { slot: 16, name: 'RA_OF_ASC_NODE', type: 'float64', def: 0 },
      { slot: 17, name: 'ARG_OF_PERICENTER', type: 'float64', def: 0 },
      { slot: 18, name: 'MEAN_ANOMALY', type: 'float64', def: 0 },
      { slot: 19, name: 'GM', type: 'float64', def: 0 },
      { slot: 20, name: 'MASS', type: 'float64', def: 0 },
      { slot: 21, name: 'SOLAR_RAD_AREA', type: 'float64', def: 0 },
      { slot: 22, name: 'SOLAR_RAD_COEFF', type: 'float64', def: 0 },
      { slot: 23, name: 'DRAG_AREA', type: 'float64', def: 0 },
      { slot: 24, name: 'DRAG_COEFF', type: 'float64', def: 0 },
      { slot: 25, name: 'EPHEMERIS_TYPE', type: 'enum', enumMap: EphemerisFormat, enumName: 'EphemerisFormat', def: EphemerisFormat.SGP4 },
      { slot: 26, name: 'CLASSIFICATION_TYPE', type: 'string' },
      { slot: 27, name: 'NORAD_CAT_ID', type: 'uint32', def: 0 },
      { slot: 28, name: 'ELEMENT_SET_NO', type: 'uint32', def: 0 },
      { slot: 29, name: 'REV_AT_EPOCH', type: 'float64', def: 0 },
      { slot: 30, name: 'BSTAR', type: 'float64', def: 0 },
      { slot: 31, name: 'MEAN_MOTION_DOT', type: 'float64', def: 0 },
      { slot: 32, name: 'MEAN_MOTION_DDOT', type: 'float64', def: 0 },
      // slot 33: COV_REFERENCE_FRAME (table RFM)
      { slot: 34, name: 'COVARIANCE', type: 'float64_vec' },
      { slot: 35, name: 'USER_DEFINED_BIP_0044_TYPE', type: 'uint32', def: 0 },
      { slot: 36, name: 'USER_DEFINED_OBJECT_DESIGNATOR', type: 'string' },
      { slot: 37, name: 'USER_DEFINED_EARTH_MODEL', type: 'string' },
      { slot: 38, name: 'USER_DEFINED_EPOCH_TIMESTAMP', type: 'float64', def: 0 },
      { slot: 39, name: 'USER_DEFINED_MICROSECONDS', type: 'float64', def: 0 },
      { slot: 40, name: 'CLASSIFICATION', type: 'string' },
      { slot: 41, name: 'MESSAGE_ID', type: 'string' },
      // slots 42..44: nested tables
      { slot: 45, name: 'BTERM', type: 'float64', def: 0 },
      { slot: 46, name: 'AGOM', type: 'float64', def: 0 },
    ],
  },
  SIT: {
    fileId: '$SIT',
    schemaName: 'SIT.fbs',
    numFields: 40,
    fields: [
      { slot: 0, name: 'ID', type: 'string' },
      { slot: 1, name: 'NAME', type: 'string' },
      { slot: 2, name: 'ABBREVIATION', type: 'string' },
      { slot: 3, name: 'SITE_TYPE', type: 'enum', enumMap: SiteType, enumName: 'SiteType', def: 0 },
      { slot: 4, name: 'CATCODE', type: 'string' },
      { slot: 5, name: 'NETWORK', type: 'string' },
      { slot: 6, name: 'LATITUDE', type: 'float32', def: 0 },
      { slot: 7, name: 'LONGITUDE', type: 'float32', def: 0 },
      { slot: 8, name: 'ALTITUDE', type: 'float32', def: 0 },
      // slot 9: GEOMETRY (table)
      { slot: 10, name: 'CENTER_POINT_GEOMETRY', type: 'float32_vec' },
      { slot: 11, name: 'CLASSIFICATION', type: 'string' },
      { slot: 12, name: 'CTR_ID', type: 'string' },
      { slot: 13, name: 'CREATED_BY', type: 'string' },
      { slot: 14, name: 'DESCRIPTION', type: 'string' },
      { slot: 15, name: 'MODEL_URL', type: 'string' },
      { slot: 16, name: 'SOURCE', type: 'string' },
      { slot: 17, name: 'TASKABLE', type: 'bool', def: false },
      { slot: 18, name: 'OPERATIONAL_STATUS', type: 'string' },
      { slot: 19, name: 'ESTABLISHMENT_DATE', type: 'string' },
      { slot: 20, name: 'CONTACT_INFO', type: 'string' },
      { slot: 21, name: 'ENVIRONMENTAL_IMPACT', type: 'string' },
      { slot: 22, name: 'ACCESSIBILITY_INFRA', type: 'string' },
      // slot 23: INTEGRATED_DEVICES
      { slot: 24, name: 'LIFECYCLE_STATUS', type: 'enum', enumMap: SiteLifecycleStatus, enumName: 'SiteLifecycleStatus', def: 0 },
      { slot: 25, name: 'LIFECYCLE_STATUS_DATE', type: 'string' },
      { slot: 26, name: 'STATUS_VERIFIED_AT', type: 'string' },
      // slot 27: STATUS_EVIDENCE
      { slot: 28, name: 'SITE_KIND', type: 'string' },
      { slot: 29, name: 'DESCRIPTION_LANGUAGE', type: 'string' },
      // slots 30..35: nested tables
      { slot: 36, name: 'CENTER_NAME', type: 'string' },
      // slot 37: REFERENCE_FRAME
      { slot: 38, name: 'MISSION', type: 'string' },
      { slot: 39, name: 'EVENT_EPOCH', type: 'string' },
    ],
  },
  TRK: {
    fileId: '$TRK',
    schemaName: 'TRK.fbs',
    numFields: 59,
    fields: [
      { slot: 0, name: 'ID', type: 'string' },
      { slot: 1, name: 'CNTCT', type: 'string' },
      { slot: 2, name: 'MSG_TS', type: 'string' },
      { slot: 3, name: 'MSN_ID', type: 'string' },
      { slot: 4, name: 'ASSET_NAT', type: 'string' },
      { slot: 5, name: 'ASSET', type: 'string' },
      { slot: 6, name: 'SENSOR_ID', type: 'string' },
      { slot: 7, name: 'SEN_QUAL', type: 'string' },
      { slot: 8, name: 'TRK_ID', type: 'string' },
      { slot: 9, name: 'TRK_NUM', type: 'string' },
      { slot: 10, name: 'TRK_STAT', type: 'enum', enumMap: TrkTrackStatus, enumName: 'TrkTrackStatus', def: 0 },
      { slot: 11, name: 'OBJ_NAT', type: 'string' },
      { slot: 12, name: 'OBJ_ID', type: 'string' },
      { slot: 13, name: 'OBJ_TYPE', type: 'string' },
      { slot: 14, name: 'OBJ_SPEC', type: 'string' },
      { slot: 15, name: 'OBJ_PLAT', type: 'string' },
      { slot: 16, name: 'OBJ_ACT', type: 'string' },
      { slot: 17, name: 'MOD_TYPE', type: 'string' },
      { slot: 18, name: 'TRK_ITM_ID', type: 'string' },
      { slot: 19, name: 'TS', type: 'string' },
      { slot: 20, name: 'TRK_QUAL', type: 'uint8', def: 0 },
      { slot: 21, name: 'TRK_PT_TYPE', type: 'string' },
      { slot: 22, name: 'OBJ_IDENT', type: 'string' },
      { slot: 23, name: 'IDENT_CRED', type: 'uint8', def: 0 },
      { slot: 24, name: 'IDENT_REL', type: 'uint8', def: 0 },
      { slot: 25, name: 'IDENT_AMP', type: 'string' },
      { slot: 26, name: 'ENVIRONMENT', type: 'enum', enumMap: TrackEnvironment, enumName: 'TrackEnvironment', def: 0 },
      { slot: 27, name: 'ENVIRONMENT_CONF', type: 'float64', def: 0 },
      { slot: 28, name: 'TRK_CONF', type: 'float64', def: 0 },
      { slot: 29, name: 'LAT', type: 'float64', def: 0 },
      { slot: 30, name: 'LON', type: 'float64', def: 0 },
      { slot: 31, name: 'ALT', type: 'float64', def: 0 },
      { slot: 32, name: 'SPD', type: 'float64', def: 0 },
      { slot: 33, name: 'HDNG', type: 'float64', def: 0 },
      { slot: 34, name: 'COURSE', type: 'float64', def: 0 },
      { slot: 35, name: 'SRC_TYPS', type: 'string_vec' },
      { slot: 36, name: 'SRC_IDS', type: 'string_vec' },
      { slot: 37, name: 'CALL_SIGN', type: 'string' },
      { slot: 38, name: 'MULTI_SOURCE', type: 'bool', def: false },
      { slot: 39, name: 'J_SERIES', type: 'string' },
      { slot: 40, name: 'STRENGTH', type: 'uint16', def: 0 },
      { slot: 41, name: 'M1', type: 'uint16', def: 0 },
      { slot: 42, name: 'M1V', type: 'uint8', def: 0 },
      { slot: 43, name: 'M2', type: 'uint16', def: 0 },
      { slot: 44, name: 'M2V', type: 'uint8', def: 0 },
      { slot: 45, name: 'M3A', type: 'uint16', def: 0 },
      { slot: 46, name: 'M3AV', type: 'uint8', def: 0 },
      { slot: 47, name: 'TAGS', type: 'string_vec' },
      { slot: 48, name: 'TRACK_START_TIME', type: 'string' },
      { slot: 49, name: 'TRACK_STEP_SIZE', type: 'float64', def: 0 },
      { slot: 50, name: 'TRACK_COMPONENTS', type: 'uint8', def: 3 },
      { slot: 51, name: 'ECEF_POS', type: 'float64_vec' },
      { slot: 52, name: 'ECEF_VEL', type: 'float64_vec' },
      { slot: 53, name: 'ECEF_ACC', type: 'float64_vec' },
      { slot: 54, name: 'LC_POS', type: 'float64_vec' },
      { slot: 55, name: 'LC_VEL', type: 'float64_vec' },
      { slot: 56, name: 'LC_ACC', type: 'float64_vec' },
      { slot: 57, name: 'COV', type: 'float64_vec' },
      { slot: 58, name: 'ERR_ELLP', type: 'float64_vec' },
    ],
  },
});

const FILE_ID_TO_SCHEMA = Object.freeze({
  $LKS: 'LKS',
  $RFO: 'RFO',
  $TMF: 'TMF',
  $OMM: 'OMM',
  $SIT: 'SIT',
  $TRK: 'TRK',
});

export function normalizeSchemaCode(schema) {
  const clean = String(schema || '').trim().toUpperCase().replace(/^\$/, '').replace(/\.FBS$/i, '');
  if (!Object.prototype.hasOwnProperty.call(SDS_SCHEMAS, clean)) {
    throw new Error(`Unsupported SDS schema "${schema}". Supported: ${Object.keys(SDS_SCHEMAS).join(', ')}`);
  }
  return clean;
}

/**
 * Encode a canonical SDS record object into binary FlatBuffer bytes.
 * @param {string} schema - 'LKS' | '$LKS' | 'RFO' | 'TMF' | 'OMM' | 'SIT' | 'TRK'
 * @param {Record<string, any>} record
 * @param {{ sizePrefixed?: boolean }} [options]
 * @returns {Uint8Array}
 */
export function encodeSdsFlatBuffer(schema, record, options = {}) {
  const code = normalizeSchemaCode(schema);
  const def = SDS_SCHEMAS[code];
  const sizePrefixed = Boolean(options.sizePrefixed);
  const builder = new FlatBufferBuilder(512);

  // Pre-build all strings and vectors before startObject()
  const prebuiltOffsets = new Map();
  for (const field of def.fields) {
    const val = record[field.name];
    if (val === undefined || val === null) continue;
    if (field.type === 'string') {
      prebuiltOffsets.set(field.slot, builder.createString(val));
    } else if (field.type === 'byte_vec') {
      prebuiltOffsets.set(field.slot, builder.createByteVector(val));
    } else if (field.type === 'float64_vec') {
      prebuiltOffsets.set(field.slot, builder.createFloat64Vector(val));
    } else if (field.type === 'float32_vec') {
      prebuiltOffsets.set(field.slot, builder.createFloat32Vector(val));
    } else if (field.type === 'string_vec') {
      prebuiltOffsets.set(field.slot, builder.createStringVector(val));
    }
  }

  builder.startObject(def.numFields);
  for (const field of def.fields) {
    const val = record[field.name];
    if (val === undefined || val === null) continue;
    switch (field.type) {
      case 'string':
      case 'byte_vec':
      case 'float64_vec':
      case 'float32_vec':
      case 'string_vec':
        builder.addFieldOffset(field.slot, prebuiltOffsets.get(field.slot) || 0);
        break;
      case 'bool':
        builder.addFieldBool(field.slot, val, field.def);
        break;
      case 'enum':
        builder.addFieldInt8(field.slot, resolveEnumValue(field.enumMap, val, field.def), field.def);
        break;
      case 'uint8':
        builder.addFieldUint8(field.slot, Number(val), field.def);
        break;
      case 'uint16':
        builder.addFieldUint16(field.slot, Number(val), field.def);
        break;
      case 'uint32':
        builder.addFieldUint32(field.slot, Number(val), field.def);
        break;
      case 'float32':
        builder.addFieldFloat32(field.slot, Number(val), field.def);
        break;
      case 'float64':
        builder.addFieldFloat64(field.slot, Number(val), field.def);
        break;
      default:
        throw new Error(`Unknown field type ${field.type}`);
    }
  }

  const root = builder.endObject();
  return builder.finish(root, def.fileId, sizePrefixed);
}

/**
 * Inspect the 4-byte SDS file identifier from either a raw or size-prefixed FlatBuffer.
 * @param {Uint8Array} buffer
 * @param {{ sizePrefixed?: boolean }} [options]
 * @returns {string}
 */
export function readSdsFileIdentifier(buffer, options = {}) {
  const bytes = buffer instanceof Uint8Array ? buffer : new Uint8Array(buffer);
  const offset = options.sizePrefixed ? 8 : 4;
  if (bytes.byteLength < offset + 4) return '';
  return String.fromCharCode(bytes[offset], bytes[offset + 1], bytes[offset + 2], bytes[offset + 3]);
}

/**
 * Decode a raw or size-prefixed SDS FlatBuffer back into a canonical record object.
 * @param {Uint8Array} buffer
 * @param {{ sizePrefixed?: boolean, enumStrings?: boolean }} [options]
 * @returns {{ schema: string, fileId: string, record: Record<string, any> }}
 */
export function decodeSdsFlatBuffer(buffer, options = {}) {
  const bytes = buffer instanceof Uint8Array ? buffer : new Uint8Array(buffer);
  let sizePrefixed = options.sizePrefixed;
  if (sizePrefixed === undefined) {
    // Auto-detect size prefix: check if u32le length matches remaining bytes and bytes 8..11 are a known $XXX id
    if (bytes.byteLength >= 12) {
      const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
      const declaredLen = view.getUint32(0, true);
      const maybePrefixedId = readSdsFileIdentifier(bytes, { sizePrefixed: true });
      if (declaredLen === bytes.byteLength - 4 && FILE_ID_TO_SCHEMA[maybePrefixedId]) {
        sizePrefixed = true;
      } else {
        sizePrefixed = false;
      }
    } else {
      sizePrefixed = false;
    }
  }

  const base = sizePrefixed ? 4 : 0;
  if (sizePrefixed) {
    if (bytes.byteLength < 12) {
      throw new Error('Size-prefixed SDS frame too short');
    }
    const declaredLen = new DataView(bytes.buffer, bytes.byteOffset, 4).getUint32(0, true);
    if (declaredLen !== bytes.byteLength - 4) {
      throw new Error(`Size-prefixed frame length mismatch: header=${declaredLen}, actual=${bytes.byteLength - 4}`);
    }
  }

  const reader = new FlatBufferReader(bytes, base);
  const fileId = reader.fileIdentifier();
  const code = FILE_ID_TO_SCHEMA[fileId];
  if (!code) {
    throw new Error(`Unrecognized SDS FlatBuffer file identifier: "${fileId}"`);
  }

  const def = SDS_SCHEMAS[code];
  const tablePos = reader.rootPos();
  const enumStrings = options.enumStrings !== false;
  const record = { $schema: fileId };

  for (const field of def.fields) {
    const vtableByteOffset = 4 + field.slot * 2;
    const present = reader.fieldOffset(tablePos, vtableByteOffset) !== 0;
    if (!present && field.type !== 'enum' && field.type !== 'bool') {
      continue;
    }
    switch (field.type) {
      case 'string': {
        const val = reader.readString(tablePos, vtableByteOffset);
        if (val !== undefined) record[field.name] = val;
        break;
      }
      case 'byte_vec': {
        const val = reader.readByteVector(tablePos, vtableByteOffset);
        if (val !== undefined) record[field.name] = val;
        break;
      }
      case 'float64_vec': {
        const val = reader.readFloat64Vector(tablePos, vtableByteOffset);
        if (val !== undefined) record[field.name] = val;
        break;
      }
      case 'float32_vec': {
        const val = reader.readFloat32Vector(tablePos, vtableByteOffset);
        if (val !== undefined) record[field.name] = val;
        break;
      }
      case 'string_vec': {
        const val = reader.readStringVector(tablePos, vtableByteOffset);
        if (val !== undefined) record[field.name] = val;
        break;
      }
      case 'bool': {
        const val = reader.readBool(tablePos, vtableByteOffset, field.def);
        if (present || val !== field.def) record[field.name] = val;
        break;
      }
      case 'enum': {
        const ordinal = reader.readInt8(tablePos, vtableByteOffset, field.def);
        if (present) {
          record[field.name] = enumStrings
            ? (ENUM_REVERSE[field.enumName]?.[ordinal] ?? ordinal)
            : ordinal;
        }
        break;
      }
      case 'uint8':
        record[field.name] = reader.readUint8(tablePos, vtableByteOffset, field.def);
        break;
      case 'uint16':
        record[field.name] = reader.readUint16(tablePos, vtableByteOffset, field.def);
        break;
      case 'uint32':
        record[field.name] = reader.readUint32(tablePos, vtableByteOffset, field.def);
        break;
      case 'float32':
        record[field.name] = reader.readFloat32(tablePos, vtableByteOffset, field.def);
        break;
      case 'float64':
        record[field.name] = reader.readFloat64(tablePos, vtableByteOffset, field.def);
        break;
      default:
        break;
    }
  }

  return { schema: code, fileId, record };
}

/**
 * Split a concatenated SDN FlatBuffers frame stream ([u32le len][payload]*) into individual framed buffers.
 * @param {Uint8Array} streamBytes
 * @returns {Uint8Array[]}
 */
export function splitSizePrefixedFrames(streamBytes) {
  const bytes = streamBytes instanceof Uint8Array ? streamBytes : new Uint8Array(streamBytes);
  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  const frames = [];
  let offset = 0;
  while (offset < bytes.byteLength) {
    if (bytes.byteLength - offset < 4) {
      throw new Error(`Truncated frame length prefix at byte ${offset}`);
    }
    const len = view.getUint32(offset, true);
    const end = offset + 4 + len;
    if (end > bytes.byteLength) {
      throw new Error(`Frame at byte ${offset} declares ${len} bytes, only ${bytes.byteLength - offset - 4} remain`);
    }
    frames.push(bytes.slice(offset, end));
    offset = end;
  }
  return frames;
}
