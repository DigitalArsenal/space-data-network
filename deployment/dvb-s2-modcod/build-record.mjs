// Build the DVB-S2 MODCOD table as one SDS $RFL record: ETSI EN 302 307-1 Table 13 (table-13.mjs), one link whose MODCOD_SET holds
// the 28 modes, the source, edition and table in the record's PROVENANCE and NAME. The engine reads it as data
// (OrbPro Cesium.CommsPlugin.modcodThreshold({ rfl, linkId, modulation, codeRate, targetBlockErrorRate, symbolRate, bandwidth })).
//
//   SDS_PIN=<spacedatastandards.org at its release (lib/js and node_modules/flatbuffers)> \
//     node build-record.mjs <out-dir> --standard <en_30230701v010401p.pdf>
//
// --standard is the PDF fetched from STANDARD.url: its sha256 must be the one table-13.mjs names, and Table 13 as `pdftotext -layout`
// reads it must equal table-13.mjs row by row (mode, spectral efficiency, Es/N0); any difference stops the build, the standard wins.
// Writes <out-dir>/rfl.sdn ([u32 little-endian length][bare FlatBuffer], the body the node's POST /api/v1/data/publish/batch/RFL.fbs
// takes), provenance.json beside it, and lanes.tsv for the host step. The record is the same bytes on every build (no clock is read):
// the provenance.json committed beside this script is the published record's, and a build that does not reproduce it stops.
import { createHash } from "node:crypto";
import { spawnSync } from "node:child_process";
import { existsSync, mkdirSync, readFileSync, writeFileSync } from "node:fs";
import { createRequire } from "node:module";
import path from "node:path";
import { pathToFileURL } from "node:url";
import { BITS_PER_SYMBOL, STANDARD, TABLE_13 } from "./table-13.mjs";

export const LANE = Object.freeze({
  schema: "RFL.fbs",
  providerId: "sdn-rf-standards",
  sourceName: "dvb-s2-modcod",
  batchId: "dvb-s2-modcod-1",
  file: "rfl.sdn",
});
export const RFL_ID = "etsi-en-302-307-1-v1.4.1-table-13";
export const LINK_ID = "dvb-s2-normal-fecframe";

const PIN = process.env.SDS_PIN;
if (!PIN) throw new Error("Set SDS_PIN to the spacedatastandards.org package at its release (it holds lib/js and resolves flatbuffers).");
const req = createRequire(path.join(PIN, "package.json"));
const fb = await import(pathToFileURL(req.resolve("flatbuffers")).href);
const lib = async (p) => import(pathToFileURL(path.join(PIN, "lib/js", p)).href);
const { RFL, RFLT } = await lib("RFL/RFL.js");
const { RFLLinkT } = await lib("RFL/RFLLink.js");
const { RFLEndpointT } = await lib("RFL/RFLEndpoint.js");
const { RFLModCodT } = await lib("RFL/RFLModCod.js");
const { RFLProvenanceT } = await lib("RFL/RFLProvenance.js");
const { rflMethod } = await lib("RFL/rflMethod.js");
export const SDS_VERSION = JSON.parse(readFileSync(path.join(PIN, "package.json"), "utf8")).version;

const citation = `${STANDARD.document} ${STANDARD.edition}, ${STANDARD.title}, clause ${STANDARD.clause}, ${STANDARD.table}`;
const rate = (fraction) => {
  const [n, d] = fraction.split("/").map(Number);
  return n / d;
};

