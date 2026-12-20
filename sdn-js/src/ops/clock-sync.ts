/**
 * NTP-style RTT-compensated synchronized clock controller over canonical SDS
 * $PRS frames (CLOCK_SEQ, WALL_ANCHOR_UTC_MS, SIM_EPOCH_TAI_MS, DRIFT_BOUND_MS,
 * IS_CLOCK_AUTHORITY, RTT_PROBE_NONCE). Achieves < 150 ms drift bound across
 * browser and edge operators (#3321 / #3322).
 *
 * Zero JSON / zero WebCrypto.
 */

export interface ClockSyncSample {
  /** Authority wall-clock anchor at transmission (UTC ms). */
  wallAnchorUtcMs: number;
  /** Simulation epoch at wallAnchorUtcMs (TAI ms). */
  simEpochTaiMs: number;
  /** Playback rate multiplier (0 = paused, 1 = real-time, >1 = fast-forward). */
  playbackRate: number;
  /** True when simulation clock is paused. */
  paused: boolean;
  /** Monotonic sequence emitted by the clock authority. */
  clockSeq: bigint;
  /** Measured round-trip time in milliseconds (if RTT probe matched). */
  rttMs?: number;
  /** Local wall-clock time when sample was received (UTC ms). */
  localReceivedUtcMs: number;
  /** Authority-declared drift bound in milliseconds. */
  declaredDriftBoundMs: number;
}

export interface ClockSyncSnapshot {
  locked: boolean;
  clockSeq: bigint;
  /** Estimated offset: authorityUtcMs ~= localUtcMs + offsetMs. */
  offsetMs: number;
  /** Conservative drift upper bound in milliseconds (<= 150 ms target). */
  driftBoundMs: number;
  /** Median measured RTT in milliseconds. */
  medianRttMs: number;
  /** Simulation epoch at authority anchor (TAI ms). */
  simEpochTaiMs: number;
  /** Authority wall-clock anchor (UTC ms). */
  wallAnchorUtcMs: number;
  playbackRate: number;
  paused: boolean;
}

export interface OpsClockSyncOptions {
  /** Sliding window size for median RTT & offset filtering (default 7). */
  windowSize?: number;
  /** Maximum acceptable drift bound in ms to report locked (default 150 ms). */
  maxDriftBoundMs?: number;
}

export class OpsClockSync {
  private readonly windowSize: number;
  private readonly maxDriftBoundMs: number;
  private readonly offsets: number[] = [];
  private readonly rtts: number[] = [];
  private readonly pendingProbes = new Map<string, number>();

  private clockSeq = 0n;
  private wallAnchorUtcMs = 0;
  private simEpochTaiMs = 0;
  private playbackRate = 1;
  private paused = false;
  private offsetMs = 0;
  private driftBoundMs = Number.POSITIVE_INFINITY;
  private medianRttMs = 0;

  constructor(options: OpsClockSyncOptions = {}) {
    this.windowSize = Math.max(3, options.windowSize ?? 7);
    this.maxDriftBoundMs = Math.max(10, options.maxDriftBoundMs ?? 150);
  }

  /** Record the send timestamp of an outbound $PRS RTT probe nonce. */
  recordProbeSent(nonceHex: string, localSendUtcMs: number): void {
    this.pendingProbes.set(nonceHex, localSendUtcMs);
    if (this.pendingProbes.size > 64) {
      const oldest = this.pendingProbes.keys().next().value;
      if (oldest !== undefined) this.pendingProbes.delete(oldest);
    }
  }

  /** Resolve a matching RTT probe nonce into an RTT measurement (ms). */
  resolveProbeRtt(nonceHex: string, localReceivedUtcMs: number): number | undefined {
    const sentAt = this.pendingProbes.get(nonceHex);
    if (sentAt === undefined) return undefined;
    this.pendingProbes.delete(nonceHex);
    const rtt = localReceivedUtcMs - sentAt;
    return rtt >= 0 ? rtt : undefined;
  }

  /**
   * Ingest a verified authority $PRS clock frame. Rejects stale sequences
   * (clockSeq < last accepted clockSeq) so out-of-order gossip never regresses
   * the timeline.
   */
  ingestAuthoritySample(sample: ClockSyncSample): ClockSyncSnapshot {
    if (sample.clockSeq < this.clockSeq) {
      return this.snapshot();
    }
    this.clockSeq = sample.clockSeq;
    this.wallAnchorUtcMs = sample.wallAnchorUtcMs;
    this.simEpochTaiMs = sample.simEpochTaiMs;
    this.playbackRate = sample.playbackRate;
    this.paused = sample.paused;

    const rttMs = sample.rttMs !== undefined && sample.rttMs >= 0 ? sample.rttMs : this.medianRttMs || 20;
    const oneWayMs = rttMs / 2;
    const rawOffsetMs = sample.wallAnchorUtcMs + oneWayMs - sample.localReceivedUtcMs;

    this.offsets.push(rawOffsetMs);
    this.rtts.push(rttMs);
    while (this.offsets.length > this.windowSize) this.offsets.shift();
    while (this.rtts.length > this.windowSize) this.rtts.shift();

    this.offsetMs = median(this.offsets);
    this.medianRttMs = median(this.rtts);

    const spreadMs = interquartileSpread(this.offsets);
    const estDrift = Math.max(
      sample.declaredDriftBoundMs > 0 ? sample.declaredDriftBoundMs : 0,
      Math.ceil(this.medianRttMs / 2 + spreadMs),
    );
    this.driftBoundMs = estDrift;
    return this.snapshot();
  }

  /** Compute the synchronized simulation epoch (TAI ms) at local wall time `nowLocalUtcMs`. */
  currentSimEpochTaiMs(nowLocalUtcMs: number): number {
    if (this.paused || this.playbackRate === 0) {
      return this.simEpochTaiMs;
    }
    const authorityNowMs = nowLocalUtcMs + this.offsetMs;
    const elapsedWallMs = authorityNowMs - this.wallAnchorUtcMs;
    return this.simEpochTaiMs + elapsedWallMs * this.playbackRate;
  }

  snapshot(): ClockSyncSnapshot {
    return {
      locked: Number.isFinite(this.driftBoundMs) && this.driftBoundMs <= this.maxDriftBoundMs,
      clockSeq: this.clockSeq,
      offsetMs: this.offsetMs,
      driftBoundMs: this.driftBoundMs,
      medianRttMs: this.medianRttMs,
      simEpochTaiMs: this.simEpochTaiMs,
      wallAnchorUtcMs: this.wallAnchorUtcMs,
      playbackRate: this.playbackRate,
      paused: this.paused,
    };
  }
}

function median(values: number[]): number {
  if (values.length === 0) return 0;
  const sorted = values.slice().sort((a, b) => a - b);
  const mid = sorted.length >> 1;
  return sorted.length % 2 === 1 ? sorted[mid] : (sorted[mid - 1] + sorted[mid]) / 2;
}

function interquartileSpread(values: number[]): number {
  if (values.length < 2) return 0;
  const sorted = values.slice().sort((a, b) => a - b);
  const q1 = sorted[Math.floor(sorted.length * 0.25)];
  const q3 = sorted[Math.floor(sorted.length * 0.75)];
  return Math.max(0, (q3 - q1) / 2);
}
