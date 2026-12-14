#!/usr/bin/env node
// com.spaceaware.ai-assistant entitlement E2E (stack #1665/#2283; owner 2026-12-14): the console assistant's
// harness and calling code is encrypted and delivered only through the interactive $LCH/$LPF/$LGR grants system
// (static /artifacts/open-grant/ disabled via open_grant_artifact: false). For now any authenticated account
// proving its account key (catalog allowed_xpubs: ["*"]) may request; anonymous/unauthenticated requests are refused.
//
// A loopback node runs the typed licensing WASM and the policy file that ships to the fleet
// (deployment/license/grant-policy.json). Every publish goes through the real `spacedatanetwork plugins publish-orbpro`
// CLI, signed by a throwaway admin. Every request goes through OrbPro's deliverModuleBytesOverSdn with sdn-js (what
// the console's protectedDelivery.ts drives), with throwaway secp256k1 account keys proving fresh session keys
// exactly as the wallet's signModuleDeliveryKey does. It proves:
//   policy   deployment/license/grant-policy.json resolves com.spaceaware.ai-assistant to allowlist with
//            open_grant_artifact: false (403 no-store on /artifacts/open-grant/...) and keeps
//            com.digitalarsenal.closed.rpo-engagement-guidance pinned to a named-account allowlist;
//            an empty allowlist row for ai-assistant and an open row for the pinned RPO module are refused at boot;
//            pinned-rule publishes declaring open, listing "*" or listing nobody are refused;
//            a publish listing 64-hex sign-in keys is refused;
//   publish  com.spaceaware.ai-assistant published with --grant-policy allowlist --allowed-xpub "*" lands as
//            application/wasm+encrypted;
//   refuse   an anonymous/unauthenticated request gets no bytes; /artifacts/open-grant/ returns 403 no-store with
//            zero key leakage; the node serves no plaintext artifact over HTTP (404);
//   grant    any fresh authenticated account proving its account key gets the encrypted artifact (no plaintext
//            string of the module in it), decrypts it to the exact module bytes, instantiates it and gets a
//            FlatBuffers MCFG answer to ai_query describe.
//
// Usage: node scripts/ai-assistant-entitlement.e2e.mjs
// Env:
//   AI_ASSISTANT_WASM  the real signed module (closed-modules packages/ai-assistant/dist/isomorphic/module.wasm).
//                      Unset: a minimal fixture with the same ABI subset (ai_abi_version, ai_alloc, ai_free, ai_query
//                      describe -> MCFG), signed here with a throwaway Ed25519 key.
//   AI_ASSISTANT_SIGNER_PUBKEY  hex ML-DSA-65 key the real module must verify against (default: the module SDK's
//                      committed test key SDK_TEST_SIGNER_PUBLIC_KEY_HEX, which signs every module until go-live).
//   LICENSING_WASM     typed licensing/core module.wasm (default ../space-data-network-modules/licensing/core/...).
//   ORBPRO_ROOT        an OrbPro checkout with node_modules (default ../OrbPro): the delivery client.
//   SDN_JS             sdn-js index.mjs (default sdn-js/dist/index.mjs; `npm --prefix sdn-js run build`).
//   NODE_BIN           a prebuilt node binary (default: built from this checkout with scripts/go-with-wasmedge.sh).
//   E2E_TMP            scratch parent (default /Volumes/ramdisk when mounted, else the OS temp dir).
// Exit 0 when every check passes, 1 when one fails, 2 when the environment is missing something.
import { spawn, spawnSync } from "node:child_process";
import crypto from "node:crypto";
import fs from "node:fs";
import { createRequire } from "node:module";
import os from "node:os";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

const REPO = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const MODULE_ID = "com.spaceaware.ai-assistant";
const PINNED_MODULE_ID = "com.digitalarsenal.closed.rpo-engagement-guidance";
const ORIGIN = "http://localhost";
const DOMAIN = new URL(ORIGIN).hostname;
/** The three keys the owner gave on 2026-12-05 for this module's allowed_xpubs (public keys, 64 hex). */
const OWNER_KEYS_AS_GIVEN = [
  "44c4df446b575f440c19bdc2fb9c78235a2fab1c32cbc1f4070debad0664abb4",
  "a1a1c063f56e4dbf279f9112c986e65df3e217e13e4ea54c9c22ea9c581d7700",
  "1f5e5c3d1fd72ffd4197e37e3587841159d186d6cd1f87b51d4ad09dac54ffcc",
];
// An empty bootstrap list falls back to the public peers: a test node gets this parked, undialable one instead.
const PARKED_BOOTSTRAP = "/ip4/127.0.0.1/tcp/9/p2p/16Uiu2HAmGjaPxkWFSXBbmhs9K5x1Zo6euJw95VjS6Jj2bcPpYr2U";
// macOS: the node and the CLI run with every non-loopback connection denied.
const SANDBOX = fs.existsSync("/usr/bin/sandbox-exec")
  ? ["/usr/bin/sandbox-exec", "-p", '(version 1)(allow default)(deny network-outbound)(allow network-outbound (remote ip "localhost:*"))(allow network-outbound (remote unix-socket))']
  : [];
const sandboxed = (bin, args) => (SANDBOX.length ? [SANDBOX[0], [...SANDBOX.slice(1), bin, ...args]] : [bin, args]);

class EnvError extends Error {}
const results = [];
function check(name, pass, detail = "") {
  results.push({ name, pass: Boolean(pass) });
  console.log(`${pass ? "PASS" : "FAIL"} ${name}${detail ? ` - ${detail}` : ""}`);
}
const sha256 = (bytes) => crypto.createHash("sha256").update(bytes).digest("hex");
const firstLine = (e) => String(e?.message ?? e).replace(/\s+/g, " ").slice(0, 240);
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

function requireFile(file, what) {
  if (!file || !fs.existsSync(file)) throw new EnvError(`${what} not found at ${file}`);
  return file;
}

// ---- dependencies: the module SDK and flatbuffers come from sdn-js's install ---------------------------------
const sdnJsRequire = createRequire(path.join(REPO, "sdn-js", "package.json"));
const fromSdnJs = (spec) => import(pathToFileURL(sdnJsRequire.resolve(spec)).href);

