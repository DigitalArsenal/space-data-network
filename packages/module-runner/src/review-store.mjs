/**
 * Persisted-Run Scientific Review Store, Read-Only Saved Query Registry,
 * Digest-Bound Evidence Queries (0-324 exact decimal truncation), Study
 * Lifecycle & Tamper-Evident Replay Verification, and Portable Review Slices.
 *
 * Built on Node's built-in node:sqlite (DatabaseSync) with FlatSQL-compatible
 * content-addressed FlatBuffer shard persistence and O_NOFOLLOW disk hygiene.
 *
 * ZERO JS/TS physics: strictly reads persisted FlatBuffer shards and computes
 * exact decimal summaries/differences with FIPS 180-4 SHA-256 receipts.
 */
import fs from "node:fs";
import path from "node:path";
import { createRequire } from "node:module";
import { pathToFileURL } from "node:url";
import { DatabaseSync } from "node:sqlite";
import { ByteBuffer } from "flatbuffers";

import {
  canonicalDigest,
  canonicalJson,
  ensureDirNoFollow,
  readFileNoFollow,
  sha256Hex,
  writeFileNoFollow,
  writeJsonNoFollow,
} from "./fs-safe.mjs";
import {
  inspectGncFlatBuffer,
  readFlatBufferIdentifier,
} from "./scenario-runner.mjs";

const MAX_DECIMAL_PLACES = 324;
const SHA256_HEX_RE = /^[0-9a-f]{64}$/;

// ---------------------------------------------------------------------------
// Exact decimal parsing, BigInt arithmetic & 0..324 truncation (zero drift)
// ---------------------------------------------------------------------------

/**
 * Parse a decimal string, number, or BigInt into exact normalized components:
 *   value = sign * BigInt(digits) * 10^(-scale)
 */
export function parseExactDecimal(raw) {
  let str;
  if (typeof raw === "bigint") {
    const sign = raw < 0n ? -1 : 1;
    const digits = (raw < 0n ? -raw : raw).toString();
    return { sign, digits, scale: 0 };
  }
  if (typeof raw === "number") {
    if (!Number.isFinite(raw)) {
      throw new RangeError(`Expected finite number for exact decimal, got ${raw}`);
    }
    str = Object.is(raw, -0) ? "0" : String(raw);
  } else if (typeof raw === "string") {
    str = raw.trim();
  } else {
    throw new TypeError(`Unsupported decimal value type: ${typeof raw}`);
  }

  const m = /^([+-])?(?:(\d+)(?:\.(\d*))?|\.(\d+))(?:[eE]([+-]?\d+))?$/.exec(str);
  if (!m) {
    throw new SyntaxError(`Invalid decimal representation: ${JSON.stringify(raw)}`);
  }
  const sign = m[1] === "-" ? -1 : 1;
  const intPart = m[2] ?? "0";
  const fracPart = m[3] ?? m[4] ?? "";
  const exp = m[5] ? Number.parseInt(m[5], 10) : 0;

  let digits = (intPart + fracPart).replace(/^0+/, "");
  if (digits.length === 0) {
    return { sign: 1, digits: "0", scale: 0 };
  }
  let scale = fracPart.length - exp;
  if (scale < 0) {
    digits = digits + "0".repeat(-scale);
    scale = 0;
  }
  // Strip trailing fractional zeros to keep canonical representation compact
  while (scale > 0 && digits.endsWith("0")) {
    digits = digits.slice(0, -1);
    scale -= 1;
  }
  return { sign, digits, scale };
}

/** Format `{ sign, digits, scale }` as an exact plain decimal string. */
export function formatExactDecimal({ sign, digits, scale }) {
  const clean = digits.replace(/^0+/, "") || "0";
  if (clean === "0") return "0";
  const prefix = sign < 0 ? "-" : "";
  if (scale <= 0) {
    return `${prefix}${clean}${"0".repeat(-scale)}`;
  }
  if (clean.length <= scale) {
    return `${prefix}0.${"0".repeat(scale - clean.length)}${clean}`;
  }
  const split = clean.length - scale;
  return `${prefix}${clean.slice(0, split)}.${clean.slice(split)}`;
}

/**
 * Exact truncation toward zero to `decimalPlaces` (0..324) using pure decimal
 * string & BigInt operations — zero floating-point rounding drift.
 */
export function truncateDecimalString(value, decimalPlaces = 6) {
  if (!Number.isInteger(decimalPlaces) || decimalPlaces < 0 || decimalPlaces > MAX_DECIMAL_PLACES) {
    throw new RangeError(
      `decimalPlaces must be an integer in [0, ${MAX_DECIMAL_PLACES}], got ${decimalPlaces}`,
    );
  }
  const { sign, digits, scale } = parseExactDecimal(value);
  let intStr;
  let fracStr;
  if (scale === 0) {
    intStr = digits;
    fracStr = "";
  } else if (digits.length <= scale) {
    intStr = "0";
    fracStr = "0".repeat(scale - digits.length) + digits;
  } else {
    const split = digits.length - scale;
    intStr = digits.slice(0, split);
    fracStr = digits.slice(split);
  }

  let outFrac = "";
  if (decimalPlaces > 0) {
    if (fracStr.length >= decimalPlaces) {
      outFrac = fracStr.slice(0, decimalPlaces);
    } else {
      outFrac = fracStr + "0".repeat(decimalPlaces - fracStr.length);
    }
  }

  const allZero = /^0+$/.test(intStr) && (outFrac.length === 0 || /^0+$/.test(outFrac));
  const prefix = sign < 0 && !allZero ? "-" : "";
  return decimalPlaces === 0 ? `${prefix}${intStr}` : `${prefix}${intStr}.${outFrac}`;
}

/** Exact BigInt subtraction `a - b` returning an exact plain decimal string. */
export function subtractExactDecimals(a, b) {
  const pa = parseExactDecimal(a);
  const pb = parseExactDecimal(b);
  const scale = Math.max(pa.scale, pb.scale);
  const va = BigInt(pa.digits) * (10n ** BigInt(scale - pa.scale)) * BigInt(pa.sign);
  const vb = BigInt(pb.digits) * (10n ** BigInt(scale - pb.scale)) * BigInt(pb.sign);
  const diff = va - vb;
  if (diff === 0n) return "0";
  const sign = diff < 0n ? -1 : 1;
  const absDigits = (diff < 0n ? -diff : diff).toString();
  return formatExactDecimal({ sign, digits: absDigits, scale });
}

/** Exact BigInt comparison of two decimals: returns -1, 0, or 1. */
export function compareExactDecimals(a, b) {
  const pa = parseExactDecimal(a);
  const pb = parseExactDecimal(b);
  const scale = Math.max(pa.scale, pb.scale);
  const va = BigInt(pa.digits) * (10n ** BigInt(scale - pa.scale)) * BigInt(pa.sign);
  const vb = BigInt(pb.digits) * (10n ** BigInt(scale - pb.scale)) * BigInt(pb.sign);
  if (va < vb) return -1;
  if (va > vb) return 1;
  return 0;
}

/** Exact absolute value of a decimal string/number. */
export function absExactDecimal(a) {
  const p = parseExactDecimal(a);
  return formatExactDecimal({ sign: 1, digits: p.digits, scale: p.scale });
}

// ---------------------------------------------------------------------------
// Read-only SQL enforcement
// ---------------------------------------------------------------------------

