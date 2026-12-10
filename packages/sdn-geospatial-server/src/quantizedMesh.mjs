/**
 * Authentic Cesium Quantized-Mesh 1.0 binary encoder, decoder, and elevation-grid builder.
 *
 * Implements the open Cesium quantized-mesh-1.0 wire specification:
 *   - 88-byte little-endian header:
 *       centerX/Y/Z (float64 x 3)
 *       minimumHeight, maximumHeight (float32 x 2)
 *       boundingSphereCenterX/Y/Z, boundingSphereRadius (float64 x 4)
 *       horizonOcclusionPointX/Y/Z (float64 x 3, WGS-84 ellipsoid-scaled)
 *   - Vertex data:
 *       vertexCount (uint32)
 *       u, v, height (uint16[vertexCount] each, zig-zag delta encoded, range 0..32767)
 *   - Index data (2-byte or 4-byte aligned):
 *       triangleCount (uint32)
 *       indices (uint16 or uint32, high-water-mark encoded, CCW winding)
 *   - Edge index lists:
 *       westIndices, southIndices, eastIndices, northIndices (uint32 count + index array)
 *   - Extensions:
 *       ID 1: octvertexnormals (uint8 id, uint32 length = vertexCount * 2, SNORM oct-encoded pairs)
 *       ID 2: watermask
 *       ID 4: metadata
 */

export const WGS84_A = 6378137.0;
export const WGS84_F = 1.0 / 298.257223563;
export const WGS84_B = WGS84_A * (1.0 - WGS84_F); // 6356752.3142451793
export const WGS84_E2 = WGS84_F * (2.0 - WGS84_F);
export const QUANTIZED_MAX = 32767;
export const QUANTIZED_MESH_HEADER_BYTES = 88;

export const QuantizedMeshExtensionIds = Object.freeze({
  OCT_VERTEX_NORMALS: 1,
  WATER_MASK: 2,
  METADATA: 4,
});

const DEG_TO_RAD = Math.PI / 180.0;
const RAD_TO_DEG = 180.0 / Math.PI;

/**
 * Convert WGS-84 geodetic coordinates (degrees, meters) to ECEF Cartesian coordinates (meters).
 */
export function geodeticToEcef(lonDeg, latDeg, heightM = 0) {
  const lon = lonDeg * DEG_TO_RAD;
  const lat = latDeg * DEG_TO_RAD;
  const sinLat = Math.sin(lat);
  const cosLat = Math.cos(lat);
  const sinLon = Math.sin(lon);
  const cosLon = Math.cos(lon);
  const primeVertical = WGS84_A / Math.sqrt(1.0 - WGS84_E2 * sinLat * sinLat);
  const x = (primeVertical + heightM) * cosLat * cosLon;
  const y = (primeVertical + heightM) * cosLat * sinLon;
  const z = (primeVertical * (1.0 - WGS84_E2) + heightM) * sinLat;
  return { x, y, z };
}

/**
 * Geographic bounds for an EPSG:4326 TMS tile (2 root tiles at level 0, y=0 at south pole).
 */
export function tileBoundsEpsg4326Tms(z, x, y) {
  if (!Number.isInteger(z) || z < 0 || z > 24) {
    throw new RangeError(`Invalid zoom level z=${z}`);
  }
  const numY = 2 ** z;
  const numX = 2 * numY;
  if (!Number.isInteger(x) || x < 0 || x >= numX) {
    throw new RangeError(`Invalid tile x=${x} for z=${z} (expected 0..${numX - 1})`);
  }
  if (!Number.isInteger(y) || y < 0 || y >= numY) {
    throw new RangeError(`Invalid tile y=${y} for z=${z} (expected 0..${numY - 1})`);
  }
  const tileDeg = 180.0 / numY;
  const westDeg = -180.0 + x * tileDeg;
  const eastDeg = westDeg + tileDeg;
  const southDeg = -90.0 + y * tileDeg;
  const northDeg = southDeg + tileDeg;
  return { westDeg, southDeg, eastDeg, northDeg };
}

/**
 * Map a WGS-84 longitude/latitude (degrees) to its containing EPSG:4326 TMS tile at zoom z.
 */
