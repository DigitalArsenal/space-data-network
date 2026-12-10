/**
 * CAP-289: Relational Database Access by SQL / ODBC
 *
 * Provides:
 *   1. Spec-compliant ODBC DSN connection-string parser & secret-redacting formatter
 *      supporting braced values, escaped `}}`, dialect detection (PostgreSQL, SQL Server,
 *      SQLite, MySQL, Oracle, generic).
 *   2. Parameterized SQL query, ingest, and export engine backed by Node's built-in
 *      `node:sqlite` (`DatabaseSync`) — zero external native build needed — with strict
 *      prepared-statement parameterization (rejecting multi-statement SQL injection) and
 *      bidirectional field-for-field mapping between relational SQL tables and canonical
 *      SDS records ($OMM, $SIT, $TRK, $LKS).
 */

import { DatabaseSync } from 'node:sqlite';
import {
  decodeSdsFlatBuffer,
  encodeSdsFlatBuffer,
  normalizeSchemaCode,
} from './sds-flatbuffer.mjs';

const SAFE_SQL_IDENT_RE = /^[A-Za-z_][A-Za-z0-9_]*$/;

// ---------------------------------------------------------------------------
// 1. Standard ODBC DSN Connection String Parser
// ---------------------------------------------------------------------------

function inferDialect(driver, dsn) {
  const probe = `${driver ?? ''} ${dsn ?? ''}`.toLowerCase();
  if (probe.includes('postgres') || probe.includes('psql')) return 'postgresql';
  if (probe.includes('sql server') || probe.includes('mssql') || probe.includes('freetds')) return 'mssql';
  if (probe.includes('sqlite')) return 'sqlite';
  if (probe.includes('mysql') || probe.includes('mariadb')) return 'mysql';
  if (probe.includes('oracle')) return 'oracle';
  return 'generic';
}

/**
 * Parse a standard ODBC connection string such as:
 *   "Driver={PostgreSQL Unicode};Server=db.example;Port=5432;Database=ssa;Uid=analyst;Pwd={a;b}}c}"
 *
 * @param {string} connectionString
 */
export function parseOdbcConnectionString(connectionString) {
  if (typeof connectionString !== 'string' || connectionString.trim().length === 0) {
    throw new Error('ODBC connection string must be a non-empty string');
  }

  const rawParams = {};
  const normalized = {};
  const src = connectionString;
  let i = 0;
  const n = src.length;

  while (i < n) {
    while (i < n && (src[i] === ';' || src[i] === ' ' || src[i] === '\t' || src[i] === '\r' || src[i] === '\n')) {
      i += 1;
    }
    if (i >= n) break;

    const eqIdx = src.indexOf('=', i);
    if (eqIdx < 0) {
      throw new Error(`Malformed ODBC connection string segment near "${src.slice(i, i + 32)}"`);
    }
    const rawKey = src.slice(i, eqIdx).trim();
    if (!rawKey) {
      throw new Error(`Empty ODBC attribute key at index ${i}`);
    }
    i = eqIdx + 1;

    while (i < n && (src[i] === ' ' || src[i] === '\t')) i += 1;

    let value = '';
    if (i < n && src[i] === '{') {
      i += 1;
      let closed = false;
      while (i < n) {
        if (src[i] === '}') {
          if (i + 1 < n && src[i + 1] === '}') {
            value += '}';
            i += 2;
            continue;
          }
          i += 1;
          closed = true;
          break;
        }
        value += src[i];
        i += 1;
      }
      if (!closed) {
        throw new Error(`Unterminated braced value for ODBC key "${rawKey}"`);
      }
      while (i < n && src[i] !== ';') {
        if (src[i] !== ' ' && src[i] !== '\t') {
          throw new Error(`Unexpected trailing characters after braced value for ODBC key "${rawKey}"`);
        }
        i += 1;
      }
    } else {
      const semiIdx = src.indexOf(';', i);
      if (semiIdx < 0) {
        value = src.slice(i).trim();
        i = n;
      } else {
        value = src.slice(i, semiIdx).trim();
        i = semiIdx + 1;
      }
    }

    rawParams[rawKey] = value;
    normalized[rawKey.toLowerCase()] = value;
  }

  const driver = normalized.driver ?? null;
  const dsn = normalized.dsn ?? null;
  const server = normalized.server ?? normalized.host ?? normalized.hostname ?? null;
  const portRaw = normalized.port ?? null;
  const port = portRaw !== null && portRaw !== '' ? Number(portRaw) : null;
  if (port !== null && (!Number.isInteger(port) || port <= 0 || port > 65535)) {
    throw new Error(`Invalid ODBC Port "${portRaw}"`);
  }
  const database = normalized.database ?? normalized.dbq ?? normalized.initial_catalog ?? null;
  const uid = normalized.uid ?? normalized.user ?? normalized.username ?? null;
  const pwd = normalized.pwd ?? normalized.password ?? null;
  const dialect = inferDialect(driver, dsn);

  return {
    dialect,
    driver,
    dsn,
    server,
    port,
    database,
    uid,
    pwd,
    sslMode: normalized.sslmode ?? normalized.encrypt ?? null,
    params: rawParams,
    normalizedParams: normalized,
  };
}

