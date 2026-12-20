import CSDNCore
import Foundation

#if canImport(UserNotifications)
import UserNotifications
#endif

/// 100% offline on-device overflight & sensor-swath predictor + fail-closed OPSEC
/// GNSS $COT/$TRK publisher backed directly by native C++17 SDNCore.
///
/// Default OPSEC posture is strictly `SDNOpsecMode.localOnly` (zero bytes transmitted).
public final class OverflightEngine: @unchecked Sendable {
    public init() {}

    public func predictPasses(
        ommFrame: Data,
        snrFrame: Data? = nil,
        fallbackSwathHalfAngleDeg: Double = 0.0,
        observer: SDNObserver,
        startUnixMs: Int64,
        horizonSeconds: Double = 86_400.0,
        maxPasses: Int = 16
    ) throws -> [SDNOverflightPass] {
        var obs = sdn_observer_t(
            lat_deg: observer.latDeg,
            lon_deg: observer.lonDeg,
            alt_m: observer.altM,
            min_elevation_deg: observer.minElevationDeg
        )
        var rawPasses = [sdn_overflight_pass_t](repeating: sdn_overflight_pass_t(), count: maxPasses)
        var count: Int = 0

        try ommFrame.withUnsafeBytes { ommPtr in
            let snrBytes = snrFrame ?? Data()
            try snrBytes.withUnsafeBytes { snrPtr in
                try SDNCoreError.check(
                    sdn_overflight_predict(
                        ommPtr.bindMemory(to: UInt8.self).baseAddress,
                        ommFrame.count,
                        snrFrame != nil ? snrPtr.bindMemory(to: UInt8.self).baseAddress : nil,
                        snrFrame?.count ?? 0,
                        fallbackSwathHalfAngleDeg,
                        &obs,
                        startUnixMs,
                        horizonSeconds,
                        &rawPasses,
                        maxPasses,
                        &count
                    )
                )
            }
        }

        return (0..<count).map { idx in
            let p = rawPasses[idx]
            return SDNOverflightPass(
                noradCatId: p.norad_cat_id,
                objectName: fixedCString(p.object_name),
                aosUnixMs: p.aos_unix_ms,
                tcaUnixMs: p.tca_unix_ms,
                losUnixMs: p.los_unix_ms,
                maxElevationDeg: p.max_elevation_deg,
                aosAzimuthDeg: p.aos_azimuth_deg,
                tcaAzimuthDeg: p.tca_azimuth_deg,
                losAzimuthDeg: p.los_azimuth_deg,
                minSlantRangeKm: p.min_slant_range_km,
                minOffNadirDeg: p.min_off_nadir_deg,
                swathHit: p.swath_hit,
                swathAosUnixMs: p.swath_aos_unix_ms,
                swathLosUnixMs: p.swath_los_unix_ms
            )
        }
    }

    public func lookAngles(
        ommFrame: Data,
        snrFrame: Data? = nil,
        fallbackSwathHalfAngleDeg: Double = 0.0,
        observer: SDNObserver,
        epochUnixMs: Int64
    ) throws -> SDNLookAngles {
        var obs = sdn_observer_t(
            lat_deg: observer.latDeg,
            lon_deg: observer.lonDeg,
            alt_m: observer.altM,
            min_elevation_deg: observer.minElevationDeg
        )
        var out = sdn_look_angles_t()
        try ommFrame.withUnsafeBytes { ommPtr in
            let snrBytes = snrFrame ?? Data()
            try snrBytes.withUnsafeBytes { snrPtr in
                try SDNCoreError.check(
                    sdn_overflight_look_angles(
                        ommPtr.bindMemory(to: UInt8.self).baseAddress,
                        ommFrame.count,
                        snrFrame != nil ? snrPtr.bindMemory(to: UInt8.self).baseAddress : nil,
                        snrFrame?.count ?? 0,
                        fallbackSwathHalfAngleDeg,
                        &obs,
                        epochUnixMs,
                        &out
                    )
                )
            }
        }
        return SDNLookAngles(
            azimuthDeg: out.azimuth_deg,
            elevationDeg: out.elevation_deg,
            slantRangeKm: out.slant_range_km,
            rangeRateKmS: out.range_rate_km_s,
            offNadirDeg: out.off_nadir_deg,
            satLatDeg: out.sat_lat_deg,
            satLonDeg: out.sat_lon_deg,
            satAltKm: out.sat_alt_km,
            visible: out.visible,
            inSensorSwath: out.in_sensor_swath
        )
    }

