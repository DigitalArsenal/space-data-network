/**
 * Flight-Software (FSW) WASM Module Authoring Kit ($GNC / MCFG).
 *
 * Scaffolds, inspects, validates, and emits deterministic SHA-256 smoke receipts
 * for compliant C++17 WASM flight-software modules conforming to the Space Data
 * Network module contract (`plugin-manifest.json`, `build.mjs`, `src/module.cpp`,
 * optional empty `MCFG` ModuleConfig port, and explicit `threadModel`).
 */
import * as crypto from 'node:crypto';
import * as fs from 'node:fs';
import * as path from 'node:path';

const O_NOFOLLOW = fs.constants.O_NOFOLLOW ?? 0;
const PLUGIN_ID_RE = /^[a-z][a-z0-9-]*(?:\.[a-z][a-z0-9-]*){2,}$/;
const SEMVER_RE = /^\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?$/;
const METHOD_ID_RE = /^[a-z][a-z0-9_]{1,63}$/;

export interface FswScaffoldOptions {
  outputDir: string;
  pluginId: string;
  name: string;
  version?: string;
  description?: string;
  methodId?: string;
  includeModuleConfigPort?: boolean;
  threadModel?: 'wasi-sequential' | 'wasm32-wasip1-threads';
  sdsMinVersion?: string;
}

export interface FswFileRecord {
  relativePath: string;
  absolutePath: string;
  byteLength: number;
  sha256: string;
}

export interface FswScaffoldResult {
  outputDir: string;
  pluginId: string;
  version: string;
  methodId: string;
  includeModuleConfigPort: boolean;
  files: FswFileRecord[];
}

export interface FswManifestPortType {
  schemaName?: string;
  fileIdentifier?: string;
  rootTypeName?: string;
  wireFormat?: string;
}

export interface FswManifestPort {
  portId: string;
  required?: boolean;
  minStreams?: number;
  maxStreams?: number;
  acceptedTypeSets?: Array<{
    setId?: string;
    allowedTypes?: FswManifestPortType[];
  }>;
}

export interface FswManifestMethod {
  methodId: string;
  displayName?: string;
  description?: string;
  inputPorts?: FswManifestPort[];
  outputPorts?: FswManifestPort[];
  maxBatch?: number;
  drainPolicy?: string;
}

export interface FswManifest {
  pluginId?: string;
  name?: string;
  version?: string;
  description?: string;
  pluginFamily?: string;
  capabilities?: string[];
  externalInterfaces?: string[];
  invokeSurfaces?: string[];
  runtimeTargets?: string[];
  threadModel?: string;
  sequentialJustification?: {
    kind?: string;
    detail?: string;
  };
  schemasUsed?: Array<{
    schemaName?: string;
    fileIdentifier?: string;
    rootTypeName?: string;
  }>;
  methods?: FswManifestMethod[];
}

export interface FswInspectionReport {
  moduleDir: string;
  manifest: FswManifest | null;
  files: FswFileRecord[];
  hasGncInputPort: boolean;
  hasGncOutputPort: boolean;
  hasMcfgPort: boolean;
  threadModel: string | null;
  runtimeTargets: string[];
  invokeSurfaces: string[];
  methods: string[];
  wasmArtifact: {
    exists: boolean;
    path: string;
    byteLength?: number;
    sha256?: string;
  };
}

export interface FswValidationResult {
  ok: boolean;
  valid: boolean;
  pluginId: string | null;
  version: string | null;
  errors: string[];
  warnings: string[];
  inspection: FswInspectionReport;
}

export interface FswSmokeReceipt {
  schemaVersion: 'sdn-fsw-smoke-receipt/v1';
  pluginId: string;
  version: string;
  moduleDir: string;
  valid: boolean;
  threadModel: string;
  hasGncInputPort: boolean;
  hasGncOutputPort: boolean;
  hasMcfgPort: boolean;
  methods: string[];
  files: Array<{ relativePath: string; byteLength: number; sha256: string }>;
  wasmArtifactSha256: string | null;
  receiptDigest: string;
}

function sha256Hex(data: Buffer | Uint8Array | string): string {
  return crypto.createHash('sha256').update(data).digest('hex');
}

