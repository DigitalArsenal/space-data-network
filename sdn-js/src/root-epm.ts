/**
 * The root EPM of a page (stack #4030): the profile of the node a page is,
 * signed by the page's own lasting key and kept in its FlatSQL store like any
 * other record.
 *
 * It is the same architecture as a server's (sdn-server internal/epm):
 *   - source `root` holds this node's own EPM, source `peers` those of others;
 *   - only the public keys are in the clear. The details are encrypted for the
 *     readers the owner chose, or sent in the clear when the owner says so;
 *   - who can read it is a $OGR record encrypted for the owner alone, because
 *     an encrypted record does not name its readers;
 *   - nothing is signed again unless the profile or its readers change.
 *
 * The store must have the EPM and OGR standards.
 */
import * as flatbuffers from 'flatbuffers';
import type { Libp2p, Stream } from '@libp2p/interface';
import { privateKeyFromRaw, publicKeyFromRaw } from '@libp2p/crypto/keys';
import { peerIdFromPublicKey, peerIdFromString } from '@libp2p/peer-id';
import { multiaddr } from '@multiformats/multiaddr';
import { CID } from 'multiformats/cid';
import * as raw from 'multiformats/codecs/raw';
import { sha256 } from 'multiformats/hashes/sha2';
import { CryptoKeyT } from 'spacedatastandards.org/lib/js/EPM/CryptoKey.js';
import { EPM, EPMT } from 'spacedatastandards.org/lib/js/EPM/EPM.js';
import { KeyType } from 'spacedatastandards.org/lib/js/EPM/KeyType.js';
import { epmKeyRole } from 'spacedatastandards.org/lib/js/EPM/epmKeyRole.js';
import { OGR, OGRT } from 'spacedatastandards.org/lib/js/OGR/OGR.js';
import { OGRTreeNodeT } from 'spacedatastandards.org/lib/js/OGR/OGRTreeNode.js';
import { ogrRecordKind } from 'spacedatastandards.org/lib/js/OGR/ogrRecordKind.js';
import { buildEPMSigningContent } from './crypto/epm-attestation';
import { sign, verify } from './crypto/hd-wallet';
import type { DerivedIdentity } from './crypto/types';
import { createHeliaSDNNode } from './helia';
import type { LocalFlatSqlIngestRecord, LocalFlatSqlRecordStore } from './local-flatsql';
import { PEER_EPM_PROTOCOL_ID } from './peer-epm';

const ROOT = 'root';
const PEERS = 'peers';
const SEALED = '_SEALED';
const SIGNING = 'ml-dsa-65';
const ENCRYPTION = 'x25519-ml-kem-768';
const text = new TextEncoder();
/** Records read at once: 64 of the largest a node takes (192 KiB) fit in the 16 MiB one query may answer. */
const PAGE = 64;
const PAGE_BYTES = 16 * 1024 * 1024;

/** Someone the details of an EPM are encrypted for. */
export interface EpmReader {
  /** Their peer ID. */
  id: string;
  /** The encryption key of their EPM: X25519 and ML-KEM-768, 1,216 bytes. */
  key: Uint8Array;
}

/** Who can read the details of an EPM. Its public keys are always in the clear. */
export interface EpmSharing {
  /** Sends the details unencrypted. */
  clear: boolean;
  /** Who can open encrypted details, besides their owner. */
  readers: EpmReader[];
}

/** This node's own EPM. */
export interface RootEpm {
  /** The published record, size-prefixed: a $EPM, or a #EPM with its details encrypted. */
  record: Uint8Array;
  cid: string;
  /** What its owner sees: the same record in the clear, size-prefixed. */
  open: Uint8Array;
  sharing: EpmSharing;
  /** The list of who can read it, encrypted for its owner, as another device of the owner needs it. */
  readers: Uint8Array;
}

