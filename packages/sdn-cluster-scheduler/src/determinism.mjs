/**
 * Deterministic shard seeding, canonical campaign aggregation, sequential
 * reference runner, and zero-dependency compiled WebAssembly transform kernel
 * for CAP-274 (sdn-cluster-scheduler).
 *
 * Pure generic compute primitives — zero orbital physics.
 */

import crypto from 'node:crypto';
import { performance } from 'node:perf_hooks';

export class ClusterSchedulerError extends Error {
  constructor(code, message, { statusCode = 400, details = null } = {}) {
    super(message);
    this.name = 'ClusterSchedulerError';
    this.code = code;
    this.statusCode = statusCode;
    this.details = details;
  }
}

export function toBuffer(value, label = 'bytes') {
  if (Buffer.isBuffer(value)) {
    return value;
  }
  if (value instanceof Uint8Array) {
    return Buffer.from(value.buffer, value.byteOffset, value.byteLength);
  }
  if (value instanceof ArrayBuffer) {
    return Buffer.from(value);
  }
  if (typeof value === 'string') {
    return Buffer.from(value, 'utf8');
  }
  throw new ClusterSchedulerError('INVALID_BYTES', `${label} must be a Buffer, Uint8Array, ArrayBuffer, or string`);
}

export function computePayloadSha256(bytes) {
  const buf = Buffer.isBuffer(bytes)
    ? bytes
    : bytes instanceof Uint8Array
      ? Buffer.from(bytes.buffer, bytes.byteOffset, bytes.byteLength)
      : toBuffer(bytes, 'payload');
  return crypto.createHash('sha256').update(buf).digest('hex');
}

/**
 * Derives a deterministic 32-byte shard seed:
 *   SHA-256(uint32BE(len(jobSeed)) || jobSeedBytes || uint64BE(taskIndex))
 */
export function deriveDeterministicShardSeedBytes(jobSeed, taskIndex) {
  if (!Number.isInteger(taskIndex) || taskIndex < 0) {
    throw new ClusterSchedulerError('INVALID_TASK_INDEX', `taskIndex must be a non-negative integer, got ${taskIndex}`);
  }
  const seedBytes = toBuffer(jobSeed ?? '', 'jobSeed');
  const lenBuf = Buffer.allocUnsafe(4);
  lenBuf.writeUInt32BE(seedBytes.length, 0);
  const idxBuf = Buffer.allocUnsafe(8);
  idxBuf.writeBigUInt64BE(BigInt(taskIndex), 0);

  return crypto
    .createHash('sha256')
    .update(lenBuf)
    .update(seedBytes)
    .update(idxBuf)
    .digest();
}

/**
 * Derives a deterministic 64-character lowercase hex shard seed for (jobSeed, taskIndex).
 */
export function deriveDeterministicShardSeed(jobSeed, taskIndex) {
  return deriveDeterministicShardSeedBytes(jobSeed, taskIndex).toString('hex');
}

function normalizeCanonicalResultEntries(items) {
  if (!Array.isArray(items)) {
    throw new ClusterSchedulerError('INVALID_RESULTS', 'Campaign results must be an array');
  }

  const normalized = items.map((item, arrayIdx) => {
    if (Buffer.isBuffer(item) || item instanceof Uint8Array || item instanceof ArrayBuffer) {
      return {
        taskIndex: arrayIdx,
        outputBytes: toBuffer(item, `results[${arrayIdx}]`),
      };
    }
    if (!item || typeof item !== 'object') {
      throw new ClusterSchedulerError('INVALID_RESULT_ENTRY', `Invalid result entry at position ${arrayIdx}`);
    }
    const taskIndex = Number.isInteger(item.taskIndex) ? item.taskIndex : arrayIdx;
    if (!Number.isInteger(taskIndex) || taskIndex < 0) {
      throw new ClusterSchedulerError('INVALID_TASK_INDEX', `Invalid taskIndex at position ${arrayIdx}`);
    }
    let outputBytes;
    if (item.outputBytes !== undefined && item.outputBytes !== null) {
      outputBytes = toBuffer(item.outputBytes, `results[${arrayIdx}].outputBytes`);
    } else if (typeof item.outputBase64 === 'string') {
      outputBytes = Buffer.from(item.outputBase64, 'base64');
    } else if (item.payload !== undefined && item.payload !== null) {
      outputBytes = toBuffer(item.payload, `results[${arrayIdx}].payload`);
    } else {
      throw new ClusterSchedulerError('MISSING_RESULT_PAYLOAD', `Result entry for taskIndex=${taskIndex} has no payload`);
    }
    return { taskIndex, outputBytes };
  });

  normalized.sort((a, b) => a.taskIndex - b.taskIndex);

  for (let i = 0; i < normalized.length; i += 1) {
    if (normalized[i].taskIndex !== i) {
      throw new ClusterSchedulerError(
        'INCOMPLETE_CAMPAIGN_RESULTS',
        `Expected contiguous canonical taskIndex ${i}, found ${normalized[i].taskIndex}`,
      );
    }
  }

  return normalized;
}

