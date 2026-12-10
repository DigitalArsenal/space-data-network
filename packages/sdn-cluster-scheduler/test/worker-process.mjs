/**
 * Standalone OS child-process worker entrypoint forked by cluster-scheduler.e2e.test.mjs.
 * Runs a real ClusterWorkerAgent in its own OS process with a distinct loopback health port
 * and compiled WebAssembly transform kernel.
 */

import crypto from 'node:crypto';
import { setTimeout as delay } from 'node:timers/promises';
import {
  ClusterWorkerAgent,
  buildDeterministicSweepWasm,
  executeWasmSweepTransform,
} from '../src/index.mjs';

const config = JSON.parse(process.env.WORKER_CONFIG_JSON || '{}');
const workerExtraDelayMs = Number(config.taskDelayMs || 0);

function deterministicBinaryTransform({ payloadBytes, shardSeed, params }) {
  const rounds = Number.isInteger(params?.hashRounds) && params.hashRounds > 0 ? params.hashRounds : 4;
  let state = crypto.createHash('sha256').update(shardSeed, 'utf8').update(payloadBytes).digest();
  for (let r = 0; r < rounds; r += 1) {
    state = crypto.createHash('sha256').update(state).update(payloadBytes).digest();
  }
  return Buffer.concat([state, payloadBytes]);
}

const worker = new ClusterWorkerAgent({
  coordinatorUrl: config.coordinatorUrl,
  workerId: config.workerId,
  host: config.host || '127.0.0.1',
  port: config.port ?? 0,
  startHealthServer: true,
  capabilities: config.capabilities || {},
  heartbeatIntervalMs: config.heartbeatIntervalMs ?? 100,
  pollIntervalMs: config.pollIntervalMs ?? 15,
  installSignalHandlers: false,
  hooks: {
    onTaskLeased(task) {
      if (process.connected) {
        process.send({
          type: 'task_leased',
          workerId: worker.workerId,
          pid: process.pid,
          taskId: task.taskId,
          jobId: task.jobId,
          taskIndex: task.taskIndex,
          attempt: task.attempt,
          attemptToken: task.attemptToken,
          priority: task.requirements?.priority ?? 50,
          dispatchSeq: task.dispatchSeq,
          stolenFromWorkerId: task.stolenFromWorkerId,
        });
      }
    },
    onTaskCompleted(task, info) {
      if (process.connected) {
        process.send({
          type: 'task_completed',
          workerId: worker.workerId,
          pid: process.pid,
          taskId: task.taskId,
          jobId: task.jobId,
          taskIndex: task.taskIndex,
          payloadSha256: info.payloadSha256,
        });
      }
    },
  },
});

if (config.registerSweepWasm !== false) {
  const wasmBytes = buildDeterministicSweepWasm();
  await worker.registerWasmModule(wasmBytes, {
    handlerName: 'wasm-sweep',
    async invoke(instance, ctx) {
      const waitMs = Number(ctx.params?.delayMs || 0) + workerExtraDelayMs;
      if (waitMs > 0) {
        await delay(waitMs);
      }
      return executeWasmSweepTransform(instance, {
        payloadBytes: ctx.payloadBytes,
        shardSeed: ctx.shardSeed,
        rounds: ctx.params?.rounds ?? 20_000,
      });
    },
  });
}

worker.registerHandler('binary-transform', async (ctx) => {
  const waitMs = Number(ctx.params?.delayMs || 0) + workerExtraDelayMs;
  if (waitMs > 0) {
    await delay(waitMs);
  }
  if (ctx.params?.failFirstAttempt === true && ctx.attempt === 1) {
    const err = new Error(`Simulated transient failure on attempt 1 for ${ctx.taskId}`);
    err.retryable = true;
    throw err;
  }
  return deterministicBinaryTransform(ctx);
});

let shuttingDown = false;
async function gracefulExit() {
  if (shuttingDown) return;
  shuttingDown = true;
  try {
    await worker.drain({ timeoutMs: 3000 });
  } finally {
    if (process.connected) {
      process.disconnect();
    }
    process.exit(0);
  }
}

process.once('SIGTERM', gracefulExit);
process.once('SIGINT', gracefulExit);

const info = await worker.start();
if (process.connected) {
  process.send({
    type: 'ready',
    workerId: info.workerId,
    pid: info.pid,
    host: info.host,
    port: info.port,
    healthUrl: info.healthUrl,
    capabilities: worker.capabilities,
  });
}
