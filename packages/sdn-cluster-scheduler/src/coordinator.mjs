/**
 * CAP-274 (STK-092): ClusterCoordinator — Distributed HTTP Master / Job Scheduler
 *
 * Pure Node ESM, zero external runtime dependencies, zero JS orbital physics.
 * Provides:
 *   - HTTP control plane for multi-server worker registration, heartbeats, leases,
 *     job submission, fenced completions/failures, results & cluster status
 *   - Deterministic campaign/sweep shard partitioning with SHA-256(jobSeed || taskIndex)
 *   - Capability-aware scheduling, global priority preemption & dynamic work stealing
 *   - Heartbeat failure detection, lease expiration, automatic shard failover & zombie fencing
 *   - Order-preserving canonical 0..N-1 aggregation & SHA-256 campaign digest
 */

import crypto from 'node:crypto';
import http from 'node:http';
import {
  ClusterSchedulerError,
  assembleCanonicalCampaignBytes,
  computeCanonicalCampaignDigest,
  computePayloadSha256,
  deriveDeterministicShardSeed,
} from './determinism.mjs';

const DEFAULT_REQUIREMENTS = Object.freeze({
  minCpuCores: 1,
  minMemoryMiB: 0,
  gpu: false,
  wasmModuleHash: null,
  requiredTags: [],
  priority: 50,
});

function normalizeRequirements(raw = {}, fallback = DEFAULT_REQUIREMENTS) {
  const minCpuCores = Number(
    raw.minCpuCores ?? raw.cpuCores ?? fallback.minCpuCores ?? fallback.cpuCores ?? 1,
  );
  const minMemoryMiB = Number(
    raw.minMemoryMiB ?? raw.memoryMiB ?? fallback.minMemoryMiB ?? fallback.memoryMiB ?? 0,
  );
  const gpu = Boolean(raw.gpu ?? fallback.gpu ?? false);
  const wasmModuleHash = raw.wasmModuleHash ?? fallback.wasmModuleHash ?? null;
  const rawTags = raw.requiredTags ?? raw.tags ?? fallback.requiredTags ?? [];
  const requiredTags = Array.isArray(rawTags)
    ? [...new Set(rawTags.map((t) => String(t).trim()).filter(Boolean))].sort()
    : [];
  const priority = Number(raw.priority ?? fallback.priority ?? 50);

  return {
    minCpuCores: Number.isFinite(minCpuCores) && minCpuCores >= 0 ? minCpuCores : 1,
    minMemoryMiB: Number.isFinite(minMemoryMiB) && minMemoryMiB >= 0 ? minMemoryMiB : 0,
    gpu,
    wasmModuleHash: wasmModuleHash ? String(wasmModuleHash) : null,
    requiredTags,
    priority: Number.isFinite(priority) ? priority : 50,
  };
}

function normalizeCapabilities(raw = {}) {
  const cpuCores = Number(raw.cpuCores ?? 1);
  const memoryMiB = Number(raw.memoryMiB ?? 512);
  const gpu = Boolean(raw.gpu ?? false);
  const maxConcurrentTasks = Number(raw.maxConcurrentTasks ?? Math.max(1, cpuCores));
  const wasmModuleHashes = Array.isArray(raw.wasmModuleHashes)
    ? [...new Set(raw.wasmModuleHashes.map((h) => String(h).trim()).filter(Boolean))].sort()
    : [];
  const tags = Array.isArray(raw.tags)
    ? [...new Set(raw.tags.map((t) => String(t).trim()).filter(Boolean))].sort()
    : [];

  return {
    cpuCores: Number.isFinite(cpuCores) && cpuCores > 0 ? cpuCores : 1,
    memoryMiB: Number.isFinite(memoryMiB) && memoryMiB >= 0 ? memoryMiB : 512,
    gpu,
    wasmModuleHashes,
    tags,
    maxConcurrentTasks: Number.isFinite(maxConcurrentTasks) && maxConcurrentTasks >= 1
      ? Math.floor(maxConcurrentTasks)
      : 1,
  };
}

function workerMatchesRequirements(worker, req) {
  const cap = worker.capabilities;
  if (cap.cpuCores < req.minCpuCores) return false;
  if (cap.memoryMiB < req.minMemoryMiB) return false;
  if (req.gpu && !cap.gpu) return false;
  if (req.wasmModuleHash && !worker.wasmModuleHashSet.has(req.wasmModuleHash)) return false;
  for (const tag of req.requiredTags) {
    if (!worker.tagSet.has(tag)) return false;
  }
  return true;
}

async function readJsonBody(req, maxBytes) {
  const chunks = [];
  let total = 0;
  for await (const chunk of req) {
    total += chunk.length;
    if (total > maxBytes) {
      throw new ClusterSchedulerError('PAYLOAD_TOO_LARGE', `Request body exceeds ${maxBytes} bytes`, {
        statusCode: 413,
      });
    }
    chunks.push(chunk);
  }
  const raw = Buffer.concat(chunks).toString('utf8').trim();
  if (!raw) return {};
  try {
    return JSON.parse(raw);
  } catch (err) {
    throw new ClusterSchedulerError('INVALID_JSON', `Malformed JSON request body: ${err.message}`, {
      statusCode: 400,
    });
  }
}

function sendJson(res, statusCode, payload) {
  const text = JSON.stringify(payload);
  res.writeHead(statusCode, {
    'content-type': 'application/json; charset=utf-8',
    'content-length': Buffer.byteLength(text),
    'cache-control': 'no-store',
  });
  res.end(text);
}