export function lonLatToTileEpsg4326Tms(lonDeg, latDeg, z) {
  const numY = 2 ** z;
  const numX = 2 * numY;
  const tileDeg = 180.0 / numY;
  const clampedLon = Math.min(180.0 - 1e-12, Math.max(-180.0, lonDeg));
  const clampedLat = Math.min(90.0 - 1e-12, Math.max(-90.0, latDeg));
  const x = Math.min(numX - 1, Math.max(0, Math.floor((clampedLon + 180.0) / tileDeg)));
  const y = Math.min(numY - 1, Math.max(0, Math.floor((clampedLat + 90.0) / tileDeg)));
  return { z, x, y, bounds: tileBoundsEpsg4326Tms(z, x, y) };
}

/**
 * Zig-zag encode a signed integer into an unsigned integer (matching Cesium AttributeCompression).
 */
export function zigZagEncode(value) {
  return ((value << 1) ^ (value >> 31)) >>> 0;
}

/**
 * Zig-zag decode an unsigned integer back to a signed integer.
 */
export function zigZagDecode(value) {
  return (value >>> 1) ^ -(value & 1);
}

function clamp(v, lo, hi) {
  return v < lo ? lo : v > hi ? hi : v;
}

function signNotZero(v) {
  return v < 0.0 ? -1.0 : 1.0;
}

function toSNorm8(value) {
  return Math.round((clamp(value, -1.0, 1.0) * 0.5 + 0.5) * 255.0);
}

function fromSNorm8(value) {
  return (clamp(value, 0, 255) / 255.0) * 2.0 - 1.0;
}

/**
 * Oct-encode a unit 3D vector into two unsigned SNORM8 bytes [0..255]
 * matching Cesium AttributeCompression.octEncodeInRange(v, 255).
 */
export function octEncodeNormal(nx, ny, nz) {
  const len = Math.hypot(nx, ny, nz);
  const vx = len > 0 ? nx / len : 0;
  const vy = len > 0 ? ny / len : 0;
  const vz = len > 0 ? nz / len : 1;
  const l1 = Math.abs(vx) + Math.abs(vy) + Math.abs(vz);
  let ox = vx / l1;
  let oy = vy / l1;
  if (vz < 0.0) {
    const prevX = ox;
    const prevY = oy;
    ox = (1.0 - Math.abs(prevY)) * signNotZero(prevX);
    oy = (1.0 - Math.abs(prevX)) * signNotZero(prevY);
  }
  return [toSNorm8(ox), toSNorm8(oy)];
}

/**
 * Oct-decode two unsigned SNORM8 bytes [0..255] back to a unit 3D vector
 * matching Cesium AttributeCompression.octDecodeInRange(x, y, 255).
 */
export function octDecodeNormal(octX, octY) {
  let x = fromSNorm8(octX);
  let y = fromSNorm8(octY);
  const z = 1.0 - (Math.abs(x) + Math.abs(y));
  if (z < 0.0) {
    const oldX = x;
    x = (1.0 - Math.abs(y)) * signNotZero(oldX);
    y = (1.0 - Math.abs(oldX)) * signNotZero(y);
  }
  const len = Math.hypot(x, y, z) || 1.0;
  return { x: x / len, y: y / len, z: z / len };
}

/**
 * Compute an enclosing bounding sphere around ECEF positions.
 */
export function computeBoundingSphere(positions) {
  if (!positions.length) {
    return { center: { x: 0, y: 0, z: 0 }, radius: 0 };
  }
  let minX = Infinity, minY = Infinity, minZ = Infinity;
  let maxX = -Infinity, maxY = -Infinity, maxZ = -Infinity;
  for (let i = 0; i < positions.length; i++) {
    const p = positions[i];
    if (p.x < minX) minX = p.x;
    if (p.y < minY) minY = p.y;
    if (p.z < minZ) minZ = p.z;
    if (p.x > maxX) maxX = p.x;
    if (p.y > maxY) maxY = p.y;
    if (p.z > maxZ) maxZ = p.z;
  }
  const cx = 0.5 * (minX + maxX);
  const cy = 0.5 * (minY + maxY);
  const cz = 0.5 * (minZ + maxZ);
  let maxDistSq = 0;
  for (let i = 0; i < positions.length; i++) {
    const dx = positions[i].x - cx;
    const dy = positions[i].y - cy;
    const dz = positions[i].z - cz;
    const dSq = dx * dx + dy * dy + dz * dz;
    if (dSq > maxDistSq) maxDistSq = dSq;
  }
  return {
    center: { x: cx, y: cy, z: cz },
    radius: Math.sqrt(maxDistSq),
  };
}

