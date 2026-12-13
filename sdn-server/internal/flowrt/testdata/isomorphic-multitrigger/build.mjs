// Reproducibly builds real SDK-compiled WASM flow & child fixtures for
// sdn-server/internal/flowrt/isomorphic_multitrigger_test.go using the
// space-data-module-sdk compiler:
//
//   node build.mjs /path/to/space-data-module-sdk
//
// Ephemeral ML-DSA-65 signing seeds are generated with crypto.randomBytes and
// immediately discarded; only the public keys (*.pub.hex) and signed WASM
// artifacts are written to testdata.
import { createHash, randomBytes } from "node:crypto";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const sdk = path.resolve(process.argv[2] || "");
if (!sdk || !fs.existsSync(path.join(sdk, "src/compiler/compileModule.js"))) {
  console.error("usage: node build.mjs <path-to-space-data-module-sdk>");
  process.exit(1);
}

const here = path.dirname(fileURLToPath(import.meta.url));

const { cleanupCompilation, compileModuleFromSource } = await import(
  path.join(sdk, "src/compiler/compileModule.js")
);
const { signModuleArtifact } = await import(
  path.join(sdk, "src/bundle/signing.js")
);
const { compileFlowProgram } = await import(
  path.join(sdk, "src/flow/flowCompiler.js")
);
const { normalizeManifestForSdnFlow } = await import(
  path.join(sdk, "src/flow/normalize.js")
);

const BLB_TYPE = {
  schemaName: "Blob.fbs",
  fileIdentifier: "$BLB",
  schemaVersion: "1.0.0",
  schemaHash: [0x10, 0x20, 0x30, 0x40],
  rootTypeName: "Blob",
};

const HTQ_TYPE = {
  schemaName: "HttpRequestAbi.fbs",
  fileIdentifier: "$HTQ",
  schemaVersion: "1.0.0",
  schemaHash: [0x48, 0x54, 0x51, 0x01],
  rootTypeName: "HttpRequest",
};

const HTR_TYPE = {
  schemaName: "HttpResponseAbi.fbs",
  fileIdentifier: "$HTR",
  schemaVersion: "1.0.0",
  schemaHash: [0x48, 0x54, 0x52, 0x01],
  rootTypeName: "HttpResponse",
};

function catalog() {
  const entries = [
    ["BLB", BLB_TYPE],
    ["HTQ", HTQ_TYPE],
    ["HTR", HTR_TYPE],
  ];
  return entries.map(([schemaCode, t]) => ({
    schemaCode,
    schemaName: t.schemaName,
    fileIdentifier: t.fileIdentifier,
    rootTypeName: t.rootTypeName,
    version: t.schemaVersion,
    hash: t.schemaHash.map((b) => b.toString(16).padStart(2, "0")).join(""),
    idl: "",
    files: [],
  }));
}

function fbPort(portId, typeIdentity, required) {
  return {
    portId,
    required,
    minStreams: required ? 1 : 0,
    maxStreams: 1,
    acceptedTypeSets: [
      {
        setId: `${portId}-fb`,
        allowedTypes: [{ ...typeIdentity, wireFormat: "flatbuffer" }],
      },
    ],
  };
}

function sha256Hex(bytes) {
  return createHash("sha256").update(bytes).digest("hex");
}

function randomSeedHex() {
  return randomBytes(32).toString("hex");
}

function toFlowGuestLink(comp) {
  return {
    objectBytes: comp.guestLink.objectBytes,
    metadata: {
      symbolPrefix: comp.guestLink.symbolPrefix,
      methodSymbols: comp.guestLink.methodSymbols,
      threadModel: comp.threadModel,
    },
  };
}

