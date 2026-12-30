#!/usr/bin/env node
/**
 * End-to-end verification of delegated scenario lease statements, requester
 * $EPM construction, and requestModuleGrant forwarding (#4476 / #4475).
 *
 * Exercises the built `sdn-js/dist/index.mjs` bundle with real hd-wallet-wasm
 * ML-DSA-65 + secp256k1 keys and canonical FlatBuffers `$LCH` / `$EPM` frames.
 */
import assert from 'node:assert/strict';
import crypto from 'node:crypto';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';
import * as flatbuffers from 'flatbuffers';
import { EPM } from 'spacedatastandards.org/lib/js/EPM/EPM.js';
import { KeyType } from 'spacedatastandards.org/lib/js/EPM/KeyType.js';
import { LCH } from 'spacedatastandards.org/lib/js/LCH/LCH.js';

const __filename = fileURLToPath(import.meta.url);
const __dirname = path.dirname(__filename);
const packageRoot = path.resolve(__dirname, '..');
const distIndexUrl = pathToFileURL(path.join(packageRoot, 'dist/index.mjs')).href;

const sdnJs = await import(distIndexUrl);
const {
  MODULE_DELIVERY_DELEGATION_CHAIN,
  MODULE_DELIVERY_DELEGATION_STATEMENT_HEADER,
  MODULE_DELIVERY_KEY_STATEMENT_HEADER,
  MODULE_DELIVERY_KEY_STATEMENT_V3_HEADER,
  assertModuleDeliveryDelegationProof,
  assertModuleDeliveryKeyProof,
  buildModuleDeliveryKeyStatement,
  buildModuleDeliveryRequesterEpm,
  deriveIdentity,
  initHDWallet,
  moduleDeliveryDelegationStatement,
  moduleDeliveryKeyStatementV3,
  requestModuleGrant,
  signModuleDeliveryDelegationProof,
  verify,
} = sdnJs;

const ready = await initHDWallet();
assert.equal(ready, true, 'hd-wallet-wasm must initialize');

function base58(buf) {
  const alphabet = '123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz';
  let n = BigInt(`0x${buf.toString('hex')}`);
  let out = '';
  while (n > 0n) {
    out = alphabet[Number(n % 58n)] + out;
    n /= 58n;
  }
  for (const byte of buf) {
    if (byte !== 0) break;
    out = `1${out}`;
  }
  return out;
}

function makeAccountWallet() {
  const { privateKey, publicKey } = crypto.generateKeyPairSync('ec', { namedCurve: 'secp256k1' });
  const jwk = publicKey.export({ format: 'jwk' });
  const x = Buffer.from(jwk.x, 'base64url');
  const y = Buffer.from(jwk.y, 'base64url');
  const compressed = Buffer.concat([Buffer.from([y[31] & 1 ? 3 : 2]), x]);
  const body = Buffer.concat([
    Buffer.from('0488b21e', 'hex'),
    Buffer.from([3]),
    crypto.randomBytes(4),
    Buffer.from('80000000', 'hex'),
    crypto.randomBytes(32),
    compressed,
  ]);
  const dsha = (b) =>
    crypto.createHash('sha256').update(crypto.createHash('sha256').update(b).digest()).digest();
  const xpub = base58(Buffer.concat([body, dsha(body).subarray(0, 4)]));
  return {
    xpub,
    keyPath: "m/44'/0'/0'",
    publicKeyHex: compressed.toString('hex'),
    signStatement(statementBytes) {
      return {
        keyPath: "m/44'/0'/0'",
        accountXpub: xpub,
        publicKeyHex: compressed.toString('hex'),
        signedPayloadHex: Buffer.from(statementBytes).toString('hex'),
        signatureHex: crypto
          .sign('sha256', Buffer.from(statementBytes), { key: privateKey, dsaEncoding: 'der' })
          .toString('hex'),
        algorithm: 'secp256k1',
        encoding: 'der',
      };
    },
  };
}

