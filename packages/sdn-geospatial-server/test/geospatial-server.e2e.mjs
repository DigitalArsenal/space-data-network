#!/usr/bin/env node
/**
 * Comprehensive loopback HTTP E2E verification for @spacedatanetwork/sdn-geospatial-server
 * (Parity Package P21, #758, CAP-250 / STK-178 / STK-179).
 *
 * Exercises all 4 subsystems over live 127.0.0.1:0 HTTP sockets:
 *   1. Quantized-Mesh 1.0 terrain builder, SDS $DTT FlatBuffer ingest, SQLite tile store,
 *      layer.json, gzip wire encoding, binary header/vertices/triangles/edges/octvertexnormals,
 *      and ETag -> 304 Not Modified.
 *   2. MBTiles (node:sqlite) imagery server: XYZ & TMS row-flip, PNG magic bytes,
 *      TileJSON metadata.json, OGC WMTS 1.0.0 WMTSCapabilities.xml, ETag -> 304, 404 missing.
 *   3. OGC 3D Tiles 1.0 (B3DM) & 1.1 (glTF 2.0 GLB + implicit .subtree): tileset validation,
 *      Range -> 206 Partial Content / 416, HEAD Content-Length, raw & encoded path traversal
 *      rejection (400/403), and symlink escape rejection (403).
 *   4. Multi-tenant Bearer access control (401/403/200), CORS preflight (204), /healthz,
 *      and tenant-filtered /api/v1/geospatial/catalog with SHA-256 dataset manifest digests.
 */

import assert from 'node:assert/strict';
import fs from 'node:fs';
import http from 'node:http';
import os from 'node:os';
import path from 'node:path';
import zlib from 'node:zlib';

import {
  DttPayloadFormat,
  DttTilingScheme,
  GLTF_MAGIC,
  QuantizedMeshExtensionIds,
  buildImplicitSubtree,
  buildMinimalGlb,
  createGeospatialServer,
  createMbtilesDatabase,
  decodeQuantizedMesh,
  dequantizeVertex,
  encodeDttFlatBuffer,
  geodeticToEcef,
  lonLatToTileEpsg4326Tms,
  packB3dm,
  parseImplicitSubtree,
  tileBoundsEpsg4326Tms,
  unpackB3dm,
  validateTilesetJson,
} from '../src/index.mjs';

/**
 * Raw loopback HTTP helper preserving literal request path (no client-side `..` collapsing)
 * and raw wire bytes (no transparent gzip decompression).
 */
function rawHttpRequest({ port, method = 'GET', reqPath, headers = {} }) {
  return new Promise((resolve, reject) => {
    const req = http.request(
      {
        hostname: '127.0.0.1',
        port,
        method,
        path: reqPath,
        headers,
      },
      (res) => {
        const chunks = [];
        res.on('data', (chunk) => chunks.push(chunk));
        res.on('end', () => {
          resolve({
            status: res.statusCode,
            headers: res.headers,
            body: Buffer.concat(chunks),
          });
        });
      },
    );
    req.on('error', reject);
    req.end();
  });
}

// ---------------------------------------------------------------------------
// Minimal spec-valid PNG generator (1x1 RGBA with authentic CRC-32)
// ---------------------------------------------------------------------------

const CRC_TABLE = (() => {
  const table = new Uint32Array(256);
  for (let n = 0; n < 256; n++) {
    let c = n;
    for (let k = 0; k < 8; k++) {
      c = (c & 1) ? (0xedb88320 ^ (c >>> 1)) : (c >>> 1);
    }
    table[n] = c >>> 0;
  }
  return table;
})();

function crc32(bytes) {
  let c = 0xffffffff;
  for (let i = 0; i < bytes.length; i++) {
    c = CRC_TABLE[(c ^ bytes[i]) & 0xff] ^ (c >>> 8);
  }
  return (c ^ 0xffffffff) >>> 0;
}

function pngChunk(type, data) {
  const typeBytes = Buffer.from(type, 'ascii');
  const lenBuf = Buffer.alloc(4);
  lenBuf.writeUInt32BE(data.length, 0);
  const crcInput = Buffer.concat([typeBytes, data]);
  const crcBuf = Buffer.alloc(4);
  crcBuf.writeUInt32BE(crc32(crcInput), 0);
  return Buffer.concat([lenBuf, typeBytes, data, crcBuf]);
}

function makeSolidPng1x1(r, g, b, a = 255) {
  const sig = Buffer.from([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]);
  const ihdr = Buffer.alloc(13);
  ihdr.writeUInt32BE(1, 0); // width
  ihdr.writeUInt32BE(1, 4); // height
  ihdr[8] = 8; // bit depth
  ihdr[9] = 6; // RGBA
  ihdr[10] = 0;
  ihdr[11] = 0;
  ihdr[12] = 0;
  const rawScanline = Buffer.from([0x00, r, g, b, a]);
  const idat = zlib.deflateSync(rawScanline);
  return Buffer.concat([
    sig,
    pngChunk('IHDR', ihdr),
    pngChunk('IDAT', idat),
    pngChunk('IEND', Buffer.alloc(0)),
  ]);
}

