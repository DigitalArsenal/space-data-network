#!/usr/bin/env node
// Merges one new release into the live feed index of ONE platform/arch lane, the
// way build-sdn-update-feed.js builds an index (buildReleaseIndex), and refuses
// to write it unless every entry the live index has comes out unchanged and the
// count is one higher. A lane with no live index yet (the first release for a
// platform) gets a fresh index of one entry.
//
//   node merge-feed-index.mjs --manifest <new manifest.json> --generated-at <time> \
//     --out <index.json> [--live <live index.json>] [--base-url <feed base>] [--local-feed <dir>]
//
// The live manifests are fetched from the URLs the live index names; --local-feed
// reads them from <dir>/<path under the feed base> instead, for a rehearsal.
// A multi-platform roll runs this once per lane (prepare-update-roll.mjs writes
// the calls into the sign script).
import { readFile, writeFile } from 'node:fs/promises';
import { createRequire } from 'node:module';
import { join, dirname } from 'node:path';
import { fileURLToPath } from 'node:url';

const require = createRequire(import.meta.url);
const { buildReleaseIndex } = require('./sdn-updater/release-feed.js');

export async function mergeFeedIndex({ manifestPath, generatedAt, outPath, livePath, baseUrl, localFeed }) {
  const fresh = JSON.parse(await readFile(manifestPath, 'utf8'));
  let manifests = [];
  let live = null;
  if (livePath) {
    live = JSON.parse(await readFile(livePath, 'utf8'));
    baseUrl = baseUrl || live.feed_base_url;
    if (live.updates.some((u) => u.version === fresh.version)) throw new Error(`the live index already lists ${fresh.version}`);
    const top = Math.max(...live.updates.map((u) => u.sequence));
    if (!(fresh.sequence > top)) throw new Error(`sequence ${fresh.sequence} is not above the live index's ${top}`);
    for (const entry of live.updates) {
      let manifest;
      if (localFeed) {
        const base = new URL(baseUrl).pathname.replace(/\/$/, '');
        const rel = new URL(entry.manifest_url).pathname.slice(base.length);
        manifest = JSON.parse(await readFile(join(localFeed, rel), 'utf8'));
      } else {
        const response = await fetch(entry.manifest_url, { signal: AbortSignal.timeout(30000) });
        if (!response.ok) throw new Error(`${entry.manifest_url}: HTTP ${response.status}`);
        manifest = await response.json();
      }
      manifests.push(manifest);
    }
  }
  manifests.push(fresh);
  const index = buildReleaseIndex({ generatedAt, baseUrl, manifests });
  if (live) {
    const byId = new Map(index.updates.map((u) => [u.update_id, u]));
    for (const old of live.updates) {
      const rebuilt = byId.get(old.update_id);
      if (JSON.stringify(rebuilt) !== JSON.stringify(old)) {
        throw new Error(`entry ${old.update_id} differs from the live index when rebuilt:\nlive    ${JSON.stringify(old)}\nrebuilt ${JSON.stringify(rebuilt)}`);
      }
    }
  }
  if (index.updates[0].version !== fresh.version) throw new Error(`the newest entry is ${index.updates[0].version}, not ${fresh.version}`);
  const expected = (live ? live.updates.length : 0) + 1;
  if (index.updates.length !== expected) throw new Error(`expected ${expected} entries, got ${index.updates.length}`);
  await writeFile(outPath, `${JSON.stringify(index, null, 2)}\n`);
  return { entries: index.updates.length, kept: live ? live.updates.length : 0, newest: fresh.version, sequence: fresh.sequence };
}

function parseArgs(argv) {
  const o = {};
  for (let i = 0; i < argv.length; i += 2) {
    if (!argv[i].startsWith('--') || argv[i + 1] === undefined) throw new Error(`invalid argument near ${argv[i]}`);
    o[argv[i].slice(2).replace(/-([a-z])/g, (_, c) => c.toUpperCase())] = argv[i + 1];
  }
  return o;
}

if (process.argv[1] === fileURLToPath(import.meta.url)) {
  const a = parseArgs(process.argv.slice(2));
  for (const need of ['manifest', 'generatedAt', 'out']) if (!a[need]) { console.error('usage: merge-feed-index.mjs --manifest M --generated-at T --out O [--live L] [--base-url U] [--local-feed D]'); process.exit(2); }
  mergeFeedIndex({ manifestPath: a.manifest, generatedAt: a.generatedAt, outPath: a.out, livePath: a.live, baseUrl: a.baseUrl, localFeed: a.localFeed })
    .then((r) => console.log(`wrote ${a.out}: ${r.entries} entries, newest ${r.newest} (sequence ${r.sequence}); the ${r.kept} live entries are unchanged`))
    .catch((e) => { console.error(e.message); process.exit(1); });
}
void dirname;
