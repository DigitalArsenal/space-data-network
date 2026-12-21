import {
  type DirectoryImportRequest,
  type DirectoryImportResult,
  type DirectoryNodeRecord,
  type DirectoryOrganizationRecord,
  type DirectoryRecordBase,
  type DirectoryRecordKind,
  type DirectorySnapshot,
  type DirectoryUserRecord,
} from './types';

export type {
  DirectoryAdapter,
  DirectoryImportRequest,
  DirectoryImportResult,
  DirectoryNodeRecord,
  DirectoryOrganizationRecord,
  DirectoryRecordBase,
  DirectoryRecordKind,
  DirectorySnapshot,
  DirectoryUserRecord,
} from './types';

export function createDirectorySnapshot(
  seed: Partial<DirectorySnapshot> & { query: string },
): DirectorySnapshot {
  return {
    query: normalizeDirectoryQuery(seed.query),
    nodes: seed.nodes ? seed.nodes.map(cloneDirectoryNodeRecord) : [],
    users: seed.users ? seed.users.map(cloneDirectoryUserRecord) : [],
    organizations: seed.organizations ? seed.organizations.map(cloneDirectoryOrganizationRecord) : [],
  };
}

export function cloneDirectorySnapshot(snapshot: DirectorySnapshot): DirectorySnapshot {
  return createDirectorySnapshot(snapshot);
}

export function normalizeDirectoryQuery(query: string): string {
  return String(query ?? '').trim();
}

export function normalizeDirectoryRecord(
  input: Record<string, unknown>,
  kind: 'node',
): DirectoryNodeRecord;
export function normalizeDirectoryRecord(
  input: Record<string, unknown>,
  kind: 'user',
): DirectoryUserRecord;
export function normalizeDirectoryRecord(
  input: Record<string, unknown>,
  kind: 'organization',
): DirectoryOrganizationRecord;
export function normalizeDirectoryRecord(
  input: Record<string, unknown>,
  kind: DirectoryRecordKind,
): DirectoryNodeRecord | DirectoryUserRecord | DirectoryOrganizationRecord;
export function normalizeDirectoryRecord(
  input: Record<string, unknown>,
  kind: DirectoryRecordKind,
): DirectoryNodeRecord | DirectoryUserRecord | DirectoryOrganizationRecord {
  const peerId = pickString(input, kind === 'organization'
    ? ['peer_id', 'peerId', 'organization_id', 'ORGANIZATION_ID', 'organizationId']
    : ['peer_id', 'peerId']) ?? '';
  const base: DirectoryRecordBase = {
    kind,
    peer_id: peerId,
    dn: pickString(input, ['dn', 'display_name', 'displayName', 'name']) ?? undefined,
    legal_name: pickString(input, ['legal_name', 'legalName']) ?? undefined,
    bitcoin_address: pickString(input, ['bitcoin_address', 'bitcoinAddress']) ?? undefined,
    epm_cid: pickString(input, ['epm_cid', 'epmCid']) ?? undefined,
    epm_json: pickEPMJSON(input),
    source: pickString(input, ['source']) ?? undefined,
    updated_at: pickNumber(input, ['updated_at', 'updatedAt']) ?? undefined,
  };
  return base as DirectoryNodeRecord | DirectoryUserRecord | DirectoryOrganizationRecord;
}

export function matchesDirectoryRecord(
  record: DirectoryRecordBase,
  query: string,
): boolean {
  const normalizedQuery = normalizeDirectoryQuery(query).toLowerCase();
  if (!normalizedQuery) {
    return true;
  }

  return [
    record.peer_id,
    record.dn,
    record.legal_name,
    record.bitcoin_address,
    record.epm_cid,
    typeof record.epm_json === 'string' ? record.epm_json : JSON.stringify(record.epm_json ?? ''),
    record.source,
  ].some((value) => String(value ?? '').toLowerCase().includes(normalizedQuery));
}

export function isDirectoryRecordKind(value: unknown): value is DirectoryRecordKind {
  return value === 'node' || value === 'user' || value === 'organization';
}

export function splitDirectoryRecords(
  records: Array<Record<string, unknown>>,
): DirectorySnapshot {
  const nodes: DirectoryNodeRecord[] = [];
  const users: DirectoryUserRecord[] = [];
  const organizations: DirectoryOrganizationRecord[] = [];

  for (const record of records) {
    const kind = inferDirectoryKind(record);
    if (kind === 'node') {
      nodes.push(normalizeDirectoryRecord(record, kind));
    } else if (kind === 'organization') {
      organizations.push(normalizeDirectoryRecord(record, kind));
    } else if (kind === 'user') {
      users.push(normalizeDirectoryRecord(record, kind));
    }
  }

  return createDirectorySnapshot({
    query: '',
    nodes,
    users,
    organizations,
  });
}