function canonicalJson(value: unknown): string {
  if (value === null || typeof value !== 'object') return JSON.stringify(value);
  if (Array.isArray(value)) {
    return `[${value.map((v) => (v === undefined ? 'null' : canonicalJson(v))).join(',')}]`;
  }
  const obj = value as Record<string, unknown>;
  const keys = Object.keys(obj)
    .filter((k) => obj[k] !== undefined)
    .sort();
  return `{${keys.map((k) => `${JSON.stringify(k)}:${canonicalJson(obj[k])}`).join(',')}}`;
}

function assertNotSymlinkSync(targetPath: string): void {
  try {
    const st = fs.lstatSync(targetPath);
    if (st.isSymbolicLink()) {
      throw new Error(`Refusing symbolic link path: ${targetPath}`);
    }
  } catch (err) {
    const code = (err as NodeJS.ErrnoException)?.code;
    if (code !== 'ENOENT') throw err;
  }
}

function writeFileNoFollowSync(filePath: string, content: string | Uint8Array): FswFileRecord {
  const resolved = path.resolve(filePath);
  const dir = path.dirname(resolved);
  fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
  assertNotSymlinkSync(dir);
  assertNotSymlinkSync(resolved);

  const bytes = typeof content === 'string' ? Buffer.from(content, 'utf8') : Buffer.from(content);
  const tmpPath = path.join(dir, `.tmp-${process.pid}-${crypto.randomBytes(8).toString('hex')}`);
  const fd = fs.openSync(
    tmpPath,
    fs.constants.O_WRONLY | fs.constants.O_CREAT | fs.constants.O_EXCL | O_NOFOLLOW,
    0o600,
  );
  try {
    fs.writeFileSync(fd, bytes);
    fs.fsyncSync(fd);
  } finally {
    fs.closeSync(fd);
  }
  try {
    assertNotSymlinkSync(resolved);
    fs.renameSync(tmpPath, resolved);
  } catch (err) {
    try {
      fs.unlinkSync(tmpPath);
    } catch {
      // ignore cleanup error
    }
    throw err;
  }
  return {
    relativePath: path.basename(resolved),
    absolutePath: resolved,
    byteLength: bytes.byteLength,
    sha256: sha256Hex(bytes),
  };
}

function readFileNoFollowSync(filePath: string): Buffer {
  const resolved = path.resolve(filePath);
  assertNotSymlinkSync(resolved);
  const fd = fs.openSync(resolved, fs.constants.O_RDONLY | O_NOFOLLOW);
  try {
    const st = fs.fstatSync(fd);
    if (!st.isFile()) {
      throw new Error(`Target is not a regular file: ${resolved}`);
    }
    return fs.readFileSync(fd);
  } finally {
    fs.closeSync(fd);
  }
}

function buildManifestObject(opts: Required<FswScaffoldOptions>): FswManifest {
  const schemasUsed = [
    {
      schemaName: 'GNC.fbs',
      fileIdentifier: '$GNC',
      rootTypeName: 'GNC',
    },
  ];
  const inputPorts: FswManifestPort[] = [
    {
      portId: 'invocation',
      acceptedTypeSets: [
        {
          setId: 'gnc-invocation',
          allowedTypes: [
            {
              schemaName: 'GNC.fbs',
              fileIdentifier: '$GNC',
              rootTypeName: 'GNC',
              wireFormat: 'flatbuffer',
            },
          ],
        },
      ],
      minStreams: 1,
      maxStreams: 1,
      required: true,
    },
  ];

  if (opts.includeModuleConfigPort) {
    schemasUsed.push({
      schemaName: 'ModuleConfig.fbs',
      fileIdentifier: 'MCFG',
      rootTypeName: 'ModuleConfig',
    });
    inputPorts.push({
      portId: 'config',
      acceptedTypeSets: [
        {
          setId: 'sdn-runtime-module-config',
          allowedTypes: [
            {
              schemaName: 'ModuleConfig.fbs',
              fileIdentifier: 'MCFG',
              rootTypeName: 'ModuleConfig',
              wireFormat: 'flatbuffer',
            },
          ],
        },
      ],
      minStreams: 0,
      maxStreams: 1,
      required: false,
    });
  }

  const manifest: FswManifest = {
    pluginId: opts.pluginId,
    name: opts.name,
    version: opts.version,
    description: opts.description,
    pluginFamily: 'analysis',
    capabilities: [],
    externalInterfaces: [],
    invokeSurfaces: ['direct', 'command'],
    runtimeTargets: ['browser', 'wasmedge'],
    threadModel: opts.threadModel,
    schemasUsed,
    methods: [
      {
        methodId: opts.methodId,
        displayName: `${opts.name} Step`,
        description: `Deterministic closed-loop FSW $GNC step for ${opts.name}.`,
        inputPorts,
        outputPorts: [
          {
            portId: 'response',
            acceptedTypeSets: [
              {
                setId: 'gnc-response',
                allowedTypes: [
                  {
                    schemaName: 'GNC.fbs',
                    fileIdentifier: '$GNC',
                    rootTypeName: 'GNC',
                    wireFormat: 'flatbuffer',
                  },
                ],
              },
            ],
            minStreams: 1,
            maxStreams: 1,
            required: true,
          },
        ],
        maxBatch: 1,
        drainPolicy: 'single-shot',
      },
    ],
  };

  if (opts.threadModel === 'wasi-sequential') {
    manifest.sequentialJustification = {
      kind: 'pure-transform',
      detail:
        'Closed-loop FSW control cycle executes strictly sequentially per step on the calling thread with deterministic binary checkpointing and no guest worker threads.',
    };
  }

  return manifest;
}

