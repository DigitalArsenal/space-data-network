import CSDNCore
import Foundation
import Security

#if canImport(DeviceCheck)
import DeviceCheck
#endif

/// Manages hardware-bound Apple Secure Enclave P-256 keys, DCAppAttestService
/// attestation evidence, and canonical SDS $DVA device delegation & instant
/// monotonic revocation via SDNCore.
public final class SecureEnclaveDVA: @unchecked Sendable {
    public struct HardwareKeyMaterial: Sendable {
        public let publicKeyX963: Data
        public let isSecureEnclaveBacked: Bool
        public let attestationBlob: Data
        public let attestationFormat: sdn_dva_attestation_format_t
        public let platform: sdn_dva_platform_t
    }

    private let registry: OpaquePointer
    private let lock = NSLock()

    public init() {
        self.registry = sdn_dva_registry_create()
    }

    deinit {
        sdn_dva_registry_destroy(registry)
    }

    /// Generates (or retrieves) a non-exportable P-256 key inside the Apple Secure Enclave
    /// gated by biometry/devicePasscode (`SecAccessControlCreateWithFlags`).
    /// On Simulator or macOS hosts without Secure Enclave, clearly marks `isSecureEnclaveBacked = false`
    /// so SDNCore strictly caps effective trust tier at <= 4.
    public func provisionHardwareKey(tag: String, challengeNonce: Data) async throws -> HardwareKeyMaterial {
        #if os(iOS) && !targetEnvironment(simulator)
        var accessError: Unmanaged<CFError>?
        guard let accessControl = SecAccessControlCreateWithFlags(
            kCFAllocatorDefault,
            kSecAttrAccessibleWhenUnlockedThisDeviceOnly,
            [.privateKeyUsage, .biometryCurrentSet],
            &accessError
        ) else {
            throw SDNCoreError.status(SDN_ERR_INTERNAL.rawValue, "SecAccessControlCreateWithFlags failed")
        }

        let tagData = Data(tag.utf8)
        let attributes: [String: Any] = [
            kSecAttrKeyType as String: kSecAttrKeyTypeECSECPrimeRandom,
            kSecAttrKeySizeInBits as String: 256,
            kSecAttrTokenID as String: kSecAttrTokenIDSecureEnclave,
            kSecPrivateKeyAttrs as String: [
                kSecAttrIsPermanent as String: true,
                kSecAttrApplicationTag as String: tagData,
                kSecAttrAccessControl as String: accessControl,
            ],
        ]

        var keyError: Unmanaged<CFError>?
        guard let privateKey = SecKeyCreateRandomKey(attributes as CFDictionary, &keyError),
              let publicKey = SecKeyCopyPublicKey(privateKey),
              let pubData = SecKeyCopyExternalRepresentation(publicKey, &keyError) as Data? else {
            throw SDNCoreError.status(SDN_ERR_INTERNAL.rawValue, "Secure Enclave key generation failed")
        }

        var attestation = Data()
        #if canImport(DeviceCheck)
        if DCAppAttestService.shared.isSupported {
            let keyId = try await DCAppAttestService.shared.generateKey()
            var clientHash = Data(count: 32)
            try challengeNonce.withUnsafeBytes { src in
                try clientHash.withUnsafeMutableBytes { dst in
                    try SDNCoreError.check(
                        sdn_sha256(
                            src.bindMemory(to: UInt8.self).baseAddress,
                            challengeNonce.count,
                            dst.bindMemory(to: UInt8.self).baseAddress
                        )
                    )
                }
            }
            attestation = try await DCAppAttestService.shared.attestKey(keyId, clientDataHash: clientHash)
        }
        #endif

        let hasAttest = !attestation.isEmpty
        return HardwareKeyMaterial(
            publicKeyX963: pubData,
            isSecureEnclaveBacked: hasAttest,
            attestationBlob: attestation,
            attestationFormat: hasAttest ? SDN_DVA_ATTEST_APPLE_APP_ATTEST_CBOR : SDN_DVA_ATTEST_NONE,
            platform: hasAttest ? SDN_DVA_PLATFORM_APPLE_SECURE_ENCLAVE : SDN_DVA_PLATFORM_SOFTWARE
        )
        #else
        // Simulator / macOS development path: never falsely claim hardware attestation unless supplied
        return HardwareKeyMaterial(
            publicKeyX963: Data(),
            isSecureEnclaveBacked: false,
            attestationBlob: Data(),
            attestationFormat: SDN_DVA_ATTEST_NONE,
            platform: SDN_DVA_PLATFORM_SOFTWARE
        )
        #endif
    }

