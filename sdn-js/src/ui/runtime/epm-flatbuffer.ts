import * as flatbuffers from 'flatbuffers';
import { EPM } from 'spacedatastandards.org/lib/js/EPM/EPM.js';
import { EntityType } from 'spacedatastandards.org/lib/js/EPM/EntityType.js';
import { KeyType } from 'spacedatastandards.org/lib/js/EPM/KeyType.js';
import { epmContactKind } from 'spacedatastandards.org/lib/js/EPM/epmContactKind.js';
import { epmOrganizationRole } from 'spacedatastandards.org/lib/js/EPM/epmOrganizationRole.js';
import { epmOrganizationStatus } from 'spacedatastandards.org/lib/js/EPM/epmOrganizationStatus.js';
import { epmSizeBasis } from 'spacedatastandards.org/lib/js/EPM/epmSizeBasis.js';
import { epmSizeTier } from 'spacedatastandards.org/lib/js/EPM/epmSizeTier.js';

export function decodeEpmFlatBuffer(bytes: Uint8Array): Record<string, unknown> {
  if (bytes.length === 0) {
    throw new Error('empty EPM FlatBuffer');
  }

  const epm = EPM.getSizePrefixedRootAsEPM(new flatbuffers.ByteBuffer(bytes));
  const kind = decodeEntityTypeKind(epm.ENTITY_TYPE());
  const multiformatAddress = stringVector(epm.multiformatAddressLength(), (index) => epm.MULTIFORMAT_ADDRESS(index));
  const keys = decodePublicKeys(epm);
  const profile: Record<string, unknown> = {
    directory_kind: kind,
    entity_type: kind,
  };

  addString(profile, 'dn', epm.DN());
  addString(profile, 'legal_name', epm.LEGAL_NAME());
  addString(profile, 'family_name', epm.FAMILY_NAME());
  addString(profile, 'given_name', epm.GIVEN_NAME());
  addString(profile, 'additional_name', epm.ADDITIONAL_NAME());
  addString(profile, 'honorific_prefix', epm.HONORIFIC_PREFIX());
  addString(profile, 'honorific_suffix', epm.HONORIFIC_SUFFIX());
  addString(profile, 'job_title', epm.JOB_TITLE());
  addString(profile, 'occupation', epm.OCCUPATION());
  addString(profile, 'email', epm.EMAIL());
  addString(profile, 'telephone', epm.TELEPHONE());
  addString(profile, 'photo', epm.PHOTO());
  addString(profile, 'signature', epm.SIGNATURE());
  addString(profile, 'organization_id', epm.ORGANIZATION_ID());
  addString(profile, 'website', epm.WEBSITE());
  addString(profile, 'parent_organization_id', epm.PARENT_ORGANIZATION_ID());

  const orgStatus = epm.ORGANIZATION_STATUS();
  if (orgStatus !== epmOrganizationStatus.UNSPECIFIED) {
    const statusName = epmOrganizationStatus[orgStatus];
    if (typeof statusName !== 'string') {
      throw new RangeError(`unknown EPM ORGANIZATION_STATUS ordinal ${String(orgStatus)}`);
    }
    profile.organization_status = statusName;
  }

  const orgRoles: string[] = [];
  for (let index = 0; index < epm.organizationRolesLength(); index += 1) {
    const role = epm.ORGANIZATION_ROLES(index);
    if (role === null) continue;
    const roleName = epmOrganizationRole[role];
    if (typeof roleName !== 'string') {
      throw new RangeError(`unknown EPM ORGANIZATION_ROLES ordinal ${String(role)}`);
    }
    orgRoles.push(roleName);
  }
  if (orgRoles.length > 0) profile.organization_roles = orgRoles;

  const externalIdentifiers: Array<Record<string, string>> = [];
  for (let index = 0; index < epm.externalIdentifiersLength(); index += 1) {
    const ext = epm.EXTERNAL_IDENTIFIERS(index);
    if (!ext) continue;
    const record: Record<string, string> = {};
    addString(record, 'registry', ext.REGISTRY());
    addString(record, 'record_id', ext.RECORD_ID());
    addString(record, 'url', ext.URL());
    if (Object.keys(record).length > 0) externalIdentifiers.push(record);
  }
  if (externalIdentifiers.length > 0) profile.external_identifiers = externalIdentifiers;

  const logoProv = epm.LOGO_PROVENANCE();
  if (logoProv) {
    const record: Record<string, string> = {};
    addString(record, 'source_url', logoProv.SOURCE_URL());
    addString(record, 'retrieved_at', logoProv.RETRIEVED_AT());
    addString(record, 'source_sha256', logoProv.SOURCE_SHA256());
    addString(record, 'license', logoProv.LICENSE());
    addString(record, 'trademark_note', logoProv.TRADEMARK_NOTE());
    addString(record, 'attribution', logoProv.ATTRIBUTION());
    if (Object.keys(record).length > 0) profile.logo_provenance = record;
  }

  const contactPoints: Array<Record<string, unknown>> = [];
  for (let index = 0; index < epm.contactPointsLength(); index += 1) {
    const cp = epm.CONTACT_POINTS(index);
    if (!cp) continue;
    const record: Record<string, unknown> = {};
    const cpKind = cp.KIND();
    if (cpKind !== epmContactKind.UNSPECIFIED) {
      const kindName = epmContactKind[cpKind];
      if (typeof kindName !== 'string') {
        throw new RangeError(`unknown EPM CONTACT_POINTS[].KIND ordinal ${String(cpKind)}`);
      }
      record.kind = kindName;
    }
    addString(record, 'label', cp.LABEL());
    addString(record, 'email', cp.EMAIL());
    addString(record, 'telephone', cp.TELEPHONE());
    addString(record, 'url', cp.URL());
    addString(record, 'language', cp.LANGUAGE());
    addString(record, 'source_url', cp.SOURCE_URL());
    const cpAddr = cp.ADDRESS();
    if (cpAddr) {
      const address: Record<string, string> = {};
      addString(address, 'country', cpAddr.COUNTRY());
      addString(address, 'region', cpAddr.REGION());
      addString(address, 'locality', cpAddr.LOCALITY());
      addString(address, 'postal_code', cpAddr.POSTAL_CODE());
      addString(address, 'street', cpAddr.STREET());
      addString(address, 'post_office_box_number', cpAddr.POST_OFFICE_BOX_NUMBER());
      if (Object.keys(address).length > 0) record.address = address;
    }
    if (Object.keys(record).length > 0) contactPoints.push(record);
  }
  if (contactPoints.length > 0) profile.contact_points = contactPoints;

  const orgSize = epm.ORGANIZATION_SIZE();
  if (orgSize) {
    const record: Record<string, unknown> = {};
    const tier = orgSize.TIER();
    if (tier !== epmSizeTier.UNSPECIFIED) {
      const tierName = epmSizeTier[tier];
      if (typeof tierName !== 'string') {
        throw new RangeError(`unknown EPM ORGANIZATION_SIZE.TIER ordinal ${String(tier)}`);
      }
      record.tier = tierName;
    }
    const basis = orgSize.BASIS();
    if (basis !== epmSizeBasis.UNSPECIFIED) {
      const basisName = epmSizeBasis[basis];
      if (typeof basisName !== 'string') {
        throw new RangeError(`unknown EPM ORGANIZATION_SIZE.BASIS ordinal ${String(basis)}`);
      }
      record.basis = basisName;
    }
    const basisValue = orgSize.BASIS_VALUE();
    if (basisValue > 0n) {
      record.basis_value = basisValue <= BigInt(Number.MAX_SAFE_INTEGER) ? Number(basisValue) : basisValue.toString();
    }
    addString(record, 'stated_value', orgSize.STATED_VALUE());
    addString(record, 'as_of', orgSize.AS_OF());
    addString(record, 'source_url', orgSize.SOURCE_URL());
    addString(record, 'retrieved_at', orgSize.RETRIEVED_AT());
    if (Object.keys(record).length > 0) profile.organization_size = record;
  }

  const founding = epm.FOUNDING();
  if (founding) {
    const record: Record<string, unknown> = {};
    const year = founding.YEAR();
    if (year > 0) record.year = year;
    addString(record, 'stated_value', founding.STATED_VALUE());
    addString(record, 'source_url', founding.SOURCE_URL());
    addString(record, 'retrieved_at', founding.RETRIEVED_AT());
    if (Object.keys(record).length > 0) profile.founding = record;
  }

  const alternateNames = stringVector(epm.alternateNamesLength(), (index) => epm.ALTERNATE_NAMES(index));
  if (alternateNames.length > 0) profile.alternate_names = alternateNames;
  if (keys.length > 0) {
    profile.keys = keys;
    const signing = keys.find((key) => key.key_type === 'signing');
    const encryption = keys.find((key) => key.key_type === 'encryption');
    if (signing?.public_key) profile.signing_public_key = signing.public_key;
    if (encryption?.public_key) profile.encryption_public_key = encryption.public_key;
  }
  if (multiformatAddress.length > 0) {
    profile.multiformat_address = multiformatAddress;
    const peerId = peerIdFromMultiaddrs(multiformatAddress);
    if (peerId) profile.peer_id = peerId;
  }

  const timestamp = epm.SIGNATURE_TIMESTAMP();
  if (timestamp > 0n) {
    profile.signature_timestamp = timestamp <= BigInt(Number.MAX_SAFE_INTEGER) ? Number(timestamp) : timestamp.toString();
  }

  return profile;
}

