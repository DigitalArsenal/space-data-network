/**
 * OGC 3D Tiles 1.0 & 1.1 Hosting, Validation, and Binary Packaging Service.
 *
 * Supports:
 *   - 3D Tiles 1.0: tileset.json, .b3dm, .pnts, .i3dm, .cmpt
 *   - 3D Tiles 1.1: tileset.json, .glb / .gltf (glTF 2.0), .subtree (implicit tiling binary)
 *   - Strict tileset.json schema validation (asset.version 1.0/1.1, geometricError >= 0, boundingVolume)
 *   - Strict path traversal & symlink escape defense
 *   - HTTP Range (206 Partial Content / 416 Range Not Satisfiable) & HEAD support
 *   - Binary helpers: packB3dm, unpackB3dm, buildMinimalGlb, buildImplicitSubtree, parseImplicitSubtree
 */

import crypto from 'node:crypto';
import fs from 'node:fs';
import path from 'node:path';

const textEncoder = new TextEncoder();
const textDecoder = new TextDecoder();
const RAD_TO_DEG = 180.0 / Math.PI;

export const GLTF_MAGIC = 0x46546c67; // "glTF" little-endian
export const GLTF_CHUNK_JSON = 0x4e4f534a; // "JSON" little-endian
export const GLTF_CHUNK_BIN = 0x004e4942; // "BIN\0" little-endian

const ASSET_MIME = Object.freeze({
  '.json': 'application/json; charset=utf-8',
  '.b3dm': 'application/octet-stream',
  '.pnts': 'application/octet-stream',
  '.i3dm': 'application/octet-stream',
  '.cmpt': 'application/octet-stream',
  '.subtree': 'application/octet-stream',
  '.glb': 'model/gltf-binary',
  '.gltf': 'model/gltf+json',
  '.bin': 'application/octet-stream',
  '.ktx2': 'image/ktx2',
  '.png': 'image/png',
  '.jpg': 'image/jpeg',
  '.jpeg': 'image/jpeg',
  '.webp': 'image/webp',
});

function sha256Hex(bytes) {
  return crypto.createHash('sha256').update(bytes).digest('hex');
}

function padBytes(bytes, alignment, padByte, baseOffset = 0) {
  const rem = (baseOffset + bytes.length) % alignment;
  if (rem === 0) return bytes;
  const padLen = alignment - rem;
  const out = new Uint8Array(bytes.length + padLen);
  out.set(bytes, 0);
  out.fill(padByte, bytes.length);
  return out;
}

// ---------------------------------------------------------------------------
// 1. OGC 3D Tiles 1.0 / 1.1 tileset.json Validation
// ---------------------------------------------------------------------------

function isFiniteNumberArray(arr, expectedLen) {
  return Array.isArray(arr) && arr.length === expectedLen && arr.every((v) => typeof v === 'number' && Number.isFinite(v));
}

/**
 * Validate a 3D Tiles 1.0 or 1.1 tileset.json object.
 */