const CAMPAIGN_DIGEST_DOMAIN = Buffer.from('sdn-cluster-campaign:v1\0', 'utf8');

/**
 * Computes the canonical order-preserving SHA-256 campaign digest strictly in
 * taskIndex order 0..N-1 regardless of arrival/completion order.
 */
export function computeCanonicalCampaignDigest(items) {
  const ordered = normalizeCanonicalResultEntries(items);
  const hash = crypto.createHash('sha256');
  hash.update(CAMPAIGN_DIGEST_DOMAIN);

  const countBuf = Buffer.allocUnsafe(4);
  countBuf.writeUInt32BE(ordered.length, 0);
  hash.update(countBuf);

  const headerBuf = Buffer.allocUnsafe(8);
  for (const entry of ordered) {
    headerBuf.writeUInt32BE(entry.taskIndex, 0);
    headerBuf.writeUInt32BE(entry.outputBytes.length, 4);
    hash.update(headerBuf);
    hash.update(entry.outputBytes);
  }

  return hash.digest('hex');
}

/**
 * Concatenates task output bytes strictly in canonical taskIndex order 0..N-1.
 */
export function assembleCanonicalCampaignBytes(items) {
  const ordered = normalizeCanonicalResultEntries(items);
  return Buffer.concat(ordered.map((entry) => entry.outputBytes));
}

// ---------------------------------------------------------------------------
// Minimal Zero-Dependency Compiled WebAssembly Deterministic Compute Kernel
// ---------------------------------------------------------------------------

function encodeUleb128(value) {
  let v = value >>> 0;
  const out = [];
  do {
    let byte = v & 0x7f;
    v >>>= 7;
    if (v !== 0) byte |= 0x80;
    out.push(byte);
  } while (v !== 0);
  return out;
}

function encodeSleb128BigInt(value) {
  // Signed LEB128 for 64-bit WebAssembly i64.const (interprets unsigned bit pattern as signed int64).
  let v = BigInt.asIntN(64, BigInt(value));
  const out = [];
  while (true) {
    const byte = Number(v & 0x7fn);
    v >>= 7n;
    const signBit = (byte & 0x40) !== 0;
    if ((v === 0n && !signBit) || (v === -1n && signBit)) {
      out.push(byte);
      break;
    }
    out.push(byte | 0x80);
  }
  return out;
}

function encodeSection(sectionId, payloadBytes) {
  return [sectionId, ...encodeUleb128(payloadBytes.length), ...payloadBytes];
}

function encodeString(str) {
  const bytes = [...Buffer.from(str, 'utf8')];
  return [...encodeUleb128(bytes.length), ...bytes];
}

let cachedSweepWasmBytes = null;

/**
 * Builds a valid WebAssembly 1.0 module exporting:
 *   - memory (min 2 pages, max 16 pages)
 *   - transform(ptr: i32, len: i32, seedLo: i32, seedHi: i32, rounds: i32) -> i32
 *
 * Performs pure deterministic 64-bit SplitMix64 absorption, configurable mixing
 * rounds, and in-place byte stream transformation over WASM linear memory.
 */
