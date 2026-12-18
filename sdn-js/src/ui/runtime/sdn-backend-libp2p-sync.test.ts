import { describe, expect, it } from 'vitest';
import type { FlatSqlSyncChunk, FlatSqlSyncQuery } from '../../flatsql-sync';
import {
  LIBP2P_FLATSQL_SYNC_YAMUX_OPTIONS,
  createLibp2pFlatSqlSyncBackend,
  exchangeFlatSqlSyncStream,
  isLibp2pFlatSqlSyncAddrDialable,
  orderLibp2pFlatSqlSyncDialAddrs,
  selectLibp2pFlatSqlSyncTransports,
} from './sdn-backend-libp2p-sync';

describe('libp2p FlatSQL sync backend', () => {
  // The window sizes must sit where yamux 8 READS them. This asserted the flat
  // shape, which yamux 8 ignores silently rather than rejecting — its Config
  // extends StreamMuxerOptions<YamuxStreamOptions> and adds only keep-alive of
  // its own. A test that only checked the constant's own shape would keep
  // passing while the stream ran on upstream's much smaller defaults, so it
  // checks the nesting explicitly.
  it('lets the yamux receive window grow for bulk FlatSQL shard streams from the spec start', () => {
    expect(LIBP2P_FLATSQL_SYNC_YAMUX_OPTIONS).toMatchObject({
      streamOptions: {
        maxStreamWindowSize: 128 * 1024 * 1024,
      },
    });
    // The start stays at the spec's 256 KiB: see the go-yamux case below.
    expect(LIBP2P_FLATSQL_SYNC_YAMUX_OPTIONS.streamOptions).not.toHaveProperty('initialStreamWindowSize');
    // Nothing at the top level: anything there is silently dropped by yamux 8.
    expect(Object.keys(LIBP2P_FLATSQL_SYNC_YAMUX_OPTIONS)).toEqual(['streamOptions']);
  });

  // go-yamux, and so every SDN node, starts each stream at the yamux spec's 256 KiB window and learns a larger one only
  // from a window update. js-yamux sends none for its own initialStreamWindowSize: it counts that window as granted and
  // waits for half of it to be used. At 16 MiB every SDN answer stopped at its first 256 KiB (a published 44.7 MB shard
  // timed out at 258,529 bytes). A muxer with the defaults plays the Go side here.
  it('reads more than 256 KiB from a peer that starts at the spec window, as go-yamux does', async () => {
    const [{ yamux }, { multiaddrConnectionPair }] = await Promise.all([import('@libp2p/yamux'), import('@libp2p/utils')]);
    const [outbound, inbound] = multiaddrConnectionPair();
    const client = yamux(LIBP2P_FLATSQL_SYNC_YAMUX_OPTIONS)().createStreamMuxer(outbound);
    const server = yamux()().createStreamMuxer(inbound);
    const body = Uint8Array.from({ length: 1024 * 1024 }, (_, i) => i % 251);
    server.addEventListener('stream', (evt) => {
      const stream = evt.detail;
      stream.send(body);
      void stream.close().catch(() => {});
    });
    const stream = await client.createStream();
    const chunks: Uint8Array[] = [];
    let total = 0;
    const read = new Promise<void>((resolve) => {
      stream.addEventListener('message', (msg) => {
        const chunk = msg.data.subarray();
        chunks.push(chunk);
        total += chunk.byteLength;
        if (total >= body.length) resolve();
      });
    });
    let timer: ReturnType<typeof setTimeout> | undefined;
    const stalled = new Promise<void>((resolve) => { timer = setTimeout(resolve, 5_000); });
    await Promise.race([read, stalled]);
    clearTimeout(timer);
    try {
      expect(total).toBe(body.length);
      expect(Buffer.compare(Buffer.concat(chunks), Buffer.from(body))).toBe(0);
    } finally {
      stream.abort(new Error('done'));
      await Promise.allSettled([client.close(), server.close()]);
    }
  }, 15_000);

  it('raises the outbound protocol stream ceiling for bulk FlatSQL shard ranges', async () => {
    const source = await import('node:fs').then((fs) => fs.readFileSync(new URL('./sdn-backend-libp2p-sync.ts', import.meta.url), 'utf8'));

    expect(source).toContain('export const LIBP2P_FLATSQL_SYNC_MAX_OUTBOUND_STREAMS = 512');
    expect(source).toContain('maxOutboundStreams: LIBP2P_FLATSQL_SYNC_MAX_OUTBOUND_STREAMS');
  });

  it('selects WebRTC direct transport for direct WebRTC multiaddrs', () => {
    expect(selectLibp2pFlatSqlSyncTransports([
      '/ip4/167.172.219.213/udp/4003/webrtc-direct/certhash/uEiDkQCtOX-kkIk6CsI0pdCvIzTQ4IkRF1ujnZ6CSvED3cw/p2p/16Uiu2HCelesTrak',
    ])).toEqual({
      tcp: false,
      webSockets: false,
      webTransport: false,
      webRtcRelay: false,
      webRtcDirect: true,
    });
  });

  it('selects relay WebRTC separately from WebRTC direct', () => {
    expect(selectLibp2pFlatSqlSyncTransports([
      '/ip4/159.203.150.8/tcp/8080/ws/p2p/16Uiu2HRelay/p2p-circuit/webrtc/p2p/16Uiu2HCelesTrak',
    ])).toEqual({
      tcp: false,
      webSockets: true,
      webTransport: false,
      webRtcRelay: true,
      webRtcDirect: false,
    });
  });

  it('selects native TCP for desktop/node libp2p multiaddrs', () => {
    expect(selectLibp2pFlatSqlSyncTransports([
      '/ip4/167.172.219.213/tcp/4001/p2p/16Uiu2HCelesTrak',
    ])).toEqual({
      tcp: true,
      webSockets: false,
      webTransport: false,
      webRtcRelay: false,
      webRtcDirect: false,
    });
  });

  it('orders native TCP before websocket for node/desktop sync clients', () => {
    expect(orderLibp2pFlatSqlSyncDialAddrs([
      '/ip4/167.172.219.213/tcp/8080/ws/p2p/16Uiu2HCelesTrak',
      '/ip4/167.172.219.213/tcp/4001/p2p/16Uiu2HCelesTrak',
    ])).toEqual([
      '/ip4/167.172.219.213/tcp/4001/p2p/16Uiu2HCelesTrak',
      '/ip4/167.172.219.213/tcp/8080/ws/p2p/16Uiu2HCelesTrak',
    ]);
  });

  it('does not dial WebRTC direct from node when the runtime has no browser WebRTC certificate API', () => {
    expect(isLibp2pFlatSqlSyncAddrDialable(
      '/ip4/167.172.219.213/udp/4003/webrtc-direct/certhash/uEiDkQCtOX-kkIk6CsI0pdCvIzTQ4IkRF1ujnZ6CSvED3cw/p2p/16Uiu2HCelesTrak',
      {
        tcp: false,
        webSockets: false,
        webTransport: false,
        webRtcRelay: false,
        webRtcDirect: true,
      },
    )).toBe(false);
  });

  it('builds data summaries by scanning configured schemas over libp2p sync', async () => {
    const calls: FlatSqlSyncQuery[] = [];
    const backend = createLibp2pFlatSqlSyncBackend({
      targetPeerId: '16Uiu2HCelesTrak',
      candidateAddrs: ['/ip4/167.172.219.213/tcp/8080/ws/p2p/16Uiu2HCelesTrak'],
      providerId: 'space-data-network-02',
      sourceName: 'celestrak-gp',
      syncClient: {
        async readFlatSqlSyncChunk(query) {
          calls.push(query);
          return headerOnlyChunk(query.schema, query.schema === 'OMM.fbs' ? 1_999_559 : 0);
        },
      },
    });

    const result = await backend.getDataSummary();

    expect(result).toMatchObject({
      ok: true,
      data: {
        totalRecords: 1_999_559,
        schemas: [{ schemaName: 'OMM.fbs', count: 1_999_559 }],
        sources: [{
          schemaName: 'OMM.fbs',
          providerId: 'space-data-network-02',
          sourceName: 'celestrak-gp',
          count: 1_999_559,
        }],
      },
    });
    expect(calls[0]).toMatchObject({
      targetPeerId: '16Uiu2HCelesTrak',
      candidateAddrs: ['/ip4/167.172.219.213/tcp/8080/ws/p2p/16Uiu2HCelesTrak'],
      schema: 'CAT.fbs',
      providerId: 'space-data-network-02',
      limit: 1,
    });
  });

  it('uses the raw CelesTrak SATCAT CSV source for CAT fallback summary scans', async () => {
    const calls: FlatSqlSyncQuery[] = [];
    const backend = createLibp2pFlatSqlSyncBackend({
      targetPeerId: '16Uiu2HCelesTrak',
      candidateAddrs: ['/ip4/167.172.219.213/tcp/8080/ws/p2p/16Uiu2HCelesTrak'],
      providerId: 'space-data-network-02',
      sourceName: 'celestrak-gp',
      schemas: ['CAT.fbs'],
      syncClient: {
        async readFlatSqlSyncChunk(query) {
          calls.push(query);
          return headerOnlyChunk(query.schema, query.sourceName === 'celestrak-satcat-csv' ? 98_123 : 972_737);
        },
      },
    });

    await expect(backend.getDataSummary()).resolves.toMatchObject({
      ok: true,
      data: {
        totalRecords: 98_123,
        schemas: [{ schemaName: 'CAT.fbs', count: 98_123 }],
        sources: [{
          schemaName: 'CAT.fbs',
          providerId: 'space-data-network-02',
          sourceName: 'celestrak-satcat-csv',
          count: 98_123,
        }],
      },
    });
    expect(calls).toEqual([
      expect.objectContaining({
        schema: 'CAT.fbs',
        providerId: 'space-data-network-02',
        sourceName: 'celestrak-satcat-csv',
        limit: 1,
      }),
    ]);
  });

  it('keeps summary loading usable when one schema is absent on the provider', async () => {
    const backend = createLibp2pFlatSqlSyncBackend({
      targetPeerId: '16Uiu2HCelesTrak',
      candidateAddrs: ['/ip4/167.172.219.213/tcp/8080/ws/p2p/16Uiu2HCelesTrak'],
      providerId: 'space-data-network-02',
      schemas: ['OMM.fbs', 'PNM.fbs'],
      syncClient: {
        async readFlatSqlSyncChunk(query) {
          if (query.schema === 'PNM.fbs') throw new Error('no flatsql schema found for PNM');
          return headerOnlyChunk(query.schema, 1_999_559);
        },
      },
    });

    await expect(backend.getDataSummary()).resolves.toMatchObject({
      ok: true,
      data: {
        totalRecords: 1_999_559,
        schemas: [{ schemaName: 'OMM.fbs', count: 1_999_559 }],
      },
    });
  });

  it('builds data summaries from registered datastore namespaces when advertised over libp2p', async () => {
    const calls: FlatSqlSyncQuery[] = [];
    const backend = createLibp2pFlatSqlSyncBackend({
      targetPeerId: '16Uiu2HCelesTrak',
      candidateAddrs: ['/ip4/167.172.219.213/tcp/8080/ws/p2p/16Uiu2HCelesTrak'],
      schemas: ['OMM.fbs'],
      syncClient: {
        async listFlatSqlSyncDatastores() {
          return {
            count: 1,
            results: [{
              key: 'sdn-ds-v1-history',
              updatedAtMs: 1778712000,
              identity: {
                schemaName: 'OMM.fbs',
                sourcePeerId: 'source:history',
                sourcePublicKey: 'history-public-key',
                providerId: 'space-data-network-02',
                sourceName: 'celestrak-gp-historical',
              },
            }],
          };
        },
        async readFlatSqlSyncChunk(query) {
          calls.push(query);
          return headerOnlyChunk(query.schema, 44_349_135);
        },
      },
    });

    await expect(backend.getDataSummary()).resolves.toMatchObject({
      ok: true,
      data: {
        totalRecords: 44_349_135,
        schemas: [{ schemaName: 'OMM.fbs', count: 44_349_135 }],
        sources: [{
          datastoreKey: 'sdn-ds-v1-history',
          schemaName: 'OMM.fbs',
          providerId: 'space-data-network-02',
          sourceName: 'celestrak-gp-historical',
          producerPeerId: 'source:history',
          producerPublicKey: 'history-public-key',
          count: 44_349_135,
        }],
      },
    });
    expect(calls).toEqual([
      expect.objectContaining({
        schema: 'OMM.fbs',
        datastoreKey: 'sdn-ds-v1-history',
        limit: 1,
      }),
    ]);
  });

  it('merges schema scans into partial datastore summaries with schema-specific CelesTrak source names', async () => {
    const calls: FlatSqlSyncQuery[] = [];
    const backend = createLibp2pFlatSqlSyncBackend({
      targetPeerId: '16Uiu2HCelesTrak',
      candidateAddrs: ['/ip4/167.172.219.213/tcp/8080/ws/p2p/16Uiu2HCelesTrak'],
      providerId: 'space-data-network-02',
      sourceName: 'celestrak-gp',
      schemas: ['CAT.fbs', 'OMM.fbs'],
      syncClient: {
        async listFlatSqlSyncDatastores() {
          return {
            count: 1,
            results: [{
              key: 'sdn-ds-v1-omm-history',
              updatedAtMs: 1778712000,
              identity: {
                schemaName: 'OMM.fbs',
                sourcePeerId: 'source:history',
                sourcePublicKey: 'history-public-key',
                providerId: 'space-data-network-02',
                sourceName: 'celestrak-gp-historical',
              },
            }],
          };
        },
        async readFlatSqlSyncChunk(query) {
          calls.push(query);
          if (query.datastoreKey) return headerOnlyChunk(query.schema, 44_349_135);
          return headerOnlyChunk(query.schema, query.schema === 'CAT.fbs' ? 145_902 : 0);
        },
      },
    });

    await expect(backend.getDataSummary()).resolves.toMatchObject({
      ok: true,
      data: {
        totalRecords: 44_495_037,
        schemas: expect.arrayContaining([
          { schemaName: 'OMM.fbs', count: 44_349_135, totalBytes: 0 },
          { schemaName: 'CAT.fbs', count: 145_902, totalBytes: 0 },
        ]),
        sources: expect.arrayContaining([
          expect.objectContaining({
            datastoreKey: 'sdn-ds-v1-omm-history',
            schemaName: 'OMM.fbs',
            sourceName: 'celestrak-gp-historical',
          }),
          expect.objectContaining({
            schemaName: 'CAT.fbs',
            providerId: 'space-data-network-02',
            sourceName: 'celestrak-satcat-csv',
            count: 145_902,
          }),
        ]),
      },
    });
    const catScan = calls.find((call) => call.schema === 'CAT.fbs');
    expect(catScan).toMatchObject({
      schema: 'CAT.fbs',
      providerId: 'space-data-network-02',
      sourceName: 'celestrak-satcat-csv',
      limit: 1,
    });
  });

  it('falls back to schema scans when a provider does not support datastore discovery yet', async () => {
    const calls: FlatSqlSyncQuery[] = [];
    const backend = createLibp2pFlatSqlSyncBackend({
      targetPeerId: '16Uiu2HCelesTrak',
      candidateAddrs: ['/ip4/167.172.219.213/tcp/8080/ws/p2p/16Uiu2HCelesTrak'],
      providerId: 'space-data-network-02',
      sourceName: 'celestrak-gp',
      schemas: ['OMM.fbs'],
      syncClient: {
        async listFlatSqlSyncDatastores() {
          throw new Error('unsupported sync op "list_datastores"');
        },
        async readFlatSqlSyncChunk(query) {
          calls.push(query);
          return headerOnlyChunk(query.schema, 1_999_559);
        },
      },
    });

    await expect(backend.getDataSummary()).resolves.toMatchObject({
      ok: true,
      data: {
        totalRecords: 1_999_559,
        schemas: [{ schemaName: 'OMM.fbs', count: 1_999_559 }],
      },
    });
    expect(calls).toEqual([
      expect.objectContaining({
        schema: 'OMM.fbs',
        providerId: 'space-data-network-02',
        sourceName: 'celestrak-gp',
      }),
    ]);
  });

  it('loads summary schemas sequentially instead of parallel dialing every schema', async () => {
    let inFlight = 0;
    let maxInFlight = 0;
    const backend = createLibp2pFlatSqlSyncBackend({
      targetPeerId: '16Uiu2HCelesTrak',
      candidateAddrs: ['/ip4/167.172.219.213/tcp/8080/ws/p2p/16Uiu2HCelesTrak'],
      schemas: ['CAT.fbs', 'OMM.fbs', 'PNM.fbs'],
      syncClient: {
        async readFlatSqlSyncChunk(query) {
          inFlight += 1;
          maxInFlight = Math.max(maxInFlight, inFlight);
          await Promise.resolve();
          inFlight -= 1;
          return headerOnlyChunk(query.schema, query.schema === 'OMM.fbs' ? 10 : 0);
        },
      },
    });

    await expect(backend.getDataSummary()).resolves.toMatchObject({ ok: true });

    expect(maxInFlight).toBe(1);
  });

  it('fails visibly when libp2p sync cannot connect', async () => {
    const backend = createLibp2pFlatSqlSyncBackend({
      targetPeerId: '16Uiu2HCelesTrak',
      candidateAddrs: ['/ip4/167.172.219.213/tcp/8080/ws/p2p/16Uiu2HCelesTrak'],
      schemas: ['OMM.fbs'],
      syncClient: {
        async readFlatSqlSyncChunk() {
          throw new Error('failed to dial /space-data-network/flatsql-sync/1.0.0');
        },
      },
    });

    await expect(backend.getDataSummary()).resolves.toMatchObject({
      ok: false,
      capability: {
        id: 'getDataSummary',
        state: 'unavailable',
        reason: 'failed to dial /space-data-network/flatsql-sync/1.0.0',
      },
    });
  });

  it('reads response bytes while the outbound request write is still settling', async () => {
    // The reply can start arriving before close() resolves. The exchange must
    // already be consuming it: a libp2p 3 stream with no 'message' consumer
    // buffers inbound data until maxReadBufferLength and then RESETS, so an
    // implementation that writes first and reads afterwards deadlocks or drops
    // a shard rather than failing loudly.
    const sent: number[][] = [];
    let releaseClose: (() => void) | undefined;
    const closeBlocked = new Promise<void>((resolve) => {
      releaseClose = resolve;
    });
    const stream = messageStreamDouble({
      onSend: (chunk) => {
        sent.push(Array.from(chunk));
      },
      onClose: async () => closeBlocked,
    });

    const exchange = exchangeFlatSqlSyncStream(stream, new Uint8Array([1, 2, 3, 4]));
    await Promise.resolve();
    stream.push(new Uint8Array([9, 8, 7, 6]));
    stream.endRead();
    releaseClose?.();

    await expect(Promise.race([
      exchange,
      new Promise<never>((_, reject) => setTimeout(() => reject(new Error('exchange deadlocked')), 500)),
    ])).resolves.toEqual(new Uint8Array([9, 8, 7, 6]));
    expect(sent).toEqual([[1, 2, 3, 4]]);
  });

  it('does not clone every inbound response chunk before final concatenation', async () => {
    const source = await import('node:fs').then((fs) => fs.readFileSync(new URL('./sdn-backend-libp2p-sync.ts', import.meta.url), 'utf8'));

    expect(source).toContain('chunks.push(streamChunkBytes(chunk))');
    expect(source).not.toContain('chunks.push(cloneStreamBytes(chunk))');
  });

  it('bounds stream exchanges that never close', async () => {
    // The peer answers once and then holds the stream open forever.
    const stream = messageStreamDouble({});
    stream.push(new Uint8Array([9, 8, 7, 6]));

    await expect(Promise.race([
      exchangeFlatSqlSyncStream(stream, new Uint8Array([1, 2, 3, 4]), { timeoutMs: 1, label: 'FlatSQL sync probe' }),
      new Promise<never>((_, reject) => setTimeout(() => reject(new Error('exchange did not time out')), 250)),
    ])).rejects.toThrow('FlatSQL sync probe timed out after 1 ms');
  });
});