function decodeEntityTypeKind(entityType: EntityType): 'user' | 'node' | 'organization' {
  switch (entityType) {
    case EntityType.User:
      return 'user';
    case EntityType.Node:
      return 'node';
    case EntityType.Organization:
      return 'organization';
    default:
      throw new RangeError(`unknown EPM ENTITY_TYPE ordinal ${String(entityType)}`);
  }
}

function decodePublicKeys(epm: EPM): Array<Record<string, string>> {
  const keys: Array<Record<string, string>> = [];
  for (let index = 0; index < epm.keysLength(); index += 1) {
    const key = epm.KEYS(index);
    if (!key) continue;
    const record: Record<string, string> = {};
    addString(record, 'public_key', key.PUBLIC_KEY());
    addString(record, 'xpub', key.XPUB());
    addString(record, 'key_address', key.KEY_ADDRESS());
    addString(record, 'address_type', key.ADDRESS_TYPE());
    if (key.KEY_TYPE() === KeyType.Encryption) record.key_type = 'encryption';
    if (key.KEY_TYPE() === KeyType.Signing) record.key_type = 'signing';
    if (Object.keys(record).length > 0) keys.push(record);
  }
  return keys;
}

function stringVector(length: number, read: (index: number) => string | Uint8Array | null): string[] {
  const values: string[] = [];
  for (let index = 0; index < length; index += 1) {
    const value = stringValue(read(index));
    if (value) values.push(value);
  }
  return values;
}

function addString(record: Record<string, unknown>, key: string, value: string | Uint8Array | null): void {
  const stringified = stringValue(value);
  if (stringified) record[key] = stringified;
}

function stringValue(value: string | Uint8Array | null): string | null {
  if (typeof value === 'string') return value.trim() || null;
  if (value instanceof Uint8Array) {
    const decoded = new TextDecoder().decode(value).trim();
    return decoded || null;
  }
  return null;
}

function peerIdFromMultiaddrs(addresses: string[]): string | null {
  for (let index = addresses.length - 1; index >= 0; index -= 1) {
    const matches = [...addresses[index].matchAll(/\/(?:p2p|ipfs|ipns)\/([^/]+)/g)];
    const last = matches.at(-1)?.[1];
    if (last) return last;
  }
  return null;
}
