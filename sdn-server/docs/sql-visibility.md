# SQL visibility and store compatibility

Complete visibility can make scans, sorts and joins examine more records. Row,
byte, result, deadline and memory budgets still apply. Exhaustion is an error;
it does not turn an incomplete query into a successful result.

## Every record is visible

The stream store keeps every stored record of every standard visible to SQL.
There is no record window and no setting for one (stack #1387, after #651):
`storage.unlimited_sql_visibility` is gone. A store created by an earlier build
with bounded registrations (the old 10,000-record window, 400,000 for `$OMM`
and `$TBS`) is promoted to layout 2 the first time this build registers its
types. The promotion is one way: back the store up before the upgrade, and a
build older than layout 2 refuses the store afterwards.

## Storage limit: writes are refused, nothing is evicted

`storage.max_size` is the store's disk limit. Once the store holds that much,
every write is refused: a publisher gets HTTP 507 with the limit and the bytes
held, and `GET /api/v1/storage` reports `"writes_refused": true`. No record is
evicted to make room. Raise the limit (the dashboard's storage editor or
`storage.max_size`) or free space to accept writes again. The only records a
node removes are the ones a publication retention policy states
(`replace-current` drops superseded batches; `keep-all` and `archive-all` keep
them).

## Identify the store

The stream backend writes format 5 under `fsql5/` (retaining `fsql4/` as a
rollback copy when converted from format 4). Directory names alone do not
identify the disk format. `spacedatanetwork status --config <config>` prints
backend format, stream format, layout and required layout.
`spacedatanetwork store-migrate --store <data> --status` reads the markers
without opening an engine or changing files. The marker reader validates
lengths, magic, CRC32C and UUIDs. STORE encodes stream format at byte 4 and
layout at byte 6, both little-endian. A valid `STORE.unlimited` promotion
intent also requires layout 2 support. Corrupt or mixed markers require
recovery, not creation of an empty replacement store.

## Query access and budgets

Complete visibility does not grant access to additional private data. Opaque
and field-sealed types have no SQL relation, including through trusted module
queries, metadata counts and raw-record shortcuts. Durable CID access remains
subject to the existing storage authorization. A statement naming a relation
the store does not have (a standard the node does not register, a CID-only or
field-sealed one, an unknown source) fails on every path ("no such table";
"no SQL relation" on the trusted raw stream modules read); it is never an
empty answer. A
registered standard with no records answers an empty result.

A standard whose field SDN seals at rest is one an extraction rule reads is
not registered, on a bounded and an unlimited store alike: the node starts,
logs a warning naming the standard, the field and the rule, refuses every
write to it, and a statement naming it fails. `spacedatanetwork status` and
`store-migrate --status` list such standards (`store_unregistered_standards`,
`none` for the embedded standards). Any other failed registration of an
unlimited store aborts startup before the store is promoted.

`QueryAll` (the newest records of a standard, `GET /api/v1/pubsub/messages`)
answers at most 10,000 records and says when more are stored: the page is
marked truncated (QRP `TRUNCATED`, status partial). Complete reads page with
the data scan or keyset SQL.

The direct SQL HTTP route requires administrator trust. Public sandboxed SQL
uses defaults of 200,000 output rows, five seconds and
128 MiB output. Its engine scan limits are separately one million examined rows
and 256 MiB bytes read. These are execution limits, not visibility windows.
Interactive storage queries have different limits. Point lookups with canonical
binary `_cid` equality use the index; scans and joins can still be expensive.
Unfiltered whole-type `COUNT(*)` and `COUNT(_cid)` use live metadata, subject to
quarantine and visibility rules. Filtered counts use the normal query path.

## Cache configuration

`storage.row_cache_bytes` maps to `format4.Tuning.RowCacheBytes` and engine config
tag 52. Zero selects 32 MiB. A nonzero value must be at least 16 KiB. The shared
budget covers cached row-order pages, verification metadata, views and run
descriptors, including pinned entries. Failed admission returns a distinct row-cache budget error, separate
from statement and result limits. This budget does not bound every allocation,
checkpoint builder or staging structure. Sustained ingest can exhaust the
fixed guest memory even when the row cache is below its limit.

## Legacy migration

A legacy `control.flatsqldb` needs `store-migrate --to 5` before using the stream
backend. Migration uses bounded registrations by default. Complete visibility
is enabled separately through the node setting after migration and validation;
the migration command does not silently promote layout. Its verification reads
durable records, bytes and provenance independently of SQL windows. Keep the
legacy store backup until activation and verification succeed. The legacy SQL
mirror, residency ledger, eviction and warm-boot reconciliation remain necessary
for legacy stores; this option does not retire them.