/**
 * Format a parsed ODBC config back into an ODBC DSN string with passwords redacted by default.
 */
export function formatOdbcConnectionString(params, { redactSecrets = true } = {}) {
  const parts = [];
  for (const [k, v] of Object.entries(params)) {
    if (v === undefined || v === null) continue;
    const isSecret = /^(pwd|password)$/i.test(k);
    const val = isSecret && redactSecrets ? '***' : String(v);
    const needsBraces = /[;{}\s]/.test(val) && !isSecret;
    const formatted = needsBraces ? `{${val.replace(/}/g, '}}')}}` : val;
    parts.push(`${k}=${formatted}`);
  }
  return parts.join(';');
}

// ---------------------------------------------------------------------------
// 2. Canonical Relational Table Schemas for SDS ($OMM, $SIT, $TRK, $LKS)
// ---------------------------------------------------------------------------

export const SDS_SQL_TABLES = Object.freeze({
  OMM: {
    defaultTable: 'sds_omm',
    primaryKey: 'NORAD_CAT_ID',
    columns: [
      { name: 'NORAD_CAT_ID', sqlType: 'INTEGER PRIMARY KEY', kind: 'int' },
      { name: 'OBJECT_NAME', sqlType: 'TEXT', kind: 'string' },
      { name: 'OBJECT_ID', sqlType: 'TEXT', kind: 'string' },
      { name: 'CENTER_NAME', sqlType: 'TEXT', kind: 'string' },
      { name: 'TIME_SYSTEM', sqlType: 'TEXT', kind: 'string' },
      { name: 'MEAN_ELEMENT_THEORY', sqlType: 'TEXT', kind: 'string' },
      { name: 'EPOCH', sqlType: 'TEXT', kind: 'string' },
      { name: 'MEAN_MOTION', sqlType: 'REAL', kind: 'number' },
      { name: 'ECCENTRICITY', sqlType: 'REAL', kind: 'number' },
      { name: 'INCLINATION', sqlType: 'REAL', kind: 'number' },
      { name: 'RA_OF_ASC_NODE', sqlType: 'REAL', kind: 'number' },
      { name: 'ARG_OF_PERICENTER', sqlType: 'REAL', kind: 'number' },
      { name: 'MEAN_ANOMALY', sqlType: 'REAL', kind: 'number' },
      { name: 'BSTAR', sqlType: 'REAL', kind: 'number' },
      { name: 'ELEMENT_SET_NO', sqlType: 'INTEGER', kind: 'int' },
      { name: 'REV_AT_EPOCH', sqlType: 'REAL', kind: 'number' },
      { name: 'CLASSIFICATION_TYPE', sqlType: 'TEXT', kind: 'string' },
      { name: 'CLASSIFICATION', sqlType: 'TEXT', kind: 'string' },
      { name: 'ORIGINATOR', sqlType: 'TEXT', kind: 'string' },
      { name: 'CREATION_DATE', sqlType: 'TEXT', kind: 'string' },
      { name: 'MESSAGE_ID', sqlType: 'TEXT', kind: 'string' },
      { name: 'COVARIANCE', sqlType: 'TEXT', kind: 'float_array' },
    ],
  },
  SIT: {
    defaultTable: 'sds_sit',
    primaryKey: 'ID',
    columns: [
      { name: 'ID', sqlType: 'TEXT PRIMARY KEY', kind: 'string' },
      { name: 'NAME', sqlType: 'TEXT', kind: 'string' },
      { name: 'ABBREVIATION', sqlType: 'TEXT', kind: 'string' },
      { name: 'SITE_TYPE', sqlType: 'TEXT', kind: 'string' },
      { name: 'NETWORK', sqlType: 'TEXT', kind: 'string' },
      { name: 'LATITUDE', sqlType: 'REAL', kind: 'number' },
      { name: 'LONGITUDE', sqlType: 'REAL', kind: 'number' },
      { name: 'ALTITUDE', sqlType: 'REAL', kind: 'number' },
      { name: 'CLASSIFICATION', sqlType: 'TEXT', kind: 'string' },
      { name: 'SOURCE', sqlType: 'TEXT', kind: 'string' },
      { name: 'TASKABLE', sqlType: 'INTEGER', kind: 'bool' },
      { name: 'OPERATIONAL_STATUS', sqlType: 'TEXT', kind: 'string' },
      { name: 'LIFECYCLE_STATUS', sqlType: 'TEXT', kind: 'string' },
      { name: 'CENTER_NAME', sqlType: 'TEXT', kind: 'string' },
      { name: 'DESCRIPTION', sqlType: 'TEXT', kind: 'string' },
    ],
  },
  TRK: {
    defaultTable: 'sds_trk',
    primaryKey: 'ID',
    columns: [
      { name: 'ID', sqlType: 'TEXT PRIMARY KEY', kind: 'string' },
      { name: 'TRK_ID', sqlType: 'TEXT', kind: 'string' },
      { name: 'MSG_TS', sqlType: 'TEXT', kind: 'string' },
      { name: 'TS', sqlType: 'TEXT', kind: 'string' },
      { name: 'SENSOR_ID', sqlType: 'TEXT', kind: 'string' },
      { name: 'OBJ_ID', sqlType: 'TEXT', kind: 'string' },
      { name: 'OBJ_TYPE', sqlType: 'TEXT', kind: 'string' },
      { name: 'TRK_STAT', sqlType: 'TEXT', kind: 'string' },
      { name: 'ENVIRONMENT', sqlType: 'TEXT', kind: 'string' },
      { name: 'TRK_CONF', sqlType: 'REAL', kind: 'number' },
      { name: 'LAT', sqlType: 'REAL', kind: 'number' },
      { name: 'LON', sqlType: 'REAL', kind: 'number' },
      { name: 'ALT', sqlType: 'REAL', kind: 'number' },
      { name: 'SPD', sqlType: 'REAL', kind: 'number' },
      { name: 'HDNG', sqlType: 'REAL', kind: 'number' },
      { name: 'CALL_SIGN', sqlType: 'TEXT', kind: 'string' },
      { name: 'MULTI_SOURCE', sqlType: 'INTEGER', kind: 'bool' },
      { name: 'ECEF_POS', sqlType: 'TEXT', kind: 'float_array' },
      { name: 'ECEF_VEL', sqlType: 'TEXT', kind: 'float_array' },
      { name: 'SRC_IDS', sqlType: 'TEXT', kind: 'string_array' },
    ],
  },
  LKS: {
    defaultTable: 'sds_lks',
    primaryKey: 'ID',
    columns: [
      { name: 'ID', sqlType: 'TEXT PRIMARY KEY', kind: 'string' },
      { name: 'ID_ON_ORBIT1', sqlType: 'TEXT', kind: 'string' },
      { name: 'SAT_NO1', sqlType: 'INTEGER', kind: 'int' },
      { name: 'ID_ON_ORBIT2', sqlType: 'TEXT', kind: 'string' },
      { name: 'SAT_NO2', sqlType: 'INTEGER', kind: 'int' },
      { name: 'CONSTELLATION', sqlType: 'TEXT', kind: 'string' },
      { name: 'LINK_NAME', sqlType: 'TEXT', kind: 'string' },
      { name: 'LINK_TYPE', sqlType: 'TEXT', kind: 'string' },
      { name: 'LINK_STATE', sqlType: 'TEXT', kind: 'string' },
      { name: 'BAND', sqlType: 'TEXT', kind: 'string' },
      { name: 'LINK_START_TIME', sqlType: 'TEXT', kind: 'string' },
      { name: 'LINK_STOP_TIME', sqlType: 'TEXT', kind: 'string' },
      { name: 'END_POINT1_NAME', sqlType: 'TEXT', kind: 'string' },
      { name: 'END_POINT1_LAT', sqlType: 'REAL', kind: 'number' },
      { name: 'END_POINT1_LON', sqlType: 'REAL', kind: 'number' },
      { name: 'END_POINT2_NAME', sqlType: 'TEXT', kind: 'string' },
      { name: 'DATA_RATE1_TO2', sqlType: 'REAL', kind: 'number' },
      { name: 'DATA_RATE2_TO1', sqlType: 'REAL', kind: 'number' },
      { name: 'SYS_CAP', sqlType: 'TEXT', kind: 'string' },
      { name: 'OPS_CAP', sqlType: 'TEXT', kind: 'string' },
    ],
  },
});

