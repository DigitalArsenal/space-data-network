/**
 * Yamcs XTCE Operations Gateway — Independent Command-Admission Policy Gate
 * & Persistent At-Most-Once Command Execution Ledger.
 *
 * Security & safety invariants:
 * - Independent policy gate enforces command allowlisting, parameter type/range
 *   bounds, constant-time SHA-256 operator authorization token verification, and
 *   active safety interlocks BEFORE framing or dispatching any command.
 * - Persistent append-only JSONL ledger (O_NOFOLLOW + fsync) guarantees
 *   at-most-once command execution across restarts, rejecting any duplicate
 *   `commandId` replay with `DUPLICATE_COMMAND_REJECTED` and recording the
 *   FIPS 180-4 SHA-256 of the framed XTCE command bytes.
 */
import * as crypto from 'node:crypto';
import * as fs from 'node:fs';
import * as path from 'node:path';

import { parseXTCE } from './parser.js';
import {
  CFS_SDS_TAG,
  encodeCcsdsCfsPacket,
  type CfsUdpBridge,
} from './cfs-sbn-bridge.js';

const O_NOFOLLOW = fs.constants.O_NOFOLLOW ?? 0;
const SHA256_HEX_RE = /^[0-9a-f]{64}$/;

export type YamcsArgType = 'number' | 'integer' | 'string' | 'boolean' | 'enum';

export interface YamcsArgumentRule {
  type: YamcsArgType;
  required?: boolean;
  min?: number;
  max?: number;
  allowedValues?: Array<string | number>;
}

export interface YamcsAllowedCommandRule {
  commandName: string;
  apid: number;
  functionCode: number;
  arguments: Record<string, YamcsArgumentRule>;
  /** Interlock names that block this command when active (default: all active interlocks if true). */
  blockedByInterlocks?: string[] | boolean;
}

export interface YamcsOperatorCredential {
  operatorId: string;
  /** Lowercase 64-hex SHA-256 digest of the operator authorization token. */
  tokenSha256: string;
  roles?: string[];
}

export interface YamcsAdmissionPolicy {
  allowedCommands: Record<string, YamcsAllowedCommandRule>;
  authorizedOperators: YamcsOperatorCredential[];
  initialInterlocks?: string[];
}

export interface YamcsCommandRequest {
  commandId: string;
  commandName: string;
  arguments: Record<string, string | number | boolean>;
  operatorToken: string;
  timestampUtc?: string;
}

export type YamcsDecisionStatus =
  | 'ADMITTED'
  | 'DUPLICATE_COMMAND_REJECTED'
  | 'UNAUTHORIZED_OPERATOR'
  | 'COMMAND_NOT_ALLOWLISTED'
  | 'SAFETY_INTERLOCK_ACTIVE'
  | 'PARAMETER_OUT_OF_BOUNDS';

export interface YamcsLedgerEntry {
  sequenceNumber: number;
  commandId: string;
  commandName: string;
  status: YamcsDecisionStatus;
  reason?: string;
  operatorId: string | null;
  commandFrameSha256: string | null;
  framedByteLength: number;
  timestampUtc: string;
  previousEntryHash: string;
  entryHash: string;
}

export interface YamcsCommandDecision {
  admitted: boolean;
  status: YamcsDecisionStatus;
  reason?: string;
  commandId: string;
  commandName: string;
  operatorId: string | null;
  commandFrameSha256: string | null;
  framedBytes?: Uint8Array;
  ledgerEntry: YamcsLedgerEntry;
  originalRecord?: YamcsLedgerEntry;
}

export interface YamcsGatewayOptions {
  ledgerPath: string;
  policy: YamcsAdmissionPolicy;
  cfsDispatch?: {
    bridge: CfsUdpBridge;
    targetPort: number;
    targetHost?: string;
  };
}

export function hashOperatorToken(token: string): string {
  return crypto.createHash('sha256').update(token, 'utf8').digest('hex');
}

function sha256Hex(data: Uint8Array | string): string {
  return crypto.createHash('sha256').update(data).digest('hex');
}

function canonicalJson(value: unknown): string {
  if (value === null || typeof value !== 'object') return JSON.stringify(value);
  if (Array.isArray(value)) {
    return `[${value.map((v) => (v === undefined ? 'null' : canonicalJson(v))).join(',')}]`;
  }
  const obj = value as Record<string, unknown>;
  const keys = Object.keys(obj)
    .filter((k) => obj[k] !== undefined)
    .sort();
  return `{${keys.map((k) => `${JSON.stringify(k)}:${canonicalJson(obj[k])}`).join(',')}}`;
}

