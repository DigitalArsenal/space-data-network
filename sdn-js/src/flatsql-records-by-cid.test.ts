import assert from 'node:assert/strict';
import { describe, it } from 'vitest';
import * as flatbuffers from 'flatbuffers';
import { QRP } from 'spacedatastandards.org/lib/js/QRP/QRP.js';
import { QRPFilter } from 'spacedatastandards.org/lib/js/QRP/QRPFilter.js';
import { qrpFilterOp } from 'spacedatastandards.org/lib/js/QRP/qrpFilterOp.js';
import { encodeFlatSqlRecordsByCidRequest, FLATSQL_SYNC_FILTER_CID } from './flatsql-sync';

/** The $QRP request inside a size-prefixed request frame. */
function request(bytes: Uint8Array): QRP {
  return QRP.getRootAsQRP(new flatbuffers.ByteBuffer(bytes.subarray(4)));
}

function filters(q: QRP): Array<{ field: string; op: number; value: string }> {
  const out = [];
  const f = new QRPFilter();
  for (let i = 0; i < q.filtersLength(); i++) {
    q.FILTERS(i, f);
    out.push({ field: f.FIELD() ?? '', op: f.OP(), value: f.VALUE() ?? '' });
  }
  return out;
}

describe('records by CID (stack #1705)', () => {
  it('names the schema, no lane, and FILTERS [CID In "a,b"]', () => {
    const q = request(encodeFlatSqlRecordsByCidRequest({ schema: 'PNM.fbs', cids: [' bafyA ', '', 'bafyB'] }));
    assert.equal(q.SCHEMA_NAME(), 'PNM.fbs');
    assert.equal(q.PROVIDER_ID() ?? '', '');
    assert.equal(q.SOURCE_NAME() ?? '', '');
    assert.equal(q.BATCH_ID() ?? '', '');
    assert.equal(q.CURSOR() ?? '', '');
    assert.equal(q.ORIGIN_ID() ?? '', '');
    assert.equal(q.LIMIT(), 2);
    assert.deepEqual(filters(q), [{ field: FLATSQL_SYNC_FILTER_CID, op: qrpFilterOp.In, value: 'bafyA,bafyB' }]);
  });

  it('keeps a lane and batch when one is named (a batch fetch)', () => {
    const q = request(encodeFlatSqlRecordsByCidRequest({ schema: 'OMM.fbs', providerId: 'p', sourceName: 's', batchId: 'b', cids: ['bafyA'] }));
    assert.equal(q.PROVIDER_ID(), 'p');
    assert.equal(q.SOURCE_NAME(), 's');
    assert.equal(q.BATCH_ID(), 'b');
    assert.equal(filters(q).at(-1)?.value, 'bafyA');
  });

  it('refuses an empty CID list', () => {
    assert.throws(() => encodeFlatSqlRecordsByCidRequest({ schema: 'PNM.fbs', cids: [' '] }), /at least one CID/);
  });
});