export function buildDeterministicSweepWasm() {
  if (cachedSweepWasmBytes) {
    return new Uint8Array(cachedSweepWasmBytes);
  }

  // Constants (SplitMix64 standard Weyl increment & Murmur/Stafford mix multipliers)
  const C_GAMMA = 0x9e3779b97f4a7c15n;
  const C_MUL1 = 0xbf58476d1ce4e5b9n;
  const C_MUL2 = 0x94d049bb133111ebn;

  // Section 1: Type section — 1 function signature: (i32, i32, i32, i32, i32) -> (i32)
  const typeSection = encodeSection(1, [
    1, // count = 1
    0x60, // func
    5, 0x7f, 0x7f, 0x7f, 0x7f, 0x7f, // 5 x i32 params
    1, 0x7f, // 1 x i32 result
  ]);

  // Section 3: Function section — 1 function using type index 0
  const funcSection = encodeSection(3, [1, 0]);

  // Section 5: Memory section — 1 memory with min=2 pages, max=16 pages
  const memSection = encodeSection(5, [
    1, // count = 1
    0x01, // flags: has max
    2, // min 2 pages (128 KiB)
    16, // max 16 pages (1 MiB)
  ]);

  // Section 7: Export section — "memory" (mem 0) and "transform" (func 0)
  const exportSection = encodeSection(7, [
    2, // count = 2
    ...encodeString('memory'), 0x02, 0x00,
    ...encodeString('transform'), 0x00, 0x00,
  ]);

  // Params: 0=ptr(i32), 1=len(i32), 2=seedLo(i32), 3=seedHi(i32), 4=rounds(i32)
  // Locals: 5=i(i32), 6=s(i64), 7=z(i64)
  const locals = [
    2, // 2 local declaration groups
    1, 0x7f, // 1 x i32 (local 5: i)
    2, 0x7e, // 2 x i64 (local 6: s, local 7: z)
  ];

  // Helper snippet: SplitMix64 one round on local 6 (s), result placed in local 7 (z)
  const splitMixIntoZ = [
    // s = s + C_GAMMA
    0x20, 6, // local.get 6
    0x42, ...encodeSleb128BigInt(C_GAMMA), // i64.const C_GAMMA
    0x7c, // i64.add
    0x22, 6, // local.tee 6
    0x21, 7, // local.set 7 (z = s)

    // z = (z ^ (z >>> 30)) * C_MUL1
    0x20, 7,
    0x20, 7,
    0x42, 30, // i64.const 30
    0x88, // i64.shr_u
    0x85, // i64.xor
    0x42, ...encodeSleb128BigInt(C_MUL1),
    0x7e, // i64.mul
    0x21, 7,

    // z = (z ^ (z >>> 27)) * C_MUL2
    0x20, 7,
    0x20, 7,
    0x42, 27,
    0x88, // i64.shr_u
    0x85, // i64.xor
    0x42, ...encodeSleb128BigInt(C_MUL2),
    0x7e, // i64.mul
    0x21, 7,

    // z = z ^ (z >>> 31)
    0x20, 7,
    0x20, 7,
    0x42, 31,
    0x88, // i64.shr_u
    0x85, // i64.xor
    0x21, 7,
  ];

  const bodyInstrs = [
    // s = (i64.extend_i32_u(seedHi) << 32) | i64.extend_i32_u(seedLo)
    0x20, 3, // local.get 3 (seedHi)
    0xad, // i64.extend_i32_u
    0x42, 32, // i64.const 32
    0x86, // i64.shl
    0x20, 2, // local.get 2 (seedLo)
    0xad, // i64.extend_i32_u
    0x84, // i64.or
    0x21, 6, // local.set 6 (s)

    // Loop 1: absorb input buffer mem[ptr .. ptr+len-1] into state s
    0x41, 0, // i32.const 0
    0x21, 5, // local.set 5 (i = 0)
    0x02, 0x40, // block
    0x03, 0x40, // loop
    0x20, 5, // local.get 5 (i)
    0x20, 1, // local.get 1 (len)
    0x4f, // i32.ge_u
    0x0d, 1, // br_if 1 (exit block)

    // s = (s ^ i64.load8_u(ptr + i)) * C_GAMMA
    0x20, 6, // local.get 6 (s)
    0x20, 0, // local.get 0 (ptr)
    0x20, 5, // local.get 5 (i)
    0x6a, // i32.add
    0x31, 0x00, 0x00, // i64.load8_u align=0 offset=0
    0x85, // i64.xor
    0x42, ...encodeSleb128BigInt(C_GAMMA),
    0x7e, // i64.mul
    0x22, 6, // local.tee 6
    0x20, 6,
    0x42, 30,
    0x88, // i64.shr_u
    0x85, // i64.xor
    0x21, 6, // local.set 6

    // i = i + 1
    0x20, 5,
    0x41, 1,
    0x6a, // i32.add
    0x21, 5,
    0x0c, 0, // br 0 (continue loop)
    0x0b, // end loop
    0x0b, // end block

    // Loop 2: run `rounds` SplitMix64 mixing rounds updating s = z
    0x41, 0,
    0x21, 5, // i = 0
    0x02, 0x40, // block
    0x03, 0x40, // loop
    0x20, 5,
    0x20, 4, // rounds
    0x4f, // i32.ge_u
    0x0d, 1, // br_if 1

    ...splitMixIntoZ,
    0x20, 7, // s = z
    0x21, 6,

    0x20, 5,
    0x41, 1,
    0x6a,
    0x21, 5,
    0x0c, 0,
    0x0b, // end loop
    0x0b, // end block

    // Loop 3: transform output buffer in-place mem[ptr + i] ^= lowByte(z)
    0x41, 0,
    0x21, 5, // i = 0
    0x02, 0x40, // block
    0x03, 0x40, // loop
    0x20, 5,
    0x20, 1, // len
    0x4f, // i32.ge_u
    0x0d, 1, // br_if 1

    ...splitMixIntoZ,

    // mem[ptr + i] = i32.load8_u(ptr + i) ^ i32.wrap_i64(z)
    0x20, 0,
    0x20, 5,
    0x6a, // addr = ptr + i
    0x20, 0,
    0x20, 5,
    0x6a,
    0x2d, 0x00, 0x00, // i32.load8_u
    0x20, 7,
    0xa7, // i32.wrap_i64
    0x73, // i32.xor
    0x3a, 0x00, 0x00, // i32.store8

    0x20, 5,
    0x41, 1,
    0x6a,
    0x21, 5,
    0x0c, 0,
    0x0b, // end loop
    0x0b, // end block

    // Return i32.wrap_i64(s)
    0x20, 6,
    0xa7, // i32.wrap_i64
    0x0b, // end func
  ];

  const funcBody = [...locals, ...bodyInstrs];
  const codeSection = encodeSection(10, [
    1, // 1 function body
    ...encodeUleb128(funcBody.length),
    ...funcBody,
  ]);

  const bytes = new Uint8Array([
    0x00, 0x61, 0x73, 0x6d, // \0asm
    0x01, 0x00, 0x00, 0x00, // version 1
    ...typeSection,
    ...funcSection,
    ...memSection,
    ...exportSection,
    ...codeSection,
  ]);

  if (!WebAssembly.validate(bytes)) {
    throw new ClusterSchedulerError('WASM_BUILD_FAILED', 'Generated deterministic sweep WASM failed validation');
  }

  cachedSweepWasmBytes = bytes;
  return new Uint8Array(bytes);
}