function assertSafeIdentifier(ident, label = 'SQL identifier') {
  if (typeof ident !== 'string' || !SAFE_SQL_IDENT_RE.test(ident)) {
    throw new Error(`Unsafe ${label}: "${ident}"`);
  }
  return ident;
}

/**
 * Strip single-quoted string literals and SQL comments so stacked multi-statement
 * injection (`; DROP TABLE ...`) can be detected cleanly without false positives.
 */
function assertSingleSqlStatement(sql) {
  const s = String(sql ?? '').trim();
  if (!s) throw new Error('SQL statement must be non-empty');
  let inSingle = false;
  let inDouble = false;
  let inLineComment = false;
  let inBlockComment = false;
  let sawSemicolon = false;

  for (let i = 0; i < s.length; i += 1) {
    const ch = s[i];
    const next = s[i + 1];
    if (inLineComment) {
      if (ch === '\n') inLineComment = false;
      continue;
    }
    if (inBlockComment) {
      if (ch === '*' && next === '/') {
        inBlockComment = false;
        i += 1;
      }
      continue;
    }
    if (inSingle) {
      if (ch === "'" && next === "'") {
        i += 1;
      } else if (ch === "'") {
        inSingle = false;
      }
      continue;
    }
    if (inDouble) {
      if (ch === '"' && next === '"') {
        i += 1;
      } else if (ch === '"') {
        inDouble = false;
      }
      continue;
    }

    if (ch === '-' && next === '-') {
      inLineComment = true;
      i += 1;
    } else if (ch === '/' && next === '*') {
      inBlockComment = true;
      i += 1;
    } else if (ch === "'") {
      inSingle = true;
    } else if (ch === '"') {
      inDouble = true;
    } else if (ch === ';') {
      if (sawSemicolon) {
        throw new Error('Stacked multi-statement SQL is prohibited; execute one parameterized statement at a time');
      }
      sawSemicolon = true;
    } else if (sawSemicolon && !/\s/.test(ch)) {
      throw new Error('Stacked multi-statement SQL is prohibited; execute one parameterized statement at a time');
    }
  }
  return s;
}