export class ClusterCoordinator {
  constructor({
    coordinatorId = `coord-${crypto.randomBytes(4).toString('hex')}`,
    host = '127.0.0.1',
    port = 0,
    heartbeatIntervalMs = 500,
    heartbeatTimeoutMs = 1500,
    leaseDurationMs = 2000,
    reaperIntervalMs = 100,
    defaultMaxRetries = 3,
    maxBodyBytes = 16 * 1024 * 1024,
    now = () => Date.now(),
  } = {}) {
    this.coordinatorId = coordinatorId;
    this.host = host;
    this.requestedPort = port;
    this.port = null;
    this.baseUrl = null;
    this.heartbeatIntervalMs = heartbeatIntervalMs;
    this.heartbeatTimeoutMs = heartbeatTimeoutMs;
    this.leaseDurationMs = leaseDurationMs;
    this.reaperIntervalMs = reaperIntervalMs;
    this.defaultMaxRetries = defaultMaxRetries;
    this.maxBodyBytes = maxBodyBytes;
    this.now = now;

    this.startedAtMs = null;
    this.server = null;
    this.reaperTimer = null;

    /** @type {Map<string, any>} */
    this.workers = new Map();
    /** @type {Map<string, any>} */
    this.jobs = new Map();
    /** @type {Map<string, any>} */
    this.tasks = new Map();
    /** @type {Set<string>} */
    this.queuedTaskIds = new Set();
    /** @type {Set<string>} */
    this.leasedTaskIds = new Set();
    /** @type {Map<string, Array<{resolve: Function, reject: Function, timer: any}>>} */
    this.jobWaiters = new Map();

    this.dispatchSeq = 0;
    this.completionSeq = 0;

    this.metrics = {
      totalJobs: 0,
      completedJobs: 0,
      failedJobs: 0,
      totalTasksSubmitted: 0,
      totalTasksLeased: 0,
      totalTasksCompleted: 0,
      totalTasksFailed: 0,
      totalLeaseExpirations: 0,
      totalWorkerTimeouts: 0,
      totalWorkSteals: 0,
      staleCommitRejections: 0,
    };
  }

  async start() {
    if (this.server) {
      return { url: this.baseUrl, host: this.host, port: this.port };
    }

    this.startedAtMs = this.now();
    this.server = http.createServer((req, res) => {
      this.#handleHttpRequest(req, res);
    });

    await new Promise((resolve, reject) => {
      const onError = (err) => {
        this.server?.off('listening', onListening);
        reject(err);
      };
      const onListening = () => {
        this.server?.off('error', onError);
        resolve();
      };
      this.server.once('error', onError);
      this.server.once('listening', onListening);
      this.server.listen(this.requestedPort, this.host);
    });

    const address = this.server.address();
    this.port = typeof address === 'object' && address ? address.port : this.requestedPort;
    this.baseUrl = `http://${this.host}:${this.port}`;

    this.reaperTimer = setInterval(() => {
      this.reapExpired();
    }, this.reaperIntervalMs);
    this.reaperTimer.unref();

    return { url: this.baseUrl, host: this.host, port: this.port };
  }

  async stop() {
    if (this.reaperTimer) {
      clearInterval(this.reaperTimer);
      this.reaperTimer = null;
    }

    for (const [jobId, waiters] of this.jobWaiters.entries()) {
      for (const w of waiters) {
        if (w.timer) clearTimeout(w.timer);
        w.reject(new ClusterSchedulerError('COORDINATOR_STOPPED', `Coordinator stopped while waiting for job ${jobId}`));
      }
    }
    this.jobWaiters.clear();

    if (!this.server) return;
    const srv = this.server;
    this.server = null;
    srv.closeAllConnections?.();
    await new Promise((resolve) => srv.close(() => resolve()));
  }

  // -------------------------------------------------------------------------
  // Worker Lifecycle
  // -------------------------------------------------------------------------

  registerWorker(payload = {}) {
    const nowMs = this.now();
    const workerId = typeof payload.workerId === 'string' && payload.workerId.trim()
      ? payload.workerId.trim()
      : `worker-${crypto.randomBytes(6).toString('hex')}`;

    const capabilities = normalizeCapabilities(payload.capabilities || {});
    const existing = this.workers.get(workerId);

    // If re-registering an existing worker id, ensure any stale active leases are cleanly revoked first.
    if (existing && existing.activeLeases.size > 0) {
      this.#revokeWorkerLeases(existing, nowMs, 'WORKER_REREGISTERED');
    }

    const worker = {
      workerId,
      host: String(payload.host || '127.0.0.1'),
      port: Number.isInteger(payload.port) ? payload.port : null,
      pid: Number.isInteger(payload.pid) ? payload.pid : null,
      status: 'ONLINE',
      capabilities,
      wasmModuleHashSet: new Set(capabilities.wasmModuleHashes),
      tagSet: new Set(capabilities.tags),
      registeredAtMs: existing ? existing.registeredAtMs : nowMs,
      lastHeartbeatAtMs: nowMs,
      offlineAtMs: null,
      activeLeases: new Set(),
      completedCount: existing ? existing.completedCount : 0,
      failedCount: existing ? existing.failedCount : 0,
      stolenCount: existing ? existing.stolenCount : 0,
      stolenFromCount: existing ? existing.stolenFromCount : 0,
    };

    this.workers.set(workerId, worker);
    return {
      worker: this.#serializeWorker(worker),
      heartbeatIntervalMs: this.heartbeatIntervalMs,
      heartbeatTimeoutMs: this.heartbeatTimeoutMs,
      leaseDurationMs: this.leaseDurationMs,
      serverTimeMs: nowMs,
    };
  }

