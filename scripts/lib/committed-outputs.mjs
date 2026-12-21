import { createHash } from 'node:crypto';
import fs from 'node:fs';
import path from 'node:path';

export const COMMITTED_OUTPUTS_MANIFEST_REL = 'scripts/committed-outputs.manifest.json';

export const DASHBOARD_OUTPUT_FILES = [
  'sdn-server/cmd/spacedatanetwork/embedded/dashboard.html',
  'sdn-server/cmd/spacedatanetwork/embedded/dashboard.csp',
  'sdn-server/cmd/spacedatanetwork/embedded/homepage.html',
  'sdn-server/cmd/spacedatanetwork/embedded/homepage.csp',
];

export const DASHBOARD_PRODUCER_INPUTS = [
  'sdn-js/dashboard/DESIGN-SOURCE.json',
  'sdn-js/dashboard/build-dashboard.mjs',
  'sdn-js/dashboard/check-owner-ruled-copy.mjs',
  'sdn-js/dashboard/owner-ruled-copy.json',
  'sdn-js/dashboard/precompile-flatc-bindings.mjs',
  'sdn-js/dashboard/vite.config.mjs',
];

export const BOND_ATTESTATION_OUTPUT_REL = 'sdn-server/cmd/spacedatanetwork/embedded/bond-attestation.wasm';
export const BOND_ATTESTATION_UPSTREAM_REPO = 'DigitalArsenal/space-data-network-modules';
export const BOND_ATTESTATION_UPSTREAM_PATH = 'data-source/bond-attestation-source/dist/isomorphic/module.wasm';

export const UPDATER_OUTPUT_REL = 'packages/sdn-updater-module/dist/isomorphic/module.wasm';
export const UPDATER_MANIFEST_REL = 'packages/sdn-updater-module/manifest.json';

const WASM_HEADER = Buffer.from([0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00]);
const REC_MAGIC = Buffer.from('$REC', 'ascii');

export function sha256Bytes(bytes) {
  return createHash('sha256').update(bytes).digest('hex');
}

export function statAndHashFile(repoRoot, relPath) {
  const absPath = path.join(repoRoot, relPath);
  const bytes = fs.readFileSync(absPath);
  return {
    bytes: bytes.byteLength,
    sha256: sha256Bytes(bytes),
  };
}

export function listFilesRecursive(repoRoot, relDir, { exclude = [] } = {}) {
  const absDir = path.join(repoRoot, relDir);
  const excluded = new Set(exclude);
  const out = [];
  const walk = (dir) => {
    for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
      if (excluded.has(entry.name)) continue;
      const abs = path.join(dir, entry.name);
      const rel = path.relative(repoRoot, abs).split(path.sep).join('/');
      if (excluded.has(rel)) continue;
      if (entry.isDirectory()) {
        walk(abs);
      } else if (entry.isFile()) {
        out.push(rel);
      }
    }
  };
  if (fs.existsSync(absDir)) walk(absDir);
  out.sort();
  return out;
}

export function collectUpdaterProducerInputs(repoRoot) {
  const files = [
    'packages/sdn-updater-module/build.mjs',
    'packages/sdn-updater-module/manifest.json',
    'packages/sdn-updater-module/package.json',
    'packages/sdn-updater-module/package-lock.json',
    ...listFilesRecursive(repoRoot, 'packages/sdn-updater-module/src'),
    ...listFilesRecursive(repoRoot, 'packages/sdn-updater-module/app'),
    ...listFilesRecursive(repoRoot, 'packages/sdn-updater-module/third_party'),
  ];
  return [...new Set(files)].sort();
}

export function hashInputFiles(repoRoot, relPaths) {
  const sorted = [...new Set(relPaths)].sort();
  const h = createHash('sha256');
  for (const rel of sorted) {
    const abs = path.join(repoRoot, rel);
    const digest = sha256Bytes(fs.readFileSync(abs));
    h.update(`${rel}\0${digest}\n`);
  }
  return h.digest('hex');
}

export function inspectWasmBundle(bytes) {
  const buf = Buffer.isBuffer(bytes) ? bytes : Buffer.from(bytes);
  if (buf.byteLength < 8 || buf.subarray(0, 8).compare(WASM_HEADER) !== 0) {
    throw new Error(`not a valid WebAssembly v1 binary (${buf.byteLength} bytes)`);
  }
  let hasRecTrailer = false;
  let recLength = 0;
  let canonical = buf;
  if (buf.byteLength >= 16 && buf.subarray(buf.byteLength - 4).compare(REC_MAGIC) === 0) {
    const len = buf.readUInt32LE(buf.byteLength - 8);
    const payloadEnd = buf.byteLength - 8 - len;
    if (len > 0 && payloadEnd >= 8) {
      hasRecTrailer = true;
      recLength = len;
      canonical = buf.subarray(0, payloadEnd);
    }
  }
  return {
    bytes: buf.byteLength,
    sha256: sha256Bytes(buf),
    hasRecTrailer,
    recLength,
    canonicalBytes: canonical.byteLength,
    canonicalSha256: sha256Bytes(canonical),
  };
}

