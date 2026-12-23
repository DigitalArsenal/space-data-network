// A rendering client needs the publisher's exact membership and original
// bytes. A propagated history may legitimately contain several epochs of
// one object and retain a member that has left the latest publication.
import { ByteBuffer } from 'flatbuffers';
import { OMM } from 'spacedatastandards.org/lib/js/OMM/OMM.js';
import { OCM } from 'spacedatastandards.org/lib/js/OCM/OCM.js';
import { meanElementSource as theory } from 'spacedatastandards.org/lib/js/OCM/meanElementSource.js';
import { buildConfiguration, readConfiguration } from './src/config.mjs';
import { DAY_MS, labelMs, sizePrefixed } from './src/frames.mjs';
import { CATALOG_PUBLISHER } from './src/gateway.mjs';
import { verifyPublication } from './src/publication.mjs';
import { publishedCatalogTransport } from './catalog.mjs';

function requireSnapshot(ok, reason) {
  if (!ok) throw new Error('SDN-AP snapshot: ' + reason);
}

// Check the wire contracts before replacing the last accepted edition.
// Frame or trajectory evaluation belongs to the native consumer.
function admission({ omm, ocm, issued, peerId }, now, cacheDays) {
  requireSnapshot(Number.isFinite(now) && issued <= now && issued >= now - cacheDays * DAY_MS,
    'publication outside the signed window');
  const members = new Map();
  let oldest = issued;
  function epoch(utc) {
    requireSnapshot(utc, 'missing element epoch');
    const time = labelMs(utc, 'element epoch');
    requireSnapshot(time <= issued && time >= now - cacheDays * DAY_MS, 'element outside the signed window');
    oldest = Math.min(oldest, time);
  }
  for (const record of sizePrefixed(omm)) {
    const b = new ByteBuffer(record);
    requireSnapshot(OMM.bufferHasIdentifier(b), 'wrong GP schema');
    const gp = OMM.getRootAsOMM(b);
    const id = gp.NORAD_CAT_ID();
    requireSnapshot(gp.MEAN_ELEMENT_THEORY() === theory.SGP4 && Number.isSafeInteger(id) && id > 0 && !members.has(id), 'invalid GP member');
    epoch(gp.EPOCH());
    members.set(id, { designator: gp.OBJECT_ID() ?? '', seen: 0 });
  }
  for (const record of sizePrefixed(ocm)) {
    const b = new ByteBuffer(record);
    requireSnapshot(OCM.bufferHasIdentifier(b), 'wrong advanced schema');
    const recordOcm = OCM.getRootAsOCM(b);
    const meta = recordOcm.METADATA(), mean = recordOcm.MEAN_ELEMENTS();
    const member = members.get(meta?.NORAD_CAT_ID());
    const kind = mean?.MEAN_ELEMENT_THEORY();
    const bit = kind === theory.SGP4XP ? 1 : kind === theory.AP ? 2 : 0;
    requireSnapshot(member && bit && !(member.seen & bit), 'unexpected or duplicate advanced member');
    const designator = meta.INTERNATIONAL_DESIGNATOR() ?? '';
    requireSnapshot(member.designator === designator, 'different object designators');
    epoch(mean.EPOCH());
    member.seen |= bit;
  }
  requireSnapshot(members.size && Array.from(members.values()).every(m => m.seen === 3), 'incomplete GP, XP and AP set');
  return { omm: Uint8Array.from(omm), ocm: Uint8Array.from(ocm), peerId, issued,
    objects: members.size, validUntil: oldest + cacheDays * DAY_MS };
}

// Use a dedicated cache. Each write is one image (both streams, both PNVs).
// The caller owns an injected client. The SDK closes only its own session.
export function bindSnapshot(loadClient) {
  return function createSdnApSnapshotSource(options = {}) {
    const { cache, publisher = CATALOG_PUBLISHER, now = Date.now,
      cacheDays = readConfiguration(buildConfiguration()).cacheDays } = options;
    requireSnapshot(cache?.read && cache?.write, 'provide a dedicated publication cache');
    requireSnapshot(Number.isFinite(cacheDays) && cacheDays > 0, 'invalid retention interval');
    const transport = publishedCatalogTransport(options, loadClient);
    let queue = Promise.resolve(), closed = false;
    function run(task) {
      if (closed) return Promise.reject(new Error('SDN-AP snapshot source is closed'));
      const pending = queue.then(task);
      queue = pending.catch(() => {});
      return pending;
    }
    return {
      restore() {
        return run(async () => {
          const { omm, ocm, notices } = await cache.read();
          if (!omm && !ocm && !notices.length) return null;
          requireSnapshot(omm?.length && ocm?.length && notices.length === 2, 'incomplete cache');
          const args = { publisher, peerId: publisher.peerId, nowMs: now(), cacheDays, cached: [] };
          const gp = await verifyPublication({ ...args, standard: 'OMM', wire: omm, notice: notices[0] });
          const pair = await verifyPublication({ ...args, standard: 'OCM', wire: ocm, notice: notices[1] });
          requireSnapshot(gp.issued === pair.issued, 'inconsistent cached generation');
          return admission({ omm, ocm, issued: gp.issued, peerId: gp.peerId }, now(), cacheDays);
        });
      },
      sync() {
        return run(async () => {
          const { notices: cached } = await cache.read();
          const next = await transport.pull({ cached, now, cacheDays });
          requireSnapshot(next?.omm && next.ocm && next.notices.length === 2, 'missing signed streams');
          const result = admission(next, now(), cacheDays);
          await cache.write({ omm: next.omm, ocm: next.ocm, notices: next.notices });
          return { ...result, newer: transport.newer() };
        });
      },
      async close() {
        closed = true;
        await queue;
        await transport.close();
      },
    };
  };
}
