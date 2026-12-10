/**
 * Authoritative Multi-Process E2E Verification for @spacedatanetwork/sdn-cluster-scheduler
 * (CAP-274 / STK-092 / DigitalArsenal/spacedatanetwork-stack#745 P08)
 *
 * Spins up real ClusterCoordinator HTTP servers and real OS child worker processes
 * via node:child_process.fork on distinct loopback ports, cleanly terminating only
 * the exact spawned child PIDs in finally blocks (zero stray processes).
 */

import assert from 'node:assert/strict';
import { fork } from 'node:child_process';
import crypto from 'node:crypto';
import path from 'node:path';
import { performance } from 'node:perf_hooks';
import test from 'node:test';
import { fileURLToPath } from 'node:url';

import {
  ClusterCoordinator,
  buildDeterministicSweepWasm,
  computeCanonicalCampaignDigest,
  computePayloadSha256,
  deriveDeterministicShardSeed,
  executeWasmSweepTransform,
  runLocalSequentialReference,
} from '../src/index.mjs';

const HERE = path.dirname(fileURLToPath(import.meta.url));
const WORKER_SCRIPT = path.join(HERE, 'worker-process.mjs');

async function httpJson(url, { method = 'GET', body = undefined } = {}) {
  const res = await fetch(url, {
    method,
    headers: body !== undefined ? { 'content-type': 'application/json' } : undefined,
    body: body !== undefined ? JSON.stringify(body) : undefined,
  });
  const text = await res.text();
  const parsed = text ? JSON.parse(text) : null;
  return { status: res.status, ok: res.ok, body: parsed };
}

/**
 * Spawns a real OS worker child process on a distinct ephemeral loopback port
 * and waits for its IPC 'ready' handshake.
 */
async function spawnWorkerProcess(config, registry) {
  const child = fork(WORKER_SCRIPT, [], {
    env: {
      ...process.env,
      WORKER_CONFIG_JSON: JSON.stringify(config),
    },
    stdio: ['ignore', 'pipe', 'pipe', 'ipc'],
  });

  const stderrChunks = [];
  child.stderr?.on('data', (chunk) => stderrChunks.push(chunk.toString('utf8')));

  const events = [];
  const listeners = new Set();
  child.on('message', (msg) => {
    events.push(msg);
    for (const fn of [...listeners]) fn(msg);
  });

  const handle = {
    workerId: config.workerId,
    pid: child.pid,
    child,
    port: null,
    healthUrl: null,
    capabilities: null,
    events,
    stderr: () => stderrChunks.join(''),
    waitForEvent(predicate, timeoutMs = 15_000) {
      const existing = events.find(predicate);
      if (existing) return Promise.resolve(existing);
      return new Promise((resolve, reject) => {
        const timer = setTimeout(() => {
          listeners.delete(onMsg);
          reject(new Error(`Timed out waiting for IPC event from ${config.workerId} (pid=${child.pid})`));
        }, timeoutMs);
        timer.unref();
        function onMsg(msg) {
          if (predicate(msg)) {
            clearTimeout(timer);
            listeners.delete(onMsg);
            resolve(msg);
          }
        }
        listeners.add(onMsg);
      });
    },
    waitForExit(timeoutMs = 5_000) {
      if (child.exitCode !== null || child.signalCode !== null) {
        return Promise.resolve({ code: child.exitCode, signal: child.signalCode });
      }
      return new Promise((resolve, reject) => {
        const timer = setTimeout(() => {
          reject(new Error(`Timed out waiting for worker ${config.workerId} (pid=${child.pid}) exit`));
        }, timeoutMs);
        timer.unref();
        child.once('exit', (code, signal) => {
          clearTimeout(timer);
          resolve({ code, signal });
        });
      });
    },
  };

  registry.push(handle);

  const ready = await new Promise((resolve, reject) => {
    const timer = setTimeout(() => {
      reject(new Error(`Worker ${config.workerId} failed to become ready. stderr=${stderrChunks.join('')}`));
    }, 15_000);
    timer.unref();

    const onExit = (code, signal) => {
      clearTimeout(timer);
      reject(new Error(`Worker ${config.workerId} exited before ready (code=${code}, signal=${signal}). stderr=${stderrChunks.join('')}`));
    };
    child.once('exit', onExit);

    const onMsg = (msg) => {
      if (msg?.type === 'ready') {
        clearTimeout(timer);
        child.off('exit', onExit);
        listeners.delete(onMsg);
        resolve(msg);
      }
    };
    listeners.add(onMsg);
  });

  handle.port = ready.port;
  handle.healthUrl = ready.healthUrl;
  handle.capabilities = ready.capabilities;
  return handle;
}