  heartbeatWorker(workerId, payload = {}) {
    const nowMs = this.now();
    this.reapExpired(nowMs);

    const worker = this.workers.get(workerId);
    if (!worker) {
      throw new ClusterSchedulerError('WORKER_NOT_FOUND', `Unknown worker "${workerId}"`, { statusCode: 404 });
    }
    if (worker.status === 'OFFLINE') {
      throw new ClusterSchedulerError(
        'WORKER_OFFLINE',
        `Worker "${workerId}" was marked OFFLINE; re-register before leasing new work`,
        {
          statusCode: 409,
          details: { workerId, offlineAtMs: worker.offlineAtMs },
        },
      );
    }

    worker.lastHeartbeatAtMs = nowMs;

    if (payload.draining === true && worker.status === 'ONLINE') {
      worker.status = 'DRAINING';
      this.#clearQueuedAffinityForWorker(workerId);
    }

    if (payload.capabilities && typeof payload.capabilities === 'object') {
      worker.capabilities = normalizeCapabilities(payload.capabilities);
      worker.wasmModuleHashSet = new Set(worker.capabilities.wasmModuleHashes);
      worker.tagSet = new Set(worker.capabilities.tags);
    }

    const renewedTaskIds = [];
    const revokedTaskIds = [];
    const reportedActive = Array.isArray(payload.activeTasks) ? payload.activeTasks : [];

    if (reportedActive.length > 0) {
      for (const item of reportedActive) {
        const taskId = typeof item === 'string' ? item : item?.taskId;
        const token = typeof item === 'object' ? item?.attemptToken : null;
        const task = this.tasks.get(taskId);
        if (
          task
          && task.state === 'LEASED'
          && task.leasedWorkerId === workerId
          && (!token || task.attemptToken === token)
        ) {
          const job = this.jobs.get(task.jobId);
          const ttl = job?.leaseDurationMs || this.leaseDurationMs;
          task.leaseExpiresAtMs = nowMs + ttl;
          renewedTaskIds.push(taskId);
        } else if (taskId) {
          revokedTaskIds.push(taskId);
        }
      }
    } else {
      // Renew all currently valid leases held by this worker.
      for (const taskId of worker.activeLeases) {
        const task = this.tasks.get(taskId);
        if (task && task.state === 'LEASED' && task.leasedWorkerId === workerId) {
          const job = this.jobs.get(task.jobId);
          const ttl = job?.leaseDurationMs || this.leaseDurationMs;
          task.leaseExpiresAtMs = nowMs + ttl;
          renewedTaskIds.push(taskId);
        }
      }
    }

    return {
      ok: true,
      workerId,
      workerStatus: worker.status,
      renewedTaskIds,
      revokedTaskIds,
      serverTimeMs: nowMs,
    };
  }

  deregisterWorker(workerId) {
    const nowMs = this.now();
    const worker = this.workers.get(workerId);
    if (!worker) {
      throw new ClusterSchedulerError('WORKER_NOT_FOUND', `Unknown worker "${workerId}"`, { statusCode: 404 });
    }
    worker.status = 'OFFLINE';
    worker.offlineAtMs = nowMs;
    const revokedTaskIds = this.#revokeWorkerLeases(worker, nowMs, 'WORKER_DEREGISTERED');
    this.#clearQueuedAffinityForWorker(workerId);
    return {
      ok: true,
      workerId,
      status: worker.status,
      revokedTaskIds,
    };
  }

  // -------------------------------------------------------------------------
  // Job Submission & Deterministic Shard Partitioning
  // -------------------------------------------------------------------------

  submitJob(spec = {}) {
    const nowMs = this.now();
    this.reapExpired(nowMs);

    const jobId = typeof spec.jobId === 'string' && spec.jobId.trim()
      ? spec.jobId.trim()
      : `job-${crypto.randomBytes(6).toString('hex')}`;
    if (this.jobs.has(jobId)) {
      throw new ClusterSchedulerError('DUPLICATE_JOB_ID', `Job "${jobId}" already exists`, { statusCode: 409 });
    }

    const jobSeed = spec.jobSeed !== undefined ? String(spec.jobSeed) : `seed-${jobId}`;
    const shardSize = Number.isInteger(spec.shardSize) && spec.shardSize >= 1 ? spec.shardSize : 1;
    const maxRetries = Number.isInteger(spec.maxRetries) && spec.maxRetries >= 0
      ? spec.maxRetries
      : this.defaultMaxRetries;
    const leaseDurationMs = Number.isFinite(spec.leaseDurationMs) && spec.leaseDurationMs > 0
      ? spec.leaseDurationMs
      : this.leaseDurationMs;
    const defaultRequirements = normalizeRequirements(spec.defaultRequirements || spec.requirements || {});

    let rawTasks = spec.tasks;
    if (!Array.isArray(rawTasks) && Number.isInteger(spec.taskCount) && spec.taskCount > 0) {
      const tpl = spec.taskTemplate || {};
      rawTasks = Array.from({ length: spec.taskCount }, (_, idx) => ({
        ...tpl,
        taskIndex: idx,
      }));
    }

    if (!Array.isArray(rawTasks) || rawTasks.length === 0) {
      throw new ClusterSchedulerError('INVALID_JOB', 'Job must include a non-empty tasks array or positive taskCount');
    }

    const onlineWorkers = [...this.workers.values()]
      .filter((w) => w.status === 'ONLINE')
      .sort((a, b) => a.workerId.localeCompare(b.workerId));

    const job = {
      jobId,
      name: String(spec.name || jobId),
      jobSeed,
      shardSize,
      maxRetries,
      leaseDurationMs,
      status: 'QUEUED',
      createdAtMs: nowMs,
      startedAtMs: null,
      completedAtMs: null,
      taskIds: [],
      taskCount: rawTasks.length,
      completedCount: 0,
      failedCount: 0,
      retriedCount: 0,
      leaseExpirations: 0,
      stolenCount: 0,
      staleCommitRejections: 0,
      campaignDigest: null,
      aggregatedBase64: null,
      error: null,
    };

    const seenIndices = new Set();
    const createdTasks = [];

    for (let i = 0; i < rawTasks.length; i += 1) {
      const t = rawTasks[i] || {};
      const taskIndex = Number.isInteger(t.taskIndex) ? t.taskIndex : i;
      if (!Number.isInteger(taskIndex) || taskIndex < 0 || taskIndex >= rawTasks.length || seenIndices.has(taskIndex)) {
        throw new ClusterSchedulerError(
          'INVALID_TASK_INDEX',
          `Task indices must form a contiguous permutation of 0..${rawTasks.length - 1}; invalid index ${taskIndex}`,
        );
      }
      seenIndices.add(taskIndex);

      const shardIndex = Math.floor(taskIndex / shardSize);
      const shardSeed = deriveDeterministicShardSeed(jobSeed, taskIndex);
      const requirements = normalizeRequirements(t.requirements || {}, defaultRequirements);
      const taskId = `${jobId}:t${String(taskIndex).padStart(6, '0')}`;

      let payloadBase64 = '';
      if (typeof t.payloadBase64 === 'string') {
        payloadBase64 = t.payloadBase64;
      } else if (Buffer.isBuffer(t.payloadBytes) || t.payloadBytes instanceof Uint8Array) {
        payloadBase64 = Buffer.from(t.payloadBytes).toString('base64');
      }

      // Deterministic shard affinity assignment across currently ONLINE capable workers.
      // Enables locality-preserving local queues while idle fast peers dynamically steal from slow peers.
      const eligible = onlineWorkers.filter((w) => workerMatchesRequirements(w, requirements));
      const assignedWorkerId = eligible.length > 0
        ? eligible[shardIndex % eligible.length].workerId
        : null;

      const task = {
        taskId,
        jobId,
        taskIndex,
        shardIndex,
        shardSeed,
        handlerName: String(t.handlerName || spec.handlerName || 'default'),
        payloadBase64,
        params: t.params && typeof t.params === 'object' ? { ...t.params } : {},
        requirements,
        state: 'QUEUED',
        attempt: 0,
        attemptToken: null,
        retries: 0,
        maxRetries: Number.isInteger(t.maxRetries) && t.maxRetries >= 0 ? t.maxRetries : maxRetries,
        enqueuedAtMs: nowMs,
        assignedWorkerId,
        leasedWorkerId: null,
        leasedAtMs: null,
        leaseExpiresAtMs: null,
        stolenFromWorkerId: null,
        dispatchSeq: null,
        result: null,
        error: null,
        history: [],
      };
      createdTasks.push(task);
    }

    createdTasks.sort((a, b) => a.taskIndex - b.taskIndex);
    for (const task of createdTasks) {
      job.taskIds.push(task.taskId);
      this.tasks.set(task.taskId, task);
      this.queuedTaskIds.add(task.taskId);
    }

    this.jobs.set(jobId, job);
    this.metrics.totalJobs += 1;
    this.metrics.totalTasksSubmitted += createdTasks.length;

    return this.getJobSummary(jobId);
  }

