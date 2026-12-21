/**
 * Deterministic per-field Last-Writer-Wins (LWW) CRDT scenario patch engine
 * over canonical SDS $ORD (LIVE_SCENARIO_PATCH) records (#3321 / #2801).
 *
 * Tie-breaking order is identical to the C++ WASM `sdn-ops-session-flow`
 * compaction kernel so browser and server nodes converge to byte-identical
 * scenario state regardless of GossipSub delivery order:
 *   1. lamportSeq (uint64, higher wins)
 *   2. wallClockMs (uint64, higher wins)
 *   3. issuerPubkey (lexicographical UTF-8, higher wins)
 *   4. orderId (lexicographical UTF-8, higher wins)
 *
 * Zero JSON / zero WebCrypto (all digests via hd-wallet-wasm sha256).
 */

import { initHDWallet, sha256 } from '../crypto/hd-wallet';

const TEXT_ENCODER = new TextEncoder();

export type OpsMemberRoleName =
  | 'UNSPECIFIED'
  | 'OBSERVER'
  | 'OPERATOR'
  | 'INSTRUCTOR'
  | 'REFEREE'
  | 'COMMANDER';

export interface ScenarioPatchEntry {
  orderId: string;
  sessionId: string;
  issuerPubkey: string;
  targetEntityId: string;
  patchScope: number;
  fieldPath: string;
  lamportSeq: bigint;
  wallClockMs: bigint;
  payloadStandard: string;
  payloadCid: string;
  payloadBytes: Uint8Array;
  tombstone?: boolean;
}

export interface CRDTApplyResult {
  applied: boolean;
  reason?: string;
  key: string;
}

export function canRoleMutateScenario(role: OpsMemberRoleName): boolean {
  return role === 'OPERATOR' || role === 'INSTRUCTOR' || role === 'COMMANDER' || role === 'REFEREE';
}

/**
 * Only instructors, referees, and commanders may inject exercise events
 * ($ORD kind=EXERCISE_INJECT); operators and observers are refused (#2797).
 */
export function canRoleInjectExercise(role: OpsMemberRoleName): boolean {
  return role === 'INSTRUCTOR' || role === 'REFEREE' || role === 'COMMANDER';
}

export function patchFieldKey(targetEntityId: string, patchScope: number, fieldPath: string): string {
  return `${targetEntityId}\x00${patchScope}\x00${fieldPath}`;
}

export function comparePatchOrder(a: ScenarioPatchEntry, b: ScenarioPatchEntry): number {
  if (a.lamportSeq !== b.lamportSeq) return a.lamportSeq > b.lamportSeq ? 1 : -1;
  if (a.wallClockMs !== b.wallClockMs) return a.wallClockMs > b.wallClockMs ? 1 : -1;
  if (a.issuerPubkey !== b.issuerPubkey) return a.issuerPubkey > b.issuerPubkey ? 1 : -1;
  if (a.orderId !== b.orderId) return a.orderId > b.orderId ? 1 : -1;
  return 0;
}

export class OpsScenarioCRDT {
  private readonly fields = new Map<string, ScenarioPatchEntry>();
  private readonly roles = new Map<string, OpsMemberRoleName>();
  private lamportClock = 0n;

  setMemberRole(pubkey: string, role: OpsMemberRoleName): void {
    this.roles.set(pubkey.toLowerCase(), role);
  }

  getMemberRole(pubkey: string): OpsMemberRoleName {
    return this.roles.get(pubkey.toLowerCase()) ?? 'OBSERVER';
  }

  nextLamportSeq(): bigint {
    this.lamportClock += 1n;
    return this.lamportClock;
  }

  currentLamportSeq(): bigint {
    return this.lamportClock;
  }

  apply(entry: ScenarioPatchEntry, options: { enforceRbac?: boolean } = {}): CRDTApplyResult {
    const key = patchFieldKey(entry.targetEntityId, entry.patchScope, entry.fieldPath);
    if (options.enforceRbac !== false && this.roles.size > 0) {
      const role = this.getMemberRole(entry.issuerPubkey);
      if (!canRoleMutateScenario(role)) {
        return { applied: false, reason: `role ${role} cannot mutate scenario state`, key };
      }
    }
    if (entry.lamportSeq > this.lamportClock) {
      this.lamportClock = entry.lamportSeq;
    }
    const existing = this.fields.get(key);
    if (existing && comparePatchOrder(entry, existing) <= 0) {
      return { applied: false, reason: 'superseded by newer LWW patch', key };
    }
    this.fields.set(key, {
      ...entry,
      payloadBytes: entry.payloadBytes.slice(),
    });
    return { applied: true, key };
  }

  /** Return active (non-tombstoned) compacted patch entries in canonical sorted order. */
  compactedEntries(includeTombstones = false): ScenarioPatchEntry[] {
    const keys = [...this.fields.keys()].sort();
    const out: ScenarioPatchEntry[] = [];
    for (const k of keys) {
      const entry = this.fields.get(k)!;
      if (!includeTombstones && entry.tombstone) continue;
      out.push(entry);
    }
    return out;
  }

  /** Compute deterministic SHA-256 digest of compacted CRDT state (matching WASM kernel). */
  async stateDigest(): Promise<Uint8Array> {
    await initHDWallet();
    const entries = this.compactedEntries(true);
    const chunks: Uint8Array[] = [];
    const domain = TEXT_ENCODER.encode('SDN-OPS-CRDT-V1\x00');
    chunks.push(domain);
    for (const e of entries) {
      chunks.push(encodeLP(TEXT_ENCODER.encode(e.targetEntityId)));
      chunks.push(encodeU32BE(e.patchScope));
      chunks.push(encodeLP(TEXT_ENCODER.encode(e.fieldPath)));
      chunks.push(encodeU64BE(e.lamportSeq));
      chunks.push(encodeU64BE(e.wallClockMs));
      chunks.push(encodeLP(TEXT_ENCODER.encode(e.issuerPubkey)));
      chunks.push(encodeLP(TEXT_ENCODER.encode(e.orderId)));
      chunks.push(encodeLP(TEXT_ENCODER.encode(e.payloadStandard)));
      chunks.push(encodeLP(TEXT_ENCODER.encode(e.payloadCid)));
      chunks.push(encodeLP(e.payloadBytes));
      chunks.push(new Uint8Array([e.tombstone ? 1 : 0]));
    }
    let total = 0;
    for (const c of chunks) total += c.length;
    const merged = new Uint8Array(total);
    let offset = 0;
    for (const c of chunks) {
      merged.set(c, offset);
      offset += c.length;
    }
    return sha256(merged);
  }
}

function encodeU32BE(v: number): Uint8Array {
  const b = new Uint8Array(4);
  new DataView(b.buffer).setUint32(0, v >>> 0, false);
  return b;
}

function encodeU64BE(v: bigint): Uint8Array {
  const b = new Uint8Array(8);
  new DataView(b.buffer).setBigUint64(0, v, false);
  return b;
}

function encodeLP(data: Uint8Array): Uint8Array {
  const out = new Uint8Array(4 + data.length);
  new DataView(out.buffer).setUint32(0, data.length >>> 0, false);
  out.set(data, 4);
  return out;
}
