package org.spacedatanetwork.companion.security

import android.os.Build
import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyProperties
import android.security.keystore.StrongBoxUnavailableException
import org.spacedatanetwork.companion.core.SDNCoreNative
import java.io.ByteArrayOutputStream
import java.security.KeyPairGenerator
import java.security.KeyStore
import java.security.spec.ECGenParameterSpec

/**
 * Provisions non-exportable Android StrongBox HSM P-256 keys with Android Key
 * Attestation X.509 certificate chains and issues/revokes canonical SDS `$DVA`
 * delegation certificates via `libsdncore.so`.
 *
 * Devices without StrongBox hardware fall back cleanly to TEE/software and are
 * strictly capped at Trust Tier <= 4 by SDNCore (matching Go `internal/peers/dva.go`).
 */
class StrongBoxDVA {
    data class HardwareAttestationBundle(
        val publicKeySpkiDer: ByteArray,
        val attestationChainDer: ByteArray,
        val isStrongBoxBacked: Boolean,
        val platform: Int,
        val attestationFormat: Int
    )

    fun provisionStrongBoxKey(alias: String, challengeNonce: ByteArray): HardwareAttestationBundle {
        val ks = KeyStore.getInstance("AndroidKeyStore").apply { load(null) }
        val kpg = KeyPairGenerator.getInstance(KeyProperties.KEY_ALGORITHM_EC, "AndroidKeyStore")

        var strongBoxBacked = false
        try {
            val spec = KeyGenParameterSpec.Builder(
                alias,
                KeyProperties.PURPOSE_SIGN or KeyProperties.PURPOSE_VERIFY
            )
                .setAlgorithmParameterSpec(ECGenParameterSpec("secp256r1"))
                .setDigests(KeyProperties.DIGEST_SHA256)
                .setAttestationChallenge(challengeNonce)
                .setUserAuthenticationRequired(false)
                .apply {
                    if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.P) {
                        setIsStrongBoxBacked(true)
                    }
                }
                .build()
            kpg.initialize(spec)
            kpg.generateKeyPair()
            strongBoxBacked = true
        } catch (_: StrongBoxUnavailableException) {
            val fallbackSpec = KeyGenParameterSpec.Builder(
                alias,
                KeyProperties.PURPOSE_SIGN or KeyProperties.PURPOSE_VERIFY
            )
                .setAlgorithmParameterSpec(ECGenParameterSpec("secp256r1"))
                .setDigests(KeyProperties.DIGEST_SHA256)
                .setAttestationChallenge(challengeNonce)
                .build()
            kpg.initialize(fallbackSpec)
            kpg.generateKeyPair()
            strongBoxBacked = false
        }

        val chain = ks.getCertificateChain(alias) ?: emptyArray()
        val derStream = ByteArrayOutputStream()
        for (cert in chain) {
            derStream.write(cert.encoded)
        }
        val pubDer = chain.firstOrNull()?.publicKey?.encoded ?: ByteArray(0)
        val hasChain = derStream.size() > 0

        return HardwareAttestationBundle(
            publicKeySpkiDer = pubDer,
            attestationChainDer = derStream.toByteArray(),
            isStrongBoxBacked = strongBoxBacked && hasChain,
            platform = if (strongBoxBacked && hasChain) {
                SDNCoreNative.PLATFORM_ANDROID_STRONGBOX
            } else {
                SDNCoreNative.PLATFORM_ANDROID_TEE
            },
            attestationFormat = if (hasChain) {
                SDNCoreNative.ATTEST_ANDROID_KEY_ATTEST_X509
            } else {
                SDNCoreNative.ATTEST_NONE
            }
        )
    }

    fun issueDelegation(
        delegationId: String,
        rootPubkeyHex: String,
        rootEpmCid: String,
        deviceId: String,
        deviceLabel: String,
        attestation: HardwareAttestationBundle,
        notBeforeMs: Long,
        notAfterMs: Long,
        delegatedSigningPub: ByteArray,
        delegatedEncryptionPub: ByteArray,
        attestationNonce: ByteArray,
        scopes: ByteArray,
        rootEd25519Seed: ByteArray,
        deviceEd25519Seed: ByteArray
    ): ByteArray {
        return SDNCoreNative.buildSignedDva(
            delegationId = delegationId,
            rootPubkeyHex = rootPubkeyHex,
            rootEpmCid = rootEpmCid,
            deviceId = deviceId,
            deviceLabel = deviceLabel,
            platform = attestation.platform,
            attestationFormat = attestation.attestationFormat,
            maxTrustTier = 5,
            notBeforeMs = notBeforeMs,
            notAfterMs = notAfterMs,
            revisionSeq = 1,
            delSignPub = delegatedSigningPub,
            delEncPub = delegatedEncryptionPub,
            hwP256Pub = attestation.publicKeySpkiDer,
            attestBlob = attestation.attestationChainDer,
            attestNonce = attestationNonce,
            scopes = scopes,
            rootEd25519Seed = rootEd25519Seed,
            deviceEd25519Seed = deviceEd25519Seed
        )
    }

    fun revokeImmediately(
        existingDvaFrame: ByteArray,
        revokedAtMs: Long,
        reason: String,
        rootEd25519Seed: ByteArray
    ): ByteArray = SDNCoreNative.revokeDva(existingDvaFrame, revokedAtMs, reason, rootEd25519Seed)

    fun evaluateTrustTier(dvaFrame: ByteArray, nowUnixMs: Long): Int =
        SDNCoreNative.evaluateDvaTrustTier(dvaFrame, nowUnixMs, true)
}