/**
 * Compute the Cesium EllipsoidalOccluder horizon occlusion point in WGS-84
 * ellipsoid-scaled space (x/a, y/a, z/b).
 */
export function computeHorizonOcclusionPoint(positions, centerEcef) {
  const dirX = centerEcef.x / WGS84_A;
  const dirY = centerEcef.y / WGS84_A;
  const dirZ = centerEcef.z / WGS84_B;
  const dirLen = Math.hypot(dirX, dirY, dirZ) || 1.0;
  const dx = dirX / dirLen;
  const dy = dirY / dirLen;
  const dz = dirZ / dirLen;

  let maxMagnitude = 1.0;
  for (let i = 0; i < positions.length; i++) {
    const sx = positions[i].x / WGS84_A;
    const sy = positions[i].y / WGS84_A;
    const sz = positions[i].z / WGS84_B;
    const magSq = sx * sx + sy * sy + sz * sz;
    const mag = Math.sqrt(magSq);
    if (mag <= 0) continue;

    let candidate = 1.0;
    if (magSq < 1.0) {
      candidate = 1.0;
    } else {
      const px = sx / mag;
      const py = sy / mag;
      const pz = sz / mag;
      const cosAlpha = clamp(px * dx + py * dy + pz * dz, -1.0, 1.0);
      const sinAlpha = Math.sqrt(Math.max(0.0, 1.0 - cosAlpha * cosAlpha));
      const cosBeta = clamp(1.0 / mag, 0.0, 1.0);
      const sinBeta = Math.sqrt(Math.max(0.0, 1.0 - cosBeta * cosBeta));
      const denom = cosAlpha * cosBeta - sinAlpha * sinBeta;
      if (denom > 1e-6) {
        candidate = 1.0 / denom;
      } else {
        candidate = mag;
      }
    }
    if (candidate > maxMagnitude && Number.isFinite(candidate)) {
      maxMagnitude = candidate;
    }
  }

  return {
    x: dx * maxMagnitude,
    y: dy * maxMagnitude,
    z: dz * maxMagnitude,
  };
}

/**
 * Reorder vertices by first appearance in the triangle index stream so
 * high-water-mark (HWM) encoding is strictly lossless and spec-compliant.
 */
function reorderForHighWaterMark({
  u,
  v,
  height,
  indices,
  westIndices,
  southIndices,
  eastIndices,
  northIndices,
  octVertexNormals,
}) {
  const vertexCount = u.length;
  const remap = new Int32Array(vertexCount).fill(-1);
  const order = new Uint32Array(vertexCount);
  let nextId = 0;

  for (let i = 0; i < indices.length; i++) {
    const orig = indices[i];
    if (orig < 0 || orig >= vertexCount) {
      throw new RangeError(`Triangle index ${orig} out of bounds for vertexCount=${vertexCount}`);
    }
    if (remap[orig] === -1) {
      remap[orig] = nextId;
      order[nextId] = orig;
      nextId += 1;
    }
  }
  for (let orig = 0; orig < vertexCount; orig++) {
    if (remap[orig] === -1) {
      remap[orig] = nextId;
      order[nextId] = orig;
      nextId += 1;
    }
  }

  const outU = new Uint16Array(vertexCount);
  const outV = new Uint16Array(vertexCount);
  const outH = new Uint16Array(vertexCount);
  for (let i = 0; i < vertexCount; i++) {
    const orig = order[i];
    outU[i] = u[orig];
    outV[i] = v[orig];
    outH[i] = height[orig];
  }

  let outNormals = null;
  if (octVertexNormals) {
    if (octVertexNormals.length !== vertexCount * 2) {
      throw new RangeError(
        `octVertexNormals length ${octVertexNormals.length} does not match vertexCount * 2 (${vertexCount * 2})`,
      );
    }
    outNormals = new Uint8Array(vertexCount * 2);
    for (let i = 0; i < vertexCount; i++) {
      const orig = order[i];
      outNormals[i * 2] = octVertexNormals[orig * 2];
      outNormals[i * 2 + 1] = octVertexNormals[orig * 2 + 1];
    }
  }

  const IndexArray = vertexCount > 65536 ? Uint32Array : Uint16Array;
  const outIndices = new IndexArray(indices.length);
  for (let i = 0; i < indices.length; i++) {
    outIndices[i] = remap[indices[i]];
  }

  const remapEdge = (edge) => {
    const arr = new IndexArray(edge.length);
    for (let i = 0; i < edge.length; i++) {
      const orig = edge[i];
      if (orig < 0 || orig >= vertexCount) {
        throw new RangeError(`Edge index ${orig} out of bounds for vertexCount=${vertexCount}`);
      }
      arr[i] = remap[orig];
    }
    return arr;
  };

  return {
    u: outU,
    v: outV,
    height: outH,
    indices: outIndices,
    westIndices: remapEdge(westIndices),
    southIndices: remapEdge(southIndices),
    eastIndices: remapEdge(eastIndices),
    northIndices: remapEdge(northIndices),
    octVertexNormals: outNormals,
  };
}