const FORBIDDEN_SQL_KEYWORDS = new Set([
  "INSERT",
  "UPDATE",
  "DELETE",
  "REPLACE",
  "DROP",
  "ALTER",
  "CREATE",
  "ATTACH",
  "DETACH",
  "PRAGMA",
  "VACUUM",
  "REINDEX",
  "BEGIN",
  "COMMIT",
  "ROLLBACK",
  "SAVEPOINT",
  "RELEASE",
  "TRIGGER",
  "UPSERT",
  "LOAD_EXTENSION",
]);

/**
 * Strip SQL comments and string literals, then enforce a strict single-statement
 * read-only SELECT / WITH / EXPLAIN QUERY PLAN query.
 */
export function assertReadOnlySql(sql) {
  if (typeof sql !== "string" || sql.trim().length === 0) {
    const err = new Error("SQL query must be a non-empty string.");
    err.code = "SQL_READONLY_VIOLATION";
    throw err;
  }

  // Strip single-quoted strings, double-quoted identifiers, line comments, block comments
  const scrubbed = sql
    .replace(/--[^\n]*/g, " ")
    .replace(/\/\*[\s\S]*?\*\//g, " ")
    .replace(/'(?:''|[^'])*'/g, " '' ");

  const trimmed = scrubbed.trim().replace(/;+\s*$/, "");
  if (trimmed.includes(";")) {
    const err = new Error("Multi-statement SQL is forbidden in read-only review queries.");
    err.code = "SQL_READONLY_VIOLATION";
    throw err;
  }

  const tokens = trimmed.match(/[A-Za-z_][A-Za-z0-9_]*/g) ?? [];
  if (tokens.length === 0) {
    const err = new Error("SQL query contains no valid statement.");
    err.code = "SQL_READONLY_VIOLATION";
    throw err;
  }

  const first = tokens[0].toUpperCase();
  if (first !== "SELECT" && first !== "WITH" && first !== "EXPLAIN") {
    const err = new Error(
      `Only read-only SELECT / WITH / EXPLAIN queries are permitted; refused statement starting with "${first}".`,
    );
    err.code = "SQL_READONLY_VIOLATION";
    throw err;
  }

  for (const tok of tokens) {
    const upper = tok.toUpperCase();
    if (FORBIDDEN_SQL_KEYWORDS.has(upper)) {
      const err = new Error(
        `Write/DDL/administrative SQL keyword "${upper}" is forbidden in read-only review queries.`,
      );
      err.code = "SQL_READONLY_VIOLATION";
      throw err;
    }
  }
  return true;
}

// ---------------------------------------------------------------------------
// Lazy SDS $PPS decoder (for auto-extracting typed telemetry series on ingest)
// ---------------------------------------------------------------------------

let cachedPpsClass = null;
async function getPpsDecoder() {
  if (cachedPpsClass) return cachedPpsClass;
  const require = createRequire(import.meta.url);
  const sdsRoot = path.dirname(require.resolve("spacedatastandards.org/package.json"));
  const mod = await import(pathToFileURL(path.join(sdsRoot, "lib/js/PPS/PPS.js")));
  cachedPpsClass = mod.PPS;
  return cachedPpsClass;
}

function toEpochMs(epoch) {
  if (typeof epoch === "number" && Number.isFinite(epoch)) return epoch;
  if (typeof epoch === "string") {
    const ms = Date.parse(epoch);
    if (Number.isFinite(ms)) return ms;
  }
  throw new RangeError(`Invalid epoch value: ${JSON.stringify(epoch)}`);
}

// ---------------------------------------------------------------------------
// ReviewStore class
// ---------------------------------------------------------------------------

const BUILTIN_SAVED_QUERIES = [
  {
    queryId: "runs_overview",
    name: "Runs Overview",
    description: "List all ingested scenario runs with deterministic digests and reference frames.",
    sql: "SELECT run_id, scenario_id, scenario_digest, deterministic_digest, epoch_start, epoch_end, reference_frame, ingested_at FROM runs ORDER BY ingested_at DESC",
  },
  {
    queryId: "shards_inventory",
    name: "Content-Addressed Shards Inventory",
    description: "List content-addressed FlatBuffer shards stored in the review store.",
    sql: "SELECT sha256, run_id, step_id, port_id, role, file_identifier, schema_name, byte_length FROM shards ORDER BY run_id, step_id, port_id",
  },
  {
    queryId: "series_catalog",
    name: "Scientific Series Catalog",
    description: "List all indexed scientific time-series with frame, units, and backing shard digest.",
    sql: "SELECT series_id, run_id, object_id, series_name, frame, units, source_digest, sample_count, epoch_start, epoch_end FROM series_meta ORDER BY series_id",
  },
];

export class ReviewStore {
  constructor(dbPath = ":memory:") {
    this.dbPath = dbPath === ":memory:" ? ":memory:" : path.resolve(dbPath);
    if (this.dbPath !== ":memory:") {
      fs.mkdirSync(path.dirname(this.dbPath), { recursive: true, mode: 0o700 });
    }
    this.db = new DatabaseSync(this.dbPath);
    this._initSchema();
  }

  _initSchema() {
    this.db.exec(`
      PRAGMA journal_mode = WAL;
      PRAGMA foreign_keys = ON;

      CREATE TABLE IF NOT EXISTS runs (
        run_id TEXT PRIMARY KEY,
        scenario_id TEXT NOT NULL,
        scenario_digest TEXT NOT NULL,
        deterministic_digest TEXT NOT NULL,
        epoch_start TEXT NOT NULL,
        epoch_end TEXT,
        reference_frame TEXT NOT NULL,
        run_dir TEXT,
        receipt_json TEXT NOT NULL,
        ingested_at TEXT NOT NULL
      );

      CREATE TABLE IF NOT EXISTS shards (
        sha256 TEXT PRIMARY KEY,
        run_id TEXT NOT NULL,
        step_id TEXT NOT NULL,
        port_id TEXT NOT NULL,
        role TEXT NOT NULL,
        file_identifier TEXT,
        schema_name TEXT,
        byte_length INTEGER NOT NULL,
        payload BLOB NOT NULL,
        source_path TEXT
      );

      CREATE TABLE IF NOT EXISTS series_meta (
        series_id TEXT PRIMARY KEY,
        run_id TEXT NOT NULL,
        object_id TEXT NOT NULL,
        series_name TEXT NOT NULL,
        frame TEXT NOT NULL,
        units TEXT NOT NULL,
        source_digest TEXT NOT NULL,
        file_identifier TEXT,
        sample_count INTEGER NOT NULL,
        epoch_start TEXT NOT NULL,
        epoch_end TEXT NOT NULL
      );

      CREATE TABLE IF NOT EXISTS series_points (
        series_id TEXT NOT NULL,
        idx INTEGER NOT NULL,
        epoch_ms REAL NOT NULL,
        epoch_iso TEXT NOT NULL,
        value_text TEXT NOT NULL,
        value_num REAL NOT NULL,
        PRIMARY KEY (series_id, idx),
        FOREIGN KEY (series_id) REFERENCES series_meta(series_id) ON DELETE CASCADE
      );

      CREATE INDEX IF NOT EXISTS idx_series_points_epoch ON series_points(series_id, epoch_ms);

      CREATE TABLE IF NOT EXISTS saved_queries (
        query_id TEXT PRIMARY KEY,
        name TEXT NOT NULL,
        description TEXT NOT NULL,
        sql_text TEXT NOT NULL,
        sql_sha256 TEXT NOT NULL,
        created_at TEXT NOT NULL
      );

      CREATE TABLE IF NOT EXISTS studies (
        study_id TEXT PRIMARY KEY,
        study_digest TEXT NOT NULL,
        study_json TEXT NOT NULL,
        created_at TEXT NOT NULL
      );
    `);

    for (const q of BUILTIN_SAVED_QUERIES) {
      const existing = this.db
        .prepare("SELECT query_id FROM saved_queries WHERE query_id = ?")
        .get(q.queryId);
      if (!existing) {
        this.registerSavedQuery(q);
      }
    }
  }

