#!/usr/bin/env node
/**
 * Headless Chromium E2E test for spacedatanetwork.org Coming Soon downloads &
 * onboarding pages with canonical $EPM contact signup (#1820).
 */
import assert from 'node:assert/strict';
import fs from 'node:fs';
import http from 'node:http';
import path from 'node:path';
import { createRequire } from 'node:module';
import { fileURLToPath } from 'node:url';

const HERE = path.dirname(fileURLToPath(import.meta.url));
const REPO = path.resolve(HERE, '..');
const DOCS = path.join(REPO, 'docs');
const STACK = process.env.GAUNTLET_STACK_ROOT || '/Users/tj/software/spacedatanetwork-stack';

const requireFromUi = createRequire(
  fs.existsSync(path.join(REPO, 'sdn-js/spaceaware-ui/package.json'))
    ? path.join(REPO, 'sdn-js/spaceaware-ui/package.json')
    : fs.existsSync(path.join(STACK, 'repos/main-packages/space-data-network/sdn-js/package.json'))
      ? path.join(STACK, 'repos/main-packages/space-data-network/sdn-js/package.json')
      : path.join(REPO, 'sdn-js/package.json'),
);
const flatbuffers = requireFromUi('flatbuffers');
const { EPM } = requireFromUi('spacedatastandards.org/lib/js/EPM/main.js');
const { chromium } = requireFromUi('playwright');

const TYPES = {
  '.html': 'text/html; charset=utf-8',
  '.css': 'text/css; charset=utf-8',
  '.js': 'text/javascript; charset=utf-8',
  '.mjs': 'text/javascript; charset=utf-8',
  '.svg': 'image/svg+xml',
  '.png': 'image/png',
  '.jpg': 'image/jpeg',
  '.webp': 'image/webp',
  '.mp4': 'video/mp4',
  '.webm': 'video/webm',
  '.json': 'application/json',
};

const server = http.createServer((req, res) => {
  const clean = decodeURIComponent((req.url || '/').split('?')[0].split('#')[0]);
  const rel = clean === '/' ? '/index.html' : clean;
  const full = path.resolve(DOCS, `.${rel}`);
  if (!full.startsWith(DOCS) || !fs.existsSync(full) || !fs.statSync(full).isFile()) {
    res.writeHead(404);
    res.end('not found');
    return;
  }
  res.writeHead(200, { 'content-type': TYPES[path.extname(full)] || 'application/octet-stream' });
  fs.createReadStream(full).pipe(res);
});
await new Promise((r) => server.listen(0, '127.0.0.1', r));
const origin = `http://127.0.0.1:${server.address().port}`;

async function verifyPage(browser, pagePath, expectedSource, email) {
  const context = await browser.newContext({ viewport: { width: 1440, height: 900 } });
  const page = await context.newPage();
  const pageErrors = [];
  const externalRequests = [];
  const capturedPosts = [];

  page.on('pageerror', (err) => pageErrors.push(String(err)));
  page.on('request', (req) => {
    const url = req.url();
    if (url.startsWith('http://') || url.startsWith('https://')) {
      if (!url.startsWith(origin) && url !== 'https://sdn.spaceaware.io/api/v1/collect/signups/ingest') {
        externalRequests.push(url);
      }
    }
  });
  await page.route('https://sdn.spaceaware.io/api/v1/collect/signups/ingest', async (route) => {
    const req = route.request();
    capturedPosts.push({
      method: req.method(),
      contentType: req.headers()['content-type'] || '',
      body: req.postDataBuffer() || Buffer.alloc(0),
    });
    await route.fulfill({ status: 202, headers: { 'access-control-allow-origin': '*' }, body: '' });
  });

  await page.goto(`${origin}/${pagePath}`, { waitUntil: 'domcontentloaded' });
  await page.waitForSelector('form[data-epm-signup]', { timeout: 10000 });
  assert.equal(externalRequests.length, 0, `${pagePath} loaded external bytes: ${externalRequests.join(', ')}`);

  const text = await page.textContent('body');
  assert.match(text, /coming soon/i, `${pagePath} must state Coming Soon`);
  assert.match(text, /sign up for updates/i, `${pagePath} must include Sign up for updates CTA`);
  assert.ok(
    await page.locator('.sdn-header-cta').filter({ hasText: /sign up for updates/i }).count() >= 1,
    `${pagePath} header must have Sign up for updates button`,
  );
  assert.ok(
    await page.locator('img[src="img/spaceaware-preview.webp"]').count() >= 1,
    `${pagePath} must display SpaceAware screenshot`,
  );
  const signupSectionText = await page.locator('.epm-signup-card').innerText();
  for (const jargon of ['$EPM', 'FlatBuffer', 'Peer ID', '16Uiu2HAm']) {
    assert.equal(signupSectionText.includes(jargon), false, `${pagePath} signup card must not show jargon ${jargon}`);
  }
  assert.ok(
    await page.locator('a[href="https://spaceaware.io/#/signup"]').count() >= 1,
    `${pagePath} must link to https://spaceaware.io/#/signup`,
  );

  const form = page.locator('form[data-epm-signup]').first();
  await form.locator('input[name="name"]').fill('Conference Operator');
  await form.locator('input[name="email"]').fill(email);
  await form.locator('input[name="organization"]').fill('Orbital Observatory');
  await form.locator('input[name="role"]').fill('Flight Dynamics Lead');
  await form.locator('textarea[name="notes"]').fill('Testing optical OD workflow');
  await form.locator('button[type="submit"]').click();

  await form.locator('[data-epm-status][data-state="success"]').waitFor({ timeout: 10000 });
  assert.equal(capturedPosts.length, 1, `${pagePath} must POST one $EPM signup`);
  assert.equal(capturedPosts[0].method, 'POST');
  assert.match(capturedPosts[0].contentType, /application\/x-flatbuffers/i);

  const bytes = new Uint8Array(capturedPosts[0].body);
  assert.ok(bytes.length > 32, 'non-empty FlatBuffer payload');
  const bb = new flatbuffers.ByteBuffer(bytes);
  assert.equal(EPM.bufferHasIdentifier(bb), true, 'payload must have $EPM identifier');
  const epm = EPM.getRootAsEPM(bb);
  const unpacked = epm.unpack();
  assert.equal(unpacked.DN, 'Conference Operator');
  assert.equal(unpacked.EMAIL, email);
  assert.equal(unpacked.LEGAL_NAME, 'Orbital Observatory');
  assert.equal(unpacked.JOB_TITLE, 'Flight Dynamics Lead');
  const alts = (unpacked.ALTERNATE_NAMES || []).map(String);
  assert.ok(alts.includes(`source:${expectedSource}`), `missing source:${expectedSource} in ${alts.join(',')}`);
  assert.equal(pageErrors.length, 0, `${pagePath} had page errors: ${pageErrors.join('; ')}`);

  if (pagePath.startsWith('onboarding.html')) {
    await page.evaluate(() => { location.hash = '#security-review'; });
    await page.waitForFunction(() => document.getElementById('security-review')?.open === true, null, { timeout: 5000 });
  }

  await context.close();
}

const browser = await chromium.launch({ headless: true });
try {
  await verifyPage(browser, 'index.html#download', 'spacedatanetwork-download', 'download-check@orbital.example');
  await verifyPage(browser, 'onboarding.html', 'spacedatanetwork-onboarding', 'onboarding-check@orbital.example');
  console.log('PASS coming-soon $EPM signup E2E (docs/index.html#download + docs/onboarding.html)');
} finally {
  await browser.close();
  server.close();
}