function buildModuleCppSource(opts: Required<FswScaffoldOptions>): string {
  const mcfgBlock = opts.includeModuleConfigPort
    ? `bool validate_optional_module_config(const plugin_input_frame_t* frame) {
  if (!frame || !frame->payload || frame->payload_length == 0) return true;
  if (frame->payload_length > 65536) {
    plugin_set_error("invalid-module-config", "ModuleConfig payload exceeds 64 KiB.");
    return false;
  }
  flatbuffers::Verifier verifier(frame->payload, frame->payload_length);
  if (!sdn::runtime::VerifyModuleConfigBuffer(verifier)) {
    plugin_set_error("invalid-module-config", "config frame is not a verifiable ModuleConfig (MCFG).");
    return false;
  }
  const auto* cfg = sdn::runtime::GetModuleConfig(frame->payload);
  if (cfg && cfg->ENTRIES() && cfg->ENTRIES()->size() > 0) {
    plugin_set_error("unsupported-module-config",
                     "FSW module carries all parameters in typed $GNC; nonempty MCFG is refused.");
    return false;
  }
  return true;
}
`
    : '';

  const mcfgPortBranch = opts.includeModuleConfigPort
    ? `    } else if (f->port_id && std::strcmp(f->port_id, "config") == 0) {
      cfg_frame = f;
`
    : '';

  const mcfgCheck = opts.includeModuleConfigPort
    ? `  if (!validate_optional_module_config(cfg_frame)) return 3;\n`
    : '';

  return `#include <cstring>
#include "space_data_module_invoke.h"
${opts.includeModuleConfigPort ? '#include "ModuleConfig_generated.h"\n' : ''}
namespace {

${mcfgBlock}int push_gnc_response(const flatbuffers::FlatBufferBuilder& builder) {
  if (plugin_push_output_ex("response", "GNC.fbs", GNCIdentifier(),
                            PLUGIN_PAYLOAD_WIRE_FORMAT_FLATBUFFER, "GNC", 0, 0,
                            builder.GetBufferPointer(),
                            static_cast<uint32_t>(builder.GetSize())) < 0) {
    plugin_set_error("output-failed", "Failed to emit $GNC response.");
    return 4;
  }
  return 0;
}

}  // namespace

extern "C" {

int ${opts.methodId}(void) {
  plugin_reset_output_state();

  const plugin_input_frame_t* inv_frame = nullptr;
${opts.includeModuleConfigPort ? '  const plugin_input_frame_t* cfg_frame = nullptr;\n' : ''}
  const uint32_t count = plugin_get_input_count();
  for (uint32_t i = 0; i < count; ++i) {
    const plugin_input_frame_t* f = plugin_get_input_frame(i);
    if (!f || !f->payload || f->payload_length == 0) continue;
    if (f->port_id && std::strcmp(f->port_id, "invocation") == 0) {
      inv_frame = f;
${mcfgPortBranch}    } else if (!inv_frame && (!f->port_id || f->port_id[0] == '\\0')) {
      inv_frame = f;
    } else {
      plugin_set_error("unexpected-input-port", "Unexpected input port for ${opts.methodId}.");
      return 3;
    }
  }

${mcfgCheck}  if (!inv_frame || !inv_frame->payload || inv_frame->payload_length < 8) {
    plugin_set_error("missing-invocation", "No $GNC invocation frame was provided.");
    return 3;
  }

  flatbuffers::Verifier gnc_verifier(inv_frame->payload, inv_frame->payload_length);
  if (!VerifyGNCBuffer(gnc_verifier)) {
    plugin_set_error("invalid-invocation", "Invocation frame is not a verifiable SDS $GNC FlatBuffer.");
    return 3;
  }

  const GNC* req = GetGNC(inv_frame->payload);
  flatbuffers::FlatBufferBuilder builder(2048);
  const auto inv_id = req->INVOCATION_ID() ? builder.CreateString(req->INVOCATION_ID()->str()) : 0;
  const auto obj_id = req->OBJECT_ID() ? builder.CreateString(req->OBJECT_ID()->str()) : 0;
  const auto mode = req->ACTIVE_MODE() ? builder.CreateString(req->ACTIVE_MODE()->str()) : 0;
  flatbuffers::Offset<flatbuffers::Vector<uint8_t>> cp = 0;
  if (req->CHECKPOINT_BYTES() && req->CHECKPOINT_BYTES()->size() > 0) {
    cp = builder.CreateVector(req->CHECKPOINT_BYTES()->data(), req->CHECKPOINT_BYTES()->size());
  }

  GNCBuilder out(builder);
  if (inv_id.o) out.add_INVOCATION_ID(inv_id);
  if (obj_id.o) out.add_OBJECT_ID(obj_id);
  if (mode.o) out.add_ACTIVE_MODE(mode);
  out.add_ENVELOPE_KIND(gncEnvelopeKind_STEP_OUTPUT);
  out.add_ATTITUDE_LAW(req->ATTITUDE_LAW());
  out.add_POINTING_REF(req->POINTING_REF());
  out.add_GATE_STATUS(gncGateStatus_PASS);
  out.add_INVOCATION_TIME_NS(req->INVOCATION_TIME_NS());
  out.add_DT_S(req->DT_S());
  if (cp.o) out.add_CHECKPOINT_BYTES(cp);
  FinishGNCBuffer(builder, out.Finish());
  return push_gnc_response(builder);
}

}  // extern "C"
`;
}