/**
 * Cleanly terminates ONLY the exact child PIDs recorded in `registry`.
 * Never kills processes by pattern.
 */
async function terminateSpawnedWorkers(registry) {
  await Promise.all(registry.map(async (handle) => {
    const { child, pid } = handle;
    if (!pid || child.exitCode !== null || child.signalCode !== null) return;
    try {
      process.kill(pid, 'SIGTERM');
    } catch {
      return;
    }
    try {
      await handle.waitForExit(2_500);
    } catch {
      if (child.exitCode === null && child.signalCode === null) {
        try {
          process.kill(pid, 'SIGKILL');
        } catch {
          // Process already exited.
        }
        await handle.waitForExit(2_500).catch(() => {});
      }
    }
  }));
}

function makeSweepPayload(taskIndex, byteLength = 64) {
  const buf = Buffer.allocUnsafe(byteLength);
  for (let i = 0; i < byteLength; i += 1) {
    buf[i] = ((taskIndex * 31) + (i * 17) + 0x5a) & 0xff;
  }
  return buf;
}

function makeBinaryTransformHandler() {
  return ({ payloadBytes, shardSeed, params }) => {
    const rounds = Number.isInteger(params?.hashRounds) && params.hashRounds > 0 ? params.hashRounds : 4;
    let state = crypto.createHash('sha256').update(shardSeed, 'utf8').update(payloadBytes).digest();
    for (let r = 0; r < rounds; r += 1) {
      state = crypto.createHash('sha256').update(state).update(payloadBytes).digest();
    }
    return Buffer.concat([state, payloadBytes]);
  };
}

// ---------------------------------------------------------------------------
// Scenario 1: Multi-Server 120-Task WASM Parameter Sweep & Bit-Identical Determinism
// ---------------------------------------------------------------------------