/** The $RFL record (object API) for Table 13. */
export function tableRecord() {
  const link = Object.assign(new RFLLinkT(LINK_ID), {
    LINK_NAME: `DVB-S2 modes, ${STANDARD.frame}, ideal Es/N0 at quasi error free PER ${STANDARD.qefPacketErrorRate} on AWGN`,
    TRANSMIT_ENDPOINT: Object.assign(new RFLEndpointT("dvb-s2-modulator"), { NAME: "DVB-S2 modulator (any)" }),
    RECEIVE_ENDPOINT: Object.assign(new RFLEndpointT("dvb-s2-demodulator"), { NAME: "DVB-S2 demodulator (ideal, per the table's conditions)" }),
    CODING: `${STANDARD.coding}, ${STANDARD.frame}`,
    SERVICE: "DVB-S2",
    MODCOD_SET: TABLE_13.map(([modulation, fraction, eta, esN0]) =>
      Object.assign(new RFLModCodT(`${modulation} ${fraction}`), {
        NAME: `DVB-S2 ${modulation} ${fraction}`,
        MODULATION: modulation,
        CODING: `${STANDARD.coding}, ${STANDARD.frame}`,
        CODE_RATE: rate(fraction),
        BITS_PER_SYMBOL: BITS_PER_SYMBOL[modulation],
        SPECTRAL_EFFICIENCY_BPS_HZ: eta,
        REQUIRED_ES_N0_DB: esN0,
        TARGET_BLOCK_ERROR_RATE: STANDARD.qefPacketErrorRate,
      }),
    ),
  });
  return Object.assign(new RFLT(RFL_ID), {
    NAME: `DVB-S2 MODCOD table: ${STANDARD.document} ${STANDARD.edition}, clause ${STANDARD.clause}, ${STANDARD.table.split(":")[0]}`,
    LINKS: [link],
    PROVENANCE: Object.assign(new RFLProvenanceT(), {
      // The standard: "Ideal Es/No (dB) is the figure achieved by computer simulation".
      METHOD: rflMethod.MODELED,
      SOURCE: `${STANDARD.document} ${STANDARD.edition}, clause ${STANDARD.clause}, ${STANDARD.table} (page ${STANDARD.page})`,
      SOURCE_QUERY: STANDARD.url,
      RETRIEVED_AT: BigInt(Date.parse(STANDARD.retrievedAt)),
      LICENSE: STANDARD.copyright,
      CITATION: citation,
    }),
  });
}

export function recordBytes() {
  const builder = new fb.Builder(4096);
  RFL.finishRFLBuffer(builder, tableRecord().pack(builder));
  return builder.asUint8Array();
}

/** [u32 little-endian length][bare record] per record: the node's batch body. */
export function frame(records) {
  const total = records.reduce((n, bytes) => n + 4 + bytes.length, 0);
  const out = new Uint8Array(total);
  const view = new DataView(out.buffer);
  let at = 0;
  for (const bytes of records) {
    view.setUint32(at, bytes.length, true);
    out.set(bytes, at + 4);
    at += 4 + bytes.length;
  }
  return out;
}

const sha256 = (bytes) => createHash("sha256").update(bytes).digest("hex");

/** Table 13 as the PDF prints it, read with `pdftotext -layout`: [[mode, eta, esN0], ...] in the document's order. */
export function tableFromStandard(pdf) {
  const bytes = readFileSync(pdf);
  if (sha256(bytes) !== STANDARD.pdfSha256) throw new Error(`${pdf} is not the document table-13.mjs names (sha256 ${sha256(bytes)}, want ${STANDARD.pdfSha256})`);
  const run = spawnSync("pdftotext", ["-layout", pdf, "-"], { encoding: "utf8", maxBuffer: 64 << 20 });
  if (run.status !== 0) throw new Error(`pdftotext could not read ${pdf}: ${run.error?.message ?? run.stderr}`);
  const text = run.stdout;
  const start = text.indexOf("Table 13: Es/No performance at Quasi Error Free PER");
  const end = text.indexOf("NOTE:", start);
  if (start < 0 || end < 0) throw new Error("Table 13 was not found in the document's text");
  const rows = [];
  for (const line of text.slice(start, end).split("\n")) {
    const m = /^\s*(QPSK|8PSK|16APSK|32APSK) (\d+\/\d+)\s+(-?\d+,\d+)\s+(-?\d+,\d+)\s*$/u.exec(line);
    if (m) rows.push([`${m[1]} ${m[2]}`, Number(m[3].replace(",", ".")), Number(m[4].replace(",", "."))]);
  }
  return rows;
}

