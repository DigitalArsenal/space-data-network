#!/usr/bin/env node
// Prepares a release roll for the signed update channel, for every platform in
// the release, and stops before signing (stack #3078). It holds no key.
//
//   node deployment/release/prepare-update-roll.mjs --release-dir <dist/release-local/X> \
//     --version <X> --sequence <n> [--roots <public roots json>] [--roots-default <path>] \
//     [--targets linux-amd64,darwin-arm64] [--key-id <id>] [--live-index-dir <dir>] \
//     [--local-feed <dir>] [--stage-tools]
//
// <release-dir>/out holds spacedatanetwork-<X>-<platform>-<arch>.tar.gz for each
// target (cut-release-local.sh writes them). For each target this
//   1. cleans the archive into the update payload's bundle (no ._ entries, no
//      trust/, root-owned, preserving empty runtime/wasmedge for static-WasmEdge
//      bundles so apply.go's amputation guard passes on existing nodes): payload-clean/
//   2. wraps it in the inert carrier and records its digests: update-payload/<target>/
// and then writes <release-dir>/sign-<X>.sh. With --stage-tools it also copies
// deployment/release/, package.json, and sdn-server/internal/sec001/denylist.json
// into <release-dir>/tools/ so sign-<X>.sh can run standalone from any staging dir.
// The sign script takes one argument, the path of the release signing key's PEM,
// and: pins each carrier's sha256, signs every target's manifest, builds one feed
// tree with one entry per target, verifies it as a node would
// (verify-cli-update-feed.mjs, one entry per target), and merges each target's
// entry into that lane's live index (merge-feed-index.mjs;
// <live-index-dir>/live-index-<platform>-<arch>.json, a lane with none gets a
// fresh index). It publishes nothing.
import { chmod, copyFile, cp, mkdir, readFile, rm, writeFile } from 'node:fs/promises';
import { createHash } from 'node:crypto';
import { execFile } from 'node:child_process';
import { existsSync } from 'node:fs';
import { basename, dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { promisify } from 'node:util';
import { archiveEntries, buildCliUpdateCarrier } from './build-cli-update-payload.mjs';

const run = promisify(execFile);
const here = dirname(fileURLToPath(import.meta.url));
const runtimeTreePattern = /^(?:\.\/)?([^/]+\/)?runtime(?:\/|$)/;
const runtimeWasmedgePattern = /^(?:\.\/)?([^/]+\/)?runtime\/wasmedge(?:\/|$)/;

function parseArgs(argv) {
  const o = {};
  for (let i = 0; i < argv.length; i += 1) {
    const arg = argv[i];
    if (!arg.startsWith('--')) throw new Error(`invalid argument near ${arg}`);
    const key = arg.slice(2).replace(/-([a-z])/g, (_, c) => c.toUpperCase());
    if (key === 'stageTools' && (argv[i + 1] === undefined || argv[i + 1].startsWith('--'))) {
      o[key] = true;
      continue;
    }
    if (argv[i + 1] === undefined) throw new Error(`invalid argument near ${arg}`);
    o[key] = argv[i + 1];
    i += 1;
  }
  return o;
}

function asBool(value) {
  return value === true || value === 'true' || value === '1';
}

async function stageReleaseTools(repo, releaseDir) {
  const toolsDir = join(releaseDir, 'tools');
  await rm(toolsDir, { recursive: true, force: true });
  await mkdir(join(toolsDir, 'deployment'), { recursive: true });
  await mkdir(join(toolsDir, 'sdn-server', 'internal', 'sec001'), { recursive: true });
  await cp(join(repo, 'deployment', 'release'), join(toolsDir, 'deployment', 'release'), {
    recursive: true,
    filter: (src) => basename(src) !== '.DS_Store',
  });
  await copyFile(join(repo, 'package.json'), join(toolsDir, 'package.json'));
  await copyFile(
    join(repo, 'sdn-server', 'internal', 'sec001', 'denylist.json'),
    join(toolsDir, 'sdn-server', 'internal', 'sec001', 'denylist.json'),
  );
  return toolsDir;
}

export async function prepareUpdateRoll(options) {
  const releaseDir = resolve(need(options.releaseDir, 'release-dir'));
  const version = need(options.version, 'version');
  const sequence = Number(need(options.sequence, 'sequence'));
  if (!Number.isSafeInteger(sequence) || sequence < 1) throw new Error('sequence must be a positive integer');
  const rootsDefault = options.rootsDefault ? String(options.rootsDefault) : '';
  const roots = options.roots ? resolve(options.roots) : (rootsDefault ? '' : resolve(need(options.roots, 'roots')));
  const stageTools = asBool(options.stageTools);
  const keyId = options.keyId || '77e5c18bb45c';
  const targets = (options.targets || 'linux-amd64,darwin-arm64').split(',').filter(Boolean);
  const feedBase = options.baseUrl || '';
  const repo = resolve(here, '../..');
  const prepared = [];
  for (const target of targets) {
    const m = /^(linux|darwin|windows)-(amd64|arm64)$/.exec(target);
    if (!m) throw new Error(`unknown target ${target}`);
    const archive = join(releaseDir, 'out', `spacedatanetwork-${version}-${target}.tar.gz`);
    if (!existsSync(archive)) throw new Error(`no release archive for ${target}: ${archive}`);
    const clean = join(releaseDir, 'payload-clean', `spacedatanetwork-${version}-${target}.tar.gz`);
    await mkdir(dirname(clean), { recursive: true });
    const cleaned = await run('python3', ['-I', join(here, 'clean-update-payload.py'), archive, clean]);
    console.log(cleaned.stdout.trim());
    const cleanEntries = await archiveEntries(clean, 'tar.gz');
    if (cleanEntries.some((entry) => runtimeTreePattern.test(entry)) && !cleanEntries.some((entry) => runtimeWasmedgePattern.test(entry))) {
      throw new Error(`${target}: cleaned full-bundle payload omits runtime/wasmedge/ (apply.go would refuse it on existing installs)`);
    }
    const payloadDir = join(releaseDir, 'update-payload', target);
    const { carrierPath } = await buildCliUpdateCarrier({ bundleArchive: clean, carrierOutDir: payloadDir });
    const sha = createHash('sha256').update(await readFile(carrierPath)).digest('hex');
    console.log(`${target}: carrier sha256 ${sha}`);
    prepared.push({ target, platform: m[1], arch: m[2], sha });
  }
  if (roots) {
    await copyFile(roots, join(releaseDir, 'update-roots.public.json'));
  }
  const toolsDir = stageTools ? await stageReleaseTools(repo, releaseDir) : '';
  const script = signScript({
    version,
    sequence,
    keyId,
    prepared,
    baseUrl: feedBase,
    localFeed: options.localFeed,
    stageTools,
    rootsDefault,
  });
  const scriptPath = join(releaseDir, `sign-${version}.sh`);
  await writeFile(scriptPath, script);
  await chmod(scriptPath, 0o755);
  return { scriptPath, prepared, toolsDir };
}

function need(value, name) {
  if (!value) throw new Error(`--${name} is required`);
  return value;
}

export function signScript({ version, sequence, keyId, prepared, baseUrl, localFeed, stageTools = false, rootsDefault = '' }) {
  const lines = [];
  lines.push('#!/bin/bash');
  lines.push(`# Signs the ${version} update manifests (${prepared.map((p) => p.target).join(', ')}), verifies the feed as a node would,`);
  lines.push('# and merges each target into its lane\'s live index. Local only: publishes nothing.');
  lines.push(`#   sign-${version}.sh <path to the release signing key, PEM>`);
  lines.push('set -euo pipefail');
  lines.push('[[ $# -ge 1 && -f "$1" ]] || { echo "usage: $0 <path to the release signing key, PEM>" >&2; exit 2; }');
  lines.push('key="$(cd "$(dirname "$1")" && pwd)/$(basename "$1")"');
  lines.push(`D="$(cd "$(dirname "$0")" && pwd)"; cd "\${REPO:-${stageTools ? '$D/tools' : '$D/../../..'}}"`);
  lines.push(`keyid="\${KEY_ID:-${keyId}}"; roots="\${ROOTS:-${rootsDefault || '$D/update-roots.public.json'}}"`);
  lines.push('feed="$D/feed/update-feed"; t="$(date -u +%Y-%m-%dT%H:%M:%SZ)"');
  const entries = [];
  for (const p of prepared) {
    const dir = `"$D/update-payload/${p.target}"`;
    lines.push(`echo "${p.sha}  $D/update-payload/${p.target}/update.wasm" | shasum -a 256 -c - >/dev/null`);
    lines.push(`node deployment/release/sign-cli-update-payload.mjs --payload-dir ${dir} --version ${version} --sequence ${sequence} \\`);
    lines.push(`  --channel release --platform ${p.platform} --arch ${p.arch} --format tar.gz --key-id "$keyid" --created-at "$t" --key "$key"`);
    entries.push(`--entry "$D/update-payload/${p.target}/manifest.json:$D/update-payload/${p.target}/update.wasm"`);
  }
  const base = baseUrl ? ` --base-url ${baseUrl}` : '';
  lines.push(`node deployment/release/build-sdn-update-feed.js --out-dir "$feed" --generated-at "$t"${base} ${entries.join(' ')}`);
  lines.push(`node deployment/release/verify-cli-update-feed.mjs --feed-dir "$feed" --roots "$roots" --expect-version ${version} --expect-count ${prepared.length}`);
  for (const p of prepared) {
    const live = `"$D/live-index-${p.target}.json"`;
    const local = localFeed ? ` --local-feed ${localFeed}` : '';
    lines.push(`if [[ -f ${live} ]]; then liveopt=(--live ${live}); else liveopt=(); fi`);
    lines.push(`node deployment/release/merge-feed-index.mjs --manifest "$D/update-payload/${p.target}/manifest.json" --generated-at "$t" --out "$D/index-${version}-${p.target}.json" "\${liveopt[@]}"${base}${local}`);
  }
  lines.push(`echo "SIGNED AND VERIFIED: ${version} (sequence ${sequence}) for ${prepared.map((p) => p.target).join(', ')}; merged indexes $D/index-${version}-<target>.json. Nothing has been published."`);
  return `${lines.join('\n')}\n`;
}

if (process.argv[1] === fileURLToPath(import.meta.url)) {
  prepareUpdateRoll(parseArgs(process.argv.slice(2)))
    .then((r) => console.log(`wrote ${r.scriptPath}`))
    .catch((e) => { console.error(e.message); process.exit(1); });
}
