#!/usr/bin/env node
/**
 * Real-Daemon End-to-End Test for stack #2804:
 *   Generic multi-family remote compute offload over SDN ($PIV -> WasmEdge)
 *   + pure-FlatBuffer capability discovery (GET /api/v1/compute/modules -> $QRP)
 *   + cross-origin SDN-Signed admission & CORS headers
 *   + automatic browser-local fallback + byte-for-byte parity across 3 distinct
 *     module families (analysis, propagator, parser).
 */

import assert from 'node:assert/strict';
import crypto from 'node:crypto';
import { execFileSync, spawn } from 'node:child_process';
import fs from 'node:fs';
import net from 'node:net';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

const ROOT_DIR = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const SDN_JS_ENTRY = path.join(ROOT_DIR, 'sdn-js/dist/index.mjs');

if (!fs.existsSync(SDN_JS_ENTRY)) {
  throw new Error(
    `Missing built sdn-js bundle at ${SDN_JS_ENTRY}. Run "npm --prefix sdn-js run build:core" first.`,
  );
}

const sdn = await import(pathToFileURL(SDN_JS_ENTRY).href);
const flatbuffers = await import(
  pathToFileURL(path.join(ROOT_DIR, 'sdn-js/node_modules/flatbuffers/mjs/flatbuffers.js')).href
);
const { encodeModuleConfig, encodeTimerTick } = await import(
  pathToFileURL(
    path.join(ROOT_DIR, 'sdn-js/node_modules/space-data-module-sdk/src/standards/runtimeContracts.js'),
  ).href
);
const { createBrowserModuleHarness } = await import(
  pathToFileURL(
    path.join(ROOT_DIR, 'sdn-js/node_modules/space-data-module-sdk/src/testing/browser.js'),
  ).href
);
const { ENT, ENTT, entitlementLifecycleStatus } = await import(
  pathToFileURL(path.join(ROOT_DIR, 'sdn-js/node_modules/spacedatastandards.org/lib/js/ENT/main.js')).href
);
const { PCE } = await import(
  pathToFileURL(path.join(ROOT_DIR, 'sdn-js/node_modules/spacedatastandards.org/lib/js/PCE/PCE.js')).href
);
const { PCEEvaluationResult } = await import(
  pathToFileURL(path.join(ROOT_DIR, 'sdn-js/node_modules/spacedatastandards.org/lib/js/PCE/PCEEvaluationResult.js')).href
);
const { PCEParameterSample } = await import(
  pathToFileURL(path.join(ROOT_DIR, 'sdn-js/node_modules/spacedatastandards.org/lib/js/PCE/PCEParameterSample.js')).href
);
const { PCEParameterValue } = await import(
  pathToFileURL(path.join(ROOT_DIR, 'sdn-js/node_modules/spacedatastandards.org/lib/js/PCE/PCEParameterValue.js')).href
);
const { pceParameter } = await import(
  pathToFileURL(path.join(ROOT_DIR, 'sdn-js/node_modules/spacedatastandards.org/lib/js/PCE/pceParameter.js')).href
);
const { pceResultStatus } = await import(
  pathToFileURL(path.join(ROOT_DIR, 'sdn-js/node_modules/spacedatastandards.org/lib/js/PCE/pceResultStatus.js')).href
);
const { pceUnit } = await import(
  pathToFileURL(path.join(ROOT_DIR, 'sdn-js/node_modules/spacedatastandards.org/lib/js/PCE/pceUnit.js')).href
);

const MODULE_SPECS = [
  {
    expectedFamily: 'ANALYSIS',
    id: 'com.digitalarsenal.analysis.geometry-tools',
    rel: 'analysis/geometry-tools/dist/isomorphic/module.wasm',
    out: 'geometry-tools.wasm',
    methodId: 'interval_algebra',
  },
  {
    expectedFamily: 'PROPAGATOR',
    id: 'com.digitalarsenal.ephemeris.analytic-ephemeris',
    rel: 'ephemeris/analytic-ephemeris/dist/isomorphic/module.wasm',
    out: 'analytic-ephemeris.wasm',
    methodId: 'evaluate_ephemeris',
  },
  {
    expectedFamily: 'DATA_SOURCE',
    id: 'com.digitalarsenal.data-source.body-features',
    rel: 'data-source/body-features/dist/isomorphic/module.wasm',
    out: 'body-features.wasm',
    methodId: 'emit_catalog',
  },
];