/** What the signatures of a peer's EPM prove. */
export interface PeerEpm {
  peerId: string;
  cid: string;
  record: Uint8Array;
  signingKey: Uint8Array;
  /** What records for this peer are encrypted with, when it has one. */
  encryptionKey: Uint8Array | null;
  revision: bigint;
  signedAt: bigint;
}

const hex = (bytes: ArrayLike<number>): string =>
  Array.from(bytes, (byte) => byte.toString(16).padStart(2, '0')).join('');

function unhex(value: unknown): Uint8Array {
  const digits = String(value ?? '').trim();
  if (!/^(?:[0-9a-f]{2})+$/i.test(digits)) return new Uint8Array(0);
  return Uint8Array.from(digits.match(/../g)!, (pair) => parseInt(pair, 16));
}

const same = (a: Uint8Array, b: Uint8Array): boolean => a.length === b.length && a.every((byte, i) => byte === b[i]);

/** A record without its length, however it came. */
function bare(record: Uint8Array): Uint8Array {
  const view = new DataView(record.buffer, record.byteOffset, record.byteLength);
  return record.length > 8 && view.getUint32(0, true) === record.length - 4 ? record.subarray(4) : record;
}

function sizePrefixed(record: Uint8Array): Uint8Array {
  const payload = bare(record);
  const out = new Uint8Array(4 + payload.length);
  new DataView(out.buffer).setUint32(0, payload.length, true);
  out.set(payload, 4);
  return out;
}

const fileIdentifier = (record: Uint8Array): string => String.fromCharCode(...bare(record).subarray(4, 8));
export const isEncryptedEpm = (record: Uint8Array): boolean => fileIdentifier(record) === '#EPM';

/** The address of an EPM: of its record as published, with its length when it is in the clear, without it when encrypted. */
export async function epmCid(record: Uint8Array): Promise<string> {
  const bytes = isEncryptedEpm(record) ? bare(record) : sizePrefixed(record);
  return CID.createV1(raw.code, await sha256.digest(bytes)).toString();
}

/**
 * FlatBuffers reads 0 past the end of its bytes and follows any length and
 * offset. An EPM comes from anyone, so one that points outside itself, or at
 * the same bytes over and over, is refused as it is read.
 */
class CheckedBytes extends flatbuffers.ByteBuffer {
  private left: number;
  constructor(bytes: Uint8Array) {
    super(bytes);
    this.left = 16 * bytes.length;
  }
  private check(offset: number, size: number): void {
    if (offset < 0 || size < 0 || offset + size > this.capacity()) throw new Error('This EPM is damaged');
  }
  private spend(size: number): void {
    if ((this.left -= size) < 0) throw new Error('This EPM is damaged');
  }
  override readUint8(offset: number): number {
    this.check(offset, 1);
    return super.readUint8(offset);
  }
  override readUint16(offset: number): number {
    this.check(offset, 2);
    return super.readUint16(offset);
  }
  override readInt32(offset: number): number {
    this.check(offset, 4);
    return super.readInt32(offset);
  }
  override __vector_len(offset: number): number {
    const length = super.__vector_len(offset);
    this.check(0, length);
    this.spend(length);
    return length;
  }
  override __string(offset: number, encoding?: flatbuffers.Encoding): string | Uint8Array {
    const at = offset + this.readInt32(offset);
    const length = this.readInt32(at);
    this.check(at + 4, length);
    this.check(0, length);
    this.spend(length);
    return super.__string(offset, encoding);
  }
}

/**
 * The fields of an EPM. Those of an encrypted one are its public keys and what
 * its signature needs; the rest is absent.
 */
