/**
 * CAP-274 (STK-092): ClusterWorkerAgent — Standalone Multi-Server Worker Node Process
 *
 * Pure Node ESM, zero external runtime dependencies, zero JS orbital physics.
 * Connects over HTTP to a ClusterCoordinator, advertises node capabilities
 * (CPU/memory/GPU/WASM modules/tags), sends periodic heartbeats, leases tasks up
 * to maxConcurrentTasks, executes deterministic JS or compiled WebAssembly handlers,
 * supports graceful drain (SIGTERM), and commits fenced completion receipts.
 */

import crypto from 'node:crypto';
import http from 'node:http';
import os from 'node:os';
import { performance } from 'node:perf_hooks';
import {
  ClusterSchedulerError,
  computePayloadSha256,
  executeWasmSweepTransform,
  toBuffer,
} from './determinism.mjs';

export class ClusterWorkerAgent {
  constructor({
    coordinatorUrl,
    workerId = `worker-${process.pid}-${crypto.randomBytes(4).toString('hex')}`,
    host = '127.0.0.1',
    port = 0,
    startHealthServer = true,
    capabilities = {},
    heartbeatIntervalMs = null,
    pollIntervalMs = 20,
    autoReregister = false,
    installSignalHandlers = false,
    handlers = {},
    hooks = {},
  } = {}) {
    if (!coordinatorUrl || typeof coordinatorUrl !== 'string') {
      throw new ClusterSchedulerError('MISSING_COORDINATOR_URL', 'coordinatorUrl is required');
    }

    this.coordinatorUrl = coordinatorUrl.replace(/\/+$/, '');
    this.workerId = workerId;
    this.host = host;
    this.requestedPort = port;
    this.port = null;
    this.healthUrl = null;
    this.startHealthServer = startHealthServer;

    const detectedCores = typeof os.availableParallelism === 'function'
      ? os.availableParallelism()
      : Math.max(1, os.cpus().length);
    const detectedMemoryMiB = Math.floor(os.totalmem() / (1024 * 1024));

    const cpuCores = Number.isFinite(capabilities.cpuCores) && capabilities.cpuCores > 0
      ? capabilities.cpuCores
      : detectedCores;
    const memoryMiB = Number.isFinite(capabilities.memoryMiB) && capabilities.memoryMiB >= 0
      ? capabilities.memoryMiB
      : detectedMemoryMiB;
    const maxConcurrentTasks = Number.isInteger(capabilities.maxConcurrentTasks) && capabilities.maxConcurrentTasks >= 1
      ? capabilities.maxConcurrentTasks
      : Math.max(1, Math.min(4, cpuCores));

    this.capabilities = {
      cpuCores,
      memoryMiB,
      gpu: Boolean(capabilities.gpu),
      wasmModuleHashes: Array.isArray(capabilities.wasmModuleHashes)
        ? [...new Set(capabilities.wasmModuleHashes.map(String))]
        : [],
      tags: Array.isArray(capabilities.tags)
        ? [...new Set(capabilities.tags.map(String))]
        : [],
      maxConcurrentTasks,
    };

    this.requestedHeartbeatIntervalMs = heartbeatIntervalMs;
    this.heartbeatIntervalMs = heartbeatIntervalMs ?? 500;
    this.pollIntervalMs = pollIntervalMs;
    this.autoReregister = autoReregister;
    this.installSignalHandlers = installSignalHandlers;
    this.hooks = hooks || {};

    /** @type {Map<string, Function>} */
    this.handlers = new Map();
    for (const [name, fn] of Object.entries(handlers)) {
      if (typeof fn === 'function') this.handlers.set(name, fn);
    }

    /** @type {Map<string, { wasmModuleHash: string, module: WebAssembly.Module, invoke: Function | null }>} */
    this.wasmModules = new Map();

    /** @type {Map<string, { task: any, startedAtMs: number }>} */
    this.inFlight = new Map();

    this.running = false;
    this.draining = false;
    this.status = 'INIT';
    this.completedCount = 0;
    this.failedCount = 0;
    this.staleRejections = 0;

    this.healthServer = null;
    this.heartbeatTimer = null;
    this.pollTimer = null;
    this.abortController = null;

    this.#leaseInProgress = false;
    this.#drainPromise = null;
    this.#drainResolvers = [];
    this.#sigtermHandler = null;
    this.#sigintHandler = null;
  }

