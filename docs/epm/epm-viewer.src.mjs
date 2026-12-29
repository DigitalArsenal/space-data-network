/**
 * Public Entity Profile Message ($EPM / #EPM) & vCard 3.0 viewer for
 * https://spacedatanetwork.org/epm/#<cid> (stack #4455).
 *
 * Fetches signed canonical SDS EPM FlatBuffers directly from SDN IPFS gateways,
 * verifies SHA-256 CIDv1 integrity locally via Web Crypto before parsing,
 * decodes with bounds-and-budget-checked FlatBuffers (CheckedBytes), renders
 * all untrusted fields strictly through DOM textContent, and produces
 * spec-compliant vCard 3.0 downloads + scannable QR codes (zero X- properties,
 * zero key bytes on vCard/QR per docs/epm-vcard-trust.md).
 */
import * as flatbuffers from 'flatbuffers';
import { EPM, EPMT } from 'spacedatastandards.org/lib/js/EPM/EPM.js';
import { EntityType } from 'spacedatastandards.org/lib/js/EPM/EntityType.js';
import { KeyType } from 'spacedatastandards.org/lib/js/EPM/KeyType.js';
import { epmKeyRole } from 'spacedatastandards.org/lib/js/EPM/epmKeyRole.js';
import { epmContactKind } from 'spacedatastandards.org/lib/js/EPM/epmContactKind.js';
import QRCode from 'qrcode';

const CANONICAL_VIEWER_BASE = 'https://spacedatanetwork.org/epm/';
const DEFAULT_NODES = [
  'https://sdn.spaceaware.io',
  'https://kzwfwjn5ji4puttf36jxp1wmfb2ykb2eoz7a7wsloaue7tle1vd2gy971fdaky4.spacedatanetwork.org',
];
const EXAMPLE_NODE_CID = 'bafkreifh3biy3ki6zlgzuwvtopb3gkvlhrsn2t4hur63cg3atd4kp5ufgu';
const CID_EXACT_RE = /^bafkrei[a-z2-7]{52}$/;
const CID_FIND_RE = /\bbafkrei[a-z2-7]{52}\b/;
const PEER_ID_RE = /^(?:16Uiu2HAm[1-9A-HJ-NP-Za-km-z]{40,60}|12D3KooW[1-9A-HJ-NP-Za-km-z]{40,60}|Qm[1-9A-HJ-NP-Za-km-z]{44})$/;
const MAX_EPM_BYTES = 2 * 1024 * 1024;
const MAX_PHOTO_BYTES = 512 * 1024;
const MAX_PHOTO_URI_CHARS = 256 * 1024;
const FETCH_TIMEOUT_MS = 15_000;
const BASE32_ALPHABET = 'abcdefghijklmnopqrstuvwxyz234567';
const utf8Decoder = new TextDecoder();

// ── Binary / CIDv1 SHA-256 helpers ──

function base32Lower(bytes) {
  let bits = 0;
  let value = 0;
  let out = '';
  for (let i = 0; i < bytes.length; i += 1) {
    value = (value << 8) | bytes[i];
    bits += 8;
    while (bits >= 5) {
      bits -= 5;
      out += BASE32_ALPHABET[(value >>> bits) & 31];
    }
  }
  if (bits > 0) {
    out += BASE32_ALPHABET[(value << (5 - bits)) & 31];
  }
  return out;
}

async function cidv1RawSha256(bytes) {
  const digest = new Uint8Array(await crypto.subtle.digest('SHA-256', bytes));
  const raw = new Uint8Array(4 + digest.length);
  raw[0] = 0x01; // CIDv1
  raw[1] = 0x55; // raw multicodec
  raw[2] = 0x12; // sha2-256
  raw[3] = 0x20; // 32 bytes
  raw.set(digest, 4);
  return `b${base32Lower(raw)}`;
}

function isSizePrefixed(record) {
  if (record.length <= 8) return false;
  const view = new DataView(record.buffer, record.byteOffset, record.byteLength);
  return view.getUint32(0, true) === record.length - 4;
}

function bareRecord(record) {
  return isSizePrefixed(record) ? record.subarray(4) : record;
}

function sizePrefixedRecord(record) {
  const payload = bareRecord(record);
  const out = new Uint8Array(4 + payload.length);
  new DataView(out.buffer).setUint32(0, payload.length, true);
  out.set(payload, 4);
  return out;
}

function fileIdentifier(record) {
  const payload = bareRecord(record);
  if (payload.length < 8) return '';
  return String.fromCharCode(payload[4], payload[5], payload[6], payload[7]);
}

// ── Bounds-and-budget checked FlatBuffers reader (mirrors sdn-js/src/root-epm.ts) ──

class CheckedBytes extends flatbuffers.ByteBuffer {
  constructor(bytes) {
    super(bytes);
    this.left = Math.max(16 * bytes.length, 4096);
  }
  check(offset, size) {
    if (offset < 0 || size < 0 || offset + size > this.capacity()) {
      throw new Error('This EPM record is malformed or truncated.');
    }
  }
  spend(size) {
    this.left -= size;
    if (this.left < 0) {
      throw new Error('This EPM record exceeds safe decode bounds.');
    }
  }
  readUint8(offset) {
    this.check(offset, 1);
    return super.readUint8(offset);
  }
  readUint16(offset) {
    this.check(offset, 2);
    return super.readUint16(offset);
  }
  readInt32(offset) {
    this.check(offset, 4);
    return super.readInt32(offset);
  }
  __vector_len(offset) {
    const length = super.__vector_len(offset);
    this.check(0, length);
    this.spend(length);
    return length;
  }
  __string(offset, encoding) {
    const at = offset + this.readInt32(offset);
    const length = this.readInt32(at);
    this.check(at + 4, length);
    this.check(0, length);
    this.spend(length);
    return super.__string(offset, encoding);
  }
}

// ── Sanitization & parsing ──

function cleanText(value) {
  if (value == null) return '';
  const str = value instanceof Uint8Array ? utf8Decoder.decode(value) : String(value);
  return str.replace(/\0/g, '').trim();
}

function safeHttpUrl(raw) {
  const value = cleanText(raw);
  if (!value) return '';
  try {
    const parsed = new URL(value);
    if (parsed.protocol === 'https:' || parsed.protocol === 'http:') return parsed.href;
  } catch {
    // Reject non-URLs and unsafe schemes (javascript:, data:, etc.).
  }
  return '';
}

function parseNodeOrigin(raw) {
  const value = cleanText(raw);
  if (!value) return '';
  try {
    const parsed = new URL(value);
    const isLoopback = parsed.hostname === '127.0.0.1' || parsed.hostname === 'localhost' || parsed.hostname === '[::1]';
    if (parsed.protocol === 'https:' || (parsed.protocol === 'http:' && isLoopback)) {
      return parsed.origin;
    }
  } catch {
    // Ignore invalid node parameter.
  }
  return '';
}