test('E2E 1: Multi-server 120-task compiled WASM parameter sweep is 100% bit-identical with 3-process speedup', async () => {
  const spawnedWorkers = [];
  const coordinator = new ClusterCoordinator({
    coordinatorId: 'coord-sweep-120',
    host: '127.0.0.1',
    port: 0,
    heartbeatIntervalMs: 120,
    heartbeatTimeoutMs: 1200,
    leaseDurationMs: 4000,
    reaperIntervalMs: 50,
  });

  try {
    const { url: coordinatorUrl } = await coordinator.start();

    const wasmBytes = buildDeterministicSweepWasm();
    assert.equal(WebAssembly.validate(wasmBytes), true, 'Sweep WASM module must pass WebAssembly.validate');
    const wasmModuleHash = computePayloadSha256(wasmBytes);
    const compiledWasm = await WebAssembly.compile(wasmBytes);

    // Spawn 3 real OS child worker processes on 3 distinct loopback ports.
    const workers = await Promise.all([
      spawnWorkerProcess({
        coordinatorUrl,
        workerId: 'node-alpha',
        capabilities: { cpuCores: 2, memoryMiB: 4096, gpu: false, maxConcurrentTasks: 2, tags: ['compute'] },
        heartbeatIntervalMs: 120,
        pollIntervalMs: 10,
      }, spawnedWorkers),
      spawnWorkerProcess({
        coordinatorUrl,
        workerId: 'node-beta',
        capabilities: { cpuCores: 2, memoryMiB: 4096, gpu: false, maxConcurrentTasks: 2, tags: ['compute'] },
        heartbeatIntervalMs: 120,
        pollIntervalMs: 10,
      }, spawnedWorkers),
      spawnWorkerProcess({
        coordinatorUrl,
        workerId: 'node-gamma',
        capabilities: { cpuCores: 2, memoryMiB: 4096, gpu: false, maxConcurrentTasks: 2, tags: ['compute'] },
        heartbeatIntervalMs: 120,
        pollIntervalMs: 10,
      }, spawnedWorkers),
    ]);

    const distinctPorts = new Set(workers.map((w) => w.port));
    const distinctPids = new Set(workers.map((w) => w.pid));
    assert.equal(distinctPorts.size, 3, 'All 3 workers must listen on distinct loopback ports');
    assert.equal(distinctPids.size, 3, 'All 3 workers must run in distinct OS processes');
    assert.equal(distinctPids.has(process.pid), false, 'Workers must be child processes, not coordinator PID');

    // Verify each worker process serves live /health on its distinct loopback port.
    for (const w of workers) {
      const h = await httpJson(`${w.healthUrl}/health`);
      assert.equal(h.status, 200);
      assert.equal(h.body.workerId, w.workerId);
      assert.equal(h.body.pid, w.pid);
      assert.equal(h.body.port, w.port);
      assert.ok(h.body.capabilities.wasmModuleHashes.includes(wasmModuleHash));
    }

    const jobSeed = 'cap-274-wasm-sweep-seed-2026';
    const taskCount = 120;
    // CPU-bound WASM mixing rounds: enough real compute per shard so 3 OS processes show clear speedup.
    const wasmRounds = 1_200_000;

    const tasks = Array.from({ length: taskCount }, (_, taskIndex) => ({
      taskIndex,
      handlerName: 'wasm-sweep',
      payloadBase64: makeSweepPayload(taskIndex, 96).toString('base64'),
      params: { rounds: wasmRounds },
      requirements: {
        minCpuCores: 1,
        minMemoryMiB: 256,
        wasmModuleHash,
        priority: 50,
      },
    }));

    // 1. Run authoritative single-process sequential reference using the exact same compiled WASM module.
    const seqRef = await runLocalSequentialReference({
      jobSeed,
      tasks,
      async handler({ payloadBytes, shardSeed, params }) {
        const instance = await WebAssembly.instantiate(compiledWasm);
        return executeWasmSweepTransform(instance, {
          payloadBytes,
          shardSeed,
          rounds: params.rounds,
        });
      },
    });

    // 2. Submit the exact same 120-task sweep over HTTP to the live 3-worker cluster.
    const distStartMs = performance.now();
    const submitRes = await httpJson(`${coordinatorUrl}/api/v1/jobs`, {
      method: 'POST',
      body: {
        jobId: 'sweep-120-wasm',
        name: '120-task deterministic WASM sweep',
        jobSeed,
        shardSize: 4,
        tasks,
      },
    });
    assert.equal(submitRes.status, 201);
    assert.equal(submitRes.body.taskCount, taskCount);

    const completedJob = await coordinator.waitForJob('sweep-120-wasm', { timeoutMs: 25_000 });
    const distDurationMs = performance.now() - distStartMs;
    assert.equal(completedJob.status, 'COMPLETED');
    assert.equal(completedJob.completedCount, taskCount);

    const resultsRes = await httpJson(`${coordinatorUrl}/api/v1/jobs/sweep-120-wasm/results`);
    assert.equal(resultsRes.status, 200);
    const distResults = resultsRes.body;

    // 3. Assert 100% bit-identical output bytes, canonical 0..119 ordering, and SHA-256 campaign digest.
    assert.equal(distResults.results.length, taskCount);
    for (let i = 0; i < taskCount; i += 1) {
      const distTask = distResults.results[i];
      const seqTask = seqRef.results[i];
      assert.equal(distTask.taskIndex, i, `Result ${i} must be in canonical index order`);
      assert.equal(distTask.shardSeed, deriveDeterministicShardSeed(jobSeed, i));
      assert.equal(distTask.shardSeed, seqTask.shardSeed);
      assert.equal(distTask.payloadSha256, seqTask.payloadSha256, `Task ${i} SHA-256 mismatch`);
      assert.equal(distTask.outputBase64, seqTask.outputBase64, `Task ${i} output bytes mismatch`);
    }

    const distAggregatedBytes = Buffer.from(distResults.aggregatedBase64, 'base64');
    assert.equal(
      Buffer.compare(distAggregatedBytes, seqRef.aggregatedBytes),
      0,
      'Aggregated campaign bytes must be 100% bit-identical to sequential reference',
    );
    assert.equal(
      distResults.campaignDigest,
      seqRef.campaignDigest,
      'Canonical SHA-256 campaign digest must be 100% bit-identical to sequential reference',
    );
    assert.equal(
      computeCanonicalCampaignDigest(distResults.results),
      seqRef.campaignDigest,
    );

    // 4. Assert work was genuinely distributed across ALL 3 distinct OS worker PIDs and achieved parallel speedup.
    const workerPids = new Set(distResults.results.map((r) => r.workerPid));
    assert.equal(workerPids.size, 3, `Expected work across all 3 worker PIDs, got ${[...workerPids].join(', ')}`);
    for (const w of workers) {
      assert.equal(workerPids.has(w.pid), true, `Expected worker ${w.workerId} (pid=${w.pid}) to complete tasks`);
    }

    const speedup = seqRef.durationMs / distDurationMs;
    assert.ok(
      speedup > 1.25,
      `Expected parallel 3-process speedup > 1.25x (sequential=${seqRef.durationMs.toFixed(1)}ms, cluster=${distDurationMs.toFixed(1)}ms, speedup=${speedup.toFixed(2)}x)`,
    );

    const statusRes = await httpJson(`${coordinatorUrl}/api/v1/cluster/status`);
    assert.equal(statusRes.status, 200);
    assert.equal(statusRes.body.metrics.totalTasksCompleted, taskCount);

    console.log(
      `[E2E 1 PASS] 120-task WASM sweep: seq=${seqRef.durationMs.toFixed(1)}ms, cluster=${distDurationMs.toFixed(1)}ms, speedup=${speedup.toFixed(2)}x, pids=${workerPids.size}, digest=${distResults.campaignDigest.slice(0, 16)}...`,
    );
  } finally {
    await terminateSpawnedWorkers(spawnedWorkers);
    await coordinator.stop();
  }
});