export function validateTilesetJson(doc) {
  const errors = [];
  if (!doc || typeof doc !== 'object' || Array.isArray(doc)) {
    return { valid: false, version: null, bounds: null, errors: ['tileset.json must be a JSON object'] };
  }

  const version = doc.asset?.version;
  if (version !== '1.0' && version !== '1.1') {
    errors.push(`asset.version must be "1.0" or "1.1" (got ${JSON.stringify(version)})`);
  }

  if (typeof doc.geometricError !== 'number' || !Number.isFinite(doc.geometricError) || doc.geometricError < 0) {
    errors.push(`geometricError must be a finite number >= 0 (got ${JSON.stringify(doc.geometricError)})`);
  }

  let bounds = null;
  if (!doc.root || typeof doc.root !== 'object' || Array.isArray(doc.root)) {
    errors.push('root tile object is required');
  } else {
    if (
      typeof doc.root.geometricError !== 'number' ||
      !Number.isFinite(doc.root.geometricError) ||
      doc.root.geometricError < 0
    ) {
      errors.push('root.geometricError must be a finite number >= 0');
    }

    const bv = doc.root.boundingVolume;
    if (!bv || typeof bv !== 'object' || Array.isArray(bv)) {
      errors.push('root.boundingVolume is required');
    } else {
      const hasBox = bv.box !== undefined;
      const hasRegion = bv.region !== undefined;
      const hasSphere = bv.sphere !== undefined;
      if (!hasBox && !hasRegion && !hasSphere) {
        errors.push('root.boundingVolume must specify box, region, or sphere');
      }
      if (hasBox && !isFiniteNumberArray(bv.box, 12)) {
        errors.push('root.boundingVolume.box must be an array of 12 finite numbers');
      }
      if (hasRegion) {
        if (!isFiniteNumberArray(bv.region, 6)) {
          errors.push('root.boundingVolume.region must be an array of 6 finite numbers');
        } else {
          const [west, south, east, north, minH, maxH] = bv.region;
          if (west > east || south > north || minH > maxH) {
            errors.push('root.boundingVolume.region has inverted bounds');
          } else {
            bounds = [west * RAD_TO_DEG, south * RAD_TO_DEG, east * RAD_TO_DEG, north * RAD_TO_DEG];
          }
        }
      }
      if (hasSphere) {
        if (!isFiniteNumberArray(bv.sphere, 4) || bv.sphere[3] < 0) {
          errors.push('root.boundingVolume.sphere must be [x, y, z, radius >= 0]');
        }
      }
    }
  }

  return {
    valid: errors.length === 0,
    version: version ?? null,
    bounds,
    errors,
  };
}

// ---------------------------------------------------------------------------
// 2. Binary Builders & Parsers (glTF 2.0 .glb, B3DM 1.0, Implicit .subtree 1.1)
// ---------------------------------------------------------------------------

/**
 * Build a minimal, spec-compliant Khronos glTF 2.0 binary (.glb) containing
 * an indexed triangle mesh (default: unit triangle).
 */