function safePhotoDataUri(raw) {
  const value = cleanText(raw);
  if (!value || value.length > MAX_PHOTO_URI_CHARS) return null;
  const match = /^data:image\/(png|jpeg|jpg|webp|gif);base64,([A-Za-z0-9+/=\s]+)$/i.exec(value);
  if (!match) return null;
  const rawSubtype = match[1].toLowerCase();
  const subtype = rawSubtype === 'jpg' ? 'jpeg' : rawSubtype;
  const base64 = match[2].replace(/\s+/g, '');
  if (!base64) return null;
  const vcardType = subtype === 'jpeg' ? 'JPEG' : subtype.toUpperCase();
  return {
    uri: `data:image/${subtype};base64,${base64}`,
    subtype,
    vcardType,
    base64,
  };
}

function bytesToBase64(bytes) {
  const chunks = [];
  for (let i = 0; i < bytes.length; i += 0x8000) {
    chunks.push(String.fromCharCode(...bytes.subarray(i, i + 0x8000)));
  }
  return btoa(chunks.join(''));
}

function detectRasterImageSubtype(bytes) {
  if (bytes.length < 12) return '';
  if (bytes[0] === 0x89 && bytes[1] === 0x50 && bytes[2] === 0x4e && bytes[3] === 0x47) return 'png';
  if (bytes[0] === 0xff && bytes[1] === 0xd8 && bytes[2] === 0xff) return 'jpeg';
  if (bytes[0] === 0x47 && bytes[1] === 0x49 && bytes[2] === 0x46 && bytes[3] === 0x38) return 'gif';
  if (
    bytes[0] === 0x52 && bytes[1] === 0x49 && bytes[2] === 0x46 && bytes[3] === 0x46
    && bytes[8] === 0x57 && bytes[9] === 0x45 && bytes[10] === 0x42 && bytes[11] === 0x50
  ) {
    return 'webp';
  }
  return '';
}

function decodeEpmRecord(bytes) {
  const id = fileIdentifier(bytes);
  if (id !== '$EPM' && id !== '#EPM') {
    throw new Error('These bytes are not a valid Space Data Standard EPM ($EPM or #EPM) record.');
  }
  const encrypted = id === '#EPM';
  const payload = bareRecord(bytes);
  const root = EPM.getRootAsEPM(new CheckedBytes(payload));

  let unpacked;
  if (!encrypted) {
    unpacked = root.unpack();
  } else {
    unpacked = new EPMT();
    for (let i = 0; i < root.keysLength(); i += 1) {
      const k = root.KEYS(i);
      if (k) unpacked.KEYS.push(k.unpack());
    }
    for (let i = 0; i < root.multiformatAddressLength(); i += 1) {
      unpacked.MULTIFORMAT_ADDRESS.push(root.MULTIFORMAT_ADDRESS(i));
    }
    for (let i = 0; i < root.chainProofsLength(); i += 1) {
      const p = root.CHAIN_PROOFS(i);
      if (p) unpacked.CHAIN_PROOFS.push(p.unpack());
    }
    for (let i = 0; i < root.domainProofsLength(); i += 1) {
      const p = root.DOMAIN_PROOFS(i);
      if (p) unpacked.DOMAIN_PROOFS.push(p.unpack());
    }
    unpacked.ENTITY_TYPE = root.ENTITY_TYPE();
    unpacked.SIGNATURE_TIMESTAMP = root.SIGNATURE_TIMESTAMP();
    unpacked.SIGNATURE_ALGORITHM = root.SIGNATURE_ALGORITHM();
    unpacked.REVISION_SEQ = root.REVISION_SEQ();
    unpacked.PREVIOUS_EPM_CID = root.PREVIOUS_EPM_CID();
    unpacked.EXPIRES_AT_MS = root.EXPIRES_AT_MS();
    unpacked.REVOKED = root.REVOKED();
    for (let i = 0; i < root.transportBindingSignatureLength(); i += 1) {
      const b = root.TRANSPORT_BINDING_SIGNATURE(i);
      if (b != null) unpacked.TRANSPORT_BINDING_SIGNATURE.push(b);
    }
  }

  const address = unpacked.ADDRESS
    ? {
        street: cleanText(unpacked.ADDRESS.STREET),
        locality: cleanText(unpacked.ADDRESS.LOCALITY),
        region: cleanText(unpacked.ADDRESS.REGION),
        postalCode: cleanText(unpacked.ADDRESS.POSTAL_CODE),
        country: cleanText(unpacked.ADDRESS.COUNTRY),
        poBox: cleanText(unpacked.ADDRESS.POST_OFFICE_BOX_NUMBER),
      }
    : { street: '', locality: '', region: '', postalCode: '', country: '', poBox: '' };

  const multiformatAddresses = (unpacked.MULTIFORMAT_ADDRESS || []).map(cleanText).filter(Boolean);
  let peerId = '';
  for (const addr of multiformatAddresses) {
    const m = /\/(?:ipns|p2p|ipfs)\/([1-9A-HJ-NP-Za-km-z]{32,80})/.exec(addr);
    if (m) {
      peerId = m[1];
      break;
    }
  }

  const keys = (unpacked.KEYS || []).map((k) => ({
    publicKey: cleanText(k.PUBLIC_KEY),
    keyType: Number(k.KEY_TYPE ?? KeyType.Signing),
    keyRole: Number(k.KEY_ROLE ?? epmKeyRole.UNSPECIFIED),
    algorithm: cleanText(k.ALGORITHM) || cleanText(k.ADDRESS_TYPE) || 'ed25519',
    addressType: cleanText(k.ADDRESS_TYPE),
    keyAddress: cleanText(k.KEY_ADDRESS),
    keyPath: cleanText(k.KEY_PATH),
    encoding: cleanText(k.ENCODING),
  }));

  const chainProofs = (unpacked.CHAIN_PROOFS || []).map((p) => ({
    chain: cleanText(p.CHAIN),
    address: cleanText(p.ADDRESS),
    publicKey: cleanText(p.PUBLIC_KEY),
    keyPath: cleanText(p.KEY_PATH),
    algorithm: cleanText(p.ALGORITHM),
  })).filter((p) => p.chain || p.address);

  const domainProofs = (unpacked.DOMAIN_PROOFS || []).map((p) => ({
    domains: (p.DOMAINS || []).map(cleanText).filter(Boolean),
    algorithm: cleanText(p.ALGORITHM) || 'ed25519',
    publicKey: cleanText(p.PUBLIC_KEY),
  })).filter((p) => p.domains.length > 0);

  const contactPoints = (unpacked.CONTACT_POINTS || []).map((cp) => ({
    kind: Number(cp.KIND ?? 0),
    label: cleanText(cp.LABEL),
    email: cleanText(cp.EMAIL),
    telephone: cleanText(cp.TELEPHONE),
    url: safeHttpUrl(cp.URL),
    language: cleanText(cp.LANGUAGE),
  })).filter((cp) => cp.label || cp.email || cp.telephone || cp.url);

  const givenName = cleanText(unpacked.GIVEN_NAME);
  const additionalName = cleanText(unpacked.ADDITIONAL_NAME);
  const familyName = cleanText(unpacked.FAMILY_NAME);
  const honorificPrefix = cleanText(unpacked.HONORIFIC_PREFIX);
  const honorificSuffix = cleanText(unpacked.HONORIFIC_SUFFIX);
  const legalName = cleanText(unpacked.LEGAL_NAME);
  const dn = cleanText(unpacked.DN);
  const structuredName = [honorificPrefix, givenName, additionalName, familyName, honorificSuffix].filter(Boolean).join(' ');
  const displayName = dn || structuredName || legalName || (encrypted ? 'Encrypted EPM Identity' : 'Unnamed SDN Entity');

  const rawPrevCid = cleanText(unpacked.PREVIOUS_EPM_CID);
  const rawPhotoCid = cleanText(unpacked.PHOTO_CID);

  return {
    encrypted,
    fileIdentifier: id,
    canonicalBytes: encrypted ? payload.slice() : sizePrefixedRecord(bytes),
    entityType: Number(unpacked.ENTITY_TYPE ?? EntityType.User),
    dn,
    displayName,
    legalName,
    givenName,
    additionalName,
    familyName,
    honorificPrefix,
    honorificSuffix,
    jobTitle: cleanText(unpacked.JOB_TITLE),
    occupation: cleanText(unpacked.OCCUPATION),
    email: cleanText(unpacked.EMAIL),
    telephone: cleanText(unpacked.TELEPHONE),
    website: safeHttpUrl(unpacked.WEBSITE),
    alternateNames: (unpacked.ALTERNATE_NAMES || []).map(cleanText).filter(Boolean),
    address,
    contactPoints,
    photo: safePhotoDataUri(unpacked.PHOTO),
    photoCid: CID_EXACT_RE.test(rawPhotoCid) ? rawPhotoCid : '',
    organizationId: cleanText(unpacked.ORGANIZATION_ID),
    keys,
    multiformatAddresses,
    peerId,
    chainProofs,
    domainProofs,
    signature: cleanText(unpacked.SIGNATURE),
    signatureAlgorithm: cleanText(unpacked.SIGNATURE_ALGORITHM) || (cleanText(unpacked.SIGNATURE) ? 'ed25519' : ''),
    signatureTimestamp: Number(unpacked.SIGNATURE_TIMESTAMP ?? 0n),
    revisionSeq: Number(unpacked.REVISION_SEQ ?? 0n),
    previousEpmCid: CID_EXACT_RE.test(rawPrevCid) ? rawPrevCid : '',
    expiresAtMs: Number(unpacked.EXPIRES_AT_MS ?? 0n),
    revoked: Boolean(unpacked.REVOKED),
    hasTransportBinding: (unpacked.TRANSPORT_BINDING_SIGNATURE || []).length > 0,
  };
}

