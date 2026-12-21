import CSDNCore
import Foundation

public enum SDNCoreError: Error, Sendable, CustomStringConvertible, Equatable {
    case status(Int32, String)

    public var code: Int32 {
        switch self {
        case .status(let c, _): return c
        }
    }

    public var description: String {
        switch self {
        case .status(let c, let msg): return "SDNCoreError(\(c)): \(msg)"
        }
    }

    static func check(_ rc: sdn_status_t) throws {
        guard rc == SDN_OK else {
            let msg = sdn_status_string(rc).map { String(cString: $0) } ?? "unknown"
            throw SDNCoreError.status(rc.rawValue, msg)
        }
    }
}

public struct SDNSASCode: Sendable, Equatable {
    public let numeric6: String
    public let emoji4: String
    public let phonetic4: String
    public let digest: Data
}

public struct SDNDVAEvaluation: Sendable, Equatable {
    public let delegationId: String
    public let rootPubkeyHex: String
    public let rootEpmCid: String
    public let deviceId: String
    public let deviceLabel: String
    public let platformRaw: Int32
    public let attestationFormatRaw: Int32
    public let revisionSeq: UInt32
    public let revoked: Bool
    public let hardwareAttested: Bool
    public let signaturesVerified: Bool
    public let requestedMaxTier: UInt8
    public let effectiveMaxTrustTier: Int8
    public let notBeforeMs: UInt64
    public let notAfterMs: UInt64
}

public struct SDNPairingPayload: Sendable, Equatable {
    public let rootEpmCid: String
    public let rootPubkeyHex: String
    public let relayMultiaddr: String
    public let ephemeralX25519Pub: Data
    public let mlkem768PubSha256: Data
    public let challengeNonce: Data
    public let expiresAtMs: UInt64

    public init(
        rootEpmCid: String,
        rootPubkeyHex: String,
        relayMultiaddr: String,
        ephemeralX25519Pub: Data,
        mlkem768PubSha256: Data,
        challengeNonce: Data,
        expiresAtMs: UInt64
    ) {
        self.rootEpmCid = rootEpmCid
        self.rootPubkeyHex = rootPubkeyHex
        self.relayMultiaddr = relayMultiaddr
        self.ephemeralX25519Pub = ephemeralX25519Pub
        self.mlkem768PubSha256 = mlkem768PubSha256
        self.challengeNonce = challengeNonce
        self.expiresAtMs = expiresAtMs
    }
}

public struct SDNVCardParsed: Sendable, Equatable {
    public let fn: String
    public let org: String
    public let email: String
    public let tel: String
    public let signPubkeyHex: String
    public let encryptPubkeyHex: String
    public let epmSigHex: String
    public let epmTs: Int64
    public let epmCid: String
    public let universalLink: String
    public let cardSha256Hex: String
    public let carriesVerificationChain: Bool
    public let byteLength: UInt32
}

public struct SDNWalletPass: Sendable, Equatable {
    public let callsign: String
    public let organization: String
    public let trustFingerprint: String
    public let epmCid: String
    public let qrUri: String
    public let trustTier: UInt8
}

public struct SDNNFCHandshake: Sendable, Equatable {
    public let epmCid: String
    public let epmFingerprint: Data
    public let ephemeralX25519Pub: Data
    public let inviteNonce: Data
    public let mlkemCommitment: Data

    public init(
        epmCid: String,
        epmFingerprint: Data,
        ephemeralX25519Pub: Data,
        inviteNonce: Data,
        mlkemCommitment: Data
    ) {
        self.epmCid = epmCid
        self.epmFingerprint = epmFingerprint
        self.ephemeralX25519Pub = ephemeralX25519Pub
        self.inviteNonce = inviteNonce
        self.mlkemCommitment = mlkemCommitment
    }
}

public struct SDNConsoleLoginResponse: Sendable, Equatable {
    public let origin: String
    public let deviceId: String
    public let dvaCid: String
    public let challengeNonce: Data
    public let signedAtMs: UInt64
    public let devicePubkey: Data
    public let signature: Data
}

public struct SDNObserver: Sendable, Equatable {
    public let latDeg: Double
    public let lonDeg: Double
    public let altM: Double
    public let minElevationDeg: Double

    public init(latDeg: Double, lonDeg: Double, altM: Double = 0, minElevationDeg: Double = 10) {
        self.latDeg = latDeg
        self.lonDeg = lonDeg
        self.altM = altM
        self.minElevationDeg = minElevationDeg
    }
}