  close() {
    this.db.close();
  }

  // ---- Saved read-only SQL query registry ---------------------------------

  registerSavedQuery({ queryId, name, description = "", sql }) {
    if (typeof queryId !== "string" || !/^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$/.test(queryId)) {
      throw new Error(`Invalid queryId: ${JSON.stringify(queryId)}`);
    }
    assertReadOnlySql(sql);
    const normalizedSql = sql.trim();
    const sqlSha256 = sha256Hex(normalizedSql);
    const createdAt = new Date().toISOString();
    this.db
      .prepare(
        `INSERT INTO saved_queries (query_id, name, description, sql_text, sql_sha256, created_at)
         VALUES (?, ?, ?, ?, ?, ?)
         ON CONFLICT(query_id) DO UPDATE SET
           name = excluded.name,
           description = excluded.description,
           sql_text = excluded.sql_text,
           sql_sha256 = excluded.sql_sha256`,
      )
      .run(queryId, name ?? queryId, description, normalizedSql, sqlSha256, createdAt);
    return { queryId, name: name ?? queryId, description, sql: normalizedSql, sqlSha256, createdAt };
  }

  listSavedQueries() {
    return this.db
      .prepare(
        "SELECT query_id AS queryId, name, description, sql_text AS sql, sql_sha256 AS sqlSha256, created_at AS createdAt FROM saved_queries ORDER BY query_id",
      )
      .all();
  }

  runSavedQuery(queryId, params = []) {
    const row = this.db
      .prepare("SELECT query_id, sql_text, sql_sha256 FROM saved_queries WHERE query_id = ?")
      .get(queryId);
    if (!row) {
      const err = new Error(`Saved query not found: ${queryId}`);
      err.code = "SAVED_QUERY_NOT_FOUND";
      throw err;
    }
    assertReadOnlySql(row.sql_text);

    let rows;
    if (this.dbPath !== ":memory:") {
      const roDb = new DatabaseSync(this.dbPath, { readOnly: true });
      try {
        const stmt = roDb.prepare(row.sql_text);
        rows = Array.isArray(params) ? stmt.all(...params) : stmt.all(params);
      } finally {
        roDb.close();
      }
    } else {
      this.db.exec("PRAGMA query_only = ON");
      try {
        const stmt = this.db.prepare(row.sql_text);
        rows = Array.isArray(params) ? stmt.all(...params) : stmt.all(params);
      } finally {
        this.db.exec("PRAGMA query_only = OFF");
      }
    }

    const plainRows = rows.map((r) => ({ ...r }));
    return {
      queryId,
      sqlSha256: row.sql_sha256,
      rowCount: plainRows.length,
      rows: plainRows,
      resultDigest: canonicalDigest({ queryId, sqlSha256: row.sql_sha256, rows: plainRows }),
    };
  }

  // ---- Run & Shard Ingestion ----------------------------------------------

  /**
   * Ingest a completed scenario run directory (`run-receipt.json` + FlatBuffer
   * shards), verifying every shard's SHA-256 digest and indexing typed telemetry
   * series from $PPS and $GNC outputs.
   */
  async ingestRun(runDir, options = {}) {
    const resolvedRunDir = path.resolve(runDir);
    const receiptPath = path.join(resolvedRunDir, "run-receipt.json");
    const receiptText = await readFileNoFollow(receiptPath, "utf8", resolvedRunDir);
    const receipt = JSON.parse(receiptText);

    const runId =
      options.runId ?? `${receipt.scenarioId}:${receipt.deterministicDigest.slice(0, 16)}`;
    const ingestedAt = new Date().toISOString();

    this.db
      .prepare(
        `INSERT INTO runs (
           run_id, scenario_id, scenario_digest, deterministic_digest,
           epoch_start, epoch_end, reference_frame, run_dir, receipt_json, ingested_at
         ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
         ON CONFLICT(run_id) DO UPDATE SET
           run_dir = excluded.run_dir,
           receipt_json = excluded.receipt_json,
           ingested_at = excluded.ingested_at`,
      )
      .run(
        runId,
        receipt.scenarioId,
        receipt.scenarioDigest,
        receipt.deterministicDigest,
        receipt.epochStart,
        receipt.epochEnd ?? null,
        receipt.referenceFrame,
        resolvedRunDir,
        receiptText,
        ingestedAt,
      );

    const ingestedShards = [];
    const ingestedSeries = [];

    const allEntries = [
      ...(receipt.inputs ?? []).map((e) => ({ ...e, role: "input" })),
      ...(receipt.outputs ?? []).map((e) => ({ ...e, role: "output" })),
    ];

    for (const entry of allEntries) {
      const shardAbs = path.resolve(resolvedRunDir, entry.shardPath);
      const bytes = await readFileNoFollow(shardAbs, null, resolvedRunDir);
      const actualSha = sha256Hex(bytes);
      if (actualSha !== entry.sha256) {
        const err = new Error(
          `Shard SHA-256 mismatch during ingest for ${entry.shardPath}: expected ${entry.sha256}, actual ${actualSha}`,
        );
        err.code = "SHARD_DIGEST_MISMATCH";
        throw err;
      }

      this.db
        .prepare(
          `INSERT INTO shards (
             sha256, run_id, step_id, port_id, role, file_identifier, schema_name,
             byte_length, payload, source_path
           ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
           ON CONFLICT(sha256) DO UPDATE SET source_path = excluded.source_path`,
        )
        .run(
          actualSha,
          runId,
          entry.stepId,
          entry.portId,
          entry.role,
          entry.fileIdentifier ?? readFlatBufferIdentifier(bytes) ?? "",
          entry.schemaName ?? "",
          bytes.byteLength,
          Buffer.from(bytes),
          shardAbs,
        );
      ingestedShards.push({
        sha256: actualSha,
        role: entry.role,
        stepId: entry.stepId,
        portId: entry.portId,
        fileIdentifier: entry.fileIdentifier,
        byteLength: bytes.byteLength,
      });

      if (entry.role === "output") {
        const extracted = await this._extractSeriesFromShard({
          runId,
          receipt,
          entry,
          bytes,
          sourceDigest: actualSha,
        });
        ingestedSeries.push(...extracted);
      }
    }

    return {
      runId,
      scenarioId: receipt.scenarioId,
      deterministicDigest: receipt.deterministicDigest,
      receiptDigest: receipt.receiptDigest,
      shards: ingestedShards,
      series: ingestedSeries,
    };
  }