  // -------------------------------------------------------------------------
  // Capability-Aware Scheduling, Priority Preemption & Dynamic Work Stealing
  // -------------------------------------------------------------------------

  leaseTasks(workerId, { maxTasks = 1 } = {}) {
    const nowMs = this.now();
    this.reapExpired(nowMs);

    const worker = this.workers.get(workerId);
    if (!worker) {
      throw new ClusterSchedulerError('WORKER_NOT_FOUND', `Unknown worker "${workerId}"`, { statusCode: 404 });
    }
    if (worker.status === 'OFFLINE') {
      throw new ClusterSchedulerError('WORKER_OFFLINE', `Worker "${workerId}" is OFFLINE`, { statusCode: 409 });
    }
    worker.lastHeartbeatAtMs = nowMs;

    if (worker.status === 'DRAINING') {
      return { workerId, leasedCount: 0, tasks: [], serverTimeMs: nowMs };
    }

    const availableSlots = Math.max(0, worker.capabilities.maxConcurrentTasks - worker.activeLeases.size);
    const requested = Number.isInteger(maxTasks) && maxTasks > 0 ? maxTasks : 1;
    const limit = Math.min(requested, availableSlots);

    const leased = [];
    for (let slot = 0; slot < limit; slot += 1) {
      const picked = this.#selectNextTaskForWorker(worker);
      if (!picked) break;

      const { task, stolenFromWorkerId } = picked;
      const job = this.jobs.get(task.jobId);

      this.queuedTaskIds.delete(task.taskId);
      this.leasedTaskIds.add(task.taskId);
      worker.activeLeases.add(task.taskId);

      task.state = 'LEASED';
      task.attempt += 1;
      task.attemptToken = `${task.taskId}:a${task.attempt}:${crypto.randomBytes(12).toString('hex')}`;
      task.leasedWorkerId = workerId;
      task.leasedAtMs = nowMs;
      task.leaseExpiresAtMs = nowMs + (job?.leaseDurationMs || this.leaseDurationMs);
      task.stolenFromWorkerId = stolenFromWorkerId;
      this.dispatchSeq += 1;
      task.dispatchSeq = this.dispatchSeq;

      if (stolenFromWorkerId) {
        worker.stolenCount += 1;
        const victim = this.workers.get(stolenFromWorkerId);
        if (victim) victim.stolenFromCount += 1;
        if (job) job.stolenCount += 1;
        this.metrics.totalWorkSteals += 1;
        task.history.push({
          event: 'STOLEN',
          fromWorkerId: stolenFromWorkerId,
          toWorkerId: workerId,
          attempt: task.attempt,
          atMs: nowMs,
        });
      }

      task.history.push({
        event: 'LEASED',
        workerId,
        attempt: task.attempt,
        dispatchSeq: task.dispatchSeq,
        atMs: nowMs,
      });

      if (job && job.status === 'QUEUED') {
        job.status = 'RUNNING';
        job.startedAtMs = job.startedAtMs ?? nowMs;
      }

      this.metrics.totalTasksLeased += 1;

      leased.push({
        taskId: task.taskId,
        jobId: task.jobId,
        taskIndex: task.taskIndex,
        shardIndex: task.shardIndex,
        shardSeed: task.shardSeed,
        attempt: task.attempt,
        attemptToken: task.attemptToken,
        leaseExpiresAtMs: task.leaseExpiresAtMs,
        handlerName: task.handlerName,
        payloadBase64: task.payloadBase64,
        params: task.params,
        requirements: task.requirements,
        stolenFromWorkerId,
        dispatchSeq: task.dispatchSeq,
      });
    }

    return {
      workerId,
      leasedCount: leased.length,
      tasks: leased,
      serverTimeMs: nowMs,
    };
  }

  #selectNextTaskForWorker(worker) {
    if (this.queuedTaskIds.size === 0) return null;

    let topPriority = -Infinity;
    const eligible = [];

    for (const taskId of this.queuedTaskIds) {
      const task = this.tasks.get(taskId);
      if (!task || task.state !== 'QUEUED') continue;
      if (!workerMatchesRequirements(worker, task.requirements)) continue;
      const p = task.requirements.priority;
      if (p > topPriority) {
        topPriority = p;
        eligible.length = 0;
        eligible.push(task);
      } else if (p === topPriority) {
        eligible.push(task);
      }
    }

    if (eligible.length === 0) return null;

    const cmpFifo = (a, b) => (a.enqueuedAtMs - b.enqueuedAtMs) || (a.taskIndex - b.taskIndex);

    // 1. Local affinity queue first (FIFO from head — preserves shard locality)
    const localTasks = eligible.filter((t) => t.assignedWorkerId === worker.workerId);
    if (localTasks.length > 0) {
      localTasks.sort(cmpFifo);
      return { task: localTasks[0], stolenFromWorkerId: null };
    }

