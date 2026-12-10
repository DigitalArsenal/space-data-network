/**
 * Imagery Tile Service (MBTiles via node:sqlite or filesystem directory tree).
 *
 * Serves:
 *   - GET /api/v1/imagery/:dataset/metadata.json
 *   - GET /api/v1/imagery/:dataset/WMTSCapabilities.xml
 *   - GET /api/v1/imagery/:dataset/:z/:x/:y.:ext          (default XYZ; ?scheme=tms for TMS)
 *   - GET /api/v1/imagery/:dataset/xyz/:z/:x/:y.:ext
 *   - GET /api/v1/imagery/:dataset/tms/:z/:x/:y.:ext
 */

import crypto from 'node:crypto';
import fs from 'node:fs';
import path from 'node:path';
import { DatabaseSync } from 'node:sqlite';

const FORMAT_MIME = Object.freeze({
  png: 'image/png',
  jpg: 'image/jpeg',
  jpeg: 'image/jpeg',
  webp: 'image/webp',
});

const CANONICAL_EXT = Object.freeze({
  png: 'png',
  jpg: 'jpg',
  jpeg: 'jpg',
  webp: 'webp',
});

// OGC Web Mercator Quad (GoogleMapsCompatible) scale denominator at zoom 0 (0.28 mm/px)
const WMTS_ZOOM0_SCALE_DENOM = 559082264.0287178;
const WEB_MERCATOR_ORIGIN = 20037508.342789244;

function sha256Hex(bytes) {
  return crypto.createHash('sha256').update(bytes).digest('hex');
}

function makeEtag(bytes) {
  return `"${sha256Hex(bytes).slice(0, 24)}"`;
}

function escapeXml(value) {
  return String(value ?? '')
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&apos;');
}

function parseBoundsString(raw) {
  if (Array.isArray(raw) && raw.length === 4 && raw.every((n) => Number.isFinite(Number(n)))) {
    return raw.map(Number);
  }
  if (typeof raw === 'string') {
    const parts = raw.split(',').map((s) => Number(s.trim()));
    if (parts.length === 4 && parts.every(Number.isFinite)) {
      return parts;
    }
  }
  return [-180, -85.05112878, 180, 85.05112878];
}

function parseCenterString(raw) {
  if (Array.isArray(raw) && raw.length === 3 && raw.every((n) => Number.isFinite(Number(n)))) {
    return raw.map(Number);
  }
  if (typeof raw === 'string') {
    const parts = raw.split(',').map((s) => Number(s.trim()));
    if (parts.length === 3 && parts.every(Number.isFinite)) {
      return parts;
    }
  }
  return null;
}

/**
 * Create a spec-compliant MBTiles 1.3 SQLite database using Node's built-in node:sqlite.
 *
 * @param {string} dbPath
 * @param {{ metadata?: Record<string, string|number>, tiles?: Array<{ z: number, x: number, y: number, data: Uint8Array|Buffer, scheme?: 'tms'|'xyz' }> }} spec
 */