public struct SDNLookAngles: Sendable, Equatable {
    public let azimuthDeg: Double
    public let elevationDeg: Double
    public let slantRangeKm: Double
    public let rangeRateKmS: Double
    public let offNadirDeg: Double
    public let satLatDeg: Double
    public let satLonDeg: Double
    public let satAltKm: Double
    public let visible: Bool
    public let inSensorSwath: Bool
}

public struct SDNOverflightPass: Sendable, Equatable, Identifiable {
    public var id: String { "\(noradCatId)-\(aosUnixMs)" }
    public let noradCatId: UInt32
    public let objectName: String
    public let aosUnixMs: Int64
    public let tcaUnixMs: Int64
    public let losUnixMs: Int64
    public let maxElevationDeg: Double
    public let aosAzimuthDeg: Double
    public let tcaAzimuthDeg: Double
    public let losAzimuthDeg: Double
    public let minSlantRangeKm: Double
    public let minOffNadirDeg: Double
    public let swathHit: Bool
    public let swathAosUnixMs: Int64
    public let swathLosUnixMs: Int64
}

public enum SDNOpsecMode: Int32, Sendable, CaseIterable, Identifiable {
    case localOnly = 0
    case exactE2EECompartment = 1
    case h3Coarsened = 2
    case syntheticOffset = 3

    public var id: Int32 { rawValue }

    public var label: String {
        switch self {
        case .localOnly: return "LOCAL ONLY (Safe Default)"
        case .h3Coarsened: return "H3 Coarsened Cell"
        case .syntheticOffset: return "Synthetic Training Offset"
        case .exactE2EECompartment: return "EXACT (Private E2EE Only)"
        }
    }
}

public struct SDNPushPreview: Sendable, Equatable {
    public let kindRaw: Int32
    public let id: String
    public let roomId: String
    public let senderPubkeyHex: String
    public let title: String
    public let body: String
    public let keyEpoch: UInt64
    public let timestampMs: UInt64
    public let urgent: Bool
}

func fixedCString<T>(_ tuple: T) -> String {
    withUnsafePointer(to: tuple) { ptr in
        ptr.withMemoryRebound(to: CChar.self, capacity: MemoryLayout<T>.size) { cstr in
            String(cString: cstr)
        }
    }
}

func copyIntoFixedCString<T>(_ str: String, target: inout T) {
    let bytes = Array(str.utf8)
    withUnsafeMutablePointer(to: &target) { ptr in
        ptr.withMemoryRebound(to: UInt8.self, capacity: MemoryLayout<T>.size) { dst in
            let cap = MemoryLayout<T>.size
            dst.initialize(repeating: 0, count: cap)
            let n = min(cap - 1, bytes.count)
            for i in 0..<n { dst[i] = bytes[i] }
        }
    }
}

func copyBytesIntoTuple<T>(_ data: Data, target: inout T) {
    withUnsafeMutablePointer(to: &target) { ptr in
        ptr.withMemoryRebound(to: UInt8.self, capacity: MemoryLayout<T>.size) { dst in
            let cap = MemoryLayout<T>.size
            dst.initialize(repeating: 0, count: cap)
            let n = min(cap, data.count)
            _ = data.prefix(n).copyBytes(to: UnsafeMutableBufferPointer(start: dst, count: n))
        }
    }
}

func dataFromTuple<T>(_ tuple: T) -> Data {
    withUnsafePointer(to: tuple) { ptr in
        Data(bytes: ptr, count: MemoryLayout<T>.size)
    }
}

func consumeBuffer(_ buf: inout sdn_buffer_t) -> Data {
    defer { sdn_buffer_free(&buf) }
    guard let p = buf.data, buf.len > 0 else { return Data() }
    return Data(bytes: p, count: buf.len)
}

public enum SDNCoreBridge {
    public static func ed25519PublicKey(seed32: Data) throws -> Data {
        guard seed32.count == 32 else { throw SDNCoreError.status(SDN_ERR_INVALID_ARG.rawValue, "seed must be 32B") }
        var out = Data(count: 32)
        try seed32.withUnsafeBytes { sPtr in
            try out.withUnsafeMutableBytes { oPtr in
                try SDNCoreError.check(
                    sdn_ed25519_public_key(
                        sPtr.bindMemory(to: UInt8.self).baseAddress,
                        oPtr.bindMemory(to: UInt8.self).baseAddress
                    )
                )
            }
        }
        return out
    }