function compareUtf16(a, b) {
  return a < b ? -1 : a > b ? 1 : 0;
}

function canonicalJson(value) {
  if (Array.isArray(value)) return `[${value.map(canonicalJson).join(',')}]`;
  if (value && typeof value === 'object') {
    const keys = Object.keys(value).sort(compareUtf16);
    return `{${keys.map((k) => `${JSON.stringify(k)}:${canonicalJson(value[k])}`).join(',')}}`;
  }
  return JSON.stringify(value);
}

/** Independently rebuild RFC 8785 JCS from a decoded FlatBuffers $EPM, matching epm_content.cpp. */
function jcsFromDecodedEpm(epm) {
  const keys = [];
  for (let i = 0; i < epm.keysLength(); i += 1) {
    const k = epm.KEYS(i);
    const entry = {};
    if (k.PUBLIC_KEY()) entry.PUBLIC_KEY = k.PUBLIC_KEY().trim();
    if (k.XPUB()) entry.XPUB = k.XPUB().trim();
    if (k.KEY_TYPE() === KeyType.Signing) entry.KEY_TYPE = 'Signing';
    else if (k.KEY_TYPE() === KeyType.Encryption) entry.KEY_TYPE = 'Encryption';
    if (k.KEY_PATH()) entry.KEY_PATH = k.KEY_PATH().trim();
    if (k.ALGORITHM()) entry.ALGORITHM = k.ALGORITHM().trim();
    keys.push(entry);
  }
  const chainProofs = [];
  for (let i = 0; i < epm.chainProofsLength(); i += 1) {
    const cp = epm.CHAIN_PROOFS(i);
    const entry = {};
    if (cp.CHAIN()) entry.CHAIN = cp.CHAIN().trim();
    if (cp.ADDRESS()) entry.ADDRESS = cp.ADDRESS().trim();
    if (cp.PUBLIC_KEY()) entry.PUBLIC_KEY = cp.PUBLIC_KEY().trim();
    if (cp.KEY_PATH()) entry.KEY_PATH = cp.KEY_PATH().trim();
    if (cp.SIGNATURE()) entry.SIGNATURE = cp.SIGNATURE().trim();
    if (cp.SIGNED_PAYLOAD()) entry.SIGNED_PAYLOAD = cp.SIGNED_PAYLOAD().trim();
    if (cp.ALGORITHM()) entry.ALGORITHM = cp.ALGORITHM().trim();
    if (cp.ENCODING()) entry.ENCODING = cp.ENCODING().trim();
    chainProofs.push(entry);
  }
  return canonicalJson({
    KEYS: keys,
    ENTITY_TYPE: 'User',
    SIGNATURE_TIMESTAMP: Number(epm.SIGNATURE_TIMESTAMP()),
    SIGNATURE_ALGORITHM: epm.SIGNATURE_ALGORITHM().trim(),
    CHAIN_PROOFS: chainProofs,
  });
}

const origin = 'https://spaceaware.io';
const nowSec = Math.floor(Date.now() / 1000);
const expiresSec = nowSec + 3600;
const wallet = makeAccountWallet();
const authorIdentity = await deriveIdentity(new Uint8Array(crypto.randomBytes(64)), 0);
const tempViewerIdentity = await deriveIdentity(new Uint8Array(crypto.randomBytes(64)), 0);

// 1. Exact wire format of sdn-module-delivery-key/3 and sdn-module-delivery-delegation/1
assert.equal(MODULE_DELIVERY_KEY_STATEMENT_HEADER, 'sdn-module-delivery-key/2');
assert.equal(MODULE_DELIVERY_KEY_STATEMENT_V3_HEADER, 'sdn-module-delivery-key/3');
assert.equal(MODULE_DELIVERY_DELEGATION_CHAIN, 'sdn-module-delivery-delegation');
assert.equal(MODULE_DELIVERY_DELEGATION_STATEMENT_HEADER, 'sdn-module-delivery-delegation/1');

