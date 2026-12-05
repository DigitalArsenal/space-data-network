// Post-quantum SDN, end to end across runtimes (DigitalArsenal/spacedatanetwork-stack#1629).
//
// One scratch node (its own runtime-made recovery phrase, loopback, no bootstrap, HTTPS on a runtime-made
// certificate) built from this checkout, and three other runtimes speaking to it:
//   - Node.js running sdn-js from source (hd-wallet-wasm 2.3.0, @noble/post-quantum),
//   - headless Chromium running the same sdn-js sources bundled for the browser,
//   - space-data-module-sdk 0.14.0 (SDM_SDK_DIR) for module / update statement signatures.
//
//   SDN_NODE_BINARY=<spacedatanetwork from this checkout> \
//   SDN_SIGNAL_SIGNER_BINARY=<sdn-update-signal-signer from this checkout> \
//   SDM_SDK_DIR=<space-data-module-sdk 0.14.0 checkout or unpacked package, with its node_modules> \
//   node tests/pqc-sdn-e2e.mjs <work dir> (a RAM disk keeps the node's store flushes cheap)
//
// What it proves:
//   1. identity parity: the node's sealed-transport keys and its $EPM keys are the sdn-pq-hd-purpose-v2 keys
//      hd-wallet-wasm derives in JS from the same phrase (and @noble/post-quantum agrees on the ML-DSA-65 key);
//      the libp2p PeerID stays a secp256k1 key.
//   2. live /api/node/info advertises key_exchange X25519_MLKEM768 / ML-DSA-65, and the node's $EPM is
//      signed with ML-DSA-65: verified here with @noble/post-quantum over hd-wallet-wasm's canonical content.
//   3. a sealed $RPC round trip Go <-> sdn-js from Node and from headless Chromium (on its own TLS connection
//      to the node), and the classical (Ed25519 + X25519) $RPC refused by the node and by sdn-js; classical
//      $ENC refused by sdn-js.
//   4. $REC module and update manifest / update signal statements: the node's ML-DSA-65 signatures are byte for
//      byte the SDK 0.14.0 signatures from the same seed, each side verifies the other's, Ed25519 is refused.
//   5. TLS: TLS 1.3 with X25519MLKEM768 on a live handshake (Node, Chromium and, when present, OpenSSL);
//      TLS 1.2 and a classical-only key share are refused.
// No key material is committed: the phrase, certificate and signing keys are made at run time in <work>.
import assert from 'node:assert/strict';
import { execFileSync, spawn, spawnSync } from 'node:child_process';
import crypto from 'node:crypto';
import { chmodSync, cpSync, mkdirSync, openSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import https from 'node:https';
import { createRequire } from 'node:module';
import net from 'node:net';
import path from 'node:path';
import tls from 'node:tls';
import { fileURLToPath, pathToFileURL } from 'node:url';

const work = process.argv[2];
const { SDN_NODE_BINARY, SDN_SIGNAL_SIGNER_BINARY, SDM_SDK_DIR } = process.env;
if (!work || !SDN_NODE_BINARY || !SDN_SIGNAL_SIGNER_BINARY || !SDM_SDK_DIR) {
  throw new Error('Usage: SDN_NODE_BINARY=<node> SDN_SIGNAL_SIGNER_BINARY=<signer> SDM_SDK_DIR=<sdk 0.14.0> pqc-sdn-e2e.mjs <work dir>');
}

const root = fileURLToPath(new URL('../', import.meta.url));
const sdnJs = path.join(root, 'sdn-js');
const jsRequire = createRequire(path.join(sdnJs, 'package.json'));
const pkgDir = (name) => path.join(sdnJs, 'node_modules', name);
const fromJs = async (spec) => import(pathToFileURL(jsRequire.resolve(spec)).href);
const hex = (b) => Buffer.from(b).toString('hex');
const unhex = (s) => new Uint8Array(Buffer.from(s, 'hex'));
const sha256 = (b) => crypto.createHash('sha256').update(b).digest();
let failures = 0;
const check = (ok, what) => {
  if (!ok) failures += 1;
  console.log(`${ok ? 'PASS' : 'FAIL'} ${what}`);
};
const refusedWith = async (fn, pattern) => {
  try { await fn(); return 'accepted'; } catch (e) { return pattern.test(`${e?.name} ${e?.code} ${e?.message}`) ? true : `${e?.name}: ${e?.message}`; }
};

// 0. Versions on every side.
const sdkVersion = JSON.parse(readFileSync(path.join(SDM_SDK_DIR, 'package.json'), 'utf8')).version;
const hdwVersion = JSON.parse(readFileSync(path.join(pkgDir('hd-wallet-wasm'), 'package.json'), 'utf8')).version;
const goMod = readFileSync(path.join(root, 'sdn-server/go.mod'), 'utf8');
const sdsGo = /spacedatastandards\.org\/lib\/go v(\S+)/.exec(goMod)?.[1];
check(sdkVersion === '0.14.0' && hdwVersion === '2.3.0' && sdsGo === '1.318.0' && /cloudflare\/circl v/.test(goMod),
  `versions: space-data-module-sdk ${sdkVersion}, hd-wallet-wasm ${hdwVersion}, Go SDS ${sdsGo}, circl ${/cloudflare\/circl (v\S+)/.exec(goMod)?.[1]}`);

// sdn-js from source, bundled for Node and for the browser.
const { build } = await fromJs('esbuild');
rmSync(work, { recursive: true, force: true });
mkdirSync(work, { recursive: true });
const entry = `export * as sealed from './src/sealed-rpc.ts';
export * as wallet from './src/crypto/hd-wallet.ts';
export * as ecies from './src/ecies.ts';
export * as moduleArtifact from './src/module-artifact.ts';
export { readNodeTransport } from './src/ui/runtime/sealed-transport.ts';`;
await build({ stdin: { contents: entry, resolveDir: sdnJs, loader: 'ts' }, bundle: true, format: 'esm', platform: 'node', target: 'node22', outfile: path.join(work, 'sdn-js.node.mjs'), logLevel: 'error' });
await build({ stdin: { contents: entry, resolveDir: sdnJs, loader: 'ts' }, bundle: true, format: 'iife', globalName: 'sdnjs', platform: 'browser', target: 'es2022', external: ['node:*', 'module', 'fs', 'path', 'url', 'crypto', 'worker_threads'], outfile: path.join(work, 'sdn-js.browser.js'), logLevel: 'error' });
const sdn = await import(pathToFileURL(path.join(work, 'sdn-js.node.mjs')).href);
const sdk = await import(pathToFileURL(path.join(SDM_SDK_DIR, 'src/bundle/index.js')).href);
const sdkLegacy = await import(pathToFileURL(path.join(sdnJs, 'node_modules/space-data-module-sdk/src/bundle/index.js')).href); // 0.12.0: the last Ed25519 signer
const { ml_dsa65 } = await fromJs('@noble/post-quantum/ml-dsa.js');
const { buildEPMSigningContent } = await import(pathToFileURL(path.join(pkgDir('hd-wallet-wasm'), 'dist/runtime/epm-attestation.mjs')).href);
const fb = await fromJs('flatbuffers');
const { EPM } = await import(pathToFileURL(path.join(pkgDir('spacedatastandards.org'), 'lib/js/EPM/EPM.js')).href);
const updaterManifest = createRequire(import.meta.url)(path.join(root, 'deployment/release/sdn-updater/manifest.js'));
const { buildUpdateManifest } = await import(pathToFileURL(path.join(root, 'deployment/release/sign-update-manifest.mjs')).href);

// 1a. A recovery phrase made now, and its post-quantum identity derived in JS.
await sdn.wallet.initHDWallet();
if (!sdn.wallet.hasEntropy()) sdn.wallet.injectEntropy(crypto.randomBytes(64));
const phrase = await sdn.wallet.generateMnemonic({ wordCount: 24 });
const masterSeed = await sdn.wallet.mnemonicToSeed(phrase, '');
const id = await sdn.wallet.derivePqIdentity(masterSeed, 0);
check(hex(ml_dsa65.keygen(id.authSeed).publicKey) === hex(id.authPublicKey) && hex(ml_dsa65.keygen(id.publicationSeed).publicKey) === hex(id.publicationPublicKey),
  `hd-wallet-wasm ${hdwVersion} and @noble/post-quantum agree on the ML-DSA-65 keys of purposes 0 and 2`);

// The node: its phrase (sealed at rest by the node under a run-time password), a runtime certificate, HTTPS admin.
const keysDir = path.join(work, 'keys');
mkdirSync(keysDir, { recursive: true, mode: 0o700 });
writeFileSync(path.join(keysDir, 'mnemonic'), phrase, { mode: 0o600 });
const tlsDir = path.join(work, 'tls');
mkdirSync(tlsDir, { recursive: true, mode: 0o700 });
const certFile = path.join(tlsDir, 'cert.pem');
const keyFile = path.join(tlsDir, 'key.pem');
const openssl = ['/opt/homebrew/bin/openssl', '/usr/local/bin/openssl', 'openssl'].find((bin) => spawnSync(bin, ['version']).status === 0);
execFileSync(openssl, ['req', '-x509', '-newkey', 'ec', '-pkeyopt', 'ec_paramgen_curve:P-256', '-nodes', '-days', '1', '-subj', '/CN=127.0.0.1',
  '-addext', 'subjectAltName=IP:127.0.0.1', '-keyout', keyFile, '-out', certFile], { stdio: 'ignore' });
chmodSync(keyFile, 0o600);
const ca = readFileSync(certFile);

const freePort = () => new Promise((ok, fail) => {
  const s = net.createServer();
  s.once('error', fail);
  s.listen(0, '127.0.0.1', () => { const { port } = s.address(); s.close(() => ok(port)); });
});
const port = { tcp: await freePort(), admin: await freePort(), kubo: await freePort(), gateway: await freePort() };
const config = {
  mode: 'full',
  network: { listen: [`/ip4/127.0.0.1/tcp/${port.tcp}`], bootstrap: [], max_connections: 64, enable_relay: false, dht_server: false },
  storage: { path: path.join(work, 'data'), max_size: '1GiB' },
  setup: { data_path: work },
  admin: { enabled: true, listen_addr: `127.0.0.1:${port.admin}`, require_auth: true, local_console: true,
    tls_enabled: true, tls_mode: 'static', tls_cert_file: certFile, tls_key_file: keyFile,
    ipfs_api_url: `http://127.0.0.1:${port.kubo}`, ipfs_gateway_url: `http://127.0.0.1:${port.gateway}` },
  asset_pins: { enabled: false, kubo_repo_path: path.join(work, 'kubo') },
  peers: { enable_dht: false, enable_mdns: false, trusted_peers: [] },
  publishing: { enabled: false },
  ingest: { enabled: false, spacetrack_enabled: false, udl_enabled: false },
  flows: { enabled: false, storage_path: path.join(work, 'flows'), services: [], mounts: [] },
  update: { enabled: false },
};
writeFileSync(path.join(work, 'config.json'), JSON.stringify(config, null, 1));
const log = openSync(path.join(work, 'sdn.log'), 'a');
const child = spawn(SDN_NODE_BINARY, ['daemon', '--allow-multi-daemon', '--config', path.join(work, 'config.json')], {
  cwd: work, stdio: ['ignore', log, log],
  env: { ...process.env, HOME: work, SDN_KEY_PASSWORD: crypto.randomBytes(24).toString('hex'),
    SDN_MODULE_SIGNING_AUDIT_LOG: path.join(work, 'module-signing.audit.jsonl'), SDN_UPDATE_SIGNING_AUDIT_LOG: path.join(work, 'update-signing.audit.jsonl') },
});
console.log(`node pid ${child.pid}, admin https://127.0.0.1:${port.admin}`);
const admin = `https://127.0.0.1:${port.admin}`;

/** fetch over the node's HTTPS, trusting only the runtime certificate. */
const nodeFetch = (url, init = {}) => new Promise((resolve, reject) => {
  const req = https.request(url, { method: init.method ?? 'GET', headers: init.headers ?? {}, ca }, (res) => {
    const parts = [];
    res.on('data', (c) => parts.push(c));
    res.on('end', () => resolve(new Response(res.statusCode === 204 ? null : Buffer.concat(parts), { status: res.statusCode, headers: res.headers })));
  });
  req.on('error', reject);
  if (init.body) req.write(Buffer.from(init.body instanceof ArrayBuffer ? new Uint8Array(init.body) : init.body));
  req.end();
});

let browser = null;
try {
  let info;
  for (const t0 = Date.now(); ;) {
    try { const r = await nodeFetch(`${admin}/api/node/info`); if (r.ok) { info = await r.json(); if (info.sealed_transport) break; } } catch { /* not yet */ }
    if (child.exitCode !== null) throw new Error(`the node exited (${child.exitCode}); see ${work}/sdn.log`);
    if (Date.now() - t0 > 240_000) throw new Error('the node did not answer in 240 s');
    await new Promise((r) => setTimeout(r, 500));
  }
  const st = info.sealed_transport;
  console.log(`node up: peer ${info.peer_id}`);

  // 1b + 2. Identity parity and the advert.
  check(st.key_exchange === 'X25519_MLKEM768' && st.symmetric === 'AES_256_GCM' && st.signature_algorithm === 'ML-DSA-65' && st.identity_scheme === 'sdn-pq-hd-purpose-v2',
    `/api/node/info sealed_transport: key_exchange ${st.key_exchange}, symmetric ${st.symmetric}, signature ${st.signature_algorithm}, scheme ${st.identity_scheme}`);
  check(st.encryption_key === hex(id.encryptionPublicKey) && st.encryption_key.length === 2 * 1216,
    `identity parity: the node's 1216-byte X25519+ML-KEM-768 key is hd-wallet-wasm's purpose-1 key (sha256 ${sha256(unhex(st.encryption_key)).toString('hex').slice(0, 16)}…)`);
  check(st.signing_key === hex(id.authPublicKey) && st.signing_key.length === 2 * 1952,
    `identity parity: the node's 1952-byte ML-DSA-65 key is hd-wallet-wasm's purpose-0 key (sha256 ${sha256(unhex(st.signing_key)).toString('hex').slice(0, 16)}…)`);
  check(/^16Uiu2/.test(info.peer_id), `the libp2p PeerID stays a secp256k1 key (${info.peer_id.slice(0, 12)}…)`);

  const epmRes = await nodeFetch(`${admin}/api/node/epm`);
  const epmBytes = new Uint8Array(await epmRes.arrayBuffer());
  const epm = EPM.getSizePrefixedRootAsEPM(new fb.ByteBuffer(epmBytes)).unpack();
  const keys = epm.KEYS ?? [];
  const firstSigning = keys.find((k) => k.KEY_TYPE === 0);
  const hybrid = keys.find((k) => k.ALGORITHM === 'x25519-ml-kem-768');
  const epmSig = unhex(String(epm.SIGNATURE ?? ''));
  const content = buildEPMSigningContent(epm);
  check(epmRes.ok && firstSigning?.ALGORITHM === 'ml-dsa-65' && firstSigning.PUBLIC_KEY === hex(id.authPublicKey) && hybrid?.PUBLIC_KEY === hex(id.encryptionPublicKey),
    `$EPM (${epmBytes.length} bytes) carries the ML-DSA-65 key first and the X25519+ML-KEM-768 key, both the JS-derived keys`);
  check(epmSig.length === 3309 && ml_dsa65.verify(epmSig, content, id.authPublicKey),
    `$EPM SIGNATURE is a ${epmSig.length}-byte ML-DSA-65 signature that @noble/post-quantum verifies over hd-wallet-wasm's canonical content (${content.length} bytes)`);

  // 3. Sealed $RPC from Node.js.
  const node = await sdn.readNodeTransport(admin, nodeFetch);
  const admin0 = await sdn.sealed.sessionSignerFromSeed(id.authSeed.slice());
  const rpc = (request) => sdn.sealed.call(admin, node, admin0, request, { fetchImpl: nodeFetch });
  const viaRpc = await rpc({ method: 'GET', route: '/api/node/info' });
  const rpcInfo = viaRpc.status === 200 ? JSON.parse(new TextDecoder().decode(viaRpc.body)) : {};
  check(viaRpc.status === 200 && rpcInfo.peer_id === info.peer_id,
    `Node.js sdn-js -> Go sealed $RPC (X25519_MLKEM768 + AES-256-GCM, ML-DSA-65 both ways): GET /api/node/info -> ${viaRpc.status}, peer ${rpcInfo.peer_id?.slice(0, 12)}…`);

  const classical = JSON.parse(readFileSync(path.join(root, 'sdn-server/internal/sealed/testdata/classical-js-vector.json'), 'utf8'));
  const pqStale = JSON.parse(readFileSync(path.join(root, 'sdn-server/internal/sealed/testdata/js-vector.json'), 'utf8'));
  const post = async (h) => { const r = await nodeFetch(`${admin}/api/rpc`, { method: 'POST', headers: { 'Content-Type': 'application/x-sds-rpc' }, body: unhex(h) }); return [r.status, (await r.text()).trim()]; };
  const [cStatus, cText] = await post(classical.requestHex);
  const [pStatus, pText] = await post(pqStale.requestHex);
  check(cStatus === 400 && cText === 'sealed command refused' && pStatus === 400 && /timestamp outside/.test(pText),
    `the node refuses the classical $RPC (Ed25519 + X25519 $ENC) at the envelope: ${cStatus} "${cText}"; control: a stale post-quantum envelope passes it and stops at the clock: ${pStatus} "${pText}"`);
  check(await refusedWith(() => sdn.sealed.open(unhex(classical.requestHex)), /ClassicalRefused/) === true,
    'sdn-js open() refuses the classical $RPC envelope (ClassicalRefusedError)');
  const x25519 = crypto.generateKeyPairSync('x25519').publicKey.export({ format: 'der', type: 'spki' }).subarray(-32);
  const wrapClassical = await refusedWith(() => sdn.ecies.eciesWrapForRecipients(crypto.randomBytes(32), [{ publicKey: new Uint8Array(x25519), keyExchange: sdn.ecies.EciesKeyExchange.X25519 }], { context: 'e2e' }), /ClassicalRefused|classical/i);
  const sealClassical = await refusedWith(() => sdn.sealed.seal({ method: 'GET', route: '/', replyKey: new Uint8Array(x25519) }, { recipientPublicKey: node.encryptionKey, signer: admin0 }), /ClassicalRefused|classical|1216/i);
  check(wrapClassical === true && sealClassical === true, `sdn-js refuses classical $ENC: multi-recipient X25519 (${wrapClassical}), a 32-byte reply key (${sealClassical})`);

  // 3b. The same from headless Chromium, on its own TLS connection to the node.
  const playwright = await fromJs('@playwright/test');
  const chromium = playwright.chromium ?? playwright.default.chromium;
  const cache = path.join(process.env.HOME, 'Library/Caches/ms-playwright');
  let shell;
  try {
    const { readdirSync, existsSync } = await import('node:fs');
    for (const dir of readdirSync(cache).filter((d) => /^chromium_headless_shell-\d+$/.test(d)).sort((a, b) => Number(b.split('-')[1]) - Number(a.split('-')[1]))) {
      for (const sub of readdirSync(path.join(cache, dir))) { const bin = path.join(cache, dir, sub, 'chrome-headless-shell'); if (existsSync(bin)) { shell = bin; break; } }
      if (shell) break;
    }
  } catch { /* use playwright's default */ }
  browser = await chromium.launch({ headless: true, ...(shell ? { executablePath: shell } : {}) });
  const context = await browser.newContext({ ignoreHTTPSErrors: true, bypassCSP: true });
  const page = await context.newPage();
  const nav = await page.goto(`${admin}/api/node/info`);
  const tlsState = await nav.securityDetails();
  await page.addScriptTag({ content: readFileSync(path.join(work, 'sdn-js.browser.js'), 'utf8') });
  const fromBrowser = await page.evaluate(async ({ seedHex, classicalHex }) => {
    const u = (s) => new Uint8Array(s.match(/../g).map((b) => parseInt(b, 16)));
    const { sealed, wallet, readNodeTransport } = globalThis.sdnjs;
    await wallet.initHDWallet();
    const node = await readNodeTransport(location.origin);
    const signer = await sealed.sessionSignerFromSeed(u(seedHex));
    const res = await sealed.call(location.origin, node, signer, { method: 'GET', route: '/api/node/info' });
    let refused = 'accepted';
    try { await sealed.open(u(classicalHex)); } catch (e) { refused = e.name; }
    return { status: res.status, peer: JSON.parse(new TextDecoder().decode(res.body)).peer_id, refused, ua: navigator.userAgent };
  }, { seedHex: hex(id.authSeed), classicalHex: classical.requestHex });
  check(fromBrowser.status === 200 && fromBrowser.peer === info.peer_id,
    `headless Chromium sdn-js -> Go sealed $RPC: GET /api/node/info -> ${fromBrowser.status}, peer ${String(fromBrowser.peer).slice(0, 12)}… (${/HeadlessChrome\/[\d.]+/.exec(fromBrowser.ua)?.[0]})`);
  check(fromBrowser.refused === 'ClassicalRefusedError', `headless Chromium sdn-js refuses the classical $RPC envelope (${fromBrowser.refused})`);
  check(tlsState?.protocol === 'TLS 1.3', `headless Chromium reached the PQ-only node over ${tlsState?.protocol} (the server takes no key share but X25519MLKEM768)`);

  // 4a. $REC module: the node's signature (via sealed $RPC) is byte for byte SDK 0.14.0's from the same seed.
  const wasm = new Uint8Array([0, 0x61, 0x73, 0x6d, 1, 0, 0, 0, 0, 9, 4, 0x70, 0x71, 0x63, 0x31, 0x36, 0x32, 0x39, 0x21]); // \0asm v1 + custom section "pqc1629!"
  const pubHex = hex(id.publicationPublicKey);
  const signedByNode = await rpc({ method: 'POST', route: '/api/v1/admin/modules/sign', body: wasm, contentType: 'application/wasm' });
  const receipt = signedByNode.status === 200 ? JSON.parse(new TextDecoder().decode(signedByNode.body)) : {};
  if (signedByNode.status !== 200) console.log(`modules/sign -> ${signedByNode.status} ${new TextDecoder().decode(signedByNode.body).slice(0, 300)}`);
  const sdkSigned = await sdk.signModuleArtifact(wasm, { privateKeySeedHex: hex(id.publicationSeed) });
  check(receipt.algorithm?.toLowerCase() === 'ml-dsa-65' && receipt.public_key_hex === pubHex && receipt.statement_domain === sdk.DOMAIN_MODULE_PUBLICATION_V1
    && receipt.signature_hex === sdkSigned.signature.signatureHex && receipt.content_hash === sdkSigned.canonicalModuleHashHex,
  `$REC module: the node's ML-DSA-65 publication signature (${(receipt.signature_hex ?? '').length / 2} bytes) is SDK ${sdkVersion}'s signModuleArtifact signature byte for byte (content ${String(receipt.content_hash).slice(0, 16)}…)`);
  const sdkVerify = await sdk.verifyModuleArtifact(sdkSigned.wasmBytes, { trustedPublicKeys: [pubHex], requireSignature: true });
  let jsVerify;
  try { jsVerify = sdn.moduleArtifact.verifyNodeSignedModule(sdkSigned.wasmBytes, [pubHex]); } catch (e) { jsVerify = e; }
  check(sdkVerify.verified === true && !(jsVerify instanceof Error), `the SDK-signed $REC artifact verifies in SDK ${sdkVersion} and in sdn-js against the node's publication key`);
  const legacy = await sdkLegacy.signModuleArtifact(wasm, { privateKeySeedHex: crypto.randomBytes(32).toString('hex') });
  const legacyPub = legacy.signature?.publicKeyHex;
  const refuse1 = await refusedWith(() => sdk.verifyModuleArtifact(legacy.wasmBytes, { trustedPublicKeys: [pubHex], requireSignature: true }), /classical_signature_refused/);
  const refuse2 = await refusedWith(() => sdn.moduleArtifact.verifyNodeSignedModule(legacy.wasmBytes, [pubHex]), /classical_signature_refused/);
  const refuse3 = await refusedWith(() => sdk.signModuleArtifact(wasm, { privateKeySeedHex: hex(id.publicationSeed), algorithm: 'ed25519' }), /classical_signature_refused/);
  check(refuse1 === true && refuse2 === true && refuse3 === true,
    `Ed25519 module signatures refused: an SDK 0.12.0 Ed25519 artifact (key ${String(legacyPub).slice(0, 8)}…) by SDK ${sdkVersion} (${refuse1}) and sdn-js (${refuse2}); SDK ${sdkVersion} will not sign Ed25519 (${refuse3})`);

  // 4b. Update manifest: the node signs it (sealed $RPC); SDK 0.14.0 makes the same signature and verifies it.
  const keyId = sha256(id.publicationPublicKey).toString('hex').slice(0, 12);
  const now = Date.now();
  const manifest = buildUpdateManifest({
    updateId: 'pqc-e2e-1629', version: '9.9.9-pqc', channel: 'beta', platform: 'darwin', arch: 'arm64', kind: 'node', keyId, sequence: 1629,
    createdAt: new Date(now).toISOString().replace(/\.\d+Z$/, 'Z'), expiresAt: new Date(now + 86_400_000).toISOString().replace(/\.\d+Z$/, 'Z'),
    bundleBytes: new TextEncoder().encode('bundle'), wasmBytes: wasm,
  });
  const mRes = await rpc({ method: 'POST', route: '/api/v1/admin/updates/sign-manifest', body: new TextEncoder().encode(JSON.stringify(manifest)), contentType: 'application/json' });
  const mSigned = mRes.status === 200 ? JSON.parse(new TextDecoder().decode(mRes.body)) : {};
  if (mRes.status !== 200) console.log(`sign-manifest -> ${mRes.status} ${new TextDecoder().decode(mRes.body).slice(0, 300)}`);
  const mHash = sha256(updaterManifest.canonicalManifestBytes(manifest));
  const mSdk = await sdk.signUpdateStatement({ statementDomain: sdk.DOMAIN_UPDATE_MANIFEST_V1, contentHash: mHash, privateKeySeedHex: hex(id.publicationSeed) });
  const mNodeSig = Buffer.from(String(mSigned.signature ?? ''), 'base64').toString('hex');
  check(mSigned.statement_domain === 'SDN-UPDATE-MANIFEST-V1' && mSigned.content_hash === mHash.toString('hex') && mSigned.public_key_hex === pubHex && mNodeSig === mSdk.signatureHex,
    `update manifest: the node's ML-DSA-65 signature over SDN-UPDATE-MANIFEST-V1 (${mNodeSig.length / 2} bytes) is SDK ${sdkVersion}'s signUpdateStatement byte for byte; Go and JS canonical bytes agree (${mHash.toString('hex').slice(0, 16)}…)`);
  const mVerify = await sdk.verifyUpdateStatement({ ...mSdk, signatureHex: mNodeSig }, { trustedPublicKeys: [pubHex], contentHash: mHash });
  const fleetOptions = { trustedRoots: { [keyId]: mSigned.public_key }, now: new Date(now), platform: 'darwin', arch: 'arm64', currentSequence: 0, bundleHash: manifest.bundle.hash };
  const signedManifest = { ...manifest, signing: { ...manifest.signing, signature: mSigned.signature } };
  let fleetVerify;
  try { fleetVerify = updaterManifest.validateUpdateManifest(signedManifest, fleetOptions); } catch (e) { fleetVerify = e; }
  check(mVerify.verified === true && !(fleetVerify instanceof Error), `the node-signed manifest verifies in SDK ${sdkVersion} and in the JS fleet verifier (sdn-updater)${fleetVerify instanceof Error ? `: ${fleetVerify.message}` : ''}`);
  const mEd = await refusedWith(() => sdk.verifyUpdateStatement({ ...mSdk, algorithm: 'Ed25519', signatureHex: crypto.randomBytes(64).toString('hex') }, { trustedPublicKeys: [pubHex], contentHash: mHash }), /classical_signature_refused/);
  let fleetEd;
  try { updaterManifest.validateUpdateManifest({ ...signedManifest, signing: { ...signedManifest.signing, algorithm: 'Ed25519' } }, fleetOptions); fleetEd = 'accepted'; } catch (e) { fleetEd = /ed25519|algorithm|ML-DSA/i.test(e.message) ? true : e.message; }
  check(mEd === true && fleetEd === true, `Ed25519 update manifests refused: SDK ${sdkVersion} (${mEd}), JS fleet verifier (${fleetEd})`);

  // 4c. Update signal: Go's sdn-update-signal-signer signs a feed with the same seed; SDK 0.14.0 agrees and Go
  //     refuses an Ed25519 signal.
  const feed = path.join(work, 'feed');
  const base = 'https://updates.pqc-e2e.invalid/feed/';
  const lane = 'node/beta/darwin/arm64';
  mkdirSync(path.join(feed, lane, '9.9.9-pqc'), { recursive: true });
  writeFileSync(path.join(feed, lane, 'index.json'), JSON.stringify({
    schema: 'org.spacedatanetwork.update.index.v1', generated_at: new Date(now).toISOString(), feed_base_url: base,
    updates: [{ update_id: 'pqc-e2e-1629', version: '9.9.9-pqc', sequence: 1629, channel: 'beta', target: { platform: 'darwin', arch: 'arm64', kind: 'node' },
      manifest_url: `${base}${lane}/9.9.9-pqc/manifest.json`, carrier_url: `${base}${lane}/9.9.9-pqc/bundle.tar.gz` }],
  }));
  const spki = Buffer.concat([Buffer.from('308207b2300b0609608648016503040312038207a100', 'hex'), Buffer.from(id.publicationPublicKey)]);
  const rootsFile = path.join(work, 'update-roots.json');
  writeFileSync(rootsFile, JSON.stringify({ [keyId]: spki.toString('base64') }));
  const signalKey = crypto.createPrivateKey({ key: Buffer.concat([Buffer.from('3034020100300b060960864801650304031204228020', 'hex'), Buffer.from(id.publicationSeed)]), format: 'der', type: 'pkcs8' })
    .export({ type: 'pkcs8', format: 'pem' });
  const signer = spawnSync(SDN_SIGNAL_SIGNER_BINARY, ['--key-env', 'SDN_E2E_SIGNAL_KEY', '--feed-dir', feed, '--roots', rootsFile], { env: { ...process.env, SDN_E2E_SIGNAL_KEY: signalKey }, encoding: 'utf8' });
  const signalPath = path.join(feed, lane, '9.9.9-pqc', 'signal.json');
  let signal = {};
  try { signal = JSON.parse(readFileSync(signalPath, 'utf8')); } catch { /* checked below */ }
  const canon = (v) => (Array.isArray(v) ? v.map(canon) : v && typeof v === 'object' ? Object.fromEntries(Object.keys(v).sort().map((k) => [k, canon(v[k])])) : v);
  const unsignedSignal = JSON.parse(JSON.stringify(signal));
  if (unsignedSignal.signing) delete unsignedSignal.signing.signature;
  const sHash = sha256(Buffer.from(JSON.stringify(canon(unsignedSignal))));
  const sGoSig = Buffer.from(String(signal.signing?.signature ?? ''), 'base64').toString('hex');
  const sSdk = await sdk.signUpdateStatement({ statementDomain: sdk.DOMAIN_UPDATE_SIGNAL_V1, contentHash: sHash, privateKeySeedHex: hex(id.publicationSeed) });
  check(signer.status === 0 && /verified=/.test(signer.stdout) && signal.signing?.algorithm === 'ML-DSA-65' && sGoSig === sSdk.signatureHex,
    `update signal: Go sdn-update-signal-signer's ML-DSA-65 signature over SDN-UPDATE-SIGNAL-V1 (${sGoSig.length / 2} bytes) is SDK ${sdkVersion}'s byte for byte${signer.status === 0 ? '' : `; signer: ${signer.stderr.trim()}`}`);
  const sVerify = await sdk.verifyUpdateStatement({ ...sSdk, signatureHex: sGoSig }, { trustedPublicKeys: [pubHex], contentHash: sHash });
  check(sVerify.verified === true, `the Go-signed update signal verifies in SDK ${sdkVersion}`);
  const edFeed = path.join(work, 'feed-ed25519');
  cpSync(feed, edFeed, { recursive: true });
  const edSignal = JSON.parse(JSON.stringify(signal));
  edSignal.signing.algorithm = 'Ed25519';
  edSignal.signing.signature = crypto.randomBytes(64).toString('base64');
  writeFileSync(path.join(edFeed, lane, '9.9.9-pqc', 'signal.json'), JSON.stringify(edSignal));
  const goEd = spawnSync(SDN_SIGNAL_SIGNER_BINARY, ['--verify-only', '--feed-dir', edFeed, '--roots', rootsFile], { encoding: 'utf8' });
  const sdkEd = await refusedWith(() => sdk.verifyUpdateStatement({ ...sSdk, algorithm: 'Ed25519', signatureHex: crypto.randomBytes(64).toString('hex') }, { trustedPublicKeys: [pubHex], contentHash: sHash }), /classical_signature_refused/);
  check(goEd.status !== 0 && sdkEd === true, `Ed25519 update signals refused: Go (exit ${goEd.status}: ${goEd.stderr.trim().split('\n').pop()}), SDK ${sdkVersion} (${sdkEd})`);

  // 4d. The one-way Ed25519 -> ML-DSA-65 upgrade-channel ratchet (sdn-server/internal/update/legacy_bridge.go),
  //     through the release workflow's real signer: the default refuses an Ed25519 key; the explicit
  //     --legacy-ed25519-bridge signs only against a pure legacy Ed25519 root set, and what it signs is refused by
  //     every PQ-rooted verifier.
  const ratchetLegacy = crypto.generateKeyPairSync('ed25519');
  const legacySpki = ratchetLegacy.publicKey.export({ type: 'spki', format: 'der' });
  const legacyId = sha256(legacySpki.subarray(-32)).toString('hex').slice(0, 12);
  const legacyRootsFile = path.join(work, 'legacy-update-roots.json');
  writeFileSync(legacyRootsFile, JSON.stringify({ [legacyId]: legacySpki.toString('base64') }));
  const legacyEnv = { ...process.env, SDN_E2E_LEGACY_KEY: ratchetLegacy.privateKey.export({ type: 'pkcs8', format: 'pem' }) };
  const bridgeFeed = path.join(work, 'feed-bridge');
  cpSync(feed, bridgeFeed, { recursive: true });
  const goDefaultEd = spawnSync(SDN_SIGNAL_SIGNER_BINARY, ['--key-env', 'SDN_E2E_LEGACY_KEY', '--feed-dir', bridgeFeed, '--roots', legacyRootsFile], { env: legacyEnv, encoding: 'utf8' });
  const goBridgeOnPQ = spawnSync(SDN_SIGNAL_SIGNER_BINARY, ['--legacy-ed25519-bridge', '--key-env', 'SDN_E2E_LEGACY_KEY', '--feed-dir', bridgeFeed, '--roots', rootsFile], { env: legacyEnv, encoding: 'utf8' });
  check(goDefaultEd.status !== 0 && goBridgeOnPQ.status !== 0 && /classical/i.test(goBridgeOnPQ.stderr),
    `ratchet: the default signer refuses an Ed25519 key (exit ${goDefaultEd.status}); the bridge refuses PQ roots (exit ${goBridgeOnPQ.status}: ${goBridgeOnPQ.stderr.trim().split('\n').pop()})`);
  const goBridge = spawnSync(SDN_SIGNAL_SIGNER_BINARY, ['--legacy-ed25519-bridge', '--key-env', 'SDN_E2E_LEGACY_KEY', '--feed-dir', bridgeFeed, '--roots', legacyRootsFile, '--rollout-window-seconds', '0'], { env: legacyEnv, encoding: 'utf8' });
  let bridgeSignal = {};
  try { bridgeSignal = JSON.parse(readFileSync(path.join(bridgeFeed, lane, '9.9.9-pqc', 'signal.json'), 'utf8')); } catch { /* checked below */ }
  const unsignedBridge = JSON.parse(JSON.stringify(bridgeSignal));
  if (unsignedBridge.signing) delete unsignedBridge.signing.signature;
  const bridgeStatement = Buffer.concat([Buffer.from('SDN-UPDATE-SIGNAL-V1'), Buffer.from([0]), sha256(Buffer.from(JSON.stringify(canon(unsignedBridge))))]);
  const bridgeVerifies = bridgeSignal.signing?.algorithm === 'Ed25519'
    && crypto.verify(null, bridgeStatement, ratchetLegacy.publicKey, Buffer.from(String(bridgeSignal.signing.signature), 'base64'));
  check(goBridge.status === 0 && /verified=/.test(goBridge.stdout) && bridgeVerifies && bridgeSignal.signing?.key_id === legacyId,
    `ratchet: --legacy-ed25519-bridge signs the Ed25519 signal a node on legacy root ${legacyId} takes (it verifies here over SDN-UPDATE-SIGNAL-V1)${goBridge.status === 0 ? '' : `; signer: ${goBridge.stderr.trim()}`}`);
  const pqRefusesBridge = spawnSync(SDN_SIGNAL_SIGNER_BINARY, ['--verify-only', '--feed-dir', bridgeFeed, '--roots', rootsFile], { encoding: 'utf8' });
  const mixedRoots = path.join(work, 'mixed-update-roots.json');
  writeFileSync(mixedRoots, JSON.stringify({ [keyId]: spki.toString('base64'), [legacyId]: legacySpki.toString('base64') }));
  const mixedRefusesBridge = spawnSync(SDN_SIGNAL_SIGNER_BINARY, ['--verify-only', '--feed-dir', bridgeFeed, '--roots', mixedRoots], { encoding: 'utf8' });
  check(pqRefusesBridge.status !== 0 && /classical/i.test(pqRefusesBridge.stderr) && mixedRefusesBridge.status !== 0 && /classical/i.test(mixedRefusesBridge.stderr),
    `ratchet: a PQ-rooted node refuses the Ed25519 bridge signal as classical, with ML-DSA roots only (exit ${pqRefusesBridge.status}) and with an ML-DSA root beside the legacy one (exit ${mixedRefusesBridge.status})`);

  // 5. TLS on the live admin listener.
  const handshake = (opts) => new Promise((resolve) => {
    const s = tls.connect({ host: '127.0.0.1', port: port.admin, ca, servername: undefined, ...opts }, () => {
      const r = { protocol: s.getProtocol(), group: s.getEphemeralKeyInfo()?.name ?? null };
      s.end();
      resolve(r);
    });
    s.on('error', (e) => resolve({ error: e.code ?? e.message }));
  });
  const pq = await handshake({ ecdhCurve: 'X25519MLKEM768' });
  const dflt = await handshake({});
  const v12 = await handshake({ maxVersion: 'TLSv1.2' });
  const classicalOnly = await handshake({ ecdhCurve: 'X25519:P-256' });
  // Node.js does not name a hybrid KEM group (getEphemeralKeyInfo is empty for it), so the group is shown by
  // elimination here and named by OpenSSL below: an X25519MLKEM768-only client completes TLS 1.3, while a
  // client offering only classical groups is refused.
  check(pq.protocol === 'TLSv1.3' && dflt.protocol === 'TLSv1.3' && Boolean(classicalOnly.error),
    `Node.js (OpenSSL ${process.versions.openssl}) live handshakes: an X25519MLKEM768-only client -> ${pq.protocol ?? pq.error}; a default client -> ${dflt.protocol ?? dflt.error}`);
  check(Boolean(v12.error) && Boolean(classicalOnly.error), `refused: TLS 1.2 (${v12.error ?? 'accepted'}), a classical-only key share X25519:P-256 (${classicalOnly.error ?? 'accepted'})`);
  if (openssl) {
    const sc = (args) => spawnSync(openssl, ['s_client', '-connect', `127.0.0.1:${port.admin}`, '-CAfile', certFile, ...args], { input: '', encoding: 'utf8' });
    const o = sc(['-groups', 'X25519MLKEM768', '-brief']);
    const group = /Negotiated TLS1\.3 group: (\S+)/.exec(`${o.stdout}${o.stderr}`)?.[1];
    const o12 = sc(['-tls1_2', '-brief']);
    const version = execFileSync(openssl, ['version'], { encoding: 'utf8' }).trim();
    check(group === 'X25519MLKEM768' && o12.status !== 0, `${version} s_client: TLS 1.3 group ${group}; TLS 1.2 refused (exit ${o12.status})`);
  }
} catch (error) {
  failures += 1;
  console.log(`FAIL ${error?.stack ?? error}`);
} finally {
  if (browser) await browser.close().catch(() => {});
  child.kill('SIGTERM');
  await new Promise((r) => { if (child.exitCode !== null) r(); else { child.once('exit', r); setTimeout(() => { child.kill('SIGKILL'); r(); }, 15_000); } });
}
console.log(failures === 0 ? 'pqc-sdn-e2e: ALL PASS' : `pqc-sdn-e2e: ${failures} FAILED (node log: ${work}/sdn.log)`);
assert.equal(failures, 0);
