/**
 * NASA cFS 7.0.1 Software Bus CCSDS 133.0-B-2 Space Packet Codec &
 * Localhost UDP Loopback Bridge (`CfsUdpBridge`).
 *
 * Wire format (big-endian network byte order):
 *   Bytes  0..5  (6 bytes):  CCSDS 133.0-B-2 Primary Header
 *     - Bits 15..13: Version (3 bits, 0)
 *     - Bit  12:     Packet Type (0 = TM telemetry, 1 = TC telecommand)
 *     - Bit  11:     Secondary Header Flag (1 = cFS secondary header present)
 *     - Bits 10..0:  APID (11 bits, 0..2047)
 *     - Bits 15..14: Sequence Flags (2 bits, default 3 = unsegmented)
 *     - Bits 13..0:  Sequence Count (14 bits, 0..16383)
 *     - Bytes 4..5:  Packet Data Length = (totalPacketLength - 7)
 *   Bytes  6..15 (10 bytes): NASA cFS 7.0.1 Secondary Header
 *     - Bytes  6..9:  Timestamp Seconds (uint32 BE)
 *     - Bytes 10..11: Timestamp Subseconds (uint16 BE, units of 2^-16 s)
 *     - Byte  12:     Function Code / Subtype (uint8)
 *     - Byte  13:     NASA cFS 8-bit XOR Checksum (0xFF ^ XOR(other bytes))
 *     - Bytes 14..15: SDS Payload Tag (uint16 BE: 0x474E=$GNC, 0x5854=$XTC, 0x0000=RAW)
 *   Bytes 16..N:             Payload bytes ($GNC / $XTC FlatBuffer or raw bytes)
 */
import * as crypto from 'node:crypto';
import * as dgram from 'node:dgram';

export const CCSDS_PRIMARY_HEADER_BYTES = 6;
export const CFS_SECONDARY_HEADER_BYTES = 10;
export const CFS_TOTAL_HEADER_BYTES = CCSDS_PRIMARY_HEADER_BYTES + CFS_SECONDARY_HEADER_BYTES;
export const CFS_CHECKSUM_BYTE_OFFSET = 13;
export const CFS_MAX_PAYLOAD_BYTES = 65_536 - CFS_SECONDARY_HEADER_BYTES;

export const CFS_SDS_TAG = {
  RAW: 0x0000,
  GNC: 0x474e, // 'GN' -> $GNC
  XTC: 0x5854, // 'XT' -> $XTC
} as const;

export type CfsPacketType = 0 | 1; // 0 = Telemetry (TM), 1 = Telecommand (TC)
export type CfsSequenceFlags = 0 | 1 | 2 | 3; // 3 = unsegmented standalone
export type CfsSdsFormat = '$GNC' | '$XTC' | 'RAW';

export interface CfsSpacePacketInput {
  version?: number;
  packetType: CfsPacketType;
  secondaryHeaderFlag?: 0 | 1;
  apid: number;
  sequenceFlags?: CfsSequenceFlags;
  sequenceCount: number;
  timestampSeconds?: number;
  timestampSubseconds?: number;
  functionCode?: number;
  sdsTag?: number;
  payload: Uint8Array;
}

export interface DecodedCfsSpacePacket {
  version: number;
  packetType: CfsPacketType;
  secondaryHeaderFlag: number;
  apid: number;
  sequenceFlags: CfsSequenceFlags;
  sequenceCount: number;
  packetDataLength: number;
  timestampSeconds: number;
  timestampSubseconds: number;
  functionCode: number;
  checksum: number;
  checksumValid: boolean;
  sdsTag: number;
  sdsFormat: CfsSdsFormat;
  payload: Uint8Array;
  totalLength: number;
  packetSha256: string;
}

export interface CfsSdsFrameInput {
  apid: number;
  packetType: CfsPacketType;
  sequenceCount: number;
  functionCode?: number;
  timestampSeconds?: number;
  timestampSubseconds?: number;
  fileIdentifier: '$GNC' | '$XTC';
  payload: Uint8Array;
}

export interface CfsReceivedPacketEvent {
  packet: DecodedCfsSpacePacket;
  rawBytes: Uint8Array;
  remoteAddress: string;
  remotePort: number;
  receivedAtUtc: string;
}