function buildScriptSource(opts: Required<FswScaffoldOptions>): string {
  return `import { createHash } from 'node:crypto';
import fs from 'node:fs/promises';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { cleanupCompilation, compileModuleFromSource } from 'space-data-module-sdk/compiler';

const root = fileURLToPath(new URL('.', import.meta.url));

export async function buildFswModule({
  outputPath = path.join(root, 'dist/isomorphic/module.wasm'),
} = {}) {
  const manifest = JSON.parse(await fs.readFile(path.join(root, 'plugin-manifest.json'), 'utf8'));
  const sourceCode = await fs.readFile(path.join(root, 'src/module.cpp'), 'utf8');
  const compilation = await compileModuleFromSource({
    manifest,
    sourceCode,
    language: 'c++',
    threadModel: '${opts.threadModel}',
  });
  try {
    if (!compilation.report?.ok) {
      throw new Error('${opts.pluginId} artifact validation failed');
    }
    await fs.mkdir(path.dirname(outputPath), { recursive: true });
    await fs.writeFile(outputPath, compilation.wasmBytes);
    await fs.copyFile(path.join(root, 'plugin-manifest.json'), path.join(root, 'dist/plugin-manifest.json'));
    const sha = createHash('sha256').update(compilation.wasmBytes).digest('hex');
    await fs.writeFile(
      path.join(root, 'dist/build-provenance.txt'),
      \`pluginId=\${manifest.pluginId}\\nversion=\${manifest.version}\\nthreadModel=${opts.threadModel}\\nsha256 \${sha}\\n\`,
    );
    return { outputPath, sha256: sha };
  } finally {
    await cleanupCompilation(compilation);
  }
}

if (import.meta.url === \`file://\${process.argv[1]}\`) {
  await buildFswModule();
}
`;
}

