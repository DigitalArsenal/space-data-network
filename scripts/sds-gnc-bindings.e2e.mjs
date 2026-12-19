#!/usr/bin/env node
// A synthetic $GNC record with a binding context, built by the published JS,
// goes through SDN's embedded structural validator and search metadata, then
// through the published Go accessors. The record only describes bindings:
// no source file exists, nothing is executed, and no node, publication or key
// is involved.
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
const sha256 = path => createHash('sha256').update(readFileSync(path)).digest('hex');
assert.deepEqual(readFileSync(join(metadata, 'schemas/GNC.fbs')), readFileSync(join(sds, 'schema/GNC/main.fbs')));
assert.equal(catalog.inputs['published/GNC/main.fbs'], sha256(join(sds, 'schema/GNC/main.fbs')));
assert.equal(catalog.inputs['embedded/GNC.fbs'], catalog.inputs['published/GNC/main.fbs']);
// $REC carries $GNC, so its search schema is regenerated with it.
for (const name of ['GNC.bfbs', 'REC.bfbs']) assert.equal(catalog.outputs[name], sha256(join(metadata, 'search-schemas', name)), name);

const load = path => import(pathToFileURL(path));
const { Builder } = await load(join(modules, 'flatbuffers/js/flatbuffers.js'));
const gnc = await load(join(sds, 'lib/js/GNC/main.js'));
const record = (Type, fields) => Object.assign(new Type(), fields);
const input = record(gnc.GNCT, {
  INVOCATION_ID: 'synthetic-run/20', OBJECT_ID: 'synthetic-spacecraft', DT_S: 0.5, CHECKPOINT_BYTES: [7, 8, 9],
  BINDING_CONTEXT: record(gnc.GNCBindingContextT, {
    RUN_ID: 'synthetic-run', PHASE: gnc.gncBindingPhase.ADVANCE, STEP_S: 0.5, DURATION_S: 60, STEP_INDEX: 20n,
    BINDINGS: [
      record(gnc.GNCBindingT, {
        BINDING_ID: 'held-force', ROLE: gnc.gncBindingRole.EXTERNAL_FORCE, LANGUAGE: gnc.gncBindingLanguage.PYTHON_3,
        SOURCE_PATH: 'bindings/loads.py', FUNCTION_NAME: 'held_force', SAMPLE_EVERY_STEPS: 10,
      }),
      record(gnc.GNCBindingT, {
        BINDING_ID: 'summary', ROLE: gnc.gncBindingRole.ON_COMPLETE, ENABLED: false,
        LANGUAGE: gnc.gncBindingLanguage.PYTHON_3, SOURCE_PATH: 'bindings/report.py', FUNCTION_NAME: 'summarize',
      }),
    ],
    LOADS: [record(gnc.GNCBindingLoadT, { BINDING_ID: 'held-force', SAMPLE_STEP: 20n, FORCE_ECI_N: [0.5, -0.25, 0.125] })],
    LOG_ENTRIES: [record(gnc.GNCBindingLogT, { BINDING_ID: 'held-force', ELAPSED_S: 10, MESSAGE: 'sampled', SHOW_TIME: false })],
    PLOTS: [record(gnc.GNCBindingPlotT, { BINDING_ID: 'summary', FILE_PATH: 'figures/altitude.png', OPEN_ON_SAVE: false })],
  }),
});

