#!/usr/bin/env node
// Verifies provenance, internal integrity, and source-vs-output drift for all
// committed build outputs in space-data-network (stack #3348 Items 9, 19, 27):
//   - sdn-server/cmd/spacedatanetwork/embedded/{dashboard,homepage}.{html,csp}
//   - sdn-server/cmd/spacedatanetwork/embedded/bond-attestation.wasm
//   - packages/sdn-updater-module/dist/isomorphic/module.wasm
//   - retired duplicate outputs (staged wallet trees, duplicate/stale flatsql wasm)
//
// Fast (< 0.5s), zero network, runs in scripts/oss-preflight.sh and scripts/check.mjs.

import { execFileSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import {
  BOND_ATTESTATION_OUTPUT_REL,
  BOND_ATTESTATION_UPSTREAM_PATH,
  COMMITTED_OUTPUTS_MANIFEST_REL,
  DASHBOARD_OUTPUT_FILES,
  DASHBOARD_PRODUCER_INPUTS,
  UPDATER_MANIFEST_REL,
  UPDATER_OUTPUT_REL,
  collectUpdaterProducerInputs,
  extractCspScriptHashes,
  extractInlineScriptHashes,
  hasLocalWalletImportMap,
  hashInputFiles,
  inspectWasmBundle,
  readCommittedOutputsManifest,
  sha256Bytes,
  statAndHashFile,
} from './lib/committed-outputs.mjs';

const repoRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const args = process.argv.slice(2);
const errors = [];

const fail = (msg) => errors.push(msg);

let manifest;
try {
  manifest = readCommittedOutputsManifest(repoRoot);
} catch (err) {
  console.error(`[committed-outputs] FAIL: cannot read ${COMMITTED_OUTPUTS_MANIFEST_REL}: ${err.message}`);
  process.exit(1);
}

if (manifest.schema !== 'sdn/committed-outputs/1' || !manifest.outputs) {
  fail(`${COMMITTED_OUTPUTS_MANIFEST_REL}: unexpected schema ${JSON.stringify(manifest.schema)}`);
}

// --- 1. Embedded dashboard & homepage HTML + CSP ----------------------------
const dash = manifest.outputs?.dashboard;
if (!dash) {
  fail(`${COMMITTED_OUTPUTS_MANIFEST_REL}: missing outputs.dashboard`);
} else {
  const actualInputsSha = hashInputFiles(repoRoot, DASHBOARD_PRODUCER_INPUTS);
  if (actualInputsSha !== dash.inputsSha256) {
    fail(
      `dashboard producer inputs drifted (${actualInputsSha.slice(0, 12)} != manifest ${String(dash.inputsSha256).slice(0, 12)}); ` +
        `rebuild with: ${dash.producer}`,
    );
  }
  for (const rel of DASHBOARD_OUTPUT_FILES) {
    const expected = dash.files?.[rel];
    if (!expected) {
      fail(`${COMMITTED_OUTPUTS_MANIFEST_REL}: missing dashboard file entry ${rel}`);
      continue;
    }
    const abs = path.join(repoRoot, rel);
    if (!fs.existsSync(abs)) {
      fail(`${rel}: missing (rebuild with: ${dash.producer})`);
      continue;
    }
    const actual = statAndHashFile(repoRoot, rel);
    if (actual.bytes !== expected.bytes || actual.sha256 !== expected.sha256) {
      fail(
        `${rel}: content drifted (${actual.bytes} B ${actual.sha256.slice(0, 12)} != manifest ${expected.bytes} B ${expected.sha256.slice(0, 12)}); ` +
          `rebuild with: ${dash.producer}`,
      );
    }
  }
  for (const [htmlRel, cspRel, requireImportMap] of [
    ['sdn-server/cmd/spacedatanetwork/embedded/dashboard.html', 'sdn-server/cmd/spacedatanetwork/embedded/dashboard.csp', true],
    ['sdn-server/cmd/spacedatanetwork/embedded/homepage.html', 'sdn-server/cmd/spacedatanetwork/embedded/homepage.csp', false],
  ]) {
    const html = fs.readFileSync(path.join(repoRoot, htmlRel), 'utf8');
    const csp = fs.readFileSync(path.join(repoRoot, cspRel), 'utf8').trim();
    const actualHashes = extractInlineScriptHashes(html);
    const declaredHashes = extractCspScriptHashes(csp);
    if (actualHashes.length === 0) {
      fail(`${htmlRel}: contains no inline <script> hashes`);
    } else if (actualHashes.length !== declaredHashes.length || actualHashes.some((h, i) => h !== declaredHashes[i])) {
      fail(
        `${htmlRel} inline script hashes disagree with ${cspRel} ` +
          `(html=${actualHashes.join(',')} vs csp=${declaredHashes.join(',')}); rebuild with: ${dash.producer}`,
      );
    }
    if (requireImportMap && !hasLocalWalletImportMap(html)) {
      fail(`${htmlRel}: missing same-origin /wallet-wasm/runtime/index.mjs importmap`);
    }
  }
}

// --- 2. Embedded bond-attestation.wasm --------------------------------------
const bond = manifest.outputs?.bondAttestation;
if (!bond) {
  fail(`${COMMITTED_OUTPUTS_MANIFEST_REL}: missing outputs.bondAttestation`);
} else {
  const abs = path.join(repoRoot, BOND_ATTESTATION_OUTPUT_REL);
  if (!fs.existsSync(abs)) {
    fail(`${BOND_ATTESTATION_OUTPUT_REL}: missing (sync with: ${bond.producer})`);
  } else {
    try {
      const raw = fs.readFileSync(abs);
      const info = inspectWasmBundle(raw);
      if (info.bytes !== bond.bytes || info.sha256 !== bond.sha256) {
        fail(
          `${BOND_ATTESTATION_OUTPUT_REL}: drifted (${info.bytes} B ${info.sha256.slice(0, 12)} != manifest ${bond.bytes} B ${bond.sha256.slice(0, 12)}); ` +
            `sync with: ${bond.producer}`,
        );
      }
      if (info.canonicalSha256 !== bond.canonicalSha256 || info.hasRecTrailer !== bond.hasRecTrailer) {
        fail(`${BOND_ATTESTATION_OUTPUT_REL}: canonical/trailer metadata mismatch; sync with: ${bond.producer}`);
      }
      if (!info.hasRecTrailer) {
        fail(`${BOND_ATTESTATION_OUTPUT_REL}: missing signed $REC bundle trailer`);
      }
      if (!raw.toString('latin1').includes(bond.pluginId)) {
        fail(`${BOND_ATTESTATION_OUTPUT_REL}: missing embedded pluginId ${bond.pluginId}`);
      }
      const flagIdx = args.indexOf('--modules');
      const modulesDir = flagIdx >= 0 && args[flagIdx + 1]
        ? path.resolve(args[flagIdx + 1])
        : process.env.SDN_MODULES_DIR
          ? path.resolve(process.env.SDN_MODULES_DIR)
          : path.resolve(repoRoot, '../space-data-network-modules');
      const upstreamWasm = path.join(modulesDir, BOND_ATTESTATION_UPSTREAM_PATH);
      if (fs.existsSync(upstreamWasm)) {
        const upstreamSha = sha256Bytes(fs.readFileSync(upstreamWasm));
        if (upstreamSha !== info.sha256) {
          fail(
            `${BOND_ATTESTATION_OUTPUT_REL} (${info.sha256.slice(0, 12)}) drifted from ${upstreamWasm} (${upstreamSha.slice(0, 12)}); ` +
              `sync with: node scripts/sync-bond-attestation.mjs --modules ${modulesDir}`,
          );
        }
      }
    } catch (err) {
      fail(`${BOND_ATTESTATION_OUTPUT_REL}: ${err.message}`);
    }
  }
}

// --- 3. packages/sdn-updater-module/dist/isomorphic/module.wasm -------------
const updater = manifest.outputs?.sdnUpdaterModule;
if (!updater) {
  fail(`${COMMITTED_OUTPUTS_MANIFEST_REL}: missing outputs.sdnUpdaterModule`);
} else {
  const pkgManifest = JSON.parse(fs.readFileSync(path.join(repoRoot, UPDATER_MANIFEST_REL), 'utf8'));
  if (pkgManifest.pluginId !== updater.pluginId || pkgManifest.version !== updater.version) {
    fail(
      `${UPDATER_MANIFEST_REL} (${pkgManifest.pluginId}@${pkgManifest.version}) disagrees with manifest ` +
        `(${updater.pluginId}@${updater.version}); rebuild with: ${updater.producer}`,
    );
  }
  const actualInputsSha = hashInputFiles(repoRoot, collectUpdaterProducerInputs(repoRoot));
  if (actualInputsSha !== updater.inputsSha256) {
    fail(
      `sdn-updater-module producer inputs drifted (${actualInputsSha.slice(0, 12)} != manifest ${String(updater.inputsSha256).slice(0, 12)}); ` +
        `rebuild with: ${updater.producer}`,
    );
  }
  const abs = path.join(repoRoot, UPDATER_OUTPUT_REL);
  if (!fs.existsSync(abs)) {
    fail(`${UPDATER_OUTPUT_REL}: missing (rebuild with: ${updater.producer})`);
  } else {
    try {
      const raw = fs.readFileSync(abs);
      const info = inspectWasmBundle(raw);
      if (info.bytes !== updater.bytes || info.sha256 !== updater.sha256) {
        fail(
          `${UPDATER_OUTPUT_REL}: drifted (${info.bytes} B ${info.sha256.slice(0, 12)} != manifest ${updater.bytes} B ${updater.sha256.slice(0, 12)}); ` +
            `rebuild with: ${updater.producer}`,
        );
      }
      if (info.canonicalSha256 !== updater.canonicalSha256 || info.hasRecTrailer !== updater.hasRecTrailer) {
        fail(`${UPDATER_OUTPUT_REL}: canonical/trailer metadata mismatch; rebuild with: ${updater.producer}`);
      }
      const rawText = raw.toString('latin1');
      if (!rawText.includes(updater.pluginId) || !rawText.includes('sdn.app.record')) {
        fail(`${UPDATER_OUTPUT_REL}: missing embedded ${updater.pluginId} manifest or sdn.app.record`);
      }
    } catch (err) {
      fail(`${UPDATER_OUTPUT_REL}: ${err.message}`);
    }
  }
}

// --- 4. Retired duplicate outputs (regression guards, stack #3348 Items 6/9/19/27) ---
for (const retired of [
  'sdn-server/cmd/spacedatanetwork/embedded/sdn-js/flatsql.wasm',
  'sdn-js/wasm/flatsql-wasi.wasm',
  'sdn-wasi/sdn-wasi.wasm',
]) {
  if (fs.existsSync(path.join(repoRoot, retired))) {
    fail(`${retired}: retired duplicate/stale/leaking WASM must not be re-added`);
  }
}

const releaseGo = fs.readFileSync(path.join(repoRoot, 'sdn-server/internal/versioninfo/release.go'), 'utf8');
const p4Match = /P4EngineSHA256\s*=\s*"([0-9a-f]{64})"/.exec(releaseGo);
if (!p4Match) {
  fail('sdn-server/internal/versioninfo/release.go: missing P4EngineSHA256 pin');
} else {
  const actualP4 = statAndHashFile(repoRoot, 'sdn-server/internal/flatsqlrt/flatsql.wasm').sha256;
  if (actualP4 !== p4Match[1]) {
    fail(`sdn-server/internal/flatsqlrt/flatsql.wasm (${actualP4}) != versioninfo.P4EngineSHA256 (${p4Match[1]})`);
  }
}

// --- 5. Embedded hd-wallet-wasi.wasm & flatc-wasi.wasm pin parity (stack #3348 Items 7/19) ---
const readJson = (rel) => JSON.parse(fs.readFileSync(path.join(repoRoot, rel), 'utf8'));
const rootPkg = readJson('package.json');
const sdnJsPkg = readJson('sdn-js/package.json');
const moduleRunnerPkg = readJson('packages/module-runner/package.json');
const updaterPkg = readJson('packages/sdn-updater-module/package.json');

const hdWalletEmbeddedGo = fs.readFileSync(path.join(repoRoot, 'sdn-server/internal/wasm/hdwallet_embedded.go'), 'utf8');
const hdWalletPkgMatch = /HDWalletWasiPackage\s*=\s*"hd-wallet-wasm@([^"]+)"/.exec(hdWalletEmbeddedGo);
const hdWalletShaMatch = /HDWalletWasiSHA256\s*=\s*"([0-9a-f]{64})"/.exec(hdWalletEmbeddedGo);
if (!hdWalletPkgMatch || !hdWalletShaMatch) {
  fail('sdn-server/internal/wasm/hdwallet_embedded.go: missing HDWalletWasiPackage or HDWalletWasiSHA256 pin');
} else {
  const expectedWalletVersion = hdWalletPkgMatch[1];
  const actualWalletSha = statAndHashFile(repoRoot, 'sdn-server/internal/wasm/hd-wallet-wasi.wasm').sha256;
  if (actualWalletSha !== hdWalletShaMatch[1]) {
    fail(`sdn-server/internal/wasm/hd-wallet-wasi.wasm (${actualWalletSha}) != hdwallet_embedded.go HDWalletWasiSHA256 (${hdWalletShaMatch[1]})`);
  }
  for (const [label, version] of [
    ['package.json overrides["hd-wallet-wasm"]', rootPkg.overrides?.['hd-wallet-wasm']],
    ['sdn-js/package.json devDependencies["hd-wallet-wasm"]', sdnJsPkg.devDependencies?.['hd-wallet-wasm']],
    ['sdn-js/package.json devDependencies["hd-wallet-ui"]', sdnJsPkg.devDependencies?.['hd-wallet-ui']],
    ['packages/module-runner/package.json overrides["hd-wallet-wasm"]', moduleRunnerPkg.overrides?.['hd-wallet-wasm']],
    ['packages/sdn-updater-module/package.json overrides["hd-wallet-wasm"]', updaterPkg.overrides?.['hd-wallet-wasm']],
  ]) {
    if (version !== expectedWalletVersion) {
      fail(`${label} (${version}) disagrees with embedded hdwallet_embedded.go (${expectedWalletVersion})`);
    }
  }
  for (const candidate of [
    'node_modules/hd-wallet-wasm/dist/hd-wallet-wasi.wasm',
    'sdn-js/node_modules/hd-wallet-wasm/dist/hd-wallet-wasi.wasm',
  ]) {
    const abs = path.join(repoRoot, candidate);
    if (fs.existsSync(abs)) {
      const installedSha = statAndHashFile(repoRoot, candidate).sha256;
      if (installedSha !== actualWalletSha) {
        fail(`sdn-server/internal/wasm/hd-wallet-wasi.wasm (${actualWalletSha.slice(0, 12)}) drifted from ${candidate} (${installedSha.slice(0, 12)})`);
      }
    }
  }
}