/**
 * Scaffold a compliant C++17 WASM `$GNC` flight-software module using
 * symlink-safe O_NOFOLLOW writes.
 */
export function scaffoldFswModule(options: FswScaffoldOptions): FswScaffoldResult {
  if (!PLUGIN_ID_RE.test(options.pluginId)) {
    throw new Error(
      `Invalid pluginId ${JSON.stringify(options.pluginId)}: expected reverse-DNS identifier (e.g. com.digitalarsenal.gnc.my-fsw).`,
    );
  }
  const version = options.version ?? '0.1.0';
  if (!SEMVER_RE.test(version)) {
    throw new Error(`Invalid semver version: ${JSON.stringify(version)}`);
  }
  const methodId = options.methodId ?? 'step_gnc_loop';
  if (!METHOD_ID_RE.test(methodId)) {
    throw new Error(`Invalid C methodId ${JSON.stringify(methodId)}: must match ${METHOD_ID_RE}`);
  }

  const normalized: Required<FswScaffoldOptions> = {
    outputDir: path.resolve(options.outputDir),
    pluginId: options.pluginId,
    name: options.name.trim(),
    version,
    description:
      options.description?.trim() ||
      `Isomorphic C++17 WASM flight-software module for ${options.name.trim()} ($GNC).`,
    methodId,
    includeModuleConfigPort: options.includeModuleConfigPort ?? true,
    threadModel: options.threadModel ?? 'wasi-sequential',
    sdsMinVersion: options.sdsMinVersion ?? '1.329.0',
  };

  if (!normalized.name) {
    throw new Error('FSW module name must be non-empty.');
  }

  fs.mkdirSync(normalized.outputDir, { recursive: true, mode: 0o700 });
  assertNotSymlinkSync(normalized.outputDir);

  const manifest = buildManifestObject(normalized);
  const pkgJson = {
    name: `@digitalarsenal/sdn-fsw-${normalized.pluginId.split('.').pop()}`,
    version: normalized.version,
    private: true,
    type: 'module',
    description: normalized.description,
    'sdn-module': './dist/isomorphic/module.wasm',
    scripts: {
      build: 'node build.mjs',
    },
  };

  const written: FswFileRecord[] = [];
  const writeRel = (rel: string, content: string): void => {
    const abs = path.join(normalized.outputDir, rel);
    const rec = writeFileNoFollowSync(abs, content);
    written.push({ ...rec, relativePath: rel });
  };

  writeRel('plugin-manifest.json', `${JSON.stringify(manifest, null, 2)}\n`);
  writeRel('package.json', `${JSON.stringify(pkgJson, null, 2)}\n`);
  writeRel('build.mjs', buildScriptSource(normalized));
  writeRel('src/module.cpp', buildModuleCppSource(normalized));

  written.sort((a, b) => a.relativePath.localeCompare(b.relativePath));

  return {
    outputDir: normalized.outputDir,
    pluginId: normalized.pluginId,
    version: normalized.version,
    methodId: normalized.methodId,
    includeModuleConfigPort: normalized.includeModuleConfigPort,
    files: written,
  };
}

function portAllowsType(port: FswManifestPort, fileIdentifier: string, schemaName: string): boolean {
  for (const ts of port.acceptedTypeSets ?? []) {
    for (const t of ts.allowedTypes ?? []) {
      if (
        t.fileIdentifier === fileIdentifier &&
        t.schemaName === schemaName &&
        t.wireFormat === 'flatbuffer'
      ) {
        return true;
      }
    }
  }
  return false;
}

/**
 * Inspect an FSW module directory statically without executing code.
 */