export function buildMinimalGlb({
  positions = [0, 0, 0, 1, 0, 0, 0, 1, 0],
  indices = [0, 1, 2],
  name = 'sdn-tile-mesh',
} = {}) {
  const posArr = positions instanceof Float32Array ? positions : new Float32Array(positions);
  if (posArr.length === 0 || posArr.length % 3 !== 0) {
    throw new RangeError('positions must be a non-empty multiple of 3 floats');
  }
  const idxArr = indices instanceof Uint16Array ? indices : new Uint16Array(indices);
  if (idxArr.length === 0 || idxArr.length % 3 !== 0) {
    throw new RangeError('indices must be a non-empty multiple of 3 uint16 indices');
  }

  const vertexCount = posArr.length / 3;
  const minPos = [Infinity, Infinity, Infinity];
  const maxPos = [-Infinity, -Infinity, -Infinity];
  for (let i = 0; i < vertexCount; i++) {
    for (let c = 0; c < 3; c++) {
      const v = posArr[i * 3 + c];
      if (v < minPos[c]) minPos[c] = v;
      if (v > maxPos[c]) maxPos[c] = v;
    }
  }

  const posBytes = new Uint8Array(posArr.byteLength);
  const posView = new DataView(posBytes.buffer);
  for (let i = 0; i < posArr.length; i++) {
    posView.setFloat32(i * 4, posArr[i], true);
  }
  const idxBytes = new Uint8Array(idxArr.byteLength);
  const idxView = new DataView(idxBytes.buffer);
  for (let i = 0; i < idxArr.length; i++) {
    idxView.setUint16(i * 2, idxArr[i], true);
  }

  const rawBin = new Uint8Array(posBytes.byteLength + idxBytes.byteLength);
  rawBin.set(posBytes, 0);
  rawBin.set(idxBytes, posBytes.byteLength);
  const paddedBin = padBytes(rawBin, 4, 0x00);

  const gltfJson = {
    asset: { version: '2.0', generator: 'sdn-geospatial-server' },
    scene: 0,
    scenes: [{ nodes: [0] }],
    nodes: [{ name, mesh: 0 }],
    meshes: [
      {
        name,
        primitives: [
          {
            attributes: { POSITION: 0 },
            indices: 1,
            mode: 4,
          },
        ],
      },
    ],
    buffers: [{ byteLength: rawBin.byteLength }],
    bufferViews: [
      { buffer: 0, byteOffset: 0, byteLength: posBytes.byteLength, target: 34962 },
      { buffer: 0, byteOffset: posBytes.byteLength, byteLength: idxBytes.byteLength, target: 34963 },
    ],
    accessors: [
      {
        bufferView: 0,
        componentType: 5126,
        count: vertexCount,
        type: 'VEC3',
        min: minPos,
        max: maxPos,
      },
      {
        bufferView: 1,
        componentType: 5123,
        count: idxArr.length,
        type: 'SCALAR',
        min: [0],
        max: [vertexCount - 1],
      },
    ],
  };

  const jsonBytes = padBytes(textEncoder.encode(JSON.stringify(gltfJson)), 4, 0x20);
  const totalByteLength = 12 + 8 + jsonBytes.byteLength + 8 + paddedBin.byteLength;
  const out = new Uint8Array(totalByteLength);
  const view = new DataView(out.buffer);
  let offset = 0;

  // 12-byte GLB header
  view.setUint32(offset, GLTF_MAGIC, true); offset += 4;
  view.setUint32(offset, 2, true); offset += 4;
  view.setUint32(offset, totalByteLength, true); offset += 4;

  // JSON chunk
  view.setUint32(offset, jsonBytes.byteLength, true); offset += 4;
  view.setUint32(offset, GLTF_CHUNK_JSON, true); offset += 4;
  out.set(jsonBytes, offset); offset += jsonBytes.byteLength;

  // BIN chunk
  view.setUint32(offset, paddedBin.byteLength, true); offset += 4;
  view.setUint32(offset, GLTF_CHUNK_BIN, true); offset += 4;
  out.set(paddedBin, offset);

  return out;
}

/**
 * Pack an OGC 3D Tiles 1.0 Batched 3D Model (.b3dm) container with exact
 * 28-byte header, 8-byte aligned feature/batch tables, and embedded glTF 2.0 binary.
 */
