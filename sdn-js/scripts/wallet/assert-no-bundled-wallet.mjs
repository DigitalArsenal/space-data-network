/**
 * The wallet runtime is never part of sdn-js (owner ruling 2026-12-20, stack
 * #3255): the stack has ONE hd-wallet-wasm instance, supplied by the host.
 * This module is the build's two halves of that rule:
 *
 *   WALLET_EXTERNALS      esbuild `external` entries that keep the bare
 *                         specifiers in every emitted entry.
 *   assertNoBundledWallet scan of dist/ that fails the build if wallet runtime
 *                         code or its wasm ever lands there again.
 */
import fs from 'node:fs/promises';
import path from 'node:path';

export const WALLET_EXTERNALS = Object.freeze([
  'hd-wallet-wasm',
  'hd-wallet-wasm/*',
  'hd-wallet-ui',
  'hd-wallet-ui/*',
]);

// Source markers of hd-wallet-wasm's runtime and Emscripten loader, plus the
// wasm's own export names. A bare `import ... from "hd-wallet-wasm"` contains
// none of these.
const TEXT_MARKERS = [
  /hd-wallet-wasm[\\/]dist[\\/]/u,
  /\bhd_wallet_[a-z0-9_]+/u,
  /_hd_x509_verify_wallet_attestation/u,
  /Failed to load hd-wallet\.wasm/u,
  /HD_WALLET_SDN_PLUGIN_MANIFEST/u,
];
// The base64 of the wasm magic + version (\0asm 01 00 00 00) in a data URI.
const BASE64_WASM_DATA_URI = /data:application\/(?:octet-stream|wasm);base64,AGFzbQEAAAA/u;

async function* walk(dir) {
  for (const entry of await fs.readdir(dir, { withFileTypes: true })) {
    const full = path.join(dir, entry.name);
    if (entry.isDirectory()) yield* walk(full);
    else if (entry.isFile()) yield full;
  }
}

export async function findBundledWallet(distDir) {
  const findings = [];
  for await (const file of walk(distDir)) {
    const rel = path.relative(distDir, file);
    if (/(^|[\\/])hd-wallet[^\\/]*\.wasm$/u.test(rel)) {
      findings.push(`${rel}: wallet wasm file`);
      continue;
    }
    if (!/\.(?:mjs|js|cjs|json|ts)$/u.test(file)) continue;
    const source = await fs.readFile(file, 'utf8');
    for (const marker of TEXT_MARKERS) {
      const hit = marker.exec(source);
      if (hit) findings.push(`${rel}: wallet runtime marker ${JSON.stringify(hit[0])}`);
    }
    if (BASE64_WASM_DATA_URI.test(source)) findings.push(`${rel}: inline base64 wasm`);
  }
  return findings;
}

export async function assertNoBundledWallet({ distDir }) {
  const findings = await findBundledWallet(distDir);
  if (findings.length > 0) {
    throw new Error(
      '[sdn-js] the wallet runtime must never be bundled (stack #3255); the host supplies the one ' +
        'hd-wallet-wasm instance through the bare specifier. Found:\n  ' + findings.join('\n  '),
    );
  }
  console.log('[sdn-js] wallet guard: no hd-wallet runtime code or wasm in dist/');
}