// ── vCard 3.0 generation (zero X- properties, zero key bytes per docs/epm-vcard-trust.md) ──

function escapeVCard(value) {
  return String(value ?? '')
    .replace(/\\/g, '\\\\')
    .replace(/\r?\n/g, '\\n')
    .replace(/,/g, '\\,')
    .replace(/;/g, '\\;');
}

function foldVCardLine(line) {
  if (line.length <= 74) return line;
  const parts = [];
  for (let i = 0; i < line.length; i += 74) {
    parts.push(line.slice(i, i + 74));
  }
  return parts.join('\r\n ');
}

function buildVCard(model, cid, { includePhoto = true } = {}) {
  const lines = ['BEGIN:VCARD', 'VERSION:3.0'];
  lines.push(
    `N:${[
      model.familyName,
      model.givenName,
      model.additionalName,
      model.honorificPrefix,
      model.honorificSuffix,
    ].map(escapeVCard).join(';')}`,
  );
  lines.push(`FN:${escapeVCard(model.displayName)}`);
  if (model.entityType === EntityType.Organization) lines.push('KIND:org');
  if (model.alternateNames.length) lines.push(`NICKNAME:${model.alternateNames.map(escapeVCard).join(',')}`);
  if (model.legalName) lines.push(`ORG:${escapeVCard(model.legalName)}`);
  if (model.jobTitle) lines.push(`TITLE:${escapeVCard(model.jobTitle)}`);
  if (model.occupation) lines.push(`ROLE:${escapeVCard(model.occupation)}`);
  if (model.email) lines.push(`EMAIL;TYPE=INTERNET:${escapeVCard(model.email)}`);
  if (model.telephone) lines.push(`TEL;TYPE=VOICE:${escapeVCard(model.telephone)}`);
  const a = model.address;
  if (a.poBox || a.street || a.locality || a.region || a.postalCode || a.country) {
    lines.push(
      `ADR;TYPE=WORK:${[a.poBox, '', a.street, a.locality, a.region, a.postalCode, a.country]
        .map(escapeVCard)
        .join(';')}`,
    );
  }
  if (model.website) lines.push(`URL:${escapeVCard(model.website)}`);
  if (cid) lines.push(`EMAIL;TYPE=INTERNET:${cid}@epmcid.spacedatanetwork.org`);
  if (includePhoto && model.photo) {
    lines.push(`PHOTO;ENCODING=b;TYPE=${model.photo.vcardType}:${model.photo.base64}`);
  }
  lines.push('END:VCARD');
  return `${lines.map(foldVCardLine).join('\r\n')}\r\n`;
}

// ── Network fetch with byte ceiling + local CIDv1 verification ──

async function fetchBoundedBytes(url, maxBytes) {
  const controller = new AbortController();
  const timeout = setTimeout(() => controller.abort(), FETCH_TIMEOUT_MS);
  try {
    const res = await fetch(url, {
      mode: 'cors',
      headers: { Accept: 'application/x-flatbuffers, application/octet-stream' },
      signal: controller.signal,
    });
    if (!res.ok) {
      const err = new Error(`HTTP ${res.status}`);
      err.status = res.status;
      throw err;
    }
    const contentLength = Number(res.headers.get('content-length') || 0);
    if (contentLength > maxBytes) {
      throw new Error(`Record exceeds ${Math.round(maxBytes / 1024)} KiB safety limit.`);
    }
    const buf = new Uint8Array(await res.arrayBuffer());
    if (buf.length === 0) throw new Error('Empty response from SDN node.');
    if (buf.length > maxBytes) {
      throw new Error(`Record exceeds ${Math.round(maxBytes / 1024)} KiB safety limit.`);
    }
    return buf;
  } finally {
    clearTimeout(timeout);
  }
}

async function fetchVerifiedEpm(cid, customNodeOrigin) {
  const gateways = customNodeOrigin ? [customNodeOrigin] : DEFAULT_NODES;
  let lastError = null;
  for (const gateway of gateways) {
    const url = `${gateway}/ipfs/${cid}`;
    try {
      const bytes = await fetchBoundedBytes(url, MAX_EPM_BYTES);
      const computedCid = await cidv1RawSha256(bytes);
      if (computedCid !== cid) {
        const integrityError = new Error(
          `CID integrity verification failed: downloaded bytes hash to ${computedCid}, expected ${cid}.`,
        );
        integrityError.code = 'CID_MISMATCH';
        integrityError.computedCid = computedCid;
        integrityError.gateway = gateway;
        throw integrityError;
      }
      return { bytes, cid, gateway, rawUrl: url };
    } catch (error) {
      if (error && error.code === 'CID_MISMATCH') throw error;
      lastError = error;
    }
  }
  throw lastError || new Error('Could not reach a Space Data Network node.');
}

