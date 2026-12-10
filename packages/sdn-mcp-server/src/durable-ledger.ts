/**
 * Durable Execution Ledger & Content-Bound Bounded Approval Grants.
 *
 * Persists scenario execution states (`queued` -> `running` -> `completed` | `failed`),
 * idempotency keys, and SHA-256 content-bound approval grants (with TTL expiry and
 * bounded maxUses) to an atomic O_NOFOLLOW JSONL + snapshot store.
 */
import crypto from "node:crypto";
import fs from "node:fs";
import fsp from "node:fs/promises";
import path from "node:path";

const O_NOFOLLOW = fs.constants.O_NOFOLLOW ?? 0;
const SHA256_HEX_RE = /^[0-9a-f]{64}$/;
const MAX_TTL_SECONDS = 86_400; // 24 hours max bounded grant lifetime
const MAX_GRANT_USES = 1_000;

export type RunStatus = "queued" | "running" | "completed" | "failed";

export interface ApprovalGrant {
  grantId: string;
  contentSha256: string;
  scope: string;
  issuedAt: string;
  expiresAt: string;
  ttlSeconds: number;
  maxUses: number;
  usedCount: number;
  issuedBy: string;
  metadata?: Record<string, unknown>;
  grantDigest: string;
}

export interface IssueGrantRequest {
  contentSha256: string;
  scope?: string;
  ttlSeconds?: number;
  maxUses?: number;
  issuedBy?: string;
  metadata?: Record<string, unknown>;
}

export interface ConsumeGrantResult {
  ok: true;
  grantId: string;
  contentSha256: string;
  scope: string;
  usedCount: number;
  remainingUses: number;
  consumedAt: string;
}

export interface DurableRunRecord {
  runId: string;
  idempotencyKey?: string;
  scenarioId: string;
  scenarioDigest: string;
  grantId: string;
  status: RunStatus;
  createdAt: string;
  startedAt?: string;
  finishedAt?: string;
  runDir?: string;
  receiptDigest?: string;
  deterministicDigest?: string;
  receipt?: Record<string, unknown>;
  ingestedSeries?: Array<Record<string, unknown>>;
  error?: string;
}

export class LedgerError extends Error {
  readonly code: string;
  constructor(code: string, message: string) {
    super(message);
    this.name = "LedgerError";
    this.code = code;
  }
}

function sha256Hex(input: string | Uint8Array): string {
  return crypto.createHash("sha256").update(input).digest("hex");
}

function canonicalJson(value: unknown): string {
  if (value === null || typeof value !== "object") return JSON.stringify(value);
  if (Array.isArray(value)) {
    return `[${value.map((v) => (v === undefined ? "null" : canonicalJson(v))).join(",")}]`;
  }
  const rec = value as Record<string, unknown>;
  const keys = Object.keys(rec)
    .filter((k) => rec[k] !== undefined)
    .sort();
  return `{${keys.map((k) => `${JSON.stringify(k)}:${canonicalJson(rec[k])}`).join(",")}}`;
}

function assertNotSymlinkSync(targetPath: string): void {
  try {
    const st = fs.lstatSync(targetPath);
    if (st.isSymbolicLink()) {
      throw new LedgerError("SYMLINK_REFUSED", `Refusing symbolic link path: ${targetPath}`);
    }
  } catch (err) {
    if (err instanceof LedgerError) throw err;
    const code = (err as NodeJS.ErrnoException)?.code;
    if (code !== "ENOENT") throw err;
  }
}

async function atomicWriteNoFollow(filePath: string, content: string): Promise<void> {
  const resolved = path.resolve(filePath);
  const dir = path.dirname(resolved);
  await fsp.mkdir(dir, { recursive: true, mode: 0o700 });
  assertNotSymlinkSync(dir);
  assertNotSymlinkSync(resolved);

  const tmpPath = path.join(dir, `.tmp-${process.pid}-${crypto.randomBytes(8).toString("hex")}`);
  let fh: fsp.FileHandle | null = null;
  try {
    fh = await fsp.open(
      tmpPath,
      fs.constants.O_WRONLY | fs.constants.O_CREAT | fs.constants.O_EXCL | O_NOFOLLOW,
      0o600,
    );
    await fh.writeFile(content, "utf8");
    await fh.sync();
    await fh.close();
    fh = null;
    assertNotSymlinkSync(resolved);
    await fsp.rename(tmpPath, resolved);
  } catch (err) {
    if (fh) await fh.close().catch(() => {});
    await fsp.unlink(tmpPath).catch(() => {});
    throw err;
  }
}

