// SDN Incentives reel for digitalarsenal.github.io/sdn-incentives, in plain
// words. 32 seconds: paying the nodes that do the work, one wallet with a fee
// pool on each of four chains, a launchpad whose fees go to active nodes and
// not to holders, and two buckets that pay real fleets and refuse fake nodes.
// Every percentage is the page's own example.

import {
  W, H, AMBER, CYAN, RED, INK, MUTED, SANS, MONO, TAN,
  clamp, lerp, seg, easeOutExpo, easeInOutCubic, easeInCubic, easeOutCubic, easeOutBack, rng,
  add, mul, dot, norm, project, limbCamera, createStudio,
} from "../kit.js";

export const meta = {
  name: "sdn-incentives-reel",
  media: "docs/media/showreel",
  poster: 120,
  seconds: [28, 36],
  audio: { track: "ferro-et-terra", start: 148 },
};

const DURATION = 32;
const FPS = 30;
const T_CHAINS = 6.5; // one wallet, four fee pools
const T_PAD = 13; // the launchpad and its fee split
const T_BUCKETS = 19.5; // two buckets: real fleets, fake nodes
const T_END = 26.5;

const LON = -40; // open ocean under the type
const LAT = 10;
const GRAY = "rgba(245,245,247,0.5)";
const FAINT = "rgba(245,245,247,0.3)";

// The proposal's example percentages; the drawing and the facts both read these.
const RFC = "digitalarsenal.github.io/sdn-incentives";
const FEE = [
  { name: "ACTIVE NODES", pct: 0.5, color: AMBER },
  { name: "CREATOR", pct: 0.35, color: CYAN },
  { name: "LOCKED", pct: 0.15, color: GRAY },
];
const HOLDERS_PCT = 0;
const BUCKETS = [
  { name: "ACTIVE HOSTING", sub: ["DUST ENTRY + AGE", "+ DIVERSITY"], pct: 60, color: AMBER, cx: 1355 },
  { name: "SECURITY BOND", sub: ["4 CHAINS", "SELF-CUSTODIED"], pct: 40, color: CYAN, cx: 1670 },
];
const FACTS = {
  swapFeeSplitPct: { source: `${RFC} section 2, example split`, value: FEE.map((f) => f.pct) },
  passiveHoldersPct: { source: `${RFC} section 2, example split`, value: HOLDERS_PCT },
  bucketSplitPct: { source: `${RFC} section 5, Choice 1`, value: BUCKETS.map((b) => b.pct) },
};

const CHAINS = [
  { name: "BITCOIN", path: "m/44'/0'", x: 1085, bond: 0.74 },
  { name: "ETHEREUM", path: "m/44'/60'", x: 1295, bond: 0.58 },
  { name: "SOLANA", path: "m/44'/501'", x: 1505, bond: 0.66 },
  { name: "SUI", path: "m/44'/784'", x: 1715, bond: 0.48 },
];

// Mesh nodes by where they stand on screen at MESH_REF, and how far in front
// of (-) or behind (+) the limb's tangent plane, in Earth radii.
const MESH_REF = 3.2;
const MESH = [
  [240, 430, 0.05], [390, 250, -0.08], [530, 480, 0.1], [650, 190, 0.06], [760, 370, -0.05], [885, 540, 0.08], [930, 210, -0.1],
  [1050, 400, 0.04], [1130, 590, -0.06], [1200, 270, 0.09], [1300, 470, -0.08], [1400, 620, 0.1], [1450, 330, 0.03], [1560, 500, -0.05],
  [1640, 300, 0.1], [1690, 640, 0.02], [1770, 440, -0.08],
];
const MESH_SOURCE = 7;