export function readEpm(record: Uint8Array): EPMT {
  const id = fileIdentifier(record);
  if (id !== '$EPM' && id !== '#EPM') throw new Error('Not an EPM');
  const epm = EPM.getRootAsEPM(new CheckedBytes(bare(record)));
  if (id === '$EPM') return epm.unpack();
  const view = new EPMT();
  for (let i = 0; i < epm.keysLength(); i += 1) {
    const key = epm.KEYS(i);
    if (key) view.KEYS.push(key.unpack());
  }
  for (let i = 0; i < epm.multiformatAddressLength(); i += 1) view.MULTIFORMAT_ADDRESS.push(epm.MULTIFORMAT_ADDRESS(i));
  for (let i = 0; i < epm.chainProofsLength(); i += 1) {
    const proof = epm.CHAIN_PROOFS(i);
    if (proof) view.CHAIN_PROOFS.push(proof.unpack());
  }
  view.ENTITY_TYPE = epm.ENTITY_TYPE();
  view.SIGNATURE_TIMESTAMP = epm.SIGNATURE_TIMESTAMP();
  view.SIGNATURE_ALGORITHM = epm.SIGNATURE_ALGORITHM();
  view.REVISION_SEQ = epm.REVISION_SEQ();
  view.PREVIOUS_EPM_CID = epm.PREVIOUS_EPM_CID();
  view.EXPIRES_AT_MS = epm.EXPIRES_AT_MS();
  view.REVOKED = epm.REVOKED();
  for (let i = 0; i < epm.transportBindingSignatureLength(); i += 1) {
    view.TRANSPORT_BINDING_SIGNATURE.push(epm.TRANSPORT_BINDING_SIGNATURE(i)!);
  }
  return view;
}

const signingContent = (epm: EPMT): Uint8Array => buildEPMSigningContent(epm as unknown as Record<string, unknown>);

/** What an EPM says, without what every signature changes. */
function statement(epm: EPMT): string {
  const said = Object.assign(new EPMT(), epm);
  said.SIGNATURE_TIMESTAMP = 0n;
  said.REVISION_SEQ = 0n;
  said.PREVIOUS_EPM_CID = null;
  said.TRANSPORT_BINDING_SIGNATURE = [];
  return new TextDecoder().decode(signingContent(said));
}

const sameSharing = (a: EpmSharing, b: EpmSharing): boolean =>
  a.clear === b.clear &&
  a.readers.length === b.readers.length &&
  a.readers.every((reader, i) => reader.id === b.readers[i].id && same(reader.key, b.readers[i].key));

/** What the key of a peer ID signs so that its other keys belong to it. */
function bindingPreimage(peerId: string, transport: CryptoKeyT, signingKey: Uint8Array, revision: bigint): Uint8Array {
  return text.encode(
    'SDN-EPM-TRANSPORT-BINDING-V1\0' +
      [
        peerId,
        String(transport.ALGORITHM || 'ed25519').trim().toLowerCase(),
        String(transport.PUBLIC_KEY).trim().toLowerCase(),
        SIGNING,
        hex(signingKey),
        revision,
      ].join('\0'),
  );
}

/** The public keys a node needs on the network: all an EPM holds unless its owner fills in more. */
function nodeKeys(identity: DerivedIdentity): CryptoKeyT[] {
  return (
    [
      [identity.signingKey.publicKey, SIGNING, KeyType.Signing, epmKeyRole.IDENTITY_SIGNING],
      [identity.encryptionKey.publicKey, ENCRYPTION, KeyType.Encryption, epmKeyRole.ENCRYPTION],
      [identity.identityKey.publicKey, 'secp256k1', KeyType.Signing, epmKeyRole.TRANSPORT_PEER_ID],
    ] as const
  ).map(([key, algorithm, type, role]) => new CryptoKeyT(hex(key), null, null, null, null, algorithm, type, null, algorithm, null, role));
}