function assertNotSymlinkSync(targetPath: string): void {
  try {
    const st = fs.lstatSync(targetPath);
    if (st.isSymbolicLink()) {
      throw new Error(`Refusing symbolic link path: ${targetPath}`);
    }
  } catch (err) {
    const code = (err as NodeJS.ErrnoException)?.code;
    if (code !== 'ENOENT') throw err;
  }
}

/**
 * Deterministically frame an XTCE command and its validated arguments into a
 * binary command buffer carrying magic `XTC1` + APID + functionCode + payload.
 */
export function encodeXtceCommandFrame(
  rule: YamcsAllowedCommandRule,
  commandId: string,
  args: Record<string, string | number | boolean>,
): Uint8Array {
  const payloadText = canonicalJson({
    commandId,
    commandName: rule.commandName,
    apid: rule.apid,
    functionCode: rule.functionCode,
    arguments: args,
  });
  const payloadBytes = Buffer.from(payloadText, 'utf8');
  const frame = new Uint8Array(12 + payloadBytes.byteLength);
  const view = new DataView(frame.buffer, frame.byteOffset, frame.byteLength);
  // Magic: "XTC1"
  frame[0] = 0x58;
  frame[1] = 0x54;
  frame[2] = 0x43;
  frame[3] = 0x31;
  view.setUint16(4, rule.apid & 0x7ff, false);
  view.setUint8(6, rule.functionCode & 0xff);
  view.setUint8(7, 1); // framing version
  view.setUint32(8, payloadBytes.byteLength, false);
  frame.set(payloadBytes, 12);
  return frame;
}

/**
 * Derive a baseline allowlisted command policy from an XTCE XML document's
 * `CommandMetaData` (`MetaCommandSet` + `ArgumentTypeSet`).
 */
export function createCommandPolicyFromXtce(
  xtceXml: string,
  options: {
    authorizedOperators: YamcsOperatorCredential[];
    baseApid?: number;
    initialInterlocks?: string[];
  },
): YamcsAdmissionPolicy {
  const parsed = parseXTCE(xtceXml);
  const allowedCommands: Record<string, YamcsAllowedCommandRule> = {};
  const baseApid = options.baseApid ?? 0x180;

  let idx = 0;
  for (const cmd of parsed.commands.commands) {
    const cmdName = cmd['@_name'];
    if (!cmdName) continue;
    const rawArgs = cmd.ArgumentList?.Argument;
    const argList = Array.isArray(rawArgs) ? rawArgs : rawArgs ? [rawArgs] : [];
    const argRules: Record<string, YamcsArgumentRule> = {};

    for (const arg of argList) {
      const argName = arg['@_name'];
      const typeRef = arg['@_argumentTypeRef'];
      const typeInfo = parsed.commands.argumentTypes.get(typeRef);
      if (!typeInfo) {
        argRules[argName] = { type: 'string', required: true };
        continue;
      }
      if (typeInfo.type === 'integer') {
        argRules[argName] = {
          type: 'integer',
          required: true,
          min: typeInfo.validRange?.minInclusive,
          max: typeInfo.validRange?.maxInclusive,
        };
      } else if (typeInfo.type === 'float') {
        argRules[argName] = {
          type: 'number',
          required: true,
          min: typeInfo.validRange?.minInclusive,
          max: typeInfo.validRange?.maxInclusive,
        };
      } else if (typeInfo.type === 'boolean') {
        argRules[argName] = { type: 'boolean', required: true };
      } else if (typeInfo.type === 'enumerated') {
        argRules[argName] = {
          type: 'enum',
          required: true,
          allowedValues: (typeInfo.enumerations ?? []).map((e) => e.label),
        };
      } else {
        argRules[argName] = { type: 'string', required: true };
      }
    }

    allowedCommands[cmdName] = {
      commandName: cmdName,
      apid: (baseApid + idx) & 0x7ff,
      functionCode: idx & 0xff,
      arguments: argRules,
      blockedByInterlocks: true,
    };
    idx += 1;
  }

  return {
    allowedCommands,
    authorizedOperators: options.authorizedOperators,
    initialInterlocks: options.initialInterlocks,
  };
}

export class YamcsOpsGateway {
  readonly ledgerPath: string;
  private readonly policy: YamcsAdmissionPolicy;
  private readonly cfsDispatch?: YamcsGatewayOptions['cfsDispatch'];
  private readonly activeInterlocks = new Set<string>();
  private readonly ledgerEntries: YamcsLedgerEntry[] = [];
  private readonly executedCommandIndex = new Map<string, YamcsLedgerEntry>();