async function appendJsonlNoFollow(filePath: string, entry: Record<string, unknown>): Promise<void> {
  const resolved = path.resolve(filePath);
  const dir = path.dirname(resolved);
  await fsp.mkdir(dir, { recursive: true, mode: 0o700 });
  assertNotSymlinkSync(dir);
  assertNotSymlinkSync(resolved);

  let fh: fsp.FileHandle | null = null;
  try {
    fh = await fsp.open(
      resolved,
      fs.constants.O_WRONLY | fs.constants.O_CREAT | fs.constants.O_APPEND | O_NOFOLLOW,
      0o600,
    );
    await fh.writeFile(`${JSON.stringify(entry)}\n`, "utf8");
    await fh.sync();
  } finally {
    if (fh) await fh.close();
  }
}

export class DurableOperationLedger {
  readonly stateDir: string;
  readonly ledgerPath: string;
  readonly snapshotPath: string;

  private readonly grants = new Map<string, ApprovalGrant>();
  private readonly runs = new Map<string, DurableRunRecord>();
  private readonly idempotencyIndex = new Map<string, string>();
  private readonly nowFn: () => number;

  constructor(stateDir: string, options: { nowFn?: () => number } = {}) {
    this.stateDir = path.resolve(stateDir);
    this.ledgerPath = path.join(this.stateDir, "durable-ledger.jsonl");
    this.snapshotPath = path.join(this.stateDir, "durable-ledger-state.json");
    this.nowFn = options.nowFn ?? (() => Date.now());
    this.loadSync();
  }

  /** Reload grants and durable run states from disk. */
  loadSync(): void {
    this.grants.clear();
    this.runs.clear();
    this.idempotencyIndex.clear();

    if (fs.existsSync(this.snapshotPath)) {
      assertNotSymlinkSync(this.snapshotPath);
      const fd = fs.openSync(this.snapshotPath, fs.constants.O_RDONLY | O_NOFOLLOW);
      try {
        const raw = fs.readFileSync(fd, "utf8");
        const parsed = JSON.parse(raw) as {
          grants?: ApprovalGrant[];
          runs?: DurableRunRecord[];
        };
        for (const g of parsed.grants ?? []) {
          this.grants.set(g.grantId, g);
        }
        for (const r of parsed.runs ?? []) {
          this.runs.set(r.runId, r);
          if (r.idempotencyKey) {
            this.idempotencyIndex.set(r.idempotencyKey, r.runId);
          }
        }
      } finally {
        fs.closeSync(fd);
      }
      return;
    }

    if (fs.existsSync(this.ledgerPath)) {
      assertNotSymlinkSync(this.ledgerPath);
      const fd = fs.openSync(this.ledgerPath, fs.constants.O_RDONLY | O_NOFOLLOW);
      try {
        const lines = fs.readFileSync(fd, "utf8").split("\n").filter(Boolean);
        for (const line of lines) {
          const ev = JSON.parse(line) as { event: string; grant?: ApprovalGrant; run?: DurableRunRecord };
          if (ev.grant) this.grants.set(ev.grant.grantId, ev.grant);
          if (ev.run) {
            this.runs.set(ev.run.runId, ev.run);
            if (ev.run.idempotencyKey) this.idempotencyIndex.set(ev.run.idempotencyKey, ev.run.runId);
          }
        }
      } finally {
        fs.closeSync(fd);
      }
    }
  }

  private async persist(event: string, detail: Record<string, unknown>): Promise<void> {
    const entry = {
      timestampUtc: new Date(this.nowFn()).toISOString(),
      event,
      ...detail,
    };
    await appendJsonlNoFollow(this.ledgerPath, entry);
    const snapshot = {
      schemaVersion: "sdn-durable-ledger/v1",
      updatedAt: entry.timestampUtc,
      grants: [...this.grants.values()],
      runs: [...this.runs.values()],
    };
    await atomicWriteNoFollow(this.snapshotPath, `${JSON.stringify(snapshot, null, 2)}\n`);
  }