/** `profile` signed as the EPM of this node, in the clear. */
async function signEpm(identity: DerivedIdentity, profile: EPMT, previous: RootEpm | null): Promise<EPMT> {
  const epm = Object.assign(new EPMT(), profile);
  const last = previous && readEpm(previous.open);
  epm.KEYS = nodeKeys(identity);
  epm.MULTIFORMAT_ADDRESS = [`/ipns/${identity.peerId}`];
  epm.CHAIN_PROOFS = [];
  epm.EXPIRES_AT_MS = 0n;
  epm.REVOKED = false;
  epm.SIGNATURE = null;
  epm.SIGNATURE_ALGORITHM = SIGNING;
  const now = BigInt(Math.floor(Date.now() / 1000));
  const signedAt = last?.SIGNATURE_TIMESTAMP ?? 0n;
  epm.SIGNATURE_TIMESTAMP = now > signedAt ? now : signedAt;
  epm.REVISION_SEQ = (last?.REVISION_SEQ ?? 0n) + 1n;
  epm.PREVIOUS_EPM_CID = previous?.cid ?? null;
  const binding = bindingPreimage(identity.peerId, epm.KEYS[2], identity.signingKey.publicKey, epm.REVISION_SEQ);
  epm.TRANSPORT_BINDING_SIGNATURE = Array.from(await privateKeyFromRaw(identity.identityKey.privateKey).sign(binding));
  epm.SIGNATURE = hex(await sign(identity.signingKey.privateKey, signingContent(epm)));
  return epm;
}

function packEpm(epm: EPMT): Uint8Array {
  const builder = new flatbuffers.Builder(16 * 1024);
  EPM.finishSizePrefixedEPMBuffer(builder, epm.pack(builder));
  return builder.asUint8Array().slice();
}

const readersGroup = (owner: string): string => `${owner}/epm-readers`;

/** RFC 8785 (JCS) quoted string for the canonical $OGR signing preimage. */
function jcsQuote(value: string): string {
  let out = '"';
  for (let i = 0; i < value.length; i += 1) {
    const code = value.charCodeAt(i);
    if (code === 0x22) out += '\\"';
    else if (code === 0x5c) out += '\\\\';
    else if (code === 0x08) out += '\\b';
    else if (code === 0x09) out += '\\t';
    else if (code === 0x0a) out += '\\n';
    else if (code === 0x0c) out += '\\f';
    else if (code === 0x0d) out += '\\r';
    else if (code < 0x20) out += `\\u${code.toString(16).padStart(4, '0')}`;
    else out += value[i];
  }
  return `${out}"`;
}

/** The list of who can read the EPM of a revision, signed. */
async function packReaders(identity: DerivedIdentity, revision: bigint, readers: EpmReader[]): Promise<Uint8Array> {
  const list = new OGRT();
  list.GROUP_ID = readersGroup(identity.peerId);
  list.RECORD_ID = `${list.GROUP_ID}/${revision}`;
  list.KIND = ogrRecordKind.GROUP_EPOCH;
  list.REVISION_SEQ = revision;
  list.CREATED_AT_MS = BigInt(Date.now());
  list.TREEKEM_NODES = readers.map((reader, i) => new OGRTreeNodeT(i, Array.from(reader.key), [], reader.id));
  list.SIGNATURE_ALGORITHM = SIGNING;
  // Canonical RFC 8785 (JCS) projection of the $OGR signing fields: names in order, defaults omitted.
  const fields = [
    `"CREATED_AT_MS":${Number(list.CREATED_AT_MS)}`,
    `"GROUP_ID":${jcsQuote(list.GROUP_ID)}`,
    `"KIND":"GROUP_EPOCH"`,
    `"RECORD_ID":${jcsQuote(list.RECORD_ID)}`,
    `"REVISION_SEQ":${Number(revision)}`,
    `"SIGNATURE_ALGORITHM":${jcsQuote(SIGNING)}`,
  ];
  if (readers.length) {
    const nodes = readers.map((reader, i) => {
      const parts = i ? [`"NODE_INDEX":${i}`] : [];
      parts.push(`"PUBLIC_KEY":${jcsQuote(hex(reader.key))}`, `"RECIPIENT_KEY_ID":${jcsQuote(reader.id)}`);
      return `{${parts.join(',')}}`;
    });
    fields.push(`"TREEKEM_NODES":[${nodes.join(',')}]`);
  }
  const content = `{${fields.join(',')}}`;
  list.SIGNATURE = Array.from(await sign(identity.signingKey.privateKey, text.encode(`SDN-OGR-V1\n${content}`)));
  const builder = new flatbuffers.Builder(8 * 1024);
  OGR.finishSizePrefixedOGRBuffer(builder, list.pack(builder));
  return builder.asUint8Array().slice();
}