function toSqlValue(col, value) {
  if (value === undefined || value === null) return null;
  switch (col.kind) {
    case 'bool':
      return value ? 1 : 0;
    case 'int':
      return Math.trunc(Number(value));
    case 'number':
      return Number(value);
    case 'float_array':
      return Array.isArray(value) ? JSON.stringify(value.map(Number)) : String(value);
    case 'string_array':
      return Array.isArray(value) ? JSON.stringify(value.map(String)) : String(value);
    case 'string':
    default:
      return String(value);
  }
}

function fromSqlValue(col, value) {
  if (value === undefined || value === null) return undefined;
  switch (col.kind) {
    case 'bool':
      return Number(value) !== 0;
    case 'int':
      return Math.trunc(Number(value));
    case 'number':
      return Number(value);
    case 'float_array':
      return typeof value === 'string' ? JSON.parse(value).map(Number) : value;
    case 'string_array':
      return typeof value === 'string' ? JSON.parse(value).map(String) : value;
    case 'string':
    default:
      return String(value);
  }
}

// ---------------------------------------------------------------------------
// 3. Parameterized SQL / ODBC Bridge Engine
// ---------------------------------------------------------------------------

export class SqlOdbcBridge {
  /**
   * @param {string | { dsn?: string, database?: string }} options
   */
  constructor(options = {}) {
    if (typeof options === 'string') {
      this.connectionConfig = parseOdbcConnectionString(options);
    } else if (options?.dsn) {
      this.connectionConfig = parseOdbcConnectionString(options.dsn);
    } else {
      this.connectionConfig = {
        dialect: 'sqlite',
        driver: 'SQLite3 ODBC Driver',
        dsn: null,
        server: null,
        port: null,
        database: options?.database ?? ':memory:',
        uid: null,
        pwd: null,
        sslMode: null,
        params: { Driver: 'SQLite3 ODBC Driver', Database: options?.database ?? ':memory:' },
        normalizedParams: { driver: 'SQLite3 ODBC Driver', database: options?.database ?? ':memory:' },
      };
    }

    const dbTarget = this.connectionConfig.database || ':memory:';
    this.db = new DatabaseSync(dbTarget);
    this.closed = false;
  }