export function createMbtilesDatabase(dbPath, { metadata = {}, tiles = [] } = {}) {
  if (dbPath !== ':memory:') {
    fs.mkdirSync(path.dirname(dbPath), { recursive: true });
  }
  const db = new DatabaseSync(dbPath);
  try {
    db.exec(`
      CREATE TABLE IF NOT EXISTS metadata (
        name TEXT PRIMARY KEY,
        value TEXT NOT NULL
      );
      CREATE TABLE IF NOT EXISTS tiles (
        zoom_level INTEGER NOT NULL,
        tile_column INTEGER NOT NULL,
        tile_row INTEGER NOT NULL,
        tile_data BLOB NOT NULL
      );
      CREATE UNIQUE INDEX IF NOT EXISTS tile_index ON tiles (zoom_level, tile_column, tile_row);
    `);

    const putMeta = db.prepare(
      'INSERT INTO metadata (name, value) VALUES (?, ?) ON CONFLICT(name) DO UPDATE SET value = excluded.value',
    );
    for (const [k, v] of Object.entries(metadata)) {
      if (v !== undefined && v !== null) {
        putMeta.run(String(k), Array.isArray(v) ? v.join(',') : String(v));
      }
    }

    const putTile = db.prepare(`
      INSERT INTO tiles (zoom_level, tile_column, tile_row, tile_data)
      VALUES (?, ?, ?, ?)
      ON CONFLICT(zoom_level, tile_column, tile_row) DO UPDATE SET tile_data = excluded.tile_data
    `);
    for (const tile of tiles) {
      const z = Number(tile.z);
      const x = Number(tile.x);
      const rawY = Number(tile.y);
      const tmsRow = tile.scheme === 'xyz' ? (2 ** z - 1) - rawY : rawY;
      const bytes = tile.data instanceof Uint8Array ? Buffer.from(tile.data) : Buffer.from(tile.data);
      putTile.run(z, x, tmsRow, bytes);
    }
  } finally {
    db.close();
  }
}

export class ImageryDataset {
  constructor({
    id,
    name = null,
    description = '',
    attribution = '',
    format = null,
    scheme = 'xyz',
    storageScheme = null,
    bounds = null,
    center = null,
    minzoom = null,
    maxzoom = null,
    visibility = 'public',
    tenantId = null,
    mbtilesPath = null,
    rootDir = null,
  }) {
    if (!id || !/^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$/.test(id)) {
      throw new Error(`Invalid imagery dataset id: "${id}"`);
    }
    this.id = id;
    this.kind = 'imagery';
    this.tenantId = tenantId;
    this.visibility = tenantId && visibility !== 'public' ? 'private' : visibility;
    this.defaultScheme = scheme === 'tms' ? 'tms' : 'xyz';
    this.mbtilesPath = mbtilesPath ? path.resolve(mbtilesPath) : null;
    this.rootDir = rootDir ? fs.realpathSync(rootDir) : null;
    this.db = null;
    this._stmtGetTile = null;
    this._stmtListTiles = null;

    let mbMeta = {};
    if (this.mbtilesPath) {
      if (!fs.existsSync(this.mbtilesPath)) {
        throw new Error(`MBTiles file not found: ${this.mbtilesPath}`);
      }
      this.db = new DatabaseSync(this.mbtilesPath, { readOnly: true });
      for (const row of this.db.prepare('SELECT name, value FROM metadata').all()) {
        mbMeta[row.name] = row.value;
      }
      this._stmtGetTile = this.db.prepare(
        'SELECT tile_data FROM tiles WHERE zoom_level = ? AND tile_column = ? AND tile_row = ?',
      );
      this._stmtListTiles = this.db.prepare(
        'SELECT zoom_level, tile_column, tile_row, tile_data FROM tiles ORDER BY zoom_level ASC, tile_column ASC, tile_row ASC',
      );
      this.storageScheme = 'tms';
    } else if (this.rootDir) {
      this.storageScheme = storageScheme === 'tms' ? 'tms' : 'xyz';
    } else {
      throw new Error(`Imagery dataset "${id}" requires mbtilesPath or rootDir`);
    }

    this.name = name ?? mbMeta.name ?? id;
    this.description = description || mbMeta.description || '';
    this.attribution = attribution || mbMeta.attribution || '';
    const resolvedFormat = String(format ?? mbMeta.format ?? 'png').toLowerCase();
    this.format = CANONICAL_EXT[resolvedFormat] ?? 'png';
    this.bounds = bounds ? parseBoundsString(bounds) : parseBoundsString(mbMeta.bounds);
    this.center = center ? parseCenterString(center) : parseCenterString(mbMeta.center);

    const zoomStats = this._computeZoomStats();
    this.minzoom = minzoom ?? (mbMeta.minzoom !== undefined ? Number(mbMeta.minzoom) : zoomStats.minzoom);
    this.maxzoom = maxzoom ?? (mbMeta.maxzoom !== undefined ? Number(mbMeta.maxzoom) : zoomStats.maxzoom);
  }