const flatcGo = fs.readFileSync(path.join(repoRoot, 'sdn-server/internal/wasm/flatc.go'), 'utf8');
const flatcPkgMatch = /FlatcWasiPackage\s*=\s*"flatc-wasm@([^"]+)"/.exec(flatcGo);
const flatcShaMatch = /FlatcWasiSHA256\s*=\s*"([0-9a-f]{64})"/.exec(flatcGo);
if (!flatcPkgMatch || !flatcShaMatch) {
  fail('sdn-server/internal/wasm/flatc.go: missing FlatcWasiPackage or FlatcWasiSHA256 pin');
} else {
  const actualFlatcSha = statAndHashFile(repoRoot, 'sdn-server/internal/wasm/flatc-wasi.wasm').sha256;
  if (actualFlatcSha !== flatcShaMatch[1]) {
    fail(`sdn-server/internal/wasm/flatc-wasi.wasm (${actualFlatcSha}) != flatc.go FlatcWasiSHA256 (${flatcShaMatch[1]})`);
  }
  if (rootPkg.devDependencies?.['flatc-wasm'] !== flatcPkgMatch[1]) {
    fail(`package.json devDependencies["flatc-wasm"] (${rootPkg.devDependencies?.['flatc-wasm']}) != flatc.go (${flatcPkgMatch[1]})`);
  }
  const installedFlatc = path.join(repoRoot, 'node_modules/flatc-wasi/dist/flatc-wasi.wasm');
  if (fs.existsSync(installedFlatc)) {
    const installedSha = statAndHashFile(repoRoot, 'node_modules/flatc-wasi/dist/flatc-wasi.wasm').sha256;
    if (installedSha !== actualFlatcSha) {
      fail(`sdn-server/internal/wasm/flatc-wasi.wasm (${actualFlatcSha.slice(0, 12)}) drifted from node_modules/flatc-wasi (${installedSha.slice(0, 12)})`);
    }
  }
}

