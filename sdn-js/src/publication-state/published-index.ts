/**
 * The index of one published shard: a batch publication's QUERY_INDEX asset, a PublicationState.fbs record (`*.index.fb`)
 * that says where each record is in the shard and under which addresses. The bytes are the caller's to check against the
 * signed manifest first. The generated readers come from scripts/build-publication-schema.mjs.
 */
import * as flatbuffers from 'flatbuffers';
import { Body } from './generated/pst/Body';
import { ExportIndex } from './generated/pst/ExportIndex';
import { IndexRecord } from './generated/pst/IndexRecord';
import { PublicationState } from './generated/pst/PublicationState';

export interface PublishedIndexRecord {
  /** CIDv1 of the record alone: the store's record ID. */
  cid: string;
  /** CIDv1 of the shard frame `[4-byte length][record]`, the one SDS `$CAT` RECORD_CID names; '' when the publishing node did not state it. */
  frameCid: string;
  /** Where the frame starts in the shard. */
  offset: number;
  /** The record's length, without its 4-byte prefix. */
  length: number;
}

export interface PublishedIndex {
  schemaName: string;
  shardSha256: string;
  records: PublishedIndexRecord[];
}

/** Reads a published shard's index. Throws on bytes that are not one, or that name no shard digest, record address, offset or length. */
export function readPublishedIndex(bytes: Uint8Array): PublishedIndex {
  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  if (bytes.length < 12 || view.getUint32(0, true) !== bytes.length - 4 || String.fromCharCode(...bytes.subarray(8, 12)) !== '$PST') {
    throw new Error('published index is not a size-prefixed PublicationState.fbs record');
  }
  const state = PublicationState.getSizePrefixedRootAsPublicationState(new flatbuffers.ByteBuffer(bytes));
  if (state.version() !== 1 || state.payload_type() !== Body.ExportIndex) throw new Error('published index is not a version 1 export index');
  const index = state.payload(new ExportIndex()) as ExportIndex | null;
  if (!index || index.record_count() !== index.recordsLength()) throw new Error('published index states another number of records than it lists');
  const shardSha256 = index.shard_sha256() ?? '';
  if (!/^[0-9a-f]{64}$/i.test(shardSha256)) throw new Error('published index names no shard digest');
  const record = new IndexRecord();
  const records = Array.from({ length: index.recordsLength() }, (_, i) => {
    index.records(i, record);
    const row = { cid: record.cid() ?? '', frameCid: record.frame_cid() ?? '', offset: Number(record.offset()), length: Number(record.length()) };
    if (!row.cid || !Number.isSafeInteger(row.offset) || !Number.isSafeInteger(row.length) || row.offset < 0 || row.length <= 0) {
      throw new Error('published index has a record without a CID, an offset or a length');
    }
    return row;
  });
  return { schemaName: index.schema_name() ?? '', shardSha256, records };
}