  // ---- Content-Bound Bounded Approval Grants ------------------------------

  async issueApprovalGrant(req: IssueGrantRequest): Promise<ApprovalGrant & { remainingUses: number }> {
    const contentSha256 = String(req.contentSha256 ?? "").trim().toLowerCase();
    if (!SHA256_HEX_RE.test(contentSha256)) {
      throw new LedgerError(
        "INVALID_CONTENT_DIGEST",
        `contentSha256 must be a 64-character lowercase hex SHA-256 digest, got ${JSON.stringify(req.contentSha256)}`,
      );
    }

    const scope = (req.scope ?? "scenario:run").trim();
    if (!scope) {
      throw new LedgerError("INVALID_SCOPE", "Approval grant scope must be non-empty.");
    }

    const ttlSeconds = req.ttlSeconds ?? 300;
    if (!Number.isFinite(ttlSeconds) || ttlSeconds <= 0 || ttlSeconds > MAX_TTL_SECONDS) {
      throw new LedgerError(
        "INVALID_TTL",
        `ttlSeconds must be in (0, ${MAX_TTL_SECONDS}], got ${ttlSeconds}`,
      );
    }

    const maxUses = req.maxUses ?? 1;
    if (!Number.isInteger(maxUses) || maxUses < 1 || maxUses > MAX_GRANT_USES) {
      throw new LedgerError(
        "INVALID_MAX_USES",
        `maxUses must be an integer in [1, ${MAX_GRANT_USES}], got ${maxUses}`,
      );
    }

    const nowMs = this.nowFn();
    const issuedAt = new Date(nowMs).toISOString();
    const expiresAt = new Date(nowMs + ttlSeconds * 1000).toISOString();
    const grantId = `grant_${crypto.randomBytes(12).toString("hex")}`;

    const body = {
      grantId,
      contentSha256,
      scope,
      issuedAt,
      expiresAt,
      ttlSeconds,
      maxUses,
      issuedBy: req.issuedBy ?? "operator",
      ...(req.metadata ? { metadata: req.metadata } : {}),
    };
    const grant: ApprovalGrant = {
      ...body,
      usedCount: 0,
      grantDigest: sha256Hex(canonicalJson(body)),
    };

    this.grants.set(grantId, grant);
    await this.persist("GRANT_ISSUED", { grant });
    return { ...grant, remainingUses: grant.maxUses - grant.usedCount };
  }

  getApprovalGrant(grantId: string): (ApprovalGrant & { remainingUses: number; expired: boolean }) | null {
    const g = this.grants.get(grantId);
    if (!g) return null;
    const expired = this.nowFn() > Date.parse(g.expiresAt);
    return {
      ...g,
      remainingUses: Math.max(0, g.maxUses - g.usedCount),
      expired,
    };
  }

