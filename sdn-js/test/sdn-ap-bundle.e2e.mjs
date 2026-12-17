#!/usr/bin/env node
/**
 * End-to-end verification of the bundled @spacedatanetwork/sdn-js/sdn-ap subpath.
 *
 * Acceptance:
 * 1. `npm pack` produces a tarball that installs cleanly into an isolated temp
 *    directory with GIT_CONFIG_GLOBAL=/dev/null and GIT_SSH_COMMAND=/usr/bin/false
 *    (no git, no GitHub access, no devDependencies).
 * 2. Installed `dist/sdn-ap/LICENSE` carries PolyForm-Noncommercial-1.0.0,
 *    `NOTICE` and `wasm/LICENSES/` exist, and every file in `wasm/SHA256SUMS`
 *    matches its SHA-256 digest.
 * 3. Importing `@spacedatanetwork/sdn-js/sdn-ap` and its subpaths succeeds,
 *    instantiates `sdn-ap` (`0.7.24`), propagates a standard LEO OMM orbit, and
 *    returns finite physical ECI/TEME position and velocity vectors.
 */

import assert from 'node:assert/strict';
import { execFile } from 'node:child_process';
import fs from 'node:fs/promises';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { promisify } from 'node:util';

const execFileAsync = promisify(execFile);
const __filename = fileURLToPath(import.meta.url);
const __dirname = path.dirname(__filename);
const packageRoot = path.resolve(__dirname, '..');

const tmpRoot = await fs.mkdtemp(path.join(os.tmpdir(), 'sdn-ap-bundle-e2e-'));
let packedTgzPath = null;