/**
 * Executes the compiled deterministic sweep WASM instance over input bytes + shardSeed + rounds.
 * Returns transformed bytes concatenated with the 4-byte LE checksum returned by WASM.
 */
export function executeWasmSweepTransform(wasmInstance, { payloadBytes, shardSeed, rounds = 10_000 }) {
  const input = toBuffer(payloadBytes ?? Buffer.alloc(0), 'payloadBytes');
  const seedBytes = typeof shardSeed === 'string' && /^[0-9a-f]{16,}$/i.test(shardSeed)
    ? Buffer.from(shardSeed.slice(0, 16), 'hex')
    : crypto.createHash('sha256').update(toBuffer(shardSeed ?? '', 'shardSeed')).digest().subarray(0, 8);

  const seedLo = seedBytes.readUInt32LE(0);
  const seedHi = seedBytes.readUInt32LE(4);
  const effectiveRounds = Number.isInteger(rounds) && rounds >= 0 ? rounds : 10_000;

  const { memory, transform } = wasmInstance.exports;
  if (!(memory instanceof WebAssembly.Memory) || typeof transform !== 'function') {
    throw new ClusterSchedulerError('INVALID_WASM_INSTANCE', 'WASM instance must export memory and transform()');
  }

  if (input.length > memory.buffer.byteLength) {
    const neededPages = Math.ceil((input.length - memory.buffer.byteLength) / 65536);
    memory.grow(neededPages);
  }

  const memView = new Uint8Array(memory.buffer);
  memView.set(input, 0);

  const checksum = transform(0, input.length, seedLo, seedHi, effectiveRounds) >>> 0;

  const out = Buffer.allocUnsafe(input.length + 4);
  out.set(new Uint8Array(memory.buffer, 0, input.length), 0);
  out.writeUInt32LE(checksum, input.length);
  return out;
}

