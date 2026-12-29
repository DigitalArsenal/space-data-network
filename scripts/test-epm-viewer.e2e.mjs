#!/usr/bin/env node
/**
 * Headless Chromium E2E test for https://spacedatanetwork.org/epm/ (stack #4455).
 *
 * Verifies:
 *   1. Empty state lookup & zero external-origin bytes.
 *   2. Cleartext $EPM with photo, contact fields, keys, previous CID link,
 *      XSS safety, SHA-256 CID verification, QR rendering, vCard 3.0 download
 *      (zero X- props, zero key bytes, epmcid alias, folded lines <= 75),
 *      and canonical .epm download.
 *   3. Encrypted #EPM record handling (public identity + keys + sealed banner).
 *   4. Fail-closed SHA-256 tamper rejection on mismatched gateway bytes.
 *   5. Local .epm file upload (offline decode + canonical CID computation).
 *   6. Desktop (1440x900 dark & light) and mobile (375x812) layout with zero
 *      horizontal overflow, zero page errors, and zero console errors.
 */
import assert from 'node:assert/strict';
import crypto from 'node:crypto';
import fs from 'node:fs';
import http from 'node:http';
import os from 'node:os';
import path from 'node:path';
import { createRequire } from 'node:module';
import { fileURLToPath } from 'node:url';

const HERE = path.dirname(fileURLToPath(import.meta.url));
const REPO = path.resolve(HERE, '..');
const DOCS = path.join(REPO, 'docs');
const STACK = process.env.GAUNTLET_STACK_ROOT || '/Users/tj/software/spacedatanetwork-stack';
const SHOTS_DIR = process.env.EPM_VIEWER_SHOTS_DIR
  ? path.resolve(process.env.EPM_VIEWER_SHOTS_DIR)
  : path.join(os.tmpdir(), 'epm-viewer-e2e-shots');
fs.mkdirSync(SHOTS_DIR, { recursive: true });

const requireDeps = createRequire(
  fs.existsSync(path.join(REPO, 'sdn-js/package.json'))
    ? path.join(REPO, 'sdn-js/package.json')
    : path.join(STACK, 'repos/main-packages/space-data-network/sdn-js/package.json'),
);
const flatbuffers = requireDeps('flatbuffers');
const { EPM, EPMT } = requireDeps('spacedatastandards.org/lib/js/EPM/EPM.js');
const { AddressT } = requireDeps('spacedatastandards.org/lib/js/EPM/Address.js');
const { CryptoKeyT } = requireDeps('spacedatastandards.org/lib/js/EPM/CryptoKey.js');
const { EntityType } = requireDeps('spacedatastandards.org/lib/js/EPM/EntityType.js');
const { KeyType } = requireDeps('spacedatastandards.org/lib/js/EPM/KeyType.js');
const { epmKeyRole } = requireDeps('spacedatastandards.org/lib/js/EPM/epmKeyRole.js');
const { chromium } = requireDeps('playwright');

const BASE32 = 'abcdefghijklmnopqrstuvwxyz234567';
function base32Lower(bytes) {
  let bits = 0;
  let value = 0;
  let out = '';
  for (const b of bytes) {
    value = (value << 8) | b;
    bits += 8;
    while (bits >= 5) {
      bits -= 5;
      out += BASE32[(value >>> bits) & 31];
    }
  }
  if (bits > 0) out += BASE32[(value << (5 - bits)) & 31];
  return out;
}

function cidv1RawSha256(bytes) {
  const hash = crypto.createHash('sha256').update(bytes).digest();
  const raw = new Uint8Array(4 + hash.length);
  raw[0] = 0x01;
  raw[1] = 0x55;
  raw[2] = 0x12;
  raw[3] = 0x20;
  raw.set(hash, 4);
  return `b${base32Lower(raw)}`;
}

// 1x1 PNG pixel as valid RFC 2397 inline PHOTO data URI
const TINY_PNG_B64 =
  'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==';
const TINY_PNG_URI = `data:image/png;base64,${TINY_PNG_B64}`;
const SIGNING_KEY_HEX = 'a1'.repeat(32);
const ENCRYPTION_KEY_HEX = 'b2'.repeat(32);
const PEER_ID = '16Uiu2HAmNpWvv4aG4U67cex3LfUJpdrXKXbvcxn6Gm33RPM3MTCf';