// --- 6. Zero personal home-path leaks in tracked WASM binaries (stack #3348 Item 6) ---
const HOME_RE = /\/(?:Users|home)\/([A-Za-z0-9._-]+)\//g;
const NOT_PERSONAL = new Set(['runner', 'user', 'username', 'you', 'me', 'name', 'example', 'shared', 'Shared']);
const trackedWasms = execFileSync('git', ['-C', repoRoot, 'ls-files', '*.wasm'], { encoding: 'utf8' })
  .split('\n')
  .map((line) => line.trim())
  .filter(Boolean);
for (const rel of trackedWasms) {
  const abs = path.join(repoRoot, rel);
  if (!fs.existsSync(abs)) continue;
  const text = fs.readFileSync(abs).toString('latin1');
  HOME_RE.lastIndex = 0;
  let m;
  while ((m = HOME_RE.exec(text)) !== null) {
    if (NOT_PERSONAL.has(m[1])) continue;
    let end = m.index + m[0].length;
    while (end < text.length && end < m.index + 120) {
      const c = text.charCodeAt(end);
      if (c < 0x20 || c > 0x7e) break;
      end += 1;
    }
    fail(`${rel}: embeds personal host build path (${text.slice(m.index, end)})`);
    break;
  }
}

const trackedStagedWallets = execFileSync(
  'git',
  ['-C', repoRoot, 'ls-files', 'deployment/wallet-wasm/staged/'],
  { encoding: 'utf8' },
)
  .split('\n')
  .map((line) => line.trim())
  .filter((line) => line && !line.endsWith('/.gitkeep'));
if (trackedStagedWallets.length > 0) {
  fail(`deployment/wallet-wasm/staged/ contains committed wallet files (must stay unstaged): ${trackedStagedWallets.slice(0, 5).join(', ')}`);
}

if (errors.length > 0) {
  console.error(`[committed-outputs] FAIL (${errors.length} problem(s)):`);
  for (const err of errors) console.error(`  - ${err}`);
  process.exit(1);
}

console.log(
  `[committed-outputs] PASS: dashboard/homepage (${DASHBOARD_OUTPUT_FILES.length} files + CSP parity), ` +
    `bond-attestation.wasm (${bond.sha256.slice(0, 12)}), ` +
    `sdn-updater-module (${updater.sha256.slice(0, 12)}), ` +
    `hd-wallet-wasi (${hdWalletPkgMatch[1]} ${hdWalletShaMatch[1].slice(0, 12)}), ` +
    `flatc-wasi (${flatcPkgMatch[1]} ${flatcShaMatch[1].slice(0, 12)}), ` +
    `single FlatSQL engine (${p4Match[1].slice(0, 12)}), ` +
    `${trackedWasms.length} tracked WASM(s) clean of personal paths, zero staged wallet trees`,
);
