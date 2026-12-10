/**
 * Terrain Tile Service (Quantized-Mesh 1.0 + SDS $DTT FlatBuffer ingest + node:sqlite or directory backing).
 *
 * Serves:
 *   - GET /api/v1/terrain/:dataset/layer.json
 *   - GET /api/v1/terrain/:dataset/:z/:x/:y.terrain
 */

import crypto from 'node:crypto';
import fs from 'node:fs';
import path from 'node:path';
import zlib from 'node:zlib';
import { DatabaseSync } from 'node:sqlite';
import {
  QuantizedMeshExtensionIds,
  buildQuantizedMeshFromElevationGrid,
  decodeQuantizedMesh,
  tileBoundsEpsg4326Tms,
} from './quantizedMesh.mjs';

const textEncoder = new TextEncoder();
const textDecoder = new TextDecoder();

export const DttTilingScheme = Object.freeze({
  UNSPECIFIED: 0,
  GEOGRAPHIC_WGS84: 1,
  GEOGRAPHIC_SINGLE_ROOT: 2,
  WEB_MERCATOR: 3,
  CUSTOM: 4,
  GEOGRAPHIC_TWO_ROOT_BODY: 5,
});

export const DttPayloadFormat = Object.freeze({
  UNSPECIFIED: 0,
  QUANTIZED_MESH: 1,
  HEIGHTMAP_UINT16: 2,
  HEIGHTMAP_FLOAT32: 3,
  RASTER_GEOTIFF: 4,
  RASTER_RGB_ENCODED: 5,
  CUSTOM: 6,
});

function isGzipped(bytes) {
  return bytes.length >= 2 && bytes[0] === 0x1f && bytes[1] === 0x8b;
}

function sha256Hex(bytes) {
  return crypto.createHash('sha256').update(bytes).digest('hex');
}

function makeEtag(bytes) {
  return `"${sha256Hex(bytes).slice(0, 24)}"`;
}

// ---------------------------------------------------------------------------
// Zero-dependency canonical SDS $DTT FlatBuffer encoder & decoder
// Matches spacedatastandards.org/schema/DTT/main.fbs (v1.191.1)
// ---------------------------------------------------------------------------

function readFbFieldOffset(view, tablePos, vtableFieldOffset) {
  const vtablePos = tablePos - view.getInt32(tablePos, true);
  const vtableLen = view.getUint16(vtablePos, true);
  if (vtableFieldOffset >= vtableLen) return 0;
  return view.getUint16(vtablePos + vtableFieldOffset, true);
}

function readFbString(bytes, view, offsetPos) {
  const strPos = offsetPos + view.getUint32(offsetPos, true);
  const len = view.getUint32(strPos, true);
  return textDecoder.decode(bytes.subarray(strPos + 4, strPos + 4 + len));
}

function readFbByteVector(bytes, view, offsetPos) {
  const vecPos = offsetPos + view.getUint32(offsetPos, true);
  const len = view.getUint32(vecPos, true);
  return bytes.slice(vecPos + 4, vecPos + 4 + len);
}

/**
 * Decode a canonical SDS $DTT FlatBuffer (unframed or 4-byte size-prefixed).
 */