// ---------------------------------------------------------------------------
// E2E Test Execution
// ---------------------------------------------------------------------------

const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), 'sdn-geospatial-e2e-'));

const TOKENS = Object.freeze({
  'tok-alpha': { tenantId: 'tenant-alpha', subject: 'ops@alpha.example' },
  'tok-beta': { tenantId: 'tenant-beta', subject: 'ops@beta.example' },
});

const server = createGeospatialServer({
  authVerifier: async (token, ctx) => {
    const claims = TOKENS[token];
    if (!claims) {
      return { authenticated: false, status: 401, error: 'Unknown bearer token' };
    }
    if (ctx.tenantId && claims.tenantId !== ctx.tenantId) {
      return {
        authenticated: true,
        allowed: false,
        tenantId: claims.tenantId,
        status: 403,
        error: `Tenant ${claims.tenantId} denied access to ${ctx.tenantId}`,
      };
    }
    return { authenticated: true, allowed: true, tenantId: claims.tenantId };
  },
});

try {
  // =========================================================================
  // 1. Setup & Verify Quantized-Mesh 1.0 Terrain + $DTT Ingest
  // =========================================================================
  const RAINIER_LAT = 46.8523;
  const RAINIER_LON = -121.7603;
  const RAINIER_PEAK_M = 4392.0;
  const BASE_HEIGHT_M = 400.0;
  const SIGMA_DEG = 0.08;
  const TERRAIN_Z = 10;

  const rainierTile = lonLatToTileEpsg4326Tms(RAINIER_LON, RAINIER_LAT, TERRAIN_Z);
  const { x: tileX, y: tileY, bounds: tileBounds } = rainierTile;

  const rows = 65;
  const cols = 65;
  const heights = new Float64Array(rows * cols);
  let analyticGridMin = Infinity;
  let analyticGridMax = -Infinity;

  for (let row = 0; row < rows; row++) {
    const latDeg = tileBounds.southDeg + (row / (rows - 1)) * (tileBounds.northDeg - tileBounds.southDeg);
    for (let col = 0; col < cols; col++) {
      const lonDeg = tileBounds.westDeg + (col / (cols - 1)) * (tileBounds.eastDeg - tileBounds.westDeg);
      const dLat = latDeg - RAINIER_LAT;
      const dLon = lonDeg - RAINIER_LON;
      const r2 = dLat * dLat + dLon * dLon;
      const h = BASE_HEIGHT_M + (RAINIER_PEAK_M - BASE_HEIGHT_M) * Math.exp(-r2 / (2 * SIGMA_DEG * SIGMA_DEG));
      heights[row * cols + col] = h;
      if (h < analyticGridMin) analyticGridMin = h;
      if (h > analyticGridMax) analyticGridMax = h;
    }
  }

  const terrainDbPath = path.join(tmpDir, 'terrain', 'rainier-dem.sqlite');
  const terrainDs = server.mountTerrain({
    id: 'rainier-dem',
    name: 'Mount Rainier Synthetic Analytic DEM',
    description: 'Analytic WGS-84 ellipsoid + Gaussian Mount Rainier test tile',
    attribution: 'Synthetic analytic E2E fixture',
    sqlitePath: terrainDbPath,
  });
  terrainDs.buildAndStoreTileFromGrid({
    z: TERRAIN_Z,
    x: tileX,
    y: tileY,
    rows,
    cols,
    heights,
    rowOriginNorth: false,
    includeNormals: true,
  });

  // Also test canonical SDS $DTT FlatBuffer HEIGHTMAP_FLOAT32 ingest on adjacent tile (tileX + 1, tileY).
  const adjBounds = tileBoundsEpsg4326Tms(TERRAIN_Z, tileX + 1, tileY);
  const adjGrid = new Float32Array(9 * 9);
  for (let i = 0; i < adjGrid.length; i++) {
    adjGrid[i] = 520.0 + (i % 9) * 15.0;
  }
  const dttBuf = encodeDttFlatBuffer({
    tilesetId: 'rainier-dem',
    tilesetName: 'Mount Rainier Synthetic Analytic DEM',
    tilingScheme: DttTilingScheme.GEOGRAPHIC_WGS84,
    level: TERRAIN_Z,
    x: tileX + 1,
    y: tileY,
    rowOriginNorth: false,
    westDeg: adjBounds.westDeg,
    southDeg: adjBounds.southDeg,
    eastDeg: adjBounds.eastDeg,
    northDeg: adjBounds.northDeg,
    minHeightM: 520.0,
    maxHeightM: 640.0,
    payloadFormat: DttPayloadFormat.HEIGHTMAP_FLOAT32,
    payloadBytes: new Uint8Array(adjGrid.buffer, adjGrid.byteOffset, adjGrid.byteLength),
    contentEncoding: 'identity',
    mediaType: 'application/octet-stream',
    gridWidth: 9,
    gridHeight: 9,
  });
  terrainDs.ingestDttFlatBuffer(dttBuf);

  // =========================================================================
  // 2. Setup MBTiles (node:sqlite) Imagery Dataset
  // =========================================================================
  const pngRed = makeSolidPng1x1(220, 40, 30);
  const pngBlue = makeSolidPng1x1(20, 90, 230);
  const mbtilesPath = path.join(tmpDir, 'imagery', 'earth-demo.mbtiles');
  createMbtilesDatabase(mbtilesPath, {
    metadata: {
      name: 'Earth Synthetic Demo Imagery',
      description: 'MBTiles 1.3 E2E fixture',
      format: 'png',
      bounds: '-180,-85.05112878,180,85.05112878',
      center: '-121.7603,46.8523,2',
      minzoom: 0,
      maxzoom: 2,
      attribution: 'Synthetic E2E fixture',
    },
    tiles: [
      // At z=2 (4x4 grid): TMS y=2 <-> XYZ y=1; TMS y=0 <-> XYZ y=3.
      { z: 2, x: 1, y: 2, data: pngRed, scheme: 'tms' },
      { z: 2, x: 1, y: 0, data: pngBlue, scheme: 'tms' },
    ],
  });
  server.mountImagery({
    id: 'earth-demo',
    mbtilesPath,
  });

  // =========================================================================
  // 3. Setup OGC 3D Tiles 1.0 (B3DM) & 1.1 (GLB + .subtree) Datasets
  // =========================================================================
  const v10Dir = path.join(tmpDir, '3dtiles', 'demo-v10');
  fs.mkdirSync(path.join(v10Dir, 'tiles'), { recursive: true });
  const glbForB3dm = buildMinimalGlb({
    name: 'rainier-beacon-mesh',
    positions: [0, 0, 0, 10, 0, 0, 0, 10, 5],
    indices: [0, 1, 2],
  });
  const b3dmBytes = packB3dm({
    glbBytes: glbForB3dm,
    featureTableJson: { BATCH_LENGTH: 1 },
    batchTableJson: { name: ['RainierBeacon'], heightM: [4392] },
  });
  fs.writeFileSync(path.join(v10Dir, 'tiles', 'root.b3dm'), b3dmBytes);
  fs.writeFileSync(
    path.join(v10Dir, 'tileset.json'),
    JSON.stringify(
      {
        asset: { version: '1.0', tilesetVersion: '1.0.0-e2e' },
        geometricError: 120.0,
        root: {
          boundingVolume: {
            region: [-2.126, 0.816, -2.124, 0.819, 400.0, 4400.0],
          },
          geometricError: 0.0,
          refine: 'ADD',
          content: { uri: 'tiles/root.b3dm' },
        },
      },
      null,
      2,
    ),
  );
  // Create a symlink inside demo-v10 pointing outside the dataset root to verify symlink escape defense.
  const secretOutsidePath = path.join(tmpDir, 'outside-secret.txt');
  fs.writeFileSync(secretOutsidePath, 'TOP-SECRET-OUTSIDE-DATASET');
  fs.symlinkSync(secretOutsidePath, path.join(v10Dir, 'escape.b3dm'));

  server.mountThreeDTiles({
    id: 'demo-v10',
    name: 'OGC 3D Tiles 1.0 B3DM Demo',
    rootDir: v10Dir,
  });

  // 3D Tiles 1.1 (glTF 2.0 GLB + binary implicit tiling .subtree)
  const v11Dir = path.join(tmpDir, '3dtiles', 'demo-v11');
  fs.mkdirSync(path.join(v11Dir, 'content'), { recursive: true });
  fs.mkdirSync(path.join(v11Dir, 'subtrees'), { recursive: true });
  const v11Glb = buildMinimalGlb({
    name: 'implicit-root-tile',
    positions: [0, 0, 0, 25, 0, 0, 25, 25, 0, 0, 25, 12],
    indices: [0, 1, 2, 0, 2, 3],
  });
  const v11Subtree = buildImplicitSubtree({
    tileAvailabilityBits: new Uint8Array([0x01]),
    contentAvailabilityBits: new Uint8Array([0x01]),
    childSubtreeAvailabilityConstant: 0,
    availableCount: 1,
  });
  fs.writeFileSync(path.join(v11Dir, 'content', '0_0_0.glb'), v11Glb);
  fs.writeFileSync(path.join(v11Dir, 'subtrees', '0_0_0.subtree'), v11Subtree);
  fs.writeFileSync(
    path.join(v11Dir, 'tileset.json'),
    JSON.stringify(
      {
        asset: { version: '1.1' },
        geometricError: 256.0,
        root: {
          boundingVolume: {
            box: [0, 0, 0, 100, 0, 0, 0, 100, 0, 0, 0, 50],
          },
          geometricError: 32.0,
          refine: 'REPLACE',
          content: { uri: 'content/{level}_{x}_{y}.glb' },
          implicitTiling: {
            subdivisionScheme: 'QUADTREE',
            subtreeLevels: 2,
            availableLevels: 1,
            subtrees: { uri: 'subtrees/{level}_{x}_{y}.subtree' },
          },
        },
      },
      null,
      2,
    ),
  );
  server.mountThreeDTiles({
    id: 'demo-v11',
    name: 'OGC 3D Tiles 1.1 GLB Implicit Demo',
    rootDir: v11Dir,
  });

  // Verify invalid tileset.json fails validation cleanly.
  const badTilesetCheck = validateTilesetJson({ asset: { version: '0.9' }, geometricError: -1, root: {} });
  assert.equal(badTilesetCheck.valid, false, 'Invalid tileset.json must fail validation');
  assert(badTilesetCheck.errors.length >= 3);

  // =========================================================================
  // 4. Setup Private Multi-Tenant Dataset (tenant-alpha)
  // =========================================================================
  const alphaDir = path.join(tmpDir, '3dtiles', 'alpha-private');
  fs.mkdirSync(alphaDir, { recursive: true });
  fs.writeFileSync(path.join(alphaDir, 'root.glb'), v11Glb);
  fs.writeFileSync(
    path.join(alphaDir, 'tileset.json'),
    JSON.stringify(
      {
        asset: { version: '1.1' },
        geometricError: 10.0,
        root: {
          boundingVolume: { sphere: [0, 0, 0, 50] },
          geometricError: 0.0,
          content: { uri: 'root.glb' },
        },
      },
      null,
      2,
    ),
  );
  server.mountThreeDTiles({
    id: 'alpha-private',
    name: 'Tenant Alpha Private 3D Facility',
    rootDir: alphaDir,
    visibility: 'private',
    tenantId: 'tenant-alpha',
  });

  // =========================================================================
  // Start live HTTP server on 127.0.0.1:0
  // =========================================================================
  const { port, baseUrl } = await server.listen(0, '127.0.0.1');
  console.log(`[e2e] sdn-geospatial-server live on ${baseUrl}`);

  // -------------------------------------------------------------------------
  // ASSERTION GROUP 1: Quantized-Mesh 1.0 Terrain HTTP E2E
  // -------------------------------------------------------------------------
  const layerRes = await rawHttpRequest({ port, reqPath: '/api/v1/terrain/rainier-dem/layer.json' });
  assert.equal(layerRes.status, 200);
  assert.equal(layerRes.headers['access-control-allow-origin'], '*');
  const layerJson = JSON.parse(layerRes.body.toString('utf8'));
  assert.equal(layerJson.tilejson, '2.1.0');
  assert.equal(layerJson.format, 'quantized-mesh-1.0');
  assert.equal(layerJson.projection, 'EPSG:4326');
  assert.equal(layerJson.scheme, 'tms');
  assert.deepEqual(layerJson.extensions, ['octvertexnormals']);
  assert(Array.isArray(layerJson.available[TERRAIN_Z]), 'layer.json available[10] present');
  assert(layerJson.available[TERRAIN_Z][0].startX <= tileX && layerJson.available[TERRAIN_Z][0].endX >= tileX);
  assert(layerJson.available[TERRAIN_Z][0].startY <= tileY && layerJson.available[TERRAIN_Z][0].endY >= tileY);

  const terrainPath = `/api/v1/terrain/rainier-dem/${TERRAIN_Z}/${tileX}/${tileY}.terrain`;
  const terrainRes = await rawHttpRequest({ port, reqPath: terrainPath });
  assert.equal(terrainRes.status, 200);
  assert.equal(terrainRes.headers['content-encoding'], 'gzip');
  assert.equal(terrainRes.headers['content-type'], 'application/vnd.quantized-mesh;extensions=octvertexnormals');
  assert(terrainRes.headers.etag && terrainRes.headers.etag.startsWith('"'), 'Terrain tile ETag set');

  const terrainUncompressed = zlib.gunzipSync(terrainRes.body);
  const decodedMesh = decodeQuantizedMesh(terrainUncompressed);
  assert.equal(decodedMesh.vertexCount, rows * cols);
  assert.equal(decodedMesh.triangleCount, (rows - 1) * (cols - 1) * 2);
  assert.equal(decodedMesh.westIndices.length, rows);
  assert.equal(decodedMesh.eastIndices.length, rows);
  assert.equal(decodedMesh.southIndices.length, cols);
  assert.equal(decodedMesh.northIndices.length, cols);

  // Verify quantized edge coordinates lie exactly on boundary edges u=0/32767, v=0/32767.
  for (const idx of decodedMesh.westIndices) assert.equal(decodedMesh.u[idx], 0);
  for (const idx of decodedMesh.eastIndices) assert.equal(decodedMesh.u[idx], 32767);
  for (const idx of decodedMesh.southIndices) assert.equal(decodedMesh.v[idx], 0);
  for (const idx of decodedMesh.northIndices) assert.equal(decodedMesh.v[idx], 32767);

  // Verify minHeight/maxHeight accuracy < 1.0 m against analytic Mount Rainier peak (4392 m) and grid bounds.
  const minErr = Math.abs(decodedMesh.minimumHeight - analyticGridMin);
  const maxGridErr = Math.abs(decodedMesh.maximumHeight - analyticGridMax);
  const maxPeakErr = Math.abs(decodedMesh.maximumHeight - RAINIER_PEAK_M);
  assert(minErr < 1.0, `minHeight error ${minErr} m >= 1.0 m`);
  assert(maxGridErr < 1.0, `maxHeight grid error ${maxGridErr} m >= 1.0 m`);
  assert(maxPeakErr < 1.0, `Mount Rainier peak height error ${maxPeakErr} m >= 1.0 m`);

  // Verify WGS-84 ECEF tile center accuracy < 50 m.
  const expectedCenter = geodeticToEcef(
    0.5 * (tileBounds.westDeg + tileBounds.eastDeg),
    0.5 * (tileBounds.southDeg + tileBounds.northDeg),
    0.5 * (decodedMesh.minimumHeight + decodedMesh.maximumHeight),
  );
  const centerErrM = Math.hypot(
    decodedMesh.center.x - expectedCenter.x,
    decodedMesh.center.y - expectedCenter.y,
    decodedMesh.center.z - expectedCenter.z,
  );
  assert(centerErrM < 50.0, `ECEF center error ${centerErrM} m >= 50 m`);
  assert(decodedMesh.boundingSphere.radius > 5000, 'Bounding sphere radius covers z=10 tile');
  const hopMag = Math.hypot(
    decodedMesh.horizonOcclusionPoint.x,
    decodedMesh.horizonOcclusionPoint.y,
    decodedMesh.horizonOcclusionPoint.z,
  );
  assert(hopMag >= 1.0 && hopMag < 1.1, `Valid scaled horizonOcclusionPoint magnitude (${hopMag})`);

  // Verify octvertexnormals extension ID 1 is present, unit-length, and outward-pointing.
  assert(decodedMesh.extensions[QuantizedMeshExtensionIds.OCT_VERTEX_NORMALS], 'octvertexnormals extension present');
  assert.equal(decodedMesh.octVertexNormals.byteLength, decodedMesh.vertexCount * 2);
  assert.equal(decodedMesh.decodedNormals.length, decodedMesh.vertexCount);
  const centerRadialLen = Math.hypot(expectedCenter.x, expectedCenter.y, expectedCenter.z);
  const rx = expectedCenter.x / centerRadialLen;
  const ry = expectedCenter.y / centerRadialLen;
  const rz = expectedCenter.z / centerRadialLen;
  let minDot = Infinity;
  for (let i = 0; i < decodedMesh.decodedNormals.length; i++) {
    const n = decodedMesh.decodedNormals[i];
    const nLen = Math.hypot(n.x, n.y, n.z);
    assert(Math.abs(nLen - 1.0) < 1e-5, `Normal ${i} not unit length (${nLen})`);
    const dot = n.x * rx + n.y * ry + n.z * rz;
    if (dot < minDot) minDot = dot;
  }
  assert(minDot > 0.5, `All terrain vertex normals must face outward (min dot=${minDot})`);

  // Verify dequantized summit vertex recovers Mount Rainier peak within < 1.0 m.
  let highestDecodedM = -Infinity;
  for (let i = 0; i < decodedMesh.vertexCount; i++) {
    const vtx = dequantizeVertex(decodedMesh, i, tileBounds);
    if (vtx.heightM > highestDecodedM) highestDecodedM = vtx.heightM;
  }
  assert(Math.abs(highestDecodedM - RAINIER_PEAK_M) < 1.0);

  // Verify ETag -> 304 Not Modified on terrain tile.
  const terrain304 = await rawHttpRequest({
    port,
    reqPath: terrainPath,
    headers: { 'If-None-Match': terrainRes.headers.etag },
  });
  assert.equal(terrain304.status, 304);
  assert.equal(terrain304.body.byteLength, 0);

  // Verify $DTT-ingested adjacent tile serves properly over HTTP.
  const dttTileRes = await rawHttpRequest({
    port,
    reqPath: `/api/v1/terrain/rainier-dem/${TERRAIN_Z}/${tileX + 1}/${tileY}.terrain`,
  });
  assert.equal(dttTileRes.status, 200);
  const dttDecoded = decodeQuantizedMesh(zlib.gunzipSync(dttTileRes.body));
  assert.equal(dttDecoded.vertexCount, 81);
  assert(Math.abs(dttDecoded.minimumHeight - 520.0) < 0.01);
  assert(Math.abs(dttDecoded.maximumHeight - 640.0) < 0.01);

  console.log(
    `[e2e] PASS 1/4 Terrain Quantized-Mesh 1.0 + $DTT: peak=${decodedMesh.maximumHeight.toFixed(2)}m ` +
    `(err=${maxPeakErr.toFixed(3)}m), centerErr=${centerErrM.toExponential(2)}m, ` +
    `verts=${decodedMesh.vertexCount}, tris=${decodedMesh.triangleCount}, minNormalDot=${minDot.toFixed(4)}`,
  );

  // -------------------------------------------------------------------------
  // ASSERTION GROUP 2: MBTiles Imagery + WMTS 1.0.0 HTTP E2E
  // -------------------------------------------------------------------------
  const imgMetaRes = await rawHttpRequest({ port, reqPath: '/api/v1/imagery/earth-demo/metadata.json' });
  assert.equal(imgMetaRes.status, 200);
  const imgMeta = JSON.parse(imgMetaRes.body.toString('utf8'));
  assert.equal(imgMeta.tilejson, '2.1.0');
  assert.equal(imgMeta.format, 'png');
  assert.equal(imgMeta.maxzoom, 2);

  const wmtsRes = await rawHttpRequest({ port, reqPath: '/api/v1/imagery/earth-demo/WMTSCapabilities.xml' });
  assert.equal(wmtsRes.status, 200);
  assert.match(wmtsRes.headers['content-type'], /^application\/xml/);
  const wmtsXml = wmtsRes.body.toString('utf8');
  assert(wmtsXml.startsWith('<?xml version="1.0" encoding="UTF-8"?>'));
  assert(wmtsXml.includes('<Capabilities xmlns="http://www.opengis.net/wmts/1.0"'));
  assert(wmtsXml.includes('version="1.0.0"'));
  assert(wmtsXml.includes('<ows:ServiceType>OGC WMTS</ows:ServiceType>'));
  assert(wmtsXml.includes('<ows:Identifier>earth-demo</ows:Identifier>'));
  assert(wmtsXml.includes('<TileMatrixSet>GoogleMapsCompatible</TileMatrixSet>'));
  assert(wmtsXml.includes('</Capabilities>'));

  // XYZ request (2/1/1.png) flips to MBTiles TMS row 2 -> pngRed!
  const imgXyzRes = await rawHttpRequest({ port, reqPath: '/api/v1/imagery/earth-demo/2/1/1.png' });
  assert.equal(imgXyzRes.status, 200);
  assert.equal(imgXyzRes.headers['content-type'], 'image/png');
  assert.equal(imgXyzRes.headers['access-control-allow-origin'], '*');
  assert(imgXyzRes.headers['cache-control'].includes('max-age='));
  assert.deepEqual([...imgXyzRes.body.subarray(0, 4)], [0x89, 0x50, 0x4e, 0x47], 'PNG magic bytes match');
  assert.deepEqual(imgXyzRes.body, pngRed, 'XYZ (2,1,1) maps to MBTiles TMS (2,1,2) pngRed');

  // TMS requests (query ?scheme=tms and /tms/ path) fetch TMS row 2 (pngRed) and row 0 (pngBlue) directly.
  const imgTmsQueryRes = await rawHttpRequest({ port, reqPath: '/api/v1/imagery/earth-demo/2/1/2.png?scheme=tms' });
  assert.equal(imgTmsQueryRes.status, 200);
  assert.deepEqual(imgTmsQueryRes.body, pngRed, 'TMS query (2,1,2) matches pngRed');

  const imgTmsPathRes = await rawHttpRequest({ port, reqPath: '/api/v1/imagery/earth-demo/tms/2/1/0.png' });
  assert.equal(imgTmsPathRes.status, 200);
  assert.deepEqual(imgTmsPathRes.body, pngBlue, 'TMS path (2,1,0) matches pngBlue');

  // ETag -> 304 Not Modified on imagery tile.
  const img304Res = await rawHttpRequest({
    port,
    reqPath: '/api/v1/imagery/earth-demo/2/1/1.png',
    headers: { 'If-None-Match': imgXyzRes.headers.etag },
  });
  assert.equal(img304Res.status, 304);
  assert.equal(img304Res.body.byteLength, 0);

  // Missing tile -> 404.
  const imgMissingRes = await rawHttpRequest({ port, reqPath: '/api/v1/imagery/earth-demo/2/3/3.png' });
  assert.equal(imgMissingRes.status, 404);

  console.log('[e2e] PASS 2/4 Imagery MBTiles (XYZ/TMS row-flip, PNG magic, WMTS 1.0.0 XML, ETag/304, 404)');

  // -------------------------------------------------------------------------
  // ASSERTION GROUP 3: OGC 3D Tiles 1.0 (B3DM) & 1.1 (GLB + .subtree) E2E
  // -------------------------------------------------------------------------
  const ts10Res = await rawHttpRequest({ port, reqPath: '/api/v1/3dtiles/demo-v10/tileset.json' });
  assert.equal(ts10Res.status, 200);
  assert.equal(JSON.parse(ts10Res.body.toString('utf8')).asset.version, '1.0');

  const ts11Res = await rawHttpRequest({ port, reqPath: '/api/v1/3dtiles/demo-v11/tileset.json' });
  assert.equal(ts11Res.status, 200);
  assert.equal(JSON.parse(ts11Res.body.toString('utf8')).asset.version, '1.1');

  // B3DM full GET + binary parse + embedded glTF 2.0 magic check.
  const b3dmRes = await rawHttpRequest({ port, reqPath: '/api/v1/3dtiles/demo-v10/tiles/root.b3dm' });
  assert.equal(b3dmRes.status, 200);
  assert.equal(b3dmRes.headers['accept-ranges'], 'bytes');
  const parsedB3dm = unpackB3dm(b3dmRes.body);
  assert.equal(parsedB3dm.magic, 'b3dm');
  assert.equal(parsedB3dm.version, 1);
  assert.equal(parsedB3dm.featureTableJson.BATCH_LENGTH, 1);
  assert.deepEqual(parsedB3dm.batchTableJson.name, ['RainierBeacon']);
  assert.equal(parsedB3dm.glbMagic, GLTF_MAGIC, 'Embedded glTF 2.0 magic 0x46546C67 verified');

  // 3D Tiles 1.1 GLB + binary implicit .subtree GET.
  const glbRes = await rawHttpRequest({ port, reqPath: '/api/v1/3dtiles/demo-v11/content/0_0_0.glb' });
  assert.equal(glbRes.status, 200);
  assert.equal(glbRes.headers['content-type'], 'model/gltf-binary');
  assert.equal(glbRes.body.readUInt32LE(0), GLTF_MAGIC);

  const subtreeRes = await rawHttpRequest({ port, reqPath: '/api/v1/3dtiles/demo-v11/subtrees/0_0_0.subtree' });
  assert.equal(subtreeRes.status, 200);
  const parsedSubtree = parseImplicitSubtree(subtreeRes.body);
  assert.equal(parsedSubtree.magic, 'subt');
  assert.equal(parsedSubtree.version, 1);
  assert.equal(parsedSubtree.json.tileAvailability.availableCount, 1);

  // HTTP Range: bytes=0-15 -> 206 Partial Content + exact Content-Range & slice.
  const rangeRes = await rawHttpRequest({
    port,
    reqPath: '/api/v1/3dtiles/demo-v10/tiles/root.b3dm',
    headers: { Range: 'bytes=0-15' },
  });
  assert.equal(rangeRes.status, 206);
  assert.equal(rangeRes.headers['content-range'], `bytes 0-15/${b3dmBytes.byteLength}`);
  assert.equal(Number(rangeRes.headers['content-length']), 16);
  assert.deepEqual(rangeRes.body, Buffer.from(b3dmBytes.subarray(0, 16)));

  // Unsatisfiable range -> 416.
  const badRangeRes = await rawHttpRequest({
    port,
    reqPath: '/api/v1/3dtiles/demo-v10/tiles/root.b3dm',
    headers: { Range: 'bytes=999999-1000010' },
  });
  assert.equal(badRangeRes.status, 416);

  // HEAD request returns exact Content-Length with empty body.
  const headRes = await rawHttpRequest({
    port,
    method: 'HEAD',
    reqPath: '/api/v1/3dtiles/demo-v10/tiles/root.b3dm',
  });
  assert.equal(headRes.status, 200);
  assert.equal(Number(headRes.headers['content-length']), b3dmBytes.byteLength);
  assert.equal(headRes.headers['accept-ranges'], 'bytes');
  assert.equal(headRes.body.byteLength, 0);

  // Path traversal & symlink escape attacks must return 400 or 403.
  const traversalRaw = await rawHttpRequest({ port, reqPath: '/api/v1/3dtiles/demo-v10/../../etc/passwd' });
  assert(
    traversalRaw.status === 400 || traversalRaw.status === 403,
    `Expected 400/403 on raw path traversal, got ${traversalRaw.status}`,
  );
  const traversalEncoded = await rawHttpRequest({
    port,
    reqPath: '/api/v1/3dtiles/demo-v10/%2e%2e/%2e%2e/etc/passwd',
  });
  assert(
    traversalEncoded.status === 400 || traversalEncoded.status === 403,
    `Expected 400/403 on encoded path traversal, got ${traversalEncoded.status}`,
  );
  const symlinkEscape = await rawHttpRequest({ port, reqPath: '/api/v1/3dtiles/demo-v10/escape.b3dm' });
  assert.equal(symlinkEscape.status, 403, 'Symlink escaping dataset root must be rejected with 403');

  console.log('[e2e] PASS 3/4 OGC 3D Tiles 1.0 (B3DM) & 1.1 (GLB/.subtree), Range 206/416, HEAD, traversal/symlink defense');

  // -------------------------------------------------------------------------
  // ASSERTION GROUP 4: Multi-Tenant Access Control, CORS, /healthz & Catalog
  // -------------------------------------------------------------------------
  const privNoAuth = await rawHttpRequest({ port, reqPath: '/api/v1/3dtiles/alpha-private/tileset.json' });
  assert.equal(privNoAuth.status, 401);
  assert(privNoAuth.headers['www-authenticate']?.includes('Bearer'));

  const privBadToken = await rawHttpRequest({
    port,
    reqPath: '/api/v1/3dtiles/alpha-private/tileset.json',
    headers: { Authorization: 'Bearer tok-invalid' },
  });
  assert.equal(privBadToken.status, 401);

  const privWrongTenant = await rawHttpRequest({
    port,
    reqPath: '/api/v1/3dtiles/alpha-private/tileset.json',
    headers: { Authorization: 'Bearer tok-beta' },
  });
  assert.equal(privWrongTenant.status, 403);

  const privRightTenant = await rawHttpRequest({
    port,
    reqPath: '/api/v1/3dtiles/alpha-private/tileset.json',
    headers: { Authorization: 'Bearer tok-alpha' },
  });
  assert.equal(privRightTenant.status, 200);
  assert.equal(JSON.parse(privRightTenant.body.toString('utf8')).asset.version, '1.1');

  // CORS preflight OPTIONS -> 204
  const corsRes = await rawHttpRequest({ port, method: 'OPTIONS', reqPath: '/api/v1/geospatial/catalog' });
  assert.equal(corsRes.status, 204);
  assert.equal(corsRes.headers['access-control-allow-origin'], '*');

  // Health endpoint
  const healthRes = await rawHttpRequest({ port, reqPath: '/healthz' });
  assert.equal(healthRes.status, 200);
  const health = JSON.parse(healthRes.body.toString('utf8'));
  assert.equal(health.status, 'ok');
  assert.deepEqual(health.datasets, { terrain: 1, imagery: 1, threeDTiles: 3 });

  // Catalog unauthenticated: shows public datasets only (never leaks private tenant datasets)
  const catPublicRes = await rawHttpRequest({ port, reqPath: '/api/v1/geospatial/catalog' });
  assert.equal(catPublicRes.status, 200);
  const catPublic = JSON.parse(catPublicRes.body.toString('utf8'));
  assert.match(catPublic.catalogSha256, /^[a-f0-9]{64}$/);
  assert.deepEqual(
    catPublic.datasets.map((d) => d.id).sort(),
    ['demo-v10', 'demo-v11', 'earth-demo', 'rainier-dem'],
  );
  for (const ds of catPublic.datasets) {
    assert.equal(ds.visibility, 'public');
    assert.match(ds.manifestSha256, /^[a-f0-9]{64}$/);
  }

  // Catalog authenticated as tenant-alpha: includes alpha-private
  const catAlphaRes = await rawHttpRequest({
    port,
    reqPath: '/api/v1/geospatial/catalog',
    headers: { Authorization: 'Bearer tok-alpha' },
  });
  assert.equal(catAlphaRes.status, 200);
  const catAlpha = JSON.parse(catAlphaRes.body.toString('utf8'));
  assert.deepEqual(
    catAlpha.datasets.map((d) => d.id).sort(),
    ['alpha-private', 'demo-v10', 'demo-v11', 'earth-demo', 'rainier-dem'],
  );
  const alphaEntry = catAlpha.datasets.find((d) => d.id === 'alpha-private');
  assert.equal(alphaEntry.visibility, 'private');
  assert.equal(alphaEntry.tenantId, 'tenant-alpha');

  // Catalog authenticated as tenant-beta: does NOT include alpha-private
  const catBetaRes = await rawHttpRequest({
    port,
    reqPath: '/api/v1/geospatial/catalog',
    headers: { Authorization: 'Bearer tok-beta' },
  });
  assert.equal(catBetaRes.status, 200);
  const catBeta = JSON.parse(catBetaRes.body.toString('utf8'));
  assert(!catBeta.datasets.some((d) => d.id === 'alpha-private'), 'tenant-beta must not see alpha-private');

  // Verify dataDir auto-discovery mounts terrain, imagery, and 3D Tiles (including private dataset.json)
  fs.writeFileSync(
    path.join(alphaDir, 'dataset.json'),
    JSON.stringify({ visibility: 'private', tenantId: 'tenant-alpha', name: 'Tenant Alpha Private 3D Facility' }),
  );
  const autoServer = createGeospatialServer({ dataDir: tmpDir });
  try {
    assert(autoServer.datasets.terrain.has('rainier-dem'), 'auto-discovered terrain sqlite');
    assert(autoServer.datasets.imagery.has('earth-demo'), 'auto-discovered imagery mbtiles');
    assert(autoServer.datasets.threeDTiles.has('demo-v10'), 'auto-discovered 3D Tiles 1.0');
    assert(autoServer.datasets.threeDTiles.has('demo-v11'), 'auto-discovered 3D Tiles 1.1');
    assert.equal(autoServer.datasets.threeDTiles.get('alpha-private')?.visibility, 'private');
    assert.equal(autoServer.datasets.threeDTiles.get('alpha-private')?.tenantId, 'tenant-alpha');
  } finally {
    await autoServer.close();
  }

  console.log('[e2e] PASS 4/4 Multi-Tenant Access Control (401/403/200), CORS, /healthz, dataDir auto-discovery & SHA-256 Catalog');
  console.log('GEOSPATIAL SERVER E2E PASS: all 4 subsystems verified over live loopback HTTP');
} finally {
  await server.close();
  fs.rmSync(tmpDir, { recursive: true, force: true });
}