    public static func x25519PublicKey(priv32: Data) throws -> Data {
        guard priv32.count == 32 else { throw SDNCoreError.status(SDN_ERR_INVALID_ARG.rawValue, "priv must be 32B") }
        var out = Data(count: 32)
        try priv32.withUnsafeBytes { sPtr in
            try out.withUnsafeMutableBytes { oPtr in
                try SDNCoreError.check(
                    sdn_x25519_public_key(
                        sPtr.bindMemory(to: UInt8.self).baseAddress,
                        oPtr.bindMemory(to: UInt8.self).baseAddress
                    )
                )
            }
        }
        return out
    }

    public static func cidv1RawSha256(_ data: Data) throws -> String {
        var buf = [CChar](repeating: 0, count: 128)
        try data.withUnsafeBytes { ptr in
            try SDNCoreError.check(
                sdn_cidv1_raw_sha256(
                    ptr.bindMemory(to: UInt8.self).baseAddress,
                    data.count,
                    &buf,
                    buf.count
                )
            )
        }
        return buf.withUnsafeBufferPointer { ptr in
            ptr.baseAddress.map { String(cString: $0) } ?? ""
        }
    }

    public static func evaluateDVA(_ frame: Data, nowUnixMs: UInt64, verifySignatures: Bool = true) throws -> SDNDVAEvaluation {
        var ev = sdn_dva_eval_t()
        try frame.withUnsafeBytes { ptr in
            try SDNCoreError.check(
                sdn_dva_verify_and_evaluate(
                    ptr.bindMemory(to: UInt8.self).baseAddress,
                    frame.count,
                    nowUnixMs,
                    verifySignatures,
                    &ev
                )
            )
        }
        return mapEval(ev)
    }

    static func mapEval(_ ev: sdn_dva_eval_t) -> SDNDVAEvaluation {
        SDNDVAEvaluation(
            delegationId: fixedCString(ev.delegation_id),
            rootPubkeyHex: fixedCString(ev.root_pubkey_hex),
            rootEpmCid: fixedCString(ev.root_epm_cid),
            deviceId: fixedCString(ev.device_id),
            deviceLabel: fixedCString(ev.device_label),
            platformRaw: Int32(ev.platform.rawValue),
            attestationFormatRaw: Int32(ev.attestation_format.rawValue),
            revisionSeq: ev.revision_seq,
            revoked: ev.revoked,
            hardwareAttested: ev.hardware_attested,
            signaturesVerified: ev.signatures_verified,
            requestedMaxTier: ev.requested_max_tier,
            effectiveMaxTrustTier: ev.effective_max_trust_tier,
            notBeforeMs: ev.not_before_ms,
            notAfterMs: ev.not_after_ms
        )
    }

    static func mapSAS(_ sas: sdn_sas_t) -> SDNSASCode {
        SDNSASCode(
            numeric6: fixedCString(sas.numeric_6),
            emoji4: fixedCString(sas.emoji_4),
            phonetic4: fixedCString(sas.phonetic_4),
            digest: dataFromTuple(sas.digest)
        )
    }

    public static func decryptPush(encryptedFrame: Data, contentKey32: Data) throws -> SDNPushPreview {
        guard contentKey32.count == 32 else {
            throw SDNCoreError.status(SDN_ERR_INVALID_ARG.rawValue, "contentKey must be 32B")
        }
        var prev = sdn_push_preview_t()
        try encryptedFrame.withUnsafeBytes { fPtr in
            try contentKey32.withUnsafeBytes { kPtr in
                try SDNCoreError.check(
                    sdn_push_decrypt(
                        fPtr.bindMemory(to: UInt8.self).baseAddress,
                        encryptedFrame.count,
                        kPtr.bindMemory(to: UInt8.self).baseAddress,
                        &prev
                    )
                )
            }
        }
        return SDNPushPreview(
            kindRaw: Int32(prev.kind.rawValue),
            id: fixedCString(prev.id),
            roomId: fixedCString(prev.room_id),
            senderPubkeyHex: fixedCString(prev.sender_pubkey_hex),
            title: fixedCString(prev.title),
            body: fixedCString(prev.body),
            keyEpoch: prev.key_epoch,
            timestampMs: prev.timestamp_ms,
            urgent: prev.urgent
        )
    }