export function packB3dm({
  glbBytes,
  featureTableJson = { BATCH_LENGTH: 0 },
  featureTableBinary = null,
  batchTableJson = null,
  batchTableBinary = null,
}) {
  if (!(glbBytes instanceof Uint8Array) || glbBytes.byteLength < 12) {
    throw new Error('packB3dm requires valid glbBytes (Uint8Array >= 12 bytes)');
  }
  const glbMagic = new DataView(glbBytes.buffer, glbBytes.byteOffset, 4).getUint32(0, true);
  if (glbMagic !== GLTF_MAGIC) {
    throw new Error(`Embedded GLB has invalid magic 0x${glbMagic.toString(16)} (expected 0x46546c67)`);
  }

  const headerBytes = 28;
  const ftJsonRaw = textEncoder.encode(
    typeof featureTableJson === 'string' ? featureTableJson : JSON.stringify(featureTableJson ?? { BATCH_LENGTH: 0 }),
  );
  // Header is 28 bytes (4 mod 8); pad featureTableJSON with 0x20 so (28 + len) % 8 === 0.
  const ftJsonPadded = padBytes(ftJsonRaw, 8, 0x20, headerBytes);

  const ftBinRaw = featureTableBinary
    ? (featureTableBinary instanceof Uint8Array ? featureTableBinary : new Uint8Array(featureTableBinary))
    : new Uint8Array(0);
  const ftBinPadded = padBytes(ftBinRaw, 8, 0x00);

  const btJsonRaw = batchTableJson
    ? textEncoder.encode(typeof batchTableJson === 'string' ? batchTableJson : JSON.stringify(batchTableJson))
    : new Uint8Array(0);
  const btJsonPadded = btJsonRaw.byteLength > 0 ? padBytes(btJsonRaw, 8, 0x20) : btJsonRaw;

  const btBinRaw = batchTableBinary
    ? (batchTableBinary instanceof Uint8Array ? batchTableBinary : new Uint8Array(batchTableBinary))
    : new Uint8Array(0);
  const btBinPadded = btBinRaw.byteLength > 0 ? padBytes(btBinRaw, 8, 0x00) : btBinRaw;

  const totalByteLength =
    headerBytes +
    ftJsonPadded.byteLength +
    ftBinPadded.byteLength +
    btJsonPadded.byteLength +
    btBinPadded.byteLength +
    glbBytes.byteLength;

  const out = new Uint8Array(totalByteLength);
  const view = new DataView(out.buffer);
  out.set(textEncoder.encode('b3dm'), 0);
  view.setUint32(4, 1, true);
  view.setUint32(8, totalByteLength, true);
  view.setUint32(12, ftJsonPadded.byteLength, true);
  view.setUint32(16, ftBinPadded.byteLength, true);
  view.setUint32(20, btJsonPadded.byteLength, true);
  view.setUint32(24, btBinPadded.byteLength, true);

  let offset = headerBytes;
  out.set(ftJsonPadded, offset); offset += ftJsonPadded.byteLength;
  out.set(ftBinPadded, offset); offset += ftBinPadded.byteLength;
  out.set(btJsonPadded, offset); offset += btJsonPadded.byteLength;
  out.set(btBinPadded, offset); offset += btBinPadded.byteLength;
  out.set(glbBytes, offset);

  return out;
}

/**
 * Parse and validate an OGC 3D Tiles 1.0 B3DM binary tile.
 */
export function unpackB3dm(input) {
  const bytes = input instanceof Uint8Array ? input : new Uint8Array(input);
  if (bytes.byteLength < 28) {
    throw new Error(`B3DM buffer too short (${bytes.byteLength} bytes)`);
  }
  const magic = textDecoder.decode(bytes.subarray(0, 4));
  if (magic !== 'b3dm') {
    throw new Error(`Invalid B3DM magic "${magic}"`);
  }
  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  const version = view.getUint32(4, true);
  const byteLength = view.getUint32(8, true);
  const ftJsonLen = view.getUint32(12, true);
  const ftBinLen = view.getUint32(16, true);
  const btJsonLen = view.getUint32(20, true);
  const btBinLen = view.getUint32(24, true);

  if (version !== 1) {
    throw new Error(`Unsupported B3DM version ${version}`);
  }
  if (byteLength > bytes.byteLength) {
    throw new Error(`B3DM byteLength ${byteLength} exceeds buffer length ${bytes.byteLength}`);
  }

  let offset = 28;
  const featureTableJson = ftJsonLen > 0
    ? JSON.parse(textDecoder.decode(bytes.subarray(offset, offset + ftJsonLen)).trim())
    : {};
  offset += ftJsonLen;
  const featureTableBinary = bytes.slice(offset, offset + ftBinLen);
  offset += ftBinLen;
  const batchTableJson = btJsonLen > 0
    ? JSON.parse(textDecoder.decode(bytes.subarray(offset, offset + btJsonLen)).trim())
    : null;
  offset += btJsonLen;
  const batchTableBinary = bytes.slice(offset, offset + btBinLen);
  offset += btBinLen;

  const glbBytes = bytes.slice(offset, byteLength);
  const glbMagic = glbBytes.byteLength >= 4
    ? new DataView(glbBytes.buffer, glbBytes.byteOffset, 4).getUint32(0, true)
    : 0;

  return {
    magic,
    version,
    byteLength,
    featureTableJson,
    featureTableBinary,
    batchTableJson,
    batchTableBinary,
    glbBytes,
    glbMagic,
  };
}