/**
 * Encode a Cesium Quantized-Mesh 1.0 binary tile.
 *
 * @param {object} mesh
 * @returns {Uint8Array}
 */
export function encodeQuantizedMesh(mesh) {
  const {
    center,
    minimumHeight,
    maximumHeight,
    boundingSphere,
    horizonOcclusionPoint,
    u,
    v,
    height,
    indices,
    westIndices = [],
    southIndices = [],
    eastIndices = [],
    northIndices = [],
    octVertexNormals = null,
    waterMask = null,
    metadata = null,
  } = mesh;

  const vertexCount = u.length;
  if (v.length !== vertexCount || height.length !== vertexCount) {
    throw new RangeError('u, v, and height arrays must have equal length');
  }
  if (indices.length % 3 !== 0) {
    throw new RangeError('indices length must be a multiple of 3');
  }

  const ordered = reorderForHighWaterMark({
    u,
    v,
    height,
    indices,
    westIndices,
    southIndices,
    eastIndices,
    northIndices,
    octVertexNormals,
  });

  const bytesPerIndex = vertexCount > 65536 ? 4 : 2;
  const triangleCount = ordered.indices.length / 3;

  // High-water-mark encode triangle indices.
  const IndexArray = bytesPerIndex === 4 ? Uint32Array : Uint16Array;
  const hwmIndices = new IndexArray(ordered.indices.length);
  let highest = 0;
  for (let i = 0; i < ordered.indices.length; i++) {
    const idx = ordered.indices[i];
    if (idx > highest) {
      throw new Error(`High-water-mark invariant violated at ${i}: idx=${idx} > highest=${highest}`);
    }
    const code = highest - idx;
    hwmIndices[i] = code;
    if (code === 0) {
      highest += 1;
    }
  }

  // Compute exact byte sizes and alignment padding before IndexData.
  const vertexSectionEnd = QUANTIZED_MESH_HEADER_BYTES + 4 + vertexCount * 6;
  const alignmentPadding = (bytesPerIndex - (vertexSectionEnd % bytesPerIndex)) % bytesPerIndex;
  const indexSectionBytes = 4 + hwmIndices.length * bytesPerIndex;
  const edgeSectionBytes =
    4 + ordered.westIndices.length * bytesPerIndex +
    4 + ordered.southIndices.length * bytesPerIndex +
    4 + ordered.eastIndices.length * bytesPerIndex +
    4 + ordered.northIndices.length * bytesPerIndex;

  const extChunks = [];
  if (ordered.octVertexNormals) {
    extChunks.push({
      id: QuantizedMeshExtensionIds.OCT_VERTEX_NORMALS,
      bytes: ordered.octVertexNormals,
    });
  }
  if (waterMask) {
    extChunks.push({
      id: QuantizedMeshExtensionIds.WATER_MASK,
      bytes: waterMask instanceof Uint8Array ? waterMask : new Uint8Array(waterMask),
    });
  }
  if (metadata) {
    const metaBytes =
      metadata instanceof Uint8Array
        ? metadata
        : new TextEncoder().encode(typeof metadata === 'string' ? metadata : JSON.stringify(metadata));
    const wrapped = new Uint8Array(4 + metaBytes.length);
    new DataView(wrapped.buffer).setUint32(0, metaBytes.length, true);
    wrapped.set(metaBytes, 4);
    extChunks.push({
      id: QuantizedMeshExtensionIds.METADATA,
      bytes: wrapped,
    });
  }

  let extTotalBytes = 0;
  for (const ext of extChunks) {
    extTotalBytes += 1 + 4 + ext.bytes.length;
  }

  const totalBytes = vertexSectionEnd + alignmentPadding + indexSectionBytes + edgeSectionBytes + extTotalBytes;
  const out = new Uint8Array(totalBytes);
  const view = new DataView(out.buffer);
  let pos = 0;

  // 88-byte header
  view.setFloat64(pos, center.x, true); pos += 8;
  view.setFloat64(pos, center.y, true); pos += 8;
  view.setFloat64(pos, center.z, true); pos += 8;
  view.setFloat32(pos, minimumHeight, true); pos += 4;
  view.setFloat32(pos, maximumHeight, true); pos += 4;
  view.setFloat64(pos, boundingSphere.center.x, true); pos += 8;
  view.setFloat64(pos, boundingSphere.center.y, true); pos += 8;
  view.setFloat64(pos, boundingSphere.center.z, true); pos += 8;
  view.setFloat64(pos, boundingSphere.radius, true); pos += 8;
  view.setFloat64(pos, horizonOcclusionPoint.x, true); pos += 8;
  view.setFloat64(pos, horizonOcclusionPoint.y, true); pos += 8;
  view.setFloat64(pos, horizonOcclusionPoint.z, true); pos += 8;

  // VertexData
  view.setUint32(pos, vertexCount, true); pos += 4;
  let prevU = 0;
  for (let i = 0; i < vertexCount; i++) {
    const cur = ordered.u[i];
    view.setUint16(pos, zigZagEncode(cur - prevU), true);
    pos += 2;
    prevU = cur;
  }
  let prevV = 0;
  for (let i = 0; i < vertexCount; i++) {
    const cur = ordered.v[i];
    view.setUint16(pos, zigZagEncode(cur - prevV), true);
    pos += 2;
    prevV = cur;
  }
  let prevH = 0;
  for (let i = 0; i < vertexCount; i++) {
    const cur = ordered.height[i];
    view.setUint16(pos, zigZagEncode(cur - prevH), true);
    pos += 2;
    prevH = cur;
  }

  // Alignment padding (zeroed by Uint8Array allocation)
  pos += alignmentPadding;

  // IndexData
  view.setUint32(pos, triangleCount, true); pos += 4;
  for (let i = 0; i < hwmIndices.length; i++) {
    if (bytesPerIndex === 4) {
      view.setUint32(pos, hwmIndices[i], true);
      pos += 4;
    } else {
      view.setUint16(pos, hwmIndices[i], true);
      pos += 2;
    }
  }

  // EdgeIndices
  const writeEdge = (edge) => {
    view.setUint32(pos, edge.length, true); pos += 4;
    for (let i = 0; i < edge.length; i++) {
      if (bytesPerIndex === 4) {
        view.setUint32(pos, edge[i], true);
        pos += 4;
      } else {
        view.setUint16(pos, edge[i], true);
        pos += 2;
      }
    }
  };
  writeEdge(ordered.westIndices);
  writeEdge(ordered.southIndices);
  writeEdge(ordered.eastIndices);
  writeEdge(ordered.northIndices);

  // Extensions
  for (const ext of extChunks) {
    view.setUint8(pos, ext.id); pos += 1;
    view.setUint32(pos, ext.bytes.length, true); pos += 4;
    out.set(ext.bytes, pos);
    pos += ext.bytes.length;
  }

  return out;
}