async function encrypt(
  store: LocalFlatSqlRecordStore,
  identity: DerivedIdentity,
  standard: string,
  record: Uint8Array,
  readers: EpmReader[],
): Promise<Uint8Array> {
  const own = identity.encryptionKey.publicKey;
  return store.sealRecord(standard, record, {
    readers: [own, ...readers.map((reader) => reader.key).filter((key) => !same(key, own))],
    signerKeyId: (await sha256.digest(identity.signingKey.publicKey)).digest,
    sign: (message) => sign(identity.signingKey.privateKey, message),
  });
}

/** The records of a standard a source holds, encrypted ones included. */
async function held(store: LocalFlatSqlRecordStore, standard: string, source: string): Promise<Uint8Array[]> {
  const records: Uint8Array[] = [];
  for (const id of [standard, standard + SEALED]) {
    if (id !== standard && !store.sealedStandards().includes(id)) continue;
    if (!(await store.listSources!(id)).includes(source)) continue;
    for (let after = 0, more = true; more; ) {
      const { rows } = await store.query(`SELECT _rowid, _data FROM "${id}@${source}" WHERE _rowid > ${after} ORDER BY _rowid LIMIT ${PAGE}`, id, { maxBytes: PAGE_BYTES });
      for (const [row, data] of rows) {
        after = Number(row);
        records.push(sizePrefixed(data as Uint8Array));
      }
      more = rows.length === PAGE;
    }
  }
  return records;
}

const recordOf = (standard: string, peerId: string, dataBytes: Uint8Array): LocalFlatSqlIngestRecord => ({
  schemaName: `${standard}.fbs`,
  cid: '',
  peerId,
  dataBytes,
});

/** Files a record and takes the ones it replaces out. */
async function replace(
  store: LocalFlatSqlRecordStore,
  standard: string,
  source: string,
  peerId: string,
  record: Uint8Array,
  replaced: Uint8Array[],
): Promise<void> {
  await store.storeRecord(standard, recordOf(standard, peerId, record), source);
  const outdated = replaced.filter((other) => !same(other, record));
  if (outdated.length) await store.removeRecords(standard, outdated);
}

const newer = (a: PeerEpm, b: PeerEpm): boolean =>
  a.signedAt !== b.signedAt ? a.signedAt > b.signedAt : a.revision > b.revision;

/**
 * Checks an EPM: signed by the key it states (ML-DSA-65), and that key bound to
 * the peer ID by the key the peer ID is made of. Throws when it is not.
 */
