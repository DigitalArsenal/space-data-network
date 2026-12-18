import assert from 'node:assert/strict';
import { chmodSync, copyFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import { spawnSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import test from 'node:test';

const repoRoot = resolve(dirname(fileURLToPath(import.meta.url)), '../..');
const fakeGoogleApiKey = `AIza${'a'.repeat(35)}`;

test('oss preflight ignores generated docs ecosystem bundle without ignoring ordinary files', () => {
  const repo = createTempRepo();

  writeTrackedFile(repo, 'docs/network-ecosystem-demo.mjs', `const wasmPayload = "${fakeGoogleApiKey}";\n`);
  git(repo, ['add', '.']);

  const generatedOnly = runPreflight(repo);
  assert.equal(generatedOnly.status, 0, generatedOnly.stdout + generatedOnly.stderr);

  writeTrackedFile(repo, 'src/config.js', `export const key = "${fakeGoogleApiKey}";\n`);
  git(repo, ['add', 'src/config.js']);

  const ordinarySecret = runPreflight(repo);
  assert.notEqual(ordinarySecret.status, 0, ordinarySecret.stdout + ordinarySecret.stderr);
  assert.match(ordinarySecret.stdout, /src\/config\.js/);
  assert.doesNotMatch(ordinarySecret.stdout, /docs\/network-ecosystem-demo\.mjs/);
});

test('oss preflight still reports production endpoints in generated docs ecosystem bundle', () => {
  const repo = createTempRepo();

  const productionEndpoint = 'https://api.' + 'spaceaware.io';
  writeTrackedFile(repo, 'docs/network-ecosystem-demo.mjs', `export const endpoint = "${productionEndpoint}";\n`);
  git(repo, ['add', '.']);

  const generatedEndpoint = runPreflight(repo);
  assert.notEqual(generatedEndpoint.status, 0, generatedEndpoint.stdout + generatedEndpoint.stderr);
  assert.match(generatedEndpoint.stdout, /production endpoint or host references detected/);
  assert.match(generatedEndpoint.stdout, /docs\/network-ecosystem-demo\.mjs/);
});

/**
 * Everything the preflight runs besides its own scans. The list is read from
 * scripts/oss-preflight.sh itself, because a hand-kept list went stale twice:
 * the purge-migration step and the sdn-js layering step each landed without
 * the fixture learning about them, and this suite failed on MODULE_NOT_FOUND
 * rather than on anything the preflight does. A `.test.mjs` step also needs
 * the script it tests; the layering step reads sdn-js's manifest and lockfile.
 */
function preflightInputs() {
  const preflight = readFileSync(join(repoRoot, 'scripts/oss-preflight.sh'), 'utf8');
  const scripts = new Set(
    [...preflight.matchAll(/\bnode\s+(?:--test\s+)?(scripts\/[A-Za-z0-9_.-]+\.mjs)\b/g)].map((m) => m[1]),
  );
  for (const script of [...scripts]) {
    if (script.endsWith('.test.mjs')) scripts.add(script.replace(/\.test\.mjs$/, '.mjs'));
  }
  return [...scripts, 'sdn-js/package.json', 'sdn-js/package-lock.json'];
}

test('the fixture repo carries every script the preflight runs', () => {
  const inputs = preflightInputs();
  for (const required of [
    'scripts/check-no-app-specific-go.mjs',
    'scripts/purge-legacy-supplemental-omm-state.test.mjs',
    'scripts/purge-legacy-supplemental-omm-state.mjs',
    'scripts/check-sdn-js-dependency-layering.mjs',
  ]) {
    assert.ok(inputs.includes(required), `fixture would miss ${required}`);
  }
  for (const input of inputs) {
    assert.ok(existsSync(join(repoRoot, input)), `preflight names ${input}, which does not exist`);
  }
});

function createTempRepo() {
  const repo = mkdtempSync(join(tmpdir(), 'sdn-oss-preflight-'));
  mkdirSync(join(repo, 'scripts'), { recursive: true });
  copyFileSync(join(repoRoot, 'scripts/oss-preflight.sh'), join(repo, 'scripts/oss-preflight.sh'));
  chmodSync(join(repo, 'scripts/oss-preflight.sh'), 0o755);
  for (const input of preflightInputs()) {
    mkdirSync(dirname(join(repo, input)), { recursive: true });
    copyFileSync(join(repoRoot, input), join(repo, input));
  }
  git(repo, ['init']);
  return repo;
}

function writeTrackedFile(repo, relativePath, contents) {
  const absolutePath = join(repo, relativePath);
  mkdirSync(dirname(absolutePath), { recursive: true });
  writeFileSync(absolutePath, contents);
}

function runPreflight(repo) {
  return spawnSync('./scripts/oss-preflight.sh', {
    cwd: repo,
    encoding: 'utf8',
  });
}

function git(repo, args) {
  const result = spawnSync('git', args, {
    cwd: repo,
    encoding: 'utf8',
  });
  assert.equal(result.status, 0, result.stdout + result.stderr);
}