function buildFixtureClearEpm(prevCid = null) {
  const epm = new EPMT();
  epm.DN = 'Avery Quinn';
  epm.GIVEN_NAME = 'Avery';
  epm.FAMILY_NAME = 'Quinn';
  epm.LEGAL_NAME = 'Orbital Ops Lab';
  epm.JOB_TITLE = 'Flight Dynamics Lead';
  epm.OCCUPATION = '<img src=x onerror="window.__xss=1">Astrodynamics';
  epm.EMAIL = 'avery@example.org';
  epm.TELEPHONE = '+1 555 0142';
  epm.WEBSITE = 'https://orbital.example.org/avery';
  epm.ALTERNATE_NAMES = ['AQ', 'A. Quinn'];
  epm.ADDRESS = new AddressT('US', 'CO', 'Colorado Springs', '80903', '100 Orbit Way', null);
  epm.PHOTO = TINY_PNG_URI;
  epm.ENTITY_TYPE = EntityType.User;
  epm.KEYS = [
    new CryptoKeyT(SIGNING_KEY_HEX, null, null, null, null, 'ml-dsa-65', KeyType.Signing, null, 'ml-dsa-65', null, epmKeyRole.IDENTITY_SIGNING),
    new CryptoKeyT(ENCRYPTION_KEY_HEX, null, null, null, null, 'x25519-ml-kem-768', KeyType.Encryption, null, 'x25519-ml-kem-768', null, epmKeyRole.ENCRYPTION),
  ];
  epm.MULTIFORMAT_ADDRESS = [`/ipns/${PEER_ID}`];
  epm.SIGNATURE = 'cd'.repeat(64);
  epm.SIGNATURE_ALGORITHM = 'ml-dsa-65';
  epm.SIGNATURE_TIMESTAMP = 1798200000n;
  epm.REVISION_SEQ = prevCid ? 2n : 1n;
  epm.PREVIOUS_EPM_CID = prevCid;
  epm.TRANSPORT_BINDING_SIGNATURE = [1, 2, 3, 4];

  const builder = new flatbuffers.Builder(4096);
  EPM.finishSizePrefixedEPMBuffer(builder, epm.pack(builder));
  return Buffer.from(builder.asUint8Array());
}

function buildFixtureSealedEpm() {
  const epm = new EPMT();
  epm.ENTITY_TYPE = EntityType.User;
  epm.KEYS = [
    new CryptoKeyT(SIGNING_KEY_HEX, null, null, null, null, 'ml-dsa-65', KeyType.Signing, null, 'ml-dsa-65', null, epmKeyRole.IDENTITY_SIGNING),
    new CryptoKeyT(ENCRYPTION_KEY_HEX, null, null, null, null, 'x25519-ml-kem-768', KeyType.Encryption, null, 'x25519-ml-kem-768', null, epmKeyRole.ENCRYPTION),
  ];
  epm.MULTIFORMAT_ADDRESS = [`/ipns/${PEER_ID}`];
  epm.SIGNATURE_ALGORITHM = 'ml-dsa-65';
  epm.SIGNATURE_TIMESTAMP = 1798200100n;
  epm.REVISION_SEQ = 3n;

  const builder = new flatbuffers.Builder(2048);
  builder.finish(epm.pack(builder), '#EPM');
  return Buffer.from(builder.asUint8Array());
}

const prevBytes = buildFixtureClearEpm(null);
const prevCid = cidv1RawSha256(prevBytes);
const clearBytes = buildFixtureClearEpm(prevCid);
const clearCid = cidv1RawSha256(clearBytes);
const sealedBytes = buildFixtureSealedEpm();
const sealedCid = cidv1RawSha256(sealedBytes);
const tamperedBytes = Buffer.from(clearBytes);
tamperedBytes[tamperedBytes.length - 1] ^= 0xff;
const tamperedRequestCid = cidv1RawSha256(Buffer.from('different-seed-for-tamper-test'));

const TYPES = {
  '.html': 'text/html; charset=utf-8',
  '.css': 'text/css; charset=utf-8',
  '.js': 'text/javascript; charset=utf-8',
  '.mjs': 'text/javascript; charset=utf-8',
  '.svg': 'image/svg+xml',
  '.png': 'image/png',
  '.jpg': 'image/jpeg',
  '.webp': 'image/webp',
  '.json': 'application/json',
};