  constructor(options: YamcsGatewayOptions) {
    this.ledgerPath = path.resolve(options.ledgerPath);
    this.policy = options.policy;
    this.cfsDispatch = options.cfsDispatch;
    for (const il of options.policy.initialInterlocks ?? []) {
      this.activeInterlocks.add(il);
    }
    this.reloadLedger();
  }

  /** Reload persistent at-most-once command ledger from disk (O_NOFOLLOW). */
  reloadLedger(): void {
    this.ledgerEntries.length = 0;
    this.executedCommandIndex.clear();
    if (!fs.existsSync(this.ledgerPath)) {
      return;
    }
    assertNotSymlinkSync(this.ledgerPath);
    const fd = fs.openSync(this.ledgerPath, fs.constants.O_RDONLY | O_NOFOLLOW);
    try {
      const content = fs.readFileSync(fd, 'utf8');
      const lines = content.split('\n').filter((l) => l.trim().length > 0);
      for (const line of lines) {
        const entry = JSON.parse(line) as YamcsLedgerEntry;
        this.ledgerEntries.push(entry);
        if (entry.status === 'ADMITTED') {
          this.executedCommandIndex.set(entry.commandId, entry);
        }
      }
    } finally {
      fs.closeSync(fd);
    }
  }

  setInterlock(name: string, active: boolean): void {
    if (active) this.activeInterlocks.add(name);
    else this.activeInterlocks.delete(name);
  }

  getActiveInterlocks(): string[] {
    return [...this.activeInterlocks].sort();
  }

  getCommandRecord(commandId: string): YamcsLedgerEntry | null {
    const rec = this.executedCommandIndex.get(commandId);
    return rec ? { ...rec } : null;
  }

  listLedger(): YamcsLedgerEntry[] {
    return this.ledgerEntries.map((e) => ({ ...e }));
  }

  verifyLedgerIntegrity(): { ok: boolean; entryCount: number; errors: string[] } {
    const errors: string[] = [];
    let expectedPrev = '0'.repeat(64);
    for (let i = 0; i < this.ledgerEntries.length; i++) {
      const entry = this.ledgerEntries[i];
      if (!entry) continue;
      if (entry.sequenceNumber !== i + 1) {
        errors.push(`Entry ${i}: expected sequenceNumber ${i + 1}, got ${entry.sequenceNumber}`);
      }
      if (entry.previousEntryHash !== expectedPrev) {
        errors.push(
          `Entry ${entry.sequenceNumber}: previousEntryHash mismatch (expected ${expectedPrev}, got ${entry.previousEntryHash})`,
        );
      }
      const { entryHash, ...body } = entry;
      const recomputed = sha256Hex(canonicalJson(body));
      if (recomputed !== entryHash) {
        errors.push(
          `Entry ${entry.sequenceNumber}: entryHash tamper detected (expected ${entryHash}, actual ${recomputed})`,
        );
      }
      expectedPrev = entryHash;
    }
    return { ok: errors.length === 0, entryCount: this.ledgerEntries.length, errors };
  }

  private authenticateOperator(token: string): string | null {
    if (typeof token !== 'string' || token.length === 0) return null;
    const presentedBuf = Buffer.from(hashOperatorToken(token), 'hex');
    for (const op of this.policy.authorizedOperators) {
      if (!SHA256_HEX_RE.test(op.tokenSha256)) continue;
      const expectedBuf = Buffer.from(op.tokenSha256, 'hex');
      if (
        presentedBuf.length === expectedBuf.length &&
        crypto.timingSafeEqual(presentedBuf, expectedBuf)
      ) {
        return op.operatorId;
      }
    }
    return null;
  }

