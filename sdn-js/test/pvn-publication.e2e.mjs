// Real signed, two-generation publication and relay with manufactured inputs.
// Run from the SDN checkout with SDN_STACK_ROOT pointing to a checked-out
// stack whose deployment/catalog-publisher dependencies have been attached.
import assert from 'node:assert/strict';
import { execFileSync, spawnSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { mkdirSync, mkdtempSync, readFileSync, rmdirSync, unlinkSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { setTimeout as delay } from 'node:timers/promises';
import { join, resolve } from 'node:path';
import { Builder, ByteBuffer } from 'flatbuffers';
import { createCidV1Raw } from 'space-data-module-sdk/transport';
import { CATT, CATProductT, catalogProductKind } from 'spacedatastandards.org/lib/js/CAT/main.js';
import { OMM, OMMT } from 'spacedatastandards.org/lib/js/OMM/main.js';
import { OCM, OCMT, MetadataT, OCMMeanElementsT, meanElementSource } from 'spacedatastandards.org/lib/js/OCM/main.js';
import { PVNT, PVNSourceReceiptT, pvnLicenseClass, pvnSourceKind } from 'spacedatastandards.org/lib/js/PVN/main.js';

const checkout = resolve(import.meta.dirname, '../..');
const stack = process.env.SDN_STACK_ROOT ?? process.env.GAUNTLET_STACK_ROOT;
assert.ok(stack, 'Set SDN_STACK_ROOT to the stack with the catalog publisher');
const publisher = resolve(stack, 'deployment/catalog-publisher');
const digest = value => createHash('sha256').update(value).digest('hex');
const iso = time => new Date(time).toISOString();
const products = [
  ['SGP4', catalogProductKind.Sgp4Elements],
  ['SGP4XP', catalogProductKind.Sgp4XpElements],
  ['AP', catalogProductKind.ApElements],
];

function frame(code, row) {
  const builder = new Builder(512);
  builder.finishSizePrefixed(row.pack(builder), '$' + code);
  return Buffer.from(builder.asUint8Array());
}

function receipt(revision, time, label) {
  const bytes = Buffer.from('capture-' + label + '-' + revision);
  return new PVNSourceReceiptT(iso(time), digest(bytes), BigInt(bytes.length),
    'https://example.invalid/capture/' + label, 'revision-' + revision);
}

function provenance(multiple, revision, issue) {
  const early = receipt(revision, issue - 3000, 'a');
  const late = receipt(revision, issue - 1000, 'second');
  const evidence = multiple
    ? { RETRIEVED_AT: late.RETRIEVED_AT, SOURCE_RECEIPTS: [early, late] }
    : early;
  return Object.assign(new PVNT(), {
    SOURCE_ID: multiple ? 'synthetic-series' : 'synthetic-single',
    SOURCE_KIND: pvnSourceKind.Ephemeris, PROVIDER_ID: 'synthetic-provider',
    PRODUCER: 'synthetic-issuer', PRODUCER_SHA256: digest('synthetic-issuer'),
    ORIGINATOR: 'Synthetic originator', LINEAGE: 'synthetic-lineage',
    LICENSE_CLASS: pvnLicenseClass.Reproducible, LICENSE_ID: 'test-data',
  }, evidence);
}

async function fixture(root, revision, issue) {
  const records = new Map(products.map(([name]) => [name, []]));
  const grants = [], index = [];
  for (const [id, multiple] of [[901001, false], [901002, true]]) {
    const pvn = provenance(multiple, revision, issue);
    grants.push(frame('PVN', pvn));
    const refs = [];
    for (const [name, kind] of products) {
      const fields = { EPOCH: iso(issue), MEAN_ELEMENT_THEORY: meanElementSource[name],
        MEAN_MOTION: 14.3, ECCENTRICITY: 0.002, INCLINATION: 67 };
      const wire = name === 'SGP4'
        ? frame('OMM', Object.assign(new OMMT(), fields, { NORAD_CAT_ID: id, PROVENANCE: pvn }))
        : frame('OCM', Object.assign(new OCMT(), {
            METADATA: Object.assign(new MetadataT(), { NORAD_CAT_ID: id }),
            MEAN_ELEMENTS: Object.assign(new OCMMeanElementsT(), fields), PROVENANCE: pvn,
          }));
      const cid = await createCidV1Raw(wire);
      refs.push(Object.assign(new CATProductT(), {
        KIND: kind, RECORD_CID: cid, SOURCE_ID: pvn.SOURCE_ID, EPOCH: fields.EPOCH,
      }));
      records.get(name).push({ id, wire, cid, pvn });
    }
    index.push(frame('CAT', Object.assign(new CATT(), {
      NORAD_CAT_ID: id, PRODUCTS_AS_OF: iso(issue), PRODUCTS: refs,
    })));
  }
  const save = (filename, bytes) => {
    const pathname = join(root, filename);
    writeFileSync(pathname, bytes);
    return pathname;
  };
  const streams = {};
  for (const [name, rows] of records) {
    streams[name] = Buffer.concat(rows.map(row => row.wire));
    save(name + '.stream', streams[name]);
  }
  const registry = Buffer.concat(grants);
  return { records, inputs: {
    sources: save('fixture.pvn', registry), 'sources-sha256': digest(registry),
    omm: save('fixture.omm', streams.SGP4),
    ocm: save('fixture.ocm', Buffer.concat([streams.SGP4XP, streams.AP])),
    index: save('fixture.cat', Buffer.concat(index)), 'as-of': iso(issue), 'fresh-since': iso(issue - 60000),
  } };
}

async function readBack(root, revision, api, name, rows) {
  // The gateway can retain its previous in-process selection for 30 seconds.
  // Only the exact previous ETag can delay readback. Fail on any wrong body.
  const file = join(root, name + '.etag');
  const previous = revision === '1' ? readFileSync(file, 'utf8') : null;
  const signal = AbortSignal.timeout(60000);
  let res;
  for (;;) {
    res = await fetch(api + '/api/v1/data/catalog/current?theory=' + name, {
      redirect: 'error', signal, headers: previous ? { 'If-None-Match': previous } : {},
    });
    if (res.status !== 304) break;
    assert.ok(previous);
    assert.equal(res.headers.get('etag'), previous);
    await delay(1000, undefined, { signal });
  }
  assert.equal(res.status, 200);
  const etag = res.headers.get('etag');
  assert.match(etag, /^"[0-9a-f]{64}"$/);
  assert.notEqual(etag, previous);
  if (!previous) writeFileSync(file, etag, { flag: 'wx' });
  const bytes = Buffer.from(await res.arrayBuffer());
  let at = 0;
  for (const { id, wire, cid, pvn } of rows) {
    const next = at + 4 + bytes.readUInt32LE(at);
    const published = bytes.subarray(at, next);
    assert.deepEqual(published, wire);
    assert.equal(await createCidV1Raw(published), cid);
    const buf = new ByteBuffer(published);
    const msg = name === 'SGP4' ? OMM.getSizePrefixedRootAsOMM(buf) : OCM.getSizePrefixedRootAsOCM(buf);
    assert.equal((name === 'SGP4' ? msg : msg.METADATA()).NORAD_CAT_ID(), id);
    assert.equal((name === 'SGP4' ? msg : msg.MEAN_ELEMENTS()).MEAN_ELEMENT_THEORY(), meanElementSource[name]);
    // Includes all scalar fields, nulls, uint64 byte counts and receipt order.
    // OMM, OCM and PVN each generate their own class for the same fields.
    assert.deepEqual(structuredClone(msg.PROVENANCE().unpack()), structuredClone(pvn));
    at = next;
  }
  assert.equal(at, bytes.length);
}

async function issue(root, revision, provider, source, publish, api, signer) {
  for (const url of [publish, api]) assert.match(url, /^http:\/\/127\.0\.0\.1:\d+$/);
  assert.ok(['0', '1'].includes(revision));
  const ledger = join(root, 'ledger');
  const start = join(root, 'start.ms');
  if (revision === '0') {
    mkdirSync(ledger);
    writeFileSync(start, String(Date.now() - 10000));
  }
  const time = Number(readFileSync(start)) + Number(revision) * 1000;
  const { records, inputs } = await fixture(root, revision, time);
  function release(label, options) {
    const file = join(root, revision + '-' + label + '.json');
    const args = Object.entries({ ...inputs, provider, source, receipt: file, ...options })
      .flatMap(([k, v]) => ['--' + k, v]);
    execFileSync(process.execPath, [join(publisher, 'ap-release.mjs'), ...args], { stdio: 'inherit' });
    return JSON.parse(readFileSync(file));
  }
  const dry = release('dry', {});
  assert.equal(dry.status, 'checked');
  const result = release('publish', { publish, api, signer, ledger, generation: dry.generation });
  assert.equal(result.status, 'published');
  assert.equal(result.generation, dry.generation);
  for (const lane of result.plan.lanes) writeFileSync(join(root, lane.code + '.fbs.batch'), lane.batch);
  for (const [name, rows] of records) await readBack(root, revision, api, name, rows);
  console.log('Verified both source forms for three theories, generation', revision);
}

function run() {
  // The existing stack harness starts loopback handlers and a fresh relay,
  // checks the signed notices and bytes on both sides and refuses tampering.
  const cwd = join(checkout, 'sdn-server');
  const dir = mkdtempSync(join(tmpdir(), 'sdn-pvn-e2e-'));
  const overlay = join(dir, 'overlay.json');
  const target = join(cwd, 'internal/api/ap_release_test.go');
  writeFileSync(overlay, JSON.stringify({ Replace: { [target]: join(publisher, 'ap_release_test.go') } }));
  try {
    const env = { ...process.env, SDN_WASM_REQUIRE_PATCHED: '1', AP_NODE: process.execPath,
      SDN_STACK_ROOT: stack, AP_EXERCISE: import.meta.filename,
      AP_ALLOWED_SCHEMAS: ['OMM', 'OCM', 'CAT', 'PNM'].flatMap(s => [s, s + '.fbs']).join(',') };
    const test = spawnSync('bash', ['../scripts/go-with-wasmedge.sh', 'test', '-overlay', overlay, '-count=1',
      '-run', '^TestAPReleaseRoundTrip$', '-timeout=45m', '-v', './internal/api'], { cwd, env, encoding: 'utf8' });
    if (test.error) throw test.error;
    process.stdout.write(test.stdout);
    process.stderr.write(test.stderr);
    assert.equal(test.status, 0, 'Go publication test failed');
    const output = test.stdout + '\n' + test.stderr;
    // A failed shutdown can poison the store without changing Go's exit code.
    assert.doesNotMatch(output, /module poisoned|^\s*--- (?:FAIL|SKIP):/m);
    assert.match(output, /^--- PASS: TestAPReleaseRoundTrip /m);
    for (const revision of [0, 1]) {
      assert.ok(output.includes('Verified both source forms for three theories, generation ' + revision));
    }
  } finally {
    unlinkSync(overlay);
    rmdirSync(dir);
  }
  console.log('SDN PVN E2E PASS');
}

if (process.argv[2] === 'issue') await issue(...process.argv.slice(3));
else run();