const unsortedModules = [
  'com.spaceaware.console-modules',
  'com.orbpro.maneuver',
  'com.spaceaware.console-modules',
];
const expectedModulesLine = 'modules:com.orbpro.maneuver,com.spaceaware.console-modules';
const tempPubHex = Buffer.from(tempViewerIdentity.signingKey.publicKey).toString('hex');
const authorPubHex = Buffer.from(authorIdentity.signingKey.publicKey).toString('hex');

const v3StmtBytes = moduleDeliveryKeyStatementV3({
  sessionPublicKey: tempViewerIdentity.signingKey.publicKey,
  accountXpub: wallet.xpub,
  origin,
  expiresAtSeconds: expiresSec,
  modules: unsortedModules,
});
assert.equal(
  new TextDecoder().decode(v3StmtBytes),
  `sdn-module-delivery-key/3\nml-dsa-65:${tempPubHex}\nxpub:${wallet.xpub}\norigin:${origin}\nexpires:${expiresSec}\n${expectedModulesLine}\n`,
  'v3 statement must match exact 6-line LF-terminated wire format with sorted deduped modules',
);

const delegStmtBytes = moduleDeliveryDelegationStatement({
  delegatePublicKey: tempViewerIdentity.signingKey.publicKey,
  accountXpub: wallet.xpub,
  origin,
  expiresAtSeconds: expiresSec,
  modules: unsortedModules,
});
assert.equal(
  new TextDecoder().decode(delegStmtBytes),
  `sdn-module-delivery-delegation/1\nml-dsa-65:${tempPubHex}\nxpub:${wallet.xpub}\norigin:${origin}\nexpires:${expiresSec}\n${expectedModulesLine}\n`,
  'delegation/1 statement must match exact 6-line LF-terminated wire format with sorted deduped modules',
);

// 2. Reject malformed/wildcard/whitespace/comma/empty module lists
for (const badModules of [
  [],
  [''],
  ['*'],
  ['com.spaceaware.*'],
  ['com.spaceaware.console-modules '],
  [' com.spaceaware.console-modules'],
  ['com.spaceaware.a\tcom.spaceaware.b'],
  ['com.spaceaware.a\ncom.spaceaware.b'],
  ['com.spaceaware.a\rcom.spaceaware.b'],
  ['com.spaceaware.a,com.spaceaware.b'],
]) {
  assert.throws(
    () =>
      moduleDeliveryKeyStatementV3({
        sessionPublicKey: tempViewerIdentity.signingKey.publicKey,
        accountXpub: wallet.xpub,
        origin,
        expiresAtSeconds: expiresSec,
        modules: badModules,
      }),
    `v3 statement must reject invalid modules ${JSON.stringify(badModules)}`,
  );
  assert.throws(
    () =>
      moduleDeliveryDelegationStatement({
        delegatePublicKey: tempViewerIdentity.signingKey.publicKey,
        accountXpub: wallet.xpub,
        origin,
        expiresAtSeconds: expiresSec,
        modules: badModules,
      }),
    `delegation/1 statement must reject invalid modules ${JSON.stringify(badModules)}`,
  );
}

// 3. Direct wallet-signed v3 scenario lease $EPM (CHAIN_PROOFS = [walletV3Proof])
const walletV3Proof = wallet.signStatement(v3StmtBytes);
assertModuleDeliveryKeyProof(walletV3Proof, tempViewerIdentity.signingKey.publicKey);

