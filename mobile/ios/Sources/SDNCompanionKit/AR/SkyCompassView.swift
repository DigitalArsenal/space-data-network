import Foundation

#if canImport(SwiftUI)
import SwiftUI

/// Live AR Sky Compass view driven by local `OverflightEngine.lookAngles` and
/// device IMU heading/pitch (zero network bytes; deep-links into SpaceAware-UI Ground Mode).
public struct SkyCompassView: View {
    public let objectName: String
    public let lookAngles: SDNLookAngles
    public let deviceHeadingDeg: Double
    public let devicePitchDeg: Double

    public init(
        objectName: String,
        lookAngles: SDNLookAngles,
        deviceHeadingDeg: Double = 0,
        devicePitchDeg: Double = 45
    ) {
        self.objectName = objectName
        self.lookAngles = lookAngles
        self.deviceHeadingDeg = deviceHeadingDeg
        self.devicePitchDeg = devicePitchDeg
    }

    private var relativeBearingDeg: Double {
        let diff = (lookAngles.azimuthDeg - deviceHeadingDeg + 540.0).truncatingRemainder(dividingBy: 360.0) - 180.0
        return diff
    }

    public var body: some View {
        VStack(spacing: 16) {
            Text(objectName)
                .font(.headline)
            ZStack {
                Circle()
                    .stroke(Color.secondary.opacity(0.35), lineWidth: 2)
                    .frame(width: 220, height: 220)
                Circle()
                    .stroke(Color.secondary.opacity(0.2), style: StrokeStyle(lineWidth: 1, dash: [4, 4]))
                    .frame(width: 110, height: 110)

                // Polar zenith projection: radius proportional to (90 - elevation) / 90
                let rNorm = max(0.0, min(1.0, (90.0 - max(0.0, lookAngles.elevationDeg)) / 90.0))
                let theta = relativeBearingDeg * Double.pi / 180.0
                let dx = CGFloat(sin(theta) * rNorm * 100.0)
                let dy = CGFloat(-cos(theta) * rNorm * 100.0)

                Circle()
                    .fill(lookAngles.inSensorSwath ? Color.orange : Color.cyan)
                    .frame(width: 16, height: 16)
                    .offset(x: dx, y: dy)
            }
            HStack(spacing: 20) {
                VStack {
                    Text("AZIMUTH").font(.caption2).foregroundStyle(.secondary)
                    Text(String(format: "%.1f°", lookAngles.azimuthDeg)).font(.monospacedDigit(.body)())
                }
                VStack {
                    Text("ELEVATION").font(.caption2).foregroundStyle(.secondary)
                    Text(String(format: "%.1f°", lookAngles.elevationDeg)).font(.monospacedDigit(.body)())
                }
                VStack {
                    Text("RANGE").font(.caption2).foregroundStyle(.secondary)
                    Text(String(format: "%.0f km", lookAngles.slantRangeKm)).font(.monospacedDigit(.body)())
                }
            }
            if lookAngles.inSensorSwath {
                Text("INSIDE ACTIVE SENSOR SWATH (Off-Nadir \(String(format: "%.1f°", lookAngles.offNadirDeg)))")
                    .font(.caption.bold())
                    .padding(.horizontal, 10)
                    .padding(.vertical, 4)
                    .background(Color.orange.opacity(0.2))
                    .clipShape(Capsule())
            }
        }
        .padding()
    }
}
#endif