    // 2. Unassigned / failover-orphaned tasks (FIFO)
    const unassignedTasks = eligible.filter((t) => t.assignedWorkerId === null);
    if (unassignedTasks.length > 0) {
      unassignedTasks.sort(cmpFifo);
      return { task: unassignedTasks[0], stolenFromWorkerId: null };
    }

    // 3. Dynamic Work Stealing: pick the peer with the largest queued backlog in this priority tier
    //    and steal from the tail of its queue (highest taskIndex) to minimize contention.
    const peerBacklogs = new Map();
    for (const task of eligible) {
      const ownerId = task.assignedWorkerId;
      let list = peerBacklogs.get(ownerId);
      if (!list) {
        list = [];
        peerBacklogs.set(ownerId, list);
      }
      list.push(task);
    }

    let victimId = null;
    let victimTasks = null;
    for (const [peerId, list] of peerBacklogs.entries()) {
      if (
        !victimTasks
        || list.length > victimTasks.length
        || (list.length === victimTasks.length && peerId.localeCompare(victimId) < 0)
      ) {
        victimId = peerId;
        victimTasks = list;
      }
    }

    victimTasks.sort((a, b) => (b.taskIndex - a.taskIndex) || (b.enqueuedAtMs - a.enqueuedAtMs));
    const victimWorker = this.workers.get(victimId);
    const isLivePeerSteal = Boolean(victimWorker && victimWorker.status === 'ONLINE');