  /**
   * Execute a strictly parameterized SELECT / returning SQL statement.
   * @param {string} sql
   * @param {Array<any> | Record<string, any>} [params]
   */
  query(sql, params = []) {
    this.#assertOpen();
    const cleanSql = assertSingleSqlStatement(sql);
    const stmt = this.db.prepare(cleanSql);
    if (Array.isArray(params)) {
      return stmt.all(...params).map((row) => ({ ...row }));
    }
    if (params && typeof params === 'object') {
      return stmt.all(params).map((row) => ({ ...row }));
    }
    return stmt.all().map((row) => ({ ...row }));
  }

  /**
   * Execute a strictly parameterized DDL / DML statement (CREATE TABLE, INSERT, UPDATE, DELETE).
   * @param {string} sql
   * @param {Array<any> | Record<string, any>} [params]
   */
  execute(sql, params = []) {
    this.#assertOpen();
    const cleanSql = assertSingleSqlStatement(sql);
    const stmt = this.db.prepare(cleanSql);
    if (Array.isArray(params)) {
      return stmt.run(...params);
    }
    if (params && typeof params === 'object') {
      return stmt.run(params);
    }
    return stmt.run();
  }

  /**
   * Ensure the relational table for an SDS schema ($OMM, $SIT, $TRK, $LKS) exists.
   */
  ensureSdsTable(schema, tableName = undefined) {
    const code = normalizeSchemaCode(schema);
    const spec = SDS_SQL_TABLES[code];
    if (!spec) {
      throw new Error(`No relational SDS mapping for schema "${code}"`);
    }
    const table = assertSafeIdentifier(tableName ?? spec.defaultTable, 'table name');
    const colDefs = spec.columns.map((c) => `"${c.name}" ${c.sqlType}`).join(', ');
    this.execute(`CREATE TABLE IF NOT EXISTS "${table}" (${colDefs})`);
    return { schema: code, tableName: table, columns: spec.columns.map((c) => c.name) };
  }

