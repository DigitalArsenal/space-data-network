/**
 * A page's own profile against a real node (stack #4030): the page signs and
 * encrypts it, the node asks for it over the network, checks it and reads it
 * only while it is one of the readers, and the other way round.
 */
import { expect, it } from 'vitest';
import { spawn } from 'node:child_process';
import { once } from 'node:events';
import { mkdtemp, readFile, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { createInterface } from 'node:readline';
import { setTimeout as delay } from 'node:timers/promises';
import { fileURLToPath } from 'node:url';
import { privateKeyFromRaw } from '@libp2p/crypto/keys';
import { noise } from '@libp2p/noise';
import { tcp } from '@libp2p/tcp';
import { yamux } from '@libp2p/yamux';
import { multiaddr } from '@multiformats/multiaddr';
import { Builder } from 'flatbuffers';
import { createLibp2p } from 'libp2p';
import { AddressT } from 'spacedatastandards.org/lib/js/EPM/Address.js';
import { EPM, EPMT } from 'spacedatastandards.org/lib/js/EPM/EPM.js';
import { EntityType } from 'spacedatastandards.org/lib/js/EPM/EntityType.js';
import { deriveIdentity, initHDWallet } from './crypto/hd-wallet';
import { createLocalFlatSqlStore } from './local-flatsql';
import { requestPeerEpm } from './peer-epm';
import {
  adoptRootEpm,
  isEncryptedEpm,
  openEpm,
  readEpm,
  readPeerEpm,
  readRootEpm,
  savePeerEpm,
  saveRootEpm,
  serveEpm,
  verifyPeerEpm,
  type RootEpm,
} from './root-epm';
import { publishedSchema } from './test-schema-helper';

const openStore = () =>
  createLocalFlatSqlStore({
    schemas: ['EPM', 'OGR'].map((code) => ({ standardId: code, tableName: code, fileId: `$${code}`, ...publishedSchema(code) })),
  });

function pack(profile: EPMT): Uint8Array {
  const builder = new Builder(1024);
  EPM.finishSizePrefixedEPMBuffer(builder, profile.pack(builder));
  return builder.asUint8Array().slice();
}

function profileOf(name: string): Uint8Array {
  const profile = new EPMT();
  profile.DN = name;
  profile.EMAIL = 'synthetic@example.invalid';
  profile.ADDRESS = new AddressT();
  profile.ALTERNATE_NAMES = ['Ærøskøbing', ''];
  return pack(profile);
}

it('keeps, encrypts and exchanges the root EPM of a page with a real node', async () => {
  await initHDWallet();
  const dir = await mkdtemp(join(tmpdir(), 'root-epm-e2e-'));
  const bin = join(dir, 'epm-host');
  const go = fileURLToPath(new URL('../../scripts/go-with-wasmedge.sh', import.meta.url));
  const build = spawn(go, ['test', '-tags=noplugin', '-c', '-o', bin, './internal/epm'], { cwd: new URL('../../sdn-server', import.meta.url) });
  let output = '';
  build.stdout.on('data', (data) => { output += data; });
  build.stderr.on('data', (data) => { output += data; });
  const [code] = await once(build, 'close');
  expect(code, output).toBe(0);
  const child = spawn(bin, ['-test.run=^TestRootEPMInteropHost$', '-test.timeout=4m'], { env: { ...process.env, SDN_ROOT_EPM_INTEROP_DIR: dir } });
  const exited = once(child, 'close');
  const answers: Array<{ Error: string; CID: string; DN: string; Email: string; Encrypted: boolean }> = [];
  child.stdout.on('data', (data) => { output += data; });
  createInterface({ input: child.stderr }).on('line', (line) => {
    if (line.startsWith('{"Error"')) answers.push(JSON.parse(line));
    else output += `${line}\n`;
  });

  const identity = await deriveIdentity(globalThis.crypto.getRandomValues(new Uint8Array(64)));
  const stranger = await deriveIdentity(globalThis.crypto.getRandomValues(new Uint8Array(64)));
  const page = await createLibp2p({
    privateKey: privateKeyFromRaw(identity.identityKey.privateKey) as never,
    transports: [tcp()], connectionEncrypters: [noise()], streamMuxers: [yamux()],
  });
  const store = await openStore();
  const other = await openStore();
  try {
    expect(page.peerId.toString()).toBe(identity.peerId);
    let address = '';
    for (let attempt = 0; !address && attempt < 1200; attempt += 1) {
      if (child.exitCode !== null) throw new Error(output);
      address = await readFile(join(dir, 'addr'), 'utf8').catch(() => '');
      if (!address) await delay(100);
    }
    const node = address.split('/p2p/')[1];
    /** What the node reads when it asks this page for its EPM. */
    const nodeReads = async () => {
      const count = answers.length;
      child.stdin.write(`${identity.peerId}\n`);
      while (answers.length === count) {
        if (child.exitCode !== null) throw new Error(output);
        await delay(25);
      }
      return answers[count];
    };

    // A new node says its public keys and nothing else.
    expect(await readRootEpm(store, identity)).toBeNull();
    const bare = await saveRootEpm(store, identity, pack(new EPMT()), { clear: true, readers: [] });
    expect(isEncryptedEpm(bare.record)).toBe(false);
    expect(readEpm(bare.open)).toMatchObject({ DN: null, EMAIL: null, KEYS: { length: 3 } });

    await page.dial(multiaddr(address));
    const met = await savePeerEpm(store, await requestPeerEpm(page, { targetPeerId: node }), node);
    expect(met.encryptionKey).toHaveLength(1216);
    let root: RootEpm = bare;
    const stop = await serveEpm(page, async (peerId) =>
      !peerId || peerId === identity.peerId ? root.record : ((await readPeerEpm(store, peerId))?.record ?? null));
    expect(await nodeReads()).toEqual({ Error: '', CID: bare.cid, DN: '', Email: '', Encrypted: false });

    // Its owner fills in details, for the node alone.
    const forNode = { clear: false, readers: [{ id: node, key: met.encryptionKey! }] };
    root = await saveRootEpm(store, identity, profileOf('SYNTHETIC-PAGE'), forNode);
    expect(isEncryptedEpm(root.record)).toBe(true);
    expect(new TextDecoder().decode(root.record)).not.toContain('SYNTHETIC-PAGE');
    expect(readEpm(root.open).PREVIOUS_EPM_CID).toBe(bare.cid);
    expect(await nodeReads()).toEqual({ Error: '', CID: root.cid, DN: 'SYNTHETIC-PAGE', Email: 'synthetic@example.invalid', Encrypted: true });

    // The node's own is encrypted for the page now.
    const answered = await requestPeerEpm(page, { targetPeerId: node });
    const held = await savePeerEpm(store, answered);
    expect(held.peerId).toBe(node);
    expect(isEncryptedEpm(held.record)).toBe(true);
    expect(readEpm((await openEpm(store, identity, held.record))!).DN).toBe('SYNTHETIC-NODE');
    expect(await openEpm(store, stranger, held.record)).toBeNull();
    expect(readEpm(held.record)).toMatchObject({ DN: null, SIGNATURE_ALGORITHM: 'ml-dsa-65' });
    expect((await savePeerEpm(store, met.record)).cid).toBe(held.cid);

    // An ordinary record: one of its kind in SQL, its details for its readers.
    const sql = 'SELECT _cid, DN FROM "EPM_SEALED@root"';
    expect((await store.query(sql, 'EPM')).rows).toEqual([[expect.anything(), null]]);
    expect((await store.query(sql, 'EPM', { readerKeys: [identity.encryptionKey.privateKey] })).rows).toEqual([[expect.anything(), 'SYNTHETIC-PAGE']]);
    expect((await store.query('SELECT count(*) FROM "EPM@root"', 'EPM')).rows).toEqual([[0]]);

    // Nothing is signed again unless something changed.
    expect(await saveRootEpm(store, identity, root.open, forNode)).toEqual(root);
    expect(await readRootEpm(store, identity)).toEqual(root);

    // Another device of the same owner takes it over with its readers, and changes it.
    const taken = await adoptRootEpm(other, identity, root.record, root.readers);
    expect([taken.cid, readEpm(taken.open).DN, taken.sharing]).toEqual([root.cid, 'SYNTHETIC-PAGE', forNode]);
    const changed = await saveRootEpm(other, identity, profileOf('SYNTHETIC-RENAMED'), { clear: false, readers: [] });
    expect((await adoptRootEpm(store, identity, changed.record, changed.readers)).cid).toBe(changed.cid);
    expect((await adoptRootEpm(store, identity, root.record, root.readers)).cid).toBe(changed.cid);
    root = changed;
    expect(await nodeReads()).toEqual({ Error: '', CID: changed.cid, DN: '', Email: '', Encrypted: true });
    await expect(adoptRootEpm(other, stranger, changed.record, changed.readers)).rejects.toThrow('another peer');

    // The same, for everyone.
    root = await saveRootEpm(store, identity, changed.open, { clear: true, readers: [] });
    expect(await nodeReads()).toEqual({ Error: '', CID: root.cid, DN: 'SYNTHETIC-RENAMED', Email: 'synthetic@example.invalid', Encrypted: false });
    expect((await verifyPeerEpm(other, root.record, identity.peerId)).cid).toBe(root.cid);

    // A changed byte, or the profile of another peer, is refused.
    for (const record of [root.record, changed.record, held.record]) {
      for (const at of [record.length >> 1, record.length - 4000]) {
        const tampered = record.slice();
        tampered[at] ^= 1;
        await expect(verifyPeerEpm(store, tampered)).rejects.toThrow();
      }
    }
    // So is one whose lengths and offsets point anywhere, without following them.
    const began = Date.now();
    for (const record of [root.record, held.record]) {
      for (let at = 0; at < 2048; at += 4) {
        const damaged = record.slice();
        new DataView(damaged.buffer).setInt32(at, 0x7ffffff0, true);
        // What a record in the clear has between its fields is not signed: a change there is none to the profile.
        const read = await verifyPeerEpm(store, damaged).catch(() => null);
        if (read) expect(readEpm(read.record)).toEqual(readEpm(record));
      }
    }
    expect(Date.now() - began).toBeLessThan(60_000);
    await expect(savePeerEpm(store, root.record, node)).rejects.toThrow('another peer');

    // A large one, for everyone.
    const large = readEpm(profileOf('SYNTHETIC-LARGE'));
    large.PHOTO = `data:image/jpeg;base64,${'A'.repeat(90_000)}`;
    large.ENTITY_TYPE = EntityType.User;
    root = await saveRootEpm(store, identity, pack(large), { clear: true, readers: [] });
    expect(await nodeReads()).toEqual({ Error: '', CID: root.cid, DN: 'SYNTHETIC-LARGE', Email: 'synthetic@example.invalid', Encrypted: false });

    // Large ones, and several of them, are read back.
    for (const person of [stranger, await deriveIdentity(globalThis.crypto.getRandomValues(new Uint8Array(64)))]) {
      const theirs = await openStore();
      const forPage = { clear: false, readers: [{ id: identity.peerId, key: identity.encryptionKey.publicKey }] };
      const sent = await saveRootEpm(theirs, person, pack(large), forPage);
      expect((await readRootEpm(theirs, person))?.cid).toBe(sent.cid);
      await theirs.destroy();
      await savePeerEpm(store, sent.record);
      const read = await readPeerEpm(store, person.peerId);
      expect(readEpm((await openEpm(store, identity, read!.record))!).PHOTO).toBe(large.PHOTO);
    }
    await expect(requestPeerEpm(page, { targetPeerId: node, subjectPeerId: stranger.peerId })).rejects.toThrow('not found');
    await stop();
    expect((await nodeReads()).Error).not.toBe('');
  } finally {
    await page.stop();
    await store.destroy();
    await other.destroy();
    child.stdin.end();
    const [status] = await exited;
    expect(status, output).toBe(0);
    await rm(dir, { recursive: true, force: true });
  }
}, 290_000);