export async function createReel(base = "") {
  const studio = await createStudio({ base, hudTitle: "SDN INCENTIVES", hudUrl: "DIGITALARSENAL.GITHUB.IO/SDN-INCENTIVES" });
  const { glc, sx, font, maskText, decodeText, dotGlow, scrim, pill, panel, badge, padlock, keyIcon, bezierPts, pointOn, strokeOn, renderEarth, eyebrow, lockup, block, beginSubframe, bloom, hud } = studio;

  // ------------------------------------------------------------ small parts
  function label(text, x, y, px, color, alpha, { align = "center", weight = 600, tracking = 2.5, family = SANS } = {}) {
    if (alpha <= 0) return;
    sx.save();
    sx.globalAlpha = alpha;
    sx.font = font(weight, px, family);
    sx.letterSpacing = `${tracking}px`;
    sx.textAlign = align;
    sx.fillStyle = color;
    // tracking trails the last letter: half of it re-centers the line
    sx.fillText(text, align === "center" ? x + tracking / 2 : x, y);
    sx.restore();
  }
  function dot2(x, y, r, color, alpha, glowR = 0) {
    if (alpha <= 0 || r <= 0) return;
    sx.save();
    sx.globalAlpha = alpha;
    sx.fillStyle = color;
    sx.beginPath();
    sx.arc(x, y, r, 0, Math.PI * 2);
    sx.fill();
    sx.restore();
    if (glowR) dotGlow(x, y, glowR, color, 0.3 * alpha);
  }
  // A network node: a dark disc with a ring, and a core once it is lit.
  function node(x, y, r, color, alpha, lit = 0, dash = null) {
    if (alpha <= 0 || r <= 0) return;
    sx.save();
    sx.globalAlpha = alpha;
    sx.beginPath();
    sx.arc(x, y, r, 0, Math.PI * 2);
    sx.fillStyle = "rgba(6,6,8,0.88)";
    sx.fill();
    sx.strokeStyle = color;
    sx.lineWidth = 2.2;
    if (dash) sx.setLineDash(dash);
    sx.stroke();
    sx.restore();
    dot2(x, y, r * 0.48 * lit, color, alpha, r * 0.95 * lit);
  }
  // An open-topped vessel holding liquid to level (0…1); taper narrows the base.
  function vessel(x, y, w, h, taper, level, color, alpha, t) {
    if (alpha <= 0) return;
    const c = Math.min(18, w * 0.16);
    const wall = () => {
      sx.beginPath();
      sx.moveTo(x, y);
      sx.lineTo(x + taper * (1 - c / h), y + h - c);
      sx.quadraticCurveTo(x + taper, y + h, x + taper + c, y + h);
      sx.lineTo(x + w - taper - c, y + h);
      sx.quadraticCurveTo(x + w - taper, y + h, x + w - taper * (1 - c / h), y + h - c);
      sx.lineTo(x + w, y);
    };
    sx.save();
    sx.globalAlpha = alpha;
    wall();
    sx.fillStyle = "rgba(8,8,10,0.72)";
    sx.fill();
    if (level > 0) {
      sx.save();
      wall();
      sx.clip();
      const top = y + h * (1 - level);
      sx.fillStyle = color;
      sx.globalAlpha = alpha * 0.92;
      sx.beginPath();
      sx.moveTo(x, y + h);
      for (let i = 0; i <= 24; i++) {
        const px = x + (w * i) / 24;
        sx.lineTo(px, top + Math.sin(i * 0.55 + t * 3.2) * Math.min(3, h * level * 0.2));
      }
      sx.lineTo(x + w, y + h);
      sx.fill();
      sx.restore();
    }
    wall();
    sx.strokeStyle = color;
    sx.lineWidth = 2.5;
    sx.lineCap = "round";
    sx.stroke();
    sx.restore();
  }
  // Small lights running along a path: n of them, one lap every period seconds.
  function stream(pts, t, t0, n, period, r, color, alpha) {
    if (t < t0 || alpha <= 0) return;
    for (let i = 0; i < n; i++) {
      const age = (t - t0) / period - i / n;
      if (age < 0) continue;
      const p = age % 1;
      const [x, y] = pointOn(pts, p);
      dot2(x, y, r, color, alpha * Math.min(1, p * 8, (1 - p) * 8), r * 2.2);
    }
  }

  // ---------------------------------------- the nodes that do the work: a mesh
  const meshCam = limbCamera(MESH_REF, LON, LAT);
  const mesh = MESH.map(([x, y, dz]) => {
    const vx = (x / W - 0.5) * 2 - meshCam.off[0];
    const vy = (0.5 - y / H) * 2 - meshCam.off[1];
    const rd = norm(add(add(meshCam.f, mul(meshCam.r, vx * TAN * (W / H))), mul(meshCam.u, vy * TAN)));
    return { x, y, p: add(meshCam.pos, mul(rd, -dot(meshCam.pos, rd) + dz)), lit: Infinity };
  });
  const gap = (a, b) => Math.hypot(mesh[a].x - mesh[b].x, mesh[a].y - mesh[b].y);
  const links = [];
  mesh.forEach((_, i) => {
    const near = mesh.map((_n, j) => j).filter((j) => j !== i).sort((a, b) => gap(i, a) - gap(i, b)).slice(0, 3);
    for (const j of near) if (!links.some(([a, b]) => (a === i && b === j) || (a === j && b === i))) links.push([i, j]);
  });
  // The signal leaves one node and lights the rest at a steady pace.
  const SIGNAL_T0 = 1.35;
  const SIGNAL_PX = 620;
  mesh[MESH_SOURCE].lit = SIGNAL_T0;
  for (let pass = 0; pass < mesh.length; pass++) {
    for (const [a, b] of links) {
      const d = gap(a, b) / SIGNAL_PX;
      mesh[a].lit = Math.min(mesh[a].lit, mesh[b].lit + d);
      mesh[b].lit = Math.min(mesh[b].lit, mesh[a].lit + d);
    }
  }

  function drawMesh(cam, t, alpha) {
    if (alpha <= 0) return;
    const at = mesh.map((n) => project(cam, n.p));
    links.forEach(([i, j], k) => {
      const [a, b] = mesh[i].lit <= mesh[j].lit ? [i, j] : [j, i];
      const pts = [[at[a].x, at[a].y], [at[b].x, at[b].y]];
      const t0 = 0.7 + (k % 9) * 0.06;
      strokeOn(pts, easeInOutCubic(seg(t, t0, t0 + 0.5)), "rgba(245,245,247,0.38)", 1.5, alpha);
      const t1 = mesh[a].lit;
      const run = gap(a, b) / SIGNAL_PX;
      strokeOn(pts, seg(t, t1, t1 + run), "rgba(245,165,36,0.75)", 2, alpha, 0.22 * alpha);
      stream(pts, t, t1, 1, 1.1 + (k % 5) * 0.17, 4.5, AMBER, alpha);
    });
    at.forEach((q, i) => {
      const k = easeOutBack(seg(t, 0.3 + i * 0.05, 0.65 + i * 0.05));
      const age = t - mesh[i].lit;
      const lit = clamp(age * 6);
      const r = (17 / q.z) * k;
      if (age > 0) {
        // a ring runs outward as the signal lands, and again on every beat
        const beat = (age % 1.6) / 1.6;
        sx.save();
        sx.globalAlpha = alpha * Math.pow(1 - beat, 2) * 0.7;
        sx.strokeStyle = AMBER;
        sx.lineWidth = 1.8;
        sx.beginPath();
        sx.arc(q.x, q.y, r * (1 + beat * 1.9), 0, Math.PI * 2);
        sx.stroke();
        sx.restore();
      }
      node(q.x, q.y, r, lit > 0.5 ? AMBER : INK, alpha * clamp(k * 2), lit);
    });
  }

  // ------------------------------------------------ one wallet, four fee pools
  const MEMBER = [866, 486];
  const WEB = [[742, 430], [772, 552], [690, 500]];
  const TUBE = { y: 392, w: 104, h: 166 };
  function drawChains(t, alpha) {
    if (alpha <= 0) return;
    const T = T_CHAINS;
    const key = [1400, 152];
    const kk = easeOutBack(seg(t, T + 0.15, T + 0.5));
    CHAINS.forEach((c, i) => {
      const t0 = T + 0.45 + i * 0.09;
      const pts = bezierPts([key[0], key[1] + 34], [key[0], 235], [c.x, 205], [c.x, 268], 32);
      strokeOn(pts, easeInOutCubic(seg(t, t0, t0 + 0.4)), "rgba(245,165,36,0.8)", 2.2, alpha, 0.25 * alpha);
      stream(pts, t, t0 + 0.6, 2, 1.5, 4.5, AMBER, alpha);
      const pk = easeOutBack(seg(t, t0 + 0.3, t0 + 0.65));
      if (pk <= 0) return;
      const pulse = 0.5 + 0.5 * Math.sin((t - T) * 3.4 - i * 0.9);
      sx.save();
      sx.translate(c.x, 297);
      sx.scale(pk, pk);
      sx.globalAlpha = alpha * clamp(pk * 2);
      sx.shadowColor = AMBER;
      sx.shadowBlur = 16 + 14 * pulse;
      pill(-95, -29, 190, 58, AMBER, "rgba(14,10,3,0.94)", 2.2);
      sx.shadowBlur = 0;
      label(c.name, 0, 8, 23, INK, alpha * clamp(pk * 2), { weight: 700, tracking: 2 });
      sx.restore();
      label(c.path, c.x, 360, 20, MUTED, alpha * seg(t, t0 + 0.6, t0 + 0.8), { weight: 500, tracking: 0, family: MONO });
    });
    keyIcon(key[0], key[1], 104 * kk, AMBER, alpha);
    dotGlow(key[0] - 18, key[1], 30 * kk, AMBER, 0.3 * alpha);

    // the way in: a member sends dust to the newcomer's address on each chain
    const T_DUST = T + 1.35;
    const T_BOND = T + 2.3;
    const wk = seg(t, T_DUST - 0.35, T_DUST);
    WEB.forEach((p, i) => {
      strokeOn([p, MEMBER], easeInOutCubic(wk), "rgba(245,245,247,0.5)", 1.6, alpha);
      if (i) strokeOn([WEB[i - 1], p], easeInOutCubic(wk), "rgba(245,245,247,0.3)", 1.4, alpha);
    });
    WEB.forEach((p, i) => node(p[0], p[1], 13 * easeOutBack(seg(wk, i * 0.15, 0.6 + i * 0.13)), INK, alpha, 1));
    node(MEMBER[0], MEMBER[1], 20 * easeOutBack(wk), AMBER, alpha, 1);
    maskText(sx, "WEB OF TRUST", 778, 350, 22, 700, AMBER, T_DUST - 0.2, T_PAD - 0.45, t, { tracking: 2.5, align: "center" });
    maskText(sx, "A MEMBER SENDS DUST", 778, 380, 19, 600, "rgba(245,245,247,0.8)", T_DUST - 0.1, T_PAD - 0.45, t, { tracking: 1.5, align: "center" });
    CHAINS.forEach((c, i) => {
      const t0 = T_DUST + i * 0.1;
      const pts = bezierPts([MEMBER[0] + 14, MEMBER[1] + 16], [930, 612], [c.x - 60, 612], [c.x, TUBE.y + TUBE.h + 4], 36);
      strokeOn(pts, easeInOutCubic(seg(t, t0, t0 + 0.5)), "rgba(245,165,36,0.45)", 1.5, alpha, 0, [4, 7]);
      const p = easeInOutCubic(seg(t, t0 + 0.05, t0 + 0.6));
      if (p > 0 && p < 1) dot2(...pointOn(pts, p), 6, AMBER, alpha, 14);
      // the wallet's own balance: dust first, then a bond the operator chooses
      const dust = 0.05 * easeOutExpo(seg(t, t0 + 0.55, t0 + 0.8));
      const bond = (c.bond - 0.05) * easeInOutCubic(seg(t, T_BOND + i * 0.1, T_BOND + 0.9 + i * 0.1));
      const vk = seg(t, T + 0.9 + i * 0.08, T + 1.2 + i * 0.08);
      vessel(c.x - TUBE.w / 2, TUBE.y, TUBE.w, TUBE.h, 0, dust + bond, AMBER, alpha * vk, t + i);
    });
    const nk = easeOutBack(seg(t, T_BOND + 0.35, T_BOND + 0.65));
    padlock(1210, 652, 42 * nk, 1, AMBER, alpha);
    maskText(sx, "BOND IN YOUR OWN WALLET · NO LOCKUP", 1246, 662, 23, 600, INK, T_BOND + 0.4, T_PAD - 0.45, t, { tracking: 2 });
  }

  // ------------------------------------------ the launchpad and its fee split
  const CURVE = { x0: 960, y0: 380, x1: 1400, y1: 172 };
  const curveAt = (u) => [lerp(CURVE.x0, CURVE.x1, u), lerp(CURVE.y0 - 14, CURVE.y1, Math.pow(u, 2.3))];
  const CURVE_PTS = Array.from({ length: 61 }, (_, i) => curveAt(i / 60));
  const POOL = { x: 1520, y: 166, w: 280, h: 214 };
  const BAR = { x: 960, y: 466, w: 840, h: 50 };
  function drawPad(t, alpha) {
    if (alpha <= 0) return;
    const T = T_PAD;
    const T_LOCK = T + 1.95;
    const k = easeInOutCubic(seg(t, T + 0.35, T + 1.5));
    const [hx, hy] = pointOn(CURVE_PTS, k);
    // axes, the curve, and the money raised under it
    strokeOn([[CURVE.x0, 160], [CURVE.x0, CURVE.y0], [CURVE.x1 + 20, CURVE.y0]], seg(t, T + 0.1, T + 0.5), GRAY, 1.8, alpha);
    if (k > 0) {
      sx.save();
      sx.globalAlpha = alpha;
      const g = sx.createLinearGradient(0, CURVE.y1, 0, CURVE.y0);
      g.addColorStop(0, "rgba(245,165,36,0.42)");
      g.addColorStop(1, "rgba(245,165,36,0.05)");
      sx.fillStyle = g;
      sx.beginPath();
      sx.moveTo(CURVE.x0, CURVE.y0);
      CURVE_PTS.slice(0, Math.floor(k * 60) + 1).forEach(([x, y]) => sx.lineTo(x, y));
      sx.lineTo(hx, hy);
      sx.lineTo(hx, CURVE.y0);
      sx.fill();
      sx.restore();
    }
    strokeOn(CURVE_PTS, k, AMBER, 4, alpha, 0.35 * alpha);
    if (k > 0) dot2(hx, hy, 9, AMBER, alpha, 20);
    maskText(sx, "BONDING CURVE", CURVE.x0 + 22, 178, 22, 600, INK, T + 0.3, T_BUCKETS - 0.45, t, { tracking: 2.5 });

    // the curve graduates into a pool, and the pool locks
    const grad = bezierPts([CURVE.x1, CURVE.y1], [1450, 118], [1590, 96], [POOL.x + POOL.w / 2, POOL.y + 26], 32);
    strokeOn(grad, easeInOutCubic(seg(t, T + 1.45, T + 1.8)), "rgba(245,165,36,0.7)", 2.2, alpha * (1 - seg(t, T_LOCK, T_LOCK + 0.2)), 0.2 * alpha);
    stream(grad, t, T + 1.5, 4, 0.5, 5, AMBER, alpha * (1 - seg(t, T_LOCK - 0.1, T_LOCK + 0.1)));
    const level = 0.62 * easeOutCubic(seg(t, T + 1.6, T + 2.4));
    vessel(POOL.x, POOL.y, POOL.w, POOL.h, 0, level, AMBER, alpha * seg(t, T + 0.9, T + 1.2), t);
    const lid = easeOutExpo(seg(t, T_LOCK, T_LOCK + 0.25));
    strokeOn([[POOL.x, POOL.y], [POOL.x + POOL.w, POOL.y]], lid, AMBER, 2.5, alpha, 0);
    const shut = easeOutBack(seg(t, T_LOCK + 0.1, T_LOCK + 0.4));
    const lx = POOL.x + POOL.w / 2;
    if (seg(t, T + 1.3, T + 1.6) > 0) {
      const a = alpha * seg(t, T + 1.3, T + 1.6);
      node(lx, POOL.y + 112, 62, AMBER, a);
      padlock(lx, POOL.y + 110, 84, 1 - clamp(shut), INK, a);
    }
    maskText(sx, "LOCKED POOL", lx, 142, 22, 600, INK, T_LOCK + 0.1, T_BUCKETS - 0.45, t, { tracking: 2.5, align: "center" });

    // each swap's fee, in the coin the trader paid with, divided on arrival
    let x = BAR.x;
    FEE.forEach((f, i) => {
      const w = BAR.w * f.pct;
      const mid = x + w / 2;
      const t0 = T + 2.3 + i * 0.12;
      const pts = bezierPts([lx, POOL.y + POOL.h + 2], [lx, 446], [mid, 396], [mid, BAR.y - 4], 36);
      strokeOn(pts, easeInOutCubic(seg(t, t0, t0 + 0.4)), f.color, 1.8, alpha * 0.6, 0);
      stream(pts, t, t0 + 0.1, 5 - i, 1.15, 5, f.color, alpha);
      const g = easeOutExpo(seg(t, t0 + 0.35, t0 + 0.8));
      if (g > 0) {
        sx.save();
        sx.globalAlpha = alpha;
        sx.fillStyle = f.color;
        sx.beginPath();
        sx.roundRect(x + 2, BAR.y, (w - 4) * g, BAR.h, i === 0 ? [12, 3, 3, 12] : i === FEE.length - 1 ? [3, 12, 12, 3] : 3);
        sx.fill();
        sx.restore();
      }
      const a = alpha * seg(t, t0 + 0.55, t0 + 0.75);
      label(`${f.pct.toFixed(2)}%`, x + 4, 560, 36, f.color === GRAY ? INK : f.color, a, { align: "left", weight: 700, tracking: -0.5 });
      label(f.name, x + 4, 590, 20, INK, a, { align: "left", tracking: 1.8 });
      x += w;
    });
    // holders: an empty outline, because nothing goes in it
    const hk = easeOutBack(seg(t, T + 3.0, T + 3.35));
    if (hk > 0) {
      sx.save();
      sx.translate(1590, 662);
      sx.scale(hk, hk);
      sx.globalAlpha = alpha * clamp(hk * 2);
      sx.setLineDash([7, 7]);
      pill(-210, -31, 420, 62, GRAY, "rgba(6,6,8,0.85)", 2);
      label(`${HOLDERS_PCT}%`, -166, 11, 32, INK, alpha * clamp(hk * 2), { align: "left", weight: 700, tracking: 0 });
      label("PASSIVE HOLDERS", -94, 9, 24, INK, alpha * clamp(hk * 2), { align: "left", tracking: 2.5 });
      sx.restore();
    }
  }

  // --------------------------------- two buckets: real fleets win, fakes fail
  const RING = { x: 540, y: 300, r: 138, n: 10 };
  const CAGE = { x: 150, y: 220, w: 158, h: 160 };
  const ROOT = { x: 785, y: 212, w: 345, h: 176 };
  const HEX = (() => {
    const R = rng(4527);
    return Array.from({ length: 4 }, () => Array.from({ length: 8 }, () => Math.floor(R() * 256).toString(16).padStart(2, "0")).join(" "));
  })();
  function drawBuckets(t, alpha) {
    if (alpha <= 0) return;
    const T = T_BUCKETS;
    const tOut = T_END - 0.4;
    // real nodes ask each other for pieces of published data, and check them
    const ringAt = (i) => {
      const a = -Math.PI / 2 + (i / RING.n) * Math.PI * 2 + (t - T) * 0.06;
      return [RING.x + Math.cos(a) * RING.r, RING.y + Math.sin(a) * RING.r];
    };
    const done = (i) => T + 0.75 + ((i * 7) % RING.n) * 0.1;
    sx.save();
    sx.globalAlpha = alpha * seg(t, T + 0.2, T + 0.6);
    sx.strokeStyle = FAINT;
    sx.lineWidth = 1.6;
    sx.beginPath();
    sx.arc(RING.x, RING.y, RING.r, 0, Math.PI * 2);
    sx.stroke();
    sx.restore();
    for (let i = 0; i < RING.n; i++) {
      const pts = [ringAt((i + 3) % RING.n), ringAt(i)];
      const t0 = done(i) - 0.35;
      strokeOn(pts, seg(t, t0, t0 + 0.35), "rgba(245,165,36,0.4)", 1.5, alpha);
      stream(pts, t, t0, 1, 1.0 + (i % 4) * 0.15, 4, AMBER, alpha);
    }
    // what they saw, folded into one 32-byte root
    const T_ROOT = T + 1.55;
    const leaves = [213, 271, 329, 387];
    leaves.forEach((y, i) => {
      const t0 = T_ROOT + i * 0.04;
      const a = Math.atan2(y - RING.y, 130);
      const from = [RING.x + Math.cos(a) * RING.r, RING.y + Math.sin(a) * RING.r];
      strokeOn([from, [728, y]], seg(t, t0, t0 + 0.15), AMBER, 2, alpha * 0.8);
      const my = i < 2 ? 242 : 358;
      strokeOn([[728, y], [757, my]], seg(t, t0 + 0.12, t0 + 0.27), AMBER, 2, alpha * 0.8);
      strokeOn([[757, my], [ROOT.x, RING.y]], seg(t, t0 + 0.24, t0 + 0.4), AMBER, 2, alpha * 0.8);
      dot2(728, y, 6, AMBER, alpha * seg(t, t0 + 0.12, t0 + 0.2), 10);
      dot2(757, my, 6, AMBER, alpha * seg(t, t0 + 0.24, t0 + 0.32), 10);
    });
    for (let i = 0; i < RING.n; i++) {
      const k = easeOutBack(seg(t, T + 0.2 + i * 0.03, T + 0.5 + i * 0.03));
      const ok = seg(t, done(i), done(i) + 0.15);
      const [x, y] = ringAt(i);
      if (ok > 0) {
        dot2(x, y, 21, "rgba(6,6,8,0.92)", alpha);
        badge("check", x, y, 50 * easeOutBack(ok), AMBER, alpha);
        dotGlow(x, y, 16, AMBER, 0.25 * alpha);
      } else node(x, y, 18 * k, INK, alpha * clamp(k * 2));
    }
    maskText(sx, "REAL NODES", RING.x, 506, 22, 700, AMBER, T + 0.5, tOut, t, { tracking: 2.5, align: "center" });
    maskText(sx, "PEERS CHECK REAL DATA", RING.x, 536, 19, 600, "rgba(245,245,247,0.8)", T + 0.6, tOut, t, { tracking: 1.5, align: "center" });

    // one machine packed with pretend nodes; each one that tries is refused
    const ck = seg(t, T + 0.5, T + 0.8);
    panel(CAGE.x, CAGE.y, CAGE.w, CAGE.h, alpha * ck, 12);
    for (let i = 0; i < 12; i++) {
      const gx0 = CAGE.x + 33 + (i % 3) * 46;
      const gy0 = CAGE.y + 23 + Math.floor(i / 3) * 38;
      node(gx0, gy0, 13, "rgba(245,245,247,0.55)", alpha * ck, 0, [4, 4]);
      const no = seg(t, T + 2.1 + ((i * 5) % 12) * 0.05, T + 2.25 + ((i * 5) % 12) * 0.05);
      if (no > 0) badge("cross", gx0, gy0, 34 * easeOutBack(no), RED, alpha);
    }
    [200, 300, 400].forEach((y, j) => {
      const t0 = T + 1.15 + j * 0.22;
      const go = easeInOutCubic(seg(t, t0, t0 + 0.35));
      if (go <= 0) return;
      const hit = seg(t, t0 + 0.35, t0 + 0.5);
      const x = lerp(CAGE.x + CAGE.w - 10, 360, go) - 18 * easeOutExpo(hit);
      const yy = lerp(300, y, go);
      node(x, yy, 18, "rgba(245,245,247,0.6)", alpha * clamp(go * 3), 0, [5, 5]);
      if (hit > 0) {
        badge("cross", x, yy, 54 * easeOutBack(hit), RED, alpha);
        dotGlow(x, yy, 24, RED, 0.4 * alpha * (1 - hit * 0.7));
      }
    });
    maskText(sx, "FAKE NODES", 229, 506, 22, 700, RED, T + 0.9, tOut, t, { tracking: 2.5, align: "center" });
    maskText(sx, "REJECTED", 229, 536, 19, 600, "rgba(245,245,247,0.8)", T + 1.6, tOut, t, { tracking: 1.5, align: "center" });

    const rk = easeOutExpo(seg(t, T_ROOT + 0.15, T_ROOT + 0.5));
    if (rk > 0) {
      sx.save();
      sx.globalAlpha = alpha * rk;
      sx.beginPath();
      sx.roundRect(ROOT.x, ROOT.y, ROOT.w, ROOT.h, 16);
      sx.fillStyle = "rgba(14,10,3,0.92)";
      sx.fill();
      sx.strokeStyle = AMBER;
      sx.lineWidth = 2;
      sx.stroke();
      sx.font = font(500, 22, MONO);
      sx.fillStyle = INK;
      sx.textAlign = "left";
      HEX.forEach((row, i) => decodeText(sx, row, ROOT.x + 21, ROOT.y + 47 + i * 35, T_ROOT + 0.35 + i * 0.07, 0.5, t, 70 + i));
      sx.restore();
    }
    const rx = ROOT.x + ROOT.w / 2;
    maskText(sx, "EPOCH MERKLE ROOT", rx, 506, 22, 700, AMBER, T_ROOT + 0.4, tOut, t, { tracking: 2.5, align: "center" });
    maskText(sx, "32 BYTES", rx, 536, 19, 600, "rgba(245,245,247,0.8)", T_ROOT + 0.5, tOut, t, { tracking: 1.5, align: "center" });

    // the epoch's fees, poured 60 : 40
    const T_POUR = T + 2.15;
    BUCKETS.forEach((b, i) => {
      const top = 172;
      const h = 262;
      const t0 = T_POUR + i * 0.15;
      const lane = i * 28; // each stream keeps its own line
      const y = 132 - i * 20;
      const pts = [
        ...bezierPts([ROOT.x + ROOT.w, RING.y + 14 - lane], [1190 - lane / 2, RING.y + 14 - lane], [1172 - lane / 2, y], [1244, y], 24),
        ...bezierPts([1244 + i * 200, y], [b.cx - 40, y], [b.cx, y + 4], [b.cx, top + 20], 24),
      ];
      vessel(b.cx - 125, top, 250, h, 22, (b.pct / 100) * easeInOutCubic(seg(t, t0 + 0.35, t0 + 1.15)), b.color, alpha * seg(t, T + 1.8 + i * 0.1, T + 2.1 + i * 0.1), t + i * 2);
      strokeOn(pts, easeInOutCubic(seg(t, t0, t0 + 0.5)), b.color, 2.2, alpha * 0.8, 0.12 * alpha);
      stream(pts, t, t0 + 0.1, i ? 4 : 6, 1.3, 5, b.color, alpha);
      label(`${b.pct}%`, b.cx, top + h - 26, 66, "#0b0b0c", alpha * seg(t, t0 + 0.9, t0 + 1.1), { weight: 700, tracking: -2 });
      maskText(sx, b.name, b.cx, 506, 22, 700, b.color, t0 + 0.4, tOut, t, { tracking: 2.5, align: "center" });
      b.sub.forEach((s, r) => maskText(sx, s, b.cx, 536 + r * 27, 19, 600, "rgba(245,245,247,0.8)", t0 + 0.5 + r * 0.08, tOut, t, { tracking: 1.5, align: "center" }));
    });
  }

  // ------------------------------------------------------------ subframe
  const ca = studio.cutPulses([[T_CHAINS, 1], [T_PAD, 1], [T_BUCKETS, 1], [T_END + 0.2, 1]]);
  const fade = (t) => seg(t, 0, 0.4);
  const flash = () => 0;

  function drawSubframe(t, frameIndex) {
    beginSubframe();
    const out = easeInCubic(seg(t, T_END - 0.2, T_END + 0.4));
    const cam = limbCamera(t, LON, LAT);
    renderEarth(cam, t, 0.55 * seg(t, 0, 1.2) * (1 - out), 0.2, 40, 18);
    sx.drawImage(glc, 0, 0);
    scrim(1 - out);
    if (t < T_CHAINS + 0.1) drawMesh(cam, t, 1 - seg(t, T_CHAINS - 0.4, T_CHAINS));
    if (t > T_CHAINS - 0.05 && t < T_PAD + 0.1) drawChains(t, seg(t, T_CHAINS, T_CHAINS + 0.3) * (1 - seg(t, T_PAD - 0.4, T_PAD)));
    if (t > T_PAD - 0.05 && t < T_BUCKETS + 0.1) drawPad(t, seg(t, T_PAD, T_PAD + 0.3) * (1 - seg(t, T_BUCKETS - 0.4, T_BUCKETS)));
    if (t > T_BUCKETS - 0.05 && t < T_END + 0.1) drawBuckets(t, seg(t, T_BUCKETS, T_BUCKETS + 0.3) * (1 - seg(t, T_END - 0.3, T_END)));

    if (t < T_CHAINS + 0.1) {
      eyebrow("SDN INCENTIVES", 2, 0.4, T_CHAINS - 0.45, t);
      block([["Paying the nodes", INK], ["that do the work.", AMBER]], "TRADING FEES FOR ACTIVE NODES ACROSS FOUR CHAINS", 0.5, T_CHAINS - 0.4, t, 88);
    }
    if (t > T_CHAINS - 0.05 && t < T_PAD + 0.1) {
      eyebrow("FOUR CHAINS", 2, T_CHAINS + 0.05, T_PAD - 0.45, t);
      block([["Four chains.", INK], ["One wallet, four fee pools.", AMBER]], "JOIN WITH DUST ON ALL FOUR CHAINS. NOTHING IS LOCKED.", T_CHAINS + 0.1, T_PAD - 0.4, t, 88);
    }
    if (t > T_PAD - 0.05 && t < T_BUCKETS + 0.1) {
      eyebrow("SDN LAUNCHPAD", 2, T_PAD + 0.05, T_BUCKETS - 0.45, t);
      block([["SDN Launchpad.", INK], ["Active nodes earn. Holders get 0%.", AMBER]], "EXAMPLE: 1.00% OF EACH SWAP, PAID IN THE QUOTE ASSET", T_PAD + 0.1, T_BUCKETS - 0.4, t, 88);
    }
    if (t > T_BUCKETS - 0.05 && t < T_END + 0.1) {
      eyebrow("ACTIVE NODES · TWO BUCKETS", 2, T_BUCKETS + 0.05, T_END - 0.45, t);
      block([["Two buckets.", INK], ["Real fleets win. Fake nodes fail.", AMBER]], "60% ACTIVE HOSTING · 40% SECURITY BOND", T_BUCKETS + 0.1, T_END - 0.4, t, 88);
    }
    lockup({ title: "SDN Incentives", subtitle: "Paying the nodes that do the work · Discuss on GitHub Issues", url: "DIGITALARSENAL.GITHUB.IO/SDN-INCENTIVES", t0: T_END + 0.3 }, t);
    bloom();
    hud(t, frameIndex, T_END + 0.1);
  }

  const renderFrame = studio.makeRenderFrame({ drawSubframe, ca, flash, fade });
  return { W, H, FPS, DURATION, frames: Math.round(FPS * DURATION), renderFrame, canvas: studio.canvas, facts: FACTS, factValue: (name) => FACTS[name].value };
}