export function decodeDttFlatBuffer(input) {
  const raw = input instanceof Uint8Array ? input : new Uint8Array(input);
  if (raw.byteLength < 12) {
    throw new Error(`$DTT buffer too short (${raw.byteLength} bytes)`);
  }
  let bytes = raw;
  const idUnframed = textDecoder.decode(raw.subarray(4, 8));
  if (idUnframed !== '$DTT') {
    if (raw.byteLength >= 16 && textDecoder.decode(raw.subarray(8, 12)) === '$DTT') {
      const prefixLen = new DataView(raw.buffer, raw.byteOffset, 4).getUint32(0, true);
      bytes = raw.subarray(4, 4 + prefixLen);
    } else {
      throw new Error(`Invalid FlatBuffer file identifier (expected "$DTT", got "${idUnframed}")`);
    }
  }

  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  const rootPos = view.getUint32(0, true);

  const strAt = (tablePos, vtOff) => {
    const off = readFbFieldOffset(view, tablePos, vtOff);
    return off ? readFbString(bytes, view, tablePos + off) : null;
  };
  const i8At = (tablePos, vtOff, def = 0) => {
    const off = readFbFieldOffset(view, tablePos, vtOff);
    return off ? view.getInt8(tablePos + off) : def;
  };
  const u32At = (tablePos, vtOff, def = 0) => {
    const off = readFbFieldOffset(view, tablePos, vtOff);
    return off ? view.getUint32(tablePos + off, true) : def;
  };
  const f64At = (tablePos, vtOff, def = 0) => {
    const off = readFbFieldOffset(view, tablePos, vtOff);
    return off ? view.getFloat64(tablePos + off, true) : def;
  };

  let payload = null;
  const payloadOff = readFbFieldOffset(view, rootPos, 34);
  if (payloadOff) {
    const refPos = rootPos + payloadOff + view.getUint32(rootPos + payloadOff, true);
    const bytesOff = readFbFieldOffset(view, refPos, 6);
    const sizeOff = readFbFieldOffset(view, refPos, 8);
    payload = {
      cid: strAt(refPos, 4),
      bytes: bytesOff ? readFbByteVector(bytes, view, refPos + bytesOff) : null,
      sizeBytes: sizeOff ? Number(view.getBigUint64(refPos + sizeOff, true)) : 0,
      digest: strAt(refPos, 10),
      contentEncoding: strAt(refPos, 12),
      mediaType: strAt(refPos, 14),
    };
  }

  return {
    tilesetId: strAt(rootPos, 4),
    tilesetName: strAt(rootPos, 6),
    tilingScheme: i8At(rootPos, 8, DttTilingScheme.UNSPECIFIED),
    level: u32At(rootPos, 10, 0),
    x: u32At(rootPos, 12, 0),
    y: u32At(rootPos, 14, 0),
    rowOriginNorth: Boolean(i8At(rootPos, 16, 0)),
    westDeg: f64At(rootPos, 18, 0),
    southDeg: f64At(rootPos, 20, 0),
    eastDeg: f64At(rootPos, 22, 0),
    northDeg: f64At(rootPos, 24, 0),
    minHeightM: f64At(rootPos, 26, 0),
    maxHeightM: f64At(rootPos, 28, 0),
    payloadFormat: i8At(rootPos, 30, DttPayloadFormat.UNSPECIFIED),
    payloadFormatVersion: strAt(rootPos, 32),
    payload,
    gridWidth: u32At(rootPos, 36, 0),
    gridHeight: u32At(rootPos, 38, 0),
  };
}

/**
 * Minimal right-to-left FlatBufferBuilder for encoding canonical SDS $DTT tiles.
 */
