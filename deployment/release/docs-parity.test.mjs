import assert from 'node:assert/strict';
import { existsSync, readFileSync } from 'node:fs';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import test from 'node:test';

const repoRoot = resolve(dirname(fileURLToPath(import.meta.url)), '../..');

function readRepoFile(relativePath) {
  return readFileSync(join(repoRoot, relativePath), 'utf8');
}

function assertContainsAll(relativePath, phrases) {
  const source = readRepoFile(relativePath);
  for (const phrase of phrases) {
    assert.match(
      source,
      new RegExp(phrase.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')),
      `${relativePath} missing ${phrase}`
    );
  }
}

/*
 * Where these claims live now. The suite was written (4e9bb6fa) against
 * README.md, docs/index.html and docs/docs.html; two owner decisions moved
 * the material since, and the suite follows it rather than the old files:
 *
 *  - docs/docs.html is gone. 41339dae (2026-08-28) replaced its 3,400 lines
 *    with three guides the node serves at /docs/ and left a redirect stub;
 *    79a65ab0 (2026-10-04) took the Docs section off the website. The CLI
 *    reference now lives once, in README.md; installation and updates are
 *    docs/INSTALL.md (linked from the onboarding page, served at
 *    spacedatanetwork.org/INSTALL.md); the node-served AGENT-API-GUIDE.md
 *    covers administering updates; docs/sdn-signed-updater.md the manual
 *    stage/apply path.
 *  - The homepage is written for decision makers. 3c644eaa and 0447894d
 *    (owner feedback, 2026-09) dropped "ephemeris" and "broadcasting" from its
 *    cards ("the technical pages keep that detail"), and aa70674e (#1820)
 *    replaced its install one-liners with the downloads-coming-soon signup,
 *    which scripts/test-coming-soon-signup.e2e.mjs covers.
 */
const INSTALL_DOCS = ['README.md', 'docs/INSTALL.md'];
const SITE_PAGES = ['docs/index.html', 'docs/onboarding.html', 'docs/encrypted-ca.html', 'docs/collision-avoidance.html'];
const NODE_GUIDES = ['docs/SERVER-OVERVIEW.md', 'docs/AGENT-API-GUIDE.md', 'docs/OPERATOR-ENROLLMENT.md'];

test('public install docs use spacedatanetwork.org one-liners without GitHub CLI or old Pages URLs', () => {
  for (const relativePath of INSTALL_DOCS) {
    const source = readRepoFile(relativePath);

    assert.match(source, /curl -fsSL https:\/\/spacedatanetwork\.org\/install\.sh \| bash/, `${relativePath} missing the curl one-liner`);
    assert.match(source, /irm https:\/\/spacedatanetwork\.org\/install\.ps1 \| iex/, `${relativePath} missing the PowerShell one-liner`);
  }

  // The one-liners resolve: the site is published from docs/ under this name.
  assert.equal(readRepoFile('docs/CNAME').trim(), 'spacedatanetwork.org');
  for (const installer of ['docs/install.sh', 'docs/install.ps1']) {
    assert.ok(existsSync(join(repoRoot, installer)), `${installer} must exist for the one-liner to resolve`);
  }

  for (const relativePath of [...INSTALL_DOCS, ...SITE_PAGES, ...NODE_GUIDES]) {
    const source = readRepoFile(relativePath);

    // A page may carry no installer (the homepage does not while downloads are
    // coming soon), but any installer it does carry is the spacedatanetwork.org one.
    for (const [, url] of source.matchAll(/curl -fsSL (\S+) \| (?:ba)?sh/g)) {
      assert.equal(url, 'https://spacedatanetwork.org/install.sh', `${relativePath} pipes ${url} to a shell`);
    }
    for (const [, url] of source.matchAll(/irm (\S+) \| iex/g)) {
      assert.equal(url, 'https://spacedatanetwork.org/install.ps1', `${relativePath} pipes ${url} to iex`);
    }
    assert.doesNotMatch(source, /\bgh\b/, `${relativePath} must not require GitHub CLI`);
    assert.doesNotMatch(source, /digitalarsenal\.github\.io\/space-data-network/);
    assert.doesNotMatch(source, /older builds?/i);
  }
});

test('README and full docs describe CLI lifecycle, remove, search, identity, and update parity', () => {
  // README.md is the CLI reference (the guides that replaced docs/docs.html
  // do not repeat it). 9ab3a7c6 (2026-11-17) rewrote its update section from
  // check/stage/apply to the commands a node is updated with today.
  assertContainsAll('README.md', [
    'spacedatanetwork start',
    'spacedatanetwork stop',
    'spacedatanetwork restart',
    'spacedatanetwork service status',
    'spacedatanetwork service install',
    'spacedatanetwork service uninstall',
    'spacedatanetwork remove --dry-run',
    'spacedatanetwork remove --purge-data',
    'spacedatanetwork search providers celestrak --schema OMM',
    'spacedatanetwork search standards OMM --format json',
    'spacedatanetwork search data --schema CAT --provider-id space-data-network-02 --format csv',
    'spacedatanetwork identity wizard',
    'spacedatanetwork identity export --format flatbuffer --output epm.fbs',
    'spacedatanetwork identity export --format qrcode',
    'text, JSON, CSV, FlatBuffer, and QR code',
    'spacedatanetwork update check',
    'spacedatanetwork update install',
    'spacedatanetwork update rollback',
    'sdn.spaceaware.io/updates'
  ]);

  // The install guide and the guide the node serves at /docs/ carry the same
  // update lane and feed.
  for (const relativePath of ['docs/INSTALL.md', 'docs/AGENT-API-GUIDE.md']) {
    assertContainsAll(relativePath, [
      'spacedatanetwork start',
      'spacedatanetwork update check',
      'spacedatanetwork update install',
      'spacedatanetwork update rollback',
      'sdn.spaceaware.io/updates'
    ]);
  }

  // The manual stage/apply path still exists in the CLI and is documented
  // where the signed updater is.
  assertContainsAll('docs/sdn-signed-updater.md', ['`update stage`', '`update apply`']);
});

test('website and docs call out encrypted maneuver ephemeris without broadcasting maneuver intent', () => {
  const readme = readRepoFile('README.md');
  assert.match(readme, /encrypted conjunction assessment/i, 'README.md missing encrypted CA');
  assert.match(readme, /maneuver ephemeris/i, 'README.md missing maneuver ephemeris');
  assert.match(readme, /without broadcasting/i, 'README.md missing non-broadcast language');
  assert.match(readme, /competitors/i, 'README.md missing competitor disclosure language');

  // The homepage says it in plain words (0447894d) and links to the page that
  // explains it.
  const home = readRepoFile('docs/index.html');
  const card = home.match(/<a class="card" href="encrypted-ca\.html">[\s\S]*?<\/a>/);
  assert.ok(card, 'docs/index.html has no card linking to encrypted-ca.html');
  assert.match(card[0], /planned maneuver/i, 'homepage CA card does not name the planned maneuver');
  assert.match(card[0], /without revealing your plans/i, 'homepage CA card does not keep the plans private');
  assert.match(card[0], /competitor/i, 'homepage CA card does not name the competitor');

  // The technical pages keep the detail.
  for (const relativePath of ['docs/encrypted-ca.html', 'docs/collision-avoidance.html']) {
    const source = readRepoFile(relativePath);
    assert.match(source, /encrypted conjunction assessment/i, `${relativePath} missing encrypted CA`);
    assert.match(source, /maneuver/i, `${relativePath} missing maneuvers`);
    assert.match(source, /competitors?/i, `${relativePath} missing competitor disclosure language`);
  }
  assert.match(readRepoFile('docs/encrypted-ca.html'), /planned burn tells competitors/i);
  assert.match(readRepoFile('docs/collision-avoidance.html'), /planned maneuver comes too close, without exchanging orbits/i);
});

test('release pipeline docs describe Desktop artifacts and public live-DHT proof gates', () => {
  assertContainsAll('docs/release-pipeline.md', [
    'space-data-network-desktop-<desktop-version>-mac.dmg',
    'space-data-network-desktop-setup-<desktop-version>-windows-x64.exe',
    'space-data-network-desktop-<desktop-version>-linux-x86_64.AppImage',
    'public IPFS Kademlia DHT',
    '300 seconds',
    'Linux Docker',
    'macOS',
    'Windows',
    'peer discovery',
    'identity exchange',
    'provider search',
    'data search',
    'retrieval/query'
  ]);
});

test('public docs do not use stale release timing or legacy migration framing', () => {
  for (const relativePath of [...INSTALL_DOCS, ...SITE_PAGES]) {
    const source = readRepoFile(relativePath);

    assert.doesNotMatch(source, /old broker/i, `${relativePath} must not mention old broker flows`);
    assert.doesNotMatch(source, /legacy broker/i, `${relativePath} must not mention legacy broker flows`);
    assert.doesNotMatch(source, /legacy .*path/i, `${relativePath} must not frame first-version docs as legacy paths`);
    assert.doesNotMatch(source, /shipping .* by end of/i, `${relativePath} must not contain stale planned-release timing`);
    assert.doesNotMatch(source, /by end of February 2026/i, `${relativePath} must not contain stale February 2026 timing`);
  }
});

test('root package exposes a release parity test command', () => {
  const pkg = JSON.parse(readRepoFile('package.json'));

  assert.equal(pkg.scripts['test:release'], 'node --test deployment/release/*.test.mjs');
});