// Minimal self-contained C++ helpers for reading $HTQ (method/path/body) and
// encoding canonical $HTR (status=200, sorted headers, body) FlatBuffers.
const HTTP_FB_CPP_HELPERS = `
#include <stdint.h>
#include <string.h>
#include <string>
#include <vector>
#include "space_data_module_invoke.h"

static uint16_t rd_u16(const uint8_t *p) {
  return (uint16_t)p[0] | ((uint16_t)p[1] << 8);
}
static uint32_t rd_u32(const uint8_t *p) {
  return (uint32_t)p[0] | ((uint32_t)p[1] << 8) | ((uint32_t)p[2] << 16) | ((uint32_t)p[3] << 24);
}
static int32_t rd_i32(const uint8_t *p) { return (int32_t)rd_u32(p); }

static uint32_t fb_field_offset(const uint8_t *buf, uint32_t len, uint32_t tab, uint16_t voff) {
  if (tab + 4 > len) return 0;
  int32_t soff = rd_i32(buf + tab);
  int64_t vt = (int64_t)tab - (int64_t)soff;
  if (vt < 0 || (uint64_t)vt + 4 > len) return 0;
  uint16_t vt_len = rd_u16(buf + vt);
  if (voff + 2 > vt_len) return 0;
  uint16_t foff = rd_u16(buf + vt + voff);
  return foff == 0 ? 0 : tab + foff;
}

static std::string fb_read_bytes(const uint8_t *buf, uint32_t len, uint32_t tab, uint16_t voff) {
  uint32_t f = fb_field_offset(buf, len, tab, voff);
  if (f == 0 || f + 4 > len) return "";
  uint32_t vec = f + rd_u32(buf + f);
  if (vec + 4 > len) return "";
  uint32_t vlen = rd_u32(buf + vec);
  if (vec + 4 + vlen > len) return "";
  return std::string(reinterpret_cast<const char *>(buf + vec + 4), vlen);
}

struct MiniFB {
  std::vector<uint8_t> buf;
  void align(size_t a) {
    while (buf.size() % a != 0) buf.push_back(0);
  }
  uint32_t push_u16(uint16_t v) {
    align(2);
    uint32_t pos = (uint32_t)buf.size();
    buf.push_back((uint8_t)(v & 0xff));
    buf.push_back((uint8_t)((v >> 8) & 0xff));
    return pos;
  }
  uint32_t push_u32(uint32_t v) {
    align(4);
    uint32_t pos = (uint32_t)buf.size();
    for (int i = 0; i < 4; i++) buf.push_back((uint8_t)((v >> (i * 8)) & 0xff));
    return pos;
  }
  void patch_u32(uint32_t pos, uint32_t v) {
    for (int i = 0; i < 4; i++) buf[pos + i] = (uint8_t)((v >> (i * 8)) & 0xff);
  }
  void patch_i32(uint32_t pos, int32_t v) { patch_u32(pos, (uint32_t)v); }
  uint32_t push_string(const std::string &s) {
    uint32_t pos = push_u32((uint32_t)s.size());
    buf.insert(buf.end(), s.begin(), s.end());
    buf.push_back(0);
    return pos;
  }
  uint32_t push_bytes(const std::string &s) {
    uint32_t pos = push_u32((uint32_t)s.size());
    buf.insert(buf.end(), s.begin(), s.end());
    return pos;
  }
};

// Encodes a valid canonical $HTR FlatBuffer (status, 3 sorted headers, body).
static std::vector<uint8_t> encode_htr(
    uint16_t status,
    const std::string &route_id,
    const std::string &target_port,
    const std::string &body) {
  MiniFB fb;
  // Header: root uoffset (4) + file identifier "$HTR" (4)
  fb.push_u32(0);
  fb.buf.push_back('$'); fb.buf.push_back('H'); fb.buf.push_back('T'); fb.buf.push_back('R');

  // Shared vtable for HttpHeader (2 uoffset fields: name @4, value @8)
  uint32_t hdr_vt = fb.push_u16(8); // vtable_size = 8
  fb.push_u16(12);                  // table_size = 12 (soffset + 2*u32)
  fb.push_u16(4);                   // slot 0: NAME
  fb.push_u16(8);                   // slot 1: VALUE

  // Sorted by NAME: "content-type", "x-route-id", "x-target-port"
  const std::pair<std::string, std::string> hdrs[3] = {
    {"content-type", "application/octet-stream"},
    {"x-route-id", route_id},
    {"x-target-port", target_port},
  };
  uint32_t hdr_tables[3];
  for (int i = 0; i < 3; i++) {
    uint32_t name_off = fb.push_string(hdrs[i].first);
    uint32_t val_off = fb.push_string(hdrs[i].second);
    fb.align(4);
    uint32_t tab = fb.push_u32(0); // soffset to hdr_vt
    uint32_t n_slot = fb.push_u32(0);
    uint32_t v_slot = fb.push_u32(0);
    fb.patch_i32(tab, (int32_t)tab - (int32_t)hdr_vt);
    fb.patch_u32(n_slot, name_off - n_slot);
    fb.patch_u32(v_slot, val_off - v_slot);
    hdr_tables[i] = tab;
  }

  // Vector of 3 HttpHeader table offsets
  uint32_t hdr_vec = fb.push_u32(3);
  for (int i = 0; i < 3; i++) {
    uint32_t elem = fb.push_u32(0);
    fb.patch_u32(elem, hdr_tables[i] - elem);
  }

  uint32_t body_vec = fb.push_bytes(body);

  // Vtable for HttpResponse (3 populated slots: status @12, headers @4, body @8)
  uint32_t resp_vt = fb.push_u16(10); // vtable_size = 4 + 3*2 = 10
  fb.push_u16(16);                    // table_size = 16
  fb.push_u16(12);                    // slot 0: STATUS (u16 at +12)
  fb.push_u16(4);                     // slot 1: HEADERS (u32 at +4)
  fb.push_u16(8);                     // slot 2: BODY (u32 at +8)

  fb.align(4);
  uint32_t root = fb.push_u32(0);     // +0: soffset
  uint32_t h_slot = fb.push_u32(0);   // +4: HEADERS uoffset
  uint32_t b_slot = fb.push_u32(0);   // +8: BODY uoffset
  fb.push_u16(status);                // +12: STATUS
  fb.push_u16(0);                     // +14: pad

  fb.patch_i32(root, (int32_t)root - (int32_t)resp_vt);
  fb.patch_u32(h_slot, hdr_vec - h_slot);
  fb.patch_u32(b_slot, body_vec - b_slot);
  fb.patch_u32(0, root);
  return fb.buf;
}
`;