  async _extractSeriesFromShard({ runId, receipt, entry, bytes, sourceDigest }) {
    const ident = readFlatBufferIdentifier(bytes);
    const created = [];

    if (ident === "$GNC") {
      const gnc = inspectGncFlatBuffer(bytes);
      const objectId = gnc.objectId || entry.stepId;
      const epochMs = Date.parse(receipt.epochEnd ?? receipt.epochStart);
      const epochIso = new Date(epochMs).toISOString();
      const scalars = [
        ["pointing_error_rad", gnc.pointingErrorRad, "rad"],
        ["cmd_torque_body_x_nm", gnc.cmdTorqueBodyNm[0], "N*m"],
        ["cmd_torque_body_y_nm", gnc.cmdTorqueBodyNm[1], "N*m"],
        ["cmd_torque_body_z_nm", gnc.cmdTorqueBodyNm[2], "N*m"],
        ["cmd_accel_eci_x_m_s2", gnc.cmdAccelEciM_s2[0], "m/s^2"],
        ["cmd_accel_eci_y_m_s2", gnc.cmdAccelEciM_s2[1], "m/s^2"],
        ["cmd_accel_eci_z_m_s2", gnc.cmdAccelEciM_s2[2], "m/s^2"],
      ];
      for (const [seriesName, val, units] of scalars) {
        const meta = this.ingestSeries({
          runId,
          objectId,
          seriesName,
          frame: receipt.referenceFrame,
          units,
          sourceDigest,
          fileIdentifier: "$GNC",
          points: [{ epoch: epochIso, value: val }],
        });
        created.push(meta);
      }
    } else if (ident === "$PPS") {
      try {
        const PPS = await getPpsDecoder();
        const bb = new ByteBuffer(new Uint8Array(bytes));
        const unpacked = PPS.getRootAsPPS(bb).unpack();
        const tel = unpacked.TELEMETRY;
        const sc = unpacked.SCENARIO;
        if (tel && Array.isArray(tel.ELAPSED_S) && tel.ELAPSED_S.length > 0) {
          const startEpochMs =
            sc?.START_EPOCH_MS !== undefined && BigInt(sc.START_EPOCH_MS) > 0n
              ? Number(sc.START_EPOCH_MS)
              : Date.parse(sc?.EPOCH || receipt.epochStart);
          const baseEpochMs = Number.isFinite(startEpochMs)
            ? startEpochMs
            : Date.parse(receipt.epochStart);
          const objectId = sc?.SCENARIO_ID || entry.stepId;
          const columns = [
            ["battery_soc", tel.BATTERY_STATE_OF_CHARGE, "fraction"],
            ["battery_energy_wh", tel.BATTERY_ENERGY_WH, "Wh"],
            ["generated_power_w", tel.GENERATED_POWER_W, "W"],
            ["load_power_w", tel.LOAD_POWER_W, "W"],
            ["net_power_w", tel.NET_POWER_W, "W"],
            ["pointing_error_deg", tel.POINTING_ERROR_DEG, "deg"],
            ["illumination", tel.ILLUMINATION, "fraction"],
          ];
          for (const [seriesName, arr, units] of columns) {
            if (!Array.isArray(arr) || arr.length === 0) continue;
            const n = Math.min(tel.ELAPSED_S.length, arr.length);
            const points = [];
            for (let i = 0; i < n; i++) {
              const tMs = baseEpochMs + Number(tel.ELAPSED_S[i]) * 1000;
              points.push({ epoch: new Date(tMs).toISOString(), value: arr[i] });
            }
            const meta = this.ingestSeries({
              runId,
              objectId,
              seriesName,
              frame: receipt.referenceFrame,
              units,
              sourceDigest,
              fileIdentifier: "$PPS",
              points,
            });
            created.push(meta);
          }
        }
      } catch {
        // Non-telemetry $PPS payload; shard itself remains stored & verifiable
      }
    }

    return created;
  }

  /**
   * Register a typed scientific series bound to a persisted shard's `sourceDigest`.
   * Accepts exact decimal strings or finite numbers for point values so arbitrary
   * precision up to 324 decimal places is preserved without IEEE-754 drift.
   */
  ingestSeries({
    seriesId,
    runId,
    objectId,
    seriesName,
    frame,
    units,
    sourceDigest,
    fileIdentifier = "",
    points,
  }) {
    if (!SHA256_HEX_RE.test(sourceDigest)) {
      throw new Error(`Invalid sourceDigest: ${JSON.stringify(sourceDigest)}`);
    }
    const shard = this.db.prepare("SELECT sha256 FROM shards WHERE sha256 = ?").get(sourceDigest);
    if (!shard) {
      throw new Error(`Cannot ingest series: backing shard ${sourceDigest} does not exist in store.`);
    }
    if (!Array.isArray(points) || points.length === 0) {
      throw new Error("Series points must be a non-empty array.");
    }

    const id = seriesId ?? `${runId}::${objectId}::${seriesName}`;
    const sorted = points
      .map((p) => {
        const epochMs = toEpochMs(p.epoch);
        const parsed = parseExactDecimal(p.value);
        const valueText = formatExactDecimal(parsed);
        return {
          epochMs,
          epochIso: new Date(epochMs).toISOString(),
          valueText,
          valueNum: Number(valueText),
        };
      })
      .sort((a, b) => a.epochMs - b.epochMs);

    const epochStart = sorted[0].epochIso;
    const epochEnd = sorted[sorted.length - 1].epochIso;

    this.db.prepare("DELETE FROM series_points WHERE series_id = ?").run(id);
    this.db
      .prepare(
        `INSERT INTO series_meta (
           series_id, run_id, object_id, series_name, frame, units,
           source_digest, file_identifier, sample_count, epoch_start, epoch_end
         ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
         ON CONFLICT(series_id) DO UPDATE SET
           frame = excluded.frame,
           units = excluded.units,
           source_digest = excluded.source_digest,
           sample_count = excluded.sample_count,
           epoch_start = excluded.epoch_start,
           epoch_end = excluded.epoch_end`,
      )
      .run(
        id,
        runId,
        objectId,
        seriesName,
        frame,
        units,
        sourceDigest,
        fileIdentifier,
        sorted.length,
        epochStart,
        epochEnd,
      );

    const insertPt = this.db.prepare(
      `INSERT INTO series_points (series_id, idx, epoch_ms, epoch_iso, value_text, value_num)
       VALUES (?, ?, ?, ?, ?, ?)`,
    );
    for (let i = 0; i < sorted.length; i++) {
      const pt = sorted[i];
      insertPt.run(id, i, pt.epochMs, pt.epochIso, pt.valueText, pt.valueNum);
    }

    return {
      seriesId: id,
      runId,
      objectId,
      seriesName,
      frame,
      units,
      sourceDigest,
      sampleCount: sorted.length,
      epochStart,
      epochEnd,
    };
  }

  _resolveSeries(selector) {
    let meta;
    if (typeof selector === "string") {
      meta = this.db.prepare("SELECT * FROM series_meta WHERE series_id = ?").get(selector);
    } else if (selector && typeof selector === "object") {
      if (selector.seriesId) {
        meta = this.db
          .prepare("SELECT * FROM series_meta WHERE series_id = ?")
          .get(selector.seriesId);
      } else {
        meta = this.db
          .prepare(
            `SELECT * FROM series_meta
             WHERE (? IS NULL OR run_id = ?)
               AND (? IS NULL OR object_id = ?)
               AND series_name = ?
             ORDER BY series_id LIMIT 1`,
          )
          .get(
            selector.runId ?? null,
            selector.runId ?? null,
            selector.objectId ?? null,
            selector.objectId ?? null,
            selector.seriesName,
          );
      }
    }
    if (!meta) {
      const err = new Error(`Series not found for selector: ${JSON.stringify(selector)}`);
      err.code = "SERIES_NOT_FOUND";
      throw err;
    }
    const points = this.db
      .prepare(
        "SELECT idx, epoch_ms AS epochMs, epoch_iso AS epochIso, value_text AS valueText, value_num AS valueNum FROM series_points WHERE series_id = ? ORDER BY idx ASC",
      )
      .all(meta.series_id);
    return { meta, points };
  }