class MiniFbBuilder {
  constructor(initialSize = 4096) {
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

  grow(need) {
    if (this.space >= need) return;
    let newSize = this.buf.length;
    while (newSize - (this.buf.length - this.space) < need) {
      newSize *= 2;
    }
    const next = new Uint8Array(newSize);
    const used = this.buf.length - this.space;
    next.set(this.buf.subarray(this.space), newSize - used);
    this.buf = next;
    this.view = new DataView(next.buffer);
    this.space = newSize - used;
  }

  prep(size, additionalBytes = 0) {
    if (size > this.minalign) this.minalign = size;
    const alignSize = (~(this.buf.length - this.space + additionalBytes) + 1) & (size - 1);
    this.grow(alignSize + size + additionalBytes);
    for (let i = 0; i < alignSize; i++) {
      this.buf[--this.space] = 0;
    }
  }

  writeInt8(v) { this.buf[--this.space] = v & 0xff; }
  writeInt16(v) { this.space -= 2; this.view.setInt16(this.space, v, true); }
  writeUint16(v) { this.space -= 2; this.view.setUint16(this.space, v, true); }
  writeInt32(v) { this.space -= 4; this.view.setInt32(this.space, v, true); }
  writeUint32(v) { this.space -= 4; this.view.setUint32(this.space, v, true); }
  writeBigUint64(v) { this.space -= 8; this.view.setBigUint64(this.space, BigInt(v), true); }
  writeFloat64(v) { this.space -= 8; this.view.setFloat64(this.space, v, true); }

  createString(str) {
    if (str == null) return 0;
    const encoded = textEncoder.encode(String(str));
    this.prep(4, encoded.length + 1);
    this.buf[--this.space] = 0;
    this.space -= encoded.length;
    this.buf.set(encoded, this.space);
    this.writeUint32(encoded.length);
    return this.offset();
  }

  createByteVector(data) {
    if (!data) return 0;
    const bytes = data instanceof Uint8Array ? data : new Uint8Array(data);
    this.prep(4, bytes.length);
    this.space -= bytes.length;
    this.buf.set(bytes, this.space);
    this.writeUint32(bytes.length);
    return this.offset();
  }

  startObject(numFields) {
    this.vtable = new Int32Array(numFields);
    this.objectStart = this.offset();
  }

  slot(index) {
    this.vtable[index] = this.offset();
  }

  addFieldInt8(index, v, def = 0) {
    if (v !== def) {
      this.prep(1, 0);
      this.writeInt8(v);
      this.slot(index);
    }
  }

  addFieldUint32(index, v, def = 0) {
    if (v !== def) {
      this.prep(4, 0);
      this.writeUint32(v);
      this.slot(index);
    }
  }

  addFieldBigUint64(index, v, def = 0n) {
    const bv = BigInt(v);
    if (bv !== BigInt(def)) {
      this.prep(8, 0);
      this.writeBigUint64(bv);
      this.slot(index);
    }
  }

  addFieldFloat64(index, v, def = 0) {
    if (v !== def) {
      this.prep(8, 0);
      this.writeFloat64(v);
      this.slot(index);
    }
  }

  addFieldOffset(index, off) {
    if (off !== 0) {
      this.prep(4, 0);
      this.writeUint32(this.offset() - off + 4);
      this.slot(index);
    }
  }

  endObject() {
    this.prep(4, 0);
    this.writeInt32(0); // placeholder for soffset to vtable
    const tableOffset = this.offset();
    const numFields = this.vtable.length;
    const vtableSize = (numFields + 2) * 2;
    this.prep(2, vtableSize);
    for (let i = numFields - 1; i >= 0; i--) {
      const off = this.vtable[i] ? tableOffset - this.vtable[i] : 0;
      this.writeUint16(off);
    }
    this.writeUint16(tableOffset - this.objectStart);
    this.writeUint16(vtableSize);
    const vtableOffset = this.offset();
    this.view.setInt32(this.buf.length - tableOffset, vtableOffset - tableOffset, true);
    this.vtable = null;
    return tableOffset;
  }

  finish(rootTableOffset, fileIdentifier) {
    const idBytes = textEncoder.encode(fileIdentifier);
    this.prep(this.minalign, 4 + idBytes.length);
    for (let i = idBytes.length - 1; i >= 0; i--) {
      this.writeInt8(idBytes[i]);
    }
    this.writeUint32(this.offset() - rootTableOffset + 4);
    return this.buf.slice(this.space);
  }
}

/**
 * Encode a canonical SDS $DTT FlatBuffer with inline payload bytes.
 */
export function encodeDttFlatBuffer({
  tilesetId,
  tilesetName = null,
  tilingScheme = DttTilingScheme.GEOGRAPHIC_WGS84,
  level = 0,
  x = 0,
  y = 0,
  rowOriginNorth = false,
  westDeg = 0,
  southDeg = 0,
  eastDeg = 0,
  northDeg = 0,
  minHeightM = 0,
  maxHeightM = 0,
  payloadFormat = DttPayloadFormat.QUANTIZED_MESH,
  payloadFormatVersion = '1.0',
  payloadBytes,
  contentEncoding = 'gzip',
  mediaType = 'application/vnd.quantized-mesh;extensions=octvertexnormals',
  gridWidth = 0,
  gridHeight = 0,
}) {
  const b = new MiniFbBuilder(Math.max(4096, (payloadBytes?.length ?? 0) * 2 + 512));
  const payloadVec = b.createByteVector(payloadBytes);
  const encOff = b.createString(contentEncoding);
  const mediaOff = b.createString(mediaType);
  const digestOff = payloadBytes ? b.createString(sha256Hex(payloadBytes)) : 0;

  b.startObject(6);
  b.addFieldOffset(1, payloadVec);
  if (payloadBytes) b.addFieldBigUint64(2, BigInt(payloadBytes.length));
  b.addFieldOffset(3, digestOff);
  b.addFieldOffset(4, encOff);
  b.addFieldOffset(5, mediaOff);
  const payloadRefOff = b.endObject();

  const idOff = b.createString(tilesetId);
  const nameOff = b.createString(tilesetName);
  const verOff = b.createString(payloadFormatVersion);

  b.startObject(18);
  b.addFieldOffset(0, idOff);
  b.addFieldOffset(1, nameOff);
  b.addFieldInt8(2, tilingScheme, 0);
  b.addFieldUint32(3, level, 0);
  b.addFieldUint32(4, x, 0);
  b.addFieldUint32(5, y, 0);
  b.addFieldInt8(6, rowOriginNorth ? 1 : 0, 0);
  b.addFieldFloat64(7, westDeg, 0);
  b.addFieldFloat64(8, southDeg, 0);
  b.addFieldFloat64(9, eastDeg, 0);
  b.addFieldFloat64(10, northDeg, 0);
  b.addFieldFloat64(11, minHeightM, 0);
  b.addFieldFloat64(12, maxHeightM, 0);
  b.addFieldInt8(13, payloadFormat, 0);
  b.addFieldOffset(14, verOff);
  b.addFieldOffset(15, payloadRefOff);
  b.addFieldUint32(16, gridWidth, 0);
  b.addFieldUint32(17, gridHeight, 0);
  const rootOff = b.endObject();
  return b.finish(rootOff, '$DTT');
}

// ---------------------------------------------------------------------------
// node:sqlite Terrain Tile Store
// ---------------------------------------------------------------------------

export class TerrainSqliteStore {
  constructor(dbPath) {
    this.dbPath = dbPath;
    if (dbPath !== ':memory:') {
      fs.mkdirSync(path.dirname(dbPath), { recursive: true });
    }
    this.db = new DatabaseSync(dbPath);
    this.db.exec(`
      CREATE TABLE IF NOT EXISTS metadata (
        name TEXT PRIMARY KEY,
        value TEXT NOT NULL
      );
      CREATE TABLE IF NOT EXISTS tiles (
        z INTEGER NOT NULL,
        x INTEGER NOT NULL,
        y INTEGER NOT NULL,
        data BLOB NOT NULL,
        gzipped INTEGER NOT NULL DEFAULT 1,
        has_normals INTEGER NOT NULL DEFAULT 1,
        etag TEXT NOT NULL,
        min_height REAL,
        max_height REAL,
        PRIMARY KEY (z, x, y)
      );
    `);
    this._stmtPutMeta = this.db.prepare(
      'INSERT INTO metadata (name, value) VALUES (?, ?) ON CONFLICT(name) DO UPDATE SET value = excluded.value',
    );
    this._stmtGetMeta = this.db.prepare('SELECT name, value FROM metadata');
    this._stmtPutTile = this.db.prepare(`
      INSERT INTO tiles (z, x, y, data, gzipped, has_normals, etag, min_height, max_height)
      VALUES (?, ?, ?, ?, 1, ?, ?, ?, ?)
      ON CONFLICT(z, x, y) DO UPDATE SET
        data = excluded.data,
        gzipped = 1,
        has_normals = excluded.has_normals,
        etag = excluded.etag,
        min_height = excluded.min_height,
        max_height = excluded.max_height
    `);
    this._stmtGetTile = this.db.prepare(
      'SELECT data, has_normals, etag, min_height, max_height FROM tiles WHERE z = ? AND x = ? AND y = ?',
    );
    this._stmtTileCoords = this.db.prepare(
      'SELECT z, x, y, etag, has_normals FROM tiles ORDER BY z ASC, x ASC, y ASC',
    );
  }