// =========================================================================
// Fixture Set 1: Mixed linked-direct + isomorphic flow (with signed CONFIG)
// =========================================================================
async function buildMixedFixture() {
  const outDir = path.join(here, "mixed");
  fs.mkdirSync(outDir, { recursive: true });

  // 1a. Isomorphic child: test.isomorphic.echo
  const childManifest = {
    pluginId: "test.isomorphic.echo",
    name: "Isomorphic Echo",
    version: "1.0.0",
    pluginFamily: "foundation",
    capabilities: [],
    externalInterfaces: [],
    invokeSurfaces: ["direct"],
    runtimeTargets: ["browser", "wasmedge"],
    sequentialJustification: {
      kind: "pure-transform",
      detail: "Minimal echo test fixture transforms one binary FlatBuffer frame per call with no internal parallelism.",
    },
    methods: [
      {
        methodId: "echo",
        displayName: "Echo",
        inputPorts: [fbPort("request", BLB_TYPE, true), fbPort("config", BLB_TYPE, false)],
        outputPorts: [fbPort("response", BLB_TYPE, false)],
        maxBatch: 1,
        drainPolicy: "single-shot",
      },
    ],
    schemasUsed: [],
    abiVersion: 1,
  };
  const childComp = await compileModuleFromSource({
    threadModel: "wasi-sequential",
    manifest: childManifest,
    language: "c++",
    catalog: catalog(),
    sourceCode: `
#include <stdint.h>
#include <vector>
#include "space_data_module_invoke.h"

static uint8_t invocation_count = 0;

extern "C" int echo(void) {
  const int32_t req_idx = plugin_find_input_index("request", 0);
  const plugin_input_frame_t *req = req_idx < 0 ? nullptr : plugin_get_input_frame((uint32_t)req_idx);
  if (!req) return 1;

  const int32_t cfg_idx = plugin_find_input_index("config", 0);
  const plugin_input_frame_t *cfg = cfg_idx < 0 ? nullptr : plugin_get_input_frame((uint32_t)cfg_idx);
  if (!cfg || !cfg->payload || cfg->payload_length != 1) return 2;

  invocation_count += 1;
  std::vector<uint8_t> out;
  out.reserve(2 + req->payload_length);
  out.push_back(cfg->payload[0]);
  out.push_back(invocation_count);
  if (req->payload && req->payload_length > 0) {
    out.insert(out.end(), req->payload, req->payload + req->payload_length);
  }
  return plugin_push_output("response", "Blob.fbs", "$BLB", out.data(), (uint32_t)out.size()) < 0 ? 3 : 0;
}
`,
  });

  const signedChild = await signModuleArtifact(childComp.wasmBytes, {
    privateKeySeedHex: randomSeedHex(),
    keyId: "test-mixed-child-signer",
    signatureScope: "publication",
  });
  await cleanupCompilation(childComp);

  const childSha256 = sha256Hex(signedChild.wasmBytes);

  // 1b. Linked-direct module: test.linked.prefix
  const linkedManifest = {
    pluginId: "test.linked.prefix",
    name: "Linked Prefix",
    version: "1.0.0",
    pluginFamily: "foundation",
    capabilities: [],
    externalInterfaces: [],
    invokeSurfaces: ["direct"],
    runtimeTargets: ["browser", "wasmedge"],
    sequentialJustification: {
      kind: "pure-transform",
      detail: "Minimal echo test fixture transforms one binary FlatBuffer frame per call with no internal parallelism.",
    },
    methods: [
      {
        methodId: "tag",
        displayName: "Tag",
        inputPorts: [fbPort("request", BLB_TYPE, true)],
        outputPorts: [fbPort("tagged", BLB_TYPE, false)],
        maxBatch: 1,
        drainPolicy: "single-shot",
      },
    ],
    schemasUsed: [],
    abiVersion: 1,
  };
  const linkedComp = await compileModuleFromSource({
    threadModel: "wasi-sequential",
    manifest: linkedManifest,
    language: "c++",
    catalog: catalog(),
    sourceCode: `
#include <stdint.h>
#include <vector>
#include "space_data_module_invoke.h"

extern "C" int tag(void) {
  const int32_t req_idx = plugin_find_input_index("request", 0);
  const plugin_input_frame_t *req = req_idx < 0 ? nullptr : plugin_get_input_frame((uint32_t)req_idx);
  if (!req) return 1;
  std::vector<uint8_t> out;
  out.reserve(1 + req->payload_length);
  out.push_back(0x5a);
  if (req->payload && req->payload_length > 0) {
    out.insert(out.end(), req->payload, req->payload + req->payload_length);
  }
  return plugin_push_output("tagged", "Blob.fbs", "$BLB", out.data(), (uint32_t)out.size()) < 0 ? 2 : 0;
}
`,
  });

  const deps = new Map([
    [
      linkedManifest.pluginId,
      {
        pluginId: linkedManifest.pluginId,
        manifest: linkedManifest,
        normalized: normalizeManifestForSdnFlow(linkedManifest),
        guestLink: toFlowGuestLink(linkedComp),
        wasmPath: "/linked/module.wasm",
      },
    ],
    [
      childManifest.pluginId,
      {
        pluginId: childManifest.pluginId,
        manifest: childManifest,
        normalized: normalizeManifestForSdnFlow(childManifest),
        guestLink: null,
        wasmPath: "/not-linked/child.wasm",
        artifactBytes: signedChild.wasmBytes,
        publisherRecord: {
          algorithm: "ml-dsa-65",
          keyId: "test-mixed-child-signer",
          publicKeyHex: signedChild.signature.publicKeyHex,
          developmentOnly: false,
        },
      },
    ],
  ]);

  const flow = {
    programId: "test.isomorphic.mixed",
    name: "Mixed linked-direct + isomorphic flow",
    version: "1.0.0",
    nodes: [
      {
        nodeId: "linked-pre",
        pluginId: linkedManifest.pluginId,
        methodId: "tag",
        kind: "transform",
        dispatchModel: "linked-direct",
      },
      {
        nodeId: "iso-a",
        pluginId: childManifest.pluginId,
        methodId: "echo",
        kind: "transform",
        dispatchModel: "isomorphic",
        config: Uint8Array.of(0xa1),
        artifact: {
          path: "child-echo.wasm",
          sha256: childSha256,
          publisher: "child-echo.pub.json",
        },
      },
      {
        nodeId: "iso-b",
        pluginId: childManifest.pluginId,
        methodId: "echo",
        kind: "transform",
        dispatchModel: "isomorphic",
        config: Uint8Array.of(0xb2),
        artifact: {
          path: "child-echo.wasm",
          sha256: childSha256,
          publisher: "child-echo.pub.json",
        },
      },
      {
        nodeId: "sink-a",
        pluginId: "test.host.sink-a",
        methodId: "collect",
        kind: "sink",
      },
      {
        nodeId: "sink-b",
        pluginId: "test.host.sink-b",
        methodId: "collect",
        kind: "sink",
      },
    ],
    edges: [
      { fromNodeId: "linked-pre", fromPortId: "tagged", toNodeId: "iso-a", toPortId: "request" },
      { fromNodeId: "iso-a", fromPortId: "response", toNodeId: "sink-a", toPortId: "response" },
      { fromNodeId: "iso-a", fromPortId: "response", toNodeId: "iso-b", toPortId: "request" },
      { fromNodeId: "iso-b", fromPortId: "response", toNodeId: "sink-b", toPortId: "response" },
    ],
    triggers: [
      { triggerId: "ingest", kind: "manual" },
      { triggerId: "config-override", kind: "manual" },
    ],
    triggerBindings: [
      { triggerId: "ingest", targetNodeId: "linked-pre", targetPortId: "request" },
      { triggerId: "config-override", targetNodeId: "iso-a", targetPortId: "request" },
      { triggerId: "config-override", targetNodeId: "iso-a", targetPortId: "config" },
    ],
    requiredPlugins: [linkedManifest.pluginId, childManifest.pluginId],
  };

  const compiledFlow = await compileFlowProgram({
    flow,
    dependencies: deps,
    catalog: catalog(),
  });
  await cleanupCompilation(linkedComp);

  const signedFlow = await signModuleArtifact(compiledFlow.wasmBytes, {
    privateKeySeedHex: randomSeedHex(),
    keyId: "test-mixed-parent-signer",
    signatureScope: "publication",
  });

  fs.writeFileSync(path.join(outDir, "child-echo.wasm"), signedChild.wasmBytes);
  fs.writeFileSync(path.join(outDir, "child-echo.pub.hex"), signedChild.signature.publicKeyHex + "\n");
  fs.writeFileSync(path.join(outDir, "mixed-flow.wasm"), signedFlow.wasmBytes);
  fs.writeFileSync(path.join(outDir, "mixed-flow.pub.hex"), signedFlow.signature.publicKeyHex + "\n");
  console.log(`mixed: child-echo.wasm=${signedChild.wasmBytes.length}B mixed-flow.wasm=${signedFlow.wasmBytes.length}B`);
}