  // ---- Typed Scientific Evidence Queries ----------------------------------

  /**
   * Execute a typed scientific evidence query:
   *   kind: "describe" | "exact" | "nearest" | "bracket" | "extremum" | "difference"
   *   decimalPlaces: integer 0..324 (default 6)
   *
   * Returns a FIPS 180-4 SHA-256 digest-bound receipt.
   */
  queryEvidence(query) {
    const kind = query.kind;
    const decimalPlaces = query.decimalPlaces ?? query.decimal_places ?? 6;
    if (!Number.isInteger(decimalPlaces) || decimalPlaces < 0 || decimalPlaces > MAX_DECIMAL_PLACES) {
      throw new RangeError(
        `decimalPlaces must be an integer in [0, ${MAX_DECIMAL_PLACES}], got ${decimalPlaces}`,
      );
    }

    const { meta, points } = this._resolveSeries(
      query.seriesId
        ? query.seriesId
        : { runId: query.runId, objectId: query.objectId, seriesName: query.seriesName },
    );

    if (points.length === 0) {
      throw new Error(`Series "${meta.series_id}" has no points.`);
    }

    const trunc = (v) => truncateDecimalString(v, decimalPlaces);
    const querySpec = {
      kind,
      seriesId: meta.series_id,
      compareSeriesId: query.compareSeriesId ?? null,
      epoch: query.epoch ?? null,
      extremum: query.extremum ?? null,
      decimalPlaces,
    };

    let epoch = meta.epoch_start;
    let value;
    let values;
    let compareSourceDigest = null;

    if (kind === "describe") {
      let minPt = points[0];
      let maxPt = points[0];
      for (const pt of points) {
        if (compareExactDecimals(pt.valueText, minPt.valueText) < 0) minPt = pt;
        if (compareExactDecimals(pt.valueText, maxPt.valueText) > 0) maxPt = pt;
      }
      epoch = `${meta.epoch_start}..${meta.epoch_end}`;
      values = {
        sampleCount: points.length,
        epochStart: meta.epoch_start,
        epochEnd: meta.epoch_end,
        first: { epoch: points[0].epochIso, value: trunc(points[0].valueText) },
        last: {
          epoch: points[points.length - 1].epochIso,
          value: trunc(points[points.length - 1].valueText),
        },
        min: { epoch: minPt.epochIso, value: trunc(minPt.valueText) },
        max: { epoch: maxPt.epochIso, value: trunc(maxPt.valueText) },
      };
      value = values.last.value;
    } else if (kind === "exact") {
      const targetMs = toEpochMs(query.epoch);
      const hit = points.find((p) => p.epochMs === targetMs);
      if (!hit) {
        const err = new Error(
          `No exact sample at epoch ${new Date(targetMs).toISOString()} in series "${meta.series_id}".`,
        );
        err.code = "EXACT_EPOCH_NOT_FOUND";
        throw err;
      }
      epoch = hit.epochIso;
      value = trunc(hit.valueText);
      values = { index: hit.idx, epoch: hit.epochIso, value };
    } else if (kind === "nearest") {
      const targetMs = toEpochMs(query.epoch);
      let best = points[0];
      let bestDist = Math.abs(points[0].epochMs - targetMs);
      for (let i = 1; i < points.length; i++) {
        const d = Math.abs(points[i].epochMs - targetMs);
        if (d < bestDist) {
          best = points[i];
          bestDist = d;
        }
      }
      epoch = best.epochIso;
      value = trunc(best.valueText);
      values = {
        requestedEpoch: new Date(targetMs).toISOString(),
        epoch: best.epochIso,
        deltaMs: best.epochMs - targetMs,
        index: best.idx,
        value,
      };
    } else if (kind === "bracket") {
      const targetMs = toEpochMs(query.epoch);
      let lower = null;
      let upper = null;
      for (const pt of points) {
        if (pt.epochMs <= targetMs) lower = pt;
        if (pt.epochMs >= targetMs && upper === null) upper = pt;
      }
      if (!lower && !upper) {
        throw new Error(`Unable to bracket epoch ${new Date(targetMs).toISOString()}.`);
      }
      const exactMatch = Boolean(lower && upper && lower.epochMs === upper.epochMs);
      epoch = new Date(targetMs).toISOString();
      values = {
        requestedEpoch: epoch,
        exactMatch,
        lower: lower ? { index: lower.idx, epoch: lower.epochIso, value: trunc(lower.valueText) } : null,
        upper: upper ? { index: upper.idx, epoch: upper.epochIso, value: trunc(upper.valueText) } : null,
      };
      value = exactMatch ? values.lower.value : `${values.lower?.value ?? "null"}..${values.upper?.value ?? "null"}`;
    } else if (kind === "extremum") {
      const mode = query.extremum === "min" ? "min" : query.extremum === "max" ? "max" : null;
      if (!mode) {
        throw new Error(`extremum query requires extremum: "min" | "max", got ${JSON.stringify(query.extremum)}`);
      }
      let best = points[0];
      for (let i = 1; i < points.length; i++) {
        const cmp = compareExactDecimals(points[i].valueText, best.valueText);
        if ((mode === "min" && cmp < 0) || (mode === "max" && cmp > 0)) {
          best = points[i];
        }
      }
      epoch = best.epochIso;
      value = trunc(best.valueText);
      values = { extremum: mode, index: best.idx, epoch: best.epochIso, value };
    } else if (kind === "difference") {
      if (!query.compareSeriesId) {
        throw new Error("difference query requires compareSeriesId (series B for A - B).");
      }
      const { meta: metaB, points: pointsB } = this._resolveSeries(query.compareSeriesId);
      if (meta.frame !== metaB.frame) {
        throw new Error(
          `Refusing difference across mismatched reference frames: "${meta.frame}" vs "${metaB.frame}".`,
        );
      }
      if (meta.units !== metaB.units) {
        throw new Error(
          `Refusing difference across mismatched units: "${meta.units}" vs "${metaB.units}".`,
        );
      }
      compareSourceDigest = metaB.source_digest;
      const mapB = new Map(pointsB.map((p) => [p.epochMs, p]));
      const diffs = [];

      if (query.epoch !== undefined && query.epoch !== null) {
        const targetMs = toEpochMs(query.epoch);
        const ptA = points.find((p) => p.epochMs === targetMs);
        const ptB = mapB.get(targetMs);
        if (!ptA || !ptB) {
          throw new Error(
            `difference query at epoch ${new Date(targetMs).toISOString()} requires matching samples in both series.`,
          );
        }
        const dExact = subtractExactDecimals(ptA.valueText, ptB.valueText);
        diffs.push({ epochIso: ptA.epochIso, diffExact: dExact });
      } else {
        for (const ptA of points) {
          const ptB = mapB.get(ptA.epochMs);
          if (ptB) {
            diffs.push({
              epochIso: ptA.epochIso,
              diffExact: subtractExactDecimals(ptA.valueText, ptB.valueText),
            });
          }
        }
      }

      if (diffs.length === 0) {
        throw new Error(
          `No overlapping epochs between "${meta.series_id}" and "${metaB.series_id}" for difference query.`,
        );
      }

      let minD = diffs[0];
      let maxD = diffs[0];
      let maxAbs = diffs[0];
      let maxAbsVal = absExactDecimal(diffs[0].diffExact);
      for (let i = 1; i < diffs.length; i++) {
        const cur = diffs[i];
        if (compareExactDecimals(cur.diffExact, minD.diffExact) < 0) minD = cur;
        if (compareExactDecimals(cur.diffExact, maxD.diffExact) > 0) maxD = cur;
        const curAbs = absExactDecimal(cur.diffExact);
        if (compareExactDecimals(curAbs, maxAbsVal) > 0) {
          maxAbs = cur;
          maxAbsVal = curAbs;
        }
      }

      epoch =
        diffs.length === 1
          ? diffs[0].epochIso
          : `${diffs[0].epochIso}..${diffs[diffs.length - 1].epochIso}`;
      value = diffs.length === 1 ? trunc(diffs[0].diffExact) : trunc(maxAbs.diffExact);
      values = {
        count: diffs.length,
        minDiff: { epoch: minD.epochIso, value: trunc(minD.diffExact) },
        maxDiff: { epoch: maxD.epochIso, value: trunc(maxD.diffExact) },
        maxAbsDiff: { epoch: maxAbs.epochIso, value: trunc(maxAbsVal) },
        samples: diffs.map((d) => ({ epoch: d.epochIso, value: trunc(d.diffExact) })),
      };
    } else {
      throw new Error(
        `Unsupported evidence query kind: ${JSON.stringify(kind)} (expected describe|exact|nearest|bracket|extremum|difference)`,
      );
    }

    const receiptBody = {
      schemaVersion: "sdn-evidence-receipt/v1",
      queryKind: kind,
      seriesId: meta.series_id,
      ...(query.compareSeriesId ? { compareSeriesId: query.compareSeriesId } : {}),
      runId: meta.run_id,
      objectId: meta.object_id,
      seriesName: meta.series_name,
      frame: meta.frame,
      units: meta.units,
      epoch,
      decimalPlaces,
      sourceDigest: meta.source_digest,
      ...(compareSourceDigest ? { compareSourceDigest } : {}),
      value,
      values,
      querySpec,
    };

    return {
      ...receiptBody,
      receiptDigest: canonicalDigest(receiptBody),
    };
  }