async function loadDeps() {
  const [compiler, bundle, transport, flatbuffers] = await Promise.all([
    fromSdnJs("space-data-module-sdk/compiler"),
    fromSdnJs("space-data-module-sdk/bundle"),
    fromSdnJs("space-data-module-sdk/transport"),
    fromSdnJs("flatbuffers"),
  ]);
  const runtimeDir = path.join(path.dirname(sdnJsRequire.resolve("space-data-module-sdk/compiler")), "..", "generated", "runtime", "sdn", "runtime");
  const gen = async (name) => (await import(pathToFileURL(path.join(runtimeDir, `${name}.js`)).href))[name];
  return {
    protectModuleArtifact: compiler.protectModuleArtifact,
    signModuleArtifact: bundle.signModuleArtifact,
    verifyModuleArtifact: bundle.verifyModuleArtifact,
    SDK_TEST_SIGNER_PUBLIC_KEY_HEX: bundle.SDK_TEST_SIGNER_PUBLIC_KEY_HEX,
    generateX25519Mlkem768Keypair: transport.generateX25519Mlkem768Keypair,
    extractPublicationRecordCollection: transport.extractPublicationRecordCollection,
    stripPublicationRecordCollection: transport.stripPublicationRecordCollection,
    flatbuffers,
    ConfigEntry: await gen("ConfigEntry"),
    ConfigTable: await gen("ConfigTable"),
    ModuleConfig: await gen("ModuleConfig"),
    KIND: await gen("configValueKind"),
  };
}

// ---- MCFG: the module SDK's sdn.runtime ModuleConfig, the ABI's values ---------------------------------------
function mcfg(deps) {
  const { flatbuffers, ConfigEntry, ConfigTable, ModuleConfig, KIND } = deps;
  function entryOf(b, key, v) {
    if (typeof v === "number") { const k = b.createString(key); return ConfigEntry.createConfigEntry(b, k, KIND.Number, 0, v, false, 0, 0, 0); }
    if (typeof v === "string") { const k = b.createString(key); const s = b.createString(v); return ConfigEntry.createConfigEntry(b, k, KIND.String, s, 0, false, 0, 0, 0); }
    if (v && typeof v === "object") {
      const table = ConfigTable.createConfigTable(b, ConfigTable.createEntriesVector(b, entriesOf(b, v)));
      const k = b.createString(key);
      return ConfigEntry.createConfigEntry(b, k, KIND.TableList, 0, 0, false, 0, 0, ConfigEntry.createTablesVector(b, [table]));
    }
    throw new Error(`no ModuleConfig value for ${typeof v}`);
  }
  const entriesOf = (b, o) => Object.keys(o).map((key) => entryOf(b, key, o[key]));
  function valueOf(e) {
    switch (e.KIND()) {
      case KIND.String: return e.STRING_VALUE();
      case KIND.Number: return e.NUMBER_VALUE();
      case KIND.Bool: return e.BOOL_VALUE();
      case KIND.StringList: return Array.from({ length: e.stringsLength() }, (_, i) => e.STRINGS(i));
      case KIND.NumberList: return Array.from({ length: e.numbersLength() }, (_, i) => e.NUMBERS(i));
      case KIND.TableList: {
        const tables = Array.from({ length: e.tablesLength() }, (_, i) => e.TABLES(i));
        if (e.BOOL_VALUE()) return tables.map((t) => (t.entriesLength() ? valueOf(t.ENTRIES(0)) : null));
        return tables.length === 1 ? objectOf(tables[0]) : tables.map(objectOf);
      }
      default: throw new Error(`unknown ModuleConfig kind ${e.KIND()}`);
    }
  }
  function objectOf(t) {
    const out = {};
    for (let i = 0; i < t.entriesLength(); i += 1) { const e = t.ENTRIES(i); out[e.KEY()] = valueOf(e); }
    return out;
  }
  return {
    encode(object) {
      const b = new flatbuffers.Builder(1024);
      ModuleConfig.finishModuleConfigBuffer(b, ModuleConfig.createModuleConfig(b, ModuleConfig.createEntriesVector(b, entriesOf(b, object))));
      return b.asUint8Array().slice();
    },
    decode(bytes) {
      const bb = new flatbuffers.ByteBuffer(bytes);
      if (!ModuleConfig.bufferHasIdentifier(bb)) throw new Error(`not an MCFG buffer (${Buffer.from(bytes.subarray(4, 8)).toString("latin1")})`);
      return objectOf(ModuleConfig.getRootAsModuleConfig(bb));
    },
  };
}

// ---- the fixture module: the ABI subset the check calls, hand-assembled -------------------------------------
const uleb = (n) => { const out = []; do { let b = n & 0x7f; n >>>= 7; if (n) b |= 0x80; out.push(b); } while (n); return out; };
const sleb = (n) => { const out = []; for (;;) { const b = n & 0x7f; n >>= 7; if ((n === 0 && !(b & 0x40)) || (n === -1 && (b & 0x40))) { out.push(b); return out; } out.push(b | 0x80); } };
const vec = (items) => [...uleb(items.length), ...items.flat()];
const name = (s) => { const b = [...Buffer.from(s, "utf8")]; return [...uleb(b.length), ...b]; };
const section = (id, body) => [id, ...uleb(body.length), ...body];