  #leaseInProgress;
  #drainPromise;
  #drainResolvers;
  #sigtermHandler;
  #sigintHandler;

  registerHandler(name, fn) {
    if (typeof name !== 'string' || !name.trim()) {
      throw new ClusterSchedulerError('INVALID_HANDLER_NAME', 'Handler name must be a non-empty string');
    }
    if (typeof fn !== 'function') {
      throw new ClusterSchedulerError('INVALID_HANDLER', `Handler "${name}" must be a function`);
    }
    this.handlers.set(name, fn);
    return this;
  }

  /**
   * Compiles and registers a real WebAssembly module by its SHA-256 content hash,
   * advertising its hash in worker capabilities for capability-aware routing.
   */
  async registerWasmModule(wasmBytes, { handlerName = null, invoke = null } = {}) {
    const bytes = toBuffer(wasmBytes, 'wasmBytes');
    if (!WebAssembly.validate(bytes)) {
      throw new ClusterSchedulerError('INVALID_WASM_MODULE', 'Provided bytes are not a valid WebAssembly module');
    }
    const module = await WebAssembly.compile(bytes);
    const wasmModuleHash = computePayloadSha256(bytes);

    this.wasmModules.set(wasmModuleHash, {
      wasmModuleHash,
      module,
      invoke: typeof invoke === 'function' ? invoke : null,
    });

    if (!this.capabilities.wasmModuleHashes.includes(wasmModuleHash)) {
      this.capabilities.wasmModuleHashes.push(wasmModuleHash);
      this.capabilities.wasmModuleHashes.sort();
    }

    if (handlerName) {
      this.registerHandler(handlerName, async (ctx) => {
        const instance = ctx.wasmInstance || await WebAssembly.instantiate(module);
        if (typeof invoke === 'function') {
          return invoke(instance, ctx);
        }
        return executeWasmSweepTransform(instance, {
          payloadBytes: ctx.payloadBytes,
          shardSeed: ctx.shardSeed,
          rounds: ctx.params?.rounds ?? 10_000,
        });
      });
    }

    return { wasmModuleHash, module };
  }