  _computeZoomStats() {
    if (this.db) {
      const row = this.db
        .prepare('SELECT MIN(zoom_level) AS minz, MAX(zoom_level) AS maxz, COUNT(*) AS cnt FROM tiles')
        .get();
      if (row && Number(row.cnt) > 0) {
        return { minzoom: Number(row.minz), maxzoom: Number(row.maxz), count: Number(row.cnt) };
      }
      return { minzoom: 0, maxzoom: 0, count: 0 };
    }
    const entries = this._scanDirTiles();
    if (!entries.length) return { minzoom: 0, maxzoom: 0, count: 0 };
    return {
      minzoom: entries[0].z,
      maxzoom: entries[entries.length - 1].z,
      count: entries.length,
    };
  }

  _scanDirTiles() {
    const out = [];
    if (!this.rootDir || !fs.existsSync(this.rootDir)) return out;
    for (const zEntry of fs.readdirSync(this.rootDir, { withFileTypes: true })) {
      if (!zEntry.isDirectory() || !/^\d+$/.test(zEntry.name)) continue;
      const z = Number(zEntry.name);
      const zDir = path.join(this.rootDir, zEntry.name);
      for (const xEntry of fs.readdirSync(zDir, { withFileTypes: true })) {
        if (!xEntry.isDirectory() || !/^\d+$/.test(xEntry.name)) continue;
        const x = Number(xEntry.name);
        const xDir = path.join(zDir, xEntry.name);
        for (const yEntry of fs.readdirSync(xDir, { withFileTypes: true })) {
          const m = yEntry.name.match(/^(\d+)\.(png|jpe?g|webp)$/i);
          if (!m || !yEntry.isFile()) continue;
          const y = Number(m[1]);
          const ext = CANONICAL_EXT[m[2].toLowerCase()];
          const full = path.join(xDir, yEntry.name);
          out.push({ z, x, y, ext, full });
        }
      }
    }
    out.sort((a, b) => a.z - b.z || a.x - b.x || a.y - b.y);
    return out;
  }

  /**
   * Fetch an imagery tile in XYZ or TMS scheme.
   */
  getTile(z, x, y, ext, { requestScheme = null } = {}) {
    if (!Number.isInteger(z) || z < 0 || z > 24) return null;
    const maxCoord = 2 ** z;
    if (!Number.isInteger(x) || x < 0 || x >= maxCoord) return null;
    if (!Number.isInteger(y) || y < 0 || y >= maxCoord) return null;

    const normExt = CANONICAL_EXT[String(ext ?? '').toLowerCase()];
    if (!normExt) return null;

    const scheme = requestScheme === 'tms' || requestScheme === 'xyz'
      ? requestScheme
      : this.defaultScheme;
    const storageY = scheme === this.storageScheme ? y : (maxCoord - 1) - y;

    if (this.db) {
      if (normExt !== this.format) return null;
      const row = this._stmtGetTile.get(z, x, storageY);
      if (!row || !row.tile_data) return null;
      const bytes = row.tile_data instanceof Uint8Array ? row.tile_data : new Uint8Array(row.tile_data);
      return {
        bytes,
        contentType: FORMAT_MIME[normExt],
        etag: makeEtag(bytes),
        scheme,
      };
    }

    if (this.rootDir) {
      const candidates = normExt === 'jpg'
        ? [`${storageY}.jpg`, `${storageY}.jpeg`]
        : [`${storageY}.${normExt}`];
      for (const fileName of candidates) {
        const target = path.resolve(this.rootDir, String(z), String(x), fileName);
        if (!target.startsWith(this.rootDir + path.sep) || !fs.existsSync(target)) continue;
        const real = fs.realpathSync(target);
        if (!real.startsWith(this.rootDir + path.sep)) continue;
        const bytes = fs.readFileSync(real);
        return {
          bytes,
          contentType: FORMAT_MIME[normExt],
          etag: makeEtag(bytes),
          scheme,
        };
      }
    }
    return null;
  }