export interface CfsUdpBridgeStats {
  packetsSent: number;
  packetsReceived: number;
  bytesSent: number;
  bytesReceived: number;
  checksumErrors: number;
  decodeErrors: number;
}

function sha256Hex(bytes: Uint8Array): string {
  return crypto.createHash('sha256').update(bytes).digest('hex');
}

function readFlatBufferFileIdentifier(bytes: Uint8Array): string | null {
  if (bytes.byteLength < 8) return null;
  let ident = '';
  for (let i = 4; i < 8; i++) {
    const code = bytes[i] ?? 0;
    if (code < 0x20 || code > 0x7e) return null;
    ident += String.fromCharCode(code);
  }
  return ident;
}

/**
 * Compute the NASA cFS 7.0.1 8-bit XOR checksum over a packet buffer.
 * Per cFS `CFE_MSG_GenerateChecksum`: starts with `0xFF` and XORs every byte
 * except the checksum byte itself; verifying XORs ALL bytes against `0xFF`
 * and succeeds iff the result equals `0x00`.
 */
export function computeCfsChecksum(
  packetBytes: Uint8Array,
  checksumOffset: number = CFS_CHECKSUM_BYTE_OFFSET,
): number {
  let acc = 0xff;
  for (let i = 0; i < packetBytes.byteLength; i++) {
    if (i === checksumOffset) continue;
    acc ^= packetBytes[i] ?? 0;
  }
  return acc & 0xff;
}

/** Verify the NASA cFS 8-bit XOR checksum over a full packet buffer. */
export function verifyCfsChecksum(packetBytes: Uint8Array): boolean {
  if (packetBytes.byteLength < CFS_TOTAL_HEADER_BYTES) return false;
  let acc = 0xff;
  for (let i = 0; i < packetBytes.byteLength; i++) {
    acc ^= packetBytes[i] ?? 0;
  }
  return (acc & 0xff) === 0;
}

function sdsTagToFormat(tag: number): CfsSdsFormat {
  if (tag === CFS_SDS_TAG.GNC) return '$GNC';
  if (tag === CFS_SDS_TAG.XTC) return '$XTC';
  return 'RAW';
}

/**
 * Encode a CCSDS 133.0-B-2 Space Packet with a 10-byte NASA cFS 7.0.1
 * secondary header and computed 8-bit XOR checksum.
 */