  // ---- Study Records & Replay Verification --------------------------------

  /**
   * Create a tamper-evident Study Record binding question, plan, claims (each
   * linked to an evidence receipt digest, isForecast, and dataAvailableUtc),
   * explicit nonClaims, and persisted artifact digests.
   */
  async createStudyRecord(spec) {
    const {
      studyId,
      title,
      question,
      plan,
      claims,
      nonClaims,
      artifactDigests,
      outputPath,
    } = spec ?? {};

    if (typeof studyId !== "string" || !/^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$/.test(studyId)) {
      throw new Error(`Invalid studyId: ${JSON.stringify(studyId)}`);
    }
    if (typeof question !== "string" || question.trim().length === 0) {
      throw new Error("Study record requires a non-empty question.");
    }
    if (typeof plan !== "string" || plan.trim().length === 0) {
      throw new Error("Study record requires a non-empty plan.");
    }
    if (!Array.isArray(claims) || claims.length === 0) {
      throw new Error("Study record requires at least one evidence-bound claim.");
    }
    if (!Array.isArray(nonClaims) || nonClaims.length === 0) {
      throw new Error("Study record requires explicit nonClaims.");
    }
    if (!Array.isArray(artifactDigests) || artifactDigests.length === 0) {
      throw new Error("Study record requires at least one artifactDigest entry.");
    }

    // Validate artifacts exist and match store bytes
    const normalizedArtifacts = [];
    for (const art of artifactDigests) {
      if (!art || typeof art.sha256 !== "string" || !SHA256_HEX_RE.test(art.sha256)) {
        throw new Error(`Invalid artifactDigest entry: ${JSON.stringify(art)}`);
      }
      const row = this.db
        .prepare("SELECT sha256, byte_length, source_path, payload FROM shards WHERE sha256 = ?")
        .get(art.sha256);
      if (!row) {
        throw new Error(`Artifact shard ${art.sha256} is not persisted in the review store.`);
      }
      const actualSha = sha256Hex(row.payload);
      if (actualSha !== art.sha256) {
        throw new Error(`Persisted shard ${art.sha256} failed integrity check (actual ${actualSha}).`);
      }
      normalizedArtifacts.push({
        name: art.name ?? art.sha256.slice(0, 12),
        sha256: art.sha256,
        byteLength: row.byte_length,
        shardPath: art.shardPath ?? row.source_path ?? null,
      });
    }

    // Validate claims (including owner ruling: isForecast + dataAvailableUtc + receiptDigest)
    const normalizedClaims = [];
    for (const c of claims) {
      if (!c || typeof c.claimId !== "string" || typeof c.statement !== "string") {
        throw new Error(`Invalid claim entry: ${JSON.stringify(c)}`);
      }
      if (typeof c.isForecast !== "boolean") {
        throw new Error(`Claim "${c.claimId}" must explicitly set boolean isForecast (forecast vs nowcast).`);
      }
      if (typeof c.dataAvailableUtc !== "string" || !Number.isFinite(Date.parse(c.dataAvailableUtc))) {
        throw new Error(`Claim "${c.claimId}" must specify a valid ISO-8601 dataAvailableUtc.`);
      }
      const receipt = c.evidenceReceipt;
      if (!receipt || typeof receipt.receiptDigest !== "string" || !SHA256_HEX_RE.test(receipt.receiptDigest)) {
        throw new Error(`Claim "${c.claimId}" must link a digest-bound evidenceReceipt.`);
      }
      const { receiptDigest, ...receiptBody } = receipt;
      if (canonicalDigest(receiptBody) !== receiptDigest) {
        throw new Error(`Claim "${c.claimId}" evidenceReceipt digest does not match its payload.`);
      }
      normalizedClaims.push({
        claimId: c.claimId,
        statement: c.statement,
        headlineMeasure: c.headlineMeasure ?? receipt.seriesName,
        isForecast: c.isForecast,
        dataAvailableUtc: c.dataAvailableUtc,
        evidenceReceipt: receipt,
      });
    }

    const createdAt = new Date().toISOString();
    const studyBody = {
      schemaVersion: "sdn-study-record/v1",
      studyId,
      title: title ?? studyId,
      question,
      plan,
      claims: normalizedClaims,
      nonClaims: [...nonClaims],
      artifactDigests: normalizedArtifacts,
      createdAt,
    };
    const studyRecord = {
      ...studyBody,
      studyDigest: canonicalDigest(studyBody),
    };

    const studyJson = JSON.stringify(studyRecord, null, 2);
    this.db
      .prepare(
        `INSERT INTO studies (study_id, study_digest, study_json, created_at)
         VALUES (?, ?, ?, ?)
         ON CONFLICT(study_id) DO UPDATE SET
           study_digest = excluded.study_digest,
           study_json = excluded.study_json,
           created_at = excluded.created_at`,
      )
      .run(studyId, studyRecord.studyDigest, studyJson, createdAt);

    if (outputPath) {
      await writeJsonNoFollow(outputPath, studyRecord);
    }

    return studyRecord;
  }

