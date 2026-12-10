/**
 * Unified Self-Hosted Geospatial Tile Server (Terrain, Imagery, 3D Tiles, Multi-Tenant Auth & Catalog).
 *
 * Routes:
 *   - GET/HEAD /healthz
 *   - GET/HEAD /api/v1/geospatial/catalog
 *   - GET/HEAD /api/v1/terrain/:dataset/layer.json
 *   - GET/HEAD /api/v1/terrain/:dataset/:z/:x/:y.terrain
 *   - GET/HEAD /api/v1/imagery/:dataset/metadata.json
 *   - GET/HEAD /api/v1/imagery/:dataset/WMTSCapabilities.xml
 *   - GET/HEAD /api/v1/imagery/:dataset/:z/:x/:y.:ext
 *   - GET/HEAD /api/v1/imagery/:dataset/xyz/:z/:x/:y.:ext
 *   - GET/HEAD /api/v1/imagery/:dataset/tms/:z/:x/:y.:ext
 *   - GET/HEAD /api/v1/3dtiles/:dataset/tileset.json
 *   - GET/HEAD /api/v1/3dtiles/:dataset/*
 */

import crypto from 'node:crypto';
import fs from 'node:fs';
import http from 'node:http';
import path from 'node:path';
import { TerrainDataset } from './terrainService.mjs';
import { ImageryDataset } from './imageryService.mjs';
import { ThreeDTilesDataset, parseByteRange } from './threeDTilesService.mjs';

const CORS_HEADERS = Object.freeze({
  'Access-Control-Allow-Origin': '*',
  'Access-Control-Allow-Methods': 'GET, HEAD, OPTIONS',
  'Access-Control-Allow-Headers': 'Authorization, Range, If-None-Match, Content-Type',
  'Access-Control-Expose-Headers': 'ETag, Content-Range, Accept-Ranges, Content-Length, Content-Encoding',
});

function extractBearerToken(authHeader) {
  if (!authHeader || typeof authHeader !== 'string') return null;
  const match = authHeader.match(/^\s*Bearer\s+(\S+)\s*$/i);
  return match ? match[1] : null;
}