  async start() {
    if (this.running) {
      return { workerId: this.workerId, host: this.host, port: this.port, healthUrl: this.healthUrl };
    }

    this.abortController = new AbortController();

    if (this.startHealthServer) {
      await this.#startHealthServer();
    }

    const reg = await this.#postJson('/api/v1/workers/register', {
      workerId: this.workerId,
      host: this.host,
      port: this.port,
      pid: process.pid,
      capabilities: this.capabilities,
    });

    if (!reg.ok) {
      await this.#stopHealthServer();
      throw new ClusterSchedulerError(
        'WORKER_REGISTRATION_FAILED',
        `Coordinator rejected worker registration (${reg.status}): ${reg.body?.message || 'unknown error'}`,
      );
    }

    if (this.requestedHeartbeatIntervalMs === null && Number.isFinite(reg.body?.heartbeatIntervalMs)) {
      this.heartbeatIntervalMs = reg.body.heartbeatIntervalMs;
    }

    this.running = true;
    this.draining = false;
    this.status = 'ONLINE';
    this.hooks.onStateChange?.('ONLINE');

    if (this.installSignalHandlers) {
      this.#installSignals();
    }

    this.heartbeatTimer = setInterval(() => {
      this.#sendHeartbeat().catch(() => {});
    }, this.heartbeatIntervalMs);
    this.heartbeatTimer.unref();

    // Kick off immediate lease pump
    this.#schedulePoll(0);

    return {
      workerId: this.workerId,
      pid: process.pid,
      host: this.host,
      port: this.port,
      healthUrl: this.healthUrl,
    };
  }

  async drain({ timeoutMs = 5000 } = {}) {
    if (this.#drainPromise) return this.#drainPromise;

    this.#drainPromise = (async () => {
      this.draining = true;
      this.status = 'DRAINING';
      this.hooks.onStateChange?.('DRAINING');

      if (this.pollTimer) {
        clearTimeout(this.pollTimer);
        this.pollTimer = null;
      }

      // Notify coordinator we are draining so no new tasks are assigned/queued to us.
      if (this.running) {
        await this.#sendHeartbeat().catch(() => {});
      }

      // Wait for all currently in-flight tasks to finish (up to timeoutMs).
      if (this.inFlight.size > 0) {
        await new Promise((resolve) => {
          const timer = setTimeout(resolve, timeoutMs);
          timer.unref();
          this.#drainResolvers.push(() => {
            clearTimeout(timer);
            resolve();
          });
        });
      }

      if (this.running) {
        await this.#postJson(`/api/v1/workers/${encodeURIComponent(this.workerId)}/deregister`, {}).catch(() => {});
      }

      await this.stop({ skipDeregister: true });
    })();

    return this.#drainPromise;
  }

  async stop({ skipDeregister = false } = {}) {
    const wasRunning = this.running;
    this.running = false;
    this.draining = true;
    this.status = 'OFFLINE';
    this.hooks.onStateChange?.('OFFLINE');

    this.#removeSignals();

    if (this.pollTimer) {
      clearTimeout(this.pollTimer);
      this.pollTimer = null;
    }
    if (this.heartbeatTimer) {
      clearInterval(this.heartbeatTimer);
      this.heartbeatTimer = null;
    }

    if (wasRunning && !skipDeregister) {
      await this.#postJson(`/api/v1/workers/${encodeURIComponent(this.workerId)}/deregister`, {}).catch(() => {});
    }

    if (this.abortController) {
      this.abortController.abort();
      this.abortController = null;
    }

    await this.#stopHealthServer();
  }

  // -------------------------------------------------------------------------
  // Internal Loops & Execution
  // -------------------------------------------------------------------------

  #schedulePoll(delayMs) {
    if (!this.running || this.draining) return;
    if (this.pollTimer) clearTimeout(this.pollTimer);
    this.pollTimer = setTimeout(() => {
      this.pollTimer = null;
      this.#pump().catch(() => {
        if (this.running && !this.draining) {
          this.#schedulePoll(this.pollIntervalMs);
        }
      });
    }, Math.max(0, delayMs));
    this.pollTimer.unref();
  }

  async #pump() {
    if (!this.running || this.draining || this.#leaseInProgress) return;
    const freeSlots = this.capabilities.maxConcurrentTasks - this.inFlight.size;
    if (freeSlots <= 0) return;

    this.#leaseInProgress = true;
    let leasedTasks = [];
    try {
      const res = await this.#postJson(`/api/v1/workers/${encodeURIComponent(this.workerId)}/lease`, {
        maxTasks: freeSlots,
      });

      if (res.ok && Array.isArray(res.body?.tasks)) {
        leasedTasks = res.body.tasks;
      } else if (res.status === 409 && res.body?.error === 'WORKER_OFFLINE' && this.autoReregister) {
        await this.#postJson('/api/v1/workers/register', {
          workerId: this.workerId,
          host: this.host,
          port: this.port,
          pid: process.pid,
          capabilities: this.capabilities,
        });
      }
    } finally {
      this.#leaseInProgress = false;
    }

    for (const task of leasedTasks) {
      this.#launchTask(task);
    }

    if (!this.running || this.draining) return;

    if (leasedTasks.length > 0 && this.inFlight.size < this.capabilities.maxConcurrentTasks) {
      this.#schedulePoll(0);
    } else if (leasedTasks.length === 0) {
      this.#schedulePoll(this.pollIntervalMs);
    }
  }

  #launchTask(task) {
    const startedAtMs = performance.now();
    this.inFlight.set(task.taskId, { task, startedAtMs });
    this.hooks.onTaskLeased?.(task);

    this.#executeAndReport(task, startedAtMs)
      .catch(() => {})
      .finally(() => {
        this.inFlight.delete(task.taskId);
        if (this.draining && this.inFlight.size === 0) {
          const resolvers = this.#drainResolvers.splice(0);
          for (const resolve of resolvers) resolve();
        } else if (this.running && !this.draining) {
          this.#schedulePoll(0);
        }
      });
  }

  async #executeAndReport(task, startedAtMs) {
    const payloadBytes = typeof task.payloadBase64 === 'string' && task.payloadBase64.length > 0
      ? Buffer.from(task.payloadBase64, 'base64')
      : Buffer.alloc(0);

    try {
      const wasmHash = task.requirements?.wasmModuleHash || null;
      const wasmEntry = wasmHash ? this.wasmModules.get(wasmHash) : null;
      let wasmInstance = null;
      if (wasmEntry) {
        wasmInstance = await WebAssembly.instantiate(wasmEntry.module);
      }

      let handler = this.handlers.get(task.handlerName);
      if (!handler && wasmEntry) {
        handler = async (ctx) => {
          if (wasmEntry.invoke) return wasmEntry.invoke(ctx.wasmInstance, ctx);
          return executeWasmSweepTransform(ctx.wasmInstance, {
            payloadBytes: ctx.payloadBytes,
            shardSeed: ctx.shardSeed,
            rounds: ctx.params?.rounds ?? 10_000,
          });
        };
      }
      if (!handler) {
        handler = this.handlers.get('default');
      }
      if (!handler) {
        const err = new ClusterSchedulerError('UNKNOWN_HANDLER', `No handler registered for "${task.handlerName}"`);
        err.retryable = false;
        throw err;
      }

      const rawOutput = await handler({
        taskId: task.taskId,
        jobId: task.jobId,
        taskIndex: task.taskIndex,
        shardIndex: task.shardIndex,
        shardSeed: task.shardSeed,
        attempt: task.attempt,
        attemptToken: task.attemptToken,
        handlerName: task.handlerName,
        payloadBytes,
        params: task.params || {},
        requirements: task.requirements || {},
        wasmModuleHash: wasmHash,
        wasmModule: wasmEntry?.module ?? null,
        wasmInstance,
        workerId: this.workerId,
        workerPid: process.pid,
      });

      const outputBytes = rawOutput && typeof rawOutput === 'object'
        && !Buffer.isBuffer(rawOutput) && !(rawOutput instanceof Uint8Array)
        ? toBuffer(rawOutput.outputBytes, 'handler outputBytes')
        : toBuffer(rawOutput, 'handler output');

      const durationMs = performance.now() - startedAtMs;
      const payloadSha256 = computePayloadSha256(outputBytes);

      const res = await this.#postJson(`/api/v1/tasks/${encodeURIComponent(task.taskId)}/complete`, {
        workerId: this.workerId,
        workerPid: process.pid,
        attemptToken: task.attemptToken,
        outputBase64: outputBytes.toString('base64'),
        payloadSha256,
        durationMs,
      });

      if (res.ok) {
        this.completedCount += 1;
        this.hooks.onTaskCompleted?.(task, { payloadSha256, durationMs });
      } else if (res.status === 409 && res.body?.error === 'STALE_FENCING_TOKEN') {
        this.staleRejections += 1;
        this.hooks.onStaleRejection?.(task, res.body);
      }
    } catch (err) {
      this.failedCount += 1;
      this.hooks.onTaskFailed?.(task, err);
      await this.#postJson(`/api/v1/tasks/${encodeURIComponent(task.taskId)}/fail`, {
        workerId: this.workerId,
        attemptToken: task.attemptToken,
        error: err?.message || String(err),
        retryable: err?.retryable !== false,
      }).catch(() => {});
    }
  }

  async #sendHeartbeat() {
    if (!this.running) return null;
    const activeTasks = [...this.inFlight.values()].map((entry) => ({
      taskId: entry.task.taskId,
      attemptToken: entry.task.attemptToken,
    }));

    const res = await this.#postJson(`/api/v1/workers/${encodeURIComponent(this.workerId)}/heartbeat`, {
      draining: this.draining,
      activeTasks,
    });

    this.hooks.onHeartbeat?.(res);
    return res;
  }

  async #postJson(pathname, body) {
    const signal = this.abortController?.signal;
    const response = await fetch(`${this.coordinatorUrl}${pathname}`, {
      method: 'POST',
      headers: { 'content-type': 'application/json' },
      body: JSON.stringify(body),
      signal,
    });
    const text = await response.text();
    let parsed = null;
    if (text) {
      try {
        parsed = JSON.parse(text);
      } catch {
        parsed = { raw: text };
      }
    }
    return {
      ok: response.ok,
      status: response.status,
      body: parsed,
    };
  }

  // -------------------------------------------------------------------------
  // Local Worker Health HTTP Server & Signal Handling
  // -------------------------------------------------------------------------

  async #startHealthServer() {
    if (this.healthServer) return;
    this.healthServer = http.createServer((req, res) => {
      const url = new URL(req.url || '/', 'http://127.0.0.1');
      if ((req.method || 'GET') === 'GET' && url.pathname === '/health') {
        const payload = JSON.stringify({
          ok: true,
          workerId: this.workerId,
          pid: process.pid,
          host: this.host,
          port: this.port,
          status: this.status,
          capabilities: this.capabilities,
          activeTaskCount: this.inFlight.size,
          completedCount: this.completedCount,
          failedCount: this.failedCount,
          staleRejections: this.staleRejections,
        });
        res.writeHead(200, {
          'content-type': 'application/json; charset=utf-8',
          'content-length': Buffer.byteLength(payload),
        });
        res.end(payload);
        return;
      }
      res.writeHead(404, { 'content-type': 'application/json; charset=utf-8' });
      res.end('{"error":"NOT_FOUND"}');
    });

    await new Promise((resolve, reject) => {
      const onError = (err) => {
        this.healthServer?.off('listening', onListening);
        reject(err);
      };
      const onListening = () => {
        this.healthServer?.off('error', onError);
        resolve();
      };
      this.healthServer.once('error', onError);
      this.healthServer.once('listening', onListening);
      this.healthServer.listen(this.requestedPort, this.host);
    });

    const address = this.healthServer.address();
    this.port = typeof address === 'object' && address ? address.port : this.requestedPort;
    this.healthUrl = `http://${this.host}:${this.port}`;
  }

  async #stopHealthServer() {
    if (!this.healthServer) return;
    const srv = this.healthServer;
    this.healthServer = null;
    srv.closeAllConnections?.();
    await new Promise((resolve) => srv.close(() => resolve()));
  }

  #installSignals() {
    if (this.#sigtermHandler) return;
    this.#sigtermHandler = () => {
      this.drain().finally(() => {
        process.exitCode = 0;
      });
    };
    this.#sigintHandler = () => {
      this.drain().finally(() => {
        process.exitCode = 0;
      });
    };
    process.once('SIGTERM', this.#sigtermHandler);
    process.once('SIGINT', this.#sigintHandler);
  }

  #removeSignals() {
    if (this.#sigtermHandler) {
      process.off('SIGTERM', this.#sigtermHandler);
      this.#sigtermHandler = null;
    }
    if (this.#sigintHandler) {
      process.off('SIGINT', this.#sigintHandler);
      this.#sigintHandler = null;
    }
  }
}
