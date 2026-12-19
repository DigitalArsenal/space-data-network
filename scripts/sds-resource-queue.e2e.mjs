// One discovery queue through the published sdn-js bindings, the node's
// embedded validator and published Go bindings, then back to the JS reader.
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { mkdtempSync, readFileSync, rmSync, rmdirSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { createRequire } from 'node:module';
import { join } from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

const root = fileURLToPath(new URL('../', import.meta.url));
const server = join(root, 'sdn-server');
const embedded = join(server, 'internal/sds');
const client = join(root, 'sdn-js');
const require = createRequire(join(client, 'package.json'));
const published = join(client, 'node_modules/spacedatastandards.org');
const read = (file) => JSON.parse(readFileSync(file, 'utf8'));
const dependencies = read(join(client, 'package.json')).dependencies;
const version = dependencies['spacedatastandards.org'];
assert.equal(version, read(join(root, 'suite.versions.json')).dependencies.spacedatastandards);
assert.equal(read(join(published, 'package.json')).version, version);
const sdk = read(join(client, 'node_modules/space-data-module-sdk/package.json'));
assert.equal(sdk.version, dependencies['space-data-module-sdk']);
assert.equal(sdk.dependencies['spacedatastandards.org'], version);
const moduleName = 'github.com/DigitalArsenal/spacedatastandards.org/lib/go';
const go = JSON.parse(execFileSync('go', ['list', '-mod=readonly', '-m', '-json', moduleName], { cwd: server }));
assert.equal(go.Version, 'v' + version);
assert.equal(go.Replace, undefined);
assert.ok(go.Sum && go.Dir);
const search = join(embedded, 'search-schemas');
const manifest = read(join(search, 'manifest.json'));
assert.equal(manifest.sdsVersion, version);
const check = (path, digest) =>
  assert.equal(createHash('sha256').update(readFileSync(path)).digest('hex'), digest, path);
check(join(client, 'node_modules/flatc-wasm/dist/flatc-wasm.js'), manifest.compilerSha256);
const roots = { published: join(published, 'schema'), embedded: join(embedded, 'schemas') };
for (const [name, hash] of Object.entries(manifest.inputs)) {
  const [source, ...parts] = name.split('/');
  check(join(roots[source], ...parts), hash);
}
assert.ok(manifest.outputs['SRG.bfbs']);
for (const [file, hash] of Object.entries(manifest.outputs)) check(join(search, file), hash);
assert.deepEqual(readFileSync(join(roots.embedded, 'SRG.fbs')), readFileSync(join(roots.published, 'SRG/main.fbs')));

const { Builder, ByteBuffer } = require('flatbuffers');
const {
  SRGT, SRG, SRGResourceT, SRGCPF2PredictionT, DataCoverageT, TemporalCoverageT,
} = await import(pathToFileURL(join(published, 'lib/js/SRG/main.js')));
const record = (id, prediction) => Object.assign(new SRGResourceT(), {
  SOURCE_ID: 'example', RESOURCE_ID: id, URL: 'https://example.org/' + id,
  FORMAT: id.split('.').pop(), BYTE_LENGTH: 1099511627777n,
  COVERAGE: Object.assign(new DataCoverageT(), {
    TEMPORAL: Object.assign(new TemporalCoverageT(), {
      START_EPOCH: '2026-12-14T00:00:00Z', END_EPOCH: '2026-12-19T00:00:00Z',
    }),
  }),
  CPF2_PREDICTION: prediction
    ? Object.assign(new SRGCPF2PredictionT(), { AGENCY: 'EXM', ILRS_ID: '0012345' }, prediction)
    : null,
});
const queue = Object.assign(new SRGT(), { RESOURCES: [
  record('ordinary.oem'),
  record('dated.cpf', { EPHEMERIS_SEQUENCE: 348, DAILY_SEQUENCE: 1 }),
  record('zero.cpf', { EPHEMERIS_SEQUENCE: 0, DAILY_SEQUENCE: 0 }),
  record('unknown.cpf', {}),
] });
const builder = new Builder(1024);
SRG.finishSizePrefixedSRGBuffer(builder, queue.pack(builder));
const input = Buffer.from(builder.asUint8Array());
const work = mkdtempSync(join(tmpdir(), 'sdn-srg-'));
const driver = join(work, 'srg');
let output;
try {
  execFileSync(join(root, 'scripts/go-with-wasmedge.sh'), [
    'build', '-mod=readonly', '-o', driver, './internal/sds/testdata/srg',
  ], { cwd: root, stdio: 'inherit' });
  output = execFileSync(driver, { cwd: server, input, stdio: ['pipe', 'pipe', 'inherit'] });
} finally {
  rmSync(driver, { force: true });
  rmdirSync(work);
}
for (const frame of [input, output]) {
  assert.equal(frame.readUInt32LE(), frame.length - 4);
  assert.equal(frame.toString('ascii', 8, 12), '$SRG');
  const decoded = SRG.getSizePrefixedRootAsSRG(new ByteBuffer(frame));
  assert.deepEqual(decoded.unpack(), queue);
  assert.equal(decoded.RESOURCES(0).CPF2_PREDICTION(), null);
  for (const [index, n, d] of [[1, 348, 1], [2, 0, 0], [3, -1, -1]]) {
    const header = decoded.RESOURCES(index).CPF2_PREDICTION();
    assert.equal(header.EPHEMERIS_SEQUENCE(), n);
    assert.equal(header.DAILY_SEQUENCE(), d);
  }
}
console.log('PASS SDS', version, 'mixed SRG queue through JS, node validation, Go and JS,',
  Object.keys(manifest.inputs).length, 'search inputs and', Object.keys(manifest.outputs).length, 'schemas');