// ---------------------------------------------------------------------------
// Scenario 2: Mid-Run Worker Crash (SIGKILL) & Automatic Lease Failover + Zombie Fencing
// ---------------------------------------------------------------------------

test('E2E 2: Mid-run SIGKILL worker crash fails over 90/90 tasks bit-identically and fences stale attemptToken (409 STALE_FENCING_TOKEN)', async () => {
  const spawnedWorkers = [];
  const coordinator = new ClusterCoordinator({
    coordinatorId: 'coord-failover-90',
    host: '127.0.0.1',
    port: 0,
    heartbeatIntervalMs: 80,
    heartbeatTimeoutMs: 300,
    leaseDurationMs: 600,
    reaperIntervalMs: 40,
    defaultMaxRetries: 3,
  });

  try {
    const { url: coordinatorUrl } = await coordinator.start();

    const workers = await Promise.all([
      spawnWorkerProcess({
        coordinatorUrl,
        workerId: 'failover-worker-1',
        capabilities: { cpuCores: 2, memoryMiB: 2048, maxConcurrentTasks: 3 },
        heartbeatIntervalMs: 80,
        pollIntervalMs: 15,
      }, spawnedWorkers),
      spawnWorkerProcess({
        coordinatorUrl,
        workerId: 'failover-worker-2',
        capabilities: { cpuCores: 2, memoryMiB: 2048, maxConcurrentTasks: 3 },
        heartbeatIntervalMs: 80,
        pollIntervalMs: 15,
      }, spawnedWorkers),
      spawnWorkerProcess({
        coordinatorUrl,
        workerId: 'failover-worker-3',
        capabilities: { cpuCores: 2, memoryMiB: 2048, maxConcurrentTasks: 3 },
        heartbeatIntervalMs: 80,
        pollIntervalMs: 15,
      }, spawnedWorkers),
    ]);

    const worker2 = workers[1];
    const jobSeed = 'cap-274-failover-90-seed';
    const taskCount = 90;

    const tasks = Array.from({ length: taskCount }, (_, taskIndex) => ({
      taskIndex,
      handlerName: 'binary-transform',
      payloadBase64: makeSweepPayload(taskIndex + 500, 48).toString('base64'),
      params: {
        hashRounds: 8,
        // 70ms per task guarantees multiple tasks are actively in-flight on worker-2 when SIGKILL strikes.
        delayMs: 70,
        // Exercise POST /api/v1/tasks/:taskId/fail transient retry path on taskIndex 0 as well.
        failFirstAttempt: taskIndex === 0,
      },
      requirements: { minCpuCores: 1, minMemoryMiB: 128, priority: 50 },
    }));

    // 1. Sequential reference (no artificial delay needed for deterministic output comparison).
    const seqRef = await runLocalSequentialReference({
      jobSeed,
      tasks,
      handler: makeBinaryTransformHandler(),
    });

    // 2. Submit 90-task job to the 3-worker cluster.
    const submitRes = await httpJson(`${coordinatorUrl}/api/v1/jobs`, {
      method: 'POST',
      body: {
        jobId: 'failover-90',
        name: '90-task mid-flight SIGKILL failover test',
        jobSeed,
        shardSize: 1,
        maxRetries: 3,
        tasks,
      },
    });
    assert.equal(submitRes.status, 201);

    // 3. Wait deterministically for worker-2 to hold active leased task(s), capture its attemptToken,
    //    then abruptly SIGKILL worker-2 by its exact child PID!
    const leasedOnWorker2 = await worker2.waitForEvent(
      (msg) => msg?.type === 'task_leased' && msg.jobId === 'failover-90',
      10_000,
    );
    assert.equal(leasedOnWorker2.workerId, 'failover-worker-2');
    assert.equal(leasedOnWorker2.pid, worker2.pid);
    assert.ok(leasedOnWorker2.attemptToken, 'Must capture real fencing attemptToken before crash');

    // Kill ONLY the exact child PID of worker #2 with SIGKILL.
    process.kill(worker2.pid, 'SIGKILL');
    const exitInfo = await worker2.waitForExit(5_000);
    assert.equal(exitInfo.signal, 'SIGKILL', 'Worker #2 must terminate via SIGKILL');

    // 4. Wait for automatic heartbeat/lease failover and 90/90 completion by surviving workers #1 and #3.
    const jobDone = await coordinator.waitForJob('failover-90', { timeoutMs: 20_000 });
    assert.equal(jobDone.status, 'COMPLETED');
    assert.equal(jobDone.completedCount, taskCount);
    assert.ok(jobDone.retriedCount >= 1, `Expected orphaned tasks to be retried (got ${jobDone.retriedCount})`);

    const statusRes = await httpJson(`${coordinatorUrl}/api/v1/cluster/status`);
    assert.equal(statusRes.status, 200);
    const worker2Status = statusRes.body.workers.find((w) => w.workerId === 'failover-worker-2');
    assert.equal(worker2Status.status, 'OFFLINE', 'Crashed worker #2 must be marked OFFLINE');
    assert.ok(statusRes.body.metrics.totalWorkerTimeouts >= 1, 'Heartbeat timeout metric must increment');
    assert.ok(statusRes.body.metrics.totalLeaseExpirations >= 1, 'Lease expiration metric must increment');

    const resultsRes = await httpJson(`${coordinatorUrl}/api/v1/jobs/failover-90/results`);
    assert.equal(resultsRes.status, 200);
    const distResults = resultsRes.body;

    // Verify captured task from killed worker-2 was re-attempted and completed by a surviving worker.
    const recoveredTask = distResults.results.find((r) => r.taskId === leasedOnWorker2.taskId);
    assert.ok(recoveredTask, 'Captured orphaned task must be present in final results');
    assert.ok(recoveredTask.attempt >= 2, `Orphaned task must have attempt >= 2 after failover (got ${recoveredTask.attempt})`);
    assert.notEqual(recoveredTask.workerPid, worker2.pid, 'Orphaned task must finish on a surviving worker PID');

    // Verify 100% bit-identical output bytes and SHA-256 campaign digest vs sequential reference!
    assert.equal(
      Buffer.compare(Buffer.from(distResults.aggregatedBase64, 'base64'), seqRef.aggregatedBytes),
      0,
      'Failover campaign bytes must be 100% bit-identical to sequential reference',
    );
    assert.equal(
      distResults.campaignDigest,
      seqRef.campaignDigest,
      'Failover SHA-256 campaign digest must match sequential reference bit-for-bit',
    );

    // 5. Simulate a late zombie commit AND zombie fail report using worker-2's stale attemptToken!
    const forgedOutput = Buffer.from('ZOMBIE-FORGED-PAYLOAD', 'utf8');
    const zombieRes = await httpJson(
      `${coordinatorUrl}/api/v1/tasks/${encodeURIComponent(leasedOnWorker2.taskId)}/complete`,
      {
        method: 'POST',
        body: {
          workerId: 'failover-worker-2',
          workerPid: worker2.pid,
          attemptToken: leasedOnWorker2.attemptToken,
          outputBase64: forgedOutput.toString('base64'),
          payloadSha256: computePayloadSha256(forgedOutput),
        },
      },
    );
    assert.equal(zombieRes.status, 409, 'Late stale attemptToken commit must return HTTP 409');
    assert.equal(zombieRes.body.error, 'STALE_FENCING_TOKEN');

    const zombieFailRes = await httpJson(
      `${coordinatorUrl}/api/v1/tasks/${encodeURIComponent(leasedOnWorker2.taskId)}/fail`,
      {
        method: 'POST',
        body: {
          workerId: 'failover-worker-2',
          attemptToken: leasedOnWorker2.attemptToken,
          error: 'STALE_ZOMBIE_ERROR',
          retryable: false,
        },
      },
    );
    assert.equal(zombieFailRes.status, 409, 'Late stale attemptToken fail must return HTTP 409');
    assert.equal(zombieFailRes.body.error, 'STALE_FENCING_TOKEN');

    // Verify taskIndex 0 recovered cleanly from its simulated attempt-1 failure via /fail retry path.
    assert.ok(distResults.results[0].attempt >= 2, 'Task 0 must have retried after transient /fail');

    // Verify zombie rejection did NOT corrupt stored results or campaign digest!
    const postZombieResults = await httpJson(`${coordinatorUrl}/api/v1/jobs/failover-90/results`);
    assert.equal(postZombieResults.status, 200);
    assert.equal(postZombieResults.body.campaignDigest, seqRef.campaignDigest);
    assert.ok(postZombieResults.body.staleCommitRejections >= 2);

    console.log(
      `[E2E 2 PASS] 90/90 failover after SIGKILL(pid=${worker2.pid}): retried=${jobDone.retriedCount}, zombieStatus=409 STALE_FENCING_TOKEN, digest=${distResults.campaignDigest.slice(0, 16)}...`,
    );
  } finally {
    await terminateSpawnedWorkers(spawnedWorkers);
    await coordinator.stop();
  }
});