const docsServer = http.createServer((req, res) => {
  const clean = decodeURIComponent((req.url || '/').split('?')[0].split('#')[0]);
  let full = path.resolve(DOCS, `.${clean}`);
  if (fs.existsSync(full) && fs.statSync(full).isDirectory()) {
    full = path.join(full, 'index.html');
  }
  if (!full.startsWith(DOCS) || !fs.existsSync(full) || !fs.statSync(full).isFile()) {
    res.writeHead(404);
    res.end('not found');
    return;
  }
  res.writeHead(200, { 'content-type': TYPES[path.extname(full)] || 'application/octet-stream' });
  fs.createReadStream(full).pipe(res);
});
await new Promise((resolve) => docsServer.listen(0, '127.0.0.1', resolve));
const docsOrigin = `http://127.0.0.1:${docsServer.address().port}`;

function findHeadlessShell() {
  const cache = process.env.PLAYWRIGHT_BROWSERS_PATH || path.join(os.homedir(), 'Library', 'Caches', 'ms-playwright');
  if (fs.existsSync(cache)) {
    const dirs = fs.readdirSync(cache).filter((d) => /^chromium_headless_shell-\d+$/.test(d))
      .sort((a, b) => Number(b.split('-')[1]) - Number(a.split('-')[1]));
    for (const d of dirs) {
      for (const sub of fs.readdirSync(path.join(cache, d))) {
        const bin = path.join(cache, d, sub, 'chrome-headless-shell');
        if (sub.startsWith('chrome-headless-shell') && fs.existsSync(bin)) return bin;
      }
    }
  }
  return undefined;
}

const executablePath = findHeadlessShell();
const browser = await chromium.launch({ headless: true, ...(executablePath ? { executablePath } : {}) });

