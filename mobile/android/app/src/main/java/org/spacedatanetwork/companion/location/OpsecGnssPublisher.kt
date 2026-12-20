package org.spacedatanetwork.companion.location

import android.location.Location
import android.os.Build
import org.spacedatanetwork.companion.core.SDNCoreNative

/**
 * OPSEC-gated live GNSS `$COT` emitter wrapping `FusedLocationProviderClient`
 * updates through `libsdncore.so`.
 *
 * Immutable default posture is `OPSEC_LOCAL_ONLY` (refuses external emission).
 * `OPSEC_EXACT_E2EE_COMPARTMENT` fails closed unless `privateRoomE2ee == true`.
 * Propagates Android `Location.isMock` anti-spoofing telemetry into `$COT`.
 */
class OpsecGnssPublisher(
    @Volatile var opsecMode: Int = SDNCoreNative.OPSEC_LOCAL_ONLY,
    @Volatile var h3Resolution: Int = 5,
    @Volatile var privateRoomE2ee: Boolean = false,
    @Volatile var syntheticOffsetLatDeg: Double = 0.0,
    @Volatile var syntheticOffsetLonDeg: Double = 0.0
) {
    fun killBeacon() {
        opsecMode = SDNCoreNative.OPSEC_LOCAL_ONLY
    }

    fun buildCotFromLocation(
        location: Location,
        uid: String,
        callsign: String,
        roomId: String,
        authorPubkeyHex: String,
        dvaCid: String,
        e2eeContentKey: ByteArray? = null,
        keyEpoch: Long = 1L
    ): ByteArray {
        val isMocked = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) {
            location.isMock
        } else {
            @Suppress("DEPRECATION")
            location.isFromMockProvider
        }
        return SDNCoreNative.emitOpsecCot(
            uid = uid,
            cotType = "a-f-G-U-C",
            callsign = callsign,
            roomId = roomId,
            authorPubkeyHex = authorPubkeyHex,
            dvaCid = dvaCid,
            latDeg = location.latitude,
            lonDeg = location.longitude,
            haeM = location.altitude,
            speedMps = location.speed.toDouble(),
            courseDeg = location.bearing.toDouble(),
            timestampMs = location.time,
            opsecMode = opsecMode,
            h3Resolution = h3Resolution,
            locationIsSimulated = isMocked,
            privateRoomE2ee = privateRoomE2ee,
            syntheticOffsetLatDeg = syntheticOffsetLatDeg,
            syntheticOffsetLonDeg = syntheticOffsetLonDeg,
            e2eeContentKey = e2eeContentKey,
            keyEpoch = keyEpoch
        )
    }
}