// ---------------------------------------------------------------------------
// Scenario 3: Heterogeneous Capability Routing, Priority Preemption,
//             Dynamic Work Stealing & Graceful Drain (SIGTERM)
// ---------------------------------------------------------------------------

test('E2E 3: Heterogeneous capability routing (minMemoryMiB), priority preemption, dynamic work stealing & graceful SIGTERM drain', async () => {
  const spawnedWorkers = [];
  const coordinator = new ClusterCoordinator({
    coordinatorId: 'coord-heterogeneous',
    host: '127.0.0.1',
    port: 0,
    heartbeatIntervalMs: 100,
    heartbeatTimeoutMs: 1200,
    leaseDurationMs: 4000,
    reaperIntervalMs: 50,
  });

  try {
    const { url: coordinatorUrl } = await coordinator.start();

    // Part A: Heterogeneous capability routing + Priority preemption
    const [highMemWorker, standardWorker] = await Promise.all([
      spawnWorkerProcess({
        coordinatorUrl,
        workerId: 'worker-high-mem',
        capabilities: {
          cpuCores: 8,
          memoryMiB: 16384,
          gpu: true,
          maxConcurrentTasks: 2,
          tags: ['high-mem', 'gpu'],
        },
        heartbeatIntervalMs: 100,
        pollIntervalMs: 10,
      }, spawnedWorkers),
      spawnWorkerProcess({
        coordinatorUrl,
        workerId: 'worker-standard',
        capabilities: {
          cpuCores: 2,
          memoryMiB: 2048,
          gpu: false,
          maxConcurrentTasks: 2,
          tags: ['standard'],
        },
        heartbeatIntervalMs: 100,
        pollIntervalMs: 10,
      }, spawnedWorkers),
    ]);

    // Submit mixed backlog: 10 high-mem tasks (minMemoryMiB: 8192) + 16 low-priority tasks (priority: 10).
    const mixedTasks = [];
    for (let i = 0; i < 10; i += 1) {
      mixedTasks.push({
        taskIndex: mixedTasks.length,
        handlerName: 'binary-transform',
        payloadBase64: makeSweepPayload(1000 + i, 32).toString('base64'),
        params: { hashRounds: 4, delayMs: 55, kind: 'high-mem' },
        requirements: { minMemoryMiB: 8192, minCpuCores: 2, priority: 40 },
      });
    }
    for (let i = 0; i < 16; i += 1) {
      mixedTasks.push({
        taskIndex: mixedTasks.length,
        handlerName: 'binary-transform',
        payloadBase64: makeSweepPayload(2000 + i, 32).toString('base64'),
        params: { hashRounds: 4, delayMs: 60, kind: 'low-priority' },
        requirements: { minMemoryMiB: 512, minCpuCores: 1, priority: 10 },
      });
    }

    const backlogRes = await httpJson(`${coordinatorUrl}/api/v1/jobs`, {
      method: 'POST',
      body: {
        jobId: 'hetero-backlog',
        name: 'Heterogeneous + low-priority backlog',
        jobSeed: 'cap-274-hetero-seed',
        tasks: mixedTasks,
      },
    });
    assert.equal(backlogRes.status, 201);

    // Wait until both workers have started leasing initial work from the backlog.
    await Promise.all([
      highMemWorker.waitForEvent((m) => m?.type === 'task_leased' && m.jobId === 'hetero-backlog'),
      standardWorker.waitForEvent((m) => m?.type === 'task_leased' && m.jobId === 'hetero-backlog'),
    ]);

    // Now inject 8 HIGH-PRIORITY tasks (priority: 100) while low-priority tasks are still queued!
    const urgentTasks = Array.from({ length: 8 }, (_, idx) => ({
      taskIndex: idx,
      handlerName: 'binary-transform',
      payloadBase64: makeSweepPayload(3000 + idx, 32).toString('base64'),
      params: { hashRounds: 4, delayMs: 25, kind: 'urgent' },
      requirements: { minMemoryMiB: 512, minCpuCores: 1, priority: 100 },
    }));

    const urgentRes = await httpJson(`${coordinatorUrl}/api/v1/jobs`, {
      method: 'POST',
      body: {
        jobId: 'urgent-preempt',
        name: 'High-priority preemption job',
        jobSeed: 'cap-274-urgent-seed',
        tasks: urgentTasks,
      },
    });
    assert.equal(urgentRes.status, 201);

    const [backlogDone, urgentDone] = await Promise.all([
      coordinator.waitForJob('hetero-backlog', { timeoutMs: 20_000 }),
      coordinator.waitForJob('urgent-preempt', { timeoutMs: 20_000 }),
    ]);
    assert.equal(backlogDone.status, 'COMPLETED');
    assert.equal(urgentDone.status, 'COMPLETED');

    const backlogDetail = (await httpJson(`${coordinatorUrl}/api/v1/jobs/hetero-backlog?includeTasks=true`)).body;
    const urgentDetail = (await httpJson(`${coordinatorUrl}/api/v1/jobs/urgent-preempt?includeTasks=true`)).body;

    // 1. Assert 100% of high-mem tasks (indices 0..9) ran EXCLUSIVELY on worker-high-mem!
    const highMemTasks = backlogDetail.tasks.slice(0, 10);
    assert.equal(highMemTasks.length, 10);
    for (const t of highMemTasks) {
      assert.equal(
        t.completedWorkerId,
        'worker-high-mem',
        `High-mem task ${t.taskId} must run exclusively on worker-high-mem, ran on ${t.completedWorkerId}`,
      );
      assert.equal(t.completedWorkerPid, highMemWorker.pid);
    }

    // 2. Assert high-priority tasks preempted the remaining low-priority backlog!
    const urgentSeqs = urgentDetail.tasks.map((t) => t.dispatchSeq).sort((a, b) => a - b);
    const lowPrioSeqs = backlogDetail.tasks.slice(10).map((t) => t.dispatchSeq).sort((a, b) => a - b);
    const minUrgentSeq = urgentSeqs[0];
    const maxUrgentSeq = urgentSeqs[urgentSeqs.length - 1];
    // Any low-priority task dispatched strictly AFTER urgent job started dispatching must wait until urgent tasks finish!
    const lowPrioAfterUrgentStarted = lowPrioSeqs.filter((seq) => seq > minUrgentSeq);
    assert.ok(
      lowPrioAfterUrgentStarted.length >= 6,
      `Expected >= 6 low-priority tasks still queued when urgent tasks arrived (got ${lowPrioAfterUrgentStarted.length})`,
    );
    for (const seq of lowPrioAfterUrgentStarted) {
      assert.ok(
        seq > maxUrgentSeq,
        `Priority inversion detected: low-priority task dispatched at seq=${seq} before final urgent task seq=${maxUrgentSeq}`,
      );
    }

    // Part B: Dynamic Work Stealing (fast worker steals queued shards from slow worker)
    // Gracefully drain Part A workers first via SIGTERM (also verifying graceful drain!).
    process.kill(highMemWorker.pid, 'SIGTERM');
    process.kill(standardWorker.pid, 'SIGTERM');
    const [hmExit, stdExit] = await Promise.all([
      highMemWorker.waitForExit(5_000),
      standardWorker.waitForExit(5_000),
    ]);
    assert.equal(hmExit.code, 0, 'Graceful SIGTERM drain must exit with code 0');
    assert.equal(stdExit.code, 0, 'Graceful SIGTERM drain must exit with code 0');

    // Spawn 1 fast worker (0ms delay, concurrency 2) + 1 slow worker (140ms delay, concurrency 1).
    await Promise.all([
      spawnWorkerProcess({
        coordinatorUrl,
        workerId: 'worker-fast',
        capabilities: { cpuCores: 4, memoryMiB: 4096, maxConcurrentTasks: 2, tags: ['steal-test'] },
        heartbeatIntervalMs: 100,
        pollIntervalMs: 10,
        taskDelayMs: 0,
      }, spawnedWorkers),
      spawnWorkerProcess({
        coordinatorUrl,
        workerId: 'worker-slow',
        capabilities: { cpuCores: 2, memoryMiB: 4096, maxConcurrentTasks: 1, tags: ['steal-test'] },
        heartbeatIntervalMs: 100,
        pollIntervalMs: 10,
        taskDelayMs: 140,
      }, spawnedWorkers),
    ]);

    const stealTasks = Array.from({ length: 24 }, (_, idx) => ({
      taskIndex: idx,
      handlerName: 'binary-transform',
      payloadBase64: makeSweepPayload(4000 + idx, 32).toString('base64'),
      params: { hashRounds: 4 },
      requirements: { requiredTags: ['steal-test'], priority: 50 },
    }));

    const stealRef = await runLocalSequentialReference({
      jobSeed: 'cap-274-work-steal-seed',
      tasks: stealTasks,
      handler: makeBinaryTransformHandler(),
    });

    const stealSubmit = await httpJson(`${coordinatorUrl}/api/v1/jobs`, {
      method: 'POST',
      body: {
        jobId: 'work-steal-24',
        name: 'Dynamic work stealing test',
        jobSeed: 'cap-274-work-steal-seed',
        shardSize: 1,
        tasks: stealTasks,
      },
    });
    assert.equal(stealSubmit.status, 201);

    const stealDone = await coordinator.waitForJob('work-steal-24', { timeoutMs: 20_000 });
    assert.equal(stealDone.status, 'COMPLETED');

    const stealResults = (await httpJson(`${coordinatorUrl}/api/v1/jobs/work-steal-24/results`)).body;
    assert.equal(stealResults.campaignDigest, stealRef.campaignDigest, 'Work-stolen campaign must remain bit-identical');

    const stolenByFast = stealResults.results.filter(
      (r) => r.workerId === 'worker-fast' && r.stolenFromWorkerId === 'worker-slow',
    );
    assert.ok(
      stolenByFast.length >= 4,
      `Expected fast worker to steal >= 4 queued tasks from slow worker, stole ${stolenByFast.length}`,
    );

    const finalClusterStatus = (await httpJson(`${coordinatorUrl}/api/v1/cluster/status`)).body;
    assert.ok(finalClusterStatus.metrics.totalWorkSteals >= stolenByFast.length);

    console.log(
      `[E2E 3 PASS] high-mem routing 10/10 exclusive, urgent preemption (maxUrgentSeq=${maxUrgentSeq} < nextLowSeq=${lowPrioAfterUrgentStarted[0]}), dynamic steals=${stolenByFast.length}, SIGTERM drain=0`,
    );
  } finally {
    await terminateSpawnedWorkers(spawnedWorkers);
    await coordinator.stop();
  }
});