    /// Emits an OPSEC-gated canonical SDS `$COT` live GNSS frame.
    /// Fails closed on `LOCAL_ONLY` or `EXACT` outside a private E2EE compartment.
    public func emitOpsecGatedCOT(
        uid: String,
        cotType: String = "a-f-G-U-C",
        callsign: String,
        roomId: String,
        authorPubkeyHex: String,
        deviceAttestationCid: String,
        latDeg: Double,
        lonDeg: Double,
        haeM: Double,
        ceM: Double = 5.0,
        leM: Double = 8.0,
        speedMps: Double = 0.0,
        courseDeg: Double = 0.0,
        timestampMs: Int64,
        mode: SDNOpsecMode = .localOnly,
        h3Resolution: UInt8 = 5,
        locationIsSimulated: Bool = false,
        privateRoomE2EE: Bool = false,
        syntheticOffsetLatDeg: Double = 0.0,
        syntheticOffsetLonDeg: Double = 0.0,
        e2eeContentKey32: Data? = nil,
        keyEpoch: UInt64 = 1
    ) throws -> Data {
        var out = sdn_buffer_t()
        let keyBytes = e2eeContentKey32 ?? Data()
        try uid.withCString { uidC in
            try cotType.withCString { typeC in
                try callsign.withCString { csC in
                    try roomId.withCString { roomC in
                        try authorPubkeyHex.withCString { authC in
                            try deviceAttestationCid.withCString { dvaC in
                                try keyBytes.withUnsafeBytes { keyPtr in
                                    var sample = sdn_gnss_sample_t()
                                    sample.uid = uidC
                                    sample.cot_type = typeC
                                    sample.callsign = csC
                                    sample.room_id = roomC
                                    sample.author_pubkey_hex = authC
                                    sample.device_attestation_cid = dvaC
                                    sample.lat_deg = latDeg
                                    sample.lon_deg = lonDeg
                                    sample.hae_m = haeM
                                    sample.ce_m = ceM
                                    sample.le_m = leM
                                    sample.speed_mps = speedMps
                                    sample.course_deg = courseDeg
                                    sample.timestamp_ms = timestampMs
                                    sample.opsec_mode = sdn_opsec_mode_t(rawValue: UInt32(mode.rawValue))
                                    sample.h3_resolution = h3Resolution
                                    sample.location_is_simulated = locationIsSimulated
                                    sample.private_room_e2ee = privateRoomE2EE
                                    sample.ephemeral_ttl_ms = 30_000
                                    sample.synthetic_offset_lat_deg = syntheticOffsetLatDeg
                                    sample.synthetic_offset_lon_deg = syntheticOffsetLonDeg
                                    sample.e2ee_content_key = e2eeContentKey32 != nil ? keyPtr.bindMemory(to: UInt8.self).baseAddress : nil
                                    sample.e2ee_content_key_len = e2eeContentKey32?.count ?? 0
                                    sample.key_epoch = keyEpoch
                                    try SDNCoreError.check(sdn_opsec_emit_cot(&sample, &out))
                                }
                            }
                        }
                    }
                }
            }
        }
        return consumeBuffer(&out)
    }

    #if os(iOS) && canImport(UserNotifications)
    /// Schedules 100% local OS overflight notifications (zero coordinates sent to any server).
    public func scheduleLocalPassAlerts(for pass: SDNOverflightPass) async throws {
        let center = UNUserNotificationCenter.current()
        let leadSeconds: [(String, Double)] = [("T-10m", 600), ("T-2m", 120)]
        for (tag, lead) in leadSeconds {
            let fireDate = Date(timeIntervalSince1970: Double(pass.aosUnixMs) / 1000.0 - lead)
            guard fireDate > Date() else { continue }
            let content = UNMutableNotificationContent()
            content.title = "\(pass.objectName) Overflight \(tag)"
            let swathNote = pass.swathHit ? " • ACTIVE SENSOR SWATH HIT" : ""
            content.body = String(
                format: "Max El %.1f° • Az %.0f°→%.0f° • Min Range %.0f km%@",
                pass.maxElevationDeg,
                pass.aosAzimuthDeg,
                pass.losAzimuthDeg,
                pass.minSlantRangeKm,
                swathNote
            )
            content.sound = .default
            let comps = Calendar.current.dateComponents([.year, .month, .day, .hour, .minute, .second], from: fireDate)
            let trigger = UNCalendarNotificationTrigger(dateMatching: comps, repeats: false)
            let req = UNNotificationRequest(identifier: "sdn-pass-\(pass.id)-\(tag)", content: content, trigger: trigger)
            try await center.add(req)
        }
    }
    #endif
}