export function encodeCcsdsCfsPacket(input: CfsSpacePacketInput): Uint8Array {
  const version = input.version ?? 0;
  if (version !== 0) {
    throw new RangeError(`CCSDS 133.0-B-2 requires version 0, got ${version}`);
  }
  if (input.packetType !== 0 && input.packetType !== 1) {
    throw new RangeError(`packetType must be 0 (TM) or 1 (TC), got ${input.packetType}`);
  }
  const secHdrFlag = input.secondaryHeaderFlag ?? 1;
  if (secHdrFlag !== 1) {
    throw new RangeError('NASA cFS 7.0.1 framing requires secondaryHeaderFlag = 1');
  }
  if (!Number.isInteger(input.apid) || input.apid < 0 || input.apid > 0x7ff) {
    throw new RangeError(`APID must be an integer in [0, 2047], got ${input.apid}`);
  }
  const seqFlags = input.sequenceFlags ?? 3;
  if (!Number.isInteger(seqFlags) || seqFlags < 0 || seqFlags > 3) {
    throw new RangeError(`sequenceFlags must be in [0, 3], got ${seqFlags}`);
  }
  if (
    !Number.isInteger(input.sequenceCount) ||
    input.sequenceCount < 0 ||
    input.sequenceCount > 0x3fff
  ) {
    throw new RangeError(
      `sequenceCount must be an integer in [0, 16383], got ${input.sequenceCount}`,
    );
  }

  const payload =
    input.payload instanceof Uint8Array ? input.payload : new Uint8Array(input.payload);
  if (payload.byteLength > CFS_MAX_PAYLOAD_BYTES) {
    throw new RangeError(
      `Payload exceeds CCSDS max length (${payload.byteLength} > ${CFS_MAX_PAYLOAD_BYTES})`,
    );
  }

  const totalLength = CFS_TOTAL_HEADER_BYTES + payload.byteLength;
  const packetDataLength = totalLength - 7; // CCSDS 133.0-B-2: (data field octets) - 1
  const out = new Uint8Array(totalLength);
  const view = new DataView(out.buffer, out.byteOffset, out.byteLength);

  // 6-byte CCSDS Primary Header
  const streamId =
    ((version & 0x7) << 13) |
    ((input.packetType & 0x1) << 12) |
    ((secHdrFlag & 0x1) << 11) |
    (input.apid & 0x7ff);
  const seqCtrl = ((seqFlags & 0x3) << 14) | (input.sequenceCount & 0x3fff);

  view.setUint16(0, streamId, false);
  view.setUint16(2, seqCtrl, false);
  view.setUint16(4, packetDataLength, false);

  // 10-byte NASA cFS 7.0.1 Secondary Header
  const seconds = (input.timestampSeconds ?? Math.floor(Date.now() / 1000)) >>> 0;
  const subseconds = (input.timestampSubseconds ?? 0) & 0xffff;
  const functionCode = (input.functionCode ?? 0) & 0xff;
  const sdsTag = (input.sdsTag ?? CFS_SDS_TAG.RAW) & 0xffff;

  view.setUint32(6, seconds, false);
  view.setUint16(10, subseconds, false);
  out[12] = functionCode;
  out[13] = 0x00; // placeholder prior to checksum computation
  view.setUint16(14, sdsTag, false);

  // Payload
  out.set(payload, CFS_TOTAL_HEADER_BYTES);

  // Compute and stamp NASA cFS XOR checksum
  out[CFS_CHECKSUM_BYTE_OFFSET] = computeCfsChecksum(out, CFS_CHECKSUM_BYTE_OFFSET);
  return out;
}

/**
 * Decode and validate a CCSDS 133.0-B-2 + NASA cFS 7.0.1 Space Packet.
 * Throws on truncated frames, invalid version/length, or checksum mismatch
 * (unless `allowBadChecksum: true` is passed for diagnostics).
 */
export function decodeCcsdsCfsPacket(
  raw: Uint8Array,
  options: { allowBadChecksum?: boolean } = {},
): DecodedCfsSpacePacket {
  const bytes = raw instanceof Uint8Array ? raw : new Uint8Array(raw);
  if (bytes.byteLength < CFS_TOTAL_HEADER_BYTES) {
    throw new Error(
      `Packet shorter than 16-byte CCSDS+cFS header (got ${bytes.byteLength} bytes).`,
    );
  }

  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  const streamId = view.getUint16(0, false);
  const seqCtrl = view.getUint16(2, false);
  const packetDataLength = view.getUint16(4, false);

  const version = (streamId >>> 13) & 0x7;
  const packetType = ((streamId >>> 12) & 0x1) as CfsPacketType;
  const secondaryHeaderFlag = (streamId >>> 11) & 0x1;
  const apid = streamId & 0x7ff;

  const sequenceFlags = ((seqCtrl >>> 14) & 0x3) as CfsSequenceFlags;
  const sequenceCount = seqCtrl & 0x3fff;

  if (version !== 0) {
    throw new Error(`Unsupported CCSDS packet version: ${version}`);
  }
  if (secondaryHeaderFlag !== 1) {
    throw new Error('Expected NASA cFS secondary header flag = 1');
  }

  const expectedTotalLength = packetDataLength + 7;
  if (bytes.byteLength !== expectedTotalLength) {
    throw new Error(
      `CCSDS packetDataLength mismatch: header declares ${expectedTotalLength} total bytes, received ${bytes.byteLength}.`,
    );
  }

  const timestampSeconds = view.getUint32(6, false);
  const timestampSubseconds = view.getUint16(10, false);
  const functionCode = bytes[12] ?? 0;
  const checksum = bytes[13] ?? 0;
  const sdsTag = view.getUint16(14, false);
  const checksumValid = verifyCfsChecksum(bytes);

  if (!checksumValid && !options.allowBadChecksum) {
    const expected = computeCfsChecksum(bytes, CFS_CHECKSUM_BYTE_OFFSET);
    throw new Error(
      `NASA cFS XOR checksum mismatch: packet has 0x${checksum.toString(16).padStart(2, '0')}, expected 0x${expected.toString(16).padStart(2, '0')}.`,
    );
  }

  const payload = bytes.slice(CFS_TOTAL_HEADER_BYTES);
  return {
    version,
    packetType,
    secondaryHeaderFlag,
    apid,
    sequenceFlags,
    sequenceCount,
    packetDataLength,
    timestampSeconds,
    timestampSubseconds,
    functionCode,
    checksum,
    checksumValid,
    sdsTag,
    sdsFormat: sdsTagToFormat(sdsTag),
    payload,
    totalLength: bytes.byteLength,
    packetSha256: sha256Hex(bytes),
  };
}