  getMetadataJson(origin = '') {
    const prefix = origin ? origin.replace(/\/$/, '') : '';
    const tileUrl = `${prefix}/api/v1/imagery/${this.id}/{z}/{x}/{y}.${this.format}`;
    return {
      tilejson: '2.1.0',
      id: this.id,
      name: this.name,
      description: this.description,
      attribution: this.attribution,
      format: this.format,
      scheme: this.defaultScheme,
      bounds: this.bounds,
      ...(this.center ? { center: this.center } : {}),
      minzoom: this.minzoom,
      maxzoom: this.maxzoom,
      tiles: [tileUrl],
      wmtsCapabilities: `${prefix}/api/v1/imagery/${this.id}/WMTSCapabilities.xml`,
    };
  }

  /**
   * Generate a valid OGC WMTS 1.0.0 Capabilities XML document for this imagery dataset.
   */
  getWmtsCapabilitiesXml(origin = '') {
    const prefix = origin ? origin.replace(/\/$/, '') : '';
    const mime = FORMAT_MIME[this.format] ?? 'image/png';
    const [west, south, east, north] = this.bounds;
    const minZ = Math.max(0, Math.min(22, this.minzoom));
    const maxZ = Math.max(minZ, Math.min(22, this.maxzoom));
    const tileTemplate = `${prefix}/api/v1/imagery/${this.id}/{TileMatrix}/{TileCol}/{TileRow}.${this.format}`;
    const serviceUrl = `${prefix}/api/v1/imagery/${this.id}/WMTSCapabilities.xml`;

    const matrices = [];
    for (let z = minZ; z <= maxZ; z++) {
      const dim = 2 ** z;
      const scaleDenom = (WMTS_ZOOM0_SCALE_DENOM / dim).toFixed(6);
      matrices.push(
        `      <TileMatrix>\n` +
        `        <ows:Identifier>${z}</ows:Identifier>\n` +
        `        <ScaleDenominator>${scaleDenom}</ScaleDenominator>\n` +
        `        <TopLeftCorner>${(-WEB_MERCATOR_ORIGIN).toFixed(6)} ${WEB_MERCATOR_ORIGIN.toFixed(6)}</TopLeftCorner>\n` +
        `        <TileWidth>256</TileWidth>\n` +
        `        <TileHeight>256</TileHeight>\n` +
        `        <MatrixWidth>${dim}</MatrixWidth>\n` +
        `        <MatrixHeight>${dim}</MatrixHeight>\n` +
        `      </TileMatrix>`,
      );
    }

    return (
      `<?xml version="1.0" encoding="UTF-8"?>\n` +
      `<Capabilities xmlns="http://www.opengis.net/wmts/1.0"\n` +
      `  xmlns:ows="http://www.opengis.net/ows/1.1"\n` +
      `  xmlns:xlink="http://www.w3.org/1999/xlink"\n` +
      `  xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance"\n` +
      `  version="1.0.0">\n` +
      `  <ows:ServiceIdentification>\n` +
      `    <ows:Title>${escapeXml(this.name)}</ows:Title>\n` +
      `    <ows:Abstract>${escapeXml(this.description || `Self-hosted SDN imagery tile service for ${this.id}`)}</ows:Abstract>\n` +
      `    <ows:ServiceType>OGC WMTS</ows:ServiceType>\n` +
      `    <ows:ServiceTypeVersion>1.0.0</ows:ServiceTypeVersion>\n` +
      `  </ows:ServiceIdentification>\n` +
      `  <ows:OperationsMetadata>\n` +
      `    <ows:Operation name="GetCapabilities">\n` +
      `      <ows:DCP><ows:HTTP><ows:Get xlink:href="${escapeXml(serviceUrl)}"/></ows:HTTP></ows:DCP>\n` +
      `    </ows:Operation>\n` +
      `    <ows:Operation name="GetTile">\n` +
      `      <ows:DCP><ows:HTTP><ows:Get xlink:href="${escapeXml(tileTemplate)}"/></ows:HTTP></ows:DCP>\n` +
      `    </ows:Operation>\n` +
      `  </ows:OperationsMetadata>\n` +
      `  <Contents>\n` +
      `    <Layer>\n` +
      `      <ows:Title>${escapeXml(this.name)}</ows:Title>\n` +
      `      <ows:Identifier>${escapeXml(this.id)}</ows:Identifier>\n` +
      `      <ows:WGS84BoundingBox>\n` +
      `        <ows:LowerCorner>${west} ${south}</ows:LowerCorner>\n` +
      `        <ows:UpperCorner>${east} ${north}</ows:UpperCorner>\n` +
      `      </ows:WGS84BoundingBox>\n` +
      `      <Style isDefault="true">\n` +
      `        <ows:Identifier>default</ows:Identifier>\n` +
      `      </Style>\n` +
      `      <Format>${escapeXml(mime)}</Format>\n` +
      `      <TileMatrixSetLink>\n` +
      `        <TileMatrixSet>GoogleMapsCompatible</TileMatrixSet>\n` +
      `      </TileMatrixSetLink>\n` +
      `      <ResourceURL format="${escapeXml(mime)}" resourceType="tile" template="${escapeXml(tileTemplate)}"/>\n` +
      `    </Layer>\n` +
      `    <TileMatrixSet>\n` +
      `      <ows:Identifier>GoogleMapsCompatible</ows:Identifier>\n` +
      `      <ows:SupportedCRS>urn:ogc:def:crs:EPSG::3857</ows:SupportedCRS>\n` +
      `      <WellKnownScaleSet>urn:ogc:def:wkss:OGC:1.0:GoogleMapsCompatible</WellKnownScaleSet>\n` +
      `${matrices.join('\n')}\n` +
      `    </TileMatrixSet>\n` +
      `  </Contents>\n` +
      `</Capabilities>\n`
    );
  }