function etagMatches(ifNoneMatch, etag) {
  if (!ifNoneMatch || !etag) return false;
  const normalize = (v) => v.trim().replace(/^W\//, '');
  const target = normalize(etag);
  for (const part of String(ifNoneMatch).split(',')) {
    const candidate = normalize(part);
    if (candidate === '*' || candidate === target) {
      return true;
    }
  }
  return false;
}

function sendJson(res, status, payload, extraHeaders = {}, headOnly = false) {
  const body = Buffer.from(JSON.stringify(payload), 'utf8');
  res.writeHead(status, {
    ...CORS_HEADERS,
    'Content-Type': 'application/json; charset=utf-8',
    'Content-Length': body.byteLength,
    ...extraHeaders,
  });
  res.end(headOnly ? undefined : body);
}

function sendBytes(res, status, bytes, headers = {}, headOnly = false) {
  const buf = Buffer.isBuffer(bytes) ? bytes : Buffer.from(bytes);
  res.writeHead(status, {
    ...CORS_HEADERS,
    'Content-Length': buf.byteLength,
    ...headers,
  });
  res.end(headOnly ? undefined : buf);
}

function sendNotModified(res, etag, cacheControl) {
  res.writeHead(304, {
    ...CORS_HEADERS,
    ETag: etag,
    'Cache-Control': cacheControl,
  });
  res.end();
}

function readOptionalDatasetMeta(metaPath) {
  if (!fs.existsSync(metaPath)) return {};
  try {
    return JSON.parse(fs.readFileSync(metaPath, 'utf8'));
  } catch {
    return {};
  }
}

function hasUnsafeRawPath(rawPath) {
  if (/[\0\\]/.test(rawPath) || /%00|%5c/i.test(rawPath)) {
    return { unsafe: true, status: 400, error: 'Malformed path characters' };
  }
  const segments = rawPath.split('/');
  for (const seg of segments) {
    if (seg === '..' || seg === '.') {
      return { unsafe: true, status: 403, error: 'Path traversal rejected' };
    }
    if (/%2e/i.test(seg) || /%2f/i.test(seg)) {
      let dec;
      try {
        dec = decodeURIComponent(seg);
      } catch {
        return { unsafe: true, status: 400, error: 'Malformed percent-encoding' };
      }
      if (dec === '..' || dec === '.' || dec.includes('..') || dec.includes('/') || dec.includes('\\') || dec.includes('\0')) {
        return { unsafe: true, status: 403, error: 'Encoded path traversal rejected' };
      }
    }
  }
  return { unsafe: false };
}

async function authorizeDataset(dataset, req, rawPath, authVerifier) {
  if (dataset.visibility !== 'private') {
    return { allowed: true };
  }
  const token = extractBearerToken(req.headers.authorization);
  if (!token) {
    return { allowed: false, status: 401, error: 'Missing Bearer token' };
  }
  if (typeof authVerifier !== 'function') {
    return { allowed: false, status: 401, error: 'Authentication verifier not configured' };
  }
  let verdict;
  try {
    verdict = await authVerifier(token, {
      tenantId: dataset.tenantId,
      datasetId: dataset.id,
      kind: dataset.kind,
      method: req.method,
      path: rawPath,
    });
  } catch {
    return { allowed: false, status: 401, error: 'Token verification failed' };
  }

  if (verdict === true) {
    return { allowed: true };
  }
  if (verdict === false || verdict == null) {
    return { allowed: false, status: 401, error: 'Invalid Bearer token' };
  }
  if (typeof verdict === 'object') {
    if (verdict.status === 401 || verdict.status === 403) {
      return {
        allowed: false,
        status: verdict.status,
        error: verdict.error ?? (verdict.status === 401 ? 'Unauthorized' : 'Forbidden'),
      };
    }
    if (verdict.authenticated === false) {
      return { allowed: false, status: 401, error: verdict.error ?? 'Invalid Bearer token' };
    }
    if (verdict.allowed === false) {
      return { allowed: false, status: 403, error: verdict.error ?? 'Access denied for tenant dataset' };
    }
    if (dataset.tenantId && verdict.tenantId && verdict.tenantId !== dataset.tenantId) {
      return { allowed: false, status: 403, error: 'Cross-tenant access denied' };
    }
    if (verdict.allowed === true || verdict.authenticated === true) {
      return { allowed: true };
    }
  }
  return { allowed: false, status: 403, error: 'Access denied' };
}

/**
 * Create a unified self-hosted geospatial HTTP server serving Terrain, Imagery, and 3D Tiles.
 *
 * @param {{
 *   dataDir?: string,
 *   authVerifier?: (token: string, ctx: { tenantId: string|null, datasetId: string, kind: string, method: string, path: string }) => Promise<any>|any,
 *   logger?: { info?: Function, warn?: Function, error?: Function },
 * }} [options]
 */
export function createGeospatialServer({ dataDir = null, authVerifier = null, logger = null } = {}) {
  const startedAt = Date.now();
  const terrainDatasets = new Map();
  const imageryDatasets = new Map();
  const threeDTilesDatasets = new Map();

  function mountTerrain(spec) {
    const ds = spec instanceof TerrainDataset ? spec : new TerrainDataset(spec);
    if (terrainDatasets.has(ds.id)) {
      terrainDatasets.get(ds.id).close();
    }
    terrainDatasets.set(ds.id, ds);
    return ds;
  }

  function mountImagery(spec) {
    const ds = spec instanceof ImageryDataset ? spec : new ImageryDataset(spec);
    if (imageryDatasets.has(ds.id)) {
      imageryDatasets.get(ds.id).close();
    }
    imageryDatasets.set(ds.id, ds);
    return ds;
  }

  function mountThreeDTiles(spec) {
    const ds = spec instanceof ThreeDTilesDataset ? spec : new ThreeDTilesDataset(spec);
    if (threeDTilesDatasets.has(ds.id)) {
      threeDTilesDatasets.get(ds.id).close();
    }
    threeDTilesDatasets.set(ds.id, ds);
    return ds;
  }

  function unmountDataset(kind, id) {
    const map = kind === 'terrain' ? terrainDatasets : kind === 'imagery' ? imageryDatasets : threeDTilesDatasets;
    const existing = map.get(id);
    if (existing) {
      existing.close();
      map.delete(id);
      return true;
    }
    return false;
  }

  function discoverDataDir(root) {
    if (!root || !fs.existsSync(root)) return;

    const terrainDir = path.join(root, 'terrain');
    if (fs.existsSync(terrainDir) && fs.statSync(terrainDir).isDirectory()) {
      for (const entry of fs.readdirSync(terrainDir, { withFileTypes: true })) {
        const full = path.join(terrainDir, entry.name);
        if (entry.isFile() && /\.(sqlite|sqlite3|db)$/i.test(entry.name)) {
          const id = entry.name.replace(/\.(sqlite|sqlite3|db)$/i, '');
          const meta = readOptionalDatasetMeta(path.join(terrainDir, `${id}.dataset.json`));
          mountTerrain({ ...meta, id, sqlitePath: full });
        } else if (entry.isDirectory()) {
          const meta = readOptionalDatasetMeta(path.join(full, 'dataset.json'));
          mountTerrain({ ...meta, id: entry.name, rootDir: full });
        }
      }
    }

    const imageryDir = path.join(root, 'imagery');
    if (fs.existsSync(imageryDir) && fs.statSync(imageryDir).isDirectory()) {
      for (const entry of fs.readdirSync(imageryDir, { withFileTypes: true })) {
        const full = path.join(imageryDir, entry.name);
        if (entry.isFile() && /\.mbtiles$/i.test(entry.name)) {
          const id = entry.name.replace(/\.mbtiles$/i, '');
          const meta = readOptionalDatasetMeta(path.join(imageryDir, `${id}.dataset.json`));
          mountImagery({ ...meta, id, mbtilesPath: full });
        } else if (entry.isDirectory()) {
          const meta = readOptionalDatasetMeta(path.join(full, 'dataset.json'));
          mountImagery({ ...meta, id: entry.name, rootDir: full });
        }
      }
    }

    const tilesDir = path.join(root, '3dtiles');
    if (fs.existsSync(tilesDir) && fs.statSync(tilesDir).isDirectory()) {
      for (const entry of fs.readdirSync(tilesDir, { withFileTypes: true })) {
        if (!entry.isDirectory()) continue;
        const full = path.join(tilesDir, entry.name);
        if (!fs.existsSync(path.join(full, 'tileset.json'))) continue;
        const meta = readOptionalDatasetMeta(path.join(full, 'dataset.json'));
        mountThreeDTiles({ ...meta, id: entry.name, rootDir: full });
      }
    }
  }

  if (dataDir) {
    discoverDataDir(dataDir);
  }

  async function handleRequest(req, res) {
    const method = (req.method || 'GET').toUpperCase();
    if (method === 'OPTIONS') {
      res.writeHead(204, CORS_HEADERS);
      res.end();
      return;
    }
    if (method !== 'GET' && method !== 'HEAD') {
      sendJson(res, 405, { error: 'Method not allowed' }, { Allow: 'GET, HEAD, OPTIONS' });
      return;
    }
    const headOnly = method === 'HEAD';

    const rawUrl = req.url || '/';
    const qIdx = rawUrl.indexOf('?');
    const rawPath = qIdx >= 0 ? rawUrl.slice(0, qIdx) : rawUrl;
    const rawQuery = qIdx >= 0 ? rawUrl.slice(qIdx + 1) : '';
    const searchParams = new URLSearchParams(rawQuery);

    const safety = hasUnsafeRawPath(rawPath);
    if (safety.unsafe) {
      sendJson(res, safety.status, { error: safety.error }, {}, headOnly);
      return;
    }

    const hostHeader = req.headers.host || '127.0.0.1';
    const origin = `http://${hostHeader}`;

    // 1. Health probe
    if (rawPath === '/healthz') {
      sendJson(
        res,
        200,
        {
          status: 'ok',
          service: 'sdn-geospatial-server',
          uptimeSeconds: Number(((Date.now() - startedAt) / 1000).toFixed(3)),
          datasets: {
            terrain: terrainDatasets.size,
            imagery: imageryDatasets.size,
            threeDTiles: threeDTilesDatasets.size,
          },
        },
        { 'Cache-Control': 'no-store' },
        headOnly,
      );
      return;
    }

    // 2. Unified Geospatial Catalog
    if (rawPath === '/api/v1/geospatial/catalog') {
      const visibleDatasets = [];
      const allDatasets = [
        ...terrainDatasets.values(),
        ...imageryDatasets.values(),
        ...threeDTilesDatasets.values(),
      ];
      for (const ds of allDatasets) {
        if (ds.visibility === 'private') {
          const auth = await authorizeDataset(ds, req, rawPath, authVerifier);
          if (!auth.allowed) continue;
        }
        visibleDatasets.push(ds.getCatalogEntry());
      }
      visibleDatasets.sort((a, b) => a.kind.localeCompare(b.kind) || a.id.localeCompare(b.id));

      const catalogHasher = crypto.createHash('sha256');
      for (const item of visibleDatasets) {
        catalogHasher.update(`${item.kind}:${item.id}:${item.manifestSha256}\n`);
      }

      const body = {
        service: 'sdn-geospatial-server',
        version: '1.0',
        generatedAt: new Date().toISOString(),
        catalogSha256: catalogHasher.digest('hex'),
        datasets: visibleDatasets,
      };
      sendJson(res, 200, body, { 'Cache-Control': 'no-cache' }, headOnly);
      return;
    }

    // 3. Terrain routes: /api/v1/terrain/:dataset/...
    if (rawPath.startsWith('/api/v1/terrain/')) {
      const rest = rawPath.slice('/api/v1/terrain/'.length);
      const slash = rest.indexOf('/');
      if (slash <= 0) {
        sendJson(res, 404, { error: 'Not found' }, {}, headOnly);
        return;
      }
      const datasetId = rest.slice(0, slash);
      const subPath = rest.slice(slash + 1);
      const ds = terrainDatasets.get(datasetId);
      if (!ds) {
        sendJson(res, 404, { error: `Unknown terrain dataset "${datasetId}"` }, {}, headOnly);
        return;
      }
      const auth = await authorizeDataset(ds, req, rawPath, authVerifier);
      if (!auth.allowed) {
        const extra = auth.status === 401 ? { 'WWW-Authenticate': 'Bearer realm="sdn-geospatial"' } : {};
        sendJson(res, auth.status, { error: auth.error }, extra, headOnly);
        return;
      }

      const cacheControl = ds.visibility === 'private' ? 'private, max-age=300' : 'public, max-age=3600';
      if (subPath === 'layer.json') {
        const layerJson = ds.getLayerJson();
        const bytes = Buffer.from(JSON.stringify(layerJson), 'utf8');
        const etag = `"${crypto.createHash('sha256').update(bytes).digest('hex').slice(0, 24)}"`;
        if (etagMatches(req.headers['if-none-match'], etag)) {
          sendNotModified(res, etag, cacheControl);
          return;
        }
        sendBytes(
          res,
          200,
          bytes,
          {
            'Content-Type': 'application/json; charset=utf-8',
            ETag: etag,
            'Cache-Control': cacheControl,
          },
          headOnly,
        );
        return;
      }

      const tileMatch = subPath.match(/^(\d+)\/(\d+)\/(\d+)\.terrain$/);
      if (tileMatch) {
        const z = Number(tileMatch[1]);
        const x = Number(tileMatch[2]);
        const y = Number(tileMatch[3]);
        const tile = ds.getTile(z, x, y);
        if (!tile) {
          sendJson(res, 404, { error: `Terrain tile ${z}/${x}/${y} not found` }, {}, headOnly);
          return;
        }
        if (etagMatches(req.headers['if-none-match'], tile.etag)) {
          sendNotModified(res, tile.etag, cacheControl);
          return;
        }
        sendBytes(
          res,
          200,
          tile.gzippedBytes,
          {
            'Content-Type': tile.contentType,
            'Content-Encoding': 'gzip',
            ETag: tile.etag,
            'Cache-Control': cacheControl,
            Vary: 'Accept-Encoding',
          },
          headOnly,
        );
        return;
      }

      sendJson(res, 404, { error: 'Terrain resource not found' }, {}, headOnly);
      return;
    }

    // 4. Imagery routes: /api/v1/imagery/:dataset/...
    if (rawPath.startsWith('/api/v1/imagery/')) {
      const rest = rawPath.slice('/api/v1/imagery/'.length);
      const slash = rest.indexOf('/');
      if (slash <= 0) {
        sendJson(res, 404, { error: 'Not found' }, {}, headOnly);
        return;
      }
      const datasetId = rest.slice(0, slash);
      const subPath = rest.slice(slash + 1);
      const ds = imageryDatasets.get(datasetId);
      if (!ds) {
        sendJson(res, 404, { error: `Unknown imagery dataset "${datasetId}"` }, {}, headOnly);
        return;
      }
      const auth = await authorizeDataset(ds, req, rawPath, authVerifier);
      if (!auth.allowed) {
        const extra = auth.status === 401 ? { 'WWW-Authenticate': 'Bearer realm="sdn-geospatial"' } : {};
        sendJson(res, auth.status, { error: auth.error }, extra, headOnly);
        return;
      }

      const cacheControl = ds.visibility === 'private' ? 'private, max-age=300' : 'public, max-age=3600';

      if (subPath === 'metadata.json') {
        const meta = ds.getMetadataJson(origin);
        const bytes = Buffer.from(JSON.stringify(meta), 'utf8');
        const etag = `"${crypto.createHash('sha256').update(bytes).digest('hex').slice(0, 24)}"`;
        if (etagMatches(req.headers['if-none-match'], etag)) {
          sendNotModified(res, etag, cacheControl);
          return;
        }
        sendBytes(
          res,
          200,
          bytes,
          {
            'Content-Type': 'application/json; charset=utf-8',
            ETag: etag,
            'Cache-Control': cacheControl,
          },
          headOnly,
        );
        return;
      }

      if (subPath === 'WMTSCapabilities.xml') {
        const xml = ds.getWmtsCapabilitiesXml(origin);
        const bytes = Buffer.from(xml, 'utf8');
        const etag = `"${crypto.createHash('sha256').update(bytes).digest('hex').slice(0, 24)}"`;
        if (etagMatches(req.headers['if-none-match'], etag)) {
          sendNotModified(res, etag, cacheControl);
          return;
        }
        sendBytes(
          res,
          200,
          bytes,
          {
            'Content-Type': 'application/xml; charset=utf-8',
            ETag: etag,
            'Cache-Control': cacheControl,
          },
          headOnly,
        );
        return;
      }

      const tileMatch = subPath.match(/^(?:(xyz|tms)\/)?(\d+)\/(\d+)\/(\d+)\.(png|jpe?g|webp)$/i);
      if (tileMatch) {
        const pathScheme = tileMatch[1]?.toLowerCase() ?? null;
        const queryScheme = searchParams.get('scheme')?.toLowerCase() ?? null;
        const requestScheme = pathScheme || (queryScheme === 'tms' || queryScheme === 'xyz' ? queryScheme : null);
        const z = Number(tileMatch[2]);
        const x = Number(tileMatch[3]);
        const y = Number(tileMatch[4]);
        const ext = tileMatch[5].toLowerCase();

        const tile = ds.getTile(z, x, y, ext, { requestScheme });
        if (!tile) {
          sendJson(res, 404, { error: `Imagery tile ${z}/${x}/${y}.${ext} not found` }, {}, headOnly);
          return;
        }
        if (etagMatches(req.headers['if-none-match'], tile.etag)) {
          sendNotModified(res, tile.etag, cacheControl);
          return;
        }
        sendBytes(
          res,
          200,
          tile.bytes,
          {
            'Content-Type': tile.contentType,
            ETag: tile.etag,
            'Cache-Control': cacheControl,
          },
          headOnly,
        );
        return;
      }

      sendJson(res, 404, { error: 'Imagery resource not found' }, {}, headOnly);
      return;
    }

    // 5. OGC 3D Tiles routes: /api/v1/3dtiles/:dataset/*
    if (rawPath.startsWith('/api/v1/3dtiles/')) {
      const rest = rawPath.slice('/api/v1/3dtiles/'.length);
      const slash = rest.indexOf('/');
      if (slash <= 0) {
        sendJson(res, 404, { error: 'Not found' }, {}, headOnly);
        return;
      }
      const datasetId = rest.slice(0, slash);
      const relPath = rest.slice(slash + 1);
      const ds = threeDTilesDatasets.get(datasetId);
      if (!ds) {
        sendJson(res, 404, { error: `Unknown 3D Tiles dataset "${datasetId}"` }, {}, headOnly);
        return;
      }
      const auth = await authorizeDataset(ds, req, rawPath, authVerifier);
      if (!auth.allowed) {
        const extra = auth.status === 401 ? { 'WWW-Authenticate': 'Bearer realm="sdn-geospatial"' } : {};
        sendJson(res, auth.status, { error: auth.error }, extra, headOnly);
        return;
      }

      const asset = ds.getAsset(relPath);
      if (!asset.ok) {
        sendJson(res, asset.status, { error: asset.error }, {}, headOnly);
        return;
      }

      const cacheControl = ds.visibility === 'private' ? 'private, max-age=300' : 'public, max-age=3600';
      const rangeHeader = req.headers.range;

      if (!rangeHeader && etagMatches(req.headers['if-none-match'], asset.etag)) {
        sendNotModified(res, asset.etag, cacheControl);
        return;
      }

      if (rangeHeader) {
        const parsed = parseByteRange(rangeHeader, asset.size);
        if (!parsed || !parsed.valid) {
          res.writeHead(416, {
            ...CORS_HEADERS,
            'Content-Range': `bytes */${asset.size}`,
            'Accept-Ranges': 'bytes',
          });
          res.end();
          return;
        }
        const slice = asset.bytes.subarray(parsed.start, parsed.end + 1);
        sendBytes(
          res,
          206,
          slice,
          {
            'Content-Type': asset.contentType,
            'Content-Range': `bytes ${parsed.start}-${parsed.end}/${asset.size}`,
            'Accept-Ranges': 'bytes',
            ETag: asset.etag,
            'Cache-Control': cacheControl,
          },
          headOnly,
        );
        return;
      }

      sendBytes(
        res,
        200,
        asset.bytes,
        {
          'Content-Type': asset.contentType,
          'Accept-Ranges': 'bytes',
          ETag: asset.etag,
          'Cache-Control': cacheControl,
        },
        headOnly,
      );
      return;
    }

    sendJson(res, 404, { error: 'Not found' }, {}, headOnly);
  }

  const httpServer = http.createServer((req, res) => {
    Promise.resolve(handleRequest(req, res)).catch((err) => {
      if (logger?.error) logger.error(err);
      if (!res.headersSent) {
        sendJson(res, 500, { error: 'Internal server error' });
      } else {
        res.end();
      }
    });
  });

  async function listen(port = 0, host = '127.0.0.1') {
    await new Promise((resolve, reject) => {
      httpServer.once('error', reject);
      httpServer.listen(port, host, () => {
        httpServer.removeListener('error', reject);
        resolve();
      });
    });
    const addr = httpServer.address();
    const resolvedPort = typeof addr === 'object' && addr ? addr.port : port;
    const resolvedHost = typeof addr === 'object' && addr ? addr.address : host;
    const baseUrl = `http://${resolvedHost}:${resolvedPort}`;
    if (logger?.info) logger.info(`sdn-geospatial-server listening on ${baseUrl}`);
    return { port: resolvedPort, host: resolvedHost, baseUrl };
  }

  async function close() {
    for (const ds of terrainDatasets.values()) ds.close();
    for (const ds of imageryDatasets.values()) ds.close();
    for (const ds of threeDTilesDatasets.values()) ds.close();
    terrainDatasets.clear();
    imageryDatasets.clear();
    threeDTilesDatasets.clear();
    if (httpServer.listening) {
      await new Promise((resolve, reject) => {
        httpServer.close((err) => (err ? reject(err) : resolve()));
      });
    }
  }

  return {
    httpServer,
    mountTerrain,
    mountImagery,
    mountThreeDTiles,
    unmountDataset,
    discoverDataDir,
    listen,
    close,
    get datasets() {
      return {
        terrain: terrainDatasets,
        imagery: imageryDatasets,
        threeDTiles: threeDTilesDatasets,
      };
    },
  };
}
