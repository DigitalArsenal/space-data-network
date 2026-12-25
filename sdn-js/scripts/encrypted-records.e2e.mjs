#!/usr/bin/env node
// end_to_end: cmd bash -c 'cd sdn-js && npm run test:encrypted-records'
//
// Encrypted records in a browser's own store (stack #829). A page opens the
// built package's persistent store, holds one $EPM in the clear and two
// encrypted ones for two different readers, and reads them:
//   1. without a key only the public parts of the encrypted ones are there;
//   2. with a reader's key that reader's record reads, filters and sorts as in
//      the clear, and the other one does not;
//   3. the same after the page is closed and the store opened again;
//   4. nothing the store kept on disk holds the encrypted text;
//   5. a changed record does not open, and its signature does not verify.
// Exit 0 = PASS, 1 = FAIL. Needs an installed Chromium.
import { createHash, randomBytes } from 'node:crypto';
import fs from 'node:fs';
import http from 'node:http';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { chromium } from '@playwright/test';
import { Builder } from 'flatbuffers';
import { x25519 } from '@noble/curves/ed25519.js';
import { ml_dsa65 } from '@noble/post-quantum/ml-dsa.js';
import { ml_kem768 } from '@noble/post-quantum/ml-kem.js';
import { EPM } from 'spacedatastandards.org/lib/js/EPM/EPM.js';

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const dist = path.join(root, 'dist');
if (!fs.existsSync(path.join(dist, 'index.mjs'))) throw new Error('Run npm run build:core first');
const schema = fs.readFileSync(path.join(root, 'node_modules/spacedatastandards.org/schema/EPM/main.fbs'), 'utf8');

let failures = 0;
const check = (ok, what, got) => {
  console.log(`${ok ? 'PASS' : 'FAIL'} ${what}${ok ? '' : `: ${JSON.stringify(got)}`}`);
  if (!ok) failures++;
};

const reader = () => {
  const seed = new Uint8Array(randomBytes(96));
  const key = Buffer.concat([x25519.getPublicKey(seed.subarray(0, 32)), ml_kem768.keygen(seed.subarray(32)).publicKey]);
  return { secret: [...seed], publicKey: [...key] };
};
const alice = reader(), bob = reader();
const signer = ml_dsa65.keygen(new Uint8Array(randomBytes(32)));
const profile = (name, email) => {
  const b = new Builder(256), dn = b.createString(name), mail = b.createString(email);
  EPM.startEPM(b);
  EPM.addDn(b, dn);
  EPM.addEmail(b, mail);
  EPM.addRevisionSeq(b, 7n);
  EPM.finishSizePrefixedEPMBuffer(b, EPM.endEPM(b));
  return [...b.asUint8Array()];
};
const records = {
  open: profile('SYNTHETIC-OPEN', 'open@example.org'),
  alice: profile('SYNTHETIC-FOR-ALICE', 'alice@example.org'),
  bob: profile('SYNTHETIC-FOR-BOB', 'bob@example.org'),
};

const types = { '.mjs': 'text/javascript', '.js': 'text/javascript', '.wasm': 'application/wasm', '.json': 'application/json', '.html': 'text/html' };
const server = http.createServer((request, response) => {
  const file = path.join(dist, decodeURIComponent(new URL(request.url, 'http://x').pathname));
  const headers = { 'cross-origin-opener-policy': 'same-origin', 'cross-origin-embedder-policy': 'require-corp', 'cross-origin-resource-policy': 'same-origin' };
  if (request.url === '/') return response.writeHead(200, { ...headers, 'content-type': 'text/html' }).end('<!doctype html><title>store</title>');
  if (!file.startsWith(dist + path.sep) || !fs.existsSync(file) || !fs.statSync(file).isFile()) return response.writeHead(404, headers).end();
  response.writeHead(200, { ...headers, 'content-type': types[path.extname(file)] ?? 'application/octet-stream' });
  fs.createReadStream(file).pipe(response);
});
await new Promise(ready => server.listen(0, '127.0.0.1', ready));
const base = `http://127.0.0.1:${server.address().port}/`;
const profileDir = fs.mkdtempSync(path.join(os.tmpdir(), 'encrypted-records-'));
const open = async work => {
  const context = await chromium.launchPersistentContext(profileDir, { headless: true });
  try {
    const page = await context.newPage();
    page.setDefaultTimeout(120_000);
    await page.exposeFunction('signRecord', message => [...ml_dsa65.sign(new Uint8Array(message), signer.secretKey)]);
    await page.goto(base);
    return await page.evaluate(work.run, { ...work.input, schema });
  } finally { await context.close(); }
};