  computeManifestDigest() {
    const hasher = crypto.createHash('sha256');
    hasher.update(`imagery:${this.id}:${this.format}:${this.storageScheme}:${this.bounds.join(',')}\n`);
    if (this.db) {
      for (const row of this._stmtListTiles.all()) {
        const bytes = row.tile_data instanceof Uint8Array ? row.tile_data : new Uint8Array(row.tile_data);
        hasher.update(`${row.zoom_level}/${row.tile_column}/${row.tile_row}:${sha256Hex(bytes)}\n`);
      }
    } else {
      for (const t of this._scanDirTiles()) {
        hasher.update(`${t.z}/${t.x}/${t.y}.${t.ext}:${sha256Hex(fs.readFileSync(t.full))}\n`);
      }
    }
    return hasher.digest('hex');
  }

  getCatalogEntry() {
    const stats = this._computeZoomStats();
    return {
      id: this.id,
      kind: 'imagery',
      name: this.name,
      description: this.description,
      visibility: this.visibility,
      tenantId: this.tenantId,
      format: this.format,
      scheme: this.defaultScheme,
      storageScheme: this.storageScheme,
      bounds: this.bounds,
      minzoom: this.minzoom,
      maxzoom: this.maxzoom,
      tileCount: stats.count,
      manifestSha256: this.computeManifestDigest(),
      endpoints: {
        metadataJson: `/api/v1/imagery/${this.id}/metadata.json`,
        wmtsCapabilities: `/api/v1/imagery/${this.id}/WMTSCapabilities.xml`,
        tileTemplateXyz: `/api/v1/imagery/${this.id}/{z}/{x}/{y}.${this.format}`,
        tileTemplateTms: `/api/v1/imagery/${this.id}/tms/{z}/{x}/{y}.${this.format}`,
      },
    };
  }

  close() {
    if (this.db) {
      this.db.close();
      this.db = null;
    }
  }
}