const v3EpmBytes = await buildModuleDeliveryRequesterEpm({
  signingKey: tempViewerIdentity.signingKey,
  proof: walletV3Proof,
  timestampSeconds: nowSec,
});
const v3Epm = EPM.getRootAsEPM(new flatbuffers.ByteBuffer(v3EpmBytes));
assert.equal(v3Epm.keysLength(), 2);
assert.equal(v3Epm.KEYS(0).ALGORITHM(), 'ml-dsa-65');
assert.equal(v3Epm.KEYS(0).PUBLIC_KEY(), tempPubHex);
assert.equal(v3Epm.KEYS(1).ALGORITHM(), 'secp256k1');
assert.equal(v3Epm.KEYS(1).KEY_PATH(), "m/44'/0'/0'");
assert.equal(v3Epm.KEYS(1).XPUB(), wallet.xpub);
assert.equal(v3Epm.SIGNATURE_ALGORITHM(), 'ml-dsa-65');
assert.equal(Number(v3Epm.SIGNATURE_TIMESTAMP()), nowSec);
assert.equal(v3Epm.chainProofsLength(), 1);
assert.equal(v3Epm.CHAIN_PROOFS(0).CHAIN(), null);
assert.equal(v3Epm.CHAIN_PROOFS(0).KEY_PATH(), "m/44'/0'/0'");
assert.equal(v3Epm.CHAIN_PROOFS(0).SIGNED_PAYLOAD(), walletV3Proof.signedPayloadHex);
assert.equal(
  await verify(
    tempViewerIdentity.signingKey.publicKey,
    new TextEncoder().encode(jcsFromDecodedEpm(v3Epm)),
    Uint8Array.from(Buffer.from(v3Epm.SIGNATURE(), 'hex')),
  ),
  true,
  'v3 requester $EPM ML-DSA-65 signature must verify over reconstructed JCS',
);

// 4. Zero-prompt session-delegated scenario lease (Proof A /2 + Proof B /1)
const parentV2StmtBytes = buildModuleDeliveryKeyStatement({
  sessionPublicKey: authorIdentity.signingKey.publicKey,
  accountXpub: wallet.xpub,
  origin,
  expiresAtSeconds: expiresSec,
});
const parentWalletProof = wallet.signStatement(parentV2StmtBytes);

const delegationProof = await signModuleDeliveryDelegationProof({
  authorSigningKey: authorIdentity.signingKey,
  delegatePublicKey: tempViewerIdentity.signingKey.publicKey,
  accountXpub: wallet.xpub,
  origin,
  expiresAtSeconds: expiresSec,
  modules: unsortedModules,
});
assert.equal(delegationProof.chain, 'sdn-module-delivery-delegation');
assert.equal(delegationProof.keyPath, 'sdn-module-delivery-delegation/1');
assert.equal(delegationProof.publicKeyHex, authorPubHex);
assert.equal(delegationProof.algorithm, 'ml-dsa-65');
assert.equal(delegationProof.encoding, 'raw-ml-dsa-65');
assert.equal(delegationProof.signedPayloadHex, Buffer.from(delegStmtBytes).toString('hex'));
assert.equal(delegationProof.signatureHex.length, 3309 * 2);
assert.equal(
  await verify(
    authorIdentity.signingKey.publicKey,
    delegStmtBytes,
    Uint8Array.from(Buffer.from(delegationProof.signatureHex, 'hex')),
  ),
  true,
  'Proof B raw ML-DSA-65 signature must verify under author session public key',
);
assertModuleDeliveryDelegationProof(delegationProof, {
  delegatePublicKey: tempViewerIdentity.signingKey.publicKey,
  accountXpub: wallet.xpub,
});

const delegatedEpmBytes = await buildModuleDeliveryRequesterEpm({
  signingKey: tempViewerIdentity.signingKey,
  proof: parentWalletProof,
  delegationProof,
  timestampSeconds: nowSec,
});
const delegatedEpm = EPM.getRootAsEPM(new flatbuffers.ByteBuffer(delegatedEpmBytes));
assert.equal(delegatedEpm.keysLength(), 2);
assert.equal(delegatedEpm.KEYS(0).ALGORITHM(), 'ml-dsa-65');
assert.equal(delegatedEpm.KEYS(0).PUBLIC_KEY(), tempPubHex);
assert.equal(delegatedEpm.KEYS(1).ALGORITHM(), 'secp256k1');
assert.equal(delegatedEpm.KEYS(1).KEY_PATH(), "m/44'/0'/0'");
assert.equal(delegatedEpm.KEYS(1).XPUB(), wallet.xpub);
assert.equal(delegatedEpm.chainProofsLength(), 2);