/**
 * Decode a Cesium Quantized-Mesh 1.0 binary tile (uncompressed bytes).
 *
 * @param {Uint8Array|ArrayBuffer} input
 * @param {{ littleEndianExtensionSize?: boolean }} [options]
 */
export function decodeQuantizedMesh(input, { littleEndianExtensionSize = true } = {}) {
  const bytes = input instanceof Uint8Array ? input : new Uint8Array(input);
  if (bytes.byteLength < QUANTIZED_MESH_HEADER_BYTES + 4) {
    throw new Error(`Quantized-mesh buffer too small (${bytes.byteLength} bytes)`);
  }
  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  let pos = 0;

  const center = {
    x: view.getFloat64(pos, true),
    y: view.getFloat64(pos + 8, true),
    z: view.getFloat64(pos + 16, true),
  };
  pos += 24;

  const minimumHeight = view.getFloat32(pos, true); pos += 4;
  const maximumHeight = view.getFloat32(pos, true); pos += 4;

  const boundingSphere = {
    center: {
      x: view.getFloat64(pos, true),
      y: view.getFloat64(pos + 8, true),
      z: view.getFloat64(pos + 16, true),
    },
    radius: view.getFloat64(pos + 24, true),
  };
  pos += 32;

  const horizonOcclusionPoint = {
    x: view.getFloat64(pos, true),
    y: view.getFloat64(pos + 8, true),
    z: view.getFloat64(pos + 16, true),
  };
  pos += 24;

  const vertexCount = view.getUint32(pos, true); pos += 4;
  if (pos + vertexCount * 6 > bytes.byteLength) {
    throw new Error(`Quantized-mesh truncated in vertex section (vertexCount=${vertexCount})`);
  }

  const u = new Uint16Array(vertexCount);
  const v = new Uint16Array(vertexCount);
  const height = new Uint16Array(vertexCount);

  let accU = 0;
  for (let i = 0; i < vertexCount; i++) {
    accU += zigZagDecode(view.getUint16(pos, true));
    pos += 2;
    u[i] = accU;
  }
  let accV = 0;
  for (let i = 0; i < vertexCount; i++) {
    accV += zigZagDecode(view.getUint16(pos, true));
    pos += 2;
    v[i] = accV;
  }
  let accH = 0;
  for (let i = 0; i < vertexCount; i++) {
    accH += zigZagDecode(view.getUint16(pos, true));
    pos += 2;
    height[i] = accH;
  }

  const bytesPerIndex = vertexCount > 65536 ? 4 : 2;
  if (pos % bytesPerIndex !== 0) {
    pos += bytesPerIndex - (pos % bytesPerIndex);
  }

  if (pos + 4 > bytes.byteLength) {
    throw new Error('Quantized-mesh truncated before triangleCount');
  }
  const triangleCount = view.getUint32(pos, true); pos += 4;
  const indexCount = triangleCount * 3;
  if (pos + indexCount * bytesPerIndex > bytes.byteLength) {
    throw new Error(`Quantized-mesh truncated in index section (triangleCount=${triangleCount})`);
  }

  const IndexArray = bytesPerIndex === 4 ? Uint32Array : Uint16Array;
  const indices = new IndexArray(indexCount);
  let highest = 0;
  for (let i = 0; i < indexCount; i++) {
    const code = bytesPerIndex === 4 ? view.getUint32(pos, true) : view.getUint16(pos, true);
    pos += bytesPerIndex;
    indices[i] = highest - code;
    if (code === 0) {
      highest += 1;
    }
  }

  const readEdge = (label) => {
    if (pos + 4 > bytes.byteLength) {
      throw new Error(`Quantized-mesh truncated before ${label}`);
    }
    const count = view.getUint32(pos, true); pos += 4;
    if (pos + count * bytesPerIndex > bytes.byteLength) {
      throw new Error(`Quantized-mesh truncated in ${label} (count=${count})`);
    }
    const arr = new IndexArray(count);
    for (let i = 0; i < count; i++) {
      arr[i] = bytesPerIndex === 4 ? view.getUint32(pos, true) : view.getUint16(pos, true);
      pos += bytesPerIndex;
    }
    return arr;
  };

  const westIndices = readEdge('westIndices');
  const southIndices = readEdge('southIndices');
  const eastIndices = readEdge('eastIndices');
  const northIndices = readEdge('northIndices');

  const extensions = {};
  while (pos < bytes.byteLength) {
    if (pos + 5 > bytes.byteLength) {
      throw new Error('Quantized-mesh truncated in extension header');
    }
    const extensionId = view.getUint8(pos); pos += 1;
    const extensionLength = view.getUint32(pos, littleEndianExtensionSize); pos += 4;
    if (pos + extensionLength > bytes.byteLength) {
      throw new Error(
        `Quantized-mesh truncated in extension ${extensionId} (need ${extensionLength}, remaining ${bytes.byteLength - pos})`,
      );
    }
    extensions[extensionId] = bytes.slice(pos, pos + extensionLength);
    pos += extensionLength;
  }

  const octVertexNormals = extensions[QuantizedMeshExtensionIds.OCT_VERTEX_NORMALS] ?? null;
  let decodedNormals = null;
  if (octVertexNormals && octVertexNormals.length === vertexCount * 2) {
    decodedNormals = new Array(vertexCount);
    for (let i = 0; i < vertexCount; i++) {
      decodedNormals[i] = octDecodeNormal(octVertexNormals[i * 2], octVertexNormals[i * 2 + 1]);
    }
  }

  return {
    center,
    minimumHeight,
    maximumHeight,
    boundingSphere,
    horizonOcclusionPoint,
    vertexCount,
    u,
    v,
    height,
    triangleCount,
    indices,
    westIndices,
    southIndices,
    eastIndices,
    northIndices,
    extensions,
    octVertexNormals,
    decodedNormals,
  };
}