try {
  const packResult = await execFileAsync('npm', ['pack', '--pack-destination', tmpRoot], {
    cwd: packageRoot,
    timeout: 120_000,
    maxBuffer: 16 * 1024 * 1024,
  });
  const tgzName = packResult.stdout
    .trim()
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter(Boolean)
    .at(-1);
  assert.ok(tgzName && tgzName.endsWith('.tgz'), `expected npm pack tarball filename, got: ${packResult.stdout}`);
  packedTgzPath = path.join(tmpRoot, tgzName);

  const consumerDir = path.join(tmpRoot, 'consumer');
  await fs.mkdir(consumerDir, { recursive: true });
  await fs.writeFile(
    path.join(consumerDir, 'package.json'),
    JSON.stringify(
      {
        name: 'sdn-ap-bundle-consumer-e2e',
        version: '1.0.0',
        private: true,
        type: 'module',
      },
      null,
      2,
    ),
  );

  const unauthEnv = {
    ...process.env,
    GIT_CONFIG_GLOBAL: '/dev/null',
    GIT_SSH_COMMAND: '/usr/bin/false',
  };

  await execFileAsync(
    'npm',
    ['install', '--no-audit', '--no-fund', packedTgzPath],
    {
      cwd: consumerDir,
      env: unauthEnv,
      timeout: 120_000,
      maxBuffer: 16 * 1024 * 1024,
    },
  );

  // Ensure devDependency @spacedatanetwork/sdn-ap is NOT installed as a separate package.
  const devPkgPath = path.join(consumerDir, 'node_modules/@spacedatanetwork/sdn-ap');
  await assert.rejects(() => fs.stat(devPkgPath), 'consumer install must not pull @spacedatanetwork/sdn-ap devDependency');

  const verifyScript = `
    import assert from 'node:assert/strict';
    import { createHash } from 'node:crypto';
    import fs from 'node:fs/promises';
    import path from 'node:path';
    import { fileURLToPath } from 'node:url';
    import * as flatbuffers from 'flatbuffers';
    import { OMM, OMMT } from 'spacedatastandards.org/lib/js/OMM/OMM.js';
    import { OEM } from 'spacedatastandards.org/lib/js/OEM/OEM.js';
    import { PLG } from 'spacedatastandards.org/lib/js/PLG/PLG.js';
    import { meanElementSource } from 'spacedatastandards.org/lib/js/OMM/meanElementSource.js';

    import * as sdnApDefault from '@spacedatanetwork/sdn-js/sdn-ap';
    import * as sdnApNode from '@spacedatanetwork/sdn-js/sdn-ap/node';
    import * as sdnApCore from '@spacedatanetwork/sdn-js/sdn-ap/core';
    import * as sdnApFfm from '@spacedatanetwork/sdn-js/sdn-ap/ffm';
    import * as sdnApHistory from '@spacedatanetwork/sdn-js/sdn-ap/history';
    import * as sdnApStudy from '@spacedatanetwork/sdn-js/sdn-ap/study';
    import * as sdnApSeedServer from '@spacedatanetwork/sdn-js/sdn-ap/seed-server';

    assert.equal(typeof sdnApDefault.createSdnAp, 'function', './sdn-ap must export createSdnAp');
    assert.equal(typeof sdnApNode.createSdnAp, 'function', './sdn-ap/node must export createSdnAp');
    assert.equal(typeof sdnApNode.openModuleHost, 'function', './sdn-ap/node must export openModuleHost');
    assert.equal(typeof sdnApCore.createSdnApCore, 'function', './sdn-ap/core must export createSdnApCore');
    assert.equal(typeof sdnApFfm.buildFfmConfiguration, 'function', './sdn-ap/ffm must export buildFfmConfiguration');
    assert.equal(typeof sdnApHistory.buildHistorySlices, 'function', './sdn-ap/history must export buildHistorySlices');
    assert.equal(typeof sdnApStudy.runStudy, 'function', './sdn-ap/study must export runStudy');
    assert.equal(typeof sdnApSeedServer.listenSeedServer, 'function', './sdn-ap/seed-server must export listenSeedServer');

    for (const sub of [
      '@spacedatanetwork/sdn-js/sdn-ap/browser',
      '@spacedatanetwork/sdn-js/sdn-ap/LICENSE',
      '@spacedatanetwork/sdn-js/sdn-ap/NOTICE',
      '@spacedatanetwork/sdn-js/sdn-ap/wasm/sdn-ap.wasm',
      '@spacedatanetwork/sdn-js/sdn-ap/wasm/sdn-element-sync.wasm',
      '@spacedatanetwork/sdn-js/sdn-ap/wasm/ffm.wasm',
    ]) {
      const resolved = import.meta.resolve(sub);
      const stat = await fs.stat(fileURLToPath(resolved));
      assert.ok(stat.isFile() && stat.size > 0, \`expected non-empty resolved subpath \${sub}\`);
    }

    const sdnApRoot = path.resolve(process.cwd(), 'node_modules/@spacedatanetwork/sdn-js/dist/sdn-ap');
    const licenseText = await fs.readFile(path.join(sdnApRoot, 'LICENSE'), 'utf8');
    assert.ok(licenseText.includes('PolyForm-Noncommercial-1.0.0') || licenseText.includes('PolyForm Noncommercial License 1.0.0'),
      'dist/sdn-ap/LICENSE must contain PolyForm Noncommercial 1.0.0');

    const noticeStat = await fs.stat(path.join(sdnApRoot, 'NOTICE'));
    assert.ok(noticeStat.isFile() && noticeStat.size > 0, 'dist/sdn-ap/NOTICE must exist');

    const licensesDirEntries = await fs.readdir(path.join(sdnApRoot, 'wasm/LICENSES'));
    assert.ok(licensesDirEntries.length > 0, 'dist/sdn-ap/wasm/LICENSES must be non-empty');

    const shaSumsRaw = await fs.readFile(path.join(sdnApRoot, 'wasm/SHA256SUMS'), 'utf8');
    const shaLines = shaSumsRaw.split(/\\r?\\n/).map((l) => l.trim()).filter(Boolean);
    assert.ok(shaLines.length >= 3, 'SHA256SUMS must list all wasm binaries');
    for (const line of shaLines) {
      const match = /^([0-9a-fA-F]{64})\\s+\\*?(.+)$/.exec(line);
      assert.ok(match, \`invalid SHA256SUMS line: \${line}\`);
      const [, expected, relFile] = match;
      const bytes = await fs.readFile(path.join(sdnApRoot, 'wasm', relFile));
      const actual = createHash('sha256').update(bytes).digest('hex');
      assert.equal(actual, expected.toLowerCase(), \`SHA-256 mismatch for \${relFile}\`);
    }

    const apHost = await sdnApNode.openModuleHost('ap');
    try {
      const manifestBytes = await apHost.readManifest();
      const manifest = PLG.getRootAsPLG(new flatbuffers.ByteBuffer(manifestBytes));
      assert.equal(manifest.VERSION(), '0.7.24', 'sdn-ap WASM manifest version must be 0.7.24');
    } finally {
      await apHost.destroy?.();
    }

    const nowMs = Date.UTC(2026, 11, 8, 12, 0, 0);
    const omm = new OMMT();
    omm.OBJECT_NAME = 'ISS (ZARYA)';
    omm.OBJECT_ID = '1998-067A';
    omm.NORAD_CAT_ID = 25544;
    omm.EPOCH = new Date(nowMs).toISOString().replace('Z', '');
    omm.MEAN_MOTION = 15.500894;
    omm.ECCENTRICITY = 0.00067;
    omm.INCLINATION = 51.6416;
    omm.RA_OF_ASC_NODE = 247.4627;
    omm.ARG_OF_PERICENTER = 130.536;
    omm.MEAN_ANOMALY = 325.0288;
    omm.EPHEMERIS_TYPE = 0;
    omm.MEAN_ELEMENT_THEORY = meanElementSource.SGP4;
    omm.BSTAR = 0.0001;

    const fbb = new flatbuffers.Builder(512);
    OMM.finishOMMBuffer(fbb, omm.pack(fbb));
    const ommRecord = fbb.asUint8Array();

    const sizePrefixRecord = (rec) => {
      const out = new Uint8Array(4 + rec.length);
      new DataView(out.buffer).setUint32(0, rec.length, true);
      out.set(rec, 4);
      return out;
    };

    const cache = sdnApNode.memoryCache();
    await cache.write({ omm: sizePrefixRecord(ommRecord), ocm: null, notices: [] });

    const sdnAp = await sdnApDefault.createSdnAp({
      cache,
      transport: null,
      now: () => nowMs,
    });
    try {
      const syncResult = await sdnAp.sync();
      assert.equal(syncResult.kept, 1, 'sdn-ap sync must keep the cached LEO OMM');

      const oems = await sdnAp.propagate({
        startMs: nowMs,
        horizonHours: 1,
        stepSeconds: 600,
        frame: 'TEME',
      });
      assert.equal(oems.length, 1, 'propagate must return one $OEM FlatBuffer');

      const oem = OEM.getRootAsOEM(new flatbuffers.ByteBuffer(oems[0])).unpack();
      assert.equal(oem.EPHEMERIS_DATA_BLOCK.length, 1, 'OEM must contain one ephemeris block');
      const block = oem.EPHEMERIS_DATA_BLOCK[0];
      assert.equal(block.EPHEMERIS_DATA_LINES.length, 7, '1h at 600s step must produce 7 ephemeris states');

      for (const state of block.EPHEMERIS_DATA_LINES) {
        const r = Math.hypot(state.X, state.Y, state.Z);
        const v = Math.hypot(state.X_DOT, state.Y_DOT, state.Z_DOT);
        assert.ok(Number.isFinite(r) && r > 6500 && r < 7200, \`expected physical LEO radius in km, got \${r}\`);
        assert.ok(Number.isFinite(v) && v > 7.0 && v < 8.2, \`expected physical LEO speed in km/s, got \${v}\`);
      }

      // The states of every loaded object at one instant, for a display.
      assert.equal((await sdnAp.prepare({ time: nowMs })).done, true, 'prepare() must finish');
      const now = sdnAp.positions({ time: nowMs, frame: 'TEME' }), first = block.EPHEMERIS_DATA_LINES[0];
      assert.deepEqual([now.count, now.noradIds[0], now.status[0]], [1, 25544, sdnApNode.POSITION_STATUS.ready]);
      for (const [i, want] of [first.X, first.Y, first.Z].entries())
        assert.ok(Math.abs(now.states[i] - want) < 1e-5, \`positions() must equal propagate(): \${now.states[i]} and \${want}\`);

      console.log('PASS sdn-ap-bundle-consumer (version=0.7.24, states=' + block.EPHEMERIS_DATA_LINES.length + ')');
    } finally {
      await sdnAp.close();
    }
  `;

  const verifyScriptPath = path.join(consumerDir, 'verify.mjs');
  await fs.writeFile(verifyScriptPath, verifyScript, 'utf8');

  const { stdout, stderr } = await execFileAsync(process.execPath, [verifyScriptPath], {
    cwd: consumerDir,
    env: unauthEnv,
    timeout: 120_000,
    maxBuffer: 16 * 1024 * 1024,
  });
  if (stderr.trim()) process.stderr.write(stderr);
  process.stdout.write(stdout);
  assert.ok(stdout.includes('PASS sdn-ap-bundle-consumer'), 'consumer verification must pass');
  console.log('PASS sdn-ap-bundle.e2e.mjs');
} finally {
  await fs.rm(tmpRoot, { recursive: true, force: true });
}
process.exit(0);