const cp0 = delegatedEpm.CHAIN_PROOFS(0);
assert.equal(cp0.CHAIN(), null);
assert.equal(cp0.KEY_PATH(), "m/44'/0'/0'");
assert.equal(cp0.PUBLIC_KEY(), wallet.publicKeyHex);
assert.equal(cp0.ALGORITHM(), 'secp256k1');
assert.equal(cp0.ENCODING(), 'der');
assert.equal(cp0.SIGNED_PAYLOAD(), parentWalletProof.signedPayloadHex);
assert.equal(cp0.SIGNATURE(), parentWalletProof.signatureHex);

const cp1 = delegatedEpm.CHAIN_PROOFS(1);
assert.equal(cp1.CHAIN(), 'sdn-module-delivery-delegation');
assert.equal(cp1.ADDRESS(), null);
assert.equal(cp1.KEY_PATH(), 'sdn-module-delivery-delegation/1');
assert.equal(cp1.PUBLIC_KEY(), authorPubHex);
assert.equal(cp1.ALGORITHM(), 'ml-dsa-65');
assert.equal(cp1.ENCODING(), 'raw-ml-dsa-65');
assert.equal(cp1.SIGNED_PAYLOAD(), delegationProof.signedPayloadHex);
assert.equal(cp1.SIGNATURE(), delegationProof.signatureHex);

assert.equal(
  await verify(
    tempViewerIdentity.signingKey.publicKey,
    new TextEncoder().encode(jcsFromDecodedEpm(delegatedEpm)),
    Uint8Array.from(Buffer.from(delegatedEpm.SIGNATURE(), 'hex')),
  ),
  true,
  'delegated requester $EPM ML-DSA-65 signature must verify over reconstructed JCS (including CHAIN on Proof B)',
);

// 5. Delegation chain refusal checks
await assert.rejects(
  () =>
    buildModuleDeliveryRequesterEpm({
      signingKey: tempViewerIdentity.signingKey,
      proof: walletV3Proof,
      delegationProof,
    }),
  /sdn-module-delivery-key\/2|names another session key/,
  'v3 wallet proof must not be accepted as parent of a delegation chain',
);
await assert.rejects(
  () =>
    buildModuleDeliveryRequesterEpm({
      signingKey: authorIdentity.signingKey,
      proof: parentWalletProof,
      delegationProof,
    }),
  /names another delegate key/,
  'delegated EPM must reject signing key that does not match delegatePublicKey',
);
const longerDelegationProof = await signModuleDeliveryDelegationProof({
  authorSigningKey: authorIdentity.signingKey,
  delegatePublicKey: tempViewerIdentity.signingKey.publicKey,
  accountXpub: wallet.xpub,
  origin,
  expiresAtSeconds: expiresSec + 60,
  modules: unsortedModules,
});
await assert.rejects(
  () =>
    buildModuleDeliveryRequesterEpm({
      signingKey: tempViewerIdentity.signingKey,
      proof: parentWalletProof,
      delegationProof: longerDelegationProof,
    }),
  /outlives account key proof/,
  'delegated EPM must reject delegation proof whose expiry exceeds parent wallet proof',
);
const otherOriginDelegationProof = await signModuleDeliveryDelegationProof({
  authorSigningKey: authorIdentity.signingKey,
  delegatePublicKey: tempViewerIdentity.signingKey.publicKey,
  accountXpub: wallet.xpub,
  origin: 'https://evil.example',
  expiresAtSeconds: expiresSec,
  modules: unsortedModules,
});
await assert.rejects(
  () =>
    buildModuleDeliveryRequesterEpm({
      signingKey: tempViewerIdentity.signingKey,
      proof: parentWalletProof,
      delegationProof: otherOriginDelegationProof,
    }),
  /another origin/,
  'delegated EPM must reject delegation proof bound to a different origin host',
);