function sha256Hex(bytes) {
  return crypto.createHash('sha256').update(bytes).digest('hex');
}

function canonicalPortableWasmSha256(wasmBytes) {
  const bytes = Buffer.from(wasmBytes);
  if (bytes.length >= 8 && bytes.subarray(bytes.length - 4).toString('ascii') === '$REC') {
    const footer = bytes.length - 8;
    const recLength = bytes.readUInt32LE(footer);
    const payloadLength = footer - recLength;
    if (recLength > 0 && payloadLength >= 0) {
      return sha256Hex(bytes.subarray(0, payloadLength));
    }
  }
  return sha256Hex(bytes);
}

function getFreePort() {
  return new Promise((resolve, reject) => {
    const srv = net.createServer();
    srv.unref();
    srv.on('error', reject);
    srv.listen(0, '127.0.0.1', () => {
      const addr = srv.address();
      const port = typeof addr === 'object' && addr ? addr.port : 0;
      srv.close((err) => (err ? reject(err) : resolve(port)));
    });
  });
}

function resolveModulesDir() {
  const candidates = [
    process.env.SDN_MODULES_DIR,
    path.resolve(ROOT_DIR, '../space-data-network-modules'),
    path.resolve(ROOT_DIR, '../../space-data-network-modules'),
    '/Users/tj/software/spacedatanetwork-stack/repos/main-packages/space-data-network-modules',
  ].filter(Boolean);
  for (const dir of candidates) {
    if (MODULE_SPECS.every((s) => fs.existsSync(path.join(dir, s.rel)))) {
      return dir;
    }
  }
  throw new Error(
    `Unable to locate space-data-network-modules with all 3 family WASMs (${MODULE_SPECS.map((s) => s.rel).join(', ')}). Set SDN_MODULES_DIR.`,
  );
}

function resolveOrBuildDaemonBinary(tmpRoot) {
  const envBin = process.env.SDN_BINARY;
  if (envBin && fs.existsSync(envBin)) {
    return envBin;
  }
  const outBin = path.join(tmpRoot, 'spacedatanetwork');
  execFileSync(
    path.join(ROOT_DIR, 'scripts/go-with-wasmedge.sh'),
    ['build', '-o', outBin, './cmd/spacedatanetwork'],
    {
      cwd: path.join(ROOT_DIR, 'sdn-server'),
      stdio: 'pipe',
    },
  );
  return outBin;
}

function encodePce(entries) {
  const b = new flatbuffers.Builder(4096);
  const pvalOffsets = [];
  for (const [name, value] of Object.entries(entries)) {
    const nameOff = b.createString(name);
    if (Array.isArray(value)) {
      const vecOff = PCEParameterValue.createValuesVector(b, value);
      PCEParameterValue.startPCEParameterValue(b);
      PCEParameterValue.addParameter(b, pceParameter.PROVIDER_DEFINED);
      PCEParameterValue.addProviderDefinedName(b, nameOff);
      PCEParameterValue.addStatus(b, pceResultStatus.OK);
      PCEParameterValue.addValues(b, vecOff);
      PCEParameterValue.addUnit(b, pceUnit.DIMENSIONLESS);
      pvalOffsets.push(PCEParameterValue.endPCEParameterValue(b));
    } else {
      PCEParameterValue.startPCEParameterValue(b);
      PCEParameterValue.addParameter(b, pceParameter.PROVIDER_DEFINED);
      PCEParameterValue.addProviderDefinedName(b, nameOff);
      PCEParameterValue.addStatus(b, pceResultStatus.OK);
      PCEParameterValue.addValue(b, Number(value));
      PCEParameterValue.addUnit(b, pceUnit.DIMENSIONLESS);
      pvalOffsets.push(PCEParameterValue.endPCEParameterValue(b));
    }
  }
  const pvalsVec = PCEParameterSample.createParameterValuesVector(b, pvalOffsets);
  const sampleOff = PCEParameterSample.createPCEParameterSample(
    b,
    b.createString(''),
    b.createString('UTC'),
    pvalsVec,
  );
  const samplesVec = PCEEvaluationResult.createSamplesVector(b, [sampleOff]);
  const evalOff = PCEEvaluationResult.createPCEEvaluationResult(
    b,
    pceResultStatus.OK,
    b.createString('request'),
    samplesVec,
    0,
    b.createString('multi-family-compute-e2e'),
  );
  PCE.startPCE(b);
  PCE.addEvaluationResult(b, evalOff);
  PCE.finishPCEBuffer(b, PCE.endPCE(b));
  return b.asUint8Array().slice();
}

