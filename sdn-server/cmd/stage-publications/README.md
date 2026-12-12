# Local SDN publication staging

This command accepts already-produced, shareable SDS streams and GLB files for an isolated development session. It creates a new FlatSQL store, an offline Kubo repository, and a disposable Ed25519 publisher. It has no public swarm transport, no remote write endpoint and no access to a running node's identity. The stage is local even if its input has a public license.

## Run

Use the repository's patched WasmEdge prefix, Go toolchain, Kubo CLI, and a Node release with `process.execve`. Set `SDN_MODULES_ROOT` to a checkout resolving `space-data-module-sdk/runtime-contracts`. Set `SDS_SCHEMA` to the canonical SDS schema directory containing each standard's `main.fbs`.

From the SDN repository root, with the input paths and a new directory name in the environment, run the following in Bash.

```bash
cli=sdn-server/cmd/stage-publications
scripts/go-with-wasmedge.sh build -o "$BINARY" ./cmd/stage-publications
args=(--feed "$RECORDS" "$METADATA")
for file in "$MODELS"/*.glb; do args+=(-asset "$file"); done
node "$cli/stage.mjs" "$BINARY" -schemas "$SDS_SCHEMA" -dir "$SESSION" -reload "${args[@]}"
```

Omit the model loop for records alone. Supply additional `--feed` pairs for other sources and schemas. Each pair consists of an exact size-prefixed SDS stream followed by its bare SDK IngestRequest. The wrapper checks the normalized digest, count, presence of source identity and retrieval time, and refuses encrypted inputs. The stage checks the digest again, validates the record envelopes through SDN, and indexes the original bare records by CID.

The stage checks every record before writing the feed. A default FlatSQL format 4 slot allows 8,323,072 encoded bytes. Its plain record budget is 8,322,982 bytes after reserving the header and optional ingest identity. The four-byte stream prefix is excluded. An oversized record rejects the whole feed with its zero-based index and byte count. Partition the source into smaller complete SDS records at the producer and regenerate the IngestRequest. The stage preserves every submitted byte.

SDN chooses each query window using `IndexedRecordWindowLimitForBytes`. A shard may occupy at most 16 MiB, including the size prefixes. The signed DPM query binds each CID-ordered window to its row offset, row limit and total record count for the batch. A short window can be followed by another window when the byte budget binds. Accept a complete batch only when contiguous, non-overlapping windows cover exactly the signed total. The host pins each shard and index, signs its DPM and PNM, then fetches and replays the canonical query with `VerifyDatasetPublicationReplay` before listing the publication. Every exported CID must belong to the input stream, and every input record must occur exactly once. GLBs use the node's asset pin policy with independent byte readback. The receipts directory holds signed size-prefixed PNMs whose FILE_ID is each GLB's SHA-256.

The output directory must be new. Read `origin` and `peer-id` once the host reports readiness. Publish these values only to the local dev connector. A new process creates a fresh publisher, so after an exact cold replay repin the public identity. Fresh signatures and publication clocks can change the publication CIDs. SDS records, model files and their CIDs remain unchanged.

## Retrieve and verify

Proxy the following routes through the development server's own origin. HTTP carries the exact SDN binary payload. The browser uses its normal SHA-256, peer identity, signature and shard checks.

| Method | Route | Response |
| --- | --- | --- |
| POST | `/space-data-network/flatsql-sync/2.0.0/list-published` | A syncwire QRP page for the requested schema and source. An empty lane has zero rows. |
| POST | `/space-data-network/flatsql-sync/2.0.0/read-chunk` | A keyed QRP scan for up to 128 staged CIDs in the named schema, bounded to 64 MiB. |
| GET | `/ipfs/<cid>` | Exact, staged and verified content from offline Kubo. |

Use `requestFlatSqlPublishedList` to discover complete revisions of a named batch. Match the public signing identity to the pinned peer. Retrieve the announcement by `PNM_CID` with `requestFlatSqlRecordsByCid`. The returned record is the complete size-prefixed `$PNM`. Check its length and CID, then pass those same bytes to `verifySignedPnm`. Fetch the announced manifest by CID, verify it with `verifySignedDatasetManifest` and match the peer, file, source, schema, batch, row window and digests to the listing. The announcement's `UPDATE_ID` labels one part. The signed `$DPM` query identifies the batch. Check that its ordered windows cover the signed record count exactly once, including a full last page. An authenticated index can also name a single record for a keyed read.

With a built sdn-js package at `SDN_JS_ROOT`, run the E2E from another terminal with the same file arguments. The follower phase uses the same patched WasmEdge prefix as the producer. `SPACE_DATA_STANDARDS_ROOT` points to the checkout containing `schema/`.

```bash
SPACE_DATA_STANDARDS_ROOT="$(dirname "$SDS_SCHEMA")" node "$cli/stage-publications.e2e.mjs" "$SESSION" "${args[@]}"
```

The check uses sdn-js, rejects altered verifier keys, compares the signed asset lengths and digests, verifies every record against the submitted bytes, checks that a different schema cannot retrieve the same record, and validates GLB pin receipts and bytes.

For the first single-page and first multi-page feed supplied, a fresh follower imports the exact signed announcements. Include both feed sizes to exercise both page boundaries. The follower checks a missing manifest, a missing final shard and a false completion made from a genuine prefix. While a batch is pending, the collection policy must protect every announcement, manifest, index and shard. Only a complete batch can become current.

The follower reads the full stream byte for byte, changes one byte of its own temporary copy without changing the size and checks that the store refuses to serve it. Restoring the original bytes must restore the exact stream. The follower repeats the import and read using only local content.

## Update a running stage

Pass `-reload` at startup to keep its ephemeral signer in memory. Submit updated feed pairs or assets from the same account.

```bash
node "$cli/stage.mjs" --append "$SESSION" --feed "$NEW_RECORDS" "$NEW_METADATA"
```

The wrapper queues local NUL-delimited command arguments in the private session inbox. The host accepts only input options and never invokes a shell. A publication with the same schema, provider, source, batch, provenance and bytes is a no-op. A conflicting receipt for that batch is refused. A new batch is listed alongside the prior one under the same peer. Refresh the listing to observe it. This exercises signed publication and retrieval, without opening a live subscription or sending PubSub traffic.

Readers retain access to the verified catalog throughout an append. Once every window of a feed has verified and registered, the stage makes the whole batch visible together with its records, notices and pinned bytes. A failed feed grants no new reads. A request with multiple feeds commits them independently.

To exercise live appends, use a dedicated idle `-reload` session on a POSIX host with `mkfifo`. Supply an oversized feed and a valid replacement whose batches and first records are absent from the initial stage. The E2E checks rejection, holds the next append open while replaying the previous signed feed, then verifies the newly visible batch.

```bash
node "$cli/stage-publications.e2e.mjs" "$SESSION" --feed "$RECORDS" "$METADATA" \
  --refuse-feed "$OVERSIZED_RECORDS" "$OVERSIZED_METADATA" \
  --append-feed "$NEW_RECORDS" "$NEW_METADATA"
```

Interrupt the command to stop the server and remove its isolated Kubo repository. The output directory remains available for inspection. Use `-stage-only` for a verification run that exits immediately. Do not point any UI at a stage containing sensitive or restricted inputs.
