import Foundation

#if canImport(SwiftUI)
import SwiftUI

/// Observable companion state enforcing the OPSEC-first default (`localOnly`)
/// and exposing a one-tap beacon kill switch across all tabs.
@MainActor
public final class SDNCompanionModel: ObservableObject {
    @Published public var callsign: String = "SDN Operator"
    @Published public var trustTier: Int8 = 5
    @Published public var deviceId: String = "apple-se-device"
    @Published public var opsecMode: SDNOpsecMode = .localOnly
    @Published public var privateRoomE2EEActive: Bool = false
    @Published public var upcomingPasses: [SDNOverflightPass] = []
    @Published public var activeLookAngles: SDNLookAngles?
    @Published public var sasPreview: SDNSASCode?

    public init() {}

    public func emergencyKillBeacon() {
        opsecMode = .localOnly
    }
}

/// Clean 5-tab SwiftUI shell for the Apple iOS/macOS SDN Identity Companion App:
/// Identity, Share & Scan, Overflight & Sky, Live Ops & OPSEC Guard, Console Pairing.
public struct SDNCompanionRootView: View {
    @ObservedObject public var model: SDNCompanionModel

    public init(model: SDNCompanionModel) {
        self.model = model
    }

    public var body: some View {
        VStack(spacing: 0) {
            if model.opsecMode != .localOnly {
                HStack {
                    Image(systemName: "antenna.radiowaves.left.and.right")
                    Text("BEACON ACTIVE: \(model.opsecMode.label)")
                        .font(.caption.bold())
                    Spacer()
                    Button("KILL") {
                        model.emergencyKillBeacon()
                    }
                    .buttonStyle(.borderedProminent)
                    .tint(.red)
                    .controlSize(.small)
                }
                .padding(.horizontal, 12)
                .padding(.vertical, 8)
                .background(Color.orange.opacity(0.25))
            }

            TabView {
                identityTab
                    .tabItem { Label("Identity", systemImage: "person.badge.shield.checkmark") }
                shareTab
                    .tabItem { Label("Share", systemImage: "qrcode") }
                overflightTab
                    .tabItem { Label("Overflight", systemImage: "sparkles") }
                opsecTab
                    .tabItem { Label("Live Ops", systemImage: "location.slash") }
                pairingTab
                    .tabItem { Label("Console", systemImage: "laptopcomputer.and.iphone") }
            }
        }
    }

    private var identityTab: some View {
        Form {
            Section("Hardware-Attested Delegation ($DVA)") {
                LabeledContent("Callsign", value: model.callsign)
                LabeledContent("Device ID", value: model.deviceId)
                LabeledContent("Trust Tier", value: model.trustTier == 5 ? "Tier 5 (Secure Enclave)" : "Tier \(model.trustTier)")
            }
        }
    }

    private var shareTab: some View {
        Form {
            Section("6-Surface Identity Exchange") {
                Text("NameDrop / AirDrop vCard 3.0 ($VCF verification chain)")
                Text("Apple Wallet Pass (zero private keys)")
                Text("CoreNFC NDEF Tap-to-Share (offline <2s)")
                Text("Mutual QR + 6-Digit / 4-Emoji SAS")
                Text("Address Book Attestation ($ABA) Sync")
                Text("MultipeerConnectivity Proximity Mesh")
            }
        }
    }

    private var overflightTab: some View {
        VStack {
            if let lk = model.activeLookAngles {
                SkyCompassView(objectName: model.upcomingPasses.first?.objectName ?? "ISS (ZARYA)", lookAngles: lk)
            }
            List(model.upcomingPasses) { pass in
                VStack(alignment: .leading, spacing: 4) {
                    Text("\(pass.objectName) (NORAD \(pass.noradCatId))").font(.headline)
                    Text(
                        String(
                            format: "Max El %.1f° • Min Range %.0f km • Swath: %@",
                            pass.maxElevationDeg,
                            pass.minSlantRangeKm,
                            pass.swathHit ? "HIT" : "MISS"
                        )
                    )
                    .font(.caption)
                    .foregroundStyle(pass.swathHit ? .orange : .secondary)
                }
            }
        }
    }

    private var opsecTab: some View {
        Form {
            Section("OPSEC Location Disclosure Gate") {
                Picker("Disclosure Mode", selection: $model.opsecMode) {
                    ForEach(SDNOpsecMode.allCases) { mode in
                        Text(mode.label).tag(mode)
                    }
                }
                Toggle("Private E2EE Compartment Active", isOn: $model.privateRoomE2EEActive)
            }
        }
    }

    private var pairingTab: some View {
        Form {
            Section("One-Tap Console Sign-In & X-Wing Pairing") {
                if let sas = model.sasPreview {
                    LabeledContent("SAS 6-Digit", value: sas.numeric6)
                    LabeledContent("SAS Emoji", value: sas.emoji4)
                    LabeledContent("SAS Phonetic", value: sas.phonetic4)
                } else {
                    Text("Scan a SpaceAware-UI challenge QR to sign in with Secure Enclave biometrics.")
                }
            }
        }
    }
}
#endif
