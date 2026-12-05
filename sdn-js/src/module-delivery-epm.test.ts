import { beforeAll, describe, expect, it } from 'vitest';
import * as flatbuffers from 'flatbuffers';
import { EPM } from 'spacedatastandards.org/lib/js/EPM/EPM.js';

import {
  ClassicalRefusedError,
  MLDSA65_PUBLIC_KEY_SIZE,
  MLDSA65_SIGNATURE_SIZE,
  initHDWallet,
  mlDsa65PublicKey,
  verify,
} from './crypto/hd-wallet';
import {
  MODULE_DELIVERY_KEY_STATEMENT_HEADER,
  assertModuleDeliveryKeyProof,
  buildModuleDeliveryKeyStatement,
  buildModuleDeliveryRequesterEpm,
  type ModuleDeliveryKeyProof,
} from './module-delivery-epm';

// A syntactically valid account xpub (the EPM builder does not decode it; the
// key server matches the string and reads the key it encodes).
const XPUB =
  'xpub6CUGRUonZSQ4TWtTMmzXdrXDtypWKiKrhko4egpiMZbpiaQL2jkwSB1icqYh2cfDfVxdx4df189oLKnC5fSwqPfgyP3hooxujYzAu3fDVmz';
const ORIGIN = 'https://spaceaware.io';

function hex(bytes: Uint8Array): string {
  return Array.from(bytes, (b) => b.toString(16).padStart(2, '0')).join('');
}

function proofFor(statement: Uint8Array): ModuleDeliveryKeyProof {
  return {
    keyPath: "m/44'/0'/0'",
    accountXpub: XPUB,
    publicKeyHex: '02'.padEnd(66, '1'),
    signedPayloadHex: hex(statement),
    // The account key's ECDSA-DER signature is the key server's to check; the
    // EPM carries it verbatim.
    signatureHex: '3044022000',
    algorithm: 'secp256k1',
    encoding: 'der',
  };
}

// RFC 8785 for the EPM signing content (modules common/epm/epm_content.cpp).
function canonicalJson(value: unknown): string {
  if (Array.isArray(value)) return `[${value.map(canonicalJson).join(',')}]`;
  if (value && typeof value === 'object') {
    const record = value as Record<string, unknown>;
    return `{${Object.keys(record).sort().map((k) => `${JSON.stringify(k)}:${canonicalJson(record[k])}`).join(',')}}`;
  }
  return JSON.stringify(value);
}