export async function verifyPeerEpm(store: LocalFlatSqlRecordStore, record: Uint8Array, peerId?: string): Promise<PeerEpm> {
  const epm = readEpm(record);
  if (epm.REVOKED) throw new Error('This profile was withdrawn');
  if (epm.EXPIRES_AT_MS > 0n && BigInt(Date.now()) > epm.EXPIRES_AT_MS) throw new Error('This profile has expired');
  const signers = epm.KEYS.filter((key) => key.KEY_TYPE === KeyType.Signing && key.ALGORITHM === SIGNING).map((key) => unhex(key.PUBLIC_KEY));
  let signingKey: Uint8Array | null = null;
  if (isEncryptedEpm(record)) {
    const sealed = await store.inspectRecord('EPM', record);
    for (const key of signers) {
      if (!same((await sha256.digest(key)).digest, sealed.signerKeyId)) continue;
      if (await verify(key, sealed.signed, sealed.signature)) signingKey = key;
    }
  } else {
    const signature = unhex(epm.SIGNATURE);
    const content = signingContent(epm);
    for (const key of signers) if (!signingKey && signature.length !== 64 && (await verify(key, content, signature))) signingKey = key;
  }
  if (!signingKey) throw new Error('The signature of this profile is not valid');

  const address = epm.MULTIFORMAT_ADDRESS.map((value) => /\/(?:p2p|ipns)\/([^/]+)/.exec(String(value))?.[1]).find(Boolean);
  if (!address) throw new Error('This profile names no peer');
  const id = peerIdFromString(address).toString();
  if (peerId && id !== peerIdFromString(peerId).toString()) throw new Error('This is the profile of another peer');
  const transport = epm.KEYS.find((key) => {
    try {
      return peerIdFromPublicKey(publicKeyFromRaw(unhex(key.PUBLIC_KEY)) as Parameters<typeof peerIdFromPublicKey>[0]).toString() === id;
    } catch {
      return false;
    }
  });
  const bound =
    transport &&
    (await publicKeyFromRaw(unhex(transport.PUBLIC_KEY)).verify(
      bindingPreimage(id, transport, signingKey, epm.REVISION_SEQ),
      Uint8Array.from(epm.TRANSPORT_BINDING_SIGNATURE),
    ));
  if (!bound) throw new Error('The keys of this profile do not belong to its peer');
  const encryption = epm.KEYS.find((key) => key.KEY_TYPE === KeyType.Encryption && key.ALGORITHM === ENCRYPTION);
  const encryptionKey = encryption ? unhex(encryption.PUBLIC_KEY) : null;
  return {
    peerId: id,
    cid: await epmCid(record),
    record: sizePrefixed(record),
    signingKey,
    encryptionKey: encryptionKey?.length === 1216 ? encryptionKey : null,
    revision: epm.REVISION_SEQ,
    signedAt: epm.SIGNATURE_TIMESTAMP,
  };
}

/** The newest EPM of `peerId` a source holds, checked, and every record there of the same peer. */
async function newestEpm(
  store: LocalFlatSqlRecordStore,
  source: string,
  peerId: string,
): Promise<{ newest: PeerEpm | null; all: Uint8Array[] }> {
  let newest: PeerEpm | null = null;
  const all: Uint8Array[] = [];
  const named = (record: Uint8Array): boolean => readEpm(record).MULTIFORMAT_ADDRESS.some((address) => String(address).includes(peerId));
  for (const record of await held(store, 'EPM', source)) {
    if (!named(record)) continue;
    const epm = await verifyPeerEpm(store, record, peerId).catch(() => null);
    if (!epm) continue;
    all.push(record);
    if (!newest || newer(epm, newest)) newest = epm;
  }
  return { newest, all };
}

/** The readers a list names, or null when it is not this owner's list for that revision. */
async function openReaders(
  store: LocalFlatSqlRecordStore,
  identity: DerivedIdentity,
  list: Uint8Array,
  revision: bigint,
): Promise<EpmReader[] | null> {
  const sealed = await store.inspectRecord('OGR', list);
  if (!(await verify(identity.signingKey.publicKey, sealed.signed, sealed.signature))) return null;
  const open = await store.openRecord('OGR', list, [identity.encryptionKey.privateKey]);
  if (!open) return null;
  const record = OGR.getRootAsOGR(new flatbuffers.ByteBuffer(bare(open))).unpack();
  if (record.GROUP_ID !== readersGroup(identity.peerId) || record.REVISION_SEQ !== revision) return null;
  return record.TREEKEM_NODES.map((node) => ({ id: String(node.RECIPIENT_KEY_ID ?? ''), key: Uint8Array.from(node.PUBLIC_KEY) }));
}

async function openRoot(
  store: LocalFlatSqlRecordStore,
  identity: DerivedIdentity,
  epm: PeerEpm,
  lists: Uint8Array[],
): Promise<RootEpm> {
  const clear = !isEncryptedEpm(epm.record);
  const open = clear ? epm.record : await store.openRecord('EPM', epm.record, [identity.encryptionKey.privateKey]);
  if (!open) throw new Error('This profile is not encrypted for its own key');
  for (const list of lists) {
    const readers = await openReaders(store, identity, list, epm.revision).catch(() => null);
    if (readers) return { record: epm.record, cid: epm.cid, open: sizePrefixed(open), sharing: { clear, readers }, readers: list };
  }
  throw new Error('The list of who can read this profile is missing');
}

