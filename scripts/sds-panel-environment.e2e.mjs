#!/usr/bin/env node
// Synthetic JS records go through SDN's embedded structural validator, then
// through the published Go accessors. No node, network publication or key.
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

const root = fileURLToPath(new URL('../', import.meta.url));
const server = join(root, 'sdn-server');
const modules = join(root, 'sdn-js/node_modules');
const sds = join(modules, 'spacedatastandards.org');
const metadata = join(server, 'internal/sds');
const version = JSON.parse(readFileSync(join(root, 'suite.versions.json'))).dependencies.spacedatastandards;
assert.equal(JSON.parse(readFileSync(join(sds, 'package.json'))).version, version);
const goModule = JSON.parse(execFileSync('go', ['list', '-m', '-json', 'github.com/DigitalArsenal/spacedatastandards.org/lib/go'], { cwd: server }));
assert.equal(goModule.Version, 'v' + version);
assert.equal(goModule.Replace, undefined);

const catalog = JSON.parse(readFileSync(join(metadata, 'search-schemas/manifest.json')));
assert.equal(catalog.sdsVersion, version);
for (const [name, hash] of Object.entries({ ...catalog.inputs, ...catalog.outputs })) {
  const path = name.startsWith('published/') ? join(sds, 'schema', name.slice('published/'.length))
    : name.startsWith('embedded/') ? join(metadata, 'schemas', name.slice('embedded/'.length))
    : join(metadata, 'search-schemas', name);
  assert.equal(createHash('sha256').update(readFileSync(path)).digest('hex'), hash, name);
}

const load = path => import(pathToFileURL(path));
const { Builder } = await load(join(modules, 'flatbuffers/js/flatbuffers.js'));
const pcf = await load(join(sds, 'lib/js/PCF/main.js'));
const pnl = await load(join(sds, 'lib/js/PNL/main.js'));
const record = (Type, fields) => Object.assign(new Type(), fields);
const forces = record(pcf.PCFT, {
  FORCES: record(pcf.PCFForceModelT, {
    EPHEMERIS_SOURCE: 'Analytical', ENABLE_THIRD_BODY: true, THIRD_BODY_IDS: [301],
    ENABLE_SRP: true, RADIATION_PRESSURE_MODEL: pcf.pcfRadiationPressureFamily.FLAT_PANELS,
    THIRD_BODY_GRAVITY_CHOICE: pcf.pcfGravitySelection.GRGM1200B, THIRD_BODY_HARMONIC_RADIUS_M: 7000000,
    MAGNETIC_FIELD_MODEL: pcf.pcfMagneticFieldFamily.IGRF14,
    ENABLE_DRAG: true, WEATHER: record(pcf.PCFSpaceWeatherT, {
      EPOCH: record(pcf.TIMInstantT, {
        TIME_SYSTEM: pcf.timingStandard.UTC, EPOCH_FORMAT: pcf.timEpochRepresentation.ISO8601,
        ISO8601: '2000-01-01T12:00:00Z',
      }),
      F107: 125, SOLAR_INDICES: record(pcf.PCFSolarIndicesT, { S10: 114, M10: 117, Y10: 116, DTC_K: 22 }),
    }),
  }),
});
const panels = record(pnl.PNLT, {
  OBJECT_ID: 'synthetic-plate', BODY_FRAME: 'SC_BODY_1', TOTAL_MASS_KG: 50,
  SOURCE_CENTER_OF_MASS_M: [1, 0, -1], CENTER_OF_MASS_ESTIMATED: true,
  MESH_GENERATION: record(pnl.PNLMeshGenerationT, { RAY_COUNT: 2048, CLUSTER_COUNT: 32, ITERATIONS: 6 }),
  PANELS: [record(pnl.PNLPanelT, {
    PANEL_ID: 'front', AREA_M2: 1, NORMAL_Z: 1, ABSORPTIVITY: 1, DRAG_COEFFICIENT: 2.2,
    PRESSURE_CENTER_M: [0.25, 0.5, 1], TRIANGLE_VERTICES_M: [0,0,1, 1,0,1, 0,2,1], LIFT_COEFFICIENT: -0.25,
  })],
});

