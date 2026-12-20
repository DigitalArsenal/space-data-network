# Space Data Network — Mobile Identity & Field Ops Companion (`mobile/`)

Native Apple (`iOS 17+` / `watchOS 10+` / `macOS 14+`) and Android (`API 31+`) companion apps sharing one C++17 `SDNCore` engine compiled directly against canonical `spacedatastandards.org` (`v1.360.0`) FlatBuffers schemas — **zero custom `.fbs`, zero JSON on wire/record payloads, zero duplicated crypto or astrodynamics in Swift or Kotlin**.

## Directory Structure

- `mobile/core/` — Shared C++17 `SDNCore` static/shared library (`include/sdn_core.h`):
  - **Device Delegation (`$DVA`) & Revocation:** Builds, verifies, and evaluates hardware enclave Trust Tier (Apple Secure Enclave / Android StrongBox = Tier 5; software/unattested strictly capped `<= 4`; revoked = `-1`, matching Go `internal/peers/dva.go` and `sdn-js` `evaluateDVATrustTier`), QR+X-Wing+SAS pairing URIs, and monotonic anti-rollback revocation.
  - **6-Surface Identity Sharing:** Canonical `$EPM` + vCard 3.0 (`$VCF` §21 `EMAIL` verification-chain aliases), Apple/Google Wallet pass payloads (zero private keys), NFC Forum NDEF URI + binary TLV (`org.spacedatanetwork:id`), mutual QR + 6-digit / 4-emoji SAS, `$ABA` address-book attestations, and one-tap signed console login challenge responses.
  - **100% Offline Overflight & Sensor-Swath Predictor:** Native C++17 J2-perturbed Keplerian propagator + WGS-84 ECEF/ENU + `$OMM` + `$SNR` FOV cone / rectangular / SAR annular swath intersection with two-stage bisection (`< 0.25 s` accuracy) — zero network egress.
  - **OPSEC-Gated Live GNSS `$COT` / `$TRK` Emitter:** Fail-closed disclosure gate (`LOCAL_ONLY` immutable default refuses external emission; `H3_COARSENED` quantizes + sets `ce_m`; `SYNTHETIC_OFFSET` applies deterministic session/theater offset; `EXACT_E2EE_COMPARTMENT` permitted strictly when `private_room_e2ee == true`, with AES-256-GCM inner `$COT` encryption) + kinematic anti-spoofing check.
  - **Zero-Knowledge Push Decryptor:** Decrypts self-contained `$ENC` + `$CHT` / `$ORD` AES-256-GCM push payloads locally so APNs / FCM / UnifiedPush relays never see plaintext.
- `mobile/ios/` — Native Apple Swift 6 / SwiftUI companion kit (`Package.swift`, `SDNCore.xcframework` build script `build-xcframework.sh`, `SecureEnclaveDVA`, `IdentityShareCoordinator`, `OverflightEngine`, `SkyCompassView`, `SDNNotificationService`, `SDNCompanionApp`).
- `mobile/android/` — Native Android Kotlin / Jetpack Compose companion app (`Gradle` + CMake/NDK JNI `libsdncore.so`, `StrongBoxDVA`, `IdentityShareManager` with NFC HCE `HostApduService`, `SDNMessagingService` FCM + `SDNUnifiedPushReceiver` UnifiedPush, `OverflightService`, `OpsecGnssPublisher`).

## Build & Cross-Runtime Parity Verification

```bash
# Full native C++17 + Apple XCFramework + Swift 6 + Android JNI + sdn-js/Go cross-runtime parity E2E:
node mobile/core/build-and-test.mjs

# Or via the sdn-js E2E gate:
node sdn-js/scripts/p2p-ops-mobile-parity.e2e.mjs
```
