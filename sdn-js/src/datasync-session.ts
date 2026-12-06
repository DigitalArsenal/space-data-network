/**
 * Datasync session (loop D.4): a bounded walk of a peer's flatsql-sync
 * cursor chain (flatsql-sync 2.0.0 `read-chunk` over the server's
 * rowid-snapshot cursor; the cursor carries its snapshot) that materializes every chunk into THE engine record store with
 * true provider/source/batch provenance.
 */
import type {
  FlatSQLEngineRecordStore,
  EngineSyncChunkIngestOptions,
} from './engine-record-store';
import { FlatSqlSyncError, type FlatSqlSyncChunk, type FlatSqlSyncQuery } from './flatsql-sync';

/** The $QRP ERROR_CODE of a cursor walk whose lane a supersede changed mid-walk (node HTTP 409). */
export const FLATSQL_SNAPSHOT_CHANGED = 'snapshot_changed';

/** Restarts a walk makes on snapshot_changed before it surfaces the error. */
export const FLATSQL_SNAPSHOT_RESTARTS = 3;

/** The transport surface a sync session drives (SDNNode satisfies it). */
export interface FlatSqlSyncChunkTransport {
  readFlatSqlSyncChunk(query: FlatSqlSyncQuery): Promise<FlatSqlSyncChunk>;
}

export interface FlatSqlSchemaSyncOptions extends EngineSyncChunkIngestOptions {
  /** Chunk budget for this session (bounded by design; default 32); each restart gets it whole. */
  maxChunks?: number;
  /** Restarts on snapshot_changed before the error surfaces (default FLATSQL_SNAPSHOT_RESTARTS). */
  maxSnapshotRestarts?: number;
}

/** Result of a bounded datasync session (loop D.4 `syncFlatSqlSchema`). */
export interface FlatSqlSchemaSyncSummary {
  schema: string;
  standardId: string;
  /** Chunks fetched from the peer this session. */
  chunks: number;
  /** Record frames delivered by the peer (before dedupe). */
  totalRecords: number;
  /** New engine rows materialized (idempotent replay ingests 0). */
  ingestedRecords: number;
  /** New envelope index rows. */
  indexedEnvelopes: number;
  /** Engine source partitions touched (true provider/source provenance). */
  sources: string[];
  /** Continuation cursor (rowid-snapshot space): empty when the walk completed. */
  nextCursor: string;
  /** Set when the walk completed: resumes this query with records stored since. */
  resumeCursor: string;
  complete: boolean;
  /** Walks discarded and restarted from the first page because the lane changed under them. */
  restarts: number;
}

/**
 * Walk `read-chunk` pages from `transport` and materialize each into
 * `store` (per-provider engine source partitions + envelope index rows +
 * ingested-keys dedupe — see FlatSQLEngineRecordStore.ingestSyncChunk).
 * Stops when the peer reports no next cursor, a chunk comes back empty, or
 * `maxChunks` is reached; the summary's `nextCursor` resumes the walk.
 *
 * When a page answers snapshot_changed (a supersede changed the lane under
 * the walk; HTTP 409), the walk is discarded and restarted from the first
 * page with no cursor, at most `maxSnapshotRestarts` times; then the
 * FlatSqlSyncError surfaces. Records a discarded walk ingested stay in the
 * store (ingest is idempotent by record); the summary counts the last walk.
 */
export async function syncFlatSqlSchemaIntoStore(
  transport: FlatSqlSyncChunkTransport,
  store: FlatSQLEngineRecordStore,
  query: FlatSqlSyncQuery,
  options: FlatSqlSchemaSyncOptions = {},
): Promise<FlatSqlSchemaSyncSummary> {
  const { maxSnapshotRestarts, ...walkOptions } = options;
  const restartBudget = Math.max(0, Math.floor(maxSnapshotRestarts ?? FLATSQL_SNAPSHOT_RESTARTS));
  for (let restarts = 0; ; restarts += 1) {
    try {
      // A restart starts over at the first page with no cursor, which pins
      // the lane's current head (stack #1571).
      const walkQuery = restarts === 0 ? query : { ...query, cursor: undefined, resumeCursor: undefined };
      return { ...await walkFlatSqlSchema(transport, store, walkQuery, walkOptions), restarts };
    } catch (error) {
      if (!(error instanceof FlatSqlSyncError) || error.code !== FLATSQL_SNAPSHOT_CHANGED || restarts >= restartBudget) throw error;
    }
  }
}

/** One walk of the cursor chain; a snapshot_changed page throws and the caller restarts. */
async function walkFlatSqlSchema(
  transport: FlatSqlSyncChunkTransport,
  store: FlatSQLEngineRecordStore,
  query: FlatSqlSyncQuery,
  options: Omit<FlatSqlSchemaSyncOptions, 'maxSnapshotRestarts'>,
): Promise<Omit<FlatSqlSchemaSyncSummary, 'restarts'>> {
  const { maxChunks, ...ingestOptions } = options;
  const chunkBudget = Math.max(1, Math.floor(maxChunks ?? 32));
  const summary: Omit<FlatSqlSchemaSyncSummary, 'restarts'> = {
    schema: query.schema,
    standardId: query.schema.trim().split('.')[0]?.toUpperCase() ?? '',
    chunks: 0,
    totalRecords: 0,
    ingestedRecords: 0,
    indexedEnvelopes: 0,
    sources: [],
    nextCursor: query.cursor ?? '',
    resumeCursor: '',
    complete: false,
  };
  const sources = new Set<string>();
  let cursor = query.cursor ?? '';

  while (summary.chunks < chunkBudget) {
    const chunk = await transport.readFlatSqlSyncChunk({ ...query, ...(cursor ? { cursor } : {}) });
    summary.chunks += 1;
    const result = await store.ingestSyncChunk(chunk, {
      ...ingestOptions,
      providerId: ingestOptions.providerId ?? query.providerId ?? null,
      sourceName: ingestOptions.sourceName ?? query.sourceName ?? null,
    });
    summary.totalRecords += result.totalRecords;
    summary.ingestedRecords += result.ingestedRecords;
    summary.indexedEnvelopes += result.indexedEnvelopes;
    for (const source of result.sources) sources.add(source);
    cursor = chunk.header.nextCursor;
    summary.nextCursor = cursor;
    summary.resumeCursor = chunk.header.resumeCursor;
    if (!cursor || chunk.header.count === 0) {
      summary.complete = true;
      break;
    }
  }
  summary.sources = [...sources];
  return summary;
}
