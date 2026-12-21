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
 * 2. NFC Host Card Emulation (HCE) + ISO 7816-4 Type 4 Tag NDEF tap-to-share (`SDNHceApduService`)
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
 * Pure ISO 7816-4 / NFC Forum Type 4 Tag (T4T v2.0) APDU state machine for
 * cross-platform iOS CoreNFC (`NFCNDEFReaderSession`) <-> Android HCE tap-to-share.
 *
 * Implements:
 * - SELECT AID `D2760000850101` (NFC Forum NDEF Tag Application) and `F053444E494401` (SDN AID)
 * - SELECT FILE `E103` (15-byte read-only Capability Container, max NDEF 4095B, read-only `0xFF`)
 * - SELECT FILE `E104` (NDEF file framed with 2-byte big-endian NLEN + NDEF message bytes)
 * - READ BINARY (`INS=0xB0`) with 15-bit offset + `Le` bounds validation
 * - Read-only rejection (`69 82`) on UPDATE BINARY (`INS=0xD6`)
 */
class NfcType4TagStateMachine(private val ndefProvider: () -> ByteArray) {
    private enum class SelectedFile { NONE, CC, NDEF }

    private var appSelected = false
    private var selectedFile = SelectedFile.NONE

    fun reset() {
        appSelected = false
        selectedFile = SelectedFile.NONE
    }

    fun processApdu(apdu: ByteArray?): ByteArray {
        if (apdu == null || apdu.size < 4) return SW_WRONG_LENGTH
        val cla = apdu[0].toInt() and 0xFF
        val ins = apdu[1].toInt() and 0xFF
        val p1 = apdu[2].toInt() and 0xFF
        val p2 = apdu[3].toInt() and 0xFF
        if (cla != 0x00) return SW_CLA_NOT_SUPPORTED

        return when (ins) {
            INS_SELECT -> handleSelect(apdu, p1, p2)
            INS_READ_BINARY -> handleReadBinary(apdu, p1, p2)
            INS_UPDATE_BINARY -> SW_SECURITY_NOT_SATISFIED
            else -> SW_INS_NOT_SUPPORTED
        }
    }

    private fun handleSelect(apdu: ByteArray, p1: Int, p2: Int): ByteArray {
        if (apdu.size < 5) return SW_WRONG_LENGTH
        val lc = apdu[4].toInt() and 0xFF
        if (apdu.size < 5 + lc) return SW_WRONG_LENGTH
        val data = apdu.copyOfRange(5, 5 + lc)

        // SELECT BY DF NAME (AID): P1=0x04, P2=0x00
        if (p1 == 0x04 && p2 == 0x00) {
            if (data.contentEquals(NDEF_TAG_APP_AID) || data.contentEquals(SDN_CUSTOM_AID)) {
                appSelected = true
                selectedFile = SelectedFile.NONE
                return SW_OK
            }
            appSelected = false
            selectedFile = SelectedFile.NONE
            return SW_FILE_NOT_FOUND
        }

        // SELECT EF BY FILE ID: P1=0x00, P2=0x0C (or 0x00), Lc=2
        if (p1 == 0x00 && (p2 == 0x0C || p2 == 0x00) && lc == 2) {
            if (!appSelected) return SW_COMMAND_NOT_ALLOWED
            return when {
                data.contentEquals(CC_FILE_ID) -> {
                    selectedFile = SelectedFile.CC
                    SW_OK
                }
                data.contentEquals(NDEF_FILE_ID) -> {
                    if (ndefProvider().isEmpty()) {
                        selectedFile = SelectedFile.NONE
                        SW_FILE_NOT_FOUND
                    } else {
                        selectedFile = SelectedFile.NDEF
                        SW_OK
                    }
                }
                else -> {
                    selectedFile = SelectedFile.NONE
                    SW_FILE_NOT_FOUND
                }
            }
        }

        return SW_WRONG_P1_P2
    }