// =========================================================================
// Fixture Set 2: Multi-trigger HTTP flow with isomorphic child in children/
// =========================================================================
async function buildMultiHTTPFixture() {
  const outDir = path.join(here, "multi-http");
  const childrenDir = path.join(outDir, "children");
  fs.mkdirSync(childrenDir, { recursive: true });

  // 2a. Isomorphic HTTP child: test.isomorphic.httpchild
  const isoHttpManifest = {
    pluginId: "test.isomorphic.httpchild",
    name: "Isomorphic HTTP Child",
    version: "1.0.0",
    pluginFamily: "foundation",
    capabilities: [],
    externalInterfaces: [],
    invokeSurfaces: ["direct"],
    runtimeTargets: ["browser", "wasmedge"],
    sequentialJustification: {
      kind: "pure-transform",
      detail: "Minimal echo test fixture transforms one binary FlatBuffer frame per call with no internal parallelism.",
    },
    methods: [
      {
        methodId: "respond_iso",
        displayName: "Respond Iso",
        inputPorts: [
          fbPort("iso_req", HTQ_TYPE, true),
          fbPort("config", BLB_TYPE, false),
        ],
        outputPorts: [fbPort("http_out", HTR_TYPE, false)],
        maxBatch: 1,
        drainPolicy: "single-shot",
      },
    ],
    schemasUsed: [],
    abiVersion: 1,
  };
  const isoHttpComp = await compileModuleFromSource({
    threadModel: "wasi-sequential",
    manifest: isoHttpManifest,
    language: "c++",
    catalog: catalog(),
    sourceCode: HTTP_FB_CPP_HELPERS + `
static std::string to_hex(const uint8_t *p, uint32_t n) {
  static const char *digits = "0123456789abcdef";
  std::string out;
  out.reserve(n * 2);
  for (uint32_t i = 0; i < n; i++) {
    out.push_back(digits[(p[i] >> 4) & 0xf]);
    out.push_back(digits[p[i] & 0xf]);
  }
  return out;
}

extern "C" int respond_iso(void) {
  const int32_t req_idx = plugin_find_input_index("iso_req", 0);
  const plugin_input_frame_t *req = req_idx < 0 ? nullptr : plugin_get_input_frame((uint32_t)req_idx);
  if (!req || !req->payload || req->payload_length < 8) return 1;

  const int32_t cfg_idx = plugin_find_input_index("config", 0);
  const plugin_input_frame_t *cfg = cfg_idx < 0 ? nullptr : plugin_get_input_frame((uint32_t)cfg_idx);
  if (!cfg || !cfg->payload || cfg->payload_length == 0) return 2;

  uint32_t root = rd_u32(req->payload);
  std::string method = fb_read_bytes(req->payload, req->payload_length, root, 4);
  std::string rpath = fb_read_bytes(req->payload, req->payload_length, root, 6);
  std::string rbody = fb_read_bytes(req->payload, req->payload_length, root, 12);
  std::string port_name = req->port_id ? req->port_id : "";

  std::string body = "iso|" + method + "|" + rpath + "|cfg=" + to_hex(cfg->payload, cfg->payload_length) + "|" + rbody;
  std::vector<uint8_t> htr = encode_htr(200, "iso", port_name, body);
  return plugin_push_output("http_out", "HttpResponseAbi.fbs", "$HTR", htr.data(), (uint32_t)htr.size()) < 0 ? 3 : 0;
}
`,
  });

  const signedIsoHttp = await signModuleArtifact(isoHttpComp.wasmBytes, {
    privateKeySeedHex: randomSeedHex(),
    keyId: "test-http-child-signer",
    signatureScope: "publication",
  });
  await cleanupCompilation(isoHttpComp);

  const isoHttpSha = sha256Hex(signedIsoHttp.wasmBytes);

  // 2b. Linked-direct HTTP route handlers: test.http.router
  const routerManifest = {
    pluginId: "test.http.router",
    name: "HTTP Multi-Trigger Router",
    version: "1.0.0",
    pluginFamily: "foundation",
    capabilities: [],
    externalInterfaces: [],
    invokeSurfaces: ["direct"],
    runtimeTargets: ["browser", "wasmedge"],
    sequentialJustification: {
      kind: "pure-transform",
      detail: "Minimal echo test fixture transforms one binary FlatBuffer frame per call with no internal parallelism.",
    },
    methods: [
      {
        methodId: "handle_alpha",
        displayName: "Handle Alpha",
        inputPorts: [fbPort("alpha_req", HTQ_TYPE, true)],
        outputPorts: [fbPort("http_out", HTR_TYPE, false)],
        maxBatch: 1,
        drainPolicy: "single-shot",
      },
      {
        methodId: "handle_beta",
        displayName: "Handle Beta",
        inputPorts: [fbPort("beta_req", HTQ_TYPE, true)],
        outputPorts: [fbPort("http_out", HTR_TYPE, false)],
        maxBatch: 1,
        drainPolicy: "single-shot",
      },
    ],
    schemasUsed: [],
    abiVersion: 1,
  };
  const routerComp = await compileModuleFromSource({
    threadModel: "wasi-sequential",
    manifest: routerManifest,
    language: "c++",
    catalog: catalog(),
    sourceCode: HTTP_FB_CPP_HELPERS + `
static int respond_route(const char *port_id, const char *route_id) {
  const int32_t req_idx = plugin_find_input_index(port_id, 0);
  const plugin_input_frame_t *req = req_idx < 0 ? nullptr : plugin_get_input_frame((uint32_t)req_idx);
  if (!req || !req->payload || req->payload_length < 8) return 1;
  uint32_t root = rd_u32(req->payload);
  std::string method = fb_read_bytes(req->payload, req->payload_length, root, 4);
  std::string rpath = fb_read_bytes(req->payload, req->payload_length, root, 6);
  std::string rbody = fb_read_bytes(req->payload, req->payload_length, root, 12);
  std::string actual_port = req->port_id ? req->port_id : "";

  std::string body = std::string(route_id) + "|" + method + "|" + rpath + "|" + rbody;
  std::vector<uint8_t> htr = encode_htr(200, route_id, actual_port, body);
  return plugin_push_output("http_out", "HttpResponseAbi.fbs", "$HTR", htr.data(), (uint32_t)htr.size()) < 0 ? 2 : 0;
}

extern "C" int handle_alpha(void) { return respond_route("alpha_req", "alpha"); }
extern "C" int handle_beta(void) { return respond_route("beta_req", "beta"); }
`,
  });

  const deps = new Map([
    [
      routerManifest.pluginId,
      {
        pluginId: routerManifest.pluginId,
        manifest: routerManifest,
        normalized: normalizeManifestForSdnFlow(routerManifest),
        guestLink: toFlowGuestLink(routerComp),
        wasmPath: "/linked/router.wasm",
      },
    ],
    [
      isoHttpManifest.pluginId,
      {
        pluginId: isoHttpManifest.pluginId,
        manifest: isoHttpManifest,
        normalized: normalizeManifestForSdnFlow(isoHttpManifest),
        guestLink: null,
        wasmPath: "/not-linked/httpchild.wasm",
        artifactBytes: signedIsoHttp.wasmBytes,
        publisherRecord: {
          algorithm: "ml-dsa-65",
          keyId: "test-http-child-signer",
          publicKeyHex: signedIsoHttp.signature.publicKeyHex,
          developmentOnly: false,
        },
      },
    ],
  ]);

  const flow = {
    programId: "test.http.multitrigger",
    name: "Multi-Trigger HTTP + Isomorphic Flow",
    version: "1.0.0",
    nodes: [
      {
        nodeId: "node-alpha",
        pluginId: routerManifest.pluginId,
        methodId: "handle_alpha",
        kind: "transform",
        dispatchModel: "linked-direct",
      },
      {
        nodeId: "node-beta",
        pluginId: routerManifest.pluginId,
        methodId: "handle_beta",
        kind: "transform",
        dispatchModel: "linked-direct",
      },
      {
        nodeId: "node-iso",
        pluginId: isoHttpManifest.pluginId,
        methodId: "respond_iso",
        kind: "transform",
        dispatchModel: "isomorphic",
        config: Uint8Array.of(0xde, 0xad),
        artifact: {
          path: "children/test.isomorphic.httpchild.wasm",
          sha256: isoHttpSha,
          publisher: "http-child.pub.json",
        },
      },
      {
        nodeId: "http-egress",
        pluginId: "test.http.egress",
        methodId: "respond",
        kind: "sink",
      },
    ],
    edges: [
      { fromNodeId: "node-alpha", fromPortId: "http_out", toNodeId: "http-egress", toPortId: "response" },
      { fromNodeId: "node-beta", fromPortId: "http_out", toNodeId: "http-egress", toPortId: "response" },
      { fromNodeId: "node-iso", fromPortId: "http_out", toNodeId: "http-egress", toPortId: "response" },
    ],
    triggers: [
      { triggerId: "trig-alpha", kind: "http-request", method: "GET", httpPath: "/alpha" },
      { triggerId: "trig-beta", kind: "http-request", method: "POST", httpPath: "/beta/{id}" },
      { triggerId: "trig-iso", kind: "http-request", method: "GET", httpPath: "/iso" },
    ],
    triggerBindings: [
      { triggerId: "trig-alpha", targetNodeId: "node-alpha", targetPortId: "alpha_req" },
      { triggerId: "trig-beta", targetNodeId: "node-beta", targetPortId: "beta_req" },
      { triggerId: "trig-iso", targetNodeId: "node-iso", targetPortId: "iso_req" },
    ],
    requiredPlugins: [routerManifest.pluginId, isoHttpManifest.pluginId],
  };

  const compiledFlow = await compileFlowProgram({
    flow,
    dependencies: deps,
    catalog: catalog(),
  });
  await cleanupCompilation(routerComp);

  const signedFlow = await signModuleArtifact(compiledFlow.wasmBytes, {
    privateKeySeedHex: randomSeedHex(),
    keyId: "test-http-parent-signer",
    signatureScope: "publication",
  });

  // Write bundle layout: runtime.wasm + flow.json + children/<pluginId>.wasm
  fs.writeFileSync(path.join(outDir, "runtime.wasm"), signedFlow.wasmBytes);
  fs.writeFileSync(path.join(outDir, "runtime.pub.hex"), signedFlow.signature.publicKeyHex + "\n");
  fs.writeFileSync(
    path.join(childrenDir, "test.isomorphic.httpchild.wasm"),
    signedIsoHttp.wasmBytes,
  );
  fs.writeFileSync(
    path.join(outDir, "http-child.pub.hex"),
    signedIsoHttp.signature.publicKeyHex + "\n",
  );
  // Write clean flow.json topology for httpmount.go (triggers + triggerBindings;
  // deliberately omit nodes[].artifact so httpmount.go exercises children/ auto-discovery too!)
  const bundleFlowJSON = {
    programId: flow.programId,
    name: flow.name,
    version: flow.version,
    triggers: flow.triggers,
    triggerBindings: flow.triggerBindings,
  };
  fs.writeFileSync(
    path.join(outDir, "flow.json"),
    JSON.stringify(bundleFlowJSON, null, 2) + "\n",
  );
  console.log(
    `multi-http: runtime.wasm=${signedFlow.wasmBytes.length}B httpchild=${signedIsoHttp.wasmBytes.length}B`,
  );
}

await buildMixedFixture();
await buildMultiHTTPFixture();
process.exit(0);