export function extractInlineScriptHashes(html) {
  const inlineScript = /<script(?![^>]*\bsrc=)[^>]*>([\s\S]*?)<\/script>/gi;
  const out = [];
  let m;
  while ((m = inlineScript.exec(html)) !== null) {
    if (m[1].trim().length === 0) continue;
    out.push(`sha256-${createHash('sha256').update(m[1], 'utf8').digest('base64')}`);
  }
  return out;
}

export function extractCspScriptHashes(csp) {
  const scriptSrc = /(?:^|;)\s*script-src\s+([^;]+)/i.exec(csp);
  if (!scriptSrc) return [];
  return [...scriptSrc[1].matchAll(/'(sha256-[A-Za-z0-9+/=]+)'/g)].map((m) => m[1]);
}

export function hasLocalWalletImportMap(html) {
  const importMap = /<script[^>]*type=["']importmap["'][^>]*>([\s\S]*?)<\/script>/i.exec(html);
  if (!importMap) return false;
  return /"hd-wallet-wasm"\s*:\s*"\/wallet-wasm\/runtime\/index\.mjs(\?[^"]*)?"/.test(importMap[1]);
}

export function readCommittedOutputsManifest(repoRoot) {
  const absPath = path.join(repoRoot, COMMITTED_OUTPUTS_MANIFEST_REL);
  return JSON.parse(fs.readFileSync(absPath, 'utf8'));
}

export function writeCommittedOutputsManifest(repoRoot, manifest) {
  const absPath = path.join(repoRoot, COMMITTED_OUTPUTS_MANIFEST_REL);
  fs.writeFileSync(absPath, JSON.stringify(manifest, null, 2) + '\n');
}

export function buildDashboardEntry(repoRoot, { spaceawareUiCommit = null } = {}) {
  const files = {};
  for (const rel of DASHBOARD_OUTPUT_FILES) {
    files[rel] = statAndHashFile(repoRoot, rel);
  }
  return {
    producer: 'npm --prefix sdn-js run build:dashboard',
    inputsSha256: hashInputFiles(repoRoot, DASHBOARD_PRODUCER_INPUTS),
    inputCount: DASHBOARD_PRODUCER_INPUTS.length,
    ...(spaceawareUiCommit ? { spaceawareUiCommit } : {}),
    files,
  };
}

export function buildUpdaterEntry(repoRoot) {
  const manifest = JSON.parse(fs.readFileSync(path.join(repoRoot, UPDATER_MANIFEST_REL), 'utf8'));
  const inputs = collectUpdaterProducerInputs(repoRoot);
  const wasm = fs.readFileSync(path.join(repoRoot, UPDATER_OUTPUT_REL));
  const info = inspectWasmBundle(wasm);
  return {
    producer: 'npm --prefix packages/sdn-updater-module run build',
    pluginId: manifest.pluginId,
    version: manifest.version,
    inputsSha256: hashInputFiles(repoRoot, inputs),
    inputCount: inputs.length,
    file: UPDATER_OUTPUT_REL,
    bytes: info.bytes,
    sha256: info.sha256,
    hasRecTrailer: info.hasRecTrailer,
    canonicalBytes: info.canonicalBytes,
    canonicalSha256: info.canonicalSha256,
  };
}

export function buildBondAttestationEntry(repoRoot, { upstreamCommit, version = '1.1.0' }) {
  const wasm = fs.readFileSync(path.join(repoRoot, BOND_ATTESTATION_OUTPUT_REL));
  const info = inspectWasmBundle(wasm);
  return {
    producer: 'node scripts/sync-bond-attestation.mjs --modules <path-to-space-data-network-modules>',
    upstreamRepo: BOND_ATTESTATION_UPSTREAM_REPO,
    upstreamPath: BOND_ATTESTATION_UPSTREAM_PATH,
    upstreamCommit,
    pluginId: 'org.spacedatanetwork.bond-attestation',
    version,
    file: BOND_ATTESTATION_OUTPUT_REL,
    bytes: info.bytes,
    sha256: info.sha256,
    hasRecTrailer: info.hasRecTrailer,
    canonicalBytes: info.canonicalBytes,
    canonicalSha256: info.canonicalSha256,
  };
}