describe('module-delivery requester EPM (post-quantum)', () => {
  let seed: Uint8Array;
  let publicKey: Uint8Array;

  beforeAll(async () => {
    await initHDWallet();
    seed = new Uint8Array(32).map((_, i) => (i * 37 + 11) & 0xff);
    publicKey = await mlDsa65PublicKey(seed);
  });

  it('builds the exact version 2 statement modules common/epm/epm_key_proof.h verifies', () => {
    const statement = buildModuleDeliveryKeyStatement({
      sessionPublicKey: publicKey,
      accountXpub: XPUB,
      origin: ORIGIN,
      expiresAtSeconds: 1_800_000_000,
    });
    expect(new TextDecoder().decode(statement)).toBe(
      `${MODULE_DELIVERY_KEY_STATEMENT_HEADER}\n` +
        `ml-dsa-65:${hex(publicKey)}\n` +
        `xpub:${XPUB}\n` +
        `origin:${ORIGIN}\n` +
        'expires:1800000000\n',
    );
    expect(MODULE_DELIVERY_KEY_STATEMENT_HEADER).toBe('sdn-module-delivery-key/2');
    expect(hex(publicKey)).toHaveLength(3904);
  });

  it('refuses a statement for a classical 32-byte session key', () => {
    expect(() =>
      buildModuleDeliveryKeyStatement({
        sessionPublicKey: new Uint8Array(32).fill(1),
        accountXpub: XPUB,
        origin: ORIGIN,
        expiresAtSeconds: 1_800_000_000,
      }),
    ).toThrow(ClassicalRefusedError);
  });

  it('signs the requester EPM with pure ML-DSA-65 over its JCS content', async () => {
    const statement = buildModuleDeliveryKeyStatement({
      sessionPublicKey: publicKey,
      accountXpub: XPUB,
      origin: ORIGIN,
      expiresAtSeconds: 1_800_000_000,
    });
    const bytes = await buildModuleDeliveryRequesterEpm({
      signingKey: { privateKey: seed, publicKey },
      proof: proofFor(statement),
      timestampSeconds: 1_700_000_000,
    });
    const epm = EPM.getRootAsEPM(new flatbuffers.ByteBuffer(bytes));
    expect(epm.SIGNATURE_ALGORITHM()).toBe('ml-dsa-65');
    const session = epm.KEYS(0)!;
    expect(session.ALGORITHM()).toBe('ml-dsa-65');
    expect(session.PUBLIC_KEY()).toBe(hex(publicKey));
    expect(epm.KEYS(1)!.ALGORITHM()).toBe('secp256k1');
    expect(epm.CHAIN_PROOFS(0)!.SIGNED_PAYLOAD()).toBe(hex(statement));

    const signature = Uint8Array.from(
      (epm.SIGNATURE() ?? '').match(/../g)!.map((b) => parseInt(b, 16)),
    );
    expect(signature).toHaveLength(MLDSA65_SIGNATURE_SIZE);
    expect(publicKey).toHaveLength(MLDSA65_PUBLIC_KEY_SIZE);
    const content = canonicalJson({
      KEYS: [
        { PUBLIC_KEY: hex(publicKey), KEY_TYPE: 'Signing', ALGORITHM: 'ml-dsa-65' },
        {
          PUBLIC_KEY: '02'.padEnd(66, '1'),
          XPUB,
          KEY_TYPE: 'Signing',
          KEY_PATH: "m/44'/0'/0'",
          ALGORITHM: 'secp256k1',
        },
      ],
      ENTITY_TYPE: 'User',
      SIGNATURE_TIMESTAMP: 1_700_000_000,
      SIGNATURE_ALGORITHM: 'ml-dsa-65',
      CHAIN_PROOFS: [
        {
          PUBLIC_KEY: '02'.padEnd(66, '1'),
          KEY_PATH: "m/44'/0'/0'",
          SIGNATURE: '3044022000',
          SIGNED_PAYLOAD: hex(statement),
          ALGORITHM: 'secp256k1',
          ENCODING: 'der',
        },
      ],
    });
    expect(await verify(publicKey, new TextEncoder().encode(content), signature)).toBe(true);
  });

  it('refuses version 1 (ed25519) statements, another session key, and Ed25519 session keys', async () => {
    const v1 = new TextEncoder().encode(
      `sdn-module-delivery-key/1\ned25519:${'ab'.repeat(32)}\nxpub:${XPUB}\norigin:${ORIGIN}\nexpires:1800000000\n`,
    );
    expect(() => assertModuleDeliveryKeyProof(proofFor(v1), publicKey)).toThrow(ClassicalRefusedError);

    const other = buildModuleDeliveryKeyStatement({
      sessionPublicKey: await mlDsa65PublicKey(new Uint8Array(32).fill(9)),
      accountXpub: XPUB,
      origin: ORIGIN,
      expiresAtSeconds: 1_800_000_000,
    });
    expect(() => assertModuleDeliveryKeyProof(proofFor(other), publicKey)).toThrow(/another session key/);

    await expect(
      buildModuleDeliveryRequesterEpm({
        signingKey: { privateKey: new Uint8Array(32).fill(5), publicKey: new Uint8Array(32).fill(6) },
        proof: proofFor(other),
      }),
    ).rejects.toThrow(ClassicalRefusedError);
  });
});