  /**
   * Export canonical SDS records (objects or binary FlatBuffer frames) into a relational SQL table
   * using strictly parameterized prepared statements inside a transaction.
   */
  exportSDSToSQL(schema, records, { tableName = undefined, upsert = true } = {}) {
    this.#assertOpen();
    const code = normalizeSchemaCode(schema);
    const spec = SDS_SQL_TABLES[code];
    if (!spec) {
      throw new Error(`No relational SDS mapping for schema "${code}"`);
    }
    const { tableName: table } = this.ensureSdsTable(code, tableName);
    const colNames = spec.columns.map((c) => `"${c.name}"`).join(', ');
    const placeholders = spec.columns.map(() => '?').join(', ');
    const verb = upsert ? 'INSERT OR REPLACE' : 'INSERT';
    const insertStmt = this.db.prepare(`${verb} INTO "${table}" (${colNames}) VALUES (${placeholders})`);

    let written = 0;
    this.db.exec('BEGIN');
    try {
      for (const item of records) {
        const rec = item instanceof Uint8Array
          ? decodeSdsFlatBuffer(item).record
          : item;
        const values = spec.columns.map((col) => toSqlValue(col, rec[col.name]));
        insertStmt.run(...values);
        written += 1;
      }
      this.db.exec('COMMIT');
    } catch (err) {
      this.db.exec('ROLLBACK');
      throw err;
    }

    return { schema: code, tableName: table, exportedCount: written };
  }

  /**
   * Ingest rows from a relational SQL table back into canonical SDS records
   * (and optionally binary size-prefixed FlatBuffer frames) using parameterized queries.
   */
  ingestTableToSDS(schema, {
    tableName = undefined,
    whereSql = '',
    params = [],
    orderBy = undefined,
    limit = undefined,
    encodeFlatBuffers = false,
  } = {}) {
    this.#assertOpen();
    const code = normalizeSchemaCode(schema);
    const spec = SDS_SQL_TABLES[code];
    if (!spec) {
      throw new Error(`No relational SDS mapping for schema "${code}"`);
    }
    const table = assertSafeIdentifier(tableName ?? spec.defaultTable, 'table name');
    const selectCols = spec.columns.map((c) => `"${c.name}"`).join(', ');
    let sql = `SELECT ${selectCols} FROM "${table}"`;
    const queryParams = Array.isArray(params) ? [...params] : params;

    if (whereSql && whereSql.trim()) {
      assertSingleSqlStatement(`SELECT 1 WHERE ${whereSql}`);
      sql += ` WHERE ${whereSql}`;
    }
    if (orderBy) {
      const safeOrder = assertSafeIdentifier(orderBy, 'ORDER BY column');
      sql += ` ORDER BY "${safeOrder}" ASC`;
    }
    if (limit !== undefined) {
      const lim = Math.trunc(Number(limit));
      if (!Number.isInteger(lim) || lim < 0) {
        throw new Error(`Invalid SQL LIMIT: ${limit}`);
      }
      sql += ` LIMIT ${lim}`;
    }

    const rows = this.query(sql, queryParams);
    const fileId = `$${code}`;
    const records = rows.map((row) => {
      const rec = { $schema: fileId };
      for (const col of spec.columns) {
        const val = fromSqlValue(col, row[col.name]);
        if (val !== undefined) {
          rec[col.name] = val;
        }
      }
      return rec;
    });

    if (!encodeFlatBuffers) {
      return { schema: code, fileId, tableName: table, count: records.length, records };
    }
    const frames = records.map((rec) => encodeSdsFlatBuffer(code, rec, { sizePrefixed: true }));
    return { schema: code, fileId, tableName: table, count: records.length, records, frames };
  }

  close() {
    if (!this.closed) {
      this.db.close();
      this.closed = true;
    }
  }

  #assertOpen() {
    if (this.closed) {
      throw new Error('SqlOdbcBridge connection is closed');
    }
  }
}
