import { describe, it, expect, beforeAll } from 'vitest';
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';

import {
  ChannelKeys,
  encryptChannelMessage,
  decryptChannelMessage,
  channelChatTopic,
} from './channel-keys';
import { EciesKeyExchange } from './ecies';
import {
  initHDWallet,
  x25519PublicKey,
  hybridPublicKey,
  ClassicalRefusedError,
  secp256k1PublicKey,
} from './crypto/hd-wallet';

const toHex = (b: Uint8Array) => Array.from(b, (x) => x.toString(16).padStart(2, '0')).join('');
function hex(s: string): Uint8Array {
  const out = new Uint8Array(s.length / 2);
  for (let i = 0; i < out.length; i++) out[i] = parseInt(s.slice(i * 2, i * 2 + 2), 16);
  return out;
}

interface Party {
  id: string;
  priv: Uint8Array;
  pub: Uint8Array;
  kx: EciesKeyExchange;
}

async function party(id: string, seed: string, kx: EciesKeyExchange = EciesKeyExchange.X25519_MLKEM768): Promise<Party> {
  if (kx === EciesKeyExchange.X25519_MLKEM768) {
    // A 96-byte X25519+ML-KEM-768 seed (#1629), test-only.
    const priv = hex(seed.repeat(96));
    return { id, priv, pub: await hybridPublicKey(priv), kx };
  }
  const priv = hex(seed.repeat(32).slice(0, 64));
  const pub = kx === EciesKeyExchange.Secp256k1
    ? await secp256k1PublicKey(priv)
    : await x25519PublicKey(priv);
  return { id, priv, pub, kx };
}

