# `@spacedatanetwork/sdn-cluster-scheduler`

Zero-dependency multi-server / multi-process distributed job scheduler and work-stealing worker pool (`CAP-274`, `STK-092`, `DigitalArsenal/spacedatanetwork-stack#745` P08) for Space Data Network.

## Architecture

- **`src/coordinator.mjs` (`ClusterCoordinator`)**:
  - Distributed HTTP master/scheduler exposing:
    - `POST /api/v1/workers/register`
    - `POST /api/v1/workers/:id/heartbeat`
    - `POST /api/v1/workers/:id/deregister`
    - `POST /api/v1/workers/:id/lease`
    - `POST /api/v1/jobs`
    - `GET /api/v1/jobs/:jobId`
    - `GET /api/v1/jobs/:jobId/results`
    - `POST /api/v1/tasks/:taskId/complete`
    - `POST /api/v1/tasks/:taskId/fail`
    - `GET /api/v1/cluster/status`
  - **Deterministic Campaign / Sweep Shard Partitioning**: partitions `N` tasks (`0..N-1`) into deterministic shards with `shardSeed = SHA-256(jobSeed || taskIndex)` and resource constraints (`minCpuCores`, `minMemoryMiB`, `gpu`, `wasmModuleHash`, `requiredTags`, `priority`).
  - **Capability-Aware Scheduling, Priority Preemption & Dynamic Work Stealing**: routes shards strictly to healthy workers meeting resource requirements, dispatches higher-priority tasks ahead of lower-priority backlog, and lets idle fast workers steal queued shards from the tail of slower/busier peers.
  - **Lease Expiration, Heartbeat Failure Detection & Fencing Tokens**: tracks per-worker heartbeats and per-task lease deadlines; automatically revokes leases from crashed/timed-out workers, marks them `OFFLINE`, reschedules orphaned shards onto healthy survivors (`maxRetries`), and rejects stale/zombie commits with `409 STALE_FENCING_TOKEN`.
  - **Order-Preserving Deterministic Aggregation**: reassembles completed task payloads strictly in canonical index order `0..N-1` and computes a canonical SHA-256 campaign digest that is bit-identical across sequential single-node execution and distributed multi-server execution (including mid-run worker crashes).
- **`src/worker-agent.mjs` (`ClusterWorkerAgent`)**:
  - Standalone multi-server worker node agent connecting over HTTP to the coordinator, exposing an optional local health server, advertising CPU/memory/GPU/WASM module capabilities, sending periodic heartbeats, leasing tasks up to `maxConcurrentTasks`, executing deterministic handlers and compiled WebAssembly modules, supporting graceful drain (`SIGTERM`), and posting fenced completion receipts (`attemptToken` + `payloadSha256`).
- **`src/determinism.mjs`**:
  - `deriveDeterministicShardSeed`, `computeCanonicalCampaignDigest`, `assembleCanonicalCampaignBytes`, `computePayloadSha256`, `runLocalSequentialReference`, and a real zero-dependency compiled WebAssembly deterministic sweep transform module (`buildDeterministicSweepWasm`).

## Running Verification

```bash
node --test packages/sdn-cluster-scheduler/test/cluster-scheduler.e2e.test.mjs
```