async function tryFetchPhotoCid(photoCid, gateway) {
  if (!photoCid || !gateway) return null;
  try {
    const bytes = await fetchBoundedBytes(`${gateway}/ipfs/${photoCid}`, MAX_PHOTO_BYTES);
    const computed = await cidv1RawSha256(bytes);
    if (computed !== photoCid) return null;
    const subtype = detectRasterImageSubtype(bytes);
    if (!subtype) return null;
    const base64 = bytesToBase64(bytes);
    const vcardType = subtype === 'jpeg' ? 'JPEG' : subtype.toUpperCase();
    return {
      uri: `data:image/${subtype};base64,${base64}`,
      subtype,
      vcardType,
      base64,
    };
  } catch {
    return null;
  }
}

// ── URL / target parsing ──

function extractTargetFromLocation() {
  const params = new URLSearchParams(window.location.search);
  const customNode = parseNodeOrigin(params.get('node') || '');
  const hashRaw = decodeURIComponent((window.location.hash || '').replace(/^#/, '')).trim();
  const candidates = [
    hashRaw.replace(/^\/?epm\//i, '').replace(/^epm=/i, '').replace(/^cid=/i, ''),
    cleanText(params.get('cid')),
    cleanText(params.get('epm')),
  ].filter(Boolean);

  for (const candidate of candidates) {
    const cidMatch = CID_FIND_RE.exec(candidate);
    if (cidMatch) return { kind: 'cid', value: cidMatch[0], customNode };
    if (PEER_ID_RE.test(candidate)) return { kind: 'peerId', value: candidate, customNode };
    if (candidate && candidate !== 'stack') return { kind: 'invalid', value: candidate, customNode };
  }
  return { kind: 'empty', value: '', customNode };
}

function parseUserInput(raw) {
  const trimmed = cleanText(raw);
  if (!trimmed) return { kind: 'empty', value: '' };
  const cidMatch = CID_FIND_RE.exec(trimmed);
  if (cidMatch) return { kind: 'cid', value: cidMatch[0] };
  if (PEER_ID_RE.test(trimmed)) return { kind: 'peerId', value: trimmed };
  return { kind: 'invalid', value: trimmed };
}

// ── Formatting helpers ──

function entityTypeLabel(type) {
  if (type === EntityType.Node) return 'Node';
  if (type === EntityType.Organization) return 'Organization';
  return 'User';
}

function keyRoleLabel(role, keyType) {
  if (role === epmKeyRole.IDENTITY_SIGNING) return 'Identity Signing';
  if (role === epmKeyRole.ENCRYPTION) return 'Encryption';
  if (role === epmKeyRole.TRANSPORT_PEER_ID) return 'Transport Peer ID';
  if (role === epmKeyRole.PUBLICATION_SIGNING) return 'Publication Signing';
  return keyType === KeyType.Encryption ? 'Encryption' : 'Signing';
}

function contactKindLabel(kind) {
  const raw = typeof epmContactKind[kind] === 'string' ? epmContactKind[kind] : '';
  if (!raw || raw === 'UNSPECIFIED') return 'Contact';
  return raw
    .toLowerCase()
    .split('_')
    .map((part) => (part ? part[0].toUpperCase() + part.slice(1) : ''))
    .join(' ');
}

function monogramFor(name) {
  const words = cleanText(name)
    .split(/\s+/)
    .filter((w) => /[A-Za-z0-9]/.test(w));
  if (!words.length) return 'SD';
  if (words.length === 1) return words[0].slice(0, 2).toUpperCase();
  return `${words[0][0]}${words[words.length - 1][0]}`.toUpperCase();
}

function formatUnixSeconds(seconds) {
  if (!seconds || !Number.isFinite(seconds) || seconds <= 0) return '';
  const date = new Date(seconds * 1000);
  if (Number.isNaN(date.getTime())) return '';
  return date.toISOString().replace('T', ' ').replace(/\.\d{3}Z$/, ' UTC');
}

function formatUnixMs(ms) {
  if (!ms || !Number.isFinite(ms) || ms <= 0) return '';
  const date = new Date(ms);
  if (Number.isNaN(date.getTime())) return '';
  return date.toISOString().replace('T', ' ').replace(/\.\d{3}Z$/, ' UTC');
}

function truncateMiddle(value, head = 18, tail = 14) {
  if (!value || value.length <= head + tail + 3) return value;
  return `${value.slice(0, head)}…${value.slice(-tail)}`;
}

function fileStemFor(name, cid) {
  const slug = cleanText(name)
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, '-')
    .replace(/^-+|-+$/g, '');
  return slug || (cid ? cid.slice(0, 16) : 'profile');
}

function triggerDownload(content, mimeType, filename) {
  const blob = new Blob([content], { type: mimeType });
  const url = URL.createObjectURL(blob);
  const a = document.createElement('a');
  a.href = url;
  a.download = filename;
  document.body.appendChild(a);
  a.click();
  a.remove();
  setTimeout(() => URL.revokeObjectURL(url), 1000);
}

// ── DOM builders (strictly textContent-safe; zero innerHTML with untrusted data) ──

function el(tag, attrs = {}, children = []) {
  const node = document.createElement(tag);
  for (const [key, val] of Object.entries(attrs)) {
    if (val === undefined || val === null || val === false) continue;
    if (key === 'className') node.className = val;
    else if (key === 'text') node.textContent = val;
    else if (key === 'dataset') {
      for (const [dk, dv] of Object.entries(val)) node.dataset[dk] = String(dv);
    } else if (key.startsWith('on') && typeof val === 'function') {
      node.addEventListener(key.slice(2).toLowerCase(), val);
    } else if (val === true) {
      node.setAttribute(key, '');
    } else {
      node.setAttribute(key, String(val));
    }
  }
  for (const child of Array.isArray(children) ? children : [children]) {
    if (child == null || child === false) continue;
    node.appendChild(typeof child === 'string' ? document.createTextNode(child) : child);
  }
  return node;
}

function makeLockSvg(size = 34) {
  const ns = 'http://www.w3.org/2000/svg';
  const svg = document.createElementNS(ns, 'svg');
  svg.setAttribute('width', String(size));
  svg.setAttribute('height', String(size));
  svg.setAttribute('viewBox', '0 0 24 24');
  svg.setAttribute('fill', 'none');
  svg.setAttribute('stroke', 'currentColor');
  svg.setAttribute('stroke-width', '1.8');
  svg.setAttribute('stroke-linecap', 'round');
  svg.setAttribute('stroke-linejoin', 'round');
  svg.setAttribute('aria-hidden', 'true');
  const rect = document.createElementNS(ns, 'rect');
  rect.setAttribute('x', '4');
  rect.setAttribute('y', '11');
  rect.setAttribute('width', '16');
  rect.setAttribute('height', '10');
  rect.setAttribute('rx', '2');
  const path = document.createElementNS(ns, 'path');
  path.setAttribute('d', 'M8 11V7a4 4 0 0 1 8 0v4');
  svg.appendChild(rect);
  svg.appendChild(path);
  return svg;
}

function makeCopyButton(label, valueToCopy, testId) {
  const btn = el('button', {
    type: 'button',
    className: 'epmv-btn epmv-btn-ghost epmv-btn-sm',
    text: label,
    'data-testid': testId,
  });
  let timer = null;
  btn.addEventListener('click', () => {
    const done = () => {
      btn.textContent = 'Copied';
      if (timer) clearTimeout(timer);
      timer = setTimeout(() => { btn.textContent = label; }, 1800);
    };
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(valueToCopy).then(done, () => {});
    }
  });
  return btn;
}

function formatAddressLines(addr) {
  const line1 = [addr.poBox ? `PO Box ${addr.poBox}` : '', addr.street].filter(Boolean).join(', ');
  const cityLine = [addr.locality, addr.region, addr.postalCode].filter(Boolean).join(', ');
  return [line1, cityLine, addr.country].filter(Boolean).join(' · ');
}

// ── Main viewer controller ──

function initViewer() {
  const stage = document.getElementById('epm-stage');
  const lookupForm = document.getElementById('epm-lookup-form');
  const lookupInput = document.getElementById('epm-lookup-input');
  const fileInput = document.getElementById('epm-file-input');
  const openFileBtn = document.getElementById('epm-open-file-btn');
  if (!stage) return;

  let loadToken = 0;

  function setStage(content) {
    stage.replaceChildren(content);
  }

  function navigateToCid(cid) {
    const targetHash = `#${cid}`;
    if (window.location.hash === targetHash) {
      void loadFromLocation();
    } else {
      window.location.hash = targetHash;
    }
  }

  function renderEmptyState() {
    document.title = 'EPM Contact Card · Space Data Network';
    const card = el('section', { className: 'card epmv-empty', 'data-testid': 'epm-empty-state' }, [
      el('div', { className: 'epmv-empty-head' }, [
        el('span', { className: 'epmv-badge', text: 'SDS $EPM · vCard 3.0' }),
        el('h2', { text: 'Inspect any Space Data Network identity card' }),
        el('p', {
          text: 'Paste an EPM content identifier (bafkrei…) above or open a local .epm file. Records are fetched directly from SDN, SHA-256 verified in your browser, and exportable as standard vCard 3.0 contact cards.',
        }),
      ]),
      el('div', { className: 'epmv-empty-actions' }, [
        el('button', {
          type: 'button',
          className: 'btn btn-primary',
          text: 'View live SpaceAware.io Node EPM',
          'data-testid': 'epm-try-example',
          onClick: () => navigateToCid(EXAMPLE_NODE_CID),
        }),
        el('button', {
          type: 'button',
          className: 'btn',
          text: 'Open local .epm file',
          'data-testid': 'epm-empty-open-file',
          onClick: () => fileInput && fileInput.click(),
        }),
      ]),
    ]);
    setStage(card);
  }

  function renderLoadingState(cid) {
    document.title = `Loading EPM · Space Data Network`;
    const card = el('section', { className: 'card epmv-status-card', 'data-testid': 'epm-loading' }, [
      el('div', { className: 'epmv-spinner', 'aria-hidden': 'true' }),
      el('h2', { text: 'Fetching & verifying EPM record…' }),
      el('p', { className: 'epmv-mono epmv-muted', text: cid }),
    ]);
    setStage(card);
  }

  function renderErrorState({ title, message, cid, detail, isSecurity = false, rawUrl = '' }) {
    document.title = `${title} · Space Data Network`;
    const actions = [];
    if (cid && CID_EXACT_RE.test(cid)) {
      actions.push(
        el('button', {
          type: 'button',
          className: 'btn btn-primary',
          text: 'Retry fetch',
          'data-testid': 'epm-retry',
          onClick: () => void loadFromLocation(),
        }),
      );
      if (rawUrl && !isSecurity) {
        actions.push(
          el('a', {
            className: 'btn',
            href: rawUrl,
            target: '_blank',
            rel: 'noopener noreferrer',
            text: 'Raw IPFS URL',
          }),
        );
      }
    }
    actions.push(
      el('button', {
        type: 'button',
        className: 'btn',
        text: 'Open local .epm file',
        onClick: () => fileInput && fileInput.click(),
      }),
    );

    const card = el(
      'section',
      {
        className: `card epmv-status-card${isSecurity ? ' epmv-status-danger' : ''}`,
        'data-testid': isSecurity ? 'epm-integrity-error' : 'epm-error',
        role: 'alert',
      },
      [
        el('span', {
          className: `epmv-badge${isSecurity ? ' epmv-badge-danger' : ''}`,
          text: isSecurity ? 'Integrity Check Failed' : 'Record Unavailable',
        }),
        el('h2', { text: title }),
        el('p', { text: message }),
        detail ? el('p', { className: 'epmv-mono epmv-muted epmv-detail', text: detail }) : null,
        el('div', { className: 'epmv-actions' }, actions),
      ],
    );
    setStage(card);
  }

  async function renderRecord({ model, cid, sourceLabel, rawUrl, verifiedMode }) {
    const shareUrl = `${CANONICAL_VIEWER_BASE}#${cid}`;
    document.title = `${model.displayName} · SDN EPM`;

    const banners = [];
    if (model.revoked) {
      banners.push(
        el('div', { className: 'epmv-banner epmv-banner-danger', role: 'alert', 'data-testid': 'epm-revoked-banner' }, [
          el('strong', { text: 'Revoked Identity: ' }),
          el('span', { text: 'This EPM revision explicitly revokes the entity identity and key set. Do not trust it as active.' }),
        ]),
      );
    }
    if (model.expiresAtMs > 0 && model.expiresAtMs < Date.now()) {
      banners.push(
        el('div', { className: 'epmv-banner epmv-banner-warn', role: 'status', 'data-testid': 'epm-expired-banner' }, [
          el('strong', { text: 'Expired Revision: ' }),
          el('span', { text: `This EPM expired on ${formatUnixMs(model.expiresAtMs)}.` }),
        ]),
      );
    }
    if (model.encrypted) {
      banners.push(
        el('div', { className: 'epmv-banner epmv-banner-info', role: 'status', 'data-testid': 'epm-encrypted-banner' }, [
          el('strong', { text: 'Encrypted EPM (#EPM): ' }),
          el('span', {
            text: 'Contact details in this record are end-to-end encrypted for the owner and approved readers. Public cryptographic identity, keys, and content integrity remain verifiable below.',
          }),
        ]),
      );
    }

    // ── Header / Identity card left column ──
    const avatarNode = model.photo
      ? el('img', {
          className: 'epmv-avatar-img',
          src: model.photo.uri,
          alt: `${model.displayName} photo`,
          'data-testid': 'epm-photo',
        })
      : el(
          'div',
          {
            className: 'epmv-avatar-monogram',
            'aria-hidden': 'true',
          },
          [model.encrypted ? makeLockSvg(34) : monogramFor(model.displayName)],
        );

    const badges = [
      el('span', { className: 'epmv-badge', text: entityTypeLabel(model.entityType), 'data-testid': 'epm-entity-type' }),
      el('span', {
        className: 'epmv-badge epmv-badge-ok',
        text: verifiedMode === 'local' ? 'SHA-256 CID Computed' : 'SHA-256 CID Verified',
        'data-testid': 'epm-verified-badge',
      }),
      el('span', {
        className: 'epmv-badge epmv-badge-neutral',
        text: model.encrypted ? '#EPM Sealed' : '$EPM Cleartext',
        'data-testid': 'epm-format-badge',
      }),
    ];

    const subtitleParts = [model.jobTitle, model.legalName && model.legalName !== model.displayName ? model.legalName : '']
      .filter(Boolean);
    const subtitle = subtitleParts.join(' · ') || model.occupation;

    const identityTop = el('div', { className: 'epmv-identity-top' }, [
      el('div', { className: 'epmv-avatar' }, [avatarNode]),
      el('div', { className: 'epmv-identity-meta' }, [
        el('div', { className: 'epmv-badges' }, badges),
        el('h1', { className: 'epmv-name', text: model.displayName, 'data-testid': 'epm-display-name' }),
        subtitle ? el('p', { className: 'epmv-subtitle', text: subtitle, 'data-testid': 'epm-subtitle' }) : null,
        model.occupation && subtitle !== model.occupation
          ? el('p', { className: 'epmv-muted epmv-subline', text: model.occupation })
          : null,
        model.alternateNames.length
          ? el('p', { className: 'epmv-muted epmv-subline', text: `Also known as: ${model.alternateNames.join(', ')}` })
          : null,
      ]),
    ]);

    // ── Contact rows ──
    const contactRows = [];
    if (!model.encrypted) {
      if (model.email) {
        contactRows.push(
          el('div', { className: 'epmv-field-row' }, [
            el('span', { className: 'epmv-field-label', text: 'Email' }),
            el('a', {
              className: 'epmv-field-value epmv-link',
              href: `mailto:${model.email}`,
              text: model.email,
              'data-testid': 'epm-email',
            }),
          ]),
        );
      }
      if (model.telephone) {
        const cleanTel = model.telephone.replace(/[^+0-9#*(),;-]/g, '');
        contactRows.push(
          el('div', { className: 'epmv-field-row' }, [
            el('span', { className: 'epmv-field-label', text: 'Phone' }),
            cleanTel
              ? el('a', {
                  className: 'epmv-field-value epmv-link',
                  href: `tel:${cleanTel}`,
                  text: model.telephone,
                  'data-testid': 'epm-telephone',
                })
              : el('span', { className: 'epmv-field-value', text: model.telephone, 'data-testid': 'epm-telephone' }),
          ]),
        );
      }
      if (model.website) {
        contactRows.push(
          el('div', { className: 'epmv-field-row' }, [
            el('span', { className: 'epmv-field-label', text: 'Website' }),
            el('a', {
              className: 'epmv-field-value epmv-link',
              href: model.website,
              target: '_blank',
              rel: 'noopener noreferrer',
              text: model.website,
              'data-testid': 'epm-website',
            }),
          ]),
        );
      }
      const formattedAddr = formatAddressLines(model.address);
      if (formattedAddr) {
        contactRows.push(
          el('div', { className: 'epmv-field-row' }, [
            el('span', { className: 'epmv-field-label', text: 'Address' }),
            el('span', { className: 'epmv-field-value', text: formattedAddr, 'data-testid': 'epm-address' }),
          ]),
        );
      }
      if (model.organizationId) {
        contactRows.push(
          el('div', { className: 'epmv-field-row' }, [
            el('span', { className: 'epmv-field-label', text: 'Organization ID' }),
            el('span', { className: 'epmv-field-value epmv-mono', text: model.organizationId }),
          ]),
        );
      }
      for (const cp of model.contactPoints) {
        const parts = [cp.email, cp.telephone, cp.url].filter(Boolean);
        contactRows.push(
          el('div', { className: 'epmv-field-row' }, [
            el('span', { className: 'epmv-field-label', text: cp.label || contactKindLabel(cp.kind) }),
            el('span', { className: 'epmv-field-value', text: parts.join(' · ') }),
          ]),
        );
      }
    }

    // ── Primary Action Buttons ──
    const stem = fileStemFor(model.displayName, cid);
    const fullVCard = model.encrypted ? '' : buildVCard(model, cid, { includePhoto: true });
    const qrVCard = model.encrypted ? '' : buildVCard(model, cid, { includePhoto: false });

    const actionButtons = [];
    if (!model.encrypted) {
      actionButtons.push(
        el('button', {
          type: 'button',
          className: 'btn btn-primary',
          text: 'Save vCard (.vcf)',
          'data-testid': 'epm-download-vcf',
          onClick: () => triggerDownload(fullVCard, 'text/vcard;charset=utf-8', `${stem}.vcf`),
        }),
      );
    }
    actionButtons.push(
      el('button', {
        type: 'button',
        className: model.encrypted ? 'btn btn-primary' : 'btn',
        text: 'Download EPM (.epm)',
        'data-testid': 'epm-download-epm',
        onClick: () => triggerDownload(model.canonicalBytes, 'application/x-flatbuffers', `${stem}.epm`),
      }),
    );

    const copyLinkBtn = el('button', {
      type: 'button',
      className: 'btn',
      text: 'Copy link',
      'data-testid': 'epm-copy-link',
    });
    copyLinkBtn.addEventListener('click', () => {
      if (navigator.clipboard && navigator.clipboard.writeText) {
        navigator.clipboard.writeText(shareUrl).then(() => {
          copyLinkBtn.textContent = 'Link copied';
          setTimeout(() => { copyLinkBtn.textContent = 'Copy link'; }, 1800);
        }, () => {});
      }
    });
    actionButtons.push(copyLinkBtn);

    if (rawUrl) {
      actionButtons.push(
        el('a', {
          className: 'btn',
          href: rawUrl,
          target: '_blank',
          rel: 'noopener noreferrer',
          text: 'Raw IPFS record',
          'data-testid': 'epm-raw-ipfs-link',
        }),
      );
    }

    const leftCol = el('div', { className: 'epmv-main-col' }, [
      identityTop,
      contactRows.length
        ? el('div', { className: 'epmv-fields', 'data-testid': 'epm-contact-fields' }, contactRows)
        : !model.encrypted
          ? el('p', {
              className: 'epmv-muted epmv-no-contact',
              text: 'No public contact fields are attached to this record beyond its name and cryptographic identity.',
            })
          : null,
      el('div', { className: 'epmv-actions' }, actionButtons),
    ]);

    // ── Right column: QR card (cleartext) or Sealed summary (encrypted) ──
    let qrContent;
    if (!model.encrypted) {
      let qrImg = null;
      let qrError = '';
      try {
        const dataUrl = await QRCode.toDataURL(qrVCard, {
          errorCorrectionLevel: 'L',
          margin: 2,
          width: 480,
        });
        qrImg = el('img', {
          src: dataUrl,
          alt: `vCard QR code for ${model.displayName}`,
          className: 'epmv-qr-img',
          'data-testid': 'epm-qr-img',
        });
      } catch {
        qrError = 'Contact card exceeds QR capacity; use Save vCard (.vcf).';
      }
      qrContent = el('div', { className: 'epmv-qr-panel' }, [
        el('div', { className: 'epmv-qr-frame' }, [
          qrImg || el('span', { className: 'epmv-qr-fallback', text: qrError }),
        ]),
        el('p', { className: 'epmv-qr-caption', text: 'Scan to add contact (vCard 3.0)' }),
      ]);
    } else {
      qrContent = el('div', { className: 'epmv-qr-panel epmv-sealed-panel' }, [
        el('div', { className: 'epmv-sealed-glyph', 'aria-hidden': 'true' }, [makeLockSvg(42)]),
        el('p', { className: 'epmv-qr-caption', text: 'Details sealed with X25519 + ML-KEM-768' }),
        el('p', {
          className: 'epmv-muted epmv-sealed-note',
          text: 'Download the .epm file or open it inside SpaceAware or an authorized SDN node to decrypt.',
        }),
      ]);
    }

    const cidBox = el('div', { className: 'epmv-cid-box' }, [
      el('span', { className: 'epmv-cid-label', text: 'EPM CID (IPFS)' }),
      el('div', { className: 'epmv-cid-row' }, [
        el('code', { className: 'epmv-cid-val', title: cid, text: cid, 'data-testid': 'epm-cid' }),
        makeCopyButton('Copy', cid, 'epm-copy-cid'),
      ]),
    ]);

    const rightCol = el('aside', { className: 'epmv-side-col' }, [qrContent, cidBox]);

    const primaryCard = el('article', { className: 'card epmv-profile-card', 'data-testid': 'epm-profile-card' }, [
      leftCol,
      rightCol,
    ]);

    // ── Cryptographic identity & provenance card ──
    const metaItems = [
      { label: 'Source', value: sourceLabel },
      { label: 'Record Format', value: `${model.fileIdentifier} (${model.canonicalBytes.length.toLocaleString()} bytes)` },
      model.peerId ? { label: 'Peer ID', value: model.peerId, mono: true, copy: true, testId: 'epm-peer-id' } : null,
      model.signatureAlgorithm ? { label: 'Signature Algorithm', value: model.signatureAlgorithm, mono: true } : null,
      model.signatureTimestamp ? { label: 'Signed At', value: formatUnixSeconds(model.signatureTimestamp) } : null,
      model.revisionSeq ? { label: 'Revision', value: `#${model.revisionSeq}` } : null,
      model.expiresAtMs ? { label: 'Expires At', value: formatUnixMs(model.expiresAtMs) } : null,
      { label: 'Transport Binding', value: model.hasTransportBinding ? 'Present' : 'None' },
    ].filter(Boolean);

    const metaGrid = el(
      'dl',
      { className: 'epmv-meta-grid' },
      metaItems.map((item) =>
        el('div', { className: 'epmv-meta-item' }, [
          el('dt', { text: item.label }),
          el('dd', { className: item.mono ? 'epmv-mono' : '' }, [
            el('span', { text: item.value, 'data-testid': item.testId }),
            item.copy ? makeCopyButton('Copy', item.value) : null,
          ]),
        ]),
      ),
    );

    if (model.previousEpmCid) {
      metaGrid.appendChild(
        el('div', { className: 'epmv-meta-item' }, [
          el('dt', { text: 'Previous Revision' }),
          el('dd', { className: 'epmv-mono' }, [
            el('a', {
              className: 'epmv-link',
              href: `#${model.previousEpmCid}`,
              text: truncateMiddle(model.previousEpmCid, 20, 14),
              title: model.previousEpmCid,
              'data-testid': 'epm-prev-cid-link',
            }),
          ]),
        ]),
      );
    }

    if (model.signature) {
      metaGrid.appendChild(
        el('div', { className: 'epmv-meta-item epmv-meta-wide' }, [
          el('dt', { text: `Embedded Signature (${Math.floor(model.signature.length / 2)} bytes)` }),
          el('dd', { className: 'epmv-mono' }, [
            el('span', { title: model.signature, text: truncateMiddle(model.signature, 28, 20) }),
            makeCopyButton('Copy', model.signature, 'epm-copy-sig'),
          ]),
        ]),
      );
    }

    const cryptoChildren = [
      el('div', { className: 'epmv-section-head' }, [
        el('h2', { text: 'Cryptographic Identity & Verification' }),
        el('p', {
          className: 'epmv-muted',
          text: 'Content integrity verified locally against the SHA-256 CID. Public keys come directly from the canonical SDS FlatBuffer record.',
        }),
      ]),
      metaGrid,
    ];

    if (model.keys.length > 0) {
      const keyRows = model.keys.map((k) =>
        el('div', { className: 'epmv-key-row', 'data-testid': 'epm-key-row' }, [
          el('div', { className: 'epmv-key-meta' }, [
            el('span', { className: 'epmv-key-role', text: keyRoleLabel(k.keyRole, k.keyType) }),
            el('span', { className: 'epmv-badge epmv-badge-neutral', text: k.algorithm }),
            k.publicKey
              ? el('span', { className: 'epmv-muted epmv-key-bytes', text: `${Math.floor(k.publicKey.length / 2)} B` })
              : null,
          ]),
          el('div', { className: 'epmv-key-val-row' }, [
            el('code', {
              className: 'epmv-mono epmv-key-hex',
              title: k.publicKey || k.keyAddress,
              text: truncateMiddle(k.publicKey || k.keyAddress || '—', 28, 18),
            }),
            k.publicKey ? makeCopyButton('Copy', k.publicKey) : null,
          ]),
        ]),
      );
      cryptoChildren.push(
        el('div', { className: 'epmv-subsection' }, [
          el('h3', { text: `Public Keys (${model.keys.length})` }),
          el('div', { className: 'epmv-key-list' }, keyRows),
        ]),
      );
    }

    if (model.chainProofs.length > 0) {
      const proofRows = model.chainProofs.map((p) =>
        el('div', { className: 'epmv-key-row', 'data-testid': 'epm-chain-proof' }, [
          el('div', { className: 'epmv-key-meta' }, [
            el('span', { className: 'epmv-key-role', text: p.chain ? p.chain.toUpperCase() : 'CHAIN' }),
            p.algorithm ? el('span', { className: 'epmv-badge epmv-badge-neutral', text: p.algorithm }) : null,
            p.keyPath ? el('span', { className: 'epmv-muted epmv-key-bytes epmv-mono', text: p.keyPath }) : null,
          ]),
          el('div', { className: 'epmv-key-val-row' }, [
            el('code', { className: 'epmv-mono epmv-key-hex', text: p.address || p.publicKey }),
            p.address ? makeCopyButton('Copy', p.address) : null,
          ]),
        ]),
      );
      cryptoChildren.push(
        el('div', { className: 'epmv-subsection' }, [
          el('h3', { text: `Chain Binding Proofs (${model.chainProofs.length})` }),
          el('div', { className: 'epmv-key-list' }, proofRows),
        ]),
      );
    }

    if (model.domainProofs.length > 0) {
      const domainRows = model.domainProofs.map((p) =>
        el('div', { className: 'epmv-key-row' }, [
          el('div', { className: 'epmv-key-meta' }, [
            el('span', { className: 'epmv-key-role', text: p.domains.join(', ') }),
            el('span', { className: 'epmv-badge epmv-badge-neutral', text: p.algorithm }),
          ]),
        ]),
      );
      cryptoChildren.push(
        el('div', { className: 'epmv-subsection' }, [
          el('h3', { text: `Domain Binding Proofs (${model.domainProofs.length})` }),
          el('div', { className: 'epmv-key-list' }, domainRows),
        ]),
      );
    }

    if (model.multiformatAddresses.length > 0) {
      const maddrRows = model.multiformatAddresses.map((maddr) =>
        el('div', { className: 'epmv-key-row' }, [
          el('div', { className: 'epmv-key-val-row' }, [
            el('code', { className: 'epmv-mono epmv-key-hex', text: maddr }),
            makeCopyButton('Copy', maddr),
          ]),
        ]),
      );
      cryptoChildren.push(
        el('div', { className: 'epmv-subsection' }, [
          el('h3', { text: `Multiformat Addresses (${model.multiformatAddresses.length})` }),
          el('div', { className: 'epmv-key-list' }, maddrRows),
        ]),
      );
    }

    const cryptoCard = el('section', { className: 'card epmv-crypto-card', 'data-testid': 'epm-crypto-card' }, cryptoChildren);
    const wrapper = el('div', { className: 'epmv-stack' }, [...banners, primaryCard, cryptoCard]);
    setStage(wrapper);
  }

  async function loadFromLocation() {
    const token = ++loadToken;
    const target = extractTargetFromLocation();
    if (lookupInput && target.value) {
      lookupInput.value = target.value;
    }

    if (target.kind === 'empty') {
      renderEmptyState();
      return;
    }
    if (target.kind === 'peerId') {
      renderErrorState({
        title: 'Peer ID given instead of an EPM CID',
        message: 'Public EPM links are addressed by their immutable IPFS content identifier (bafkrei…), not a Peer ID. Paste the account or node EPM CID above, or open a downloaded .epm file.',
        detail: target.value,
      });
      return;
    }
    if (target.kind === 'invalid') {
      renderErrorState({
        title: 'Invalid EPM identifier',
        message: 'Expected a CIDv1 raw SHA-256 content identifier starting with bafkrei… (59 characters).',
        detail: target.value,
      });
      return;
    }

    renderLoadingState(target.value);
    const fallbackRawUrl = `${target.customNode || DEFAULT_NODES[0]}/ipfs/${target.value}`;
    try {
      const fetched = await fetchVerifiedEpm(target.value, target.customNode);
      if (token !== loadToken) return;
      const model = decodeEpmRecord(fetched.bytes);
      if (!model.encrypted && !model.photo && model.photoCid) {
        model.photo = await tryFetchPhotoCid(model.photoCid, fetched.gateway);
        if (token !== loadToken) return;
      }
      await renderRecord({
        model,
        cid: fetched.cid,
        sourceLabel: new URL(fetched.gateway).host,
        rawUrl: fetched.rawUrl,
        verifiedMode: 'network',
      });
    } catch (error) {
      if (token !== loadToken) return;
      const isSecurity = Boolean(error && error.code === 'CID_MISMATCH');
      renderErrorState({
        title: isSecurity ? 'Content integrity check failed' : 'Could not load EPM from SDN',
        message: isSecurity
          ? 'The bytes returned by the gateway do not match the SHA-256 CID in this link. Display has been blocked.'
          : error && error.status === 404
            ? 'This EPM CID was not found on the Space Data Network node. If it was just published, wait a few seconds and retry.'
            : (error && error.message) || 'Network error while fetching the EPM record.',
        cid: target.value,
        detail: isSecurity ? `Expected: ${target.value} · Computed: ${error.computedCid}` : target.value,
        isSecurity,
        rawUrl: fallbackRawUrl,
      });
    }
  }

  async function loadLocalFile(file) {
    if (!file) return;
    const token = ++loadToken;
    try {
      if (file.size > MAX_EPM_BYTES) {
        throw new Error(`File exceeds ${Math.round(MAX_EPM_BYTES / 1024)} KiB limit.`);
      }
      const bytes = new Uint8Array(await file.arrayBuffer());
      const model = decodeEpmRecord(bytes);
      const cid = await cidv1RawSha256(model.canonicalBytes);
      if (token !== loadToken) return;
      if (lookupInput) lookupInput.value = cid;
      await renderRecord({
        model,
        cid,
        sourceLabel: `Local file (${file.name})`,
        rawUrl: '',
        verifiedMode: 'local',
      });
    } catch (error) {
      if (token !== loadToken) return;
      renderErrorState({
        title: 'Could not read local .epm file',
        message: (error && error.message) || 'The selected file is not a valid SDS EPM FlatBuffer.',
        detail: file.name,
      });
    }
  }

  if (lookupForm && lookupInput) {
    lookupForm.addEventListener('submit', (event) => {
      event.preventDefault();
      const parsed = parseUserInput(lookupInput.value);
      if (parsed.kind === 'empty') {
        window.history.replaceState(null, '', window.location.pathname + window.location.search);
        void loadFromLocation();
        return;
      }
      if (parsed.kind === 'cid') {
        navigateToCid(parsed.value);
        return;
      }
      if (parsed.kind === 'peerId') {
        renderErrorState({
          title: 'Peer ID given instead of an EPM CID',
          message: 'Public EPM links are addressed by their immutable IPFS content identifier (bafkrei…), not a Peer ID.',
          detail: parsed.value,
        });
        return;
      }
      renderErrorState({
        title: 'Invalid EPM identifier',
        message: 'Paste an EPM CID starting with bafkrei… or a full https://spacedatanetwork.org/epm/#bafkrei… link.',
        detail: parsed.value,
      });
    });
  }

  if (openFileBtn && fileInput) {
    openFileBtn.addEventListener('click', () => fileInput.click());
    fileInput.addEventListener('change', () => {
      const file = fileInput.files && fileInput.files[0];
      fileInput.value = '';
      void loadLocalFile(file);
    });
  }

  window.addEventListener('hashchange', () => {
    void loadFromLocation();
  });

  window.SDN_EPM_VIEWER = {
    CANONICAL_VIEWER_BASE,
    DEFAULT_NODES,
    cidv1RawSha256,
    decodeEpmRecord,
    buildVCard,
  };

  void loadFromLocation();
}

if (typeof window !== 'undefined') {
  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', initViewer);
  } else {
    initViewer();
  }
}