  async consumeApprovalGrant(
    grantId: string,
    contentSha256: string,
    expectedScope?: string,
  ): Promise<ConsumeGrantResult> {
    if (!grantId || typeof grantId !== "string") {
      throw new LedgerError("GRANT_REQUIRED", "An explicit content-bound approval grantId is required.");
    }
    const grant = this.grants.get(grantId);
    if (!grant) {
      throw new LedgerError("GRANT_NOT_FOUND", `Approval grant "${grantId}" does not exist.`);
    }

    const normalizedDigest = String(contentSha256 ?? "").trim().toLowerCase();
    if (!SHA256_HEX_RE.test(normalizedDigest)) {
      throw new LedgerError(
        "INVALID_CONTENT_DIGEST",
        `Cannot verify grant against invalid SHA-256 digest: ${JSON.stringify(contentSha256)}`,
      );
    }

    // Constant-time digest comparison
    const expectedBuf = Buffer.from(grant.contentSha256, "hex");
    const actualBuf = Buffer.from(normalizedDigest, "hex");
    if (expectedBuf.length !== actualBuf.length || !crypto.timingSafeEqual(expectedBuf, actualBuf)) {
      throw new LedgerError(
        "GRANT_DIGEST_MISMATCH",
        `Approval grant "${grantId}" is bound to SHA-256 ${grant.contentSha256}, refusing mismatched content ${normalizedDigest}.`,
      );
    }

    if (expectedScope && grant.scope !== expectedScope) {
      throw new LedgerError(
        "GRANT_SCOPE_MISMATCH",
        `Approval grant "${grantId}" is scoped to "${grant.scope}", refusing "${expectedScope}".`,
      );
    }

    const nowMs = this.nowFn();
    if (nowMs > Date.parse(grant.expiresAt)) {
      throw new LedgerError(
        "GRANT_EXPIRED",
        `Approval grant "${grantId}" expired at ${grant.expiresAt}.`,
      );
    }

    if (grant.usedCount >= grant.maxUses) {
      throw new LedgerError(
        "GRANT_EXHAUSTED",
        `Approval grant "${grantId}" has exhausted its bounded uses (${grant.usedCount}/${grant.maxUses}).`,
      );
    }

    grant.usedCount += 1;
    const consumedAt = new Date(nowMs).toISOString();
    await this.persist("GRANT_CONSUMED", {
      grant,
      consumedAt,
      contentSha256: normalizedDigest,
    });

    return {
      ok: true,
      grantId: grant.grantId,
      contentSha256: grant.contentSha256,
      scope: grant.scope,
      usedCount: grant.usedCount,
      remainingUses: grant.maxUses - grant.usedCount,
      consumedAt,
    };
  }

  // ---- Durable Run Tracking & Idempotency ---------------------------------

  findRunByIdempotencyKey(idempotencyKey: string, scenarioDigest: string): DurableRunRecord | null {
    const existingId = this.idempotencyIndex.get(idempotencyKey);
    if (!existingId) return null;
    const run = this.runs.get(existingId);
    if (!run) return null;
    if (run.scenarioDigest !== scenarioDigest) {
      throw new LedgerError(
        "IDEMPOTENCY_CONFLICT",
        `Idempotency key "${idempotencyKey}" is already bound to scenario digest ${run.scenarioDigest}, refusing different digest ${scenarioDigest}.`,
      );
    }
    return { ...run };
  }

  async createRun(params: {
    scenarioId: string;
    scenarioDigest: string;
    grantId: string;
    idempotencyKey?: string;
    runDir?: string;
  }): Promise<DurableRunRecord> {
    if (params.idempotencyKey) {
      const existing = this.findRunByIdempotencyKey(params.idempotencyKey, params.scenarioDigest);
      if (existing) return existing;
    }

    const runId = `run_${crypto.randomBytes(10).toString("hex")}`;
    const record: DurableRunRecord = {
      runId,
      ...(params.idempotencyKey ? { idempotencyKey: params.idempotencyKey } : {}),
      scenarioId: params.scenarioId,
      scenarioDigest: params.scenarioDigest,
      grantId: params.grantId,
      status: "queued",
      createdAt: new Date(this.nowFn()).toISOString(),
      ...(params.runDir ? { runDir: params.runDir } : {}),
    };

    this.runs.set(runId, record);
    if (record.idempotencyKey) {
      this.idempotencyIndex.set(record.idempotencyKey, runId);
    }
    await this.persist("RUN_QUEUED", { run: record });
    return { ...record };
  }

  async transitionRun(
    runId: string,
    status: RunStatus,
    patch: Partial<DurableRunRecord> = {},
  ): Promise<DurableRunRecord> {
    const record = this.runs.get(runId);
    if (!record) {
      throw new LedgerError("RUN_NOT_FOUND", `Durable run "${runId}" not found.`);
    }
    const nowIso = new Date(this.nowFn()).toISOString();
    record.status = status;
    if (status === "running" && !record.startedAt) {
      record.startedAt = nowIso;
    }
    if ((status === "completed" || status === "failed") && !record.finishedAt) {
      record.finishedAt = nowIso;
    }
    Object.assign(record, patch, { runId: record.runId, status });
    await this.persist(`RUN_${status.toUpperCase()}`, { run: record });
    return { ...record };
  }

  getRun(runId: string): DurableRunRecord | null {
    const r = this.runs.get(runId);
    return r ? { ...r } : null;
  }

  listRuns(): DurableRunRecord[] {
    return [...this.runs.values()].map((r) => ({ ...r }));
  }
}