/**
 * Executes a deterministic campaign sequentially on the local thread (0..N-1)
 * as the ground-truth reference for multi-server bit-identical verification.
 */
export async function runLocalSequentialReference({
  jobSeed,
  tasks,
  handler,
  context = {},
}) {
  if (!Array.isArray(tasks) || tasks.length === 0) {
    throw new ClusterSchedulerError('INVALID_JOB', 'tasks must be a non-empty array');
  }
  if (typeof handler !== 'function') {
    throw new ClusterSchedulerError('INVALID_HANDLER', 'handler must be a function');
  }

  const startMs = performance.now();
  const results = [];

  for (let i = 0; i < tasks.length; i += 1) {
    const taskSpec = tasks[i] || {};
    const taskIndex = Number.isInteger(taskSpec.taskIndex) ? taskSpec.taskIndex : i;
    if (taskIndex !== i) {
      throw new ClusterSchedulerError('INVALID_TASK_INDEX', `Sequential reference expects taskIndex=${i}, got ${taskIndex}`);
    }
    const shardSeed = deriveDeterministicShardSeed(jobSeed, taskIndex);
    const payloadBytes = taskSpec.payloadBytes !== undefined
      ? toBuffer(taskSpec.payloadBytes, `tasks[${i}].payloadBytes`)
      : typeof taskSpec.payloadBase64 === 'string'
        ? Buffer.from(taskSpec.payloadBase64, 'base64')
        : Buffer.alloc(0);

    const rawOut = await handler({
      taskIndex,
      shardSeed,
      payloadBytes,
      params: taskSpec.params || {},
      handlerName: taskSpec.handlerName || 'default',
      requirements: taskSpec.requirements || {},
      jobSeed,
      context,
    });

    const outputBytes = rawOut && typeof rawOut === 'object' && !Buffer.isBuffer(rawOut) && !(rawOut instanceof Uint8Array)
      ? toBuffer(rawOut.outputBytes, `output[${i}]`)
      : toBuffer(rawOut, `output[${i}]`);

    const payloadSha256 = computePayloadSha256(outputBytes);
    results.push({
      taskIndex,
      shardSeed,
      outputBytes,
      outputBase64: outputBytes.toString('base64'),
      payloadSha256,
    });
  }

  const durationMs = performance.now() - startMs;
  const aggregatedBytes = assembleCanonicalCampaignBytes(results);
  const campaignDigest = computeCanonicalCampaignDigest(results);

  return {
    jobSeed,
    taskCount: tasks.length,
    results,
    aggregatedBytes,
    campaignDigest,
    durationMs,
  };
}