    /// Issues a signed canonical SDS `$DVA` certificate delegating device subkeys
    /// without storing the root BIP-39 mnemonic on the phone.
    public func buildDelegationCertificate(
        delegationId: String,
        rootPubkeyHex: String,
        rootEpmCid: String,
        deviceId: String,
        deviceLabel: String,
        platform: sdn_dva_platform_t,
        attestationFormat: sdn_dva_attestation_format_t,
        maxTrustTier: UInt8 = 5,
        notBeforeMs: UInt64,
        notAfterMs: UInt64,
        revisionSeq: UInt32 = 1,
        delegatedSigningPub: Data,
        delegatedEncryptionPub: Data,
        hardwareP256Pub: Data,
        attestationBlob: Data,
        attestationNonce: Data,
        scopes: [UInt8],
        rootEd25519Seed: Data,
        deviceEd25519Seed: Data
    ) throws -> Data {
        var out = sdn_buffer_t()
        try delegationId.withCString { delC in
            try rootPubkeyHex.withCString { rootHexC in
                try rootEpmCid.withCString { epmCidC in
                    try deviceId.withCString { devIdC in
                        try deviceLabel.withCString { devLblC in
                            try "ed25519".withCString { signAlgC in
                                try "x25519-ml-kem-768".withCString { encAlgC in
                                    try delegatedSigningPub.withUnsafeBytes { dsPtr in
                                        try delegatedEncryptionPub.withUnsafeBytes { dePtr in
                                            try hardwareP256Pub.withUnsafeBytes { hwPtr in
                                                try attestationBlob.withUnsafeBytes { attPtr in
                                                    try attestationNonce.withUnsafeBytes { nonPtr in
                                                        try scopes.withUnsafeBytes { scPtr in
                                                            try rootEd25519Seed.withUnsafeBytes { rSeed in
                                                                try deviceEd25519Seed.withUnsafeBytes { dSeed in
                                                                    var params = sdn_dva_build_params_t()
                                                                    params.delegation_id = delC
                                                                    params.root_pubkey_hex = rootHexC
                                                                    params.root_epm_cid = epmCidC
                                                                    params.device_id = devIdC
                                                                    params.device_label = devLblC
                                                                    params.platform = platform
                                                                    params.attestation_format = attestationFormat
                                                                    params.signing_algorithm = signAlgC
                                                                    params.encryption_algorithm = encAlgC
                                                                    params.root_signature_algorithm = signAlgC
                                                                    params.max_trust_tier = maxTrustTier
                                                                    params.not_before_ms = notBeforeMs
                                                                    params.not_after_ms = notAfterMs
                                                                    params.revision_seq = revisionSeq
                                                                    params.delegated_signing_pubkey = dsPtr.bindMemory(to: UInt8.self).baseAddress
                                                                    params.delegated_signing_pubkey_len = delegatedSigningPub.count
                                                                    params.delegated_encryption_pubkey = dePtr.bindMemory(to: UInt8.self).baseAddress
                                                                    params.delegated_encryption_pubkey_len = delegatedEncryptionPub.count
                                                                    params.hardware_p256_pubkey = hwPtr.bindMemory(to: UInt8.self).baseAddress
                                                                    params.hardware_p256_pubkey_len = hardwareP256Pub.count
                                                                    params.attestation_blob = attPtr.bindMemory(to: UInt8.self).baseAddress
                                                                    params.attestation_blob_len = attestationBlob.count
                                                                    params.attestation_nonce = nonPtr.bindMemory(to: UInt8.self).baseAddress
                                                                    params.attestation_nonce_len = attestationNonce.count
                                                                    params.allowed_scopes = scPtr.bindMemory(to: UInt8.self).baseAddress
                                                                    params.allowed_scopes_len = scopes.count
                                                                    params.root_ed25519_seed = rSeed.bindMemory(to: UInt8.self).baseAddress
                                                                    params.device_ed25519_seed = dSeed.bindMemory(to: UInt8.self).baseAddress
                                                                    try SDNCoreError.check(sdn_dva_build_signed(&params, &out))
                                                                }
                                                            }
                                                        }
                                                    }
                                                }
                                            }
                                        }
                                    }
                                }
                            }
                        }
                    }
                }
            }
        }
        return consumeBuffer(&out)
    }

    /// Instantly revokes a lost/compromised phone by incrementing REVISION_SEQ
    /// and signing `REVOKED=true` with the root key without rotating the root identity.
    public func revokeDevice(
        existingDvaFrame: Data,
        revokedAtMs: UInt64,
        reason: String,
        rootEd25519Seed: Data
    ) throws -> Data {
        var out = sdn_buffer_t()
        try existingDvaFrame.withUnsafeBytes { framePtr in
            try rootEd25519Seed.withUnsafeBytes { seedPtr in
                try reason.withCString { reasonC in
                    try SDNCoreError.check(
                        sdn_dva_revoke(
                            framePtr.bindMemory(to: UInt8.self).baseAddress,
                            existingDvaFrame.count,
                            revokedAtMs,
                            reasonC,
                            seedPtr.bindMemory(to: UInt8.self).baseAddress,
                            &out
                        )
                    )
                }
            }
        }
        return consumeBuffer(&out)
    }

    /// Applies a `$DVA` certificate into the monotonic revision registry (blocking rollback).
    public func applyToRegistry(dvaFrame: Data, nowUnixMs: UInt64) throws -> SDNDVAEvaluation {
        lock.lock()
        defer { lock.unlock() }
        var ev = sdn_dva_eval_t()
        try dvaFrame.withUnsafeBytes { ptr in
            try SDNCoreError.check(
                sdn_dva_registry_apply(
                    registry,
                    ptr.bindMemory(to: UInt8.self).baseAddress,
                    dvaFrame.count,
                    nowUnixMs,
                    true,
                    &ev
                )
            )
        }
        return SDNCoreBridge.mapEval(ev)
    }
}