    return {
      task: victimTasks[0],
      stolenFromWorkerId: isLivePeerSteal ? victimId : null,
    };
  }

  // -------------------------------------------------------------------------
  // Fenced Task Completion & Failure
  // -------------------------------------------------------------------------

  completeTask(taskId, payload = {}) {
    const nowMs = this.now();
    this.reapExpired(nowMs);

    const task = this.tasks.get(taskId);
    if (!task) {
      throw new ClusterSchedulerError('TASK_NOT_FOUND', `Unknown task "${taskId}"`, { statusCode: 404 });
    }
    const job = this.jobs.get(task.jobId);
    const workerId = String(payload.workerId || '');
    const attemptToken = typeof payload.attemptToken === 'string' ? payload.attemptToken : '';

    // Strict fencing check: prevents stale or zombie workers from overwriting/committing revoked attempts.
    if (
      task.state !== 'LEASED'
      || !task.attemptToken
      || task.attemptToken !== attemptToken
      || task.leasedWorkerId !== workerId
    ) {
      if (job) job.staleCommitRejections += 1;
      this.metrics.staleCommitRejections += 1;
      task.history.push({
        event: 'STALE_COMMIT_REJECTED',
        workerId,
        providedAttemptToken: attemptToken,
        taskState: task.state,
        currentAttempt: task.attempt,
        atMs: nowMs,
      });
      throw new ClusterSchedulerError(
        'STALE_FENCING_TOKEN',
        `Rejected stale/revoked completion for task "${taskId}" (state=${task.state}, currentAttempt=${task.attempt})`,
        {
          statusCode: 409,
          details: {
            taskId,
            taskState: task.state,
            currentAttempt: task.attempt,
            providedAttemptToken: attemptToken,
          },
        },
      );
    }

    if (typeof payload.outputBase64 !== 'string') {
      throw new ClusterSchedulerError('MISSING_OUTPUT', 'outputBase64 string is required');
    }

    const outputBytes = Buffer.from(payload.outputBase64, 'base64');
    const computedSha256 = computePayloadSha256(outputBytes);
    if (payload.payloadSha256 && payload.payloadSha256 !== computedSha256) {
      throw new ClusterSchedulerError(
        'PAYLOAD_DIGEST_MISMATCH',
        `Reported payloadSha256 (${payload.payloadSha256}) does not match output bytes (${computedSha256})`,
        { statusCode: 400 },
      );
    }

    const worker = this.workers.get(workerId);
    if (worker) {
      worker.activeLeases.delete(taskId);
      worker.completedCount += 1;
      worker.lastHeartbeatAtMs = nowMs;
    }

    this.leasedTaskIds.delete(taskId);
    this.completionSeq += 1;

    task.state = 'COMPLETED';
    task.attemptToken = null;
    task.leasedWorkerId = null;
    task.leaseExpiresAtMs = null;
    task.result = {
      taskIndex: task.taskIndex,
      taskId: task.taskId,
      shardIndex: task.shardIndex,
      shardSeed: task.shardSeed,
      outputBase64: outputBytes.toString('base64'),
      outputLength: outputBytes.length,
      payloadSha256: computedSha256,
      workerId,
      workerPid: Number.isInteger(payload.workerPid) ? payload.workerPid : (worker?.pid ?? null),
      attempt: task.attempt,
      stolenFromWorkerId: task.stolenFromWorkerId,
      dispatchSeq: task.dispatchSeq,
      completionSeq: this.completionSeq,
      durationMs: Number.isFinite(payload.durationMs) ? payload.durationMs : Math.max(0, nowMs - (task.leasedAtMs ?? nowMs)),
      completedAtMs: nowMs,
    };
    task.history.push({
      event: 'COMPLETED',
      workerId,
      workerPid: task.result.workerPid,
      attempt: task.attempt,
      payloadSha256: computedSha256,
      atMs: nowMs,
    });

    this.metrics.totalTasksCompleted += 1;

    if (job) {
      job.completedCount += 1;
      if (job.completedCount === job.taskCount) {
        this.#finalizeCompletedJob(job, nowMs);
      }
    }

    return {
      ok: true,
      taskId: task.taskId,
      jobId: task.jobId,
      attempt: task.attempt,
      payloadSha256: computedSha256,
      jobStatus: job ? job.status : 'COMPLETED',
    };
  }

  failTask(taskId, payload = {}) {
    const nowMs = this.now();
    this.reapExpired(nowMs);

    const task = this.tasks.get(taskId);
    if (!task) {
      throw new ClusterSchedulerError('TASK_NOT_FOUND', `Unknown task "${taskId}"`, { statusCode: 404 });
    }
    const job = this.jobs.get(task.jobId);
    const workerId = String(payload.workerId || '');
    const attemptToken = typeof payload.attemptToken === 'string' ? payload.attemptToken : '';

    if (
      task.state !== 'LEASED'
      || !task.attemptToken
      || task.attemptToken !== attemptToken
      || task.leasedWorkerId !== workerId
    ) {
      if (job) job.staleCommitRejections += 1;
      this.metrics.staleCommitRejections += 1;
      throw new ClusterSchedulerError(
        'STALE_FENCING_TOKEN',
        `Rejected stale/revoked failure report for task "${taskId}"`,
        { statusCode: 409 },
      );
    }

    const worker = this.workers.get(workerId);
    if (worker) {
      worker.activeLeases.delete(taskId);
      worker.failedCount += 1;
      worker.lastHeartbeatAtMs = nowMs;
    }

    this.leasedTaskIds.delete(taskId);
    const retryable = payload.retryable !== false;
    const errorMsg = String(payload.error || 'TASK_EXECUTION_FAILED');

    if (retryable && task.retries < task.maxRetries) {
      task.retries += 1;
      task.state = 'QUEUED';
      task.attemptToken = null;
      task.leasedWorkerId = null;
      task.leaseExpiresAtMs = null;
      task.assignedWorkerId = null; // allow any surviving capable worker to pick up
      task.stolenFromWorkerId = null;
      this.queuedTaskIds.add(taskId);
      if (job) job.retriedCount += 1;
      task.history.push({
        event: 'FAILED_REQUEUED',
        workerId,
        attempt: task.attempt,
        retries: task.retries,
        error: errorMsg,
        atMs: nowMs,
      });
      return {
        ok: true,
        taskId,
        action: 'REQUEUED',
        retries: task.retries,
        maxRetries: task.maxRetries,
      };
    }

    task.state = 'FAILED';
    task.attemptToken = null;
    task.leasedWorkerId = null;
    task.leaseExpiresAtMs = null;
    task.error = errorMsg;
    task.history.push({
      event: 'FAILED_TERMINAL',
      workerId,
      attempt: task.attempt,
      error: errorMsg,
      atMs: nowMs,
    });
    this.metrics.totalTasksFailed += 1;

    if (job && job.status !== 'FAILED') {
      job.failedCount += 1;
      job.status = 'FAILED';
      job.completedAtMs = nowMs;
      job.error = `Task ${taskId} failed after ${task.retries} retries: ${errorMsg}`;
      this.metrics.failedJobs += 1;
      this.#notifyJobWaiters(job);
    }

    return {
      ok: true,
      taskId,
      action: 'FAILED',
      retries: task.retries,
      maxRetries: task.maxRetries,
    };
  }

  // -------------------------------------------------------------------------
  // Heartbeat Failure Detection & Lease Expiration Reaper
  // -------------------------------------------------------------------------

  reapExpired(nowMs = this.now()) {
    // 1. Check worker heartbeats
    for (const worker of this.workers.values()) {
      if (worker.status === 'OFFLINE') continue;
      if (nowMs - worker.lastHeartbeatAtMs > this.heartbeatTimeoutMs) {
        worker.status = 'OFFLINE';
        worker.offlineAtMs = nowMs;
        this.metrics.totalWorkerTimeouts += 1;
        this.#revokeWorkerLeases(worker, nowMs, 'WORKER_HEARTBEAT_TIMEOUT');
        this.#clearQueuedAffinityForWorker(worker.workerId);
      }
    }

    // 2. Check individual task lease deadlines
    for (const taskId of [...this.leasedTaskIds]) {
      const task = this.tasks.get(taskId);
      if (!task || task.state !== 'LEASED') {
        this.leasedTaskIds.delete(taskId);
        continue;
      }
      if (task.leaseExpiresAtMs !== null && nowMs >= task.leaseExpiresAtMs) {
        this.#revokeTaskLease(task, nowMs, 'LEASE_EXPIRED');
      }
    }
  }

  #revokeWorkerLeases(worker, nowMs, reason) {
    const revoked = [];
    for (const taskId of [...worker.activeLeases]) {
      const task = this.tasks.get(taskId);
      if (task && task.state === 'LEASED' && task.leasedWorkerId === worker.workerId) {
        this.#revokeTaskLease(task, nowMs, reason);
        revoked.push(taskId);
      } else {
        worker.activeLeases.delete(taskId);
      }
    }
    return revoked;
  }

  #revokeTaskLease(task, nowMs, reason) {
    const previousWorkerId = task.leasedWorkerId;
    const previousAttempt = task.attempt;
    const job = this.jobs.get(task.jobId);

    if (previousWorkerId) {
      const prevWorker = this.workers.get(previousWorkerId);
      prevWorker?.activeLeases.delete(task.taskId);
    }
    this.leasedTaskIds.delete(task.taskId);

    // Immediately invalidate the fencing token so a zombie worker cannot commit.
    task.attemptToken = null;
    task.leasedWorkerId = null;
    task.leaseExpiresAtMs = null;
    task.assignedWorkerId = null;
    task.stolenFromWorkerId = null;

    this.metrics.totalLeaseExpirations += 1;
    if (job) job.leaseExpirations += 1;

    if (task.retries < task.maxRetries) {
      task.retries += 1;
      task.state = 'QUEUED';
      this.queuedTaskIds.add(task.taskId);
      if (job) job.retriedCount += 1;
      task.history.push({
        event: 'EXPIRED_REQUEUED',
        reason,
        previousWorkerId,
        previousAttempt,
        retries: task.retries,
        atMs: nowMs,
      });
    } else {
      task.state = 'FAILED';
      task.error = `${reason}_MAX_RETRIES`;
      this.metrics.totalTasksFailed += 1;
      task.history.push({
        event: 'EXPIRED_FAILED_TERMINAL',
        reason,
        previousWorkerId,
        previousAttempt,
        atMs: nowMs,
      });
      if (job && job.status !== 'FAILED') {
        job.failedCount += 1;
        job.status = 'FAILED';
        job.completedAtMs = nowMs;
        job.error = `Task ${task.taskId} exhausted retries (${reason})`;
        this.metrics.failedJobs += 1;
        this.#notifyJobWaiters(job);
      }
    }
  }

  #clearQueuedAffinityForWorker(workerId) {
    for (const taskId of this.queuedTaskIds) {
      const task = this.tasks.get(taskId);
      if (task && task.assignedWorkerId === workerId) {
        task.assignedWorkerId = null;
      }
    }
  }

  // -------------------------------------------------------------------------
  // Canonical Aggregation & Queries
  // -------------------------------------------------------------------------

  #finalizeCompletedJob(job, nowMs) {
    const orderedResults = job.taskIds.map((id) => {
      const t = this.tasks.get(id);
      return t.result;
    });

    const aggregatedBytes = assembleCanonicalCampaignBytes(orderedResults);
    const campaignDigest = computeCanonicalCampaignDigest(orderedResults);

    job.campaignDigest = campaignDigest;
    job.aggregatedBase64 = aggregatedBytes.toString('base64');
    job.status = 'COMPLETED';
    job.completedAtMs = nowMs;
    this.metrics.completedJobs += 1;
    this.#notifyJobWaiters(job);
  }

  #notifyJobWaiters(job) {
    const waiters = this.jobWaiters.get(job.jobId);
    if (!waiters || waiters.length === 0) return;
    this.jobWaiters.delete(job.jobId);
    const summary = this.getJobSummary(job.jobId);
    for (const w of waiters) {
      if (w.timer) clearTimeout(w.timer);
      w.resolve(summary);
    }
  }

  waitForJob(jobId, { timeoutMs = 30_000 } = {}) {
    const job = this.jobs.get(jobId);
    if (!job) {
      return Promise.reject(new ClusterSchedulerError('JOB_NOT_FOUND', `Unknown job "${jobId}"`, { statusCode: 404 }));
    }
    if (job.status === 'COMPLETED' || job.status === 'FAILED') {
      return Promise.resolve(this.getJobSummary(jobId));
    }

    return new Promise((resolve, reject) => {
      const entry = { resolve, reject, timer: null };
      entry.timer = setTimeout(() => {
        const list = this.jobWaiters.get(jobId);
        if (list) {
          const idx = list.indexOf(entry);
          if (idx >= 0) list.splice(idx, 1);
        }
        reject(new ClusterSchedulerError('WAIT_TIMEOUT', `Timed out after ${timeoutMs}ms waiting for job "${jobId}"`));
      }, timeoutMs);
      entry.timer.unref();

      let list = this.jobWaiters.get(jobId);
      if (!list) {
        list = [];
        this.jobWaiters.set(jobId, list);
      }
      list.push(entry);
    });
  }

  getJobSummary(jobId, { includeTasks = false } = {}) {
    this.reapExpired();
    const job = this.jobs.get(jobId);
    if (!job) {
      throw new ClusterSchedulerError('JOB_NOT_FOUND', `Unknown job "${jobId}"`, { statusCode: 404 });
    }

    let queuedCount = 0;
    let leasedCount = 0;
    const workerBreakdown = {};
    const taskSummaries = includeTasks ? [] : undefined;

    for (const id of job.taskIds) {
      const t = this.tasks.get(id);
      if (t.state === 'QUEUED') queuedCount += 1;
      else if (t.state === 'LEASED') leasedCount += 1;

      if (t.result) {
        const wid = t.result.workerId;
        if (!workerBreakdown[wid]) {
          workerBreakdown[wid] = {
            workerPid: t.result.workerPid,
            completedCount: 0,
            stolenCount: 0,
          };
        }
        workerBreakdown[wid].completedCount += 1;
        if (t.result.stolenFromWorkerId) {
          workerBreakdown[wid].stolenCount += 1;
        }
      }

      if (includeTasks) {
        taskSummaries.push({
          taskId: t.taskId,
          taskIndex: t.taskIndex,
          shardIndex: t.shardIndex,
          shardSeed: t.shardSeed,
          state: t.state,
          attempt: t.attempt,
          retries: t.retries,
          priority: t.requirements.priority,
          assignedWorkerId: t.assignedWorkerId,
          leasedWorkerId: t.leasedWorkerId,
          completedWorkerId: t.result?.workerId ?? null,
          completedWorkerPid: t.result?.workerPid ?? null,
          stolenFromWorkerId: t.result?.stolenFromWorkerId ?? t.stolenFromWorkerId,
          dispatchSeq: t.dispatchSeq,
          completionSeq: t.result?.completionSeq ?? null,
          history: t.history,
        });
      }
    }

    const endMs = job.completedAtMs ?? this.now();
    const durationMs = job.startedAtMs !== null ? Math.max(0, endMs - job.startedAtMs) : 0;

    return {
      jobId: job.jobId,
      name: job.name,
      jobSeed: job.jobSeed,
      shardSize: job.shardSize,
      status: job.status,
      taskCount: job.taskCount,
      queuedCount,
      leasedCount,
      completedCount: job.completedCount,
      failedCount: job.failedCount,
      retriedCount: job.retriedCount,
      leaseExpirations: job.leaseExpirations,
      stolenCount: job.stolenCount,
      staleCommitRejections: job.staleCommitRejections,
      createdAtMs: job.createdAtMs,
      startedAtMs: job.startedAtMs,
      completedAtMs: job.completedAtMs,
      durationMs,
      campaignDigest: job.campaignDigest,
      error: job.error,
      workerBreakdown,
      ...(includeTasks ? { tasks: taskSummaries } : {}),
    };
  }

  getJobResults(jobId) {
    this.reapExpired();
    const job = this.jobs.get(jobId);
    if (!job) {
      throw new ClusterSchedulerError('JOB_NOT_FOUND', `Unknown job "${jobId}"`, { statusCode: 404 });
    }
    if (job.status !== 'COMPLETED') {
      throw new ClusterSchedulerError(
        'JOB_NOT_COMPLETED',
        `Job "${jobId}" is currently ${job.status} (${job.completedCount}/${job.taskCount} completed)`,
        {
          statusCode: 409,
          details: {
            jobId,
            status: job.status,
            completedCount: job.completedCount,
            taskCount: job.taskCount,
            error: job.error,
          },
        },
      );
    }

    const summary = this.getJobSummary(jobId);
    const results = job.taskIds.map((id) => {
      const t = this.tasks.get(id);
      return { ...t.result };
    });

    return {
      jobId: job.jobId,
      name: job.name,
      jobSeed: job.jobSeed,
      status: job.status,
      taskCount: job.taskCount,
      campaignDigest: job.campaignDigest,
      aggregatedBase64: job.aggregatedBase64,
      durationMs: summary.durationMs,
      retriedCount: job.retriedCount,
      stolenCount: job.stolenCount,
      staleCommitRejections: job.staleCommitRejections,
      workerBreakdown: summary.workerBreakdown,
      results,
    };
  }

  getClusterStatus() {
    const nowMs = this.now();
    this.reapExpired(nowMs);

    const workers = [...this.workers.values()]
      .sort((a, b) => a.workerId.localeCompare(b.workerId))
      .map((w) => this.#serializeWorker(w));

    const jobs = [...this.jobs.values()].map((j) => ({
      jobId: j.jobId,
      name: j.name,
      status: j.status,
      taskCount: j.taskCount,
      completedCount: j.completedCount,
      failedCount: j.failedCount,
      retriedCount: j.retriedCount,
      stolenCount: j.stolenCount,
      campaignDigest: j.campaignDigest,
    }));

    return {
      coordinatorId: this.coordinatorId,
      uptimeMs: this.startedAtMs !== null ? Math.max(0, nowMs - this.startedAtMs) : 0,
      serverTimeMs: nowMs,
      config: {
        heartbeatIntervalMs: this.heartbeatIntervalMs,
        heartbeatTimeoutMs: this.heartbeatTimeoutMs,
        leaseDurationMs: this.leaseDurationMs,
        reaperIntervalMs: this.reaperIntervalMs,
        defaultMaxRetries: this.defaultMaxRetries,
      },
      workers,
      jobs,
      queuedTaskCount: this.queuedTaskIds.size,
      leasedTaskCount: this.leasedTaskIds.size,
      metrics: { ...this.metrics },
    };
  }

  #serializeWorker(w) {
    return {
      workerId: w.workerId,
      host: w.host,
      port: w.port,
      pid: w.pid,
      status: w.status,
      capabilities: {
        ...w.capabilities,
        wasmModuleHashes: [...w.capabilities.wasmModuleHashes],
        tags: [...w.capabilities.tags],
      },
      activeLeaseCount: w.activeLeases.size,
      completedCount: w.completedCount,
      failedCount: w.failedCount,
      stolenCount: w.stolenCount,
      stolenFromCount: w.stolenFromCount,
      registeredAtMs: w.registeredAtMs,
      lastHeartbeatAtMs: w.lastHeartbeatAtMs,
      offlineAtMs: w.offlineAtMs,
    };
  }

  // -------------------------------------------------------------------------
  // HTTP Router
  // -------------------------------------------------------------------------

  async #handleHttpRequest(req, res) {
    const method = req.method || 'GET';
    const url = new URL(req.url || '/', this.baseUrl || 'http://127.0.0.1');
    const pathname = url.pathname;

    try {
      if (method === 'GET' && pathname === '/health') {
        return sendJson(res, 200, {
          ok: true,
          coordinatorId: this.coordinatorId,
          status: 'ONLINE',
        });
      }

      if (method === 'GET' && pathname === '/api/v1/cluster/status') {
        return sendJson(res, 200, this.getClusterStatus());
      }

      if (method === 'POST' && pathname === '/api/v1/workers/register') {
        const body = await readJsonBody(req, this.maxBodyBytes);
        return sendJson(res, 201, this.registerWorker(body));
      }

      let match;

      match = pathname.match(/^\/api\/v1\/workers\/([^/]+)\/heartbeat$/);
      if (method === 'POST' && match) {
        const workerId = decodeURIComponent(match[1]);
        const body = await readJsonBody(req, this.maxBodyBytes);
        return sendJson(res, 200, this.heartbeatWorker(workerId, body));
      }

      match = pathname.match(/^\/api\/v1\/workers\/([^/]+)\/deregister$/);
      if (method === 'POST' && match) {
        const workerId = decodeURIComponent(match[1]);
        return sendJson(res, 200, this.deregisterWorker(workerId));
      }

      match = pathname.match(/^\/api\/v1\/workers\/([^/]+)\/lease$/);
      if (method === 'POST' && match) {
        const workerId = decodeURIComponent(match[1]);
        const body = await readJsonBody(req, this.maxBodyBytes);
        return sendJson(res, 200, this.leaseTasks(workerId, body));
      }

      if (method === 'POST' && pathname === '/api/v1/jobs') {
        const body = await readJsonBody(req, this.maxBodyBytes);
        return sendJson(res, 201, this.submitJob(body));
      }

      match = pathname.match(/^\/api\/v1\/jobs\/([^/]+)\/results$/);
      if (method === 'GET' && match) {
        const jobId = decodeURIComponent(match[1]);
        return sendJson(res, 200, this.getJobResults(jobId));
      }

      match = pathname.match(/^\/api\/v1\/jobs\/([^/]+)$/);
      if (method === 'GET' && match) {
        const jobId = decodeURIComponent(match[1]);
        const includeTasks = url.searchParams.get('includeTasks') === 'true' || url.searchParams.get('includeTasks') === '1';
        return sendJson(res, 200, this.getJobSummary(jobId, { includeTasks }));
      }

      match = pathname.match(/^\/api\/v1\/tasks\/([^/]+)\/complete$/);
      if (method === 'POST' && match) {
        const taskId = decodeURIComponent(match[1]);
        const body = await readJsonBody(req, this.maxBodyBytes);
        return sendJson(res, 200, this.completeTask(taskId, body));
      }

      match = pathname.match(/^\/api\/v1\/tasks\/([^/]+)\/fail$/);
      if (method === 'POST' && match) {
        const taskId = decodeURIComponent(match[1]);
        const body = await readJsonBody(req, this.maxBodyBytes);
        return sendJson(res, 200, this.failTask(taskId, body));
      }

      return sendJson(res, 404, {
        error: 'NOT_FOUND',
        message: `No route for ${method} ${pathname}`,
      });
    } catch (err) {
      if (err instanceof ClusterSchedulerError) {
        return sendJson(res, err.statusCode, {
          error: err.code,
          message: err.message,
          ...(err.details ? err.details : {}),
        });
      }
      return sendJson(res, 500, {
        error: 'INTERNAL_ERROR',
        message: err?.message || 'Unexpected coordinator error',
      });
    }
  }
}
