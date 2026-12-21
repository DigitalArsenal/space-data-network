/**
 * Dedicated 30-day TTL local browser cache for verified peer `$EPM` CIDs
 * (#3360, Phase D).
 *
 * Mirrors `sdn-server/internal/epm/ttl_store.go`:
 *   - Persists raw binary `$EPM` FlatBuffers bytes in IndexedDB (with automatic
 *     in-memory fallback when `indexedDB` is unavailable) WITHOUT opening a
 *     second OPFS `FlatSQLEngineRecordStore` handle.
 *   - Enforces monotonic `revisionSeq` anti-rollback per `peerId`.
 *   - Evicts unpinned peer `$EPM` entries after 30 days on sweep, while
 *     explicitly pinned entries survive indefinitely until unpinned.
 *   - Zero JSON.parse / JSON.stringify; binary Uint8Array storage only.
 */

export const PEER_EPM_DEFAULT_TTL_MS = 30 * 24 * 60 * 60 * 1000;

export interface CachedPeerEPMRecord {
  readonly cid: string;
  readonly peerId: string;
  readonly epmBytes: Uint8Array;
  readonly revisionSeq: number;
  readonly lastSeenMs: number;
  readonly expiresAtMs: number;
  readonly pinned: boolean;
}

const IDB_DB_NAME = 'sdn-peer-epm-ttl-v1';
const IDB_STORE_NAME = 'peer_epms';

export class BrowserPeerEPMCache {
  private readonly memByPeer = new Map<string, CachedPeerEPMRecord>();
  private readonly memByCid = new Map<string, CachedPeerEPMRecord>();
  private readonly ttlMs: number;
  private dbPromise: Promise<IDBDatabase | null> | null = null;

  constructor(ttlMs: number = PEER_EPM_DEFAULT_TTL_MS) {
    this.ttlMs = ttlMs > 0 ? ttlMs : PEER_EPM_DEFAULT_TTL_MS;
  }

  private openDB(): Promise<IDBDatabase | null> {
    if (this.dbPromise) return this.dbPromise;
    if (typeof indexedDB === 'undefined') {
      this.dbPromise = Promise.resolve(null);
      return this.dbPromise;
    }
    this.dbPromise = new Promise((resolve) => {
      try {
        const req = indexedDB.open(IDB_DB_NAME, 1);
        req.onupgradeneeded = () => {
          const db = req.result;
          if (!db.objectStoreNames.contains(IDB_STORE_NAME)) {
            const store = db.createObjectStore(IDB_STORE_NAME, { keyPath: 'peerId' });
            store.createIndex('by_cid', 'cid', { unique: false });
            store.createIndex('by_expires', 'expiresAtMs', { unique: false });
          }
        };
        req.onsuccess = () => resolve(req.result);
        req.onerror = () => resolve(null);
      } catch {
        resolve(null);
      }
    });
    return this.dbPromise;
  }

  async put(input: {
    cid: string;
    peerId: string;
    epmBytes: Uint8Array;
    revisionSeq: number;
    pinned?: boolean;
    nowMs?: number;
  }): Promise<CachedPeerEPMRecord> {
    const cid = input.cid.trim();
    const peerId = input.peerId.trim();
    if (!cid || !peerId || input.epmBytes.byteLength === 0) {
      throw new Error('peer EPM cache requires non-empty cid, peerId, and epmBytes');
    }
    const existing = await this.getByPeer(peerId);
    if (existing && input.revisionSeq < existing.revisionSeq) {
      throw new Error(`EPM revision rollback rejected for ${peerId}: ${input.revisionSeq} < ${existing.revisionSeq}`);
    }
    const now = input.nowMs ?? Date.now();
    const record: CachedPeerEPMRecord = {
      cid,
      peerId,
      epmBytes: input.epmBytes.slice(),
      revisionSeq: input.revisionSeq,
      lastSeenMs: now,
      expiresAtMs: now + this.ttlMs,
      pinned: input.pinned ?? existing?.pinned ?? false,
    };

    if (existing && existing.cid !== cid) {
      this.memByCid.delete(existing.cid);
    }
    this.memByPeer.set(peerId, record);
    this.memByCid.set(cid, record);

    const db = await this.openDB();
    if (db) {
      await new Promise<void>((resolve) => {
        const tx = db.transaction(IDB_STORE_NAME, 'readwrite');
        tx.objectStore(IDB_STORE_NAME).put(record);
        tx.oncomplete = () => resolve();
        tx.onerror = () => resolve();
      });
    }
    return record;
  }