// 6. requestModuleGrant forwards moduleDeliveryDelegationProof into the $LCH requesterEpm
const providerIdentity = await deriveIdentity(new Uint8Array(crypto.randomBytes(64)), 0);
let capturedChallengeBytes = null;
const captureTransport = {
  async dialProtocol(_peerId, _protocolId, payload) {
    capturedChallengeBytes = Uint8Array.from(payload);
    throw new Error('stop-after-lch-capture');
  },
  async fetchCIDBytes() {
    throw new Error('unexpected fetchCIDBytes');
  },
};

await assert.rejects(
  () =>
    requestModuleGrant(captureTransport, {
      serverDescriptor: {
        peerId: providerIdentity.peerId,
        publicKey: Buffer.from(providerIdentity.identityKey.publicKey).toString('hex'),
        relayAddresses: [`/ip4/127.0.0.1/tcp/4001/ws/p2p/${providerIdentity.peerId}`],
      },
      requesterIdentity: {
        ...tempViewerIdentity,
        moduleDeliveryKeyProof: parentWalletProof,
        moduleDeliveryDelegationProof: delegationProof,
      },
      moduleId: 'com.spaceaware.console-modules',
      requesterDomain: 'spaceaware.io',
      requestedTimeoutMs: 60_000,
    }),
  /stop-after-lch-capture/,
);

assert.ok(capturedChallengeBytes, 'requestModuleGrant must dial with an $LCH frame');
const lch = LCH.getRootAsLCH(new flatbuffers.ByteBuffer(capturedChallengeBytes));
assert.equal(lch.REQUESTER_XPUB(), wallet.xpub, '$LCH REQUESTER_XPUB must carry author account xpub');
const wireEpmBytes = lch.requesterEpmArray();
assert.ok(wireEpmBytes && wireEpmBytes.length > 0, '$LCH must embed requesterEpm');
const wireEpm = EPM.getRootAsEPM(new flatbuffers.ByteBuffer(wireEpmBytes));
assert.equal(wireEpm.chainProofsLength(), 2, 'wire $LCH requesterEpm must carry [parentWalletProof, delegationProof]');
assert.equal(wireEpm.CHAIN_PROOFS(1).CHAIN(), 'sdn-module-delivery-delegation');
assert.equal(wireEpm.CHAIN_PROOFS(1).KEY_PATH(), 'sdn-module-delivery-delegation/1');
assert.equal(
  await verify(
    tempViewerIdentity.signingKey.publicKey,
    new TextEncoder().encode(jcsFromDecodedEpm(wireEpm)),
    Uint8Array.from(Buffer.from(wireEpm.SIGNATURE(), 'hex')),
  ),
  true,
  'wire $LCH requesterEpm signature must verify under temporary ML-DSA-65 signing key',
);

// Missing parent proof with delegationProof must fail before dialing
await assert.rejects(
  () =>
    requestModuleGrant(captureTransport, {
      serverDescriptor: {
        peerId: providerIdentity.peerId,
        publicKey: Buffer.from(providerIdentity.identityKey.publicKey).toString('hex'),
        relayAddresses: [`/ip4/127.0.0.1/tcp/4001/ws/p2p/${providerIdentity.peerId}`],
      },
      requesterIdentity: {
        ...tempViewerIdentity,
        moduleDeliveryDelegationProof: delegationProof,
      },
      moduleId: 'com.spaceaware.console-modules',
      requesterDomain: 'spaceaware.io',
      requestedTimeoutMs: 60_000,
    }),
  /moduleDeliveryDelegationProof requires moduleDeliveryKeyProof/,
);

console.log('PASS module-delivery-delegation E2E: /3 statement, /1 delegation statement + Proof B, requester $EPM JCS/ML-DSA-65, and requestModuleGrant forwarding verified');