/**
 * The shape libp2p 3 gives a protocol dialer: send()/onDrain()/close()/abort()
 * plus an async iterable of inbound messages. src/stream-exchange.test.ts
 * drives the same code against the REAL @libp2p/utils stream implementation;
 * this double exists so the timing cases here can be provoked deterministically.
 */
function messageStreamDouble(options: {
  onSend?(chunk: Uint8Array): void;
  onClose?(): Promise<void>;
  writable?: boolean;
}) {
  const queue: Uint8Array[] = [];
  const waiters: Array<() => void> = [];
  let ended = false;
  const wake = () => {
    for (const resolve of waiters.splice(0)) resolve();
  };
  return {
    push(chunk: Uint8Array) {
      queue.push(chunk);
      wake();
    },
    endRead() {
      ended = true;
      wake();
    },
    send(chunk: Uint8Array) {
      options.onSend?.(chunk);
      return options.writable ?? true;
    },
    async onDrain() {},
    async close() {
      await options.onClose?.();
    },
    abort() {
      ended = true;
      wake();
    },
    async *[Symbol.asyncIterator]() {
      while (true) {
        const chunk = queue.shift();
        if (chunk != null) {
          yield chunk;
          continue;
        }
        if (ended) return;
        await new Promise<void>((resolve) => waiters.push(resolve));
      }
    },
  };
}

function headerOnlyChunk(schema: string, totalCount: number): FlatSqlSyncChunk {
  return {
    header: {
      schema,
      fileIdentifier: '',
      totalCount,
      count: 0,
      limit: 1,
      cursor: 'MA',
      nextCursor: '',
      resumeCursor: '',
      chunkHash: `${schema}:chunk`,
      results: [],
    },
    runs: [],
    records: [],
    recordStream: new Uint8Array(),
  };
}
