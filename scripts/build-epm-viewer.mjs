#!/usr/bin/env node
/**
 * Builds docs/js/epm-viewer.js from docs/epm/epm-viewer.src.mjs using esbuild.
 * Bundles flatbuffers, canonical SDS EPM bindings, and qrcode into one
 * self-contained browser script so https://spacedatanetwork.org/epm/ loads
 * zero third-party or external-origin runtime code.
 */
import fs from 'node:fs';
import path from 'node:path';
import { createRequire } from 'node:module';
import { fileURLToPath } from 'node:url';

const HERE = path.dirname(fileURLToPath(import.meta.url));
const REPO = path.resolve(HERE, '..');
const require = createRequire(import.meta.url);

const esbuild = require(
  fs.existsSync(path.join(REPO, 'node_modules/esbuild/package.json'))
    ? path.join(REPO, 'node_modules/esbuild')
    : path.join(REPO, 'sdn-js/node_modules/esbuild'),
);

const entry = path.join(REPO, 'docs/epm/epm-viewer.src.mjs');
const outfile = path.join(REPO, 'docs/js/epm-viewer.js');

await esbuild.build({
  entryPoints: [entry],
  outfile,
  bundle: true,
  minify: true,
  format: 'iife',
  platform: 'browser',
  target: ['es2022'],
  nodePaths: [
    path.join(REPO, 'sdn-js/node_modules'),
    path.join(REPO, 'node_modules'),
  ],
});

const bytes = fs.statSync(outfile).size;
console.log(`Built ${path.relative(REPO, outfile)} (${bytes.toLocaleString()} bytes)`);