const work = mkdtempSync(join(server, '.environment-e2e-'));
try {
  for (const [name, Type, input] of [['PCF', pcf.PCF, forces], ['PNL', pnl.PNL, panels]]) {
    assert.deepEqual(readFileSync(join(metadata, 'schemas', name + '.fbs')), readFileSync(join(sds, 'schema', name, 'main.fbs')));
    const builder = new Builder(1024);
    Type['finish' + name + 'Buffer'](builder, input.pack(builder));
    writeFileSync(join(work, name), builder.asUint8Array());
  }
  const source = String.raw`
package main
import (
  "context"
  "fmt"
  "os"
  "path/filepath"
  pcf "github.com/DigitalArsenal/spacedatastandards.org/lib/go/PCF"
  pnl "github.com/DigitalArsenal/spacedatastandards.org/lib/go/PNL"
  "github.com/spacedatanetwork/sdn-server/internal/sds"
)
func main() {
  v, err := sds.NewValidator(nil)
  if err != nil { panic(err) }
  read := func(name string) []byte {
    b, err := os.ReadFile(filepath.Join(os.Args[1], name))
    if err != nil { panic(err) }
    if err := v.Validate(context.Background(), name+".fbs", b); err != nil { panic(err) }
    if v.Validate(context.Background(), name+".fbs", b[:8]) == nil { panic("accepted a truncated record") }
    return b
  }
  check := func(ok bool, what string) { if !ok { panic(what) } }
  model := pcf.GetRootAsPCF(read("PCF"), 0).FORCES(nil)
  check(model.ENABLE_THIRD_BODY() && model.THIRD_BODY_IDS(0) == 301 && model.WEATHER(nil).F107() == 125, "environment inputs")
  check(model.RADIATION_PRESSURE_MODEL() == 3 && model.MAGNETIC_FIELD_MODEL() == 3, "radiation and magnetic models")
  check(model.THIRD_BODY_GRAVITY_CHOICE() == 9 && model.THIRD_BODY_HARMONIC_RADIUS_M() == 7000000, "lunar gravity")
  solar := model.WEATHER(nil).SOLAR_INDICES(nil)
  check(solar.S10() == 114 && solar.M10() == 117 && solar.Y10() == 116 && solar.DTC_K() == 22, "solar activity")
  surface := pnl.GetRootAsPNL(read("PNL"), 0)
  check(string(surface.OBJECT_ID()) == "synthetic-plate" && surface.TOTAL_MASS_KG() == 50, "identity and mass")
  var face pnl.PNLPanel
  check(surface.PANELSLength() == 1 && surface.PANELS(&face, 0), "panel count")
  check(face.AREA_M2() == 1 && face.NORMAL_Z() == 1 && face.DRAG_COEFFICIENT() == 2.2, "surface coefficients")
  check(face.LIFT_COEFFICIENT() == -0.25 && face.PRESSURE_CENTER_MLength() == 3 && face.PRESSURE_CENTER_M(1) == 0.5, "lift and arm")
  check(face.TRIANGLE_VERTICES_MLength() == 9 && face.TRIANGLE_VERTICES_M(7) == 2, "triangle winding")
  check(surface.CENTER_OF_MASS_ESTIMATED() && surface.SOURCE_CENTER_OF_MASS_M(2) == -1, "source centroid")
  mesh := surface.MESH_GENERATION(nil)
  check(mesh.RAY_COUNT() == 2048 && mesh.CLUSTER_COUNT() == 32 && mesh.ITERATIONS() == 6, "exterior estimation settings")
  fmt.Println("PASS SDN validates $PCF and $PNL from published JS, refuses truncation and reads the fields through published Go bindings")
}
`;
  const test = join(work, 'main.go');
  writeFileSync(test, source);
  const consumer = join(work, process.platform === 'win32' ? 'consume.exe' : 'consume');
  execFileSync(join(root, 'scripts/go-with-wasmedge.sh'), ['build', '-o', consumer, test],
    { cwd: server, stdio: 'inherit', timeout: 180000 });
  execFileSync(consumer, [work], { cwd: server, stdio: 'inherit', timeout: 30000 });
} finally {
  rmSync(work, { recursive: true, force: true });
}