describe('ChannelKeys — group-chat key management', () => {
  beforeAll(async () => {
    await initHDWallet();
  });

  it('wraps the channel content key one-to-many to a post-quantum member set', async () => {
    const ch = await ChannelKeys.create('chat-room-1');
    expect(ch.epoch).toBe(1);
    expect(ch.getContentKey().length).toBe(32);

    const alice = await party('alice', '11');
    const bob = await party('bob', '22');
    const carol = await party('carol', '33');
    for (const p of [alice, bob, carol]) {
      ch.addMember({ id: p.id, publicKey: p.pub, keyExchange: p.kx });
    }

    const envs = await ch.wrapForMembers();
    expect(envs.length).toBe(3);
    const want = toHex(ch.getContentKey());
    const byId = new Map(envs.map((e) => [e.memberId, e]));

    for (const p of [alice, bob, carol]) {
      const e = byId.get(p.id)!;
      expect(e.epoch).toBe(1);
      const got = await ChannelKeys.unwrapForMember(p.priv, e.encBytes, e.kmfBytes, ch.context);
      expect(toHex(got)).toBe(want);
    }

    // Non-member can't recover the key from someone else's envelope.
    const mallory = await party('mallory', '44');
    const aliceEnv = byId.get('alice')!;
    await expect(ChannelKeys.unwrapForMember(mallory.priv, aliceEnv.encBytes, aliceEnv.kmfBytes, ch.context)).rejects.toThrow();
  });

  it('refuses a classical member (#1629)', async () => {
    const ch = await ChannelKeys.create('chat-room-classical');
    const alice = await party('alice', '11');
    const bob = await party('bob', '22', EciesKeyExchange.Secp256k1);
    ch.addMember({ id: alice.id, publicKey: alice.pub, keyExchange: alice.kx });
    ch.addMember({ id: bob.id, publicKey: bob.pub, keyExchange: bob.kx });
    await expect(ch.wrapForMembers()).rejects.toThrow(ClassicalRefusedError);
  });

  it('rekeys on member removal for forward secrecy', async () => {
    const ch = await ChannelKeys.create('chat-room-2');
    const alice = await party('alice', '55');
    const bob = await party('bob', '66');
    ch.addMember({ id: alice.id, publicKey: alice.pub, keyExchange: alice.kx });
    ch.addMember({ id: bob.id, publicKey: bob.pub, keyExchange: bob.kx });

    const before = toHex(ch.getContentKey());
    const env1 = await ch.wrapForMembers();

    ch.removeMember('bob');
    expect(ch.epoch).toBe(2);
    const after = toHex(ch.getContentKey());
    expect(after).not.toBe(before);

    const env2 = await ch.wrapForMembers();
    expect(env2.length).toBe(1);
    expect(env2[0].memberId).toBe('alice');
    const aliceNew = await ChannelKeys.unwrapForMember(alice.priv, env2[0].encBytes, env2[0].kmfBytes, ch.context);
    expect(toHex(aliceNew)).toBe(after);

    // Bob's OLD envelope still only yields the OLD key, never the rotated one.
    const bobOldEnv = env1.find((e) => e.memberId === 'bob')!;
    const bobOld = await ChannelKeys.unwrapForMember(bob.priv, bobOldEnv.encBytes, bobOldEnv.kmfBytes, ch.context);
    expect(toHex(bobOld)).toBe(before);
    expect(toHex(bobOld)).not.toBe(after);

    expect(() => ch.removeMember('bob')).toThrow();
  });

  it('encrypts/decrypts channel messages (GCM + sender signature)', async () => {
    const ch = await ChannelKeys.create('chat-room-msg');
    const key = ch.getContentKey();
    const senderSeed = hex('77'.repeat(32));
    const plaintext = new TextEncoder().encode('hello channel — привет 🚀');

    const env = await encryptChannelMessage(key, senderSeed, ch.context, ch.epoch, plaintext, {
      timestampMs: 1_750_000_000_000,
    });
    // Envelope must not leak plaintext.
    expect(toHex(env)).not.toContain(toHex(plaintext));

    const msg = await decryptChannelMessage(key, env, ch.context);
    expect(toHex(msg.plaintext)).toBe(toHex(plaintext));
    expect(msg.epoch).toBe(ch.epoch);
    expect(msg.timestampMs).toBe(1_750_000_000_000);

    // Wrong key fails; tampered ciphertext fails; tampered signature fails.
    await expect(decryptChannelMessage(new Uint8Array(32), env, ch.context)).rejects.toThrow();
    const tampered = env.slice();
    tampered[tampered.length - 1] ^= 1;
    await expect(decryptChannelMessage(key, tampered, ch.context)).rejects.toThrow();
    const encLen = new DataView(env.buffer, env.byteOffset).getUint32(0, true);
    const badSig = env.slice();
    badSig[4 + encLen] ^= 1;
    await expect(decryptChannelMessage(key, badSig, ch.context)).rejects.toThrow();
    // Context mismatch rejected.
    await expect(decryptChannelMessage(key, env, 'other-context')).rejects.toThrow();
  });

  it('matches the Go cross-runtime message vector (decrypt + byte-identical re-encrypt)', async () => {
    interface MessageVector {
      contentKeyHex: string;
      senderSeedHex: string;
      senderPubHex: string;
      context: string;
      epoch: number;
      nonceHex: string;
      timestampMs: number;
      plaintextHex: string;
      envelopeHex: string;
      chatTopic: string;
    }
    const vectors: MessageVector[] = JSON.parse(
      readFileSync(
        fileURLToPath(new URL('./testdata/channel_message_vectors.json', import.meta.url)),
        'utf8',
      ),
    );
    expect(vectors.length).toBeGreaterThan(0);
    for (const v of vectors) {
      // JS decrypts the Go-produced envelope.
      const msg = await decryptChannelMessage(hex(v.contentKeyHex), hex(v.envelopeHex), v.context);
      expect(toHex(msg.plaintext)).toBe(v.plaintextHex);
      expect(msg.epoch).toBe(v.epoch);
      expect(msg.timestampMs).toBe(v.timestampMs);
      expect(toHex(msg.senderPublicKey)).toBe(v.senderPubHex);
      // JS re-encrypts with the same deterministic inputs → byte-identical envelope.
      const env = await encryptChannelMessage(
        hex(v.contentKeyHex),
        hex(v.senderSeedHex),
        v.context,
        v.epoch,
        hex(v.plaintextHex),
        { nonce: hex(v.nonceHex), timestampMs: v.timestampMs },
      );
      expect(toHex(env)).toBe(v.envelopeHex);
      // Topic naming agrees.
      expect(channelChatTopic('chat-room-vector')).toBe(v.chatTopic);
    }
  });

  it('guards empty/invalid inputs', async () => {
    const ch = await ChannelKeys.create('empty');
    await expect(ch.wrapForMembers()).rejects.toThrow();
    expect(() => ch.addMember({ id: '', publicKey: new Uint8Array([1]), keyExchange: EciesKeyExchange.X25519 })).toThrow();
    expect(() => ch.addMember({ id: 'x', publicKey: new Uint8Array(0), keyExchange: EciesKeyExchange.X25519 })).toThrow();
    await expect(ChannelKeys.create('')).rejects.toThrow();
  });
});
