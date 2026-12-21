package org.spacedatanetwork.companion.core

/**
 * Direct JNI bridge into shared C++17 `libsdncore.so` (`mobile/core/`).
 * Zero cryptographic, FlatBuffer, orbital, or OPSEC logic is duplicated in Kotlin.
 */
object SDNCoreNative {
    init {
        System.loadLibrary("sdncore")
    }

    const val PLATFORM_UNSPECIFIED = 0
    const val PLATFORM_APPLE_SECURE_ENCLAVE = 1
    const val PLATFORM_ANDROID_STRONGBOX = 2
    const val PLATFORM_ANDROID_TEE = 3
    const val PLATFORM_SOFTWARE = 6

    const val ATTEST_NONE = 0
    const val ATTEST_ANDROID_KEY_ATTEST_X509 = 2

    const val OPSEC_LOCAL_ONLY = 0
    const val OPSEC_EXACT_E2EE_COMPARTMENT = 1
    const val OPSEC_H3_COARSENED = 2
    const val OPSEC_SYNTHETIC_OFFSET = 3

    external fun ed25519PublicKey(seed32: ByteArray): ByteArray
    external fun x25519PublicKey(priv32: ByteArray): ByteArray
    external fun cidv1RawSha256(data: ByteArray): String

    external fun buildSignedDva(
        delegationId: String,
        rootPubkeyHex: String,
        rootEpmCid: String,
        deviceId: String,
        deviceLabel: String,
        platform: Int,
        attestationFormat: Int,
        maxTrustTier: Int,
        notBeforeMs: Long,
        notAfterMs: Long,
        revisionSeq: Int,
        delSignPub: ByteArray,
        delEncPub: ByteArray,
        hwP256Pub: ByteArray?,
        attestBlob: ByteArray?,
        attestNonce: ByteArray?,
        scopes: ByteArray?,
        rootEd25519Seed: ByteArray?,
        deviceEd25519Seed: ByteArray?
    ): ByteArray

    external fun revokeDva(
        existingFrame: ByteArray,
        revokedAtMs: Long,
        reason: String,
        rootSeed: ByteArray
    ): ByteArray

    external fun evaluateDvaTrustTier(
        dvaFrame: ByteArray,
        nowUnixMs: Long,
        verifySignatures: Boolean
    ): Int

    external fun epmToVcardText(
        epmFrame: ByteArray,
        compact: Boolean,
        byteBudget: Int,
        universalLinkBase: String
    ): ByteArray

    external fun encodeNdefHandshake(
        epmCid: String,
        fingerprint16: ByteArray,
        ephemeralX25519Pub32: ByteArray,
        inviteNonce16: ByteArray,
        mlkemCommit16: ByteArray
    ): ByteArray

    external fun decodeNdefEpmCid(ndefBytes: ByteArray): String

    external fun emitOpsecCot(
        uid: String,
        cotType: String,
        callsign: String,
        roomId: String,
        authorPubkeyHex: String,
        dvaCid: String,
        latDeg: Double,
        lonDeg: Double,
        haeM: Double,
        speedMps: Double,
        courseDeg: Double,
        timestampMs: Long,
        opsecMode: Int,
        h3Resolution: Int,
        locationIsSimulated: Boolean,
        privateRoomE2ee: Boolean,
        syntheticOffsetLatDeg: Double,
        syntheticOffsetLonDeg: Double,
        e2eeContentKey: ByteArray?,
        keyEpoch: Long
    ): ByteArray

    /** Returns [roomId, title, body, messageOrOrderId, urgent("1"|"0")]. */
    external fun decryptPushSummary(
        encryptedFrame: ByteArray,
        contentKey32: ByteArray
    ): Array<String>

    /** Returns [passCount, aosMs, tcaMs, losMs, maxElDeg, minRangeKm, swathHit(0|1)]. */
    external fun predictNextPassSummary(
        ommFrame: ByteArray,
        snrFrame: ByteArray?,
        fallbackSwathDeg: Double,
        latDeg: Double,
        lonDeg: Double,
        altM: Double,
        minElDeg: Double,
        startUnixMs: Long,
        horizonSec: Double
    ): DoubleArray

    /** 30-day TTL local peer $EPM CID cache (binary TLV, pin-exempt, anti-rollback). */
    external fun epmCacheOpen(storagePath: String?, defaultTtlMs: Long = 0L): Long
    external fun epmCacheClose(handle: Long)
    external fun epmCachePut(
        handle: Long,
        peerId: String,
        epmFrame: ByteArray,
        revisionSeq: Long,
        nowUnixMs: Long,
        pinned: Boolean
    ): String
    external fun epmCacheGetFrame(handle: Long, peerId: String, nowUnixMs: Long): ByteArray
    external fun epmCacheSetPinned(handle: Long, peerId: String, pinned: Boolean)
    external fun epmCacheSweep(handle: Long, nowUnixMs: Long): Long
    external fun epmCacheCount(handle: Long): Long
}