/**
 * Build an authentic Cesium Quantized-Mesh 1.0 tile (with octvertexnormals)
 * from a regular elevation grid over an EPSG:4326 TMS tile (or explicit bounds).
 *
 * @param {{
 *   z?: number,
 *   x?: number,
 *   y?: number,
 *   bounds?: { westDeg: number, southDeg: number, eastDeg: number, northDeg: number },
 *   rows: number,
 *   cols: number,
 *   heights: ArrayLike<number>,
 *   rowOriginNorth?: boolean,
 *   includeNormals?: boolean,
 * }} params
 */
export function buildQuantizedMeshFromElevationGrid({
  z,
  x,
  y,
  bounds = null,
  rows,
  cols,
  heights,
  rowOriginNorth = false,
  includeNormals = true,
}) {
  if (!Number.isInteger(rows) || rows < 2 || !Number.isInteger(cols) || cols < 2) {
    throw new RangeError(`Elevation grid must be at least 2x2 (got ${rows}x${cols})`);
  }
  const vertexCount = rows * cols;
  if (!heights || heights.length < vertexCount) {
    throw new RangeError(`Elevation grid heights length ${heights?.length ?? 0} < ${vertexCount}`);
  }
  const tileBounds = bounds ?? tileBoundsEpsg4326Tms(z, x, y);
  const { westDeg, southDeg, eastDeg, northDeg } = tileBounds;

  let minH = Infinity;
  let maxH = -Infinity;
  const orderedHeights = new Float64Array(vertexCount);

  for (let row = 0; row < rows; row++) {
    // Store vertices internally south-to-north (v=0 at south, v=32767 at north).
    const srcRow = rowOriginNorth ? rows - 1 - row : row;
    for (let col = 0; col < cols; col++) {
      const h = Number(heights[srcRow * cols + col]);
      if (!Number.isFinite(h)) {
        throw new RangeError(`Non-finite elevation sample at row=${srcRow}, col=${col}`);
      }
      orderedHeights[row * cols + col] = h;
      if (h < minH) minH = h;
      if (h > maxH) maxH = h;
    }
  }

  // Roundtrip float32 header heights so quantization matches the decoded header bounds exactly.
  const minHf32 = Math.fround(minH);
  const maxHf32 = Math.fround(maxH);
  const heightSpan = maxHf32 - minHf32;

  const u = new Uint16Array(vertexCount);
  const v = new Uint16Array(vertexCount);
  const qHeight = new Uint16Array(vertexCount);
  const ecefPositions = new Array(vertexCount);

  for (let row = 0; row < rows; row++) {
    const vNorm = row / (rows - 1);
    const latDeg = southDeg + vNorm * (northDeg - southDeg);
    const qV = Math.round(vNorm * QUANTIZED_MAX);
    for (let col = 0; col < cols; col++) {
      const uNorm = col / (cols - 1);
      const lonDeg = westDeg + uNorm * (eastDeg - westDeg);
      const qU = Math.round(uNorm * QUANTIZED_MAX);
      const idx = row * cols + col;
      const h = orderedHeights[idx];
      const qH = heightSpan > 0
        ? clamp(Math.round(((h - minHf32) / heightSpan) * QUANTIZED_MAX), 0, QUANTIZED_MAX)
        : 0;
      u[idx] = qU;
      v[idx] = qV;
      qHeight[idx] = qH;
      ecefPositions[idx] = geodeticToEcef(lonDeg, latDeg, h);
    }
  }

  // Build CCW triangles viewed from outside the ellipsoid.
  const triangleCount = (rows - 1) * (cols - 1) * 2;
  const IndexArray = vertexCount > 65536 ? Uint32Array : Uint16Array;
  const indices = new IndexArray(triangleCount * 3);
  let cursor = 0;
  for (let row = 0; row < rows - 1; row++) {
    for (let col = 0; col < cols - 1; col++) {
      const sw = row * cols + col;
      const se = sw + 1;
      const nw = sw + cols;
      const ne = nw + 1;
      indices[cursor++] = sw;
      indices[cursor++] = se;
      indices[cursor++] = ne;
      indices[cursor++] = sw;
      indices[cursor++] = ne;
      indices[cursor++] = nw;
    }
  }

  // Edge vertex index lists (monotonic along each boundary).
  const westIndices = new IndexArray(rows);
  const eastIndices = new IndexArray(rows);
  for (let row = 0; row < rows; row++) {
    westIndices[row] = row * cols;
    eastIndices[row] = row * cols + (cols - 1);
  }
  const southIndices = new IndexArray(cols);
  const northIndices = new IndexArray(cols);
  for (let col = 0; col < cols; col++) {
    southIndices[col] = col;
    northIndices[col] = (rows - 1) * cols + col;
  }

  // Accumulate area-weighted outward ECEF vertex normals for octvertexnormals extension.
  let octVertexNormals = null;
  if (includeNormals) {
    const nx = new Float64Array(vertexCount);
    const ny = new Float64Array(vertexCount);
    const nz = new Float64Array(vertexCount);
    for (let t = 0; t < indices.length; t += 3) {
      const ia = indices[t];
      const ib = indices[t + 1];
      const ic = indices[t + 2];
      const a = ecefPositions[ia];
      const b = ecefPositions[ib];
      const c = ecefPositions[ic];
      const abx = b.x - a.x;
      const aby = b.y - a.y;
      const abz = b.z - a.z;
      const acx = c.x - a.x;
      const acy = c.y - a.y;
      const acz = c.z - a.z;
      const fx = aby * acz - abz * acy;
      const fy = abz * acx - abx * acz;
      const fz = abx * acy - aby * acx;
      nx[ia] += fx; ny[ia] += fy; nz[ia] += fz;
      nx[ib] += fx; ny[ib] += fy; nz[ib] += fz;
      nx[ic] += fx; ny[ic] += fy; nz[ic] += fz;
    }
    octVertexNormals = new Uint8Array(vertexCount * 2);
    for (let i = 0; i < vertexCount; i++) {
      const [ox, oy] = octEncodeNormal(nx[i], ny[i], nz[i]);
      octVertexNormals[i * 2] = ox;
      octVertexNormals[i * 2 + 1] = oy;
    }
  }

  const centerLonDeg = 0.5 * (westDeg + eastDeg);
  const centerLatDeg = 0.5 * (southDeg + northDeg);
  const centerHeightM = 0.5 * (minHf32 + maxHf32);
  const center = geodeticToEcef(centerLonDeg, centerLatDeg, centerHeightM);
  const boundingSphere = computeBoundingSphere(ecefPositions);
  const horizonOcclusionPoint = computeHorizonOcclusionPoint(ecefPositions, center);

  const bytes = encodeQuantizedMesh({
    center,
    minimumHeight: minHf32,
    maximumHeight: maxHf32,
    boundingSphere,
    horizonOcclusionPoint,
    u,
    v,
    height: qHeight,
    indices,
    westIndices,
    southIndices,
    eastIndices,
    northIndices,
    octVertexNormals,
  });

  return {
    bytes,
    bounds: tileBounds,
    minimumHeight: minHf32,
    maximumHeight: maxHf32,
    center,
    boundingSphere,
    horizonOcclusionPoint,
    vertexCount,
    triangleCount,
    hasNormals: includeNormals,
  };
}

/**
 * Recover approximate WGS-84 geodetic coordinates & height (meters) for quantized mesh vertex index i.
 */
export function dequantizeVertex(mesh, index, bounds) {
  const uNorm = mesh.u[index] / QUANTIZED_MAX;
  const vNorm = mesh.v[index] / QUANTIZED_MAX;
  const hNorm = mesh.height[index] / QUANTIZED_MAX;
  return {
    lonDeg: bounds.westDeg + uNorm * (bounds.eastDeg - bounds.westDeg),
    latDeg: bounds.southDeg + vNorm * (bounds.northDeg - bounds.southDeg),
    heightM: mesh.minimumHeight + hNorm * (mesh.maximumHeight - mesh.minimumHeight),
  };
}

export { RAD_TO_DEG, DEG_TO_RAD };