  async _loadStudy(studyOrIdOrPath) {
    if (studyOrIdOrPath && typeof studyOrIdOrPath === "object") {
      return studyOrIdOrPath;
    }
    if (typeof studyOrIdOrPath === "string") {
      const fromDb = this.db
        .prepare("SELECT study_json FROM studies WHERE study_id = ?")
        .get(studyOrIdOrPath);
      if (fromDb) {
        return JSON.parse(fromDb.study_json);
      }
      if (fs.existsSync(studyOrIdOrPath)) {
        return JSON.parse(await readFileNoFollow(studyOrIdOrPath, "utf8"));
      }
    }
    throw new Error(`Study record not found: ${JSON.stringify(studyOrIdOrPath)}`);
  }

  /**
   * Independently audit a Study Record by recomputing:
   *   1. studyDigest over the study body,
   *   2. SHA-256 of every persisted artifact shard (in SQLite AND on disk if present),
   *   3. Every claim's evidenceReceipt digest AND full query replay against stored series.
   *
   * Even a 1-byte tamper in any shard, database row, or study field yields
   * `AUDIT_STATUS = "TAMPERED"` with exact mismatch diagnostics.
   */
  async verifyStudyReplay(studyOrIdOrPath) {
    const study = await this._loadStudy(studyOrIdOrPath);
    const mismatches = [];

    // 1. Recompute studyDigest
    const { studyDigest, ...studyBody } = study;
    const recomputedStudyDigest = canonicalDigest(studyBody);
    if (recomputedStudyDigest !== studyDigest) {
      mismatches.push({
        code: "STUDY_DIGEST_MISMATCH",
        expected: studyDigest,
        actual: recomputedStudyDigest,
        detail: "Study record content does not match recorded studyDigest.",
      });
    }

    // 2. Verify all artifact digests (in SQLite blob AND on disk if shardPath exists)
    let verifiedArtifacts = 0;
    for (const art of study.artifactDigests ?? []) {
      const row = this.db
        .prepare("SELECT sha256, payload, source_path FROM shards WHERE sha256 = ?")
        .get(art.sha256);
      if (!row) {
        mismatches.push({
          code: "ARTIFACT_MISSING_IN_STORE",
          artifact: art.name,
          expected: art.sha256,
          actual: null,
          detail: `Artifact shard ${art.sha256} is missing from review store.`,
        });
        continue;
      }

      const blobSha = sha256Hex(row.payload);
      let artifactOk = true;
      if (blobSha !== art.sha256) {
        artifactOk = false;
        mismatches.push({
          code: "ARTIFACT_STORE_TAMPERED",
          artifact: art.name,
          expected: art.sha256,
          actual: blobSha,
          detail: `SQLite shard blob for ${art.name} has been altered.`,
        });
      }

      const diskPath = art.shardPath ?? row.source_path;
      if (diskPath && fs.existsSync(diskPath)) {
        try {
          const diskBytes = await readFileNoFollow(diskPath);
          const diskSha = sha256Hex(diskBytes);
          if (diskSha !== art.sha256) {
            artifactOk = false;
            mismatches.push({
              code: "ARTIFACT_DISK_TAMPERED",
              artifact: art.name,
              shardPath: diskPath,
              expected: art.sha256,
              actual: diskSha,
              detail: `On-disk shard ${diskPath} does not match recorded SHA-256 (1-byte+ tamper detected).`,
            });
          }
        } catch (err) {
          artifactOk = false;
          mismatches.push({
            code: "ARTIFACT_DISK_UNREADABLE",
            artifact: art.name,
            shardPath: diskPath,
            detail: err.message,
          });
        }
      }

      if (artifactOk) verifiedArtifacts++;
    }

    // 3. Recompute & replay every claim's evidence receipt
    let verifiedClaims = 0;
    for (const claim of study.claims ?? []) {
      const rec = claim.evidenceReceipt;
      if (!rec) {
        mismatches.push({
          code: "CLAIM_MISSING_RECEIPT",
          claimId: claim.claimId,
          detail: "Claim has no attached evidenceReceipt.",
        });
        continue;
      }
      const { receiptDigest, ...recBody } = rec;
      const recomputedReceiptDigest = canonicalDigest(recBody);
      let claimOk = true;
      if (recomputedReceiptDigest !== receiptDigest) {
        claimOk = false;
        mismatches.push({
          code: "CLAIM_RECEIPT_DIGEST_MISMATCH",
          claimId: claim.claimId,
          expected: receiptDigest,
          actual: recomputedReceiptDigest,
          detail: "Claim evidenceReceipt fields were altered relative to receiptDigest.",
        });
      }

      if (rec.querySpec) {
        try {
          const replayed = this.queryEvidence(rec.querySpec);
          if (replayed.receiptDigest !== receiptDigest) {
            claimOk = false;
            mismatches.push({
              code: "CLAIM_REPLAY_DIVERGED",
              claimId: claim.claimId,
              expected: receiptDigest,
              actual: replayed.receiptDigest,
              expectedValue: rec.value,
              actualValue: replayed.value,
              detail: "Independent evidence replay diverged from recorded claim receipt.",
            });
          }
        } catch (err) {
          claimOk = false;
          mismatches.push({
            code: "CLAIM_REPLAY_ERROR",
            claimId: claim.claimId,
            detail: err.message,
          });
        }
      }

      if (claimOk) verifiedClaims++;
    }

    const auditStatus = mismatches.length === 0 ? "VERIFIED" : "TAMPERED";
    return {
      studyId: study.studyId,
      studyDigest,
      recomputedStudyDigest,
      auditStatus,
      AUDIT_STATUS: auditStatus,
      verifiedArtifacts,
      totalArtifacts: (study.artifactDigests ?? []).length,
      verifiedClaims,
      totalClaims: (study.claims ?? []).length,
      mismatches,
    };
  }

  /**
   * Export a Markdown scientific study report strictly citing stored evidence
   * receipt digests, forecast/nowcast tags, data availability timestamps,
   * explicit non-claims, and artifact digests.
   */
  async exportStudyMarkdown(studyOrIdOrPath) {
    const study = await this._loadStudy(studyOrIdOrPath);
    const audit = await this.verifyStudyReplay(study);

    const lines = [
      `# ${study.title ?? study.studyId}`,
      "",
      `- **Study ID:** \`${study.studyId}\``,
      `- **Study Digest (SHA-256):** \`${study.studyDigest}\``,
      `- **Audit Status:** \`${audit.AUDIT_STATUS}\``,
      `- **Created (UTC):** \`${study.createdAt}\``,
      "",
      "## Question",
      "",
      study.question,
      "",
      "## Plan",
      "",
      study.plan,
      "",
      "## Claims & Evidence Receipts",
      "",
      "| Claim ID | Type | Data Available (UTC) | Measure | Value | Units | Frame | Receipt Digest (SHA-256) | Source Shard Digest |",
      "| --- | --- | --- | --- | --- | --- | --- | --- | --- |",
    ];

    for (const c of study.claims ?? []) {
      const r = c.evidenceReceipt;
      const kindLabel = c.isForecast ? "Forecast" : "Nowcast";
      lines.push(
        `| \`${c.claimId}\` | ${kindLabel} | \`${c.dataAvailableUtc}\` | \`${c.headlineMeasure ?? r.seriesName}\` | \`${r.value}\` | \`${r.units}\` | \`${r.frame}\` | \`${r.receiptDigest}\` | \`${r.sourceDigest}\` |`,
      );
    }

    lines.push("", "### Claim Statements", "");
    for (const c of study.claims ?? []) {
      const r = c.evidenceReceipt;
      lines.push(
        `- **${c.claimId}** (${c.isForecast ? "Forecast" : "Nowcast"}, data available \`${c.dataAvailableUtc}\`): ${c.statement} [receipt \`${r.receiptDigest}\`, source \`${r.sourceDigest}\`, epoch \`${r.epoch}\`]`,
      );
    }

    lines.push("", "## Explicit Non-Claims", "");
    for (const nc of study.nonClaims ?? []) {
      lines.push(`- ${nc}`);
    }

    lines.push(
      "",
      "## Artifact Digests",
      "",
      "| Artifact | Bytes | SHA-256 |",
      "| --- | ---: | --- |",
    );
    for (const art of study.artifactDigests ?? []) {
      lines.push(`| \`${art.name}\` | ${art.byteLength ?? ""} | \`${art.sha256}\` |`);
    }
    lines.push("");

    return {
      studyId: study.studyId,
      studyDigest: study.studyDigest,
      auditStatus: audit.auditStatus,
      AUDIT_STATUS: audit.AUDIT_STATUS,
      markdown: lines.join("\n"),
    };
  }