  async setPinned(peerId: string, pinned: boolean): Promise<boolean> {
    const rec = await this.getByPeer(peerId);
    if (!rec) return false;
    const updated: CachedPeerEPMRecord = { ...rec, pinned };
    this.memByPeer.set(rec.peerId, updated);
    this.memByCid.set(rec.cid, updated);
    const db = await this.openDB();
    if (db) {
      await new Promise<void>((resolve) => {
        const tx = db.transaction(IDB_STORE_NAME, 'readwrite');
        tx.objectStore(IDB_STORE_NAME).put(updated);
        tx.oncomplete = () => resolve();
        tx.onerror = () => resolve();
      });
    }
    return true;
  }

  async getByPeer(peerId: string): Promise<CachedPeerEPMRecord | null> {
    const key = peerId.trim();
    const cached = this.memByPeer.get(key);
    if (cached) return { ...cached, epmBytes: cached.epmBytes.slice() };
    const db = await this.openDB();
    if (!db) return null;
    const rec = await new Promise<CachedPeerEPMRecord | null>((resolve) => {
      const tx = db.transaction(IDB_STORE_NAME, 'readonly');
      const req = tx.objectStore(IDB_STORE_NAME).get(key);
      req.onsuccess = () => resolve((req.result as CachedPeerEPMRecord | undefined) ?? null);
      req.onerror = () => resolve(null);
    });
    if (rec) {
      this.memByPeer.set(rec.peerId, rec);
      this.memByCid.set(rec.cid, rec);
      return { ...rec, epmBytes: rec.epmBytes.slice() };
    }
    return null;
  }

  async getByCid(cid: string): Promise<CachedPeerEPMRecord | null> {
    const key = cid.trim();
    const cached = this.memByCid.get(key);
    if (cached) return { ...cached, epmBytes: cached.epmBytes.slice() };
    const db = await this.openDB();
    if (!db) return null;
    const rec = await new Promise<CachedPeerEPMRecord | null>((resolve) => {
      const tx = db.transaction(IDB_STORE_NAME, 'readonly');
      const req = tx.objectStore(IDB_STORE_NAME).index('by_cid').get(key);
      req.onsuccess = () => resolve((req.result as CachedPeerEPMRecord | undefined) ?? null);
      req.onerror = () => resolve(null);
    });
    if (rec) {
      this.memByPeer.set(rec.peerId, rec);
      this.memByCid.set(rec.cid, rec);
      return { ...rec, epmBytes: rec.epmBytes.slice() };
    }
    return null;
  }

  /**
   * Sweep expired unpinned peer `$EPM` entries at `nowMs`. Pinned entries are
   * never evicted. Returns the number of swept entries.
   */
  async sweepExpired(nowMs: number = Date.now()): Promise<{ swept: number; remaining: number; pinned: number }> {
    let swept = 0;
    let pinned = 0;
    const toDelete: string[] = [];
    for (const [peerId, rec] of this.memByPeer.entries()) {
      if (rec.pinned) {
        pinned += 1;
        continue;
      }
      if (rec.expiresAtMs <= nowMs) {
        toDelete.push(peerId);
        this.memByPeer.delete(peerId);
        this.memByCid.delete(rec.cid);
        swept += 1;
      }
    }
    const db = await this.openDB();
    if (db) {
      await new Promise<void>((resolve) => {
        const tx = db.transaction(IDB_STORE_NAME, 'readwrite');
        const store = tx.objectStore(IDB_STORE_NAME);
        for (const peerId of toDelete) {
          store.delete(peerId);
        }
        tx.oncomplete = () => resolve();
        tx.onerror = () => resolve();
      });
    }
    return { swept, remaining: this.memByPeer.size, pinned };
  }
}