/** This node's root EPM, or null when it has none yet. */
export async function readRootEpm(store: LocalFlatSqlRecordStore, identity: DerivedIdentity): Promise<RootEpm | null> {
  const { newest } = await newestEpm(store, ROOT, identity.peerId);
  return newest && openRoot(store, identity, newest, await held(store, 'OGR', ROOT));
}

/**
 * Saves `profile` (a $EPM in the clear) as this node's root EPM, for the readers
 * `sharing` names. The record it has is returned as it is when neither changed.
 * The keys, the peer ID and the signature are the node's to write, whatever
 * `profile` holds there.
 */
export async function saveRootEpm(
  store: LocalFlatSqlRecordStore,
  identity: DerivedIdentity,
  profile: Uint8Array,
  sharing: EpmSharing,
): Promise<RootEpm> {
  const { newest, all } = await newestEpm(store, ROOT, identity.peerId);
  const lists = await held(store, 'OGR', ROOT);
  const current = newest && (await openRoot(store, identity, newest, lists));
  const epm = await signEpm(identity, readEpm(profile), current);
  if (current && sameSharing(current.sharing, sharing) && statement(readEpm(current.open)) === statement(epm)) return current;

  const open = packEpm(epm);
  const record = sharing.clear ? open : await encrypt(store, identity, 'EPM', open, sharing.readers);
  const readers = await encrypt(store, identity, 'OGR', await packReaders(identity, epm.REVISION_SEQ, sharing.readers), []);
  // The list first: an EPM without its list could not be changed for the same people.
  await store.storeRecord('OGR', recordOf('OGR', identity.peerId, readers), ROOT);
  await replace(store, 'EPM', ROOT, identity.peerId, record, all);
  const outdated = lists.filter((other) => !same(other, readers));
  if (outdated.length) await store.removeRecords('OGR', outdated);
  return { record, cid: await epmCid(record), open, sharing, readers };
}

/**
 * Takes over the root EPM another device of the same owner saved, unless this
 * one is newer. Returns the one that counts.
 */
export async function adoptRootEpm(
  store: LocalFlatSqlRecordStore,
  identity: DerivedIdentity,
  record: Uint8Array,
  readers: Uint8Array,
): Promise<RootEpm> {
  const other = await verifyPeerEpm(store, record, identity.peerId);
  if (!same(other.signingKey, identity.signingKey.publicKey)) throw new Error('This profile is signed by another key');
  const list = sizePrefixed(readers);
  const root = await openRoot(store, identity, other, [list]);
  const { newest, all } = await newestEpm(store, ROOT, identity.peerId);
  const lists = await held(store, 'OGR', ROOT);
  if (newest && !newer(other, newest)) return openRoot(store, identity, newest, lists);
  await store.storeRecord('OGR', recordOf('OGR', identity.peerId, list), ROOT);
  await replace(store, 'EPM', ROOT, identity.peerId, root.record, all);
  const outdated = lists.filter((held) => !same(held, list));
  if (outdated.length) await store.removeRecords('OGR', outdated);
  return root;
}

/** Files the EPM of another node once it proves its peer. An older one than the one held is not taken. */
export async function savePeerEpm(store: LocalFlatSqlRecordStore, record: Uint8Array, peerId?: string): Promise<PeerEpm> {
  const epm = await verifyPeerEpm(store, record, peerId);
  const { newest, all } = await newestEpm(store, PEERS, epm.peerId);
  if (newest && !newer(epm, newest)) return newest;
  await replace(store, 'EPM', PEERS, epm.peerId, epm.record, all);
  return epm;
}

