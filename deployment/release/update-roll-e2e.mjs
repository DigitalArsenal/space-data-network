#!/usr/bin/env node
// The release tooling's roll, end to end, for linux/amd64 AND darwin/arm64
// (stack #3078): throwaway ML-DSA keys made here (never the release key), small
// release archives for both platforms, the real prepare / sign / feed / verify /
// merge tools. Proves:
//   - one sign script signs both platforms and verify-cli-update-feed.mjs
//     verifies one entry per platform, the way a node will;
//   - the payload carries no trust/ and no macOS ._ entries;
//   - merge-feed-index.mjs adds the release to a lane's live index with every
//     live entry unchanged (linux: 1 -> 2), and starts a lane that has none
//     (darwin: 0 -> 1);
//   - a feed signed by a key the roots do not list is refused.
// Prints UPDATE-ROLL-E2E PASS. Needs node, tar and python3; runs in about 10 s.
import { generateKeyPairSync, createPublicKey } from 'node:crypto';
import { execFile } from 'node:child_process';
import { cp, mkdir, mkdtemp, readFile, readdir, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { promisify } from 'node:util';
import { publicKeyBase64 } from './sign-update-manifest.mjs';
import { archiveEntries } from './build-cli-update-payload.mjs';
import { extractBundleBytes } from './build-update-carrier.mjs';
import { prepareUpdateRoll } from './prepare-update-roll.mjs';

const run = promisify(execFile);
const here = dirname(fileURLToPath(import.meta.url));
const repo = resolve(here, '../..');
const BASE = 'https://feed.e2e.invalid/updates';
const started = Date.now();

function assert(cond, message) {
  if (!cond) throw new Error(`UPDATE-ROLL-E2E FAIL: ${message}`);
}

async function makeKey(dir, name) {
  const { privateKey } = generateKeyPairSync('ml-dsa-65');
  const pem = join(dir, `${name}.pem`);
  await writeFile(pem, privateKey.export({ type: 'pkcs8', format: 'pem' }), { mode: 0o600 });
  return { pem, spki: publicKeyBase64(createPublicKey(privateKey)) };
}

async function makeArchive(dir, release, version, target) {
  const wrapper = `spacedatanetwork-${version}-${target}`;
  const tree = join(dir, 'tree', wrapper);
  await mkdir(join(tree, 'bin'), { recursive: true });
  await mkdir(join(tree, 'runtime', 'modules'), { recursive: true });
  await mkdir(join(tree, 'runtime', 'sdn'), { recursive: true });
  await mkdir(join(tree, 'runtime', 'ui'), { recursive: true });
  await mkdir(join(tree, 'trust'), { recursive: true });
  const daemon = `#!/bin/sh\n# ${target} ${version}\n`;
  await writeFile(join(tree, 'bin', 'spacedatanetwork'), daemon, { mode: 0o755 });
  await writeFile(join(tree, 'runtime', 'sdn', 'spacedatanetwork'), daemon, { mode: 0o755 });
  await writeFile(join(tree, 'trust', 'update-roots.json'), '{"demo":"must not ship"}\n');
  await writeFile(join(tree, '._AppleDouble'), 'macOS metadata');
  const { createHash } = await import('node:crypto');
  await writeFile(join(tree, 'manifest.json'), JSON.stringify({
    schema: 'org.spacedatanetwork.bundle.v1', version, channel: 'release', signature: 'e2e',
    update: { feedBaseUrl: BASE, pubsubTopic: '/sdn/updates/v1/release', updaterModule: 'm', updaterWasm: 'w' },
    artifacts: [{ path: 'bin/spacedatanetwork', sha256: createHash('sha256').update(daemon).digest('hex') }],
  }));
  const out = join(release, 'out');
  await mkdir(out, { recursive: true });
  await run('tar', ['-czf', join(out, `${wrapper}.tar.gz`), '-C', join(dir, 'tree'), wrapper], { env: { ...process.env, COPYFILE_DISABLE: '1' } });
}

async function roll({ dir, release, version, sequence, targets, roots, rootsDefault, stageTools, key, liveDir, localFeed }) {
  for (const t of targets) await makeArchive(dir, release, version, t);
  const { scriptPath } = await prepareUpdateRoll({
    releaseDir: release, version, sequence, targets: targets.join(','), roots, rootsDefault, stageTools, baseUrl: BASE, keyId: 'e2e-roll', liveIndexDir: liveDir, localFeed,
  });
  if (liveDir) {
    for (const f of await readdir(liveDir)) await cp(join(liveDir, f), join(release, f));
  }
  const env = { ...process.env };
  if (stageTools) {
    delete env.REPO;
  } else {
    env.REPO = repo;
  }
  return run('bash', [scriptPath, key], { cwd: stageTools ? release : repo, env, maxBuffer: 64 << 20 });
}

async function main() {
  const dir = await mkdtemp(join(tmpdir(), 'sdn-update-roll-e2e-'));
  try {
    const trusted = await makeKey(dir, 'trusted');
    const stranger = await makeKey(dir, 'stranger');
    const rootsPath = join(dir, 'roots.json');
    await writeFile(rootsPath, JSON.stringify({ 'e2e-roll': trusted.spki }));

    // Release 1.0.0 (linux only), "published": its feed tree is the live feed.
    const r1 = join(dir, 'release-1.0.0');
    const first = await roll({ dir: join(dir, 'a'), release: r1, version: '1.0.0', sequence: 1, targets: ['linux-amd64'], roots: rootsPath, key: trusted.pem });
    assert(/SIGNED AND VERIFIED/.test(first.stdout), 'the 1.0.0 roll did not finish');
    const liveFeed = join(r1, 'feed', 'update-feed');
    const liveDir = join(dir, 'live');
    await mkdir(liveDir);
    await cp(join(r1, `index-1.0.0-linux-amd64.json`), join(liveDir, 'live-index-linux-amd64.json'));

    // Release 1.1.0 for BOTH platforms against that live feed, using --stage-tools
    // and --roots-default so sign-1.1.0.sh runs standalone from r2/tools with
    // staged sec001/denylist.json and no REPO env override.
    const r2 = join(dir, 'release-1.1.0');
    const second = await roll({
      dir: join(dir, 'b'),
      release: r2,
      version: '1.1.0',
      sequence: 2,
      targets: ['linux-amd64', 'darwin-arm64'],
      rootsDefault: rootsPath,
      stageTools: true,
      key: trusted.pem,
      liveDir,
      localFeed: liveFeed,
    });
    const verified = second.stdout.split('\n').filter((l) => l.startsWith('verified '));
    assert(verified.length === 2, `verify-cli-update-feed verified ${verified.length} entries, want 2 (one per platform):\n${second.stdout}`);
    assert(verified.some((l) => l.includes('linux/amd64')) && verified.some((l) => l.includes('darwin/arm64')), 'the verified entries are not linux/amd64 and darwin/arm64');

    // Static-WasmEdge inputs had no runtime/wasmedge/; cleaned payloads and
    // wrapped carriers must preserve an empty runtime/wasmedge/ and drop trust/ + ._*.
    for (const target of ['linux-amd64', 'darwin-arm64']) {
      const bundleBytes = extractBundleBytes(await readFile(join(r2, 'update-payload', target, 'update.wasm')));
      const extracted = join(dir, `carrier-${target}.tar.gz`);
      await writeFile(extracted, bundleBytes);
      const entries = await archiveEntries(extracted, 'tar.gz');
      assert(entries.some((e) => /(?:^|\/)runtime\/wasmedge\/?$/.test(e)), `${target}: carrier omits runtime/wasmedge/`);
      assert(!entries.some((e) => /(?:^|\/)trust(?:\/|$)/.test(e)), `${target}: carrier still contains trust/`);
      assert(!entries.some((e) => /(?:^|\/)\._/.test(e)), `${target}: carrier still contains AppleDouble ._ entry`);
    }

    const linux = JSON.parse(await readFile(join(r2, 'index-1.1.0-linux-amd64.json'), 'utf8'));
    const darwin = JSON.parse(await readFile(join(r2, 'index-1.1.0-darwin-arm64.json'), 'utf8'));
    assert(linux.updates.length === 2 && linux.updates[0].version === '1.1.0' && linux.updates[1].version === '1.0.0', 'the linux lane is not 1.1.0 over the unchanged 1.0.0');
    assert(darwin.updates.length === 1 && darwin.updates[0].target.platform === 'darwin' && darwin.updates[0].target.arch === 'arm64', 'the darwin lane is not one darwin/arm64 entry');
    const old = JSON.parse(await readFile(join(liveDir, 'live-index-linux-amd64.json'), 'utf8')).updates[0];
    assert(JSON.stringify(linux.updates[1]) === JSON.stringify(old), 'the live linux entry changed in the merge');
    for (const entry of [...linux.updates, ...darwin.updates]) {
      assert(entry.manifest_url.startsWith(`${BASE}/cli-bundle/release/${entry.target.platform}/${entry.target.arch}/`), `entry ${entry.update_id} names ${entry.manifest_url}`);
    }

    // A feed signed by a key the roots do not list is refused.
    let refused = false;
    try {
      await roll({ dir: join(dir, 'c'), release: join(dir, 'release-1.2.0'), version: '1.2.0', sequence: 3, targets: ['linux-amd64', 'darwin-arm64'], roots: rootsPath, key: stranger.pem });
    } catch (error) {
      refused = /Update feed verification|signature|key/i.test(`${error.stdout}${error.stderr}`);
    }
    assert(refused, 'a roll signed by a key the roots do not list was not refused');
    console.log(`UPDATE-ROLL-E2E PASS in ${Math.round((Date.now() - started) / 1000)}s`);
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}

main().catch((error) => { console.error(error.message); process.exit(1); });