  setMetadata(key, value) {
    this._stmtPutMeta.run(String(key), String(value));
  }

  getAllMetadata() {
    const out = {};
    for (const row of this._stmtGetMeta.all()) {
      out[row.name] = row.value;
    }
    return out;
  }

  putTile(z, x, y, rawOrGzippedBytes, { hasNormals = true, minHeight = null, maxHeight = null } = {}) {
    const input = rawOrGzippedBytes instanceof Uint8Array ? rawOrGzippedBytes : new Uint8Array(rawOrGzippedBytes);
    const gz = isGzipped(input) ? Buffer.from(input) : zlib.gzipSync(input, { level: 6 });
    const etag = makeEtag(gz);
    this._stmtPutTile.run(z, x, y, gz, hasNormals ? 1 : 0, etag, minHeight, maxHeight);
    return { z, x, y, etag, byteLength: gz.byteLength, hasNormals };
  }

  getTile(z, x, y) {
    const row = this._stmtGetTile.get(z, x, y);
    if (!row) return null;
    const bytes = row.data instanceof Uint8Array ? row.data : new Uint8Array(row.data);
    return {
      gzippedBytes: bytes,
      hasNormals: Boolean(row.has_normals),
      etag: row.etag,
      minHeight: row.min_height,
      maxHeight: row.max_height,
    };
  }