export function inspectFswModule(moduleDir: string): FswInspectionReport {
  const resolvedDir = path.resolve(moduleDir);
  const expectedFiles = ['plugin-manifest.json', 'package.json', 'build.mjs', 'src/module.cpp'];
  const files: FswFileRecord[] = [];

  for (const rel of expectedFiles) {
    const abs = path.join(resolvedDir, rel);
    if (fs.existsSync(abs)) {
      const bytes = readFileNoFollowSync(abs);
      files.push({
        relativePath: rel,
        absolutePath: abs,
        byteLength: bytes.byteLength,
        sha256: sha256Hex(bytes),
      });
    }
  }

  let manifest: FswManifest | null = null;
  const manifestPath = path.join(resolvedDir, 'plugin-manifest.json');
  if (fs.existsSync(manifestPath)) {
    try {
      manifest = JSON.parse(readFileNoFollowSync(manifestPath).toString('utf8')) as FswManifest;
    } catch {
      manifest = null;
    }
  }

  let hasGncInputPort = false;
  let hasGncOutputPort = false;
  let hasMcfgPort = false;
  const methods: string[] = [];

  for (const m of manifest?.methods ?? []) {
    if (m.methodId) methods.push(m.methodId);
    for (const p of m.inputPorts ?? []) {
      if (portAllowsType(p, '$GNC', 'GNC.fbs')) hasGncInputPort = true;
      if (portAllowsType(p, 'MCFG', 'ModuleConfig.fbs')) hasMcfgPort = true;
    }
    for (const p of m.outputPorts ?? []) {
      if (portAllowsType(p, '$GNC', 'GNC.fbs')) hasGncOutputPort = true;
    }
  }

  const wasmPath = path.join(resolvedDir, 'dist', 'isomorphic', 'module.wasm');
  let wasmArtifact: FswInspectionReport['wasmArtifact'] = { exists: false, path: wasmPath };
  if (fs.existsSync(wasmPath)) {
    const bytes = readFileNoFollowSync(wasmPath);
    wasmArtifact = {
      exists: true,
      path: wasmPath,
      byteLength: bytes.byteLength,
      sha256: sha256Hex(bytes),
    };
  }

  return {
    moduleDir: resolvedDir,
    manifest,
    files,
    hasGncInputPort,
    hasGncOutputPort,
    hasMcfgPort,
    threadModel: manifest?.threadModel ?? null,
    runtimeTargets: manifest?.runtimeTargets ?? [],
    invokeSurfaces: manifest?.invokeSurfaces ?? [],
    methods,
    wasmArtifact,
  };
}

/**
 * Validate manifest, port typing ($GNC / optional MCFG), threadModel,
 * build script, and C++17 source compliance for an FSW module.
 */