/**
 * Frame a canonical SDS `$GNC` or `$XTC` FlatBuffer payload inside a NASA cFS
 * 7.0.1 CCSDS 133.0-B-2 Space Packet, verifying the 4-byte FlatBuffer identifier.
 */
export function frameSdsForCfs(input: CfsSdsFrameInput): Uint8Array {
  const detected = readFlatBufferFileIdentifier(input.payload);
  if (detected !== input.fileIdentifier) {
    throw new Error(
      `Payload FlatBuffer identifier mismatch: expected ${input.fileIdentifier}, detected ${JSON.stringify(detected)}.`,
    );
  }
  const sdsTag = input.fileIdentifier === '$GNC' ? CFS_SDS_TAG.GNC : CFS_SDS_TAG.XTC;
  return encodeCcsdsCfsPacket({
    packetType: input.packetType,
    apid: input.apid,
    sequenceCount: input.sequenceCount,
    functionCode: input.functionCode,
    timestampSeconds: input.timestampSeconds,
    timestampSubseconds: input.timestampSubseconds,
    sdsTag,
    payload: input.payload,
  });
}

/**
 * Unframe and validate a NASA cFS Space Packet carrying an SDS `$GNC` or `$XTC`
 * FlatBuffer payload.
 */
export function unframeSdsFromCfs(raw: Uint8Array): DecodedCfsSpacePacket & {
  fileIdentifier: '$GNC' | '$XTC';
} {
  const decoded = decodeCcsdsCfsPacket(raw);
  if (decoded.sdsFormat !== '$GNC' && decoded.sdsFormat !== '$XTC') {
    throw new Error(`Packet is not tagged as $GNC or $XTC (sdsTag=0x${decoded.sdsTag.toString(16)}).`);
  }
  const detected = readFlatBufferFileIdentifier(decoded.payload);
  if (detected !== decoded.sdsFormat) {
    throw new Error(
      `Framed SDS payload mismatch: header declares ${decoded.sdsFormat}, payload carries ${JSON.stringify(detected)}.`,
    );
  }
  return {
    ...decoded,
    fileIdentifier: decoded.sdsFormat,
  };
}

const ALLOWED_LOOPBACK_HOSTS = new Set(['127.0.0.1', 'localhost']);

function assertLoopbackHost(host: string): string {
  const normalized = host.trim().toLowerCase();
  if (!ALLOWED_LOOPBACK_HOSTS.has(normalized)) {
    throw new Error(
      `CfsUdpBridge strictly allows localhost loopback targets only (127.0.0.1); refused host ${JSON.stringify(host)}.`,
    );
  }
  return '127.0.0.1';
}

/**
 * Live localhost UDP loopback bridge transmitting & receiving real NASA cFS
 * 7.0.1 CCSDS 133.0-B-2 Space Packets over `127.0.0.1`.
 */
export class CfsUdpBridge {
  private socket: dgram.Socket | null = null;
  private boundPort = 0;
  private seqCounter = 0;
  private readonly listeners = new Set<(ev: CfsReceivedPacketEvent) => void>();
  private readonly stats: CfsUdpBridgeStats = {
    packetsSent: 0,
    packetsReceived: 0,
    bytesSent: 0,
    bytesReceived: 0,
    checksumErrors: 0,
    decodeErrors: 0,
  };

