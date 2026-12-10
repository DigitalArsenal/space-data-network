#!/usr/bin/env node
/**
 * CLI entrypoint for the self-hosted SDN Geospatial Tile Server
 * (Quantized-Mesh 1.0 terrain, XYZ/TMS/WMTS imagery, OGC 3D Tiles 1.0 & 1.1).
 */

import path from 'node:path';
import { createGeospatialServer } from '../src/server.mjs';

function parseArgs(argv) {
  const opts = {
    dataDir: process.env.SDN_GEOSPATIAL_DATA_DIR || null,
    host: process.env.SDN_GEOSPATIAL_HOST || '127.0.0.1',
    port: Number(process.env.SDN_GEOSPATIAL_PORT || 8095),
    help: false,
  };
  for (let i = 0; i < argv.length; i++) {
    const arg = argv[i];
    if (arg === '--help' || arg === '-h') {
      opts.help = true;
    } else if (arg === '--data-dir' && argv[i + 1]) {
      opts.dataDir = path.resolve(argv[++i]);
    } else if (arg === '--host' && argv[i + 1]) {
      opts.host = argv[++i];
    } else if (arg === '--port' && argv[i + 1]) {
      opts.port = Number(argv[++i]);
    }
  }
  return opts;
}

const opts = parseArgs(process.argv.slice(2));
if (opts.help) {
  console.log(
    `Usage: sdn-geospatial-server [--data-dir <path>] [--host 127.0.0.1] [--port 8095]\n\n` +
    `Mounts operator-published datasets from <data-dir>/{terrain,imagery,3dtiles}:\n` +
    `  - /api/v1/terrain/:dataset/{layer.json, :z/:x/:y.terrain}\n` +
    `  - /api/v1/imagery/:dataset/{metadata.json, WMTSCapabilities.xml, :z/:x/:y.:ext}\n` +
    `  - /api/v1/3dtiles/:dataset/{tileset.json, *}\n` +
    `  - /api/v1/geospatial/catalog, /healthz\n`,
  );
  process.exit(0);
}

const server = createGeospatialServer({
  dataDir: opts.dataDir,
  logger: {
    info: (msg) => console.log(`[sdn-geospatial-server] ${msg}`),
    warn: (msg) => console.warn(`[sdn-geospatial-server] ${msg}`),
    error: (err) => console.error(`[sdn-geospatial-server] ${err?.stack || err}`),
  },
});

const { baseUrl } = await server.listen(opts.port, opts.host);
console.log(
  `[sdn-geospatial-server] ready at ${baseUrl} ` +
  `(terrain=${server.datasets.terrain.size}, imagery=${server.datasets.imagery.size}, 3dtiles=${server.datasets.threeDTiles.size})`,
);

const shutdown = async () => {
  await server.close();
  process.exit(0);
};
process.on('SIGINT', shutdown);
process.on('SIGTERM', shutdown);