  // ---- Portable Review Slice ----------------------------------------------

  /**
   * Export a self-contained object/time subset of FlatBuffer shards, receipts,
   * and series slice into `destDir` using symlink-safe O_NOFOLLOW writes, along
   * with an independently verifiable `slice-manifest.json`.
   */
  async exportReviewSlice(sliceSpec, destDir) {
    const resolvedDest = path.resolve(destDir);
    const shardsDir = path.join(resolvedDest, "shards");
    await ensureDirNoFollow(resolvedDest);
    await ensureDirNoFollow(shardsDir, resolvedDest);

    const {
      sliceId = `slice-${Date.now()}`,
      runIds = null,
      objectIds = null,
      epochStart = null,
      epochEnd = null,
      receipts = [],
    } = sliceSpec ?? {};

    const startMs = epochStart ? toEpochMs(epochStart) : -Infinity;
    const endMs = epochEnd ? toEpochMs(epochEnd) : Infinity;

    const allSeries = this.db.prepare("SELECT * FROM series_meta ORDER BY series_id").all();
    const matchedSeries = allSeries.filter((s) => {
      if (Array.isArray(runIds) && runIds.length > 0 && !runIds.includes(s.run_id)) return false;
      if (Array.isArray(objectIds) && objectIds.length > 0 && !objectIds.includes(s.object_id)) {
        return false;
      }
      return true;
    });

    const shardDigestsNeeded = new Set();
    const exportedSeries = [];

    for (const s of matchedSeries) {
      const pts = this.db
        .prepare(
          `SELECT idx, epoch_ms AS epochMs, epoch_iso AS epochIso, value_text AS valueText
           FROM series_points
           WHERE series_id = ? AND epoch_ms >= ? AND epoch_ms <= ?
           ORDER BY idx ASC`,
        )
        .all(s.series_id, startMs, endMs);
      if (pts.length === 0) continue;
      shardDigestsNeeded.add(s.source_digest);
      exportedSeries.push({
        seriesId: s.series_id,
        runId: s.run_id,
        objectId: s.object_id,
        seriesName: s.series_name,
        frame: s.frame,
        units: s.units,
        sourceDigest: s.source_digest,
        points: pts.map((p) => ({ epoch: p.epochIso, value: p.valueText })),
      });
    }

    for (const r of receipts) {
      if (r?.sourceDigest) shardDigestsNeeded.add(r.sourceDigest);
      if (r?.compareSourceDigest) shardDigestsNeeded.add(r.compareSourceDigest);
    }

    const files = [];
    for (const sha of [...shardDigestsNeeded].sort()) {
      const row = this.db
        .prepare("SELECT sha256, file_identifier, schema_name, payload FROM shards WHERE sha256 = ?")
        .get(sha);
      if (!row) continue;
      const bytes = new Uint8Array(row.payload);
      const actualSha = sha256Hex(bytes);
      if (actualSha !== sha) {
        throw new Error(`Cannot export tampered shard ${sha} (actual ${actualSha}).`);
      }
      const rel = path.join("shards", `${sha}.fb`);
      const abs = path.join(resolvedDest, rel);
      await writeFileNoFollow(abs, bytes, {
        contentAddressed: true,
        overwrite: false,
        boundaryRoot: resolvedDest,
      });
      files.push({
        path: rel,
        role: "shard",
        fileIdentifier: row.file_identifier,
        schemaName: row.schema_name,
        byteLength: bytes.byteLength,
        sha256: sha,
      });
    }

    const sliceData = {
      schemaVersion: "sdn-review-slice-data/v1",
      sliceId,
      filter: { runIds, objectIds, epochStart, epochEnd },
      series: exportedSeries,
      receipts,
    };
    const dataPath = path.join(resolvedDest, "slice-data.json");
    const dataRes = await writeJsonNoFollow(dataPath, sliceData, { boundaryRoot: resolvedDest });
    files.push({
      path: "slice-data.json",
      role: "slice-data",
      byteLength: dataRes.byteLength,
      sha256: dataRes.sha256,
    });

    files.sort((a, b) => a.path.localeCompare(b.path));
    const manifestBody = {
      schemaVersion: "sdn-review-slice-manifest/v1",
      sliceId,
      createdAt: new Date().toISOString(),
      filter: { runIds, objectIds, epochStart, epochEnd },
      files,
    };
    const manifest = {
      ...manifestBody,
      sliceDigest: canonicalDigest(manifestBody),
    };

    const manifestPath = path.join(resolvedDest, "slice-manifest.json");
    await writeJsonNoFollow(manifestPath, manifest, { boundaryRoot: resolvedDest });

    return {
      destDir: resolvedDest,
      manifestPath,
      manifest,
      shardCount: shardDigestsNeeded.size,
      seriesCount: exportedSeries.length,
    };
  }
}

/**
 * Independently verify a portable review slice directory against its
 * `slice-manifest.json` without needing the original database.
 */
export async function verifyReviewSlice(sliceDir) {
  const resolvedDir = path.resolve(sliceDir);
  const manifestPath = path.join(resolvedDir, "slice-manifest.json");
  const manifest = JSON.parse(await readFileNoFollow(manifestPath, "utf8", resolvedDir));

  const mismatches = [];
  const { sliceDigest, ...manifestBody } = manifest;
  const recomputedSliceDigest = canonicalDigest(manifestBody);
  if (recomputedSliceDigest !== sliceDigest) {
    mismatches.push({
      code: "SLICE_MANIFEST_TAMPERED",
      expected: sliceDigest,
      actual: recomputedSliceDigest,
    });
  }

  let verifiedFiles = 0;
  for (const f of manifest.files ?? []) {
    const abs = path.resolve(resolvedDir, f.path);
    try {
      const bytes = await readFileNoFollow(abs, null, resolvedDir);
      const actualSha = sha256Hex(bytes);
      if (actualSha !== f.sha256) {
        mismatches.push({
          code: "SLICE_FILE_TAMPERED",
          path: f.path,
          expected: f.sha256,
          actual: actualSha,
        });
      } else {
        verifiedFiles++;
      }
    } catch (err) {
      mismatches.push({
        code: "SLICE_FILE_UNREADABLE",
        path: f.path,
        detail: err.message,
      });
    }
  }

  const auditStatus = mismatches.length === 0 ? "VERIFIED" : "TAMPERED";
  return {
    sliceId: manifest.sliceId,
    sliceDigest,
    auditStatus,
    AUDIT_STATUS: auditStatus,
    verifiedFiles,
    totalFiles: (manifest.files ?? []).length,
    mismatches,
  };
}
