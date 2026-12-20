package org.spacedatanetwork.companion.overflight

import org.spacedatanetwork.companion.core.SDNCoreNative

/**
 * 100% offline on-device overflight & sensor-swath predictor invoking native
 * C++17 `libsdncore.so` over cached `$OMM` and `$SNR` FlatBuffers.
 * Zero GPS coordinates ever leave the device for overflight computation.
 */
class OverflightService {
    data class NextPassSummary(
        val passCountInHorizon: Int,
        val aosUnixMs: Long,
        val tcaUnixMs: Long,
        val losUnixMs: Long,
        val maxElevationDeg: Double,
        val minSlantRangeKm: Double,
        val swathHit: Boolean
    )

    fun predictNextPassOffline(
        ommFrame: ByteArray,
        snrFrame: ByteArray? = null,
        fallbackSwathHalfAngleDeg: Double = 0.0,
        observerLatDeg: Double,
        observerLonDeg: Double,
        observerAltM: Double = 0.0,
        minElevationDeg: Double = 10.0,
        startUnixMs: Long = System.currentTimeMillis(),
        horizonSeconds: Double = 86_400.0
    ): NextPassSummary {
        val raw = SDNCoreNative.predictNextPassSummary(
            ommFrame = ommFrame,
            snrFrame = snrFrame,
            fallbackSwathDeg = fallbackSwathHalfAngleDeg,
            latDeg = observerLatDeg,
            lonDeg = observerLonDeg,
            altM = observerAltM,
            minElDeg = minElevationDeg,
            startUnixMs = startUnixMs,
            horizonSec = horizonSeconds
        )
        return NextPassSummary(
            passCountInHorizon = raw[0].toInt(),
            aosUnixMs = raw[1].toLong(),
            tcaUnixMs = raw[2].toLong(),
            losUnixMs = raw[3].toLong(),
            maxElevationDeg = raw[4],
            minSlantRangeKm = raw[5],
            swathHit = raw[6] >= 0.5
        )
    }
}