/**
 * Build an OGC 3D Tiles 1.1 Implicit Tiling binary `.subtree` file.
 * 24-byte header: magic "subt", uint32 version = 1, uint64 jsonByteLength, uint64 binaryByteLength.
 */
export function buildImplicitSubtree({
  tileAvailabilityBits = new Uint8Array([0x01]),
  contentAvailabilityBits = new Uint8Array([0x01]),
  childSubtreeAvailabilityConstant = 0,
  availableCount = 1,
} = {}) {
  const tileBits = tileAvailabilityBits instanceof Uint8Array
    ? tileAvailabilityBits
    : new Uint8Array(tileAvailabilityBits);
  const contentBits = contentAvailabilityBits instanceof Uint8Array
    ? contentAvailabilityBits
    : new Uint8Array(contentAvailabilityBits);

  const bv0Offset = 0;
  const bv0Len = tileBits.byteLength;
  const bv1Offset = Math.ceil(bv0Len / 8) * 8;
  const bv1Len = contentBits.byteLength;
  const rawBinLen = bv1Offset + bv1Len;
  const binLenPadded = Math.ceil(rawBinLen / 8) * 8;
  const binBuf = new Uint8Array(binLenPadded);
  binBuf.set(tileBits, bv0Offset);
  binBuf.set(contentBits, bv1Offset);

  const subtreeJson = {
    buffers: [{ byteLength: binLenPadded }],
    bufferViews: [
      { buffer: 0, byteOffset: bv0Offset, byteLength: bv0Len },
      { buffer: 0, byteOffset: bv1Offset, byteLength: bv1Len },
    ],
    tileAvailability: { bitstream: 0, availableCount },
    contentAvailability: [{ bitstream: 1, availableCount }],
    childSubtreeAvailability: { constant: childSubtreeAvailabilityConstant },
  };

  const jsonBytes = padBytes(textEncoder.encode(JSON.stringify(subtreeJson)), 8, 0x20);
  const out = new Uint8Array(24 + jsonBytes.byteLength + binBuf.byteLength);
  const view = new DataView(out.buffer);
  out.set(textEncoder.encode('subt'), 0);
  view.setUint32(4, 1, true);
  view.setBigUint64(8, BigInt(jsonBytes.byteLength), true);
  view.setBigUint64(16, BigInt(binBuf.byteLength), true);
  out.set(jsonBytes, 24);
  out.set(binBuf, 24 + jsonBytes.byteLength);
  return out;
}

/**
 * Parse an OGC 3D Tiles 1.1 binary `.subtree` file.
 */
export function parseImplicitSubtree(input) {
  const bytes = input instanceof Uint8Array ? input : new Uint8Array(input);
  if (bytes.byteLength < 24) {
    throw new Error(`Subtree buffer too short (${bytes.byteLength} bytes)`);
  }
  const magic = textDecoder.decode(bytes.subarray(0, 4));
  if (magic !== 'subt') {
    throw new Error(`Invalid subtree magic "${magic}"`);
  }
  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  const version = view.getUint32(4, true);
  const jsonByteLength = Number(view.getBigUint64(8, true));
  const binaryByteLength = Number(view.getBigUint64(16, true));
  if (24 + jsonByteLength + binaryByteLength > bytes.byteLength) {
    throw new Error('Subtree payload truncated');
  }
  const json = JSON.parse(textDecoder.decode(bytes.subarray(24, 24 + jsonByteLength)).trim());
  const binary = bytes.slice(24 + jsonByteLength, 24 + jsonByteLength + binaryByteLength);
  return { magic, version, jsonByteLength, binaryByteLength, json, binary };
}

// ---------------------------------------------------------------------------
// 3. Path Security & HTTP Range Parsing
// ---------------------------------------------------------------------------

/**
 * Sanitize a raw relative asset path under a 3D Tiles dataset root.
 * Rejects path traversal (`..`, encoded `%2e%2e`), backslashes, null bytes,
 * and symlink escapes outside `canonicalRoot`.
 */
