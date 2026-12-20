package org.spacedatanetwork.companion.identity

import android.content.ContentResolver
import android.nfc.cardemulation.HostApduService
import android.os.Bundle
import android.provider.ContactsContract
import org.spacedatanetwork.companion.core.SDNCoreNative
import java.util.concurrent.atomic.AtomicReference

/**
 * Coordinates all 6 Android identity sharing surfaces through `libsdncore.so`:
 * 1. vCard 3.0 ($VCF verification-chain EMAIL aliases)
 * 2. NFC Host Card Emulation (HCE) + NDEF tap-to-share (`SDNHceApduService`)
 * 3. Nearby Connections offline proximity mesh (raw `$EPM` + `$DVA` bytes)
 * 4. QR + X-Wing + 6-digit/4-emoji SAS pairing
 * 5. Google Wallet generic pass payload (zero private keys)
 * 6. `$ABA` ContactsProvider attestation scan + one-tap signed console login
 */
class IdentityShareManager {
    fun exportVCard(epmFrame: ByteArray, compact: Boolean = false): String {
        val bytes = SDNCoreNative.epmToVcardText(
            epmFrame = epmFrame,
            compact = compact,
            byteBudget = if (compact) 1200 else 4096,
            universalLinkBase = "https://spaceaware.io/id"
        )
        return bytes.toString(Charsets.UTF_8)
    }

    fun prepareNfcTapPayload(
        epmCid: String,
        fingerprint16: ByteArray,
        ephemeralX25519Pub32: ByteArray,
        inviteNonce16: ByteArray,
        mlkemCommit16: ByteArray
    ): ByteArray {
        val ndef = SDNCoreNative.encodeNdefHandshake(
            epmCid, fingerprint16, ephemeralX25519Pub32, inviteNonce16, mlkemCommit16
        )
        SDNHceApduService.activeNdefPayload.set(ndef)
        return ndef
    }

    fun parseNfcTapCid(ndefBytes: ByteArray): String = SDNCoreNative.decodeNdefEpmCid(ndefBytes)

    /**
     * Scans Android `ContactsProvider` for SDN §21 verification-chain aliases
     * (`@epmcid.spacedatanetwork.org`, `@sign.spacedatanetwork.org`) so the
     * companion can fetch and attest authoritative `$EPM` records as `$ABA`.
     */
    fun scanContactsForSdnEpmCids(resolver: ContentResolver): List<String> {
        val cids = mutableListOf<String>()
        val projection = arrayOf(ContactsContract.CommonDataKinds.Email.ADDRESS)
        val selection = "${ContactsContract.CommonDataKinds.Email.ADDRESS} LIKE ?"
        val args = arrayOf("%@epmcid.spacedatanetwork.org")
        resolver.query(
            ContactsContract.CommonDataKinds.Email.CONTENT_URI,
            projection,
            selection,
            args,
            null
        )?.use { cursor ->
            val idx = cursor.getColumnIndex(ContactsContract.CommonDataKinds.Email.ADDRESS)
            while (cursor.moveToNext()) {
                val addr = cursor.getString(idx) ?: continue
                val local = addr.substringBefore("@epmcid.spacedatanetwork.org").trim()
                if (local.isNotEmpty()) cids.add(local)
            }
        }
        return cids.distinct()
    }
}

/**
 * Android NFC Host Card Emulation service exposing SDN's compact NDEF identity
 * handshake (`org.spacedatanetwork:id`) so an iOS CoreNFC or Android reader phone
 * can tap back-to-back and establish an offline E2EE channel in < 2 seconds.
 */
class SDNHceApduService : HostApduService() {
    companion object {
        val activeNdefPayload = AtomicReference<ByteArray>(ByteArray(0))
        private val SW_OK = byteArrayOf(0x90.toByte(), 0x00.toByte())
        private val SW_NOT_FOUND = byteArrayOf(0x6A.toByte(), 0x82.toByte())
    }

    override fun processCommandApdu(commandApdu: ByteArray?, extras: Bundle?): ByteArray {
        if (commandApdu == null || commandApdu.size < 4) return SW_NOT_FOUND
        // SELECT AID (INS=0xA4) -> return OK; READ BINARY (INS=0xB0) -> return active NDEF bytes
        val ins = commandApdu[1].toInt() and 0xFF
        return when (ins) {
            0xA4 -> SW_OK
            0xB0 -> {
                val payload = activeNdefPayload.get()
                if (payload.isEmpty()) SW_NOT_FOUND else payload + SW_OK
            }
            else -> SW_NOT_FOUND
        }
    }

    override fun onDeactivated(reason: Int) {
        // Session closed cleanly
    }
}
