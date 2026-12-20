import CSDNCore
import Foundation

#if canImport(Contacts)
import Contacts
#endif
#if canImport(MultipeerConnectivity)
import MultipeerConnectivity
#endif
#if os(iOS) && canImport(CoreNFC)
import CoreNFC
#endif

/// Coordinates all 6 SDN identity sharing surfaces backed strictly by SDNCore:
/// 1. NameDrop / AirDrop / vCard 3.0 ($VCF verification-chain EMAIL aliases)
/// 2. Apple Wallet Pass payload (zero private keys)
/// 3. CoreNFC tap-to-share NDEF URI + binary TLV
/// 4. QR + X-Wing + 6-digit / 4-emoji SAS pairing
/// 5. Address Book Attestation ($ABA) sync & verification
/// 6. MultipeerConnectivity offline proximity mesh + One-Tap Signed Console Login
public final class IdentityShareCoordinator: NSObject, @unchecked Sendable {
    public static let multipeerServiceType = "sdn-ops-id"

    public override init() {
        super.init()
    }

    // MARK: - Surface 1: $EPM & vCard 3.0 ($VCF) / NameDrop / Contacts

    public func buildSignedEPM(
        dn: String,
        legalName: String,
        familyName: String,
        givenName: String,
        email: String,
        telephone: String,
        jobTitle: String,
        signingPubkeyHex: String,
        encryptionPubkeyHex: String,
        timestampSec: Int64,
        ed25519Seed: Data
    ) throws -> (epmFrame: Data, epmCid: String) {
        var outBuf = sdn_buffer_t()
        var cidBuf = [CChar](repeating: 0, count: 128)
        try dn.withCString { dnC in
            try legalName.withCString { orgC in
                try familyName.withCString { famC in
                    try givenName.withCString { givC in
                        try email.withCString { emC in
                            try telephone.withCString { telC in
                                try jobTitle.withCString { titleC in
                                    try signingPubkeyHex.withCString { sPubC in
                                        try encryptionPubkeyHex.withCString { ePubC in
                                            try "ed25519".withCString { sAlgC in
                                                try "x25519-ml-kem-768".withCString { eAlgC in
                                                    try ed25519Seed.withUnsafeBytes { seedPtr in
                                                        var input = sdn_epm_input_t()
                                                        input.dn = dnC
                                                        input.legal_name = orgC
                                                        input.family_name = famC
                                                        input.given_name = givC
                                                        input.email = emC
                                                        input.telephone = telC
                                                        input.job_title = titleC
                                                        input.signing_pubkey_hex = sPubC
                                                        input.signing_algorithm = sAlgC
                                                        input.encryption_pubkey_hex = ePubC
                                                        input.encryption_algorithm = eAlgC
                                                        input.signature_timestamp_sec = timestampSec
                                                        input.ed25519_seed = seedPtr.bindMemory(to: UInt8.self).baseAddress
                                                        try SDNCoreError.check(
                                                            sdn_epm_build_signed(&input, &outBuf, &cidBuf, cidBuf.count)
                                                        )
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
        let cid = cidBuf.withUnsafeBufferPointer { ptr in
            ptr.baseAddress.map { String(cString: $0) } ?? ""
        }
        return (consumeBuffer(&outBuf), cid)
    }

    public func exportVCard(
        epmFrame: Data,
        compact: Bool = false,
        byteBudget: UInt32 = 2048,
        universalLinkBase: String = "https://spaceaware.io/id"
    ) throws -> (vcfFrame: Data, vcardText: String) {
        var vcfBuf = sdn_buffer_t()
        var textBuf = sdn_buffer_t()
        try epmFrame.withUnsafeBytes { ptr in
            try universalLinkBase.withCString { baseC in
                try SDNCoreError.check(
                    sdn_epm_to_vcf(
                        ptr.bindMemory(to: UInt8.self).baseAddress,
                        epmFrame.count,
                        compact ? SDN_VCF_FORM_COMPACT : SDN_VCF_FORM_FULL,
                        byteBudget,
                        baseC,
                        &vcfBuf,
                        &textBuf
                    )
                )
            }
        }
        let vcfData = consumeBuffer(&vcfBuf)
        let textData = consumeBuffer(&textBuf)
        return (vcfData, String(decoding: textData, as: UTF8.self))
    }

    public func parseVCard(_ vcardText: String) throws -> SDNVCardParsed {
        let data = Data(vcardText.utf8)
        var parsed = sdn_vcf_parsed_t()
        try data.withUnsafeBytes { ptr in
            try SDNCoreError.check(
                sdn_vcf_parse_vcard(
                    ptr.bindMemory(to: CChar.self).baseAddress,
                    data.count,
                    &parsed
                )
            )
        }
        return SDNVCardParsed(
            fn: fixedCString(parsed.fn),
            org: fixedCString(parsed.org),
            email: fixedCString(parsed.email),
            tel: fixedCString(parsed.tel),
            signPubkeyHex: fixedCString(parsed.sign_pubkey_hex),
            encryptPubkeyHex: fixedCString(parsed.encrypt_pubkey_hex),
            epmSigHex: fixedCString(parsed.epm_sig_hex),
            epmTs: parsed.epm_ts,
            epmCid: fixedCString(parsed.epm_cid),
            universalLink: fixedCString(parsed.universal_link),
            cardSha256Hex: fixedCString(parsed.card_sha256_hex),
            carriesVerificationChain: parsed.carries_verification_chain,
            byteLength: parsed.byte_length
        )
    }

    #if canImport(Contacts)
    /// Builds a native Apple `CNMutableContact` carrying SDN §21 verification-chain
    /// email aliases so NameDrop and AirDrop preserve cryptographic identity without stripping.
    public func makeNameDropContact(from parsed: SDNVCardParsed) -> CNMutableContact {
        let contact = CNMutableContact()
        contact.givenName = parsed.fn
        contact.organizationName = parsed.org
        var emails: [CNLabeledValue<NSString>] = []
        if !parsed.email.isEmpty {
            emails.append(CNLabeledValue(label: CNLabelWork, value: parsed.email as NSString))
        }
        if !parsed.epmCid.isEmpty {
            emails.append(
                CNLabeledValue(label: "SDN EPM CID", value: "\(parsed.epmCid)@epmcid.spacedatanetwork.org" as NSString)
            )
        }
        contact.emailAddresses = emails
        if !parsed.universalLink.isEmpty {
            contact.urlAddresses = [CNLabeledValue(label: CNLabelURLAddressHomePage, value: parsed.universalLink as NSString)]
        }
        return contact
    }
    #endif

    // MARK: - Surface 2: Apple Wallet Pass Payload (Zero Private Keys)

    public func buildWalletPassPayload(epmFrame: Data, trustTier: UInt8) throws -> SDNWalletPass {
        var pass = sdn_wallet_pass_t()
        try epmFrame.withUnsafeBytes { ptr in
            try SDNCoreError.check(
                sdn_identity_wallet_pass(
                    ptr.bindMemory(to: UInt8.self).baseAddress,
                    epmFrame.count,
                    trustTier,
                    &pass
                )
            )
        }
        return SDNWalletPass(
            callsign: fixedCString(pass.callsign),
            organization: fixedCString(pass.organization),
            trustFingerprint: fixedCString(pass.trust_fingerprint),
            epmCid: fixedCString(pass.epm_cid),
            qrUri: fixedCString(pass.qr_uri),
            trustTier: pass.trust_tier
        )
    }

    // MARK: - Surface 3: CoreNFC NDEF Tap-to-Share

    public func encodeNFCHandshake(_ hs: SDNNFCHandshake) throws -> Data {
        var raw = sdn_nfc_handshake_t()
        copyIntoFixedCString(hs.epmCid, target: &raw.epm_cid)
        copyBytesIntoTuple(hs.epmFingerprint, target: &raw.epm_fingerprint)
        copyBytesIntoTuple(hs.ephemeralX25519Pub, target: &raw.ephemeral_x25519_pub)
        copyBytesIntoTuple(hs.inviteNonce, target: &raw.invite_nonce)
        copyBytesIntoTuple(hs.mlkemCommitment, target: &raw.mlkem_commitment)
        var out = sdn_buffer_t()
        try SDNCoreError.check(sdn_nfc_ndef_encode(&raw, &out))
        return consumeBuffer(&out)
    }

    public func decodeNFCHandshake(_ ndefBytes: Data) throws -> SDNNFCHandshake {
        var raw = sdn_nfc_handshake_t()
        try ndefBytes.withUnsafeBytes { ptr in
            try SDNCoreError.check(
                sdn_nfc_ndef_decode(
                    ptr.bindMemory(to: UInt8.self).baseAddress,
                    ndefBytes.count,
                    &raw
                )
            )
        }
        return SDNNFCHandshake(
            epmCid: fixedCString(raw.epm_cid),
            epmFingerprint: dataFromTuple(raw.epm_fingerprint),
            ephemeralX25519Pub: dataFromTuple(raw.ephemeral_x25519_pub),
            inviteNonce: dataFromTuple(raw.invite_nonce),
            mlkemCommitment: dataFromTuple(raw.mlkem_commitment)
        )
    }

    // MARK: - Surface 4: QR + X-Wing + SAS Pairing

    public func encodePairingURI(_ payload: SDNPairingPayload) throws -> (uri: String, sas: SDNSASCode) {
        var raw = sdn_pairing_payload_t()
        copyIntoFixedCString(payload.rootEpmCid, target: &raw.root_epm_cid)
        copyIntoFixedCString(payload.rootPubkeyHex, target: &raw.root_pubkey_hex)
        copyIntoFixedCString(payload.relayMultiaddr, target: &raw.relay_multiaddr)
        copyBytesIntoTuple(payload.ephemeralX25519Pub, target: &raw.ephemeral_x25519_pub)
        copyBytesIntoTuple(payload.mlkem768PubSha256, target: &raw.mlkem768_pub_sha256)
        copyBytesIntoTuple(payload.challengeNonce, target: &raw.challenge_nonce)
        raw.expires_at_ms = payload.expiresAtMs

        var out = sdn_buffer_t()
        var sas = sdn_sas_t()
        try SDNCoreError.check(sdn_pairing_encode_uri(&raw, &out, &sas))
        let uri = String(decoding: consumeBuffer(&out), as: UTF8.self)
        return (uri, SDNCoreBridge.mapSAS(sas))
    }

    public func decodePairingURI(_ uri: String) throws -> (payload: SDNPairingPayload, sas: SDNSASCode) {
        var raw = sdn_pairing_payload_t()
        var sas = sdn_sas_t()
        try uri.withCString { cstr in
            try SDNCoreError.check(sdn_pairing_decode_uri(cstr, &raw, &sas))
        }
        let payload = SDNPairingPayload(
            rootEpmCid: fixedCString(raw.root_epm_cid),
            rootPubkeyHex: fixedCString(raw.root_pubkey_hex),
            relayMultiaddr: fixedCString(raw.relay_multiaddr),
            ephemeralX25519Pub: dataFromTuple(raw.ephemeral_x25519_pub),
            mlkem768PubSha256: dataFromTuple(raw.mlkem768_pub_sha256),
            challengeNonce: dataFromTuple(raw.challenge_nonce),
            expiresAtMs: raw.expires_at_ms
        )
        return (payload, SDNCoreBridge.mapSAS(sas))
    }

    // MARK: - Surface 5: $ABA Address Book Attestation

    public func buildSignedABA(
        entryId: String,
        nodePeerId: String,
        epmFrame: Data,
        isPublic: Bool = false,
        createdAtMs: UInt64,
        updatedAtMs: UInt64,
        deleted: Bool = false,
        note: String = "",
        signerEd25519Seed: Data
    ) throws -> Data {
        var out = sdn_buffer_t()
        try entryId.withCString { eidC in
            try nodePeerId.withCString { pidC in
                try note.withCString { noteC in
                    try epmFrame.withUnsafeBytes { epmPtr in
                        try signerEd25519Seed.withUnsafeBytes { seedPtr in
                            try SDNCoreError.check(
                                sdn_aba_build_signed(
                                    eidC,
                                    pidC,
                                    epmPtr.bindMemory(to: UInt8.self).baseAddress,
                                    epmFrame.count,
                                    isPublic,
                                    createdAtMs,
                                    updatedAtMs,
                                    deleted,
                                    noteC,
                                    seedPtr.bindMemory(to: UInt8.self).baseAddress,
                                    &out
                                )
                            )
                        }
                    }
                }
            }
        }
        return consumeBuffer(&out)
    }

    public func verifyABA(_ abaFrame: Data) throws -> (digestOk: Bool, signatureOk: Bool) {
        var digestOk = false
        var sigOk = false
        try abaFrame.withUnsafeBytes { ptr in
            try SDNCoreError.check(
                sdn_aba_verify(
                    ptr.bindMemory(to: UInt8.self).baseAddress,
                    abaFrame.count,
                    &digestOk,
                    &sigOk
                )
            )
        }
        return (digestOk, sigOk)
    }

    // MARK: - Surface 6: One-Tap Signed Console Login Challenge Response

    public func signConsoleLogin(
        origin: String,
        challengeNonce32: Data,
        deviceId: String,
        dvaCid: String,
        signedAtMs: UInt64,
        deviceEd25519Seed32: Data
    ) throws -> SDNConsoleLoginResponse {
        guard challengeNonce32.count == 32, deviceEd25519Seed32.count == 32 else {
            throw SDNCoreError.status(SDN_ERR_INVALID_ARG.rawValue, "nonce and seed must be 32B")
        }
        var resp = sdn_console_login_response_t()
        try origin.withCString { origC in
            try deviceId.withCString { devC in
                try dvaCid.withCString { cidC in
                    try challengeNonce32.withUnsafeBytes { nonPtr in
                        try deviceEd25519Seed32.withUnsafeBytes { seedPtr in
                            try SDNCoreError.check(
                                sdn_console_login_sign(
                                    origC,
                                    nonPtr.bindMemory(to: UInt8.self).baseAddress,
                                    devC,
                                    cidC,
                                    signedAtMs,
                                    seedPtr.bindMemory(to: UInt8.self).baseAddress,
                                    &resp
                                )
                            )
                        }
                    }
                }
            }
        }
        return SDNConsoleLoginResponse(
            origin: fixedCString(resp.origin),
            deviceId: fixedCString(resp.device_id),
            dvaCid: fixedCString(resp.dva_cid),
            challengeNonce: dataFromTuple(resp.challenge_nonce),
            signedAtMs: resp.signed_at_ms,
            devicePubkey: dataFromTuple(resp.device_pubkey),
            signature: dataFromTuple(resp.signature)
        )
    }

    public func verifyConsoleLogin(
        _ resp: SDNConsoleLoginResponse,
        expectedOrigin: String,
        expectedNonce32: Data,
        nowUnixMs: UInt64,
        maxAgeMs: UInt64 = 60_000
    ) -> Bool {
        var raw = sdn_console_login_response_t()
        copyIntoFixedCString(resp.origin, target: &raw.origin)
        copyIntoFixedCString(resp.deviceId, target: &raw.device_id)
        copyIntoFixedCString(resp.dvaCid, target: &raw.dva_cid)
        copyBytesIntoTuple(resp.challengeNonce, target: &raw.challenge_nonce)
        raw.signed_at_ms = resp.signedAtMs
        copyBytesIntoTuple(resp.devicePubkey, target: &raw.device_pubkey)
        copyBytesIntoTuple(resp.signature, target: &raw.signature)
        return expectedOrigin.withCString { origC in
            expectedNonce32.withUnsafeBytes { nonPtr in
                sdn_console_login_verify(
                    &raw,
                    origC,
                    nonPtr.bindMemory(to: UInt8.self).baseAddress,
                    nowUnixMs,
                    maxAgeMs
                )
            }
        }
    }
}