/** The EPM of another node this one holds, or null. */
export async function readPeerEpm(store: LocalFlatSqlRecordStore, peerId: string): Promise<PeerEpm | null> {
  return (await newestEpm(store, PEERS, peerId)).newest;
}

/** `record` in the clear, or null when it is encrypted for others than `identity`. */
export async function openEpm(store: LocalFlatSqlRecordStore, identity: DerivedIdentity, record: Uint8Array): Promise<Uint8Array | null> {
  if (!isEncryptedEpm(record)) return sizePrefixed(record);
  const open = await store.openRecord('EPM', record, [identity.encryptionKey.privateKey]);
  return open && sizePrefixed(open);
}

/**
 * Answers the EPM exchange as every node does: this node's own EPM, or that of
 * a peer it holds. `find` gets the peer asked about, '' for this node.
 */
export async function serveEpm(
  libp2p: Pick<Libp2p, 'handle' | 'unhandle'>,
  find: (peerId: string) => Uint8Array | null | Promise<Uint8Array | null>,
): Promise<() => Promise<void>> {
  const answer = async (stream: Stream): Promise<void> => {
    const signal = AbortSignal.timeout(25_000);
    const reply = async (status: number, record: Uint8Array = new Uint8Array(0)): Promise<void> => {
      const response = new Uint8Array(8 + record.length);
      const header = new DataView(response.buffer);
      header.setUint32(0, status, true);
      header.setUint32(4, record.length, true);
      response.set(record, 8);
      if (!stream.send(response)) await stream.onDrain({ signal });
      await stream.close({ signal });
    };
    const abort = () => stream.abort(new Error('The profile request took too long'));
    signal.addEventListener('abort', abort, { once: true });
    try {
      let request = new Uint8Array(0);
      for await (const part of stream) {
        const chunk = part.subarray();
        const joined = new Uint8Array(request.length + chunk.length);
        joined.set(request);
        joined.set(chunk, request.length);
        request = joined;
        if (request.length < 4) continue;
        const length = new DataView(request.buffer).getUint32(0, true);
        if (length > 128) return await reply(2);
        if (request.length < 4 + length) continue;
        const record = await find(new TextDecoder().decode(request.subarray(4, 4 + length)));
        return await (record ? reply(0, record) : reply(1));
      }
      stream.abort(new Error('The profile request is incomplete'));
    } catch (error) {
      stream.abort(error instanceof Error ? error : new Error(String(error)));
    } finally {
      signal.removeEventListener('abort', abort);
    }
  };
  await libp2p.handle(PEER_EPM_PROTOCOL_ID, answer, { runOnLimitedConnection: true });
  return () => libp2p.unhandle(PEER_EPM_PROTOCOL_ID);
}

/** A page on the network as the node its identity names. */
export interface EpmNode {
  libp2p: Libp2p;
  /** Connects to `address`. The node there asks for this page's EPM and answers for it from then on. */
  connect(): Promise<void>;
  connected(): boolean;
  stop(): Promise<void>;
}

/** Starts the node a page is. It answers for its EPM before its first connection: a peer looks once at what it speaks. */
export async function startEpmNode(options: {
  identity: DerivedIdentity;
  /** The node it stays connected to, with its peer ID. */
  address: string;
  find: Parameters<typeof serveEpm>[1];
  allowPrivateAddressDial?: boolean;
}): Promise<EpmNode> {
  const { identity, address, find, allowPrivateAddressDial } = options;
  const { libp2p, stop } = await createHeliaSDNNode({
    identity,
    edgeRelays: [],
    enableAutoDial: false,
    enableDHT: false,
    enableIdentify: true,
    allowPrivateAddressDial,
  });
  await serveEpm(libp2p, find);
  const peer = address.split('/p2p/')[1];
  return {
    libp2p,
    connect: async () => void (await libp2p.dial(multiaddr(address), { signal: AbortSignal.timeout(20_000) })),
    connected: () => libp2p.getConnections().some((connection) => connection.remotePeer.toString() === peer),
    stop,
  };
}
