// The LeoLabs network, in the same row shape as every other network (networks.mjs). The values are roster.mjs' (the page's, the AMOS
// paper's and the FCC license's); this file only gives each row its network, operator, kind, status and its own citation.
import { LEOLABS_URL, PAGE_EPOCH, PAGE_URL, PAPER, PAPER_URL, RADARS, SITES, VIDEO } from "./roster.mjs";
import { SHAPE_EPOCH, SHAPE_SOURCE, outlineOf } from "./leolabs-shapes.mjs";

const CREDIT = `LeoLabs, ${LEOLABS_URL}`;
const PAGE_CITE = { url: PAGE_URL, text: `LeoLabs public visualization, data epoch ${PAGE_EPOCH}` };
const mhz = (value) => `${value} MHz`;
const km = (meters) => `${Math.round(meters / 1000).toLocaleString("en-US")} km`;

/**
 * A radar's field of view: LeoLabs' own outline (leolabs-shapes.mjs), with the citation of the data file it was read from.
 * The range: where LeoLabs publishes a slant range (Scout), that range (the outline's directions cut at it; nothing nearer than
 * its minimum is detected), stated by LeoLabs; else the longest distance to the outline's edge, which this publisher computes
 * from the data file (method DERIVED): LeoLabs publishes no range limit for those radars.
 */
function shapeOf(radar) {
  const outline = outlineOf(radar.id);
  if (outline.azDeg !== radar.az || outline.elDeg !== radar.el) throw new Error(`${radar.id}: the data file's boresight ${outline.azDeg}/${outline.elDeg} is not the roster's ${radar.az}/${radar.el}`);
  const stated = radar.rangeKm;
  const rangeWords = stated
    ? `MIN_RANGE_M and MAX_RANGE_M are LeoLabs' published slant range, ${stated.min} to ${stated.max} km (${stated.cite.text}, ${stated.cite.url}); the outline's edge is ${km(outline.maxRangeM)} away.`
    : `MAX_RANGE_M is the longest distance from the radar to the outline (its edge at 2000 km altitude); LeoLabs publishes no range limit for this radar.`;
  return {
    ...outline,
    outlineEdgeM: outline.maxRangeM,
    ...(stated ? { minRangeM: stated.min * 1000, maxRangeM: stated.max * 1000 } : {}),
    cite: {
      method: stated ? "OPERATOR_STATED" : "DERIVED",
      url: SHAPE_SOURCE.url,
      text: `LeoLabs public visualization data file, epoch ${SHAPE_EPOCH}`,
      source: "LeoLabs public visualization (https://platform.leolabs.space/visualizations/leo), its data file static.json.gz",
      recordId: `instruments/${radar.id}/fov`,
      retrievedAt: SHAPE_SOURCE.retrievedAt,
      version: `data epoch ${SHAPE_EPOCH}, sha256 ${SHAPE_SOURCE.sha256}`,
      notes:
        `The outline's ${outline.count} points, in LeoLabs' order, each as the vector from the radar to the point in the sensor's axes (meters). ` +
        "The data file gives them in an Earth-fixed frame on a sphere of 6378.16 km on which the radar's latitude and longitude are used, so its local up is the geodetic one; " +
        `each point is 2000 km above that sphere. ${rangeWords}`,
    },
  };
}

