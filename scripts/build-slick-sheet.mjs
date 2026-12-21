#!/usr/bin/env node
// Prints each SpaceEdge slick sheet to the PDF beside it, two US Letter pages, and draws its cover for the marketing page.
// Run it after any change to a page or its graphics, and commit both.
//
//   node scripts/build-slick-sheet.mjs --stack-root <stack>
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const at = process.argv.indexOf('--stack-root');
const stack = at < 0 ? process.env.GAUNTLET_STACK_ROOT : process.argv[at + 1];
if (!stack) throw new Error('Pass --stack-root pointing to the stack browser harness');
const { withHeadlessShell, openTab } = await import(pathToFileURL(path.join(path.resolve(stack), 'graph/e2e/headless.mjs')));
const sheets = [['spaceedge-slick-sheet.html', 'contractors'], ['slick-sheet/software-partners.html', 'partners'],
  ['slick-sheet/modeling-simulation.html', 'modeling'], ['slick-sheet/starcom-modeling-simulation.html', 'starcom'],
  ['slick-sheet/security-resilience.html', 'security-resilience']];

for (const [file, name] of sheets) {
  const page = path.join(root, 'docs/marketing', file);
  await withHeadlessShell(async (browser) => {
    const { cdp, close } = await openTab(browser);
    try {
      await cdp.send('Page.enable');
      await cdp.send('Emulation.setDeviceMetricsOverride', { width: 1200, height: 1200, deviceScaleFactor: 1, mobile: false });
      const loaded = new Promise((resolve) => cdp.on((method) => { if (method === 'Page.loadEventFired') resolve(); }));
      await cdp.send('Page.navigate', { url: pathToFileURL(page).href });
      await loaded;
      await cdp.send('Runtime.evaluate', { expression: 'document.fonts.ready.then(() => Promise.all(Array.from(document.images, (i) => i.decode()))).then(() => true)', awaitPromise: true });
      const { result } = await cdp.send('Runtime.evaluate', { expression: '(({ x, y, width, height }) => ({ x, y, width, height }))(document.querySelector(".ss-sheet").getBoundingClientRect())', returnByValue: true });
      const cover = await cdp.send('Page.captureScreenshot', { format: 'webp', quality: 85, clip: { ...result.value, scale: 1 } });
      fs.writeFileSync(path.join(root, `docs/marketing/slick-sheet/cover-${name}.webp`), Buffer.from(cover.data, 'base64'));
      const { data } = await cdp.send('Page.printToPDF', { printBackground: true, preferCSSPageSize: true });
      fs.writeFileSync(page.replace(/\.html$/, '.pdf'), Buffer.from(data, 'base64'));
    } finally { await close(); }
  });
  console.log('wrote ' + path.relative(root, page).replace(/\.html$/, '.pdf'));
}
