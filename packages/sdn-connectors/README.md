# `@sdn/connectors`

Space Data Network live-feed and interoperability connectors closing Parity Build-Out Package **P22** (`DigitalArsenal/spacedatanetwork-stack#759`), alongside `@sdn/xtce` (Yamcs XTCE gateway):

- **`CAP-325` (`src/ground-telemetry-intake.mjs`)** — Station-side intake agent mapping modem & antenna measurements (`Es/N0`, `Eb/N0`, carrier lock, AGC, noise floor, antenna az/el pointing errors), pass execution logs, and CCSDS 132.0-B-2 transfer frames into binary size-prefixed SDS FlatBuffers (`$LKS`, `$RFO`, `$TMF`) and publishing to an SDN node (`/api/v1/pubsub/publish` / `/api/v1/publish`) with idempotent sequence keys, local buffering, and retry recovery.
- **`CAP-326` (`src/mission-control.mjs`)** — Mission-control connectors for **NASA Open MCT** (`dictionary.json`, `GET /history/:pointId`, live RFC 6455 WebSocket + SSE), **OpenC3 COSMOS 5.x** (JSON-RPC 2.0 `cmd` / `tlm` / `get_tlm_packet` with idempotent receipt ledger), and **Anduril Lattice** (Entity Manager `PUT /api/v1/entities/:entityId` with WGS-84 kinematics, `milView`, `ontology`, `provenance`, expiry validation, and tasking status updates).
- **`CAP-327` (`src/result-delivery.mjs`)** — Per-run delivery fan-out to **S3-compatible object storage** (real AWS Signature Version 4 HMAC-SHA256 `PUT`), **Prometheus Pushgateway** (exposition text `0.0.4`), **OTLP/HTTP** (`POST /v1/metrics`), and **HMAC-SHA256 signed webhooks** (`X-SDN-Signature-256: sha256=...`, deterministic `5xx` retry, and delivery receipt ledger).
- **`CAP-289` (`src/sql-odbc-bridge.mjs`)** — Standard ODBC DSN connection-string parser and strictly parameterized SQL query/ingest/export engine backed by Node's built-in `node:sqlite` (`DatabaseSync`), with bidirectional canonical SDS table mapping (`$OMM`, `$SIT`, `$TRK`, `$LKS`).
- **`CAP-291` (`src/external-library-publisher.mjs`)** — Customer-authorized UDL (Unified Data Library) REST publisher (`/udl/elset`, `/udl/statevector`, `/udl/eoobservation`, `/udl/rfobservation`, `/udl/conjunction`) with explicit caller authorization gating, `dryRun` zero-network preview, mandatory UDL marking/schema validation, and hash-chained deterministic audit receipts.

## Running the E2E Suite

```bash
node --test packages/sdn-connectors/test/sdn-connectors.e2e.test.mjs
```