  listTiles() {
    return this._stmtTileCoords.all();
  }

  close() {
    if (this.db) {
      this.db.close();
      this.db = null;
    }
  }
}

// ---------------------------------------------------------------------------
// Terrain Dataset (SQLite or Directory Tree)
// ---------------------------------------------------------------------------

function buildAvailabilityFromCoords(tiles) {
  if (!tiles.length) {
    return { available: [], minzoom: 0, maxzoom: 0, bounds: [-180, -90, 180, 90] };
  }
  let minzoom = Infinity;
  let maxzoom = -Infinity;
  let west = Infinity, south = Infinity, east = -Infinity, north = -Infinity;
  const byLevel = new Map();

  for (const t of tiles) {
    if (t.z < minzoom) minzoom = t.z;
    if (t.z > maxzoom) maxzoom = t.z;
    let range = byLevel.get(t.z);
    if (!range) {
      range = { startX: t.x, startY: t.y, endX: t.x, endY: t.y };
      byLevel.set(t.z, range);
    } else {
      if (t.x < range.startX) range.startX = t.x;
      if (t.x > range.endX) range.endX = t.x;
      if (t.y < range.startY) range.startY = t.y;
      if (t.y > range.endY) range.endY = t.y;
    }
    const b = tileBoundsEpsg4326Tms(t.z, t.x, t.y);
    if (b.westDeg < west) west = b.westDeg;
    if (b.southDeg < south) south = b.southDeg;
    if (b.eastDeg > east) east = b.eastDeg;
    if (b.northDeg > north) north = b.northDeg;
  }

  const available = [];
  for (let z = 0; z <= maxzoom; z++) {
    const r = byLevel.get(z);
    available.push(r ? [r] : []);
  }
  return {
    available,
    minzoom,
    maxzoom,
    bounds: [west, south, east, north],
  };
}

export class TerrainDataset {
  constructor({
    id,
    name = id,
    description = '',
    attribution = '',
    version = '1.0.0',
    visibility = 'public',
    tenantId = null,
    sqlitePath = null,
    rootDir = null,
    bounds = null,
    extensions = ['octvertexnormals'],
  }) {
    if (!id || !/^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$/.test(id)) {
      throw new Error(`Invalid terrain dataset id: "${id}"`);
    }
    this.id = id;
    this.kind = 'terrain';
    this.name = name;
    this.description = description;
    this.attribution = attribution;
    this.version = version;
    this.tenantId = tenantId;
    this.visibility = tenantId && visibility !== 'public' ? 'private' : visibility;
    this.rootDir = rootDir ? fs.realpathSync(rootDir) : null;
    this.store = sqlitePath ? new TerrainSqliteStore(sqlitePath) : null;
    this.configuredBounds = bounds;
    this.extensions = Array.isArray(extensions) ? [...extensions] : ['octvertexnormals'];

    if (this.store) {
      this.store.setMetadata('id', this.id);
      this.store.setMetadata('name', this.name);
      this.store.setMetadata('format', 'quantized-mesh-1.0');
      this.store.setMetadata('projection', 'EPSG:4326');
      this.store.setMetadata('scheme', 'tms');
    }
  }

  putQuantizedMeshTile(z, x, y, rawOrGzippedBytes, meta = {}) {
    if (!this.store) {
      throw new Error(`Terrain dataset "${this.id}" is read-only directory backed`);
    }
    return this.store.putTile(z, x, y, rawOrGzippedBytes, meta);
  }

  /**
   * Build a Quantized-Mesh 1.0 tile from an elevation grid and store it in SQLite.
   */
  buildAndStoreTileFromGrid(params) {
    const built = buildQuantizedMeshFromElevationGrid(params);
    const stored = this.putQuantizedMeshTile(params.z, params.x, params.y, built.bytes, {
      hasNormals: built.hasNormals,
      minHeight: built.minimumHeight,
      maxHeight: built.maximumHeight,
    });
    return { ...built, ...stored };
  }