  private validateArguments(
    rule: YamcsAllowedCommandRule,
    args: Record<string, string | number | boolean>,
  ): string | null {
    const provided = args ?? {};
    for (const key of Object.keys(provided)) {
      if (!(key in rule.arguments)) {
        return `Unknown argument "${key}" for command "${rule.commandName}".`;
      }
    }

    for (const [argName, argRule] of Object.entries(rule.arguments)) {
      const val = provided[argName];
      if (val === undefined) {
        if (argRule.required !== false) {
          return `Missing required argument "${argName}" for command "${rule.commandName}".`;
        }
        continue;
      }

      if (argRule.type === 'integer') {
        if (typeof val !== 'number' || !Number.isInteger(val)) {
          return `Argument "${argName}" must be an integer, got ${JSON.stringify(val)}.`;
        }
        if (argRule.min !== undefined && val < argRule.min) {
          return `Argument "${argName}" (${val}) is below minimum ${argRule.min}.`;
        }
        if (argRule.max !== undefined && val > argRule.max) {
          return `Argument "${argName}" (${val}) exceeds maximum ${argRule.max}.`;
        }
      } else if (argRule.type === 'number') {
        if (typeof val !== 'number' || !Number.isFinite(val)) {
          return `Argument "${argName}" must be a finite number, got ${JSON.stringify(val)}.`;
        }
        if (argRule.min !== undefined && val < argRule.min) {
          return `Argument "${argName}" (${val}) is below minimum ${argRule.min}.`;
        }
        if (argRule.max !== undefined && val > argRule.max) {
          return `Argument "${argName}" (${val}) exceeds maximum ${argRule.max}.`;
        }
      } else if (argRule.type === 'boolean') {
        if (typeof val !== 'boolean') {
          return `Argument "${argName}" must be a boolean, got ${JSON.stringify(val)}.`;
        }
      } else if (argRule.type === 'enum') {
        if (
          (typeof val !== 'string' && typeof val !== 'number') ||
          !argRule.allowedValues?.includes(val)
        ) {
          return `Argument "${argName}" (${JSON.stringify(val)}) is not in allowed enum [${(argRule.allowedValues ?? []).join(', ')}].`;
        }
      } else if (argRule.type === 'string') {
        if (typeof val !== 'string') {
          return `Argument "${argName}" must be a string, got ${JSON.stringify(val)}.`;
        }
      }
    }
    return null;
  }

  private appendLedgerEntry(params: {
    commandId: string;
    commandName: string;
    status: YamcsDecisionStatus;
    reason?: string;
    operatorId: string | null;
    commandFrameSha256: string | null;
    framedByteLength: number;
    timestampUtc: string;
  }): YamcsLedgerEntry {
    const dir = path.dirname(this.ledgerPath);
    fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
    assertNotSymlinkSync(dir);
    assertNotSymlinkSync(this.ledgerPath);

    const last = this.ledgerEntries[this.ledgerEntries.length - 1];
    const previousEntryHash = last ? last.entryHash : '0'.repeat(64);
    const sequenceNumber = this.ledgerEntries.length + 1;

    const body = {
      sequenceNumber,
      commandId: params.commandId,
      commandName: params.commandName,
      status: params.status,
      ...(params.reason ? { reason: params.reason } : {}),
      operatorId: params.operatorId,
      commandFrameSha256: params.commandFrameSha256,
      framedByteLength: params.framedByteLength,
      timestampUtc: params.timestampUtc,
      previousEntryHash,
    };
    const entry: YamcsLedgerEntry = {
      ...body,
      entryHash: sha256Hex(canonicalJson(body)),
    };

    const fd = fs.openSync(
      this.ledgerPath,
      fs.constants.O_WRONLY | fs.constants.O_CREAT | fs.constants.O_APPEND | O_NOFOLLOW,
      0o600,
    );
    try {
      fs.writeFileSync(fd, `${JSON.stringify(entry)}\n`, 'utf8');
      fs.fsyncSync(fd);
    } finally {
      fs.closeSync(fd);
    }

    this.ledgerEntries.push(entry);
    if (entry.status === 'ADMITTED') {
      this.executedCommandIndex.set(entry.commandId, entry);
    }
    return entry;
  }