  async start(port = 0, host = '127.0.0.1'): Promise<{ host: string; port: number }> {
    const bindHost = assertLoopbackHost(host);
    if (this.socket) {
      return { host: bindHost, port: this.boundPort };
    }
    const sock = dgram.createSocket('udp4');
    this.socket = sock;

    sock.on('message', (msg, rinfo) => {
      const raw = new Uint8Array(msg.buffer, msg.byteOffset, msg.byteLength).slice();
      this.stats.bytesReceived += raw.byteLength;
      try {
        const packet = decodeCcsdsCfsPacket(raw);
        this.stats.packetsReceived += 1;
        const ev: CfsReceivedPacketEvent = {
          packet,
          rawBytes: raw,
          remoteAddress: rinfo.address,
          remotePort: rinfo.port,
          receivedAtUtc: new Date().toISOString(),
        };
        for (const fn of this.listeners) {
          fn(ev);
        }
      } catch (err) {
        const text = err instanceof Error ? err.message : String(err);
        if (text.includes('checksum')) {
          this.stats.checksumErrors += 1;
        } else {
          this.stats.decodeErrors += 1;
        }
      }
    });

    await new Promise<void>((resolve, reject) => {
      sock.once('error', reject);
      sock.bind(port, bindHost, () => {
        sock.removeListener('error', reject);
        resolve();
      });
    });

    const addr = sock.address();
    this.boundPort = addr.port;
    return { host: addr.address, port: addr.port };
  }

  get address(): { host: string; port: number } | null {
    if (!this.socket || this.boundPort === 0) return null;
    return { host: '127.0.0.1', port: this.boundPort };
  }

  onPacket(listener: (ev: CfsReceivedPacketEvent) => void): () => void {
    this.listeners.add(listener);
    return () => {
      this.listeners.delete(listener);
    };
  }

  waitForPacket(timeoutMs = 5_000): Promise<CfsReceivedPacketEvent> {
    return new Promise((resolve, reject) => {
      const timer = setTimeout(() => {
        unsub();
        reject(new Error(`Timed out after ${timeoutMs} ms waiting for cFS CCSDS UDP packet.`));
      }, timeoutMs);
      const unsub = this.onPacket((ev) => {
        clearTimeout(timer);
        unsub();
        resolve(ev);
      });
    });
  }

  async sendPacket(
    input: Omit<CfsSpacePacketInput, 'sequenceCount'> & { sequenceCount?: number },
    targetPort: number,
    targetHost = '127.0.0.1',
  ): Promise<{ bytesSent: number; sequenceCount: number; packetSha256: string; rawBytes: Uint8Array }> {
    if (!this.socket) {
      throw new Error('CfsUdpBridge is not started; call start() before sendPacket().');
    }
    const host = assertLoopbackHost(targetHost);
    const sequenceCount = input.sequenceCount ?? this.seqCounter++ & 0x3fff;
    const rawBytes = encodeCcsdsCfsPacket({ ...input, sequenceCount });
    await this.sendRawBytes(rawBytes, targetPort, host);
    return {
      bytesSent: rawBytes.byteLength,
      sequenceCount,
      packetSha256: sha256Hex(rawBytes),
      rawBytes,
    };
  }

  async sendRawBytes(rawBytes: Uint8Array, targetPort: number, targetHost = '127.0.0.1'): Promise<number> {
    if (!this.socket) {
      throw new Error('CfsUdpBridge is not started; call start() before sendRawBytes().');
    }
    const host = assertLoopbackHost(targetHost);
    const sock = this.socket;
    await new Promise<void>((resolve, reject) => {
      sock.send(Buffer.from(rawBytes), targetPort, host, (err) => {
        if (err) reject(err);
        else resolve();
      });
    });
    this.stats.packetsSent += 1;
    this.stats.bytesSent += rawBytes.byteLength;
    return rawBytes.byteLength;
  }

  getStats(): CfsUdpBridgeStats {
    return { ...this.stats };
  }

  async close(): Promise<void> {
    const sock = this.socket;
    this.socket = null;
    this.boundPort = 0;
    this.listeners.clear();
    if (!sock) return;
    await new Promise<void>((resolve) => {
      sock.close(() => resolve());
    });
  }
}
