# `@spacedatanetwork/sdn-geospatial-server`

Zero-dependency self-hosted terrain, imagery, and OGC 3D Tiles 1.0/1.1 server (`CAP-250`, `STK-178`, `STK-179`, `DigitalArsenal/spacedatanetwork-stack#758` Parity Package P21) for Space Data Network.

## Architecture

- **`src/quantizedMesh.mjs` & `src/terrainService.mjs` — Quantized-Mesh 1.0 Terrain Builder & Server**:
  - Authentic Cesium `quantized-mesh-1.0` binary encoder and decoder: 88-byte little-endian WGS-84 ECEF header (`center`, `minimumHeight`, `maximumHeight`, `boundingSphere`, ellipsoid-scaled `horizonOcclusionPoint`), zig-zag delta-encoded `u`/`v`/`height` (`0..32767`), 2/4-byte-aligned high-water-mark CCW triangle indices, four edge vertex index lists (`west`, `south`, `east`, `north`), and extension ID `1` (`octvertexnormals`).
  - Builds quantized-mesh tiles from elevation grids or ingests prebuilt `.terrain` files and canonical SDS `$DTT` FlatBuffer terrain tiles (`QUANTIZED_MESH`, `HEIGHTMAP_FLOAT32`, `HEIGHTMAP_UINT16`) into a `node:sqlite` tile store or directory tree.
  - Serves `GET /api/v1/terrain/:dataset/layer.json` (`EPSG:4326`, `scheme: "tms"`, `available`, `extensions: ["octvertexnormals"]`) and `GET /api/v1/terrain/:dataset/:z/:x/:y.terrain` (`Content-Encoding: gzip`, `application/vnd.quantized-mesh;extensions=octvertexnormals`, `ETag`, `304 Not Modified`).
- **`src/imageryService.mjs` — Imagery Tile & OGC WMTS 1.0.0 Server**:
  - Serves XYZ and TMS imagery tiles (`png`, `jpg`, `webp`) from `node:sqlite` MBTiles 1.3 containers (with automatic TMS-to-XYZ row flip) or directory trees.
  - Serves `GET /api/v1/imagery/:dataset/metadata.json`, `GET /api/v1/imagery/:dataset/WMTSCapabilities.xml` (OGC WMTS 1.0.0), and tile routes with `ETag`, `304 Not Modified`, `Cache-Control`, and CORS.
- **`src/threeDTilesService.mjs` — OGC 3D Tiles 1.0 & 1.1 Hosting Service**:
  - Validates `tileset.json` (`asset.version` `"1.0"` or `"1.1"`, `geometricError >= 0`, valid `box`/`region`/`sphere` root `boundingVolume`).
  - Serves 3D Tiles 1.0 (`b3dm`, `pnts`, `i3dm`, `cmpt`) and 3D Tiles 1.1 (`glb`/glTF 2.0 + `.subtree` implicit tiling binary) with HTTP `Range` (`206 Partial Content`, `Accept-Ranges: bytes`, `Content-Range`, `416`), `HEAD`, `ETag`/`304`, and strict path-traversal / symlink-escape protection.
  - Exports spec-compliant binary helpers `buildMinimalGlb`, `packB3dm`/`unpackB3dm`, and `buildImplicitSubtree`/`parseImplicitSubtree`.
- **`src/server.mjs` & `bin/sdn-geospatial-server.mjs` — Unified HTTP Server, Multi-Tenant Auth & Catalog**:
  - `createGeospatialServer({ dataDir, authVerifier, logger })` exposes `/healthz`, `/api/v1/geospatial/catalog` (with SHA-256 dataset manifests), and all terrain, imagery, and 3D Tiles routes with CORS preflight (`OPTIONS -> 204`) and pluggable per-tenant `Bearer` token authorization (`401`/`403`/`200`).

## Running Verification

```bash
node packages/sdn-geospatial-server/test/geospatial-server.e2e.mjs
```
