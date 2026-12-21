#!/usr/bin/env node
// Syncs sdn-server/cmd/spacedatanetwork/embedded/bond-attestation.wasm from
// DigitalArsenal/space-data-network-modules (data-source/bond-attestation-source)
// and updates scripts/committed-outputs.manifest.json.
//
//   node scripts/sync-bond-attestation.mjs [--modules <path>]
//   node scripts/sync-bond-attestation.mjs --check [--modules <path>]

import { execFileSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import {
  BOND_ATTESTATION_OUTPUT_REL,
  BOND_ATTESTATION_UPSTREAM_PATH,
  buildBondAttestationEntry,
  inspectWasmBundle,
  readCommittedOutputsManifest,
  sha256Bytes,
  writeCommittedOutputsManifest,
} from './lib/committed-outputs.mjs';

const repoRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const args = process.argv.slice(2);
const checkOnly = args.includes('--check');

function resolveModulesDir() {
  const flagIdx = args.indexOf('--modules');
  const candidates = [];
  if (flagIdx >= 0 && args[flagIdx + 1]) {
    candidates.push(path.resolve(args[flagIdx + 1]));
  }
  if (process.env.SDN_MODULES_DIR) {
    candidates.push(path.resolve(process.env.SDN_MODULES_DIR));
  }
  candidates.push(path.resolve(repoRoot, '../space-data-network-modules'));
  for (const dir of candidates) {
    if (fs.existsSync(path.join(dir, BOND_ATTESTATION_UPSTREAM_PATH))) {
      return dir;
    }
  }
  throw new Error(
    `space-data-network-modules checkout with ${BOND_ATTESTATION_UPSTREAM_PATH} not found; pass --modules <dir> or set SDN_MODULES_DIR`,
  );
}

const modulesDir = resolveModulesDir();
const sourceWasmPath = path.join(modulesDir, BOND_ATTESTATION_UPSTREAM_PATH);
const sourceManifestPath = path.join(modulesDir, 'data-source/bond-attestation-source/plugin-manifest.json');
const targetWasmPath = path.join(repoRoot, BOND_ATTESTATION_OUTPUT_REL);

const sourceManifest = JSON.parse(fs.readFileSync(sourceManifestPath, 'utf8'));
if (sourceManifest.pluginId !== 'org.spacedatanetwork.bond-attestation') {
  console.error(`unexpected pluginId in ${sourceManifestPath}: ${sourceManifest.pluginId}`);
  process.exit(1);
}

const sourceBytes = fs.readFileSync(sourceWasmPath);
const sourceInfo = inspectWasmBundle(sourceBytes);
if (!sourceInfo.hasRecTrailer) {
  console.error(`${sourceWasmPath}: expected signed $REC bundle trailer`);
  process.exit(1);
}
if (!sourceBytes.toString('latin1').includes('org.spacedatanetwork.bond-attestation')) {
  console.error(`${sourceWasmPath}: missing org.spacedatanetwork.bond-attestation identity`);
  process.exit(1);
}

const upstreamCommit = execFileSync(
  'git',
  ['-C', modulesDir, 'rev-list', '-1', 'HEAD', '--', BOND_ATTESTATION_UPSTREAM_PATH],
  { encoding: 'utf8' },
).trim();
if (!/^[0-9a-f]{40}$/.test(upstreamCommit)) {
  console.error(`could not resolve upstream commit for ${BOND_ATTESTATION_UPSTREAM_PATH} in ${modulesDir}`);
  process.exit(1);
}

if (checkOnly) {
  const embeddedBytes = fs.existsSync(targetWasmPath) ? fs.readFileSync(targetWasmPath) : null;
  const embeddedSha = embeddedBytes ? sha256Bytes(embeddedBytes) : '(missing)';
  if (embeddedSha !== sourceInfo.sha256) {
    console.error(
      `embedded bond-attestation.wasm ${embeddedSha} != modules ${sourceInfo.sha256} (${upstreamCommit.slice(0, 10)}); ` +
        `run: node scripts/sync-bond-attestation.mjs --modules ${modulesDir}`,
    );
    process.exit(1);
  }
  console.log(
    `embedded bond-attestation.wasm matches ${sourceManifest.pluginId}@${sourceManifest.version} ` +
      `(${upstreamCommit.slice(0, 10)}, sha256 ${sourceInfo.sha256})`,
  );
  process.exit(0);
}

fs.copyFileSync(sourceWasmPath, targetWasmPath);
const manifest = readCommittedOutputsManifest(repoRoot);
manifest.outputs.bondAttestation = buildBondAttestationEntry(repoRoot, {
  upstreamCommit,
  version: sourceManifest.version,
});
writeCommittedOutputsManifest(repoRoot, manifest);

console.log(
  `synced ${BOND_ATTESTATION_OUTPUT_REL} from ${modulesDir} (${sourceManifest.pluginId}@${sourceManifest.version}, ` +
    `commit ${upstreamCommit.slice(0, 10)}, ${sourceInfo.bytes} bytes, sha256 ${sourceInfo.sha256}, ` +
    `canonical ${sourceInfo.canonicalSha256})`,
);