function fixtureWasm(describeBytes, secretText) {
  const RESULT = 1024;
  const SECRET = RESULT + describeBytes.length + 64;
  const T_V = [0x60, 0, 0], T_I = [0x60, 0, 1, 0x7f], T_I_I = [0x60, 1, 0x7f, 1, 0x7f], T_I_V = [0x60, 1, 0x7f, 0], T_II_I = [0x60, 2, 0x7f, 0x7f, 1, 0x7f];
  const fns = [
    ["_initialize", 0, [0x0b]],
    ["ai_abi_version", 1, [0x41, ...sleb(2), 0x0b]],
    ["ai_alloc", 2, [0x41, ...sleb(32768), 0x0b]],
    ["ai_free", 3, [0x0b]],
    ["ai_query", 4, [0x41, 0, 0x0b]],
    ["ai_result_ptr", 1, [0x41, ...sleb(RESULT), 0x0b]],
    ["ai_result_len", 1, [0x41, ...sleb(describeBytes.length), 0x0b]],
  ];
  const body = (code) => { const b = [0, ...code]; return [...uleb(b.length), ...b]; };
  const data = (offset, bytes) => [0, 0x41, ...sleb(offset), 0x0b, ...uleb(bytes.length), ...bytes];
  return Uint8Array.from([
    0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
    ...section(1, vec([T_V, T_I, T_I_I, T_I_V, T_II_I])),
    ...section(3, vec(fns.map(([, t]) => [t]))),
    ...section(5, vec([[0x00, 2]])),
    ...section(7, vec([[...name("memory"), 0x02, 0], ...fns.map(([n], i) => [...name(n), 0x00, ...uleb(i)])])),
    ...section(10, vec(fns.map(([, , code]) => body(code)))),
    ...section(11, vec([data(RESULT, [...describeBytes]), data(SECRET, [...Buffer.from(secretText, "utf8")])])),
  ]);
}

function ed25519FromSeed(seed) {
  const key = crypto.createPrivateKey({ key: Buffer.concat([Buffer.from("302e020100300506032b657004220420", "hex"), seed]), format: "der", type: "pkcs8" });
  return crypto.createPublicKey(key).export({ format: "der", type: "spki" }).subarray(-32).toString("hex");
}

/** Printable runs of the plaintext, longest first: the harness text a leak would carry. */
function plaintextStrings(bytes, min = 24, max = 4000) {
  const found = new Set();
  let start = -1;
  for (let i = 0; i <= bytes.length; i += 1) {
    const c = i < bytes.length ? bytes[i] : 0;
    const printable = c >= 0x20 && c < 0x7f;
    if (printable && start < 0) start = i;
    if (!printable && start >= 0) {
      if (i - start >= min) found.add(Buffer.from(bytes.subarray(start, i)).toString("latin1"));
      start = -1;
    }
  }
  return [...found].sort((a, b) => b.length - a.length).slice(0, max);
}

// ---- accounts: a throwaway secp256k1 account key proving a session key, as the wallet does -----------------
function base58(buf) {
  const A = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz";
  let n = BigInt(`0x${buf.toString("hex")}`);
  let s = "";
  while (n > 0n) { s = A[Number(n % 58n)] + s; n /= 58n; }
  for (const b of buf) { if (b !== 0) break; s = `1${s}`; }
  return s;
}
function throwawayAccount() {
  const { privateKey, publicKey } = crypto.generateKeyPairSync("ec", { namedCurve: "secp256k1" });
  const jwk = publicKey.export({ format: "jwk" });
  const x = Buffer.from(jwk.x, "base64url");
  const y = Buffer.from(jwk.y, "base64url");
  const compressed = Buffer.concat([Buffer.from([y[31] & 1 ? 3 : 2]), x]);
  const body = Buffer.concat([Buffer.from("0488b21e", "hex"), Buffer.from([3]), crypto.randomBytes(4), Buffer.from("80000000", "hex"), crypto.randomBytes(32), compressed]);
  const dsha = (b) => crypto.createHash("sha256").update(crypto.createHash("sha256").update(b).digest()).digest();
  const xpub = base58(Buffer.concat([body, dsha(body).subarray(0, 4)]));
  return {
    xpub,
    prove(identity) {
      const session = Buffer.from(identity.signingKey.publicKey).toString("hex");
      const expires = Math.floor(Date.now() / 1000) + 3600;
      const statement = `sdn-module-delivery-key/2\nml-dsa-65:${session}\nxpub:${xpub}\norigin:${ORIGIN}\nexpires:${expires}\n`;
      identity.moduleDeliveryKeyProof = {
        keyPath: "m/44'/0'/0'", accountXpub: xpub, publicKeyHex: compressed.toString("hex"),
        signedPayloadHex: Buffer.from(statement).toString("hex"),
        signatureHex: crypto.sign("sha256", Buffer.from(statement), { key: privateKey, dsaEncoding: "der" }).toString("hex"),
        algorithm: "secp256k1", encoding: "der",
      };
      return identity;
    },
  };
}

// ---- the node --------------------------------------------------------------------------------------------------
function run(cmd, args, opts = {}) {
  const r = spawnSync(cmd, args, { encoding: "utf8", maxBuffer: 64 << 20, ...opts });
  return { status: r.status, out: `${r.stdout ?? ""}${r.stderr ?? ""}` };
}

function freePort() {
  const r = spawnSync("python3", ["-c", "import socket;s=socket.socket();s.bind(('127.0.0.1',0));print(s.getsockname()[1]);s.close()"], { encoding: "utf8" });
  return Number(r.stdout.trim());
}