function encodeEntitlementRecord({ entitlementId, xpub, peerId, plan }) {
  const nowSec = BigInt(Math.floor(Date.now() / 1000));
  const ent = new ENTT(
    entitlementId,
    xpub,
    peerId,
    plan,
    entitlementLifecycleStatus.Active,
    'active',
    null,
    null,
    0n,
    nowSec,
    nowSec,
    null,
    [],
  );
  const builder = new flatbuffers.Builder(512);
  ENT.finishENTBuffer(builder, ent.pack(builder));
  return builder.asUint8Array().slice();
}

async function walletUser(account) {
  const seed = new Uint8Array(crypto.randomBytes(64));
  const identity = await sdn.deriveIdentity(seed, account);
  const sessionKey = await sdn.deriveEd25519KeyPair(seed, sdn.buildSigningPath(account));
  return { ...identity, sessionKey };
}

function ed25519Sign(privateKey, message) {
  const pkcs8 = Buffer.concat([
    Buffer.from('302e020100300506032b657004220420', 'hex'),
    Buffer.from(privateKey.subarray(0, 32)),
  ]);
  return crypto.sign(null, message, crypto.createPrivateKey({ key: pkcs8, format: 'der', type: 'pkcs8' }));
}

async function signInWalletSession(baseUrl, identity) {
  const pubHex = Buffer.from(identity.sessionKey.publicKey).toString('hex');
  const chResp = await fetch(`${baseUrl}/api/auth/challenge`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({
      xpub: identity.xpub,
      client_pubkey_hex: pubHex,
      ts: Math.floor(Date.now() / 1000),
    }),
  });
  assert.equal(chResp.status, 200, `auth challenge failed (${chResp.status})`);
  const chJson = await chResp.json();
  const challengeRaw = Buffer.from(chJson.challenge, 'base64');
  const sigHex = ed25519Sign(identity.sessionKey.privateKey, challengeRaw).toString('hex');

  const verResp = await fetch(`${baseUrl}/api/auth/verify`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({
      challenge_id: chJson.challenge_id,
      xpub: identity.xpub,
      client_pubkey_hex: pubHex,
      signature_hex: sigHex,
      challenge: chJson.challenge,
    }),
  });
  assert.equal(verResp.status, 200, `auth verify failed (${verResp.status})`);
  const rawCookies = verResp.headers.getSetCookie?.() ?? [verResp.headers.get('set-cookie') ?? ''];
  const sessionPair = rawCookies
    .map((c) => c.split(';')[0].trim())
    .find((kv) => kv.startsWith('sdn_wallet_session='));
  assert.ok(sessionPair, 'verify response must return sdn_wallet_session cookie');
  return sessionPair;
}

/**
 * Single-use SDN-Signed cross-origin request admission (mirrors signed_request.go).
 */