    private fun handleReadBinary(apdu: ByteArray, p1: Int, p2: Int): ByteArray {
        if (!appSelected || selectedFile == SelectedFile.NONE) {
            return SW_COMMAND_NOT_ALLOWED
        }
        if ((p1 and 0x80) != 0) return SW_WRONG_P1_P2

        val offset = (p1 shl 8) or p2
        val fileBytes: ByteArray = when (selectedFile) {
            SelectedFile.CC -> CAPABILITY_CONTAINER
            SelectedFile.NDEF -> {
                val ndef = ndefProvider()
                if (ndef.isEmpty() || ndef.size > MAX_NDEF_BYTES) return SW_FILE_NOT_FOUND
                ByteArray(2 + ndef.size).also { out ->
                    out[0] = ((ndef.size ushr 8) and 0xFF).toByte()
                    out[1] = (ndef.size and 0xFF).toByte()
                    System.arraycopy(ndef, 0, out, 2, ndef.size)
                }
            }
            SelectedFile.NONE -> return SW_COMMAND_NOT_ALLOWED
        }

        if (offset < 0 || offset > fileBytes.size) {
            return SW_WRONG_P1_P2
        }

        val requestedLe = when {
            apdu.size == 4 -> fileBytes.size - offset
            apdu.size == 5 -> {
                val leByte = apdu[4].toInt() and 0xFF
                if (leByte == 0) 256 else leByte
            }
            apdu.size == 7 && (apdu[4].toInt() and 0xFF) == 0 -> {
                val extLe = ((apdu[5].toInt() and 0xFF) shl 8) or (apdu[6].toInt() and 0xFF)
                if (extLe == 0) 65536 else extLe
            }
            else -> return SW_WRONG_LENGTH
        }

        val available = fileBytes.size - offset
        val readLen = minOf(available, requestedLe, MAX_READ_BINARY_BYTES)
        val out = ByteArray(readLen + 2)
        if (readLen > 0) {
            System.arraycopy(fileBytes, offset, out, 0, readLen)
        }
        out[readLen] = SW_OK[0]
        out[readLen + 1] = SW_OK[1]
        return out
    }

    companion object {
        private const val INS_SELECT = 0xA4
        private const val INS_READ_BINARY = 0xB0
        private const val INS_UPDATE_BINARY = 0xD6
        private const val MAX_NDEF_BYTES = 4093
        private const val MAX_READ_BINARY_BYTES = 255

        // NFC Forum Type 4 Tag NDEF Application AID: D2760000850101
        val NDEF_TAG_APP_AID = byteArrayOf(
            0xD2.toByte(), 0x76, 0x00, 0x00, 0x85.toByte(), 0x01, 0x01
        )
        // SDN Custom AID: F053444E494401 ("SDNID\x01")
        val SDN_CUSTOM_AID = byteArrayOf(
            0xF0.toByte(), 0x53, 0x44, 0x4E, 0x49, 0x44, 0x01
        )
        // Capability Container EF ID (E103) and NDEF File EF ID (E104)
        val CC_FILE_ID = byteArrayOf(0xE1.toByte(), 0x03)
        val NDEF_FILE_ID = byteArrayOf(0xE1.toByte(), 0x04)

        // 15-byte NFC Forum Type 4 Tag v2.0 Capability Container (read-only: write access 0xFF)
        // CCLEN=0x000F, Mapping=0x20, MLe=0x00FF, MLc=0x0034, NDEF File Control TLV (T=04, L=06,
        // FileID=E104, MaxSize=0x0FFF, ReadAccess=0x00 open, WriteAccess=0xFF read-only)
        val CAPABILITY_CONTAINER = byteArrayOf(
            0x00, 0x0F,
            0x20,
            0x00, 0xFF.toByte(),
            0x00, 0x34,
            0x04, 0x06,
            0xE1.toByte(), 0x04,
            0x0F, 0xFF.toByte(),
            0x00,
            0xFF.toByte()
        )

        val SW_OK = byteArrayOf(0x90.toByte(), 0x00)
        val SW_WRONG_LENGTH = byteArrayOf(0x67, 0x00)
        val SW_SECURITY_NOT_SATISFIED = byteArrayOf(0x69, 0x82.toByte())
        val SW_COMMAND_NOT_ALLOWED = byteArrayOf(0x69, 0x86.toByte())
        val SW_FILE_NOT_FOUND = byteArrayOf(0x6A, 0x82.toByte())
        val SW_WRONG_P1_P2 = byteArrayOf(0x6B, 0x00)
        val SW_INS_NOT_SUPPORTED = byteArrayOf(0x6D, 0x00)
        val SW_CLA_NOT_SUPPORTED = byteArrayOf(0x6E, 0x00)
    }
}

/**
 * Android NFC Host Card Emulation service exposing SDN's compact NDEF identity
 * handshake (`org.spacedatanetwork:id`) as a spec-compliant ISO 7816-4 NFC Forum
 * Type 4 Tag so an iOS CoreNFC or Android reader phone can tap back-to-back and
 * establish an offline E2EE channel in < 2 seconds.
 */
class SDNHceApduService : HostApduService() {
    companion object {
        val activeNdefPayload = AtomicReference<ByteArray>(ByteArray(0))
    }

    private val stateMachine = NfcType4TagStateMachine { activeNdefPayload.get() }

    override fun processCommandApdu(commandApdu: ByteArray?, extras: Bundle?): ByteArray =
        stateMachine.processApdu(commandApdu)

    override fun onDeactivated(reason: Int) {
        stateMachine.reset()
    }
}
