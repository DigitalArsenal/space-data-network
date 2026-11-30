// ETSI EN 302 307-1 V1.4.1 (2014-11), clause 6 "Error performance", Table 13: "Es/No performance at Quasi Error Free PER = 10-7
// (AWGN channel)". Every DVB-S2 mode with its spectral efficiency and its ideal Es/N0 (dB) for FECFRAME length 64 800 (normal
// frames), as the standard prints them (decimal commas read as points). The standard says how the figures were obtained: "Ideal
// Es/No (dB) is the figure achieved by computer simulation, 50 LDPC fixed point decoding iterations, perfect carrier and
// synchronization recovery, no phase noise, AWGN channel", and "Spectral efficiencies (per unit symbol rate) are computed for normal
// FECFRAME length and no pilots". PER counts 188-byte transport stream packets after forward error correction. Table 13's NOTE:
// Eb/N0 = Es/N0 - 10 log10(eta_tot); the engine applies it, so this table carries only what the standard prints.
//
// build-record.mjs --standard <the PDF> re-reads Table 13 from the document and refuses to build when any row differs from these.

export const STANDARD = Object.freeze({
  document: "ETSI EN 302 307-1",
  edition: "V1.4.1 (2014-11)",
  title:
    "Digital Video Broadcasting (DVB); Second generation framing structure, channel coding and modulation systems for Broadcasting, Interactive Services, News Gathering and other broadband satellite applications; Part 1: DVB-S2",
  clause: "6 Error performance",
  table: "Table 13: Es/No performance at Quasi Error Free PER = 10-7 (AWGN channel)",
  page: 36,
  url: "https://www.etsi.org/deliver/etsi_en/302300_302399/30230701/01.04.01_60/en_30230701v010401p.pdf",
  // The PDF as fetched from that address (HTTP 200, 499,949 bytes). The newest edition: the directory
  // https://www.etsi.org/deliver/etsi_en/302300_302399/30230701/ holds 01.04.01_20 (the vote draft) and 01.04.01_60 (published).
  pdfSha256: "19077f80420eb17519fcf6f83e2847d7a877940b134c5306814b8c6f60d8475d",
  pdfBytes: 499949,
  retrievedAt: "2026-11-29T23:57:11Z",
  copyright:
    "(c) European Telecommunications Standards Institute 2014, (c) European Broadcasting Union 2014, all rights reserved; ETSI's notice: no part of the document may be reproduced without ETSI's written permission. This record carries the 28 performance values of Table 13 with their citation; the document is free to download from etsi.org.",
  qefPacketErrorRate: 1e-7,
  frame: "normal FECFRAME, 64 800 bits, no pilots",
  coding: "DVB-S2 LDPC + BCH",
});

// [mode modulation, code rate, spectral efficiency (bit/s/Hz per unit symbol rate), ideal Es/N0 (dB)], in the table's order.
export const TABLE_13 = Object.freeze([
  ["QPSK", "1/4", 0.490243, -2.35],
  ["QPSK", "1/3", 0.656448, -1.24],
  ["QPSK", "2/5", 0.789412, -0.3],
  ["QPSK", "1/2", 0.988858, 1.0],
  ["QPSK", "3/5", 1.188304, 2.23],
  ["QPSK", "2/3", 1.322253, 3.1],
  ["QPSK", "3/4", 1.487473, 4.03],
  ["QPSK", "4/5", 1.587196, 4.68],
  ["QPSK", "5/6", 1.654663, 5.18],
  ["QPSK", "8/9", 1.766451, 6.2],
  ["QPSK", "9/10", 1.788612, 6.42],
  ["8PSK", "3/5", 1.779991, 5.5],
  ["8PSK", "2/3", 1.980636, 6.62],
  ["8PSK", "3/4", 2.228124, 7.91],
  ["8PSK", "5/6", 2.478562, 9.35],
  ["8PSK", "8/9", 2.646012, 10.69],
  ["8PSK", "9/10", 2.679207, 10.98],
  ["16APSK", "2/3", 2.637201, 8.97],
  ["16APSK", "3/4", 2.966728, 10.21],
  ["16APSK", "4/5", 3.165623, 11.03],
  ["16APSK", "5/6", 3.300184, 11.61],
  ["16APSK", "8/9", 3.523143, 12.89],
  ["16APSK", "9/10", 3.567342, 13.13],
  ["32APSK", "3/4", 3.703295, 12.73],
  ["32APSK", "4/5", 3.951571, 13.64],
  ["32APSK", "5/6", 4.11954, 14.28],
  ["32APSK", "8/9", 4.397854, 15.69],
  ["32APSK", "9/10", 4.453027, 16.05],
].map(Object.freeze));

// Bits a constellation symbol carries (the standard's clause 5.4: QPSK, 8PSK, 16APSK, 32APSK constellations).
export const BITS_PER_SYMBOL = Object.freeze({ QPSK: 2, "8PSK": 3, "16APSK": 4, "32APSK": 5 });