export function normalizeDirectoryImportResult(payload: unknown): DirectoryImportResult {
  if (!isRecord(payload)) {
    return { imported: 0, nodes: [], users: [], organizations: [] };
  }
  return {
    imported: pickNumber(payload, ['imported', 'count']) ?? 0,
    nodes: normalizeDirectoryImportItems(payload.nodes, 'node'),
    users: normalizeDirectoryImportItems(payload.users, 'user'),
    organizations: normalizeDirectoryImportItems(payload.organizations, 'organization'),
  };
}

export function normalizeDirectoryImportRequest(
  request: DirectoryImportRequest,
): DirectoryImportResult {
  const parsedVCard = request.vcard ? parseDirectoryVCard(request.vcard) : null;
  const rawRecord = request.epm_json ?? request.record ?? parsedVCard?.record;
  if (!rawRecord) {
    throw new Error('epm_json, record, or vcard is required');
  }

  const kind = request.kind
    ?? parsedVCard?.kind
    ?? inferDirectoryKind(rawRecord)
    ?? undefined;
  if (!kind || !isDirectoryRecordKind(kind)) {
    throw new Error('directory record kind is required');
  }

  const record = normalizeDirectoryRecord({
    ...rawRecord,
    kind,
    directory_kind: kind,
    epm_cid: request.epm_cid ?? parsedVCard?.epm_cid ?? pickString(rawRecord, ['epm_cid', 'epmCid']),
    source: request.source ?? pickString(rawRecord, ['source']) ?? 'manual-upload',
  }, kind);
  if (!record.peer_id) {
    throw new Error(`peer_id is required for ${kind} directory record`);
  }

  return {
    imported: 1,
    nodes: kind === 'node' ? [record as DirectoryNodeRecord] : [],
    users: kind === 'user' ? [record as DirectoryUserRecord] : [],
    organizations: kind === 'organization' ? [record as DirectoryOrganizationRecord] : [],
  };
}

export function inferDirectoryKind(record: Record<string, unknown>): DirectoryRecordKind | null {
  const rawKind = pickString(record, ['kind', 'directory_kind'])?.toLowerCase();
  if (rawKind === 'org') {
    return 'organization';
  }
  if (isDirectoryRecordKind(rawKind)) {
    return rawKind;
  }

  const entityType = pickEntityType(record, ['entity_type', 'ENTITY_TYPE', 'entityType']);
  if (entityType) {
    return entityType;
  }

  if (pickString(record, ['organization_id', 'ORGANIZATION_ID', 'organizationId'])) {
    return 'organization';
  }
  if (pickString(record, ['bitcoin_address', 'bitcoinAddress', 'epm_cid', 'epmCid'])) {
    return 'node';
  }
  return 'user';
}

export function pickDirectoryItems(payload: unknown): Array<Record<string, unknown>> {
  if (Array.isArray(payload)) {
    return payload.filter(isRecord);
  }
  if (!isRecord(payload)) {
    return [];
  }
  const candidates = ['results', 'items', 'records', 'nodes', 'users', 'organizations'];
  for (const key of candidates) {
    const value = payload[key];
    if (Array.isArray(value)) {
      return value.filter(isRecord);
    }
  }
  return [];
}

function normalizeDirectoryImportItems(
  payload: unknown,
  kind: 'node',
): DirectoryNodeRecord[];
function normalizeDirectoryImportItems(
  payload: unknown,
  kind: 'user',
): DirectoryUserRecord[];
function normalizeDirectoryImportItems(
  payload: unknown,
  kind: 'organization',
): DirectoryOrganizationRecord[];
function normalizeDirectoryImportItems(
  payload: unknown,
  kind: DirectoryRecordKind,
): Array<DirectoryNodeRecord | DirectoryUserRecord | DirectoryOrganizationRecord> {
  return pickDirectoryItems(payload)
    .map((record) => normalizeDirectoryRecord(record, kind));
}

function pickEPMJSON(input: Record<string, unknown>): string | Record<string, unknown> | undefined {
  for (const key of ['epm_json', 'epmJson']) {
    const value = input[key];
    if (typeof value === 'string' && value.trim()) {
      return value.trim();
    }
    if (isRecord(value)) {
      return { ...value };
    }
  }
  return undefined;
}