export const LEOLABS_NETWORK = {
  slug: "leolabs", name: "LeoLabs", operator: "LeoLabs, Inc.", kind: "commercial space surveillance radar network",
  status: "operating", credit: CREDIT, retrievedAt: PAGE_EPOCH, version: `data epoch ${PAGE_EPOCH}`,
  terms: {
    class: "CiteOnly",
    text:
      "No license is granted by LeoLabs. LeoLabs lets its visualization be used with credit and a link to https://leolabs.space " +
      "for non-commercial educational, academic or research uses and for news, and reserves all rights " +
      "(https://platform.leolabs.space/visualizations_terms_for_sharing). Facts (name, position, pointing, power, frequency) " +
      "are published here with that credit, on the Space Data Network owner's decision of 2026-11-18, and each radar's coverage outline " +
      "from the visualization's data file with LeoLabs' permission as the owner states it (2026-11-20), open and free; LeoLabs can have them removed.",
  },
  sites: SITES.map((site) => {
    const first = RADARS.find((r) => r.id === site.radarIds[0]);
    return {
      slug: site.slug, name: site.name, abbr: site.abbreviation, type: site.siteType, kind: "space surveillance radar", country: site.country,
      lat: site.lat, lon: site.lon, alt: site.alt, precision: "as the page shows it", where: site.where, cite: PAGE_CITE, recordId: first.id,
      parties: site.parties.map((p) => ({ role: p.role, name: p.name, cite: p.cite.match(/https?:\/\/\S+/)?.[0] ?? PAGE_URL })),
      status: "OPERATING", note: `Height in metres. ${site.note}`,
    };
  }),
  sensors: RADARS.map((radar) => {
    const limits = radar.bandLowMHz !== undefined;
    const shape = shapeOf(radar);
    const peers = RADARS.filter((other) => other.site === radar.site && other.id !== radar.id);
    const kindWords =
      radar.kind === "planar"
        ? "The page marks it as a two-dimensional (planar) radar."
        : radar.kind === "cone"
          ? "LeoLabs' outline of this radar is a cone around its boresight (about 44 degrees each way), not a fan."
          : `${PAPER} (${PAPER_URL}) describes the fan radars as one-dimensional fields of view, UHF one fan and S-band two fans per site.`;
    return {
      // Every LeoLabs instrument is a radar (the page and the radars page): RADAR_PULSE, the standard's general radar kind,
      // as LeoLabs does not say which phased-array feed it uses (stack #1292: they were UNSPECIFIED, which read as an optical sensor).
      id: radar.id, site: radar.site, name: radar.name, type: "RADAR_PULSE", emission: "ACTIVE",
      band: {
        name: limits
          ? `${radar.band} band ${radar.bandLowMHz} to ${radar.bandHighMHz} MHz (${radar.bandCite.text}); the page's transmit frequency is ${mhz(radar.freqMHz)}`
          : `${radar.band} band; the page's single transmit frequency is ${mhz(radar.freqMHz)}; band limits not published`,
        // No published limits: the band is the page's one transmit frequency (low and high the same), never an empty 0 Hz band.
        designation: radar.band, lowMHz: limits ? radar.bandLowMHz : radar.freqMHz, highMHz: limits ? radar.bandHighMHz : radar.freqMHz, single: !limits,
        cite: limits
          ? { url: radar.bandCite.url, text: radar.bandCite.text, source: radar.bandCite.source, recordId: radar.bandCite.recordId, license: radar.bandCite.license, notes: radar.bandCite.notes }
          : { url: PAGE_URL, text: PAGE_CITE.text, recordId: `instruments/${radar.id}/transmitFrequency`, notes: `The page's transmitFrequency, ${mhz(radar.freqMHz)}, its one frequency for this radar; LeoLabs publishes no band limits.` },
      },
      powerW: radar.powerW, az: radar.az, el: radar.el, cite: PAGE_CITE, shape,
      note:
        `Transmit frequency ${mhz(radar.freqMHz)} and transmit power ${radar.powerW} W are the page's single values (the power is taken as the peak transmit power). ` +
        `${limits ? `Band limits ${radar.bandLowMHz} to ${radar.bandHighMHz} MHz are from ${radar.bandCite.text}. ` : `Band limits are not published: the band is the transmit frequency, ${mhz(radar.freqMHz)}. `}` +
        `Boresight azimuth ${radar.az}, elevation ${radar.el} degrees (local east-north-up). ` +
        "Radar type: a phased-array radar per LeoLabs; the page does not say which feed, so the type is RADAR_PULSE, the standard's general radar kind. " +
        `Field of view: LeoLabs' outline of this radar's coverage, ${shape.count} points from the page's data file, the directions from the radar to where its coverage reaches 2000 km altitude ` +
        `(elevations ${shape.minElevationDeg.toFixed(1)} to ${shape.maxElevationDeg.toFixed(1)} degrees). ` +
        (radar.rangeKm
          ? `Range: LeoLabs states ${radar.rangeKm.min} to ${radar.rangeKm.max} km slant range (${radar.rangeKm.cite.url}), so the shape is LeoLabs' directions cut at ${radar.rangeKm.max} km and nothing nearer than ${radar.rangeKm.min} km is detected; the outline's edge is ${km(shape.outlineEdgeM)} away. `
          : `LeoLabs publishes no range limit for this radar. The standard has no altitude ceiling, so the range is the longest distance to that edge, ${km(shape.maxRangeM)}, at the lowest elevation: ` +
            "a shape cut at that range follows LeoLabs' directions exactly and reaches above 2000 km altitude away from the lowest edge. ") +
        `${kindWords} ` +
        `${peers.length ? `Paired radar at this site: ${peers.map((peer) => `leolabs:${peer.id}`).join(", ")}. ` : ""}` +
        `${radar.id === "rasr1" ? `${VIDEO.text}: ${VIDEO.url}. ` : ""}` +
        `${radar.id === "pfisr" ? "Operated by SRI International for the National Science Foundation; LeoLabs is a user. " : ""}`.trim(),
    };
  }),
  inorbit: [],
  leftOut: [
    ["Radar ids of the page's table with no position (hqsr, agsr, risr, dusr, rwsr, sksr, sasr, irsr, dgsr and others), the Saudi Arabia entries and the three DSR GEO entries", "no coordinates, no frequency, no field of view on the page: planned or placeholders"],
    ["Argentina (Tolhuin) radar", "the page gives \"Southern Argentina\" only; the coordinates are in an Argentine Ministry of Defense report, and its installation was suspended in 2023 (SSA-SITES, not part of this publication)"],
    ["LeoLabs FCC experimental test stations at Colorado Springs (mobile, WP2XKD), Menlo Park (laboratory, WP2XJJ, WJ2XLT, WN2XAM) and the Magdalena NM and Graham Pass Road CA points of WO2XXL", "licensed test places, not sensor sites; the licenses name no radar there"],
    ["Seeker-ROK (South Korea)", "listed in the page's script but not in the data it loads"],
  ],
};