export function validateFswModule(moduleDir: string): FswValidationResult {
  const inspection = inspectFswModule(moduleDir);
  const errors: string[] = [];
  const warnings: string[] = [];
  const m = inspection.manifest;

  if (!m) {
    errors.push('Missing or unparseable plugin-manifest.json.');
  } else {
    if (!m.pluginId || !PLUGIN_ID_RE.test(m.pluginId)) {
      errors.push(`Invalid or missing pluginId (${JSON.stringify(m.pluginId)}).`);
    }
    if (!m.version || !SEMVER_RE.test(m.version)) {
      errors.push(`Invalid or missing semver version (${JSON.stringify(m.version)}).`);
    }
    if (!m.name || !m.name.trim()) {
      errors.push('Manifest missing non-empty name.');
    }
    if (!m.description || !m.description.trim()) {
      errors.push('Manifest missing non-empty description.');
    }
    if (m.threadModel !== 'wasi-sequential' && m.threadModel !== 'wasm32-wasip1-threads') {
      errors.push(
        `Invalid threadModel (${JSON.stringify(m.threadModel)}): expected "wasi-sequential" or "wasm32-wasip1-threads".`,
      );
    }
    if (
      m.threadModel === 'wasi-sequential' &&
      (!m.sequentialJustification?.kind || !m.sequentialJustification?.detail)
    ) {
      errors.push('threadModel "wasi-sequential" requires sequentialJustification.{kind,detail}.');
    }
    if (!inspection.runtimeTargets.includes('browser') || !inspection.runtimeTargets.includes('wasmedge')) {
      errors.push('runtimeTargets must include both "browser" and "wasmedge".');
    }
    if (!inspection.invokeSurfaces.includes('direct') || !inspection.invokeSurfaces.includes('command')) {
      errors.push('invokeSurfaces must include both "direct" and "command".');
    }
    if (inspection.methods.length === 0) {
      errors.push('Manifest must declare at least one method.');
    }
    if (!inspection.hasGncInputPort) {
      errors.push('Manifest must declare at least one $GNC (GNC.fbs, flatbuffer) input port.');
    }
    if (!inspection.hasGncOutputPort) {
      errors.push('Manifest must declare at least one $GNC (GNC.fbs, flatbuffer) output port.');
    }
    if (inspection.hasMcfgPort) {
      for (const method of m.methods ?? []) {
        for (const p of method.inputPorts ?? []) {
          if (portAllowsType(p, 'MCFG', 'ModuleConfig.fbs') && p.required === true) {
            errors.push(`MCFG port "${p.portId}" must be optional (required: false).`);
          }
        }
      }
    }
  }

  const cppPath = path.join(inspection.moduleDir, 'src', 'module.cpp');
  if (!fs.existsSync(cppPath)) {
    errors.push('Missing src/module.cpp.');
  } else {
    const cpp = readFileNoFollowSync(cppPath).toString('utf8');
    if (!cpp.includes('space_data_module_invoke.h')) {
      errors.push('src/module.cpp must include space_data_module_invoke.h.');
    }
    if (!cpp.includes('VerifyGNCBuffer')) {
      errors.push('src/module.cpp must verify incoming $GNC FlatBuffer using VerifyGNCBuffer.');
    }
    if (!cpp.includes('plugin_push_output_ex')) {
      errors.push('src/module.cpp must emit outputs via plugin_push_output_ex.');
    }
    for (const methodId of inspection.methods) {
      if (!cpp.includes(methodId)) {
        errors.push(`src/module.cpp does not define declared method "${methodId}".`);
      }
    }
  }

  const buildPath = path.join(inspection.moduleDir, 'build.mjs');
  if (!fs.existsSync(buildPath)) {
    errors.push('Missing build.mjs.');
  } else {
    const buildSrc = readFileNoFollowSync(buildPath).toString('utf8');
    if (!buildSrc.includes('compileModuleFromSource')) {
      errors.push('build.mjs must invoke space-data-module-sdk compileModuleFromSource.');
    }
  }

  if (!inspection.wasmArtifact.exists) {
    warnings.push('Compiled dist/isomorphic/module.wasm not yet built (source-only validation).');
  }

  return {
    ok: errors.length === 0,
    valid: errors.length === 0,
    pluginId: m?.pluginId ?? null,
    version: m?.version ?? null,
    errors,
    warnings,
    inspection,
  };
}

/**
 * Emit a deterministic FIPS 180-4 SHA-256 validation receipt for an FSW module.
 */
export function buildFswSmokeReceipt(
  moduleDir: string,
  options: { outputPath?: string } = {},
): FswSmokeReceipt {
  const validation = validateFswModule(moduleDir);
  if (!validation.ok) {
    throw new Error(`FSW module validation failed:\n- ${validation.errors.join('\n- ')}`);
  }

  const files = validation.inspection.files
    .map((f) => ({
      relativePath: f.relativePath,
      byteLength: f.byteLength,
      sha256: f.sha256,
    }))
    .sort((a, b) => a.relativePath.localeCompare(b.relativePath));

  const deterministicBody = {
    schemaVersion: 'sdn-fsw-smoke-receipt/v1' as const,
    pluginId: validation.pluginId ?? '',
    version: validation.version ?? '',
    valid: validation.valid,
    threadModel: validation.inspection.threadModel ?? '',
    hasGncInputPort: validation.inspection.hasGncInputPort,
    hasGncOutputPort: validation.inspection.hasGncOutputPort,
    hasMcfgPort: validation.inspection.hasMcfgPort,
    methods: [...validation.inspection.methods].sort(),
    files,
    wasmArtifactSha256: validation.inspection.wasmArtifact.sha256 ?? null,
  };

  const receipt: FswSmokeReceipt = {
    ...deterministicBody,
    moduleDir: validation.inspection.moduleDir,
    receiptDigest: sha256Hex(canonicalJson(deterministicBody)),
  };

  if (options.outputPath) {
    writeFileNoFollowSync(options.outputPath, `${JSON.stringify(receipt, null, 2)}\n`);
  }

  return receipt;
}
