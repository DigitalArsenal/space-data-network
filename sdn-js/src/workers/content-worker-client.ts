/**
 * THE CONTENT WORKER, page side (stack #3921). A first visit to spaceaware.io reads about 98 MB over bitswap in its
 * first seconds. Noise decryption, the block hashes and the bitswap frames of that held the main thread about 1.5 s,
 * in pieces of up to 43 ms, while the globe was drawing. Once a host has started this worker, `streamCIDFromHelia`
 * reads there, with the same code over the worker's own connection; until it is ready a read runs where it is called.
 * Soon after its last read the worker ends, as V8 keeps what the reads needed for as long as the thread lives (50 to 80 MB,
 * stack #4605). The next read, or the next node made for one, starts it again and waits for it.
 */

/** Chunks on their way to a reader that has not taken them yet, at most: about 16 MB. */
export const CONTENT_WINDOW = 64;

export interface ContentReadOptions {
  signal?: AbortSignal;
  providerAddrs: string[];
  maxProviders?: number;
  maxBytes?: number;
  /** Part of the content: its first byte and how many. */
  offset?: number;
  length?: number;
}

export type ContentWorkerRequest =
  | ({ type: 'read'; id: number; cid: string } & Omit<ContentReadOptions, 'signal'>)
  | { type: 'taken'; id: number }
  | { type: 'cancel'; id: number };

export type ContentWorkerReply =
  | { type: 'ready' }
  | { type: 'failed'; message: string }
  | { type: 'chunk'; id: number; bytes: Uint8Array }
  | { type: 'end'; id: number }
  | { type: 'error'; id: number; name: string; message: string };

type Arrival = { bytes: Uint8Array } | { error: unknown } | 'end';

const ENTRY = "onmessage = ({ data }) => { onmessage = null; import(data.moduleUrl).then((sdn) => sdn.attachContentWorker(self, data), (error) => postMessage({ type: 'failed', message: String(error) })); };";

/** A worker without a read under way ends after this. The first reads of a visit are at most about two seconds apart. */
const IDLE_END_MS = 2_500;

/** And one that has served this many, after this: it holds the most by then. */
const MANY_READS = 100;
const MANY_READS_IDLE_END_MS = 1_000;

/** A read waits this long for the worker to come back; then it runs where it is called. */
const RETURN_MS = 5_000;

/** It has been ready once: from then on reads wait for it to come back. */
let served = false;
let started: Promise<boolean> | null = null;
let ready: Worker | null = null;
let idleTimer: ReturnType<typeof setTimeout> | undefined;
let lastId = 0;
/** What the present worker has been asked for. */
let reads = 0;
const readers = new Map<number, (arrival: Arrival) => void>();

/**
 * Start the worker. Resolves true when it reads, false when it could not start. Reads then stay here for good if it never
 * started, or broke while it was reading; if it only failed to come back (each start asks the network for the module), the
 * next read tries again.
 */
export function startContentWorker(): Promise<boolean> {
  started ??= new Promise<boolean>((resolve) => {
    const entry = URL.createObjectURL(new Blob([ENTRY], { type: 'text/javascript' }));
    const worker = new Worker(entry, { name: 'sdn-content' });
    const lost = (message: string) => {
      console.warn(`[sdn-js] the content worker stopped: ${message}`);
      clearTimeout(idleTimer);
      started = served && !ready ? null : Promise.resolve(false);
      ready = null;
      worker.terminate();
      for (const arrive of [...readers.values()]) arrive({ error: new Error(`The content worker stopped: ${message}`) });
      resolve(false);
    };
    worker.onerror = (event) => lost(event.message || 'it did not load');
    worker.onmessage = ({ data }: MessageEvent<ContentWorkerReply>) => {
      switch (data.type) {
        case 'ready':
          URL.revokeObjectURL(entry);
          ready = worker;
          served = true;
          endWhenIdle();
          resolve(true);
          return;
        case 'failed':
          lost(data.message);
          return;
        case 'chunk':
          readers.get(data.id)?.({ bytes: data.bytes });
          return;
        case 'end':
          readers.get(data.id)?.('end');
          return;
        case 'error':
          readers.get(data.id)?.({ error: Object.assign(new Error(data.message), { name: data.name }) });
      }
    };
    // This very module, and the wallet the page's import map names: a worker has no import map of its own.
    worker.postMessage({ moduleUrl: import.meta.url, walletRuntimeUrl: import.meta.resolve('hd-wallet-wasm') });
  });
  return started;
}

/**
 * Whether a read goes to the worker: not while it starts for the first time, and after a pause once it is back. A read
 * that is broken off, or has waited RETURN_MS, waits no longer: the worker's module may never arrive.
 */
export async function contentWorkerReads(signal?: AbortSignal): Promise<boolean> {
  if (ready || !served) return ready !== null;
  const back = startContentWorker();
  return new Promise((resolve) => {
    const settle = (reads: boolean) => {
      clearTimeout(timer);
      signal?.removeEventListener('abort', giveUp);
      resolve(reads);
    };
    const giveUp = () => settle(false);
    const timer = setTimeout(giveUp, RETURN_MS);
    signal?.addEventListener('abort', giveUp);
    void back.then(settle);
  });
}

/** A node is made, so reads follow: bring a worker that has ended back meanwhile. */
export function wakeContentWorker(): void {
  if (served) void startContentWorker();
}

function endWhenIdle(): void {
  clearTimeout(idleTimer);
  idleTimer = readers.size ? undefined : setTimeout(() => {
    ready?.terminate();
    ready = null;
    started = null;
    reads = 0;
  }, reads < MANY_READS ? IDLE_END_MS : MANY_READS_IDLE_END_MS);
}

/** One object's bytes, read by the worker. Early return and abort end the read there too. */
export async function* streamFromContentWorker(
  cid: string,
  { signal, ...wanted }: ContentReadOptions,
): AsyncGenerator<Uint8Array, void, undefined> {
  const worker = ready;
  if (!worker) throw new Error('The content worker is not ready.');
  signal?.throwIfAborted();
  const id = ++lastId;
  reads += 1;
  const arrived: Arrival[] = [];
  let wake: () => void = () => undefined;
  const arrive = (arrival: Arrival) => {
    arrived.push(arrival);
    wake();
  };
  const abort = () => {
    arrived.length = 0;
    arrive({ error: signal?.reason });
  };
  readers.set(id, arrive);
  clearTimeout(idleTimer);
  signal?.addEventListener('abort', abort, { once: true });
  let ended = false;
  const send = (request: ContentWorkerRequest) => worker.postMessage(request);
  try {
    send({ type: 'read', id, cid, ...wanted });
    for (;;) {
      while (!arrived.length) await new Promise<void>((resolve) => { wake = resolve; });
      const next = arrived.shift()!;
      if (next === 'end') {
        ended = true;
        return;
      }
      if ('error' in next) throw next.error;
      send({ type: 'taken', id });
      yield next.bytes;
    }
  } finally {
    signal?.removeEventListener('abort', abort);
    readers.delete(id);
    if (!ended) send({ type: 'cancel', id });
    if (ready === worker) endWhenIdle();
  }
}