export function resolveSafeAssetPath(canonicalRoot, rawRelPath) {
  if (typeof rawRelPath !== 'string' || rawRelPath.length === 0) {
    return { ok: false, status: 400, error: 'Empty asset path' };
  }
  if (/[\0\\]/.test(rawRelPath) || /%00|%5c/i.test(rawRelPath)) {
    return { ok: false, status: 400, error: 'Invalid characters in asset path' };
  }

  // Check raw segments BEFORE decoding and decoded segments AFTER decoding.
  const rawSegments = rawRelPath.split('/');
  for (const seg of rawSegments) {
    if (!seg || seg === '.' || seg === '..') {
      return { ok: false, status: 403, error: 'Path traversal rejected' };
    }
    if (/%2e/i.test(seg) || /%2f/i.test(seg)) {
      let decodedSeg;
      try {
        decodedSeg = decodeURIComponent(seg);
      } catch {
        return { ok: false, status: 400, error: 'Malformed percent-encoding' };
      }
      if (decodedSeg.includes('..') || decodedSeg.includes('/') || decodedSeg.includes('\\') || decodedSeg.includes('\0')) {
        return { ok: false, status: 403, error: 'Encoded path traversal rejected' };
      }
    }
  }

  let decoded;
  try {
    decoded = decodeURIComponent(rawRelPath);
  } catch {
    return { ok: false, status: 400, error: 'Malformed percent-encoding' };
  }
  if (/[\0\\]/.test(decoded)) {
    return { ok: false, status: 400, error: 'Invalid characters in decoded path' };
  }
  const decodedSegments = decoded.split('/');
  for (const seg of decodedSegments) {
    if (!seg || seg === '.' || seg === '..') {
      return { ok: false, status: 403, error: 'Path traversal rejected' };
    }
  }

  const candidate = path.resolve(canonicalRoot, ...decodedSegments);
  if (candidate !== canonicalRoot && !candidate.startsWith(canonicalRoot + path.sep)) {
    return { ok: false, status: 403, error: 'Path escapes dataset root' };
  }

  if (!fs.existsSync(candidate)) {
    return { ok: false, status: 404, error: 'Asset not found' };
  }

  const realTarget = fs.realpathSync(candidate);
  if (!realTarget.startsWith(canonicalRoot + path.sep)) {
    return { ok: false, status: 403, error: 'Symlink target escapes dataset root' };
  }

  const stat = fs.statSync(realTarget);
  if (!stat.isFile()) {
    return { ok: false, status: 404, error: 'Asset is not a regular file' };
  }

  return { ok: true, filePath: realTarget, size: stat.size, mtimeMs: stat.mtimeMs };
}

/**
 * Parse a single HTTP byte Range header (RFC 9110).
 */
export function parseByteRange(rangeHeader, totalSize) {
  if (!rangeHeader || typeof rangeHeader !== 'string') return null;
  const match = rangeHeader.trim().match(/^bytes=(\d*)-(\d*)$/);
  if (!match) {
    return { valid: false, status: 416 };
  }
  const [, startStr, endStr] = match;
  if (startStr === '' && endStr === '') {
    return { valid: false, status: 416 };
  }
  if (totalSize === 0) {
    return { valid: false, status: 416 };
  }

  let start;
  let end;
  if (startStr === '') {
    const suffix = Number(endStr);
    if (!Number.isInteger(suffix) || suffix <= 0) {
      return { valid: false, status: 416 };
    }
    start = Math.max(0, totalSize - suffix);
    end = totalSize - 1;
  } else {
    start = Number(startStr);
    end = endStr === '' ? totalSize - 1 : Number(endStr);
    if (!Number.isInteger(start) || !Number.isInteger(end) || start < 0 || start >= totalSize || end < start) {
      return { valid: false, status: 416 };
    }
    if (end >= totalSize) {
      end = totalSize - 1;
    }
  }
  return { valid: true, start, end, length: end - start + 1 };
}

// ---------------------------------------------------------------------------
// 4. ThreeDTilesDataset
// ---------------------------------------------------------------------------

