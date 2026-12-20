/**
 * Dedicated-worker entry for the `./network-worker` package entries (#3335).
 * Only this entry binds itself; the library module (`sdn-network.worker.ts`,
 * re-exported by the main package) has no load-time side effect.
 */
import { attachSDNNetworkWorker } from './sdn-network.worker';
import type { WorkerPortLike } from './sdn-network-protocol';

export * from './sdn-network.worker';

const maybeSelf = globalThis as unknown as Partial<WorkerPortLike> & { document?: unknown };
if (typeof maybeSelf.document === 'undefined' && typeof maybeSelf.postMessage === 'function' && typeof maybeSelf.addEventListener === 'function') {
  attachSDNNetworkWorker(maybeSelf as unknown as WorkerPortLike);
}