  /**
   * Ingest a canonical SDS $DTT FlatBuffer terrain tile (QUANTIZED_MESH, HEIGHTMAP_FLOAT32, or HEIGHTMAP_UINT16).
   */
  ingestDttFlatBuffer(dttBytes) {
    const dtt = decodeDttFlatBuffer(dttBytes);
    if (!dtt.payload || !dtt.payload.bytes || dtt.payload.bytes.length === 0) {
      throw new Error('$DTT record has no inline payload bytes');
    }
    const z = dtt.level;
    const x = dtt.x;
    const numY = 2 ** z;
    const yTms = dtt.rowOriginNorth ? numY - 1 - dtt.y : dtt.y;

    if (dtt.payloadFormat === DttPayloadFormat.QUANTIZED_MESH) {
      const rawBytes = isGzipped(dtt.payload.bytes)
        ? zlib.gunzipSync(dtt.payload.bytes)
        : dtt.payload.bytes;
      const decoded = decodeQuantizedMesh(rawBytes);
      const hasNormals = Boolean(decoded.extensions[QuantizedMeshExtensionIds.OCT_VERTEX_NORMALS]);
      return this.putQuantizedMeshTile(z, x, yTms, dtt.payload.bytes, {
        hasNormals,
        minHeight: decoded.minimumHeight,
        maxHeight: decoded.maximumHeight,
      });
    }

    if (dtt.payloadFormat === DttPayloadFormat.HEIGHTMAP_FLOAT32) {
      const cols = dtt.gridWidth;
      const rows = dtt.gridHeight;
      const buf = isGzipped(dtt.payload.bytes)
        ? zlib.gunzipSync(dtt.payload.bytes)
        : dtt.payload.bytes;
      const view = new DataView(buf.buffer, buf.byteOffset, buf.byteLength);
      const heights = new Float32Array(rows * cols);
      for (let i = 0; i < heights.length; i++) {
        heights[i] = view.getFloat32(i * 4, true);
      }
      return this.buildAndStoreTileFromGrid({
        z,
        x,
        y: yTms,
        rows,
        cols,
        heights,
        rowOriginNorth: true,
        includeNormals: true,
      });
    }

    if (dtt.payloadFormat === DttPayloadFormat.HEIGHTMAP_UINT16) {
      const cols = dtt.gridWidth;
      const rows = dtt.gridHeight;
      const buf = isGzipped(dtt.payload.bytes)
        ? zlib.gunzipSync(dtt.payload.bytes)
        : dtt.payload.bytes;
      const view = new DataView(buf.buffer, buf.byteOffset, buf.byteLength);
      const heights = new Float64Array(rows * cols);
      const span = dtt.maxHeightM - dtt.minHeightM;
      for (let i = 0; i < heights.length; i++) {
        heights[i] = dtt.minHeightM + (view.getUint16(i * 2, true) / 65535.0) * span;
      }
      return this.buildAndStoreTileFromGrid({
        z,
        x,
        y: yTms,
        rows,
        cols,
        heights,
        rowOriginNorth: true,
        includeNormals: true,
      });
    }

    throw new Error(`Unsupported $DTT PAYLOAD_FORMAT=${dtt.payloadFormat}`);
  }

  _scanDirTiles() {
    const tiles = [];
    if (!this.rootDir || !fs.existsSync(this.rootDir)) return tiles;
    for (const zEntry of fs.readdirSync(this.rootDir, { withFileTypes: true })) {
      if (!zEntry.isDirectory() || !/^\d+$/.test(zEntry.name)) continue;
      const z = Number(zEntry.name);
      const zDir = path.join(this.rootDir, zEntry.name);
      for (const xEntry of fs.readdirSync(zDir, { withFileTypes: true })) {
        if (!xEntry.isDirectory() || !/^\d+$/.test(xEntry.name)) continue;
        const x = Number(xEntry.name);
        const xDir = path.join(zDir, xEntry.name);
        for (const yEntry of fs.readdirSync(xDir, { withFileTypes: true })) {
          const m = yEntry.name.match(/^(\d+)\.terrain$/);
          if (!m || !yEntry.isFile()) continue;
          const y = Number(m[1]);
          const filePath = path.join(xDir, yEntry.name);
          const data = fs.readFileSync(filePath);
          const gz = isGzipped(data) ? data : zlib.gzipSync(data, { level: 6 });
          tiles.push({ z, x, y, etag: makeEtag(gz), has_normals: 1 });
        }
      }
    }
    tiles.sort((a, b) => a.z - b.z || a.x - b.x || a.y - b.y);
    return tiles;
  }

