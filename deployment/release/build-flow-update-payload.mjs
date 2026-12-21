#!/usr/bin/env node
/**
 * build-flow-update-payload — packages a compiled SDN flow bundle directory
 * (runtime.wasm + flow.json + optional artifact.json + optional children/*.wasm)
 * plus signed node config and capability approvals into a flow-bundle tar.gz
 * archive, update.wasm carrier, and unsigned org.spacedatanetwork.update.v1
 * manifest ready for release signing (stack #3424).
 *
 * Usage:
 *   node deployment/release/build-flow-update-payload.mjs \
 *     --flow-dir path/to/dist/flow/runtime \
 *     --flow-id com.digitalarsenal.flows.swpc-realtime \
 *     --version 0.1.0 \
 *     --channel release \
 *     --sequence 1766200000 \
 *     --key-id <release-key-id> \
 *     --out-dir dist/flow-payload \
 *     [--kind service|mount|both] \
 *     [--mount-path /api/v1/...] \
 *     [--config-file path/to/config.json] \
 *     [--intervals-file path/to/intervals.json] \
 *     [--capability http --capability storage_ingest ...] \
 *     [--restart-required] \
 *     [--created-at 2026-12-21T00:00:00Z]
 */
import { execFileSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { copyFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync, readdirSync, rmSync, statSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { buildUpdateManifest } from './sign-update-manifest.mjs';

function arg(name, fallback = '') {
  const i = process.argv.indexOf(`--${name}`);
  if (i >= 0 && process.argv[i + 1] && !process.argv[i + 1].startsWith('--')) {
    return process.argv[i + 1];
  }
  return fallback;
}
function argList(name) {
  const out = [];
  for (let i = 0; i < process.argv.length - 1; i++) {
    if (process.argv[i] === `--${name}` && !process.argv[i + 1].startsWith('--')) {
      out.push(process.argv[i + 1]);
    }
  }
  return out;
}
const flag = (name) => process.argv.includes(`--${name}`);

const flowDir = resolve(arg('flow-dir'));
const flowId = arg('flow-id').trim();
const version = arg('version').trim();
const channel = arg('channel', 'release').trim();
const sequence = Number(arg('sequence'));
const keyId = arg('key-id').trim();
const outDir = resolve(arg('out-dir'));
const kind = arg('kind', 'service').trim();
const mountPath = arg('mount-path', '').trim();
const configFile = arg('config-file', '').trim();
const intervalsFile = arg('intervals-file', '').trim();
const capabilities = argList('capability');
const restartRequired = flag('restart-required');
const createdAt = arg('created-at', new Date().toISOString());

if (!flowDir || !flowId || !version || !Number.isInteger(sequence) || sequence <= 0 || !keyId || !outDir) {
  console.error('required: --flow-dir, --flow-id, --version, --sequence, --key-id, --out-dir');
  process.exit(2);
}

const sha256 = (b) => createHash('sha256').update(b).digest('hex');
const expiresAt = new Date(Date.parse(createdAt) + 90 * 24 * 3600 * 1000).toISOString();
const updateId = `flow-bundle-${channel}-${flowId}-${version}`;

const work = mkdtempSync(join(tmpdir(), 'sdn-flow-payload-'));
try {
  const bundleName = `sdn-flow-bundle-${flowId}-${version}`;
  const bundleRoot = join(work, bundleName);
  mkdirSync(join(bundleRoot, 'flow'), { recursive: true });

  const files = [];
  for (const reqFile of ['runtime.wasm', 'flow.json']) {
    const src = join(flowDir, reqFile);
    if (!existsSync(src)) {
      throw new Error(`missing required flow file: ${src}`);
    }
    copyFileSync(src, join(bundleRoot, 'flow', reqFile));
    files.push(`flow/${reqFile}`);
  }
  if (existsSync(join(flowDir, 'artifact.json'))) {
    copyFileSync(join(flowDir, 'artifact.json'), join(bundleRoot, 'flow', 'artifact.json'));
    files.push('flow/artifact.json');
  }
  const childrenDir = join(flowDir, 'children');
  if (existsSync(childrenDir) && statSync(childrenDir).isDirectory()) {
    mkdirSync(join(bundleRoot, 'flow', 'children'), { recursive: true });
    for (const name of readdirSync(childrenDir).sort()) {
      if (!name.endsWith('.wasm') || name.startsWith('.')) continue;
      copyFileSync(join(childrenDir, name), join(bundleRoot, 'flow', 'children', name));
      files.push(`flow/children/${name}`);
    }
  }

  const artifacts = files.map((rel) => ({ path: rel, sha256: sha256(readFileSync(join(bundleRoot, rel))) }));
  writeFileSync(
    join(bundleRoot, 'manifest.json'),
    `${JSON.stringify({ schema: 'org.spacedatanetwork.bundle.v1', version, channel, artifacts }, null, 2)}\n`,
  );

  const archivePath = join(work, `${bundleName}.tar.gz`);
  const tarFlags = process.platform === 'darwin' ? ['--no-mac-metadata', '--no-xattrs'] : [];
  execFileSync('tar', [...tarFlags, '-czf', archivePath, bundleName], {
    cwd: work,
    env: { ...process.env, COPYFILE_DISABLE: '1' },
  });
  const bundleBytes = readFileSync(archivePath);

  // Build WASM carrier custom section ("sdn.update.bundle") matching update.BuildCarrier.
  const carrierName = Buffer.from('sdn.update.bundle', 'utf8');
  const leb = (n) => {
    const out = [];
    let v = n;
    do {
      let b = v & 0x7f;
      v >>>= 7;
      if (v !== 0) b |= 0x80;
      out.push(b);
    } while (v !== 0);
    return Buffer.from(out);
  };
  const payload = Buffer.concat([leb(carrierName.length), carrierName, bundleBytes]);
  const carrierBytes = Buffer.concat([
    Buffer.from([0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00]),
    Buffer.from([0x00]),
    leb(payload.length),
    payload,
  ]);

  const manifest = buildUpdateManifest({
    updateId,
    version,
    channel,
    platform: 'any',
    arch: 'any',
    kind: 'flow-bundle',
    keyId,
    sequence,
    createdAt,
    expiresAt,
    bundleBytes,
    wasmBytes: carrierBytes,
  });
  manifest.modules = artifacts.map((a) => ({ id: a.path.replace(/^flow\//, ''), hash: a.sha256, path: a.path }));
  const flowMeta = {
    flow_id: flowId,
    kind,
    hot_reload: !restartRequired,
    ...(restartRequired ? { restart_required: true } : {}),
    ...(mountPath ? { mount_path: mountPath } : {}),
    ...(configFile ? { config: JSON.parse(readFileSync(resolve(configFile), 'utf8')) } : {}),
    ...(intervalsFile ? { intervals: JSON.parse(readFileSync(resolve(intervalsFile), 'utf8')) } : {}),
    ...(capabilities.length > 0 ? { capabilities } : {}),
  };
  manifest.flow = flowMeta;

  mkdirSync(outDir, { recursive: true });
  writeFileSync(join(outDir, 'update.wasm'), carrierBytes);
  writeFileSync(join(outDir, 'manifest.unsigned.json'), `${JSON.stringify(manifest, null, 2)}\n`);
  console.log(JSON.stringify({
    update_id: updateId,
    flow_id: flowId,
    version,
    sequence,
    bundle_hash: sha256(bundleBytes),
    bundle_size: bundleBytes.length,
    wasm_hash: sha256(carrierBytes),
    wasm_size: carrierBytes.length,
    out_dir: outDir,
  }, null, 2));
} finally {
  rmSync(work, { recursive: true, force: true });
}