/** Row-by-row differences between table-13.mjs and the standard's table; [] when they agree. */
export function differences(standardRows) {
  const ours = TABLE_13.map(([modulation, fraction, eta, esN0]) => [`${modulation} ${fraction}`, eta, esN0]);
  const out = [];
  if (standardRows.length !== ours.length) out.push(`row count: standard ${standardRows.length}, table-13.mjs ${ours.length}`);
  for (let i = 0; i < Math.max(standardRows.length, ours.length); i += 1) {
    const [s, o] = [standardRows[i], ours[i]];
    if (!s || !o || s[0] !== o[0] || s[1] !== o[1] || s[2] !== o[2]) out.push(`row ${i + 1}: standard ${JSON.stringify(s)}, table-13.mjs ${JSON.stringify(o)}`);
  }
  return out;
}

if (process.argv[1] && path.resolve(process.argv[1]) === path.resolve(new URL(import.meta.url).pathname)) {
  const dir = process.argv[2];
  const at = process.argv.indexOf("--standard");
  const pdf = at > 0 ? process.argv[at + 1] : undefined;
  if (!dir || !pdf) throw new Error("Usage: SDS_PIN=<sds> build-record.mjs <out-dir> --standard <the ETSI EN 302 307-1 V1.4.1 PDF>");
  const standardRows = tableFromStandard(pdf);
  const diff = differences(standardRows);
  if (diff.length) throw new Error(`table-13.mjs differs from the standard (the standard wins; fix table-13.mjs):\n${diff.join("\n")}`);
  console.log(`Table 13 read from the standard: ${standardRows.length} rows, equal to table-13.mjs row by row`);
  const record = recordBytes();
  const body = frame([record]);
  const built = { rflSdnSha256: sha256(body), rflSdnBytes: body.length };
  const provenance = {
    record: LANE.file,
    schema: LANE.schema,
    rflId: RFL_ID,
    linkId: LINK_ID,
    rowCount: TABLE_13.length,
    sha256: built.rflSdnSha256,
    bytes: built.rflSdnBytes,
    recordSha256: sha256(record),
    recordBytes: record.length,
    sds: `spacedatastandards.org ${SDS_VERSION}`,
    source: {
      document: STANDARD.document,
      edition: STANDARD.edition,
      clause: STANDARD.clause,
      table: STANDARD.table,
      page: STANDARD.page,
      url: STANDARD.url,
      retrievedAt: STANDARD.retrievedAt,
      pdfSha256: STANDARD.pdfSha256,
      pdfBytes: STANDARD.pdfBytes,
      copyright: STANDARD.copyright,
    },
    comparedWithStandard: `${standardRows.length} rows equal (mode, spectral efficiency, Es/N0), read from the PDF with pdftotext -layout`,
    lane: LANE,
  };
  const provenanceText = `${JSON.stringify(provenance, null, 2)}\n`;
  const committed = path.join(path.dirname(new URL(import.meta.url).pathname), "provenance.json");
  if (existsSync(committed) && readFileSync(committed, "utf8") !== provenanceText) {
    throw new Error(`the build does not reproduce ${committed} (built ${JSON.stringify(built)}); the committed file is the published record's`);
  }
  mkdirSync(dir, { recursive: true });
  writeFileSync(path.join(dir, LANE.file), body);
  writeFileSync(path.join(dir, "provenance.json"), provenanceText);
  // schema, provider, source, records in the batch, source address, batch id
  writeFileSync(path.join(dir, "lanes.tsv"), `${[LANE.schema, LANE.providerId, LANE.sourceName, 1, STANDARD.url, LANE.batchId].join("\t")}\n`);
  console.log(`${LANE.file}: 1 $RFL record, ${TABLE_13.length} MODCOD rows, ${built.rflSdnBytes} bytes, sha256 ${built.rflSdnSha256}`);
}
