/** THE CONTENT WORKER, worker side: see content-worker-client.ts, which starts it from the page's own sdn-js module. */
import type { CID } from 'multiformats/cid';
import { configureHDWalletRuntime } from '../crypto/hd-wallet';
import { createHeliaSDNNode, streamCIDFromHelia } from '../helia';
import { CONTENT_WINDOW, type ContentWorkerReply, type ContentWorkerRequest } from './content-worker-client';

interface ContentPort {
  postMessage(message: ContentWorkerReply, transfer?: Transferable[]): void;
  onmessage: ((event: MessageEvent<ContentWorkerRequest>) => void) | null;
}

interface Read {
  readonly abort: AbortController;
  /** Chunks the reader has room for. */
  room: number;
  resume: () => void;
}

/**
 * V8 keeps the room that garbage took, here 30 MB and more, and never cleans up when asked. But before it refuses a
 * buffer, and Chrome can make none of 24 GB, it throws away all that it can: 10 to 40 ms (stack #4605). Other
 * browsers just refuse.
 */
function giveBackHeap(): ArrayBuffer | undefined {
  try {
    return new ArrayBuffer(24 * 1024 ** 3);
  } catch {
    return undefined;
  }
}

/** After a read the heap is given back so much later, once for all reads that ended until then. */
const HEAP_REST_MS = 500;

export async function attachContentWorker(port: ContentPort, config: { walletRuntimeUrl: string }): Promise<void> {
  const reads = new Map<number, Read>();
  let rest: ReturnType<typeof setTimeout> | undefined;
  try {
    configureHDWalletRuntime({ url: config.walletRuntimeUrl });
    // It dials nobody by itself: every read names its providers.
    const { helia } = await createHeliaSDNNode({ edgeRelays: [], enableDHT: false, enableIdentify: true });

    /** Every block read stays in the node's memory: with no read under way, none is needed again. */
    const forgetBlocks = async () => {
      const held: CID[] = [];
      for await (const { cid } of helia.blockstore.getAll()) held.push(cid);
      if (reads.size) return;
      for await (const _ of helia.blockstore.deleteMany(held)) { /* deleted */ }
    };

    const serve = async (request: Extract<ContentWorkerRequest, { type: 'read' }>) => {
      const { type: _type, id, cid, ...wanted } = request;
      const read: Read = { abort: new AbortController(), room: CONTENT_WINDOW, resume: () => undefined };
      const { signal } = read.abort;
      reads.set(id, read);
      try {
        for await (const chunk of streamCIDFromHelia(helia, cid, { ...wanted, signal })) {
          while (read.room <= 0 && !signal.aborted) await new Promise<void>((resolve) => { read.resume = resolve; });
          signal.throwIfAborted();
          read.room -= 1;
          const bytes = chunk.slice();
          port.postMessage({ type: 'chunk', id, bytes }, [bytes.buffer]);
        }
        port.postMessage({ type: 'end', id });
      } catch (error) {
        const { name, message } = error instanceof Error ? error : new Error(String(error));
        port.postMessage({ type: 'error', id, name, message });
      } finally {
        reads.delete(id);
        if (!reads.size) await forgetBlocks();
        rest ??= setTimeout(() => {
          rest = undefined;
          giveBackHeap();
        }, HEAP_REST_MS);
      }
    };

    port.onmessage = ({ data }) => {
      if (data.type === 'read') {
        void serve(data);
        return;
      }
      const read = reads.get(data.id);
      if (!read) return;
      if (data.type === 'taken') read.room += 1;
      else read.abort.abort();
      read.resume();
    };
    port.postMessage({ type: 'ready' });
  } catch (error) {
    port.postMessage({ type: 'failed', message: error instanceof Error ? error.message : String(error) });
  }
}
