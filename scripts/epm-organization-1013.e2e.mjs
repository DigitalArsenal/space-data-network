#!/usr/bin/env node
// EPM 1.0.13 Organization end-to-end check (DigitalArsenal/spacedatanetwork-stack#3257):
//   1. Go epm.EPMSigningPayload / epm.VerifyEPMSignature against BOTH published
//      SDS conformance vectors (epm-1.0.12-signed.json and
//      epm-1.0.13-organization-signed.json), cross-checked byte-for-byte with
//      hd-wallet-wasm 2.5.0 buildEPMSigningContent;
//   2. Every EPM 1.0.13 organization field is inside the Go signing preimage
//      (mutating any one field breaks VerifyEPMSignature), every stored
//      ORGANIZATION_ROLES element including UNSPECIFIED is projected by name,
//      and unknown enum ordinals (ENTITY_TYPE, ORGANIZATION_STATUS,
//      ORGANIZATION_ROLES, CONTACT_POINTS[].KIND) fail closed;
//   3. Go vcard.EPMToVCard / CompactQRVCard / VCardToEPM round-trip Organization
//      records with RFC 6350 KIND:org and WEBSITE;
//   4. Go directory service + HTTP API (/api/v1/admin/directory/import,
//      /api/directory/organizations, /api/directory/nodes, /api/directory/users)
//      + sdn-js createServerAdapter().directory, createRemoteSdnBackend(),
//      decodeEpmFlatBuffer(), createVCardQrPayload(), and epmJsonFromVCard()
//      classify Organization records as "organization" end-to-end without
//      misfiling them as "user" or "node".
import assert from 'node:assert/strict';
import { execFileSync, spawn } from 'node:child_process';
import crypto from 'node:crypto';
import { existsSync, mkdtempSync, readdirSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

const root = fileURLToPath(new URL('../', import.meta.url));
const serverDir = path.join(root, 'sdn-server');
const sdnJsDir = path.join(root, 'sdn-js');
const fixturesDir = path.join(root, 'scripts/fixtures/epm-organization');
const sdsModules = path.join(sdnJsDir, 'node_modules');
const sdsPkg = path.join(sdsModules, 'spacedatastandards.org');

function resolvePatchedWasmedgeDir() {
  const base = path.join(os.homedir(), '.sdn-wasmedge-static-macos-patched');
  const patchFile = readFileSync(path.join(serverDir, 'internal/wasmrt/patch_series.go'), 'utf8');
  const series = /WasmEdge_SDNPatchSeries[0-9]+/.exec(patchFile)?.[0];
  const candidates = [];
  if (process.env.WASMEDGE_DIR && existsSync(path.join(process.env.WASMEDGE_DIR, 'include/wasmedge/wasmedge.h'))) {
    candidates.push(process.env.WASMEDGE_DIR);
  }
  if (existsSync(base)) {
    const works = readdirSync(base, { withFileTypes: true })
      .filter((entry) => entry.isDirectory() && entry.name.startsWith('work-'))
      .map((entry) => path.join(base, entry.name, 'prefix'))
      .sort()
      .reverse();
    candidates.push(...works, path.join(base, 'prefix'));
  }
  for (const candidate of candidates) {
    const lib = path.join(candidate, 'lib/libwasmedge.a');
    if (!existsSync(path.join(candidate, 'link.flags')) || !existsSync(lib)) continue;
    if (!series) return candidate;
    try {
      const symbols = execFileSync('nm', ['-g', lib], { encoding: 'utf8', maxBuffer: 64 << 20 });
      if (new RegExp(`_*${series}\\b`).test(symbols)) return candidate;
    } catch {
      /* try next candidate */
    }
  }
  if (process.env.WASMEDGE_DIR && existsSync(path.join(process.env.WASMEDGE_DIR, 'include/wasmedge/wasmedge.h'))) {
    return process.env.WASMEDGE_DIR;
  }
  throw new Error(`No WasmEdge prefix carries ${series || 'required symbols'}`);
}

const v12 = JSON.parse(readFileSync(path.join(fixturesDir, 'epm-1.0.12-signed.json'), 'utf8'));
const v13 = JSON.parse(readFileSync(path.join(fixturesDir, 'epm-1.0.13-organization-signed.json'), 'utf8'));
const v12Raw = Buffer.from(v12.record_base64, 'base64');
const v13Raw = Buffer.from(v13.record_base64, 'base64');

// Build sdn-js dist so edits to src/ui/runtime/epm-flatbuffer.ts are exercised.
const uiEntry = path.join(sdnJsDir, 'dist/ui/index.mjs');
execFileSync('npm', ['run', 'build:core'], { cwd: sdnJsDir, stdio: 'inherit', timeout: 120000 });

const load = (p) => import(pathToFileURL(p).href);
const fb = await load(path.join(sdsModules, 'flatbuffers/js/flatbuffers.js'));
const epmLib = await load(path.join(sdsPkg, 'lib/js/EPM/main.js'));
const ui = await load(uiEntry);
const walletMod = await load(path.join(sdsModules, 'hd-wallet-wasm/dist/runtime/epm-attestation.mjs'));

function encodeSizePrefixedEPM(obj) {
  const b = new fb.Builder(2048);
  epmLib.EPM.finishSizePrefixedEPMBuffer(b, obj.pack(b));
  return Buffer.from(b.asUint8Array());
}

function unpackRawEPM(raw) {
  return epmLib.EPM.getRootAsEPM(new fb.ByteBuffer(new Uint8Array(raw))).unpack();
}

const v12Plain = unpackRawEPM(v12Raw);
const v13Plain = unpackRawEPM(v13Raw);
const v12Sized = encodeSizePrefixedEPM(v12Plain);
const v13Sized = encodeSizePrefixedEPM(v13Plain);

// --- 1. Cross-check hd-wallet-wasm 2.6.1 preimage against SDS fixtures ---
assert.equal(Buffer.from(walletMod.buildEPMSigningContent(v12Plain)).toString('utf8'), v12.preimage,
  'hd-wallet-wasm 2.6.1 matches 1.0.12 preimage');
assert.equal(Buffer.from(walletMod.buildEPMSigningContent(v13Plain)).toString('utf8'), v13.preimage,
  'hd-wallet-wasm 2.6.1 matches 1.0.13 organization preimage');

// --- 1b. EPM 1.0.15 Rule 10 (ORGANIZATION_SIZE & FOUNDING, #3233) ---
// Build a real Ed25519-signed 1.0.15 Organization record via hd-wallet-wasm 2.6.1
// preimage + Node crypto Ed25519 so Go VerifyEPMSignature verifies the exact
// cross-runtime Rule 10 signature, plus default/empty table omission checks.
const { publicKey: r10PubObj, privateKey: r10PrivObj } = crypto.generateKeyPairSync('ed25519');
const r10PubRaw = r10PubObj.export({ format: 'der', type: 'spki' }).subarray(-32);
const r10PubHex = r10PubRaw.toString('hex');

const v15Obj = unpackRawEPM(v13Raw);
v15Obj.KEYS = [
  Object.assign(new epmLib.CryptoKeyT(), {
    PUBLIC_KEY: r10PubHex,
    KEY_TYPE: epmLib.KeyType.Signing,
    ALGORITHM: 'ed25519',
    ENCODING: 'raw-ed25519',
  }),
];
v15Obj.SIGNATURE_ALGORITHM = 'ed25519';
v15Obj.SIGNATURE_TIMESTAMP = 1797830400n;
v15Obj.ORGANIZATION_SIZE = Object.assign(new epmLib.EPMOrganizationSizeT(), {
  TIER: epmLib.epmSizeTier.MID,
  BASIS: epmLib.epmSizeBasis.EMPLOYEES,
  BASIS_VALUE: 1250n,
  STATED_VALUE: '1,250 employees',
  AS_OF: '2025-12-31',
  SOURCE_URL: 'https://www.example.com/about/facts',
  RETRIEVED_AT: '2026-12-21T07:00:00Z',
});
v15Obj.FOUNDING = Object.assign(new epmLib.EPMFoundingT(), {
  YEAR: 2012,
  STATED_VALUE: '2012-03-14',
  SOURCE_URL: 'https://www.example.com/about/history',
  RETRIEVED_AT: '2026-12-21T07:00:00Z',
});
const v15PreimageBuf = Buffer.from(walletMod.buildEPMSigningContent(v15Obj));
const v15Preimage = v15PreimageBuf.toString('utf8');
v15Obj.SIGNATURE = crypto.sign(null, v15PreimageBuf, r10PrivObj).toString('hex');
const v15Sized = encodeSizePrefixedEPM(v15Obj);

// Empty/default Rule 10 tables MUST project identically to pre-1.0.15 records.
const v13EmptyR10Obj = unpackRawEPM(v13Raw);
v13EmptyR10Obj.ORGANIZATION_SIZE = Object.assign(new epmLib.EPMOrganizationSizeT(), {
  TIER: epmLib.epmSizeTier.UNSPECIFIED,
  BASIS: epmLib.epmSizeBasis.UNSPECIFIED,
  BASIS_VALUE: 0n,
  STATED_VALUE: '   ',
  AS_OF: '',
  SOURCE_URL: '',
  RETRIEVED_AT: '',
});
v13EmptyR10Obj.FOUNDING = Object.assign(new epmLib.EPMFoundingT(), {
  YEAR: 0,
  STATED_VALUE: '',
  SOURCE_URL: '  ',
  RETRIEVED_AT: '',
});
const v13EmptyR10Sized = encodeSizePrefixedEPM(v13EmptyR10Obj);
assert.equal(Buffer.from(walletMod.buildEPMSigningContent(v13EmptyR10Obj)).toString('utf8'), v13.preimage,
  'empty/default Rule 10 tables must produce byte-identical 1.0.13 preimage in hd-wallet-wasm 2.6.1');

const decoded15 = ui.decodeEpmFlatBuffer(new Uint8Array(v15Sized));
assert.deepEqual(decoded15.organization_size, {
  tier: 'MID',
  basis: 'EMPLOYEES',
  basis_value: 1250,
  stated_value: '1,250 employees',
  as_of: '2025-12-31',
  source_url: 'https://www.example.com/about/facts',
  retrieved_at: '2026-12-21T07:00:00Z',
});
assert.deepEqual(decoded15.founding, {
  year: 2012,
  stated_value: '2012-03-14',
  source_url: 'https://www.example.com/about/history',
  retrieved_at: '2026-12-21T07:00:00Z',
});

// Unknown Rule 10 enum ordinals must fail closed in hd-wallet-wasm and sdn-js.
for (const [label, mut] of [
  ['ORGANIZATION_SIZE.TIER', (o) => { o.ORGANIZATION_SIZE.TIER = 99; }],
  ['ORGANIZATION_SIZE.BASIS', (o) => { o.ORGANIZATION_SIZE.BASIS = 99; }],
]) {
  const badObj = unpackRawEPM(v15Sized.subarray(4));
  mut(badObj);
  assert.throws(() => walletMod.buildEPMSigningContent(badObj), RangeError,
    `hd-wallet-wasm 2.6.1 must refuse unknown ${label}`);
  assert.throws(() => ui.decodeEpmFlatBuffer(new Uint8Array(encodeSizePrefixedEPM(badObj))), RangeError,
    `sdn-js decodeEpmFlatBuffer must refuse unknown ${label}`);
}

// --- 2. Check sdn-js decodeEpmFlatBuffer() on 1.0.12 User, 1.0.13 Org, and unknown enum ---
const decoded12 = ui.decodeEpmFlatBuffer(new Uint8Array(v12Sized));
assert.equal(decoded12.entity_type, 'user');
assert.equal(decoded12.directory_kind, 'user');
assert.equal(decoded12.dn, 'Example Person');

const decoded13 = ui.decodeEpmFlatBuffer(new Uint8Array(v13Sized));
assert.equal(decoded13.entity_type, 'organization');
assert.equal(decoded13.directory_kind, 'organization');
assert.equal(decoded13.dn, 'Example Orbital Systems');
assert.equal(decoded13.organization_id, 'example-orbital-systems');
assert.equal(decoded13.website, 'https://www.example.com');
assert.equal(decoded13.parent_organization_id, 'example-aerospace-holdings');
assert.equal(decoded13.organization_status, 'ACQUIRED');
assert.deepEqual(decoded13.organization_roles, ['COMPONENT_SUPPLIER', 'SATELLITE_MANUFACTURER']);
assert.equal(decoded13.external_identifiers.length, 2);
assert.equal(decoded13.logo_provenance.source_sha256, '6b7fa434f92a8b80aab02d9bf1a12e49ffcae424e4013a1c4f68b67e3d2bbcd0');
assert.equal(decoded13.contact_points.length, 2);
assert.equal(decoded13.contact_points[0].kind, 'PRESS');

const unknownEntityObj = unpackRawEPM(v13Raw);
unknownEntityObj.ENTITY_TYPE = 99;
const unknownEntitySized = encodeSizePrefixedEPM(unknownEntityObj);
assert.throws(() => ui.decodeEpmFlatBuffer(new Uint8Array(unknownEntitySized)), RangeError,
  'sdn-js decodeEpmFlatBuffer must refuse unknown ENTITY_TYPE');

// Check sdn-js vCard QR / parsing for Organization
const orgQrVcard = ui.createVCardQrPayload({
  ...decoded13,
  peer_id: 'example-orbital-systems',
});
assert.match(orgQrVcard, /\r\nKIND:org\r\n/, 'sdn-js QR vCard emits KIND:org');
const parsedOrgQr = ui.epmJsonFromVCard(orgQrVcard);
assert.equal(parsedOrgQr.entity_type, 'organization');
assert.equal(parsedOrgQr.directory_kind, 'organization');
// The card in a node's QR code links its signed record (stack #4021).
const linkedRecord = 'bafkreib5bs7nqvldy42hatntu6p6lu2qikcrzvypuktfmcwbg6ivexsuji';
const parsedNodeQr = ui.epmJsonFromVCard(`BEGIN:VCARD\r\nVERSION:3.0\r\nN:;Relay One;;;\r\nFN:Relay One\r\nEMAIL:ops@example.org\r\nEMAIL;type=INTERNET;type=epmcid:${linkedRecord.slice(0, 40)}\r\n ${linkedRecord.slice(40)}@epmcid.spacedatanetwork.org\r\nEND:VCARD\r\n`);
assert.equal(parsedNodeQr.epm_cid, linkedRecord, 'sdn-js reads the record a QR card links');
assert.equal(parsedNodeQr.email, 'ops@example.org');

// Build tampered and edge-case EPM buffers for the Go harness.
const tamperBuilders = {
  ENTITY_TYPE: (o) => { o.ENTITY_TYPE = epmLib.EntityType.User; },
  ORGANIZATION_ID: (o) => { o.ORGANIZATION_ID = 'example-hijacked'; },
  WEBSITE: (o) => { o.WEBSITE = 'https://evil.example.net'; },
  EXTERNAL_IDENTIFIERS: (o) => { o.EXTERNAL_IDENTIFIERS[0].RECORD_ID = '11111111111111111111'; },
  ORGANIZATION_ROLES: (o) => { o.ORGANIZATION_ROLES = [epmLib.epmOrganizationRole.OPERATOR]; },
  PARENT_ORGANIZATION_ID: (o) => { o.PARENT_ORGANIZATION_ID = 'example-other-holdings'; },
  ORGANIZATION_STATUS: (o) => { o.ORGANIZATION_STATUS = epmLib.epmOrganizationStatus.ACTIVE; },
  LOGO_PROVENANCE: (o) => { o.LOGO_PROVENANCE.LICENSE = 'CC0'; },
  CONTACT_POINTS: (o) => { o.CONTACT_POINTS[1].EMAIL = 'attacker@example.net'; },
  'CONTACT_POINTS.KIND': (o) => { o.CONTACT_POINTS[0].KIND = epmLib.epmContactKind.SECURITY; },
  'CONTACT_POINTS.ADDRESS': (o) => { o.CONTACT_POINTS.find((c) => c.ADDRESS).ADDRESS.STREET = '2 Example Way'; },
};
const unknownEnumBuilders = {
  ENTITY_TYPE: (o) => { o.ENTITY_TYPE = 99; },
  ORGANIZATION_STATUS: (o) => { o.ORGANIZATION_STATUS = 99; },
  ORGANIZATION_ROLES: (o) => { o.ORGANIZATION_ROLES = [99]; },
  'CONTACT_POINTS.KIND': (o) => { o.CONTACT_POINTS[0].KIND = 99; },
};

const r10TamperBuilders = {
  'ORGANIZATION_SIZE.TIER': (o) => { o.ORGANIZATION_SIZE.TIER = epmLib.epmSizeTier.LARGE; },
  'ORGANIZATION_SIZE.BASIS': (o) => { o.ORGANIZATION_SIZE.BASIS = epmLib.epmSizeBasis.LAUNCHES; },
  'ORGANIZATION_SIZE.BASIS_VALUE': (o) => { o.ORGANIZATION_SIZE.BASIS_VALUE = 1251n; },
  'ORGANIZATION_SIZE.STATED_VALUE': (o) => { o.ORGANIZATION_SIZE.STATED_VALUE = '1,251 employees'; },
  'ORGANIZATION_SIZE.AS_OF': (o) => { o.ORGANIZATION_SIZE.AS_OF = '2026-01-01'; },
  'ORGANIZATION_SIZE.SOURCE_URL': (o) => { o.ORGANIZATION_SIZE.SOURCE_URL = 'https://evil.example.net/facts'; },
  'ORGANIZATION_SIZE.RETRIEVED_AT': (o) => { o.ORGANIZATION_SIZE.RETRIEVED_AT = '2026-12-21T07:00:01Z'; },
  'FOUNDING.YEAR': (o) => { o.FOUNDING.YEAR = 2013; },
  'FOUNDING.STATED_VALUE': (o) => { o.FOUNDING.STATED_VALUE = '2013-03-14'; },
  'FOUNDING.SOURCE_URL': (o) => { o.FOUNDING.SOURCE_URL = 'https://evil.example.net/history'; },
  'FOUNDING.RETRIEVED_AT': (o) => { o.FOUNDING.RETRIEVED_AT = '2026-12-21T07:00:01Z'; },
};
const r10UnknownEnumBuilders = {
  'ORGANIZATION_SIZE.TIER': (o) => { o.ORGANIZATION_SIZE.TIER = 99; },
  'ORGANIZATION_SIZE.BASIS': (o) => { o.ORGANIZATION_SIZE.BASIS = 99; },
};

const unspecRoleObj = unpackRawEPM(v13Raw);
unspecRoleObj.ORGANIZATION_ROLES = [epmLib.epmOrganizationRole.UNSPECIFIED, epmLib.epmOrganizationRole.OPERATOR];
const unspecRoleSized = encodeSizePrefixedEPM(unspecRoleObj);
const unspecRoleExpectedPreimage = Buffer.from(walletMod.buildEPMSigningContent(unspecRoleObj)).toString('utf8');

const work = mkdtempSync(path.join(serverDir, '.epm-1013-e2e-'));
let serverProc = null;
try {
  writeFileSync(path.join(work, 'v12.epm'), v12Sized);
  writeFileSync(path.join(work, 'v12.preimage'), v12.preimage);
  writeFileSync(path.join(work, 'v13.epm'), v13Sized);
  writeFileSync(path.join(work, 'v13.preimage'), v13.preimage);
  writeFileSync(path.join(work, 'v13-empty-r10.epm'), v13EmptyR10Sized);
  writeFileSync(path.join(work, 'v15.epm'), v15Sized);
  writeFileSync(path.join(work, 'v15.preimage'), v15Preimage);
  writeFileSync(path.join(work, 'unspec-role.epm'), unspecRoleSized);
  writeFileSync(path.join(work, 'unspec-role.preimage'), unspecRoleExpectedPreimage);
  for (const [name, fn] of Object.entries(tamperBuilders)) {
    const o = unpackRawEPM(v13Raw);
    fn(o);
    writeFileSync(path.join(work, `tamper-${name}.epm`), encodeSizePrefixedEPM(o));
  }
  for (const [name, fn] of Object.entries(r10TamperBuilders)) {
    const o = unpackRawEPM(v15Sized.subarray(4));
    fn(o);
    writeFileSync(path.join(work, `tamper-${name}.epm`), encodeSizePrefixedEPM(o));
  }
  for (const [name, fn] of Object.entries(unknownEnumBuilders)) {
    const o = unpackRawEPM(v13Raw);
    fn(o);
    writeFileSync(path.join(work, `unknown-${name}.epm`), encodeSizePrefixedEPM(o));
  }
  for (const [name, fn] of Object.entries(r10UnknownEnumBuilders)) {
    const o = unpackRawEPM(v15Sized.subarray(4));
    fn(o);
    writeFileSync(path.join(work, `unknown-${name}.epm`), encodeSizePrefixedEPM(o));
  }

  const goHarness = String.raw`
package main

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/EPM"
	"github.com/spacedatanetwork/sdn-server/internal/directory"
	"github.com/spacedatanetwork/sdn-server/internal/epm"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
	"github.com/spacedatanetwork/sdn-server/internal/vcard"
)

func must(err error, what string) {
	if err != nil {
		fmt.Fprintf(os.Stderr, "FAIL %s: %v\n", what, err)
		os.Exit(1)
	}
}

func check(ok bool, what string) {
	if !ok {
		fmt.Fprintf(os.Stderr, "FAIL %s\n", what)
		os.Exit(1)
	}
}

func main() {
	dir := os.Args[1]
	read := func(name string) []byte {
		b, err := os.ReadFile(filepath.Join(dir, name))
		must(err, "read "+name)
		return b
	}

	// 1. Conformance vectors: exact preimage + signature verification (1.0.12, 1.0.13, 1.0.15 Rule 10).
	for _, tc := range []struct{ name, epmFile, preFile string }{
		{"1.0.12", "v12.epm", "v12.preimage"},
		{"1.0.13-org", "v13.epm", "v13.preimage"},
		{"1.0.13-empty-r10", "v13-empty-r10.epm", "v13.preimage"},
		{"1.0.15-rule10", "v15.epm", "v15.preimage"},
	} {
		raw := read(tc.epmFile)
		wantPre := read(tc.preFile)
		gotPre, err := epm.EPMSigningPayload(raw)
		must(err, "EPMSigningPayload "+tc.name)
		check(bytes.Equal(gotPre, wantPre), fmt.Sprintf("preimage %s mismatch:\ngot:  %s\nwant: %s", tc.name, gotPre, wantPre))
		must(epm.VerifyEPMSignature(raw), "VerifyEPMSignature "+tc.name)
	}

	// 2. Stored UNSPECIFIED in ORGANIZATION_ROLES matches hd-wallet-wasm 2.6.1.
	unspecPre, err := epm.EPMSigningPayload(read("unspec-role.epm"))
	must(err, "EPMSigningPayload unspec-role")
	check(bytes.Equal(unspecPre, read("unspec-role.preimage")), "unspec-role preimage matches wallet 2.6.1")

	// 3. Single-field tamper rejection on every 1.0.13 (11) & 1.0.15 Rule 10 (11) field.
	entries, err := os.ReadDir(dir)
	must(err, "readdir")
	tamperCount := 0
	unknownCount := 0
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, "tamper-") && strings.HasSuffix(name, ".epm") {
			tamperCount++
			check(epm.VerifyEPMSignature(read(name)) != nil, "tampered record accepted: "+name)
		}
		if strings.HasPrefix(name, "unknown-") && strings.HasSuffix(name, ".epm") {
			unknownCount++
			_, pErr := epm.EPMSigningPayload(read(name))
			check(pErr != nil, "unknown enum accepted by EPMSigningPayload: "+name)
			check(epm.VerifyEPMSignature(read(name)) != nil, "unknown enum accepted by VerifyEPMSignature: "+name)
		}
	}
	check(tamperCount == 22, fmt.Sprintf("expected 22 tamper checks (11 v1.0.13 + 11 v1.0.15 Rule 10), ran %d", tamperCount))
	check(unknownCount == 6, fmt.Sprintf("expected 6 unknown enum checks (4 v1.0.13 + 2 v1.0.15 Rule 10), ran %d", unknownCount))

	// 4. vCard Organization export + CompactQRVCard + VCardToEPM round-trip.
	v13Bytes := read("v13.epm")
	vc, err := vcard.EPMToVCard(v13Bytes)
	must(err, "EPMToVCard org")
	check(strings.Contains(vc, "KIND:org"), "EPMToVCard missing KIND:org:\n"+vc)
	check(strings.Contains(vc, "URL:https://www.example.com"), "EPMToVCard missing URL website:\n"+vc)
	check(strings.Contains(vc, "ORG:Example Orbital Systems\\, Inc."), "EPMToVCard missing ORG:\n"+vc)

	qrVC, err := vcard.CompactQRVCard(v13Bytes)
	must(err, "CompactQRVCard org")
	check(strings.Contains(qrVC, "KIND:org"), "CompactQRVCard missing KIND:org:\n"+qrVC)

	rtBytes, err := vcard.VCardToEPM(vc)
	must(err, "VCardToEPM org")
	rtRec := EPM.GetSizePrefixedRootAsEPM(rtBytes, 0)
	check(rtRec.ENTITY_TYPE() == EPM.EntityTypeOrganization, fmt.Sprintf("VCardToEPM entity type = %v, want Organization", rtRec.ENTITY_TYPE()))
	check(string(rtRec.WEBSITE()) == "https://www.example.com", fmt.Sprintf("VCardToEPM website = %q", string(rtRec.WEBSITE())))
	check(string(rtRec.DN()) == "Example Orbital Systems", fmt.Sprintf("VCardToEPM DN = %q", string(rtRec.DN())))

	// 5. DirectoryRecordJSONFromEPM classifies Organization + refuses unknown enum.
	orgDirJSON, err := epm.DirectoryRecordJSONFromEPM(v13Bytes, "")
	must(err, "DirectoryRecordJSONFromEPM org")
	check(orgDirJSON["directory_kind"] == "organization", fmt.Sprintf("directory_kind=%v", orgDirJSON["directory_kind"]))
	check(orgDirJSON["entity_type"] == "organization", fmt.Sprintf("entity_type=%v", orgDirJSON["entity_type"]))
	check(orgDirJSON["peer_id"] == "example-orbital-systems", fmt.Sprintf("peer_id=%v", orgDirJSON["peer_id"]))
	check(orgDirJSON["organization_status"] == "ACQUIRED", fmt.Sprintf("org_status=%v", orgDirJSON["organization_status"]))
	_, unkDirErr := epm.DirectoryRecordJSONFromEPM(read("unknown-ENTITY_TYPE.epm"), "peer-unknown")
	check(unkDirErr != nil, "DirectoryRecordJSONFromEPM accepted unknown ENTITY_TYPE")

	v15DirJSON, err := epm.DirectoryRecordJSONFromEPM(read("v15.epm"), "")
	must(err, "DirectoryRecordJSONFromEPM 1.0.15 org")
	sizeMap, ok := v15DirJSON["organization_size"].(map[string]any)
	check(ok && sizeMap["tier"] == "MID" && sizeMap["basis"] == "EMPLOYEES" && sizeMap["basis_value"] == uint64(1250),
		fmt.Sprintf("organization_size=%v", v15DirJSON["organization_size"]))
	foundingMap, ok := v15DirJSON["founding"].(map[string]any)
	check(ok && foundingMap["year"] == uint16(2012) && foundingMap["stated_value"] == "2012-03-14",
		fmt.Sprintf("founding=%v", v15DirJSON["founding"]))
	_, unkTierErr := epm.DirectoryRecordJSONFromEPM(read("unknown-ORGANIZATION_SIZE.TIER.epm"), "")
	check(unkTierErr != nil, "DirectoryRecordJSONFromEPM accepted unknown ORGANIZATION_SIZE.TIER")
	_, unkBasisErr := epm.DirectoryRecordJSONFromEPM(read("unknown-ORGANIZATION_SIZE.BASIS.epm"), "")
	check(unkBasisErr != nil, "DirectoryRecordJSONFromEPM accepted unknown ORGANIZATION_SIZE.BASIS")

	// 6. Real FlatSQLStore + directory HTTP server for live sdn-js E2E checks.
	val, err := sds.NewValidator(nil)
	must(err, "NewValidator")
	store, err := storage.NewFlatSQLStore(filepath.Join(dir, "flatsql"), val)
	must(err, "NewFlatSQLStore")
	defer store.Close()

	svc := directory.NewService(store)
	// Also test importing an embedded-EPM vCard carrying the signed 1.0.13 org record.
	embeddedVCard := "BEGIN:VCARD\r\nVERSION:3.0\r\nFN:Example Orbital Systems\r\nKIND:org\r\nX-SDN-EPM-B64:" +
		base64.StdEncoding.EncodeToString(v13Bytes) + "\r\nEND:VCARD\r\n"
	impRes, err := svc.ImportRecord(directory.ImportRecordRequest{VCard: embeddedVCard, Source: "e2e-vcard"})
	must(err, "ImportRecord embedded signed 1.0.13 org vCard")
	check(len(impRes.Organizations) == 1 && len(impRes.Users) == 0 && len(impRes.Nodes) == 0,
		fmt.Sprintf("embedded org vCard misfiled: orgs=%d users=%d nodes=%d", len(impRes.Organizations), len(impRes.Users), len(impRes.Nodes)))

	mux := http.NewServeMux()
	mux.Handle("/api/directory/", directory.NewHTTPHandler(svc))
	mux.Handle("/api/v1/admin/directory/", directory.NewAdminHTTPHandler(svc))

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(err, "listen")
	fmt.Printf("READY http://%s\n", ln.Addr().String())
	_ = os.Stdout.Sync()
	if err := http.Serve(ln, mux); err != nil {
		os.Exit(0)
	}
}
`;

  const goSrc = path.join(work, 'main.go');
  const goBin = path.join(work, 'epm-1013-e2e');
  writeFileSync(goSrc, goHarness);

  const env = { ...process.env, WASMEDGE_DIR: resolvePatchedWasmedgeDir() };
  delete env.CGO_CFLAGS;
  delete env.CGO_LDFLAGS;
  delete env.WASMEDGE_LIB_DIR;
  delete env.LIBRARY_PATH;
  delete env.CPATH;

  execFileSync(path.join(root, 'scripts/go-with-wasmedge.sh'), ['build', '-o', goBin, goSrc], {
    cwd: serverDir,
    env,
    stdio: 'inherit',
    timeout: 180000,
  });

  serverProc = spawn(goBin, [work], { cwd: serverDir, env, stdio: ['ignore', 'pipe', 'pipe'] });
  let stderrBuf = '';
  serverProc.stderr.on('data', (d) => { stderrBuf += d.toString(); });
  const baseUrl = await new Promise((resolve, reject) => {
    let stdoutBuf = '';
    const timer = setTimeout(() => reject(new Error(`Go harness timed out. stderr:\n${stderrBuf}`)), 30000);
    serverProc.stdout.on('data', (chunk) => {
      stdoutBuf += chunk.toString();
      const m = stdoutBuf.match(/^READY (http:\/\/\S+)/m);
      if (m) {
        clearTimeout(timer);
        resolve(m[1]);
      }
    });
    serverProc.on('exit', (code) => {
      clearTimeout(timer);
      reject(new Error(`Go harness exited (${code}) before READY. stderr:\n${stderrBuf}`));
    });
  });

  // --- 3. Live HTTP E2E through sdn-js server directory adapter + remote backend ---
  const adapter = ui.createServerAdapter({ target: { baseUrl, label: 'e2e' } });

  // Import via HTTP POST: ENTITY_TYPE ordinal 2, KIND:org vCard, Node, and User.
  const impNum = await adapter.directory.importRecord({
    epm_json: {
      ENTITY_TYPE: 2,
      ORGANIZATION_ID: 'acme-propulsion',
      DN: 'Acme Propulsion',
      LEGAL_NAME: 'Acme Propulsion LLC',
      WEBSITE: 'https://acme.example.com',
    },
    source: 'e2e-ordinal',
  });
  assert.equal(impNum.imported, 1);
  assert.equal(impNum.organizations.length, 1);
  assert.equal(impNum.organizations[0].peer_id, 'acme-propulsion');
  assert.equal(impNum.users.length, 0);
  assert.equal(impNum.nodes.length, 0);

  const impVcard = await adapter.directory.importRecord({
    vcard: 'BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Orbital Agency\r\nUID:orbital-agency\r\nKIND:org\r\nORG:Orbital Agency\r\nURL:https://agency.example.gov\r\nEND:VCARD\r\n',
    source: 'e2e-vcard-kind',
  });
  assert.equal(impVcard.organizations.length, 1);
  assert.equal(impVcard.organizations[0].peer_id, 'orbital-agency');

  await adapter.directory.importRecord({
    kind: 'node',
    epm_json: { peer_id: '12D3KooWNodeExample', dn: 'Relay Node One', entity_type: 'Node' },
  });
  await adapter.directory.importRecord({
    kind: 'user',
    epm_json: { peer_id: '12D3KooWUserExample', dn: 'Alice Operator', entity_type: 'User' },
  });

  // Search via sdn-js ServerDirectoryAdapter (hits /api/directory/{nodes,users,organizations}).
  const snapAll = await adapter.directory.search('');
  assert.equal(snapAll.organizations.length, 3, 'all 3 organizations indexed under organizations');
  assert.equal(snapAll.nodes.length, 1, '1 node indexed under nodes');
  assert.equal(snapAll.users.length, 1, '1 user indexed under users');

  const snapOrbital = await adapter.directory.search('Example Orbital');
  assert.equal(snapOrbital.organizations.length, 1);
  assert.equal(snapOrbital.organizations[0].peer_id, 'example-orbital-systems');
  assert.equal(snapOrbital.users.length, 0, 'organization must NOT be misfiled under users');
  assert.equal(snapOrbital.nodes.length, 0, 'organization must NOT be misfiled under nodes');

  // Search via sdn-js createRemoteSdnBackend().searchDirectory().
  const remoteBackend = ui.createRemoteSdnBackend({ serverUrl: baseUrl });
  const remoteDir = await remoteBackend.searchDirectory('Acme Propulsion');
  assert.equal(remoteDir.ok, true);
  assert.equal(remoteDir.data.length, 1);
  assert.equal(remoteDir.data[0].directoryKind, 'organization');
  assert.equal(remoteDir.data[0].peer_id, 'acme-propulsion');

  console.log('PASS epm-organization-1013+1015 E2E: Go preimage/verify matches SDS 1.0.12, 1.0.13, empty-Rule-10 & 1.0.15 Rule 10 vectors and hd-wallet-wasm 2.6.1; 22 field tampers & 6 unknown enum ordinals rejected; vCard KIND:org + WEBSITE round-trip; live FlatSQL /api/directory/organizations + sdn-js decodeEpmFlatBuffer & adapters classify Organization + Rule 10 end-to-end');
} finally {
  if (serverProc && !serverProc.killed) {
    serverProc.kill('SIGTERM');
  }
  rmSync(work, { recursive: true, force: true });
}