  getTile(z, x, y) {
    if (this.store) {
      const tile = this.store.getTile(z, x, y);
      if (!tile) return null;
      return {
        ...tile,
        contentType: tile.hasNormals
          ? 'application/vnd.quantized-mesh;extensions=octvertexnormals'
          : 'application/vnd.quantized-mesh',
      };
    }
    if (this.rootDir) {
      const candidate = path.resolve(this.rootDir, String(z), String(x), `${y}.terrain`);
      if (!candidate.startsWith(this.rootDir + path.sep) || !fs.existsSync(candidate)) {
        return null;
      }
      const real = fs.realpathSync(candidate);
      if (!real.startsWith(this.rootDir + path.sep)) return null;
      const raw = fs.readFileSync(real);
      const gz = isGzipped(raw) ? raw : zlib.gzipSync(raw, { level: 6 });
      const uncompressed = isGzipped(raw) ? zlib.gunzipSync(raw) : raw;
      const decoded = decodeQuantizedMesh(uncompressed);
      const hasNormals = Boolean(decoded.extensions[QuantizedMeshExtensionIds.OCT_VERTEX_NORMALS]);
      return {
        gzippedBytes: gz,
        hasNormals,
        etag: makeEtag(gz),
        contentType: hasNormals
          ? 'application/vnd.quantized-mesh;extensions=octvertexnormals'
          : 'application/vnd.quantized-mesh',
      };
    }
    return null;
  }

  getLayerJson() {
    const tiles = this.store ? this.store.listTiles() : this._scanDirTiles();
    const { available, minzoom, maxzoom, bounds } = buildAvailabilityFromCoords(tiles);
    const anyNormals = tiles.length === 0
      ? this.extensions.includes('octvertexnormals')
      : tiles.some((t) => Boolean(t.has_normals));
    const extensions = anyNormals ? ['octvertexnormals'] : [];
    return {
      tilejson: '2.1.0',
      name: this.name,
      description: this.description,
      version: this.version,
      format: 'quantized-mesh-1.0',
      attribution: this.attribution,
      projection: 'EPSG:4326',
      scheme: 'tms',
      bounds: this.configuredBounds ?? bounds,
      tiles: ['{z}/{x}/{y}.terrain'],
      minzoom,
      maxzoom,
      extensions,
      available,
    };
  }

  computeManifestDigest() {
    const tiles = this.store ? this.store.listTiles() : this._scanDirTiles();
    const layer = this.getLayerJson();
    const hasher = crypto.createHash('sha256');
    hasher.update(`terrain:${this.id}:${this.version}:${layer.projection}:${layer.scheme}\n`);
    for (const t of tiles) {
      hasher.update(`${t.z}/${t.x}/${t.y}:${t.etag}\n`);
    }
    return hasher.digest('hex');
  }

  getCatalogEntry() {
    const layer = this.getLayerJson();
    const tiles = this.store ? this.store.listTiles() : this._scanDirTiles();
    return {
      id: this.id,
      kind: 'terrain',
      name: this.name,
      description: this.description,
      visibility: this.visibility,
      tenantId: this.tenantId,
      format: 'quantized-mesh-1.0',
      projection: layer.projection,
      scheme: layer.scheme,
      extensions: layer.extensions,
      bounds: layer.bounds,
      minzoom: layer.minzoom,
      maxzoom: layer.maxzoom,
      tileCount: tiles.length,
      manifestSha256: this.computeManifestDigest(),
      endpoints: {
        layerJson: `/api/v1/terrain/${this.id}/layer.json`,
        tileTemplate: `/api/v1/terrain/${this.id}/{z}/{x}/{y}.terrain`,
      },
    };
  }

  close() {
    if (this.store) {
      this.store.close();
    }
  }
}