  /**
   * Evaluate a command through the independent admission gate and at-most-once
   * persistent execution ledger.
   */
  async submitCommand(request: YamcsCommandRequest): Promise<YamcsCommandDecision> {
    const commandId = String(request.commandId ?? '').trim();
    const commandName = String(request.commandName ?? '').trim();
    const timestampUtc = request.timestampUtc ?? new Date().toISOString();

    if (!commandId) {
      throw new Error('commandId must be a non-empty string.');
    }

    // 1. At-most-once duplicate replay check (FIRST — before dispatch!)
    const prior = this.executedCommandIndex.get(commandId);
    if (prior) {
      const reason = `Command "${commandId}" was already admitted at sequence #${prior.sequenceNumber} (${prior.timestampUtc}); at-most-once replay refused.`;
      const entry = this.appendLedgerEntry({
        commandId,
        commandName,
        status: 'DUPLICATE_COMMAND_REJECTED',
        reason,
        operatorId: this.authenticateOperator(request.operatorToken),
        commandFrameSha256: prior.commandFrameSha256,
        framedByteLength: prior.framedByteLength,
        timestampUtc,
      });
      return {
        admitted: false,
        status: 'DUPLICATE_COMMAND_REJECTED',
        reason,
        commandId,
        commandName,
        operatorId: entry.operatorId,
        commandFrameSha256: prior.commandFrameSha256,
        ledgerEntry: entry,
        originalRecord: { ...prior },
      };
    }

    // 2. Operator authorization gate
    const operatorId = this.authenticateOperator(request.operatorToken);
    if (!operatorId) {
      const reason = 'Operator authorization token rejected.';
      const entry = this.appendLedgerEntry({
        commandId,
        commandName,
        status: 'UNAUTHORIZED_OPERATOR',
        reason,
        operatorId: null,
        commandFrameSha256: null,
        framedByteLength: 0,
        timestampUtc,
      });
      return {
        admitted: false,
        status: 'UNAUTHORIZED_OPERATOR',
        reason,
        commandId,
        commandName,
        operatorId: null,
        commandFrameSha256: null,
        ledgerEntry: entry,
      };
    }

    // 3. Command allowlist gate
    const rule = this.policy.allowedCommands[commandName];
    if (!rule) {
      const reason = `Command "${commandName}" is not in the admitted command allowlist.`;
      const entry = this.appendLedgerEntry({
        commandId,
        commandName,
        status: 'COMMAND_NOT_ALLOWLISTED',
        reason,
        operatorId,
        commandFrameSha256: null,
        framedByteLength: 0,
        timestampUtc,
      });
      return {
        admitted: false,
        status: 'COMMAND_NOT_ALLOWLISTED',
        reason,
        commandId,
        commandName,
        operatorId,
        commandFrameSha256: null,
        ledgerEntry: entry,
      };
    }

    // 4. Safety interlock gate
    const blockedBy = rule.blockedByInterlocks;
    const trippedInterlocks: string[] = [];
    if (blockedBy === true) {
      trippedInterlocks.push(...this.activeInterlocks);
    } else if (Array.isArray(blockedBy)) {
      for (const name of blockedBy) {
        if (this.activeInterlocks.has(name)) trippedInterlocks.push(name);
      }
    }
    if (trippedInterlocks.length > 0) {
      trippedInterlocks.sort();
      const reason = `Command "${commandName}" blocked by active safety interlock(s): ${trippedInterlocks.join(', ')}.`;
      const entry = this.appendLedgerEntry({
        commandId,
        commandName,
        status: 'SAFETY_INTERLOCK_ACTIVE',
        reason,
        operatorId,
        commandFrameSha256: null,
        framedByteLength: 0,
        timestampUtc,
      });
      return {
        admitted: false,
        status: 'SAFETY_INTERLOCK_ACTIVE',
        reason,
        commandId,
        commandName,
        operatorId,
        commandFrameSha256: null,
        ledgerEntry: entry,
      };
    }

    // 5. Parameter type & range bounds gate
    const argError = this.validateArguments(rule, request.arguments);
    if (argError) {
      const entry = this.appendLedgerEntry({
        commandId,
        commandName,
        status: 'PARAMETER_OUT_OF_BOUNDS',
        reason: argError,
        operatorId,
        commandFrameSha256: null,
        framedByteLength: 0,
        timestampUtc,
      });
      return {
        admitted: false,
        status: 'PARAMETER_OUT_OF_BOUNDS',
        reason: argError,
        commandId,
        commandName,
        operatorId,
        commandFrameSha256: null,
        ledgerEntry: entry,
      };
    }

    // 6. Frame XTCE command bytes, persist to at-most-once ledger, and optionally dispatch over cFS UDP
    const framedBytes = encodeXtceCommandFrame(rule, commandId, request.arguments);
    const commandFrameSha256 = sha256Hex(framedBytes);

    const entry = this.appendLedgerEntry({
      commandId,
      commandName,
      status: 'ADMITTED',
      operatorId,
      commandFrameSha256,
      framedByteLength: framedBytes.byteLength,
      timestampUtc,
    });

    if (this.cfsDispatch) {
      const packetBytes = encodeCcsdsCfsPacket({
        packetType: 1, // Telecommand (TC)
        apid: rule.apid,
        sequenceCount: entry.sequenceNumber & 0x3fff,
        functionCode: rule.functionCode,
        sdsTag: CFS_SDS_TAG.XTC,
        payload: framedBytes,
      });
      await this.cfsDispatch.bridge.sendRawBytes(
        packetBytes,
        this.cfsDispatch.targetPort,
        this.cfsDispatch.targetHost ?? '127.0.0.1',
      );
    }

    return {
      admitted: true,
      status: 'ADMITTED',
      commandId,
      commandName,
      operatorId,
      commandFrameSha256,
      framedBytes,
      ledgerEntry: entry,
    };
  }
}