    public static func encryptPushChat(
        messageId: String,
        roomId: String,
        authorPubkeyHex: String,
        text: String,
        keyEpoch: UInt64,
        lamportClock: UInt64,
        createdAtMs: UInt64,
        contentKey32: Data,
        nonce12: Data
    ) throws -> Data {
        guard contentKey32.count == 32, nonce12.count == 12 else {
            throw SDNCoreError.status(SDN_ERR_INVALID_ARG.rawValue, "invalid key or nonce length")
        }
        var out = sdn_buffer_t()
        try contentKey32.withUnsafeBytes { kPtr in
            try nonce12.withUnsafeBytes { nPtr in
                try SDNCoreError.check(
                    sdn_push_encrypt_cht(
                        messageId,
                        roomId,
                        authorPubkeyHex,
                        text,
                        keyEpoch,
                        lamportClock,
                        createdAtMs,
                        kPtr.bindMemory(to: UInt8.self).baseAddress,
                        nPtr.bindMemory(to: UInt8.self).baseAddress,
                        &out
                    )
                )
            }
        }
        return consumeBuffer(&out)
    }
}

public struct SDNPeerEPMCacheEntry: Sendable, Equatable {
    public let peerId: String
    public let epmCid: String
    public let revisionSeq: UInt64
    public let lastSeenMs: UInt64
    public let expiresAtMs: UInt64
    public let pinned: Bool
    public let epmFrameLen: Int
}

/// 30-day TTL local peer `$EPM` CID cache backed by C++17 binary TLV persistence
/// (zero JSON, anti-rollback `revision_seq`, explicit pin exemption).
public final class SDNPeerEPMCache: @unchecked Sendable {
    private let handle: OpaquePointer
    private let lock = NSLock()

    public init(storagePath: String? = nil, defaultTtlMs: UInt64 = 0) throws {
        let ptr: OpaquePointer?
        if let storagePath, !storagePath.isEmpty {
            ptr = storagePath.withCString { sdn_epm_cache_open($0, defaultTtlMs) }
        } else {
            ptr = sdn_epm_cache_open(nil, defaultTtlMs)
        }
        guard let handle = ptr else {
            throw SDNCoreError.status(SDN_ERR_INTERNAL.rawValue, "sdn_epm_cache_open failed")
        }
        self.handle = handle
    }

    deinit {
        sdn_epm_cache_close(handle)
    }

    public func put(
        peerId: String,
        epmFrame: Data,
        revisionSeq: UInt64,
        nowUnixMs: UInt64,
        pinned: Bool = false
    ) throws -> SDNPeerEPMCacheEntry {
        lock.lock()
        defer { lock.unlock() }
        var out = sdn_epm_cache_entry_t()
        try peerId.withCString { peerC in
            try epmFrame.withUnsafeBytes { framePtr in
                try SDNCoreError.check(
                    sdn_epm_cache_put(
                        handle,
                        peerC,
                        framePtr.bindMemory(to: UInt8.self).baseAddress,
                        epmFrame.count,
                        revisionSeq,
                        nowUnixMs,
                        pinned,
                        &out
                    )
                )
            }
        }
        return Self.mapEntry(out)
    }

    public func get(peerId: String, nowUnixMs: UInt64) throws -> (entry: SDNPeerEPMCacheEntry, epmFrame: Data) {
        lock.lock()
        defer { lock.unlock() }
        var out = sdn_epm_cache_entry_t()
        var buf = sdn_buffer_t()
        try peerId.withCString { peerC in
            try SDNCoreError.check(sdn_epm_cache_get(handle, peerC, nowUnixMs, &out, &buf))
        }
        return (Self.mapEntry(out), consumeBuffer(&buf))
    }

    public func setPinned(peerId: String, pinned: Bool) throws {
        lock.lock()
        defer { lock.unlock() }
        try peerId.withCString { peerC in
            try SDNCoreError.check(sdn_epm_cache_set_pinned(handle, peerC, pinned))
        }
    }

    public func sweep(nowUnixMs: UInt64) throws -> Int {
        lock.lock()
        defer { lock.unlock() }
        var evicted: Int = 0
        try SDNCoreError.check(sdn_epm_cache_sweep(handle, nowUnixMs, &evicted))
        return evicted
    }

    public var count: Int {
        lock.lock()
        defer { lock.unlock() }
        return sdn_epm_cache_count(handle)
    }

    private static func mapEntry(_ e: sdn_epm_cache_entry_t) -> SDNPeerEPMCacheEntry {
        SDNPeerEPMCacheEntry(
            peerId: fixedCString(e.peer_id),
            epmCid: fixedCString(e.epm_cid),
            revisionSeq: e.revision_seq,
            lastSeenMs: e.last_seen_ms,
            expiresAtMs: e.expires_at_ms,
            pinned: e.pinned,
            epmFrameLen: e.epm_frame_len
        )
    }
}