const work = mkdtempSync(join(server, '.gnc-bindings-e2e-'));
try {
  const builder = new Builder(1024);
  gnc.GNC.finishGNCBuffer(builder, input.pack(builder));
  writeFileSync(join(work, 'GNC'), builder.asUint8Array());
  const source = String.raw`
package main
import (
  "bytes"
  "context"
  "encoding/binary"
  "fmt"
  "os"
  "path/filepath"
  gnc "github.com/DigitalArsenal/spacedatastandards.org/lib/go/GNC"
  "github.com/spacedatanetwork/sdn-server/internal/sds"
)
func main() {
  check := func(ok bool, what string) { if !ok { panic(what) } }
  v, err := sds.NewValidator(nil)
  if err != nil { panic(err) }
  b, err := os.ReadFile(filepath.Join(os.Args[1], "GNC"))
  if err != nil { panic(err) }
  valid := func(data []byte) bool { return v.Validate(context.Background(), "GNC.fbs", data) == nil }
  check(valid(b), "the record with a binding context is refused")
  check(!valid(b[:8]), "accepted a truncated record")

  record := gnc.GetRootAsGNC(b, 0)
  check(string(record.OBJECT_ID()) == "synthetic-spacecraft" && record.DT_S() == 0.5, "spacecraft identity")
  check(record.CHECKPOINT_BYTESLength() == 3 && record.CHECKPOINT_BYTES(2) == 9, "checkpoint beside the context")
  bindings := record.BINDING_CONTEXT(nil)
  check(bindings != nil, "binding context")
  check(string(bindings.RUN_ID()) == "synthetic-run" && bindings.PHASE() == 2, "run and phase")
  check(bindings.STEP_S() == 0.5 && bindings.DURATION_S() == 60 && bindings.STEP_INDEX() == 20, "step, duration and index")

  var force, summary gnc.GNCBinding
  check(bindings.BINDINGSLength() == 2 && bindings.BINDINGS(&force, 0) && bindings.BINDINGS(&summary, 1), "assignments")
  check(string(force.BINDING_ID()) == "held-force" && force.ROLE() == 4 && force.ENABLED() && force.LANGUAGE() == 1, "force assignment")
  check(string(force.SOURCE_PATH()) == "bindings/loads.py" && string(force.FUNCTION_NAME()) == "held_force", "source and function")
  check(force.SAMPLE_EVERY_STEPS() == 10, "sampling interval")
  check(string(summary.BINDING_ID()) == "summary" && summary.ROLE() == 3 && !summary.ENABLED(), "disabled assignment kept")
  check(string(summary.FUNCTION_NAME()) == "summarize" && summary.SAMPLE_EVERY_STEPS() == 0, "disabled assignment settings")

  var held gnc.GNCBindingLoad
  check(bindings.LOADSLength() == 1 && bindings.LOADS(&held, 0), "held loads")
  check(string(held.BINDING_ID()) == "held-force" && held.SAMPLE_STEP() == 20, "load attribution and sample step")
  check(held.FORCE_ECI_NLength() == 3 && held.FORCE_ECI_N(0) == 0.5 && held.FORCE_ECI_N(1) == -0.25 && held.FORCE_ECI_N(2) == 0.125, "held force")
  check(held.TORQUE_BODY_NMLength() == 0, "a force-only assignment carries no torque")

  var message gnc.GNCBindingLog
  check(bindings.LOG_ENTRIESLength() == 1 && bindings.LOG_ENTRIES(&message, 0), "messages")
  check(string(message.BINDING_ID()) == "held-force" && message.ELAPSED_S() == 10 && string(message.MESSAGE()) == "sampled", "attributed message")
  check(message.SHOW_BINDING() && !message.SHOW_TIME(), "message display flags")
  var figure gnc.GNCBindingPlot
  check(bindings.PLOTSLength() == 1 && bindings.PLOTS(&figure, 0), "plot references")
  check(string(figure.BINDING_ID()) == "summary" && string(figure.FILE_PATH()) == "figures/altitude.png" && !figure.OPEN_ON_SAVE(), "plot reference")

  // The validator follows offsets inside the binding tables: one that leaves
  // the buffer is refused, in the context and in a held load.
  outside := func(table []byte, pos, slot uint32) []byte {
    vtable := pos - uint32(int32(binary.LittleEndian.Uint32(table[pos:])))
    field := uint32(binary.LittleEndian.Uint16(table[vtable+slot:]))
    check(field != 0, "field present")
    bad := bytes.Clone(table)
    binary.LittleEndian.PutUint32(bad[pos+field:], uint32(len(table)))
    return bad
  }
  check(!valid(outside(b, uint32(bindings.Table().Pos), 4)), "accepted a run identifier outside the record")
  check(!valid(outside(b, uint32(held.Table().Pos), 8)), "accepted a held force outside the record")

  for _, name := range []string{"GNC", "REC"} {
    schema, ok := sds.SearchSchema(name)
    check(ok, name+" search schema")
    for _, field := range []string{"BINDING_CONTEXT", "GNCBindingContext", "GNCBindingLoad", "FORCE_ECI_N", "SAMPLE_EVERY_STEPS"} {
      check(bytes.Contains(schema, []byte(field)), name+" search schema lacks "+field)
    }
  }
  fmt.Println("PASS SDN validates a $GNC binding context from published JS, refuses truncation and offsets outside the record, reads every binding table through published Go bindings and serves the fields in its GNC and REC search schemas")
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