export class ThreeDTilesDataset {
  constructor({
    id,
    name = id,
    description = '',
    rootDir,
    visibility = 'public',
    tenantId = null,
    bounds = null,
  }) {
    if (!id || !/^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$/.test(id)) {
      throw new Error(`Invalid 3D Tiles dataset id: "${id}"`);
    }
    if (!rootDir || !fs.existsSync(rootDir)) {
      throw new Error(`3D Tiles dataset rootDir not found: "${rootDir}"`);
    }
    this.id = id;
    this.kind = '3dtiles';
    this.name = name;
    this.description = description;
    this.rootDir = fs.realpathSync(rootDir);
    this.tenantId = tenantId;
    this.visibility = tenantId && visibility !== 'public' ? 'private' : visibility;

    const tilesetPath = path.join(this.rootDir, 'tileset.json');
    if (!fs.existsSync(tilesetPath)) {
      throw new Error(`3D Tiles dataset "${id}" is missing tileset.json at ${tilesetPath}`);
    }
    const rawTileset = JSON.parse(fs.readFileSync(tilesetPath, 'utf8'));
    const validation = validateTilesetJson(rawTileset);
    if (!validation.valid) {
      throw new Error(`Invalid tileset.json for "${id}": ${validation.errors.join('; ')}`);
    }
    this.tilesetVersion = validation.version;
    this.bounds = bounds ?? validation.bounds;
    this.geometricError = rawTileset.geometricError;
  }

  getAsset(rawRelPath) {
    const resolved = resolveSafeAssetPath(this.rootDir, rawRelPath);
    if (!resolved.ok) return resolved;

    const ext = path.extname(resolved.filePath).toLowerCase();
    const contentType = ASSET_MIME[ext] ?? 'application/octet-stream';
    const fullBytes = fs.readFileSync(resolved.filePath);
    const etag = `"${sha256Hex(fullBytes).slice(0, 24)}"`;

    return {
      ok: true,
      filePath: resolved.filePath,
      size: fullBytes.byteLength,
      contentType,
      etag,
      bytes: fullBytes,
    };
  }

  _collectFiles(dir = this.rootDir, prefix = '') {
    const files = [];
    for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
      const rel = prefix ? `${prefix}/${entry.name}` : entry.name;
      const full = path.join(dir, entry.name);
      if (entry.isDirectory()) {
        files.push(...this._collectFiles(full, rel));
      } else if (entry.isFile()) {
        const real = fs.realpathSync(full);
        if (real.startsWith(this.rootDir + path.sep)) {
          files.push({ rel, full: real });
        }
      }
    }
    files.sort((a, b) => a.rel.localeCompare(b.rel));
    return files;
  }

  computeManifestDigest() {
    const hasher = crypto.createHash('sha256');
    hasher.update(`3dtiles:${this.id}:${this.tilesetVersion}\n`);
    for (const f of this._collectFiles()) {
      hasher.update(`${f.rel}:${sha256Hex(fs.readFileSync(f.full))}\n`);
    }
    return hasher.digest('hex');
  }

  getCatalogEntry() {
    const files = this._collectFiles();
    const extensions = [...new Set(files.map((f) => path.extname(f.rel).toLowerCase()).filter(Boolean))].sort();
    return {
      id: this.id,
      kind: '3dtiles',
      name: this.name,
      description: this.description,
      visibility: this.visibility,
      tenantId: this.tenantId,
      format: `3dtiles-${this.tilesetVersion}`,
      tilesetVersion: this.tilesetVersion,
      assetExtensions: extensions,
      bounds: this.bounds,
      geometricError: this.geometricError,
      fileCount: files.length,
      manifestSha256: this.computeManifestDigest(),
      endpoints: {
        tilesetJson: `/api/v1/3dtiles/${this.id}/tileset.json`,
        baseUrl: `/api/v1/3dtiles/${this.id}/`,
      },
    };
  }

  close() {
    // No persistent handles for filesystem-backed 3D Tiles datasets.
  }
}