function createCrossOriginAuthorizer(identity, origin) {
  const pubHex = Buffer.from(identity.sessionKey.publicKey).toString('hex');
  return async ({ nodeUrl, method, path: reqPath, body }) => {
    const chResp = await fetch(`${nodeUrl}/api/auth/challenge`, {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
        Origin: origin,
      },
      body: JSON.stringify({
        xpub: identity.xpub,
        client_pubkey_hex: pubHex,
        ts: Math.floor(Date.now() / 1000),
      }),
    });
    assert.equal(chResp.status, 200, `SDN-Signed challenge failed (${chResp.status})`);
    const chJson = await chResp.json();
    const challengeRaw = Buffer.from(chJson.challenge, 'base64');
    const bodyDigestHex = sha256Hex(body);
    const canonical = [
      'SDN-SIGNED-REQUEST/v1',
      method.toUpperCase(),
      reqPath,
      bodyDigestHex,
    ].join('\n');
    const canonicalDigest = crypto.createHash('sha256').update(canonical, 'utf8').digest();
    const signedPayload = Buffer.concat([challengeRaw, canonicalDigest]);
    const sigHex = ed25519Sign(identity.sessionKey.privateKey, signedPayload).toString('hex');
    return {
      Origin: origin,
      Authorization: `SDN-Signed challenge="${chJson.challenge_id}", signature="${sigHex}"`,
    };
  };
}

function stagePluginRoot(pluginRoot, modulesDir) {
  fs.mkdirSync(pluginRoot, { recursive: true });
  fs.copyFileSync(
    path.join(ROOT_DIR, 'deployment/license/grant-policy.json'),
    path.join(pluginRoot, 'grant-policy.json'),
  );
  const catalogEntries = [];
  const hashes = {};
  const wasmPaths = {};
  for (const spec of MODULE_SPECS) {
    const src = path.join(modulesDir, spec.rel);
    const dst = path.join(pluginRoot, spec.out);
    fs.copyFileSync(src, dst);
    const bytes = fs.readFileSync(dst);
    hashes[spec.id] = canonicalPortableWasmSha256(bytes);
    wasmPaths[spec.id] = dst;
    catalogEntries.push({
      id: spec.id,
      version: '0.1.0',
      required_scope: 'orbpro:base',
      plain_path: spec.out,
      content_type: 'application/wasm',
      grant_policy: 'open',
    });
  }
  fs.writeFileSync(
    path.join(pluginRoot, 'catalog.json'),
    JSON.stringify({ plugins: catalogEntries }, null, 2),
  );
  return { hashes, wasmPaths };
}

function buildCaseInputs() {
  return {
    'com.digitalarsenal.analysis.geometry-tools': [
      {
        portId: 'interval_spec',
        schemaName: 'PCE.fbs',
        fileIdentifier: '$PCE',
        rootType: 'PCE',
        payload: encodePce({
          a_start_s: [100.0, 400.0],
          a_end_s: [250.0, 600.0],
          b_start_s: [200.0, 700.0],
          b_end_s: [450.0, 850.0],
          expr_rpn_ops: [1, 2, 10, 13],
        }),
      },
      {
        portId: 'config',
        schemaName: 'ModuleConfig.fbs',
        fileIdentifier: 'MCFG',
        rootType: 'ModuleConfig',
        payload: encodeModuleConfig({ operation_code: 12, study_start_s: 0.0, study_end_s: 1000.0 }),
      },
    ],
    'com.digitalarsenal.ephemeris.analytic-ephemeris': [
      {
        portId: 'config',
        schemaName: 'ModuleConfig.fbs',
        fileIdentifier: 'MCFG',
        rootType: 'ModuleConfig',
        payload: encodeModuleConfig({
          target_naif_id: 10,
          center_naif_id: 399,
          epoch_jd: 2448908.5,
        }),
      },
    ],
    'com.digitalarsenal.data-source.body-features': [
      {
        portId: 'tick',
        schemaName: 'TimerTick.fbs',
        fileIdentifier: 'TICK',
        rootType: 'TimerTick',
        payload: encodeTimerTick({
          timerId: 'compute-offload-e2e',
          firedMs: 1780272000000,
          scheduledMs: 1780272000000,
        }),
      },
    ],
  };
}