try {
  const context = await browser.newContext({
    viewport: { width: 1440, height: 900 },
    acceptDownloads: true,
  });
  await context.grantPermissions(['clipboard-read', 'clipboard-write'], { origin: docsOrigin });
  const page = await context.newPage();

  const pageErrors = [];
  const consoleErrors = [];
  const externalRequests = [];
  page.on('pageerror', (err) => pageErrors.push(String(err)));
  page.on('console', (msg) => {
    if (msg.type() === 'error') consoleErrors.push(msg.text());
  });
  page.on('request', (req) => {
    const url = req.url();
    if (url.startsWith('http://') || url.startsWith('https://')) {
      if (
        !url.startsWith(docsOrigin)
        && !url.startsWith('https://sdn.spaceaware.io/ipfs/')
      ) {
        externalRequests.push(url);
      }
    }
  });

  const ipfsRecords = new Map([
    [clearCid, clearBytes],
    [prevCid, prevBytes],
    [sealedCid, sealedBytes],
    [tamperedRequestCid, tamperedBytes],
  ]);

  await page.route('https://sdn.spaceaware.io/ipfs/*', async (route) => {
    const cid = route.request().url().split('/ipfs/')[1];
    const body = ipfsRecords.get(cid);
    if (!body) {
      await route.fulfill({ status: 404, headers: { 'access-control-allow-origin': '*' }, body: 'not found' });
      return;
    }
    await route.fulfill({
      status: 200,
      headers: {
        'content-type': 'application/octet-stream',
        'access-control-allow-origin': '*',
      },
      body,
    });
  });

  // 1. Empty state
  await page.goto(`${docsOrigin}/epm/`, { waitUntil: 'domcontentloaded' });
  await page.locator('[data-testid="epm-empty-state"]').waitFor({ timeout: 10000 });
  assert.equal(externalRequests.length, 0, `unexpected external requests on empty state: ${externalRequests.join(', ')}`);

  // 2. Cleartext $EPM via hash fragment
  await page.goto(`${docsOrigin}/epm/#${clearCid}`, { waitUntil: 'domcontentloaded' });
  await page.locator('[data-testid="epm-profile-card"]').waitFor({ timeout: 10000 });
  await page.locator('[data-testid="epm-qr-img"]').waitFor({ timeout: 10000 });

  assert.equal(await page.locator('[data-testid="epm-display-name"]').textContent(), 'Avery Quinn');
  assert.equal(await page.locator('[data-testid="epm-verified-badge"]').textContent(), 'SHA-256 CID Verified');
  assert.equal(await page.locator('[data-testid="epm-email"]').textContent(), 'avery@example.org');
  assert.equal(await page.locator('[data-testid="epm-telephone"]').textContent(), '+1 555 0142');
  assert.equal(await page.locator('[data-testid="epm-website"]').getAttribute('href'), 'https://orbital.example.org/avery');
  assert.equal(await page.locator('[data-testid="epm-cid"]').textContent(), clearCid);
  assert.equal(
    await page.locator('[data-testid="epm-raw-ipfs-link"]').getAttribute('href'),
    `https://sdn.spaceaware.io/ipfs/${clearCid}`,
  );
  assert.equal(await page.locator('[data-testid="epm-key-row"]').count(), 2);

  // Verify strict XSS safety: script tag rendered as literal text, never executed
  assert.equal(await page.evaluate(() => window.__xss), undefined, 'XSS payload must never execute');
  const bodyText = await page.locator('[data-testid="epm-profile-card"]').textContent();
  assert.ok(bodyText.includes('<img src=x onerror="window.__xss=1">Astrodynamics'), 'untrusted markup must render as literal text');

  // Verify photo rendered
  const photoDims = await page.locator('[data-testid="epm-photo"]').evaluate((img) => ({
    complete: img.complete,
    w: img.naturalWidth,
    h: img.naturalHeight,
  }));
  assert.ok(photoDims.complete && photoDims.w === 1 && photoDims.h === 1, 'inline PHOTO data URI must render');

  // Verify Copy Link copies canonical spacedatanetwork.org/epm/#<cid>
  await page.locator('[data-testid="epm-copy-link"]').click();
  assert.equal(
    await page.evaluate(() => navigator.clipboard.readText()),
    `https://spacedatanetwork.org/epm/#${clearCid}`,
    'Copy link must copy canonical https://spacedatanetwork.org/epm/#<cid>',
  );

  // Verify Save vCard (.vcf) download
  const [vcfDownload] = await Promise.all([
    page.waitForEvent('download', { timeout: 10000 }),
    page.locator('[data-testid="epm-download-vcf"]').click(),
  ]);
  const vcfPath = path.join(SHOTS_DIR, vcfDownload.suggestedFilename());
  await vcfDownload.saveAs(vcfPath);
  const vcf = fs.readFileSync(vcfPath, 'utf8');
  const unfolded = vcf.replace(/\r\n /g, '');
  assert.match(vcf, /^BEGIN:VCARD\r\nVERSION:3\.0\r\n/, '.vcf must start with vCard 3.0 header');
  assert.match(vcf, /END:VCARD\r\n$/, '.vcf must end with END:VCARD');
  assert.ok(unfolded.includes('FN:Avery Quinn'), '.vcf must include FN');
  assert.ok(unfolded.includes('ORG:Orbital Ops Lab'), '.vcf must include ORG');
  assert.ok(unfolded.includes('EMAIL;TYPE=INTERNET:avery@example.org'), '.vcf must include EMAIL');
  assert.ok(unfolded.includes(`EMAIL;TYPE=INTERNET:${clearCid}@epmcid.spacedatanetwork.org`), '.vcf must include epmcid alias');
  assert.ok(unfolded.includes(`PHOTO;ENCODING=b;TYPE=PNG:${TINY_PNG_B64}`), '.vcf must include PHOTO');
  assert.equal(/^X-/m.test(unfolded), false, '.vcf must contain zero X- properties');
  assert.equal(unfolded.includes(SIGNING_KEY_HEX), false, '.vcf must contain zero key bytes');
  assert.equal(unfolded.includes(ENCRYPTION_KEY_HEX), false, '.vcf must contain zero encryption key bytes');
  assert.ok(vcf.split('\r\n').every((line) => line.length <= 75), 'every vCard line must fold to <= 75 octets');

  // Verify Download EPM (.epm) download matches canonical bytes verbatim
  const [epmDownload] = await Promise.all([
    page.waitForEvent('download', { timeout: 10000 }),
    page.locator('[data-testid="epm-download-epm"]').click(),
  ]);
  const epmPath = path.join(SHOTS_DIR, epmDownload.suggestedFilename());
  await epmDownload.saveAs(epmPath);
  assert.deepEqual(fs.readFileSync(epmPath), clearBytes, '.epm download must match canonical FlatBuffer bytes verbatim');

  // Desktop dark screenshot + header clearance & overflow check
  const deskMetrics = await page.evaluate(() => {
    const header = document.querySelector('.sdn-header');
    const toolbar = document.querySelector('.epmv-toolbar');
    return {
      overflow: document.documentElement.scrollWidth > window.innerWidth + 1,
      headerBottom: header ? header.getBoundingClientRect().bottom : 0,
      toolbarTop: toolbar ? toolbar.getBoundingClientRect().top : 0,
    };
  });
  assert.equal(deskMetrics.overflow, false, 'desktop 1440px must not overflow horizontally');
  assert.ok(
    deskMetrics.toolbarTop >= deskMetrics.headerBottom + 12,
    `toolbar must clear fixed header (${deskMetrics.toolbarTop} < ${deskMetrics.headerBottom + 12})`,
  );
  await page.screenshot({ path: path.join(SHOTS_DIR, 'epm-clear-dark-1440.png') });

  // Light theme screenshot
  await page.evaluate(() => document.documentElement.setAttribute('data-theme', 'light'));
  await page.waitForTimeout(100);
  await page.screenshot({ path: path.join(SHOTS_DIR, 'epm-clear-light-1440.png') });
  await page.evaluate(() => document.documentElement.removeAttribute('data-theme'));

  // Mobile 375px layout check + screenshot
  await page.setViewportSize({ width: 375, height: 812 });
  await page.waitForTimeout(150);
  const mobileOverflow = await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth + 1);
  assert.equal(mobileOverflow, false, 'mobile 375px must not overflow horizontally');
  await page.screenshot({ path: path.join(SHOTS_DIR, 'epm-clear-dark-375.png') });
  await page.setViewportSize({ width: 1440, height: 900 });

  // Click Previous Revision link -> navigates via hashchange
  await page.locator('[data-testid="epm-prev-cid-link"]').click();
  await page.waitForFunction(
    (expected) => document.querySelector('[data-testid="epm-cid"]')?.textContent === expected,
    prevCid,
    { timeout: 10000 },
  );

  // 3. Encrypted #EPM record
  await page.goto(`${docsOrigin}/epm/#${sealedCid}`, { waitUntil: 'domcontentloaded' });
  await page.locator('[data-testid="epm-encrypted-banner"]').waitFor({ timeout: 10000 });
  assert.equal(await page.locator('[data-testid="epm-format-badge"]').textContent(), '#EPM Sealed');
  assert.equal(await page.locator('[data-testid="epm-download-vcf"]').count(), 0, 'encrypted #EPM must not offer vCard export');
  assert.equal(await page.locator('[data-testid="epm-qr-img"]').count(), 0, 'encrypted #EPM must not render contact QR');
  assert.equal(await page.locator('[data-testid="epm-download-epm"]').count(), 1, 'encrypted #EPM must offer .epm download');
  assert.equal(await page.locator('[data-testid="epm-key-row"]').count(), 2, 'encrypted #EPM must still display public keys');
  await page.screenshot({ path: path.join(SHOTS_DIR, 'epm-sealed-dark-1440.png'), fullPage: true });

  // 4. Tampered gateway bytes -> fail-closed integrity rejection
  await page.goto(`${docsOrigin}/epm/#${tamperedRequestCid}`, { waitUntil: 'domcontentloaded' });
  await page.locator('[data-testid="epm-integrity-error"]').waitFor({ timeout: 10000 });
  assert.equal(await page.locator('[data-testid="epm-profile-card"]').count(), 0, 'tampered bytes must never render a profile card');

  // 5. Local .epm file upload
  await page.goto(`${docsOrigin}/epm/`, { waitUntil: 'domcontentloaded' });
  await page.locator('[data-testid="epm-empty-state"]').waitFor({ timeout: 10000 });
  await page.locator('#epm-file-input').setInputFiles(epmPath);
  await page.locator('[data-testid="epm-profile-card"]').waitFor({ timeout: 10000 });
  assert.equal(await page.locator('[data-testid="epm-verified-badge"]').textContent(), 'SHA-256 CID Computed');
  assert.equal(await page.locator('[data-testid="epm-cid"]').textContent(), clearCid);

  assert.equal(externalRequests.length, 0, `unexpected external requests: ${externalRequests.join(', ')}`);
  assert.equal(pageErrors.length, 0, `page errors: ${pageErrors.join('; ')}`);
  assert.equal(consoleErrors.length, 0, `console errors: ${consoleErrors.join('; ')}`);

  console.log(`PASS epm-viewer E2E (clear $EPM, sealed #EPM, tamper rejection, local file, desktop+mobile, dark+light; shots in ${SHOTS_DIR})`);
} finally {
  await browser.close();
  docsServer.close();
}