// In the page: a store with $EPM, and one question put with and without keys.
const helpers = `
  const { createLocalFlatSqlStore, encodeFlatSqlQuery } = await import('/index.mjs');
  const store = await createLocalFlatSqlStore({ persistenceKey: 'encrypted-records',
    schemas: [{ standardId: 'EPM', tableName: 'EPM', fileId: '$EPM', schema: input.schema }] });
  const ask = async (sql, keys) => (await store.query(sql, "EPM", keys ? { readerKeys: keys.map(k => new Uint8Array(k)) } : {})).rows
    .map(row => (Array.isArray(row) ? row : Object.values(row)).map(v => typeof v === 'bigint' ? Number(v) : v));
  const all = 'SELECT DN, EMAIL, REVISION_SEQ FROM EPM_SEALED ORDER BY DN';
  const answers = async () => ({
    held: store.sealedStandards(),
    open: await ask('SELECT DN FROM EPM'),
    none: await ask(all),
    alice: await ask(all, [input.alice]),
    both: await ask(all, [input.alice, input.bob]),
    filter: await ask("SELECT EMAIL FROM EPM_SEALED WHERE DN = 'SYNTHETIC-FOR-ALICE'", [input.alice]),
    filterNone: await ask("SELECT EMAIL FROM EPM_SEALED WHERE DN = 'SYNTHETIC-FOR-ALICE'"),
  });
`;
const page = body => new Function('input', `return (async () => {${helpers}${body}})()`);
const input = { alice: alice.secret, bob: bob.secret, aliceKey: alice.publicKey, bobKey: bob.publicKey, records,
  signerKeyId: [...createHash('sha256').update(signer.publicKey).digest()] };

const expectAnswers = (got, when) => {
  const same = (a, b) => JSON.stringify(a) === JSON.stringify(b);
  const A = ['SYNTHETIC-FOR-ALICE', 'alice@example.org', 7], B = ['SYNTHETIC-FOR-BOB', 'bob@example.org', 7], hidden = [null, null, 7];
  check(same(got.held, ['EPM_SEALED']) && same(got.open, [['SYNTHETIC-OPEN']]), `${when}: encrypted records are a type of their own`, [got.held, got.open]);
  check(same(got.none, [hidden, hidden]), `${when}: without a key only the public parts show`, got.none);
  check(same(got.alice, [hidden, A]), `${when}: a reader's key shows that reader's record`, got.alice);
  check(same(got.both, [A, B]), `${when}: two keys show both`, got.both);
  check(same(got.filter, [['alice@example.org']]) && same(got.filterNone, []), `${when}: a filter works with the key and finds nothing without`, [got.filter, got.filterNone]);
};

try {
  const first = await open({ input, run: page(`
    const seal = (record, key) => store.sealRecord('EPM', new Uint8Array(record), { readers: [new Uint8Array(key)],
      signerKeyId: new Uint8Array(input.signerKeyId), sign: async m => new Uint8Array(await signRecord([...m])) });
    const forAlice = await seal(input.records.alice, input.aliceKey), forBob = await seal(input.records.bob, input.bobKey);
    const stream = new Uint8Array(input.records.open.length + forAlice.length + forBob.length);
    stream.set(input.records.open); stream.set(forAlice, input.records.open.length); stream.set(forBob, input.records.open.length + forAlice.length);
    const receipt = await store.ingestFlatBufferStream('EPM', stream);
    const opened = await store.openRecord('EPM', forAlice, [new Uint8Array(input.alice)]);
    const refused = await store.openRecord('EPM', forAlice, [new Uint8Array(input.bob)]);
    const seen = await store.inspectRecord('EPM', forAlice);
    const changed = forAlice.slice(); changed[changed.length - 3600] ^= 1;
    const tampered = await store.openRecord('EPM', changed, [new Uint8Array(input.alice)]).then(r => r && [...r], e => 'refused');
    const out = await answers();
    await store.close?.();
    return { out, frame: [...forAlice], opened: opened && [...opened], refused, seen: Object.fromEntries(Object.entries(seen).map(([k, v]) => [k, v instanceof Uint8Array ? [...v] : v])), tampered };
  `) });
  const same = (a, b) => Buffer.compare(Buffer.from(a), Buffer.from(b)) === 0;
  check(first.opened && same(first.opened, records.alice), 'the record opens to exactly the bytes that were encrypted', first.opened?.length);
  check(first.refused === null, 'another reader cannot open it', first.refused);
  check(!Buffer.from(first.frame).includes('SYNTHETIC'), 'the encrypted record does not hold the text');
  const { signature, signed } = first.seen;
  check(ml_dsa65.verify(new Uint8Array(signature), new Uint8Array(signed), signer.publicKey), 'its signature verifies under the writer\'s key', Object.keys(first.seen));
  check(first.tampered === null || first.tampered === 'refused', 'a changed record does not open', first.tampered?.length);
  expectAnswers(first.out, 'at once');

  const again = await open({ input, run: page(`const out = await answers(); await store.close?.(); return out;`) });
  expectAnswers(again, 'after the page was closed');

  const hits = { clear: 0, encrypted: 0 };
  for (const entry of fs.readdirSync(profileDir, { recursive: true, withFileTypes: true })) {
    if (!entry.isFile()) continue;
    const bytes = fs.readFileSync(path.join(entry.parentPath, entry.name));
    if (bytes.includes('SYNTHETIC-OPEN')) hits.clear++;
    if (bytes.includes('SYNTHETIC-FOR-') || bytes.includes('alice@example.org')) hits.encrypted++;
  }
  check(hits.clear > 0 && hits.encrypted === 0, 'the encrypted text is nowhere on disk, the open record is', hits);
} catch (error) {
  console.error(error);
  failures++;
} finally {
  server.close();
  fs.rmSync(profileDir, { recursive: true, force: true });
}
console.log(failures ? `FAIL: ${failures}` : 'PASS');
process.exit(failures ? 1 : 0);