async function runLocalBrowserWasm(wasmPath, methodId, inputs) {
  const rawBytes = new Uint8Array(fs.readFileSync(wasmPath));
  const harness = await createBrowserModuleHarness({ wasmSource: rawBytes });
  try {
    const res = await harness.invoke({
      methodId,
      inputs: inputs.map((inp) => ({
        portId: inp.portId,
        payload: inp.payload,
        typeRef: {
          schemaName: inp.schemaName,
          fileIdentifier: inp.fileIdentifier,
          rootTypeName: inp.rootType,
          wireFormat: 'flatbuffer',
          byteLength: inp.payload.byteLength,
        },
      })),
    });
    assert.equal(res.statusCode, 0, `local browser WASM ${methodId} failed: ${res.errorMessage}`);
    return (res.outputs || []).map((o) => new Uint8Array(o.payload));
  } finally {
    await harness.destroy?.();
  }
}

async function main() {
  const tmpRoot = fs.mkdtempSync(path.join(os.tmpdir(), 'sdn-multi-family-compute-e2e-'));
  let daemon = null;

  try {
    await sdn.initHDWallet();
    const adminUser = await walletUser(1);
    const freeUser = await walletUser(2);
    const paidUser = await walletUser(3);

    const modulesDir = resolveModulesDir();
    const daemonBin = resolveOrBuildDaemonBinary(tmpRoot);

    const homeDir = path.join(tmpRoot, 'home');
    const storageDir = path.join(tmpRoot, 'storage');
    const pluginRoot = path.join(storageDir, 'plugins');
    fs.mkdirSync(homeDir, { recursive: true });
    fs.mkdirSync(storageDir, { recursive: true });

    const aotCache = path.join(os.homedir(), 'Library', 'Caches', 'flatsql-aot');
    if (fs.existsSync(aotCache)) {
      fs.mkdirSync(path.join(homeDir, 'Library', 'Caches'), { recursive: true });
      fs.symlinkSync(aotCache, path.join(homeDir, 'Library', 'Caches', 'flatsql-aot'));
    }

    const { hashes: expectedHashes, wasmPaths } = stagePluginRoot(pluginRoot, modulesDir);
    const adminPort = await getFreePort();
    const unreachablePort = await getFreePort();
    const kuboApiPort = await getFreePort();
    const kuboGwPort = await getFreePort();
    const baseUrl = `http://127.0.0.1:${adminPort}`;
    const unreachableUrl = `http://127.0.0.1:${unreachablePort}`;
    const consoleOrigin = 'https://spaceaware.io';

    const configPath = path.join(tmpRoot, 'config.yaml');
    const yaml = [
      'mode: full',
      'network:',
      '  listen:',
      '    - /ip4/127.0.0.1/tcp/0',
      '  bootstrap: []',
      '  edge_relays: []',
      '  enable_relay: false',
      'storage:',
      `  path: ${JSON.stringify(storageDir)}`,
      '  max_size: 4GB',
      'peers:',
      '  strict_mode: false',
      '  enable_dht: false',
      '  enable_mdns: false',
      'admin:',
      '  enabled: true',
      `  listen_addr: "127.0.0.1:${adminPort}"`,
      '  require_auth: true',
      '  tls_mode: disabled',
      '  local_console: false',
      '  remote_requires_sealed: false',
      `  ipfs_api_url: "http://127.0.0.1:${kuboApiPort}"`,
      `  ipfs_gateway_url: "http://127.0.0.1:${kuboGwPort}"`,
      'users:',
      `  - xpub: ${JSON.stringify(adminUser.xpub)}`,
      `    signing_pubkey_hex: ${JSON.stringify(Buffer.from(adminUser.sessionKey.publicKey).toString('hex'))}`,
      '    trust_level: admin',
      '    name: "Compute E2E Admin"',
      `  - xpub: ${JSON.stringify(freeUser.xpub)}`,
      `    signing_pubkey_hex: ${JSON.stringify(Buffer.from(freeUser.sessionKey.publicKey).toString('hex'))}`,
      '    trust_level: standard',
      '    name: "Compute E2E Free User"',
      `  - xpub: ${JSON.stringify(paidUser.xpub)}`,
      `    signing_pubkey_hex: ${JSON.stringify(Buffer.from(paidUser.sessionKey.publicKey).toString('hex'))}`,
      '    trust_level: standard',
      '    name: "Compute E2E Paid User"',
      'publishing:',
      '  enabled: true',
      'flows:',
      '  mounts: []',
      'setup:',
      `  data_path: ${JSON.stringify(storageDir)}`,
      '',
    ].join('\n');
    fs.writeFileSync(configPath, yaml);

    let daemonLogTail = '';
    const appendLog = (chunk) => {
      daemonLogTail = (daemonLogTail + chunk.toString('utf8')).slice(-8192);
    };
    daemon = spawn(daemonBin, ['daemon', '--allow-multi-daemon', '--config', configPath], {
      cwd: tmpRoot,
      env: { ...process.env, HOME: homeDir, SDN_PLUGIN_ROOT: pluginRoot },
      stdio: ['ignore', 'pipe', 'pipe'],
      detached: true,
    });
    daemon.stdout?.on('data', appendLog);
    daemon.stderr?.on('data', appendLog);
    let daemonExited = false;
    daemon.once('exit', () => {
      daemonExited = true;
    });

    const deadline = Date.now() + 90_000;
    let healthy = false;
    while (Date.now() < deadline) {
      if (daemonExited) {
        throw new Error(`spacedatanetwork daemon exited early:\n${daemonLogTail.slice(-4000)}`);
      }
      try {
        const res = await fetch(`${baseUrl}/api/v1/health`);
        if (res.ok) {
          healthy = true;
          break;
        }
      } catch {
        // retry
      }
      await new Promise((r) => setTimeout(r, 250));
    }
    assert.ok(healthy, 'spacedatanetwork daemon did not reach /api/v1/health 200');

    // [1/4] Cross-origin CORS preflight for both /api/v1/compute/modules and /api/v1/compute/invoke
    for (const route of [sdn.COMPUTE_MODULES_PATH, sdn.COMPUTE_INVOKE_PATH]) {
      const preflight = await fetch(`${baseUrl}${route}`, {
        method: 'OPTIONS',
        headers: {
          Origin: consoleOrigin,
          'Access-Control-Request-Method': route === sdn.COMPUTE_INVOKE_PATH ? 'POST' : 'GET',
          'Access-Control-Request-Headers': 'content-type, accept, authorization, x-sdn-module-id',
        },
      });
      assert.equal(preflight.status, 204, `CORS preflight on ${route} must return 204`);
      assert.equal(preflight.headers.get('access-control-allow-origin'), consoleOrigin);
      const allowHeaders = (preflight.headers.get('access-control-allow-headers') ?? '').toLowerCase();
      assert.ok(allowHeaders.includes('x-sdn-module-id'), `${route} must allow X-SDN-Module-Id header`);
      assert.ok(allowHeaders.includes('authorization'), `${route} must allow Authorization header`);
    }
    console.log('PASS [1/4] Cross-origin CORS preflight (X-SDN-Module-Id + Authorization)');

    // [2/4] Capability discovery (GET /api/v1/compute/modules -> pure $QRP)
    const anonCapsRes = await fetch(`${baseUrl}${sdn.COMPUTE_MODULES_PATH}`, {
      headers: { Origin: consoleOrigin, Accept: sdn.FLATBUFFER_STREAM_CONTENT_TYPE },
    });
    assert.equal(anonCapsRes.status, 200, 'Anonymous /api/v1/compute/modules must succeed');
    assert.ok(
      (anonCapsRes.headers.get('content-type') ?? '').includes(sdn.FLATBUFFER_STREAM_CONTENT_TYPE),
      'Capability response must be FlatBuffers stream, never JSON',
    );
    const exposed = (anonCapsRes.headers.get('access-control-expose-headers') ?? '').toLowerCase();
    assert.ok(exposed.includes('x-sdn-compute-fallback'), 'Expose X-SDN-Compute-Fallback');
    assert.ok(exposed.includes('x-sdn-module-id'), 'Expose X-SDN-Module-ID');
    assert.ok(exposed.includes('x-sdn-wasm-sha256'), 'Expose X-SDN-Wasm-Sha256');

    const anonCaps = await sdn.listRemoteComputeModules({
      baseUrl,
      headers: { Origin: consoleOrigin },
    });
    assert.equal(anonCaps.entitled, false, 'Anonymous caller must not be entitled');
    assert.equal(anonCaps.fallback, sdn.COMPUTE_FALLBACK_BROWSER_LOCAL);
    assert.ok(
      !anonCaps.modules.some((m) => m.moduleId === 'licensing' || m.moduleId === 'ailog' || m.moduleId === 'pmm'),
      'Internal modules must never be advertised for compute offload',
    );
    for (const spec of MODULE_SPECS) {
      const found = anonCaps.modules.find((m) => m.moduleId === spec.id);
      assert.ok(found, `Expected module ${spec.id} in capability discovery`);
      assert.equal(found.wasmSha256, expectedHashes[spec.id], `Exact wasmSha256 for ${spec.id}`);
      assert.ok(found.methods.includes(spec.methodId), `Expected method ${spec.methodId} on ${spec.id}`);
      assert.equal(found.entitled, false);
    }

    // Grant active "analysis" subscription to paidUser via $ENT
    const adminCookie = await signInWalletSession(baseUrl, adminUser);
    const entRes = await fetch(`${baseUrl}/api/v1/admin/entitlements`, {
      method: 'POST',
      headers: {
        'Content-Type': sdn.FLATBUFFER_STREAM_CONTENT_TYPE,
        Cookie: adminCookie,
        Origin: baseUrl,
      },
      body: encodeEntitlementRecord({
        entitlementId: 'ent-multi-family-paid',
        xpub: paidUser.xpub,
        peerId: paidUser.peerId,
        plan: 'analysis',
      }),
    });
    assert.equal(entRes.status, 200, `Admin entitlement upsert failed (${entRes.status})`);

    const paidAuthorizer = createCrossOriginAuthorizer(paidUser, consoleOrigin);
    const paidCapHeaders = await paidAuthorizer({
      nodeUrl: baseUrl,
      method: 'GET',
      path: sdn.COMPUTE_MODULES_PATH,
      body: new Uint8Array(0),
    });
    const paidCaps = await sdn.listRemoteComputeModules({
      baseUrl,
      headers: paidCapHeaders,
    });
    assert.equal(paidCaps.entitled, true, 'Subscribed cross-origin caller must see entitled=true');
    assert.equal(paidCaps.fallback, null);
    const discoveredFamilies = new Set();
    for (const spec of MODULE_SPECS) {
      const found = paidCaps.modules.find((m) => m.moduleId === spec.id);
      assert.ok(found && found.entitled, `Subscribed caller must be entitled for ${spec.id}`);
      assert.equal(found.family, spec.expectedFamily, `Expected server-reported family ${spec.expectedFamily} for ${spec.id}`);
      discoveredFamilies.add(found.family);
    }
    assert.equal(discoveredFamilies.size, 3, 'Server capability discovery must report 3 distinct module families');
    console.log(
      `PASS [2/4] Capability discovery ($QRP): ${paidCaps.modules.length} modules across families [${paidCaps.modules.map((m) => `${m.moduleId}:${m.family || 'manifest'}`).join(', ')}]`,
    );

    const caseInputs = buildCaseInputs();

    // [3/4] Automatic browser-local fallback for unsubscribed free user
    const freeAuthorizer = createCrossOriginAuthorizer(freeUser, consoleOrigin);
    const fallbackSpec = MODULE_SPECS[1];
    const fallbackLocalFrames = await runLocalBrowserWasm(
      wasmPaths[fallbackSpec.id],
      fallbackSpec.methodId,
      caseInputs[fallbackSpec.id],
    );
    const fallbackRun = await sdn.offloadModuleRun({
      nodes: [baseUrl],
      moduleId: fallbackSpec.id,
      methodId: fallbackSpec.methodId,
      inputs: caseInputs[fallbackSpec.id],
      discoverCapabilities: false,
      authorizeRequest: freeAuthorizer,
      localFallback: async () => fallbackLocalFrames,
    });
    assert.equal(fallbackRun.ok, true);
    assert.equal(fallbackRun.executionHost, 'BROWSER_LOCAL');
    assert.equal(fallbackRun.nodeUrl, null);
    assert.equal(fallbackRun.attempts.length, 1);
    assert.equal(fallbackRun.attempts[0].status, 402);
    assert.equal(fallbackRun.attempts[0].fallback, sdn.COMPUTE_FALLBACK_BROWSER_LOCAL);
    assert.ok(sdn.areComputeFramesByteEqual(fallbackRun.rawFrames, fallbackLocalFrames));
    console.log(
      `PASS [3/4] Unsubscribed fallback: HTTP 402 -> X-SDN-Compute-Fallback=browser-local -> BROWSER_LOCAL (${fallbackRun.rawFrames.length} frame(s))`,
    );

    // [4/4] Cross-origin subscribed remote offload & byte-for-byte parity across 3 distinct module families
    const provenFamilies = new Set();
    for (const spec of MODULE_SPECS) {
      const inputs = caseInputs[spec.id];
      const localFrames = await runLocalBrowserWasm(wasmPaths[spec.id], spec.methodId, inputs);
      assert.ok(localFrames.length > 0, `${spec.id} local WASM produced no output frames`);

      const remoteRun = await sdn.offloadModuleRun({
        nodes: [unreachableUrl, baseUrl],
        moduleId: spec.id,
        methodId: spec.methodId,
        inputs,
        discoverCapabilities: true,
        authorizeRequest: paidAuthorizer,
        localFallback: async () => {
          throw new Error(`localFallback must not run when subscribed node hosts ${spec.id}`);
        },
      });
      assert.equal(remoteRun.ok, true, `${spec.id} remote offload failed`);
      assert.equal(remoteRun.executionHost, 'SDN_COMPUTE_NODE');
      assert.equal(remoteRun.nodeUrl, baseUrl);
      assert.equal(remoteRun.moduleId, spec.id);
      assert.equal(remoteRun.wasmSha256, expectedHashes[spec.id]);
      assert.equal(remoteRun.attempts.length, 1, 'Should skip unreachable node and land on subscribed node');
      assert.ok(
        sdn.areComputeFramesByteEqual(remoteRun.rawFrames, localFrames),
        `${spec.id} (${spec.expectedFamily}): WasmEdge output differs from browser WASM output`,
      );
      provenFamilies.add(spec.expectedFamily);
      console.log(
        `  - family=${spec.expectedFamily} module=${spec.id} method=${spec.methodId} ` +
          `frames=${remoteRun.rawFrames.length} sha256=${remoteRun.rawFrames.map(sha256Hex).join(',')} [BYTE-IDENTICAL]`,
      );
    }
    assert.equal(provenFamilies.size, 3, 'Must prove byte-identical offload across 3 distinct module families');
    console.log('PASS [4/4] Cross-origin multi-family remote offload: 3/3 distinct module families byte-identical');
  } finally {
    if (daemon && daemon.pid) {
      try {
        process.kill(-daemon.pid, 'SIGTERM');
      } catch {
        try {
          daemon.kill('SIGTERM');
        } catch {
          // ignore
        }
      }
    }
    fs.rmSync(tmpRoot, { recursive: true, force: true });
  }
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});
