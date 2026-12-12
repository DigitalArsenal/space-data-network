// Use the public sdn-js reader over the loopback transport to replay a staged
// publication. Inputs are the same --feed and -asset pairs given to stage.mjs.
import assert from "node:assert/strict";
import { execFile, execFileSync } from "node:child_process";
import { createHash, randomUUID } from "node:crypto";
import { readFileSync, readdirSync, unlinkSync } from "node:fs";
import { mkdtemp, open, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { createRequire } from "node:module";
import { resolve } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { fileURLToPath, pathToFileURL } from "node:url";
import { promisify } from "node:util";

const [stage, ...opts] = process.argv.slice(2);
if (!stage || !opts.length) throw Error("Supply the stage directory and its --feed / -asset arguments");
const client = process.env.SDN_JS_ROOT ?? new URL("../../../sdn-js/", import.meta.url).pathname;
const require = createRequire(resolve(client, "package.json"));
const load = (id) => import(pathToFileURL(require.resolve(id)));
const sdk = createRequire(resolve(process.env.SDN_MODULES_ROOT ?? ".", "package.json"));
const { decodeIngestRequest } = await import(
  pathToFileURL(sdk.resolve("space-data-module-sdk/runtime-contracts"))
);
const sdn = await load("./dist/index.mjs");
assert.ok(await sdn.initHDWallet());
const { DPM } = await load("spacedatastandards.org/lib/js/DPM/main.js");
const { Builder, ByteBuffer } = require("flatbuffers");
const { peerIdFromPublicKey } = await load("@libp2p/peer-id");
const { publicKeyFromRaw } = await load("@libp2p/crypto/keys");
const { CID } = await load("multiformats/cid");
const { sha256 } = await load("multiformats/hashes/sha2");
const hex = (b) => createHash("sha256").update(b).digest("hex");
const rawCid = async (b) => String(CID.createV1(0x55, await sha256.digest(b)));

const state = (name) => readFileSync(resolve(stage, name), "utf8").trim();
const targetPeerId = state("peer-id");
const origin = state("origin");
assert.match(origin, /^http:\/\/127\.0\.0\.1:\d+$/);
async function get(path, opts = {}) {
  const response = await fetch(origin + path, { ...opts, redirect: "error" });
  assert.equal(response.status, 200, path);
  return Buffer.from(await response.arrayBuffer());
}
const transport = {
  dialProtocol(peer, protocol, body) {
    assert.equal(peer, targetPeerId);
    return get(protocol, { method: "POST", body });
  },
};
async function recordCids(bytes) {
  const ids = [];
  for (let i = 0; i < bytes.length;) {
    const size = bytes.readUInt32LE(i);
    assert.ok(size >= 8 && i + 4 + size <= bytes.length);
    ids.push(await rawCid(bytes.subarray(i + 4, i + 4 + size)));
    i += 4 + size;
  }
  return ids;
}
// Exercise both a full final window and a byte-limited multi-page batch.
const followed = new Set();
async function verifyFollower(schema, revision, total, notices) {
  const input = await mkdtemp(resolve(tmpdir(), "sdn-follower-"));
  try {
    for (const [i, notice] of notices.entries()) {
      const name = String(i).padStart(8, "0") + ".pnm";
      await writeFile(resolve(input, name), notice, { flag: "wx", mode: 0o600 });
    }
    execFileSync(fileURLToPath(new URL("../../../scripts/go-with-wasmedge.sh", import.meta.url)), [
      "test", "-count=1", "-v", "-run", "^TestFollowStagedPublication$", "./cmd/stage-publications",
    ], {
      cwd: fileURLToPath(new URL("../../", import.meta.url)),
      stdio: "inherit",
      env: {
        ...process.env,
        SDN_FOLLOWER_INPUT: input,
        SDN_FOLLOWER_ORIGIN: origin,
        SDN_FOLLOWER_PEER: targetPeerId,
        SDN_FOLLOWER_SCHEMA: schema,
        SDN_FOLLOWER_REVISION: revision,
        SDN_FOLLOWER_TOTAL: String(total),
      },
    });
    followed.add(notices.length > 1);
  } finally {
    await rm(input, { recursive: true });
  }
}

async function verifyFeed(stream, request) {
  const { schema, tags, provenance } = decodeIngestRequest(readFileSync(request));
  const { providerId, sourceName, batchId } = tags;
  const q = { targetPeerId, schema, providerId, sourceName, batchId };
  const rows = [];
  let cursor = "";
  do {
    const page = await sdn.requestFlatSqlPublishedList(transport, { ...q, cursor });
    rows.push(...page.publications);
    cursor = page.nextCursor;
    if (!cursor) assert.equal(rows.length, page.totalCount);
  } while (cursor);
  assert.ok(rows.length);
  const expected = readFileSync(stream);
  assert.equal(hex(expected), provenance.normalizedSha256);
  assert.equal(rows[0].batchCompletion, "complete");
  assert.ok(rows[0].batchRevision);
  const before = (await recordCids(expected)).sort(),
    after = [];
  const notices = [];
  for (const row of rows.sort((a, b) => a.offset - b.offset)) {
    assert.equal(row.offset, after.length);
    assert.equal(row.batchCompletion, "complete");
    assert.equal(row.batchRevision, rows[0].batchRevision);
    assert.equal(row.batchTotalRecords, before.length);
    assert.ok(row.limit > 0 && row.limit <= 50_000);
    assert.equal(row.recordCount, Math.min(row.limit, before.length - row.offset));
    if (rows.length === 1) assert.equal(row.recordCount, row.limit);
    assert.equal(row.availability, "available");
    assert.equal(row.schemaName, schema);
    assert.equal(row.providerId, providerId);
    assert.equal(row.sourceName, sourceName);
    assert.equal(row.batchId, batchId);
    const key = row.signingPublicKey;
    assert.equal(key.length, 32);
    assert.equal(peerIdFromPublicKey(publicKeyFromRaw(key)).toString(), targetPeerId);
    const { records, header } = await sdn.requestFlatSqlRecordsByCid(transport, {
      targetPeerId,
      schema: "PNM.fbs",
      cids: [row.pnmCid],
    });
    assert.equal(records.length, 1);
    assert.equal(await rawCid(records[0]), row.pnmCid);
    assert.equal(header.fileIdentifier, "$PNM");
    assert.equal(header.results[0].cid, row.pnmCid);
    const pnm = Buffer.from(records[0]);
    assert.equal(pnm.readUInt32LE(0), pnm.length - 4);
    assert.equal(pnm.toString("ascii", 8, 12), "$PNM");
    assert.deepEqual(await get("/ipfs/" + row.pnmCid), pnm);
    const notice = await sdn.verifySignedPnm(pnm, key);
    assert.equal(notice.cid, row.manifestCid);
    const manifest = await get("/ipfs/" + notice.cid);
    assert.equal(await rawCid(manifest), notice.cid);
    const proof = await sdn.verifySignedDatasetManifest(manifest, key);
    assert.equal(proof.providerPeerId, targetPeerId);
    assert.equal(proof.fileId, notice.fileId);
    assert.equal(proof.encrypted, false);
    const wrong = Uint8Array.from(key);
    wrong[0] ^= 1;
    await assert.rejects(sdn.verifySignedPnm(pnm, wrong));
    await assert.rejects(sdn.verifySignedDatasetManifest(manifest, wrong));
    const bb = new ByteBuffer(manifest);
    assert.ok(DPM.bufferHasIdentifier(bb));
    const m = DPM.getRootAsDPM(bb).unpack();
    assert.equal(m.UPDATE_ID, `${batchId}:part-${String(rows.indexOf(row) + 1).padStart(6, "0")}`);
    assert.deepEqual(proof.rowWindow, {
      schemaName: schema, providerId, sourceName, batchId, offset: BigInt(row.offset),
      limit: BigInt(row.limit), totalCount: BigInt(before.length),
      querySha256: row.querySha256, resultSha256: row.resultSha256,
    });
    // Repack the real publication, preserving the issued signature. The
    // control must still verify. Relabeling its batch or changing only the
    // selected page or total must lose authorization.
    if (row === rows[0] || row === rows.at(-1)) {
      const repack = (fields) => {
        const copy = DPM.getRootAsDPM(new ByteBuffer(manifest)).unpack();
        Object.assign(copy.QUERY, fields);
        const builder = new Builder(manifest.length);
        DPM.finishDPMBuffer(builder, copy.pack(builder));
        return builder.asUint8Array();
      };
      assert.deepEqual(await sdn.verifySignedDatasetManifest(repack({}), key), proof);
      for (const fields of [
        { BATCH_IDS: [batchId + "-other"] },
        { ROW_OFFSET: BigInt(row.offset) + 1n },
        { ROW_LIMIT: BigInt(row.limit) + 1n },
        { TOTAL_COUNT: BigInt(before.length) + 1n },
      ]) await assert.rejects(sdn.verifySignedDatasetManifest(repack(fields), key), /signature|row window|page count/i);
    }
    assert.deepEqual(m.QUERY.BATCH_IDS, [batchId]);
    assert.equal(m.QUERY.ROW_OFFSET, BigInt(row.offset));
    assert.equal(m.QUERY.ROW_LIMIT, BigInt(row.limit));
    assert.equal(m.QUERY.TOTAL_COUNT, BigInt(before.length));
    assert.equal(m.QUERY.QUERY_SHA256, row.querySha256);
    assert.equal(m.QUERY.RESULT_SHA256, row.resultSha256);
    assert.ok(m.QUERY.PROVIDER_IDS.includes(providerId));
    const source = m.SOURCES.find((x) => x.SOURCE_NAME === sourceName);
    assert.equal(source.CITATION, tags.citation);
    assert.equal(Date.parse(source.RETRIEVED_AT), Number(provenance.retrievedMs));
    for (const cid of [row.shardCid, row.indexCid]) {
      const asset = m.ASSETS.find((a) => a.CID === cid);
      const bytes = await get("/ipfs/" + cid);
      assert.equal(bytes.length, Number(asset.BYTE_LENGTH));
      assert.equal(hex(bytes), asset.BYTE_SHA256);
      if (cid === row.shardCid) {
        assert.equal(hex(bytes), row.shardSha256);
        assert.ok(bytes.length <= 16 * 1024 * 1024);
        const slice = await recordCids(bytes);
        assert.equal(row.recordCount, slice.length);
        assert.equal(Number(source.RECORD_COUNT), slice.length);
        after.push(...slice);
        // A small signed catalog may name one record in a much larger feed.
        const first = bytes.subarray(4, 4 + bytes.readUInt32LE(0));
        const recordCid = await rawCid(first);
        const scoped = await sdn.requestFlatSqlRecordsByCid(transport, {
          targetPeerId,
          schema,
          cids: [recordCid],
        });
        assert.equal(scoped.records.length, 1);
        assert.equal(await rawCid(scoped.records[0]), recordCid);
        const other = await sdn.requestFlatSqlRecordsByCid(transport, {
          targetPeerId,
          schema: "PNM.fbs",
          cids: [recordCid],
        });
        assert.equal(other.records.length, 0);
      }
    }
    if (!followed.has(rows.length > 1)) notices.push(pnm);
  }
  assert.deepEqual(after, before, "the signed windows contain the source records in canonical CID order");
  if (notices.length) await verifyFollower(schema, rows[0].batchRevision, before.length, notices);
  console.log(
    schema,
    providerId,
    sourceName,
    after.length,
    "records in",
    rows.length,
    "windows, maximum",
    Math.max(...rows.map((r) => r.byteCount)),
    "bytes",
  );
}
const append = (file, receipt) => promisify(execFile)(process.execPath, [
  fileURLToPath(new URL("./stage.mjs", import.meta.url)), "--append", stage, "--feed", file, receipt,
]);

// These two optional append probes are for a dedicated reload fixture with
// an initially absent batch and first record. Exercise the actual SDN reader.
async function assertHidden(file, receipt) {
  const { schema, tags } = decodeIngestRequest(readFileSync(receipt));
  const { providerId, sourceName, batchId } = tags;
  const page = await sdn.requestFlatSqlPublishedList(transport, { targetPeerId, schema, providerId, sourceName, batchId });
  assert.equal(page.totalCount, 0);
  assert.equal(page.publications.length, 0);
  const bytes = readFileSync(file);
  const first = await rawCid(bytes.subarray(4, 4 + bytes.readUInt32LE(0)));
  const { records } = await sdn.requestFlatSqlRecordsByCid(transport, { targetPeerId, schema, cids: [first] });
  assert.equal(records.length, 0);
}

async function checkReload(previous, file, receipt) {
  assert.ok(previous, "Supply an initial --feed before --append-feed");
  await assertHidden(file, receipt);
  const inbox = resolve(stage, "inbox");
  const active = () => readdirSync(inbox).some(name => name.endsWith(".args.active"));
  assert.ok(!active(), "Use an idle test stage");
  const pipe = resolve(inbox, randomUUID() + ".pipe");
  execFileSync("mkfifo", ["-m", "600", pipe]);
  const bytes = readFileSync(file);
  try {
    // The wrapper reads the complete feed first. Its active marker means
    // the Go process has claimed the request and will reopen the same path.
    const done = append(pipe, receipt);
    await writeFile(pipe, bytes);
    while (!active()) {
      assert.equal(await Promise.race([done, delay(10)]), undefined, "Append ended before the stage read its feed");
    }
    const writer = await open(pipe, "w");
    try {
      // Hold EOF until the old signed read and the new batch's negative
      // probes complete. This tests progress independent of machine speed.
      await writer.writeFile(bytes);
      await verifyFeed(...previous);
      await assertHidden(file, receipt);
      assert.ok(active());
    } finally {
      await writer.close();
      await done;
    }
    await verifyFeed(file, receipt);
  } finally {
    unlinkSync(pipe);
  }
}

let previous;
let feeds = 0,
  assets = 0;
for (let i = 0; i < opts.length; i++) {
  if (opts[i] === "--feed") {
    previous = [opts[++i], opts[++i]];
    await verifyFeed(...previous);
    feeds++;
  } else if (opts[i] === "--refuse-feed") {
    const file = opts[++i], receipt = opts[++i];
    await assertHidden(file, receipt);
    await assert.rejects(append(file, receipt), /record \d+: \d+ bare bytes exceed the safe FlatSQL payload.*partition at the producer/);
    await assertHidden(file, receipt);
  } else if (opts[i] === "--append-feed") {
    await checkReload(previous, opts[++i], opts[++i]);
    feeds++;
  } else if (opts[i] === "-asset") {
    const data = readFileSync(opts[++i]);
    const { importFile } = await load("ipfs-unixfs-importer");
    const { cid } = await importFile(
      { content: data },
      {
        async put(c) {
          return c;
        },
      },
      { cidVersion: 1, rawLeaves: true, profile: "unixfs-v0-2015" },
    );
    const bytes = await get("/ipfs/" + cid);
    assert.deepEqual(bytes, data);
    const receipt = readFileSync(resolve(stage, "receipts", cid + ".pnm"));
    const claimed = await sdn.verifySignedPnm(
      receipt,
      (await load("@libp2p/peer-id")).peerIdFromString(targetPeerId).publicKey.raw,
    );
    assert.equal(claimed.cid, String(cid));
    assert.equal(claimed.fileId, hex(data));
    assets++;
  } else throw Error("Unrecognized input: " + opts[i]);
}
console.log("Verified", feeds, "SDS publications and", assets, "model pins from", targetPeerId);