function parseDirectoryVCard(vcard: string): {
  kind?: DirectoryRecordKind;
  epm_cid?: string;
  record: Record<string, unknown>;
} {
  const fields = parseVCardFields(vcard);
  let kind = fields.get('X-SDN-DIRECTORY-KIND')?.toLowerCase();
  if (kind === 'org') kind = 'organization';
  if (!kind) {
    const rfcKind = fields.get('KIND')?.toLowerCase();
    if (rfcKind === 'org' || rfcKind === 'organization') kind = 'organization';
    else if (rfcKind === 'node') kind = 'node';
    else if (rfcKind === 'individual' || rfcKind === 'user') kind = 'user';
    else if (fields.get('X-ABSHOWAS')?.toUpperCase() === 'COMPANY') kind = 'organization';
  }
  const record: Record<string, unknown> = {};
  setIfPresent(record, 'peer_id', fields.get('X-SDN-PEER-ID') ?? fields.get('UID'));
  setIfPresent(record, 'dn', fields.get('FN'));
  setIfPresent(record, 'legal_name', fields.get('ORG'));
  setIfPresent(record, 'bitcoin_address', fields.get('X-SDN-BITCOIN-ADDRESS') ?? fields.get('X-BITCOIN-ADDRESS'));
  const website = fields.get('URL');
  if (website && (website.startsWith('https://') || website.startsWith('http://'))) {
    record.website = website;
  }
  const epmBase64 = fields.get('X-SDN-EPM-B64');
  if (epmBase64?.trim()) {
    record.epm_json = { epm_base64: epmBase64.trim() };
  }
  return {
    kind: isDirectoryRecordKind(kind) ? kind : undefined,
    epm_cid: fields.get('X-SDN-EPM-CID'),
    record,
  };
}

function parseVCardFields(vcard: string): Map<string, string> {
  const fields = new Map<string, string>();
  const unfolded: string[] = [];
  for (const line of String(vcard ?? '').split(/\r?\n/)) {
    if (/^[ \t]/.test(line) && unfolded.length) {
      unfolded[unfolded.length - 1] += line.slice(1);
    } else {
      unfolded.push(line);
    }
  }
  for (const line of unfolded) {
    const separator = line.indexOf(':');
    if (separator < 0) {
      continue;
    }
    const name = line.slice(0, separator).split(';', 1)[0]?.trim().toUpperCase();
    const value = line.slice(separator + 1).trim();
    if (name && value && !fields.has(name)) {
      fields.set(name, value);
    }
  }
  return fields;
}

function setIfPresent(record: Record<string, unknown>, key: string, value: string | undefined) {
  if (value?.trim()) {
    record[key] = value.trim();
  }
}

function cloneDirectoryNodeRecord(record: DirectoryNodeRecord): DirectoryNodeRecord {
  return { ...record };
}

function cloneDirectoryUserRecord(record: DirectoryUserRecord): DirectoryUserRecord {
  return { ...record };
}

function cloneDirectoryOrganizationRecord(record: DirectoryOrganizationRecord): DirectoryOrganizationRecord {
  return { ...record };
}

function pickString(payload: Record<string, unknown>, keys: string[]): string | null {
  for (const key of keys) {
    const value = payload[key];
    if (typeof value === 'string' && value.trim()) {
      return value.trim();
    }
  }
  return null;
}

function pickNumber(payload: Record<string, unknown>, keys: string[]): number | null {
  for (const key of keys) {
    const value = payload[key];
    if (typeof value === 'number' && Number.isFinite(value)) {
      return value;
    }
    if (typeof value === 'string' && value.trim()) {
      const parsed = Number(value);
      if (Number.isFinite(parsed)) {
        return parsed;
      }
    }
  }
  return null;
}

function pickEntityType(payload: Record<string, unknown>, keys: string[]): DirectoryRecordKind | null {
  for (const key of keys) {
    const value = payload[key];
    if (typeof value === 'string') {
      const normalized = value.trim().toLowerCase();
      if (normalized === 'node' || normalized === '1') {
        return 'node';
      }
      if (normalized === 'user' || normalized === '0') {
        return 'user';
      }
      if (normalized === 'organization' || normalized === 'org' || normalized === '2') {
        return 'organization';
      }
    }
    if (typeof value === 'number') {
      if (value === 1) {
        return 'node';
      }
      if (value === 0) {
        return 'user';
      }
      if (value === 2) {
        return 'organization';
      }
    }
  }
  return null;
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return Boolean(value) && typeof value === 'object';
}