async function main() {
  const licensingWasm = requireFile(process.env.LICENSING_WASM || path.resolve(REPO, "../space-data-network-modules/licensing/core/dist/isomorphic/module.wasm"), "licensing WASM (LICENSING_WASM)");
  const orbproRoot = path.resolve(process.env.ORBPRO_ROOT || path.resolve(REPO, "../OrbPro"));
  requireFile(path.join(orbproRoot, "packages/orbpro-integration/comms/sdnRfModuleDelivery.js"), "OrbPro delivery client (ORBPRO_ROOT)");
  const sdnJsFile = requireFile(path.resolve(process.env.SDN_JS || path.join(REPO, "sdn-js/dist/index.mjs")), "sdn-js build (SDN_JS)");
  const walletWasm = requireFile(path.join(REPO, "sdn-server/internal/wasm/hd-wallet-wasi.wasm"), "hd-wallet WASI module");
  const realModule = process.env.AI_ASSISTANT_WASM ? requireFile(path.resolve(process.env.AI_ASSISTANT_WASM), "AI_ASSISTANT_WASM") : null;

  const scratchParent = process.env.E2E_TMP || (fs.existsSync("/Volumes/ramdisk") ? "/Volumes/ramdisk" : os.tmpdir());
  const work = fs.mkdtempSync(path.join(scratchParent, "ai-assistant-entitlement-"));
  let daemon = null;
  let orbpro = null;
  try {
    const deps = await loadDeps();
    const codec = mcfg(deps);

    // 1. The module plaintext: the real signed module, or the fixture signed with a throwaway key.
    let signedBytes, signerPubkey, secretStrings, version;
    if (realModule) {
      signedBytes = new Uint8Array(fs.readFileSync(realModule));
      signerPubkey = process.env.AI_ASSISTANT_SIGNER_PUBKEY || deps.SDK_TEST_SIGNER_PUBLIC_KEY_HEX;
      version = "0.1.0";
    } else {
      version = "0.1.0";
      const secret = "FIXTURE SYSTEM PROMPT: the assistant harness text that must never leave the node in plaintext.";
      const wasm = fixtureWasm(codec.encode({ abiVersion: 2, module: { id: MODULE_ID, version } }), secret);
      const seed = crypto.randomBytes(32);
      const signed = await deps.signModuleArtifact(wasm, { privateKeySeedHex: seed.toString("hex"), keyId: "ai-assistant-e2e-throwaway" });
      signerPubkey = signed.signature.publicKeyHex;
      signedBytes = new Uint8Array(signed.wasmBytes);
      seed.fill(0);
    }
    const signature = await deps.verifyModuleArtifact(signedBytes, { trustedPublicKeys: [signerPubkey], requireSignature: true });
    const loadable = deps.stripPublicationRecordCollection(signedBytes);
    secretStrings = plaintextStrings(loadable);
    console.log(`[e2e] module: ${realModule ? `real ${realModule}` : "fixture"}; ${signedBytes.length} bytes signed (sha256 ${sha256(signedBytes).slice(0, 16)}…), ${loadable.length} loadable (sha256 ${sha256(loadable).slice(0, 16)}…), ${secretStrings.length} plaintext strings of 24+ characters`);
    check("module/signature-verifies", signature.verified === true, `keyId ${signature.keyId}`);

    // 1.5. Verify the fleet deployment/license/grant-policy.json rules before booting.
    const fleetPolicy = JSON.parse(fs.readFileSync(path.join(REPO, "deployment/license/grant-policy.json"), "utf8"));
    const aiPolicyRule = (fleetPolicy.modules || []).find((r) => r.match === "com.spaceaware.ai-assistant*");
    check(
      "policy/fleet-ai-assistant-rule",
      Boolean(aiPolicyRule) && aiPolicyRule.policy === "allowlist" && aiPolicyRule.open_grant_artifact === false && !aiPolicyRule.pinned,
      JSON.stringify(aiPolicyRule ?? null),
    );
    const pinnedPolicyRule = (fleetPolicy.modules || []).find((r) => r.match === PINNED_MODULE_ID);
    check(
      "policy/fleet-rpo-pinned-rule",
      Boolean(pinnedPolicyRule) && pinnedPolicyRule.policy === "allowlist" && pinnedPolicyRule.pinned === true,
      JSON.stringify(pinnedPolicyRule ?? null),
    );

    // 2. The encrypted artifacts and keys, as a publish-orbpro plugin root (ai-assistant + pinned RPO fixture).
    const stage = path.join(work, "stage");
    fs.mkdirSync(stage, { recursive: true, mode: 0o700 });
    const keypair = await deps.generateX25519Mlkem768Keypair();
    const aiKeyHex = Buffer.from(keypair.privateKey).toString("hex");
    const manifest = { pluginId: MODULE_ID, name: "SpaceAware AI Assistant Harness", version, pluginFamily: "analysis", methods: [], capabilities: [], invokeSurfaces: ["direct"], runtimeTargets: ["browser", "wasmedge"], externalInterfaces: [] };
    const protectedArtifact = await deps.protectModuleArtifact({ manifest, wasmBytes: signedBytes, recipientPublicKeyHex: Buffer.from(keypair.publicKey).toString("hex"), singleFileBundle: true, artifactId: "ai-assistant", programId: MODULE_ID });
    const encrypted = Buffer.from(protectedArtifact.protectedArtifactBytes);
    fs.writeFileSync(path.join(stage, "ai-assistant.wasm.enc"), encrypted, { mode: 0o600 });
    fs.writeFileSync(path.join(stage, "ai-assistant.key"), aiKeyHex, { mode: 0o600 });
    const row = { id: MODULE_ID, version, required_scope: "orbpro.default", encrypted_path: "ai-assistant.wasm.enc", key_path: "ai-assistant.key", content_type: "application/wasm+encrypted", max_grant_timeout_ms: 300000 }; // the console asks for 300 s (OrbPro DEFAULT_REQUESTED_TIMEOUT_MS)

    const pinnedVersion = "0.1.0";
    const pinnedKeypair = await deps.generateX25519Mlkem768Keypair();
    const pinnedManifest = { pluginId: PINNED_MODULE_ID, name: "RPO Engagement Guidance (Pinned Fixture)", version: pinnedVersion, pluginFamily: "analysis", methods: [], capabilities: [], invokeSurfaces: ["direct"], runtimeTargets: ["browser", "wasmedge"], externalInterfaces: [] };
    const pinnedWasm = fixtureWasm(codec.encode({ abiVersion: 2, module: { id: PINNED_MODULE_ID, version: pinnedVersion } }), "PINNED FIXTURE");
    const pinnedProtected = await deps.protectModuleArtifact({ manifest: pinnedManifest, wasmBytes: pinnedWasm, recipientPublicKeyHex: Buffer.from(pinnedKeypair.publicKey).toString("hex"), singleFileBundle: true, artifactId: "rpo-guidance", programId: PINNED_MODULE_ID });
    fs.writeFileSync(path.join(stage, "rpo-guidance.wasm.enc"), Buffer.from(pinnedProtected.protectedArtifactBytes), { mode: 0o600 });
    fs.writeFileSync(path.join(stage, "rpo-guidance.key"), Buffer.from(pinnedKeypair.privateKey).toString("hex"), { mode: 0o600 });
    const pinnedRow = { id: PINNED_MODULE_ID, version: pinnedVersion, required_scope: "orbpro.default", encrypted_path: "rpo-guidance.wasm.enc", key_path: "rpo-guidance.key", content_type: "application/wasm+encrypted", max_grant_timeout_ms: 300000 };
    fs.writeFileSync(path.join(stage, "catalog.json"), `${JSON.stringify({ plugins: [row, pinnedRow] }, null, 2)}\n`, { mode: 0o600 });

    // 3. The node: its plugin root holds the fleet policy file plus:
    //    - an unentitled (empty allowed_xpubs) row for ai-assistant (must fail closed at boot),
    //    - a hand-edited grant_policy=open row for pinned RPO guidance (must be refused at boot).
    const data = path.join(work, "data");
    const pluginRoot = path.join(data, "license", "plugins");
    fs.mkdirSync(pluginRoot, { recursive: true, mode: 0o700 });
    fs.copyFileSync(path.join(REPO, "deployment/license/grant-policy.json"), path.join(pluginRoot, "grant-policy.json"));
    for (const f of ["ai-assistant.wasm.enc", "ai-assistant.key", "rpo-guidance.wasm.enc", "rpo-guidance.key"]) {
      fs.copyFileSync(path.join(stage, f), path.join(pluginRoot, f));
    }
    fs.writeFileSync(path.join(pluginRoot, "catalog.json"), `${JSON.stringify({ plugins: [row, { ...pinnedRow, grant_policy: "open" }] }, null, 2)}\n`, { mode: 0o600 });

    // The licensing module's sensitive capabilities, approved for its content hash as the operator does.
    const licensingBytes = fs.readFileSync(licensingWasm);
    const licensingHash = sha256(stripTrailer(licensingBytes));
    fs.mkdirSync(path.join(data, "modules"), { recursive: true });
    const approvedAt = new Date().toISOString();
    fs.writeFileSync(path.join(data, "modules", "capability_policy.json"), `${JSON.stringify({
      version: 1,
      approvals: ["ipfs", "protocol_dial", "wallet_sign"].map((capability) => ({ module_hash: licensingHash, capability, plugin_id: "licensing", approved_at: approvedAt, approved_by: "ai-assistant-entitlement-e2e", note: "fixture" })),
    }, null, 2)}\n`, { mode: 0o600 });

    const nodeBin = process.env.NODE_BIN ? requireFile(path.resolve(process.env.NODE_BIN), "NODE_BIN") : buildNode(work);
    const adminPort = freePort();
    const config = path.join(work, "config.yaml");
    fs.writeFileSync(config, [
      "mode: full",
      "network:",
      "  listen:",
      "    - /ip4/127.0.0.1/tcp/0",
      "    - /ip4/127.0.0.1/tcp/0/ws",
      "  bootstrap:",
      `    - ${PARKED_BOOTSTRAP}`,
      "  edge_relays: []",
      "  enable_relay: false",
      "storage:",
      `  path: "${data}"`,
      "  max_size: 1GB",
      "peers:",
      "  strict_mode: false",
      "  enable_dht: false",
      "  enable_mdns: false",
      "admin:",
      "  enabled: true",
      `  listen_addr: "127.0.0.1:${adminPort}"`,
      "  require_auth: true",
      "  tls_mode: disabled",
      // Kubo's RPC API and gateway on free loopback ports: another node on this box may hold the defaults.
      `  ipfs_api_url: "http://127.0.0.1:${freePort()}"`,
      `  ipfs_gateway_url: "http://127.0.0.1:${freePort()}"`,
      "update:",
      "  enabled: false",
      "setup:",
      `  data_path: "${data}"`,
      "",
    ].join("\n"));
    const env = { ...process.env, HOME: work, HD_WALLET_WASM_PATH: walletWasm, ORBPRO_LICENSING_WASM_PATH: licensingWasm };

    // A throwaway node root, also the publishing admin. The phrase stays in the scratch dir and is never printed.
    const sdnJs = await import(pathToFileURL(sdnJsFile).href);
    if (typeof sdnJs.initHDWallet === "function") await sdnJs.initHDWallet();
    const phraseFile = path.join(work, "node-mnemonic");
    fs.writeFileSync(phraseFile, `${await sdnJs.generateMnemonic(24)}\n`, { mode: 0o600 });
    const imported = run(nodeBin, ["key", "import", "--config", config, "--format", "mnemonic", "--input", phraseFile], { env, cwd: work });
    if (imported.status !== 0) throw new EnvError(`node identity import failed: ${scrub(imported.out)}`);
    // The publishing admin is the node root: its account xpub and the Ed25519 key publish-orbpro signs with.
    const shown = run(nodeBin, ["show-identity", "--config", config], { env, cwd: work });
    const pubXpub = (shown.out.match(/XPub:\s+(\S+)/) || [])[1];
    const pubSigningKey = (shown.out.match(/Signing Key:\s+([0-9a-fA-F]{64})\b/) || [])[1];
    if (shown.status !== 0 || !pubXpub || !pubSigningKey) {
      throw new EnvError(`node show-identity failed: ${scrub(shown.out)}`);
    }
    fs.appendFileSync(config, ["users:", `  - xpub: "${pubXpub}"`, `    signing_pubkey_hex: "${pubSigningKey}"`, "    trust_level: admin", "    name: e2e-publisher", ""].join("\n"));

    const logFile = path.join(work, "daemon.log");
    const log = fs.openSync(logFile, "a");
    const [daemonCmd, daemonArgs] = sandboxed(nodeBin, ["daemon", "--allow-multi-daemon", "--config", config]);
    daemon = spawn(daemonCmd, daemonArgs, { env, cwd: work, stdio: ["ignore", log, log] });
    const base = `http://127.0.0.1:${adminPort}`;
    const providerUrl = `${base}/api/module-delivery/provider`;
    const readLog = () => fs.readFileSync(logFile, "utf8");
    let up = false;
    for (let i = 0; i < 360 && !up; i += 1) {
      if (daemon.exitCode !== null) throw new EnvError(`node exited before health:\n${scrub(readLog()).split("\n").slice(-12).join("\n")}`);
      try {
        const res = await fetch(`${base}/api/v1/health`);
        up = res.ok && readLog().includes("Unified licensing module registered");
      } catch { /* not up yet */ }
      if (!up) await sleep(500);
    }
    if (!up) throw new EnvError("no healthy node with licensing after 180 s");
    const bootLog = readLog();
    const peerId = (bootLog.match(/Peer ID: (\S+)/) || [])[1];
    const listen = [...bootLog.matchAll(/Listening on: (\S+)/g)].map((m) => m[1]);
    const tcpAddr = listen.find((a) => /^\/ip4\/127\.0\.0\.1\/tcp\/\d+$/.test(a));
    const wsAddr = listen.find((a) => /^\/ip4\/127\.0\.0\.1\/tcp\/\d+\/ws$/.test(a));
    if (!peerId || !tcpAddr || !wsAddr) throw new EnvError(`node listen addresses not found (peer ${peerId}, ${listen.join(" ")})`);
    console.log(`[e2e] node up (admin ${base}, libp2p ${tcpAddr} ${wsAddr}); sandbox ${SANDBOX.length ? "sandbox-exec, loopback only" : "none"}; policy file deployment/license/grant-policy.json`);
    const remote = run("lsof", ["-nP", "-a", "-p", String(daemon.pid), "-i"]).out.split("\n").filter((l) => /->/.test(l) && !/->(127\.0\.0\.1|\[::1\]|localhost):/.test(l));
    check("setup/node-has-no-non-loopback-connection", remote.length === 0, remote.length ? remote.slice(0, 3).join(" | ") : "lsof: loopback only");
    // The public descriptor drops loopback addresses by design; the loopback client is given the node's /ws one.
    const descriptor = { ...(await (await fetch(providerUrl)).json()), relayAddresses: [`${wsAddr}/p2p/${peerId}`] };

    // 4. Policy: neither the empty-allowlist ai-assistant row nor the pinned-open RPO row was provisioned at boot.
    const aiBootLine = readLog().split("\n").find((l) => l.includes("grant-audit dir=publish") && l.includes(`module=${MODULE_ID} `)) || "";
    check(
      "policy/boot-refuses-empty-allowlist-ai-assistant",
      /policy=allowlist/.test(aiBootLine) && /allowed_xpubs=0/.test(aiBootLine) && /outcome=REFUSED/i.test(aiBootLine) && !/outcome=published/i.test(aiBootLine),
      aiBootLine.replace(/^.*grant-audit/, "grant-audit").slice(0, 220),
    );
    const pinnedBootLine = readLog().split("\n").find((l) => l.includes("grant-audit dir=publish") && l.includes(`module=${PINNED_MODULE_ID} `)) || "";
    check(
      "policy/boot-refuses-pinned-open-rpo-row",
      /policy=allowlist/.test(pinnedBootLine) && /pinned|outcome=REFUSED/i.test(pinnedBootLine) && !/outcome=published/i.test(pinnedBootLine),
      pinnedBootLine.replace(/^.*grant-audit/, "grant-audit").slice(0, 220),
    );

    // The delivery client: OrbPro's, over sdn-js, with the encrypted bytes it receives tapped on the way.
    orbpro = await import(pathToFileURL(path.join(orbproRoot, "packages/orbpro-integration/comms/sdnRfModuleDelivery.js")).href);
    const tapped = [];
    const tappedSdnJs = {
      ...sdnJs,
      SDNNode: {
        ...sdnJs.SDNNode,
        async create(...args) {
          const node = await sdnJs.SDNNode.create(...args);
          const original = node.requestEncryptedModuleBundle?.bind(node);
          if (original) {
            node.requestEncryptedModuleBundle = async (request) => {
              const result = await original(request);
              if (result?.encryptedBundleBytes?.length) tapped.push(Uint8Array.from(result.encryptedBundleBytes));
              return result;
            };
          }
          return node;
        },
      },
    };
    async function askModule(moduleId, moduleVersion, label, identity) {
      tapped.length = 0;
      await orbpro.destroyRfModuleDeliverySessions().catch(() => {});
      try {
        const r = await orbpro.deliverModuleBytesOverSdn(moduleId, {
          moduleId, moduleVersion, moduleDeliveryProviderUrl: providerUrl, providerDescriptor: descriptor, sdnNodeOptions: { allowPrivateAddressDial: true }, sdnJsModule: tappedSdnJs,
          requesterIdentity: identity, moduleDeliveryRequesterDomain: DOMAIN, deliveryMaxAttempts: 1,
        });
        return { granted: true, bytes: r.bytes, ciphertext: tapped.at(-1) ?? null };
      } catch (error) {
        const cause = error?.cause ? ` (${firstLine(error.cause)})` : "";
        return { granted: false, error: `${firstLine(error)}${cause}`, ciphertext: tapped.at(-1) ?? null };
      } finally {
        console.log(`[e2e] ${label}: done`);
      }
    }
    const ask = (label, identity) => askModule(MODULE_ID, version, label, identity);
    const freshIdentity = async () => sdnJs.deriveIdentity(new Uint8Array(crypto.randomBytes(64)), 0);
    // A refusal counts only when the provider gave it: a transport failure proves nothing.
    const providerRefused = (r, code) => !r.granted && !r.ciphertext && code.test(r.error || "") && !/failed to dial|gater|timed? ?out|ECONNREFUSED/i.test(r.error || "");

    const beforeAi = await ask("anonymous, empty-allowlist ai-assistant at boot", await freshIdentity());
    check("policy/empty-allowlist-ai-assistant-not-served", providerRefused(beforeAi, /module_not_found|not found/i), beforeAi.error);
    const beforePinned = await askModule(PINNED_MODULE_ID, pinnedVersion, "anonymous, pinned open RPO row at boot", await freshIdentity());
    check("policy/pinned-open-rpo-row-not-served", providerRefused(beforePinned, /module_not_found|not found/i), beforePinned.error);

    // 5. Publishing through the CLI:
    //    - pinned-rule enforcement intact on com.digitalarsenal.closed.rpo-engagement-guidance,
    //    - 64-hex sign-in key format validation on com.spaceaware.ai-assistant,
    //    - allowlist + allowed_xpubs: ["*"] publish of com.spaceaware.ai-assistant.
    const accountA = throwawayAccount();
    const accountB = throwawayAccount();
    const publishFor = (moduleId, ...extra) => run(...sandboxed(nodeBin, ["plugins", "publish-orbpro", "--config", config, "--plugin-root", stage, "--module", moduleId, "--target", `${tcpAddr}/p2p/${peerId}`, "--wallet-wasm", walletWasm, "--timeout", "60s", ...extra]), { env, cwd: work });

    const pinnedOpenPub = publishFor(PINNED_MODULE_ID, "--grant-policy", "open");
    check("policy/pinned-rpo-publish-open-refused", pinnedOpenPub.status !== 0 && /pinned to "allowlist"/.test(pinnedOpenPub.out) && /declares "open"/.test(pinnedOpenPub.out), lastLine(pinnedOpenPub.out));
    const pinnedOpenListPub = publishFor(PINNED_MODULE_ID, "--grant-policy", "open", "--allowed-xpub", accountA.xpub);
    check("policy/pinned-rpo-publish-open-with-list-refused", pinnedOpenListPub.status !== 0 && /declares "open"/.test(pinnedOpenListPub.out), lastLine(pinnedOpenListPub.out));
    const pinnedAnyPub = publishFor(PINNED_MODULE_ID, "--grant-policy", "allowlist", "--allowed-xpub", "*");
    check("policy/pinned-rpo-publish-any-account-refused", pinnedAnyPub.status !== 0 && /pinned to "allowlist"/.test(pinnedAnyPub.out) && /any account/.test(pinnedAnyPub.out), lastLine(pinnedAnyPub.out));
    const pinnedEmptyPub = publishFor(PINNED_MODULE_ID, "--grant-policy", "allowlist");
    check("policy/pinned-rpo-publish-empty-list-refused", pinnedEmptyPub.status !== 0 && /empty allowed_xpubs/.test(pinnedEmptyPub.out), lastLine(pinnedEmptyPub.out));

    const ownerPub = publishFor(MODULE_ID, "--grant-policy", "allowlist", ...OWNER_KEYS_AS_GIVEN.flatMap((k) => ["--allowed-xpub", k]), "--allowed-xpub", accountA.xpub);
    check("format/owner-64hex-keys-refused-as-sign-in-keys", ownerPub.status !== 0 && /64 hex characters/.test(ownerPub.out) && /not an account xpub/.test(ownerPub.out), lastLine(ownerPub.out));

    const goodPub = publishFor(MODULE_ID, "--grant-policy", "allowlist", "--allowed-xpub", "*");
    check("publish/allowlist-any-account", goodPub.status === 0 && goodPub.out.includes(`published ${MODULE_ID}@${version}`), lastLine(goodPub.out));
    const catalog = JSON.parse(fs.readFileSync(path.join(pluginRoot, "catalog.json"), "utf8")).plugins.find((p) => p.id === MODULE_ID) || {};
    check(
      "publish/catalog-row",
      catalog.content_type === "application/wasm+encrypted" && catalog.grant_policy === "allowlist" && JSON.stringify(catalog.allowed_xpubs || []) === JSON.stringify(["*"]),
      `content_type ${catalog.content_type}, grant_policy ${catalog.grant_policy}, allowed_xpubs ${JSON.stringify(catalog.allowed_xpubs ?? [])}`,
    );
    let provisioned = false;
    for (let i = 0; i < 40 && !provisioned; i += 1) {
      provisioned = readLog().split("\n").some((l) => l.includes("grant-audit dir=publish") && l.includes(`module=${MODULE_ID} `) && /allowed_xpubs=1/.test(l) && /outcome=(published|PUBLISHED)/.test(l));
      if (!provisioned) await sleep(250);
    }
    check("publish/provisioned-to-key-server", provisioned, "grant-audit dir=publish allowed_xpubs=1");

    // 6. Refusals: anonymous/unauthenticated requester, static /artifacts/open-grant/ (403 no-store), and plaintext HTTP routes (404).
    const anon = await ask("anonymous (unauthenticated)", await freshIdentity());
    check("refuse/anonymous", providerRefused(anon, /xpub_not_allowed|xpub is not allowed|SIGN IN|unauthori|PAID|account|proof/i), anon.error);

    const openGrantRes = await fetch(`${base}/artifacts/open-grant/${MODULE_ID}/${version}.bin`).catch(() => null);
    const openGrantBody = openGrantRes ? await openGrantRes.text() : "";
    const openGrantCC = openGrantRes?.headers?.get("cache-control") ?? "";
    check(
      "refuse/http-open-grant-disabled",
      openGrantRes?.status === 403 && openGrantCC === "no-store" && !openGrantBody.includes(aiKeyHex),
      `status ${openGrantRes?.status ?? "no answer"}, cache-control ${JSON.stringify(openGrantCC)}, key ${openGrantBody.includes(aiKeyHex) ? "LEAKED" : "absent"}`,
    );

    for (const [route, expectedStatus] of [
      [`/modules/${MODULE_ID}/${version}/module.wasm`, 404],
      [`/modules/${MODULE_ID}/${version}/module.wasm.enc`, 404],
      [`/api/plugins/${MODULE_ID}`, null],
    ]) {
      const res = await fetch(`${base}${route}`).catch(() => null);
      const body = res ? new Uint8Array(await res.arrayBuffer()) : new Uint8Array();
      const leaked = body.length > 8 && (Buffer.from(body.subarray(0, 4)).equals(Buffer.from([0, 0x61, 0x73, 0x6d])) || Buffer.from(body).includes(Buffer.from(loadable.subarray(0, 64))));
      const statusOk = expectedStatus === null ? !res?.ok : res?.status === expectedStatus;
      check(`refuse/http ${route}`, statusOk && !leaked, `status ${res?.status ?? "no answer"}, ${body.length} bytes, module bytes ${leaked ? "PRESENT" : "absent"}`);
    }

    // 7. Any fresh authenticated account proving its account key: encrypted on the wire, the exact module once decrypted, and it answers describe.
    const granted = await ask("fresh authenticated account A", accountA.prove(await freshIdentity()));
    check("grant/fresh-authenticated-account-granted", granted.granted, granted.error || "");
    const wire = granted.ciphertext ? Buffer.from(granted.ciphertext) : Buffer.alloc(0);
    const wireRecords = wire.length ? deps.extractPublicationRecordCollection(new Uint8Array(wire)) : null;
    check("grant/ciphertext-is-encrypted-publication", wire.length > 0 && Boolean(wireRecords?.enc) && sha256(wire) !== sha256(signedBytes) && !wire.includes(Buffer.from(loadable.subarray(0, 4096))),
      `${wire.length} bytes, ENC record ${wireRecords?.enc ? "present" : "absent"}`);
    // The envelope writes some text in the clear whatever module it carries (the module's id and name, the SDK's
    // manifest symbol names): it is read off the envelope of an unrelated module with the same manifest and left out.
    const dummyKeys = await deps.generateX25519Mlkem768Keypair();
    const dummy = await deps.protectModuleArtifact({ manifest, wasmBytes: fixtureWasm(codec.encode({ abiVersion: 2 }), "unrelated"), recipientPublicKeyHex: Buffer.from(dummyKeys.publicKey).toString("hex"), singleFileBundle: true, artifactId: "ai-assistant", programId: MODULE_ID });
    const envelopeText = Buffer.from(dummy.protectedArtifactBytes);
    const harnessStrings = secretStrings.filter((s) => !envelopeText.includes(Buffer.from(s, "latin1")));
    const leaks = harnessStrings.filter((s) => wire.includes(Buffer.from(s, "latin1")));
    check("grant/ciphertext-has-no-plaintext-string", wire.length > 0 && harnessStrings.length > 0 && leaks.length === 0,
      `${harnessStrings.length} plaintext strings checked (${secretStrings.length - harnessStrings.length} left out as envelope text: ${secretStrings.filter((s) => !harnessStrings.includes(s)).map((s) => JSON.stringify(s.slice(0, 40))).join(", ") || "none"}), ${leaks.length} found in the ciphertext${leaks.length ? `: ${JSON.stringify(leaks[0].slice(0, 60))}` : ""}`);
    const delivered = granted.bytes ? deps.stripPublicationRecordCollection(new Uint8Array(granted.bytes)) : new Uint8Array();
    check("grant/decrypts-to-the-module", delivered.length > 0 && sha256(delivered) === sha256(loadable), `delivered sha256 ${sha256(delivered).slice(0, 16)}…`);
    let answer = null, rc = null, abi = null;
    if (delivered.length) {
      const noop = () => 0;
      const instance = await WebAssembly.instantiate(await WebAssembly.compile(delivered), { wasi_snapshot_preview1: { fd_write: noop, fd_close: noop, fd_seek: noop, proc_exit: noop, environ_get: noop, environ_sizes_get: noop } });
      const x = instance.exports;
      x._initialize?.();
      abi = x.ai_abi_version();
      const query = codec.encode({ type: "describe" });
      const p = x.ai_alloc(query.length);
      new Uint8Array(x.memory.buffer, p, query.length).set(query);
      rc = x.ai_query(p, query.length);
      x.ai_free(p);
      const out = new Uint8Array(x.memory.buffer, x.ai_result_ptr(), x.ai_result_len()).slice();
      try { answer = codec.decode(out); } catch (e) { answer = { error: firstLine(e) }; }
    }
    check("grant/ai_query-describe-answers-mcfg", abi === 2 && rc === 0 && answer?.module?.id === MODULE_ID, `abi ${abi}, rc ${rc}, module ${JSON.stringify(answer?.module ?? answer)}`);

    // A second completely independent fresh authenticated account proving its account key must also succeed.
    const grantedB = await ask("fresh authenticated account B", accountB.prove(await freshIdentity()));
    const deliveredB = grantedB.bytes ? deps.stripPublicationRecordCollection(new Uint8Array(grantedB.bytes)) : new Uint8Array();
    check(
      "grant/second-fresh-authenticated-account-granted",
      grantedB.granted && deliveredB.length > 0 && sha256(deliveredB) === sha256(loadable),
      grantedB.granted ? `delivered sha256 ${sha256(deliveredB).slice(0, 16)}…` : (grantedB.error || ""),
    );
  } catch (error) {
    if (error instanceof EnvError) {
      console.error(`AI-ASSISTANT-ENTITLEMENT-E2E ENV: ${error.message}`);
      return 2;
    }
    console.error(error?.stack || error);
    check("run/no-exception", false, firstLine(error));
  } finally {
    await orbpro?.destroyRfModuleDeliverySessions?.().catch(() => {});
    if (daemon && daemon.exitCode === null) {
      daemon.kill("SIGTERM");
      for (let i = 0; i < 40 && daemon.exitCode === null; i += 1) await sleep(250);
      if (daemon.exitCode === null) daemon.kill("SIGKILL");
    }
    if (results.some((r) => !r.pass) && process.env.E2E_KEEP_ON_FAIL) console.log(`[e2e] kept ${work}`);
    else fs.rmSync(work, { recursive: true, force: true });
  }
  const failed = results.filter((r) => !r.pass);
  console.log(`\nAI-ASSISTANT-ENTITLEMENT-E2E ${failed.length ? "FAIL" : "PASS"}: ${results.length - failed.length}/${results.length} checks`);
  return failed.length ? 1 : 0;
}

function buildNode(work) {
  const out = path.join(work, "spacedatanetwork");
  const r = run(path.join(REPO, "scripts/go-with-wasmedge.sh"), ["build", "-o", out, "./cmd/spacedatanetwork"], { cwd: path.join(REPO, "sdn-server") });
  if (r.status !== 0) throw new EnvError(`node build failed:\n${r.out.split("\n").slice(-8).join("\n")}`);
  return out;
}

/** The module bytes without their $REC publication trailer (internal/modulert StripPublicationTrailer). */
function stripTrailer(bytes) {
  if (bytes.length < 8 || bytes.subarray(-4).toString("latin1") !== "$REC") return bytes;
  const recLength = bytes.readUInt32LE(bytes.length - 8);
  const payloadLength = bytes.length - 8 - recLength;
  return recLength === 0 || payloadLength < 0 ? bytes : bytes.subarray(0, payloadLength);
}

const scrub = (text) => String(text).split("\n").filter((l) => !/phrase|mnemonic:/i.test(l)).join("\n");
const lastLine = (text) => scrub(text).trim().split("\n").filter(Boolean).at(-1)?.slice(0, 240) ?? "";

main().then((code) => process.exit(code), (error) => { console.error(error?.stack || error); process.exit(2); });
