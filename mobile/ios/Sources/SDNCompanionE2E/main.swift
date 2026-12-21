import CSDNCore
import Foundation
import SDNCompanionKit

func expect(_ condition: Bool, _ message: String) {
    if !condition {
        fputs("[Swift E2E FAIL] \(message)\n", stderr)
        exit(1)
    }
}

func hex(_ data: Data) -> String {
    data.map { String(format: "%02x", $0) }.joined()
}

do {
    let rootSeed = Data((0..<32).map { UInt8(0x10 + $0) })
    let devSeed = Data((0..<32).map { UInt8(0x50 + $0) })
    let rootPub = try SDNCoreBridge.ed25519PublicKey(seed32: rootSeed)
    let devPub = try SDNCoreBridge.ed25519PublicKey(seed32: devSeed)
    let encPub = try SDNCoreBridge.x25519PublicKey(priv32: devSeed)
    let hwP256 = Data([0x04] + (1..<65).map { UInt8(0xA0 + ($0 & 0x3F)) })
    let attestBlob = Data((0..<48).map { UInt8(0xC0 + $0) })
    let nonce = Data((0..<32).map { UInt8(0x30 + $0) })
    let nowMs: UInt64 = 1_797_772_800_000

    // 1. SecureEnclaveDVA Tier 5, Software Tier 4 cap, instant revocation + rollback block
    let dvaManager = SecureEnclaveDVA()
    let hwFrame = try dvaManager.buildDelegationCertificate(
        delegationId: "swift-se-001",
        rootPubkeyHex: hex(rootPub),
        rootEpmCid: "bafkreirootepmcid0001",
        deviceId: "iphone-17-pro-swift",
        deviceLabel: "iPhone 17 Pro",
        platform: SDN_DVA_PLATFORM_APPLE_SECURE_ENCLAVE,
        attestationFormat: SDN_DVA_ATTEST_APPLE_APP_ATTEST_CBOR,
        maxTrustTier: 5,
        notBeforeMs: nowMs - 60_000,
        notAfterMs: nowMs + 86_400_000 * 90,
        revisionSeq: 1,
        delegatedSigningPub: devPub,
        delegatedEncryptionPub: encPub,
        hardwareP256Pub: hwP256,
        attestationBlob: attestBlob,
        attestationNonce: nonce,
        scopes: [1, 4, 6],
        rootEd25519Seed: rootSeed,
        deviceEd25519Seed: devSeed
    )
    let evalHw = try dvaManager.applyToRegistry(dvaFrame: hwFrame, nowUnixMs: nowMs)
    // Phase 0 (#3370 / T-07): unverified raw attestation blob must fail closed to Tier 4.
    expect(!evalHw.hardwareAttested && evalHw.effectiveMaxTrustTier == 4, "Unverified raw DVA blob must fail closed to Tier 4")

    let revFrame = try dvaManager.revokeDevice(
        existingDvaFrame: hwFrame,
        revokedAtMs: nowMs + 10_000,
        reason: "DEVICE_LOST",
        rootEd25519Seed: rootSeed
    )
    let evalRev = try dvaManager.applyToRegistry(dvaFrame: revFrame, nowUnixMs: nowMs + 10_000)
    expect(evalRev.revoked && evalRev.effectiveMaxTrustTier == -1, "Revoked DVA must be Tier -1")

    var staleBlocked = false
    do {
        _ = try dvaManager.applyToRegistry(dvaFrame: hwFrame, nowUnixMs: nowMs + 11_000)
    } catch let err as SDNCoreError {
        staleBlocked = (err.code == SDN_ERR_STALE_REVISION.rawValue)
    }
    expect(staleBlocked, "Rollback of revoked DVA must be blocked")

    // 2. 6-Surface IdentityShareCoordinator ($EPM, $VCF, Wallet, NFC NDEF, QR+SAS, $ABA, Console Login)
    let share = IdentityShareCoordinator()
    let (epmFrame, epmCid) = try share.buildSignedEPM(
        dn: "Cmdr. Vega",
        legalName: "Orbital Watch Detachment",
        familyName: "Vega",
        givenName: "Elena",
        email: "vega@ops.example",
        telephone: "+1-555-0199",
        jobTitle: "Flight Dynamics Lead",
        signingPubkeyHex: hex(rootPub),
        encryptionPubkeyHex: hex(encPub),
        timestampSec: 1_797_772_800,
        ed25519Seed: rootSeed
    )
    let (_, vcardText) = try share.exportVCard(epmFrame: epmFrame)
    let parsedCard = try share.parseVCard(vcardText)
    expect(parsedCard.carriesVerificationChain && parsedCard.epmCid == epmCid, "vCard verification chain roundtrip")

    let wallet = try share.buildWalletPassPayload(epmFrame: epmFrame, trustTier: 5)
    expect(wallet.epmCid == epmCid && wallet.trustTier == 5, "Wallet pass payload")

    let ndefBytes = try share.encodeNFCHandshake(
        SDNNFCHandshake(
            epmCid: epmCid,
            epmFingerprint: Data(repeating: 0x42, count: 16),
            ephemeralX25519Pub: encPub,
            inviteNonce: Data(repeating: 0x24, count: 16),
            mlkemCommitment: Data(repeating: 0x99, count: 16)
        )
    )
    let decodedNdef = try share.decodeNFCHandshake(ndefBytes)
    expect(decodedNdef.epmCid == epmCid && decodedNdef.ephemeralX25519Pub == encPub, "NFC NDEF roundtrip")

    let (pairUri, sasA) = try share.encodePairingURI(
        SDNPairingPayload(
            rootEpmCid: epmCid,
            rootPubkeyHex: hex(rootPub),
            relayMultiaddr: "/dns4/sdn.spaceaware.io/tcp/443/wss",
            ephemeralX25519Pub: encPub,
            mlkem768PubSha256: rootPub,
            challengeNonce: nonce,
            expiresAtMs: nowMs + 300_000
        )
    )
    let (_, sasB) = try share.decodePairingURI(pairUri)
    expect(sasA.numeric6 == sasB.numeric6 && sasA.emoji4 == sasB.emoji4, "QR+SAS pairing roundtrip")

    let abaFrame = try share.buildSignedABA(
        entryId: "entry-swift-01",
        nodePeerId: "12D3KooWSwiftCompanion",
        epmFrame: epmFrame,
        createdAtMs: nowMs,
        updatedAtMs: nowMs,
        signerEd25519Seed: devSeed
    )
    let (abaDigest, abaSig) = try share.verifyABA(abaFrame)
    expect(abaDigest && abaSig, "$ABA attestation verify")

    let dvaCid = try SDNCoreBridge.cidv1RawSha256(hwFrame)
    let loginResp = try share.signConsoleLogin(
        origin: "https://spaceaware.io",
        challengeNonce32: nonce,
        deviceId: "iphone-17-pro-swift",
        dvaCid: dvaCid,
        signedAtMs: nowMs,
        deviceEd25519Seed32: devSeed
    )
    expect(
        share.verifyConsoleLogin(
            loginResp,
            expectedOrigin: "https://spaceaware.io",
            expectedNonce32: nonce,
            nowUnixMs: nowMs + 2_000
        ),
        "One-tap console login verify"
    )

    // 3. OPSEC-Gated Live GNSS + Zero-Knowledge Push Processor
    let overflight = OverflightEngine()
    var localBlocked = false
    do {
        _ = try overflight.emitOpsecGatedCOT(
            uid: "ios-op-1",
            callsign: "VEGA-IOS",
            roomId: "ops-room",
            authorPubkeyHex: hex(rootPub),
            deviceAttestationCid: dvaCid,
            latDeg: 38.8977,
            lonDeg: -77.0365,
            haeM: 30.0,
            timestampMs: Int64(nowMs),
            mode: .localOnly
        )
    } catch let err as SDNCoreError {
        localBlocked = (err.code == SDN_ERR_OPSEC_LOCAL_ONLY.rawValue)
    }
    expect(localBlocked, "Swift OverflightEngine must refuse LOCAL_ONLY external emission")

    let h3Cot = try overflight.emitOpsecGatedCOT(
        uid: "ios-op-1",
        callsign: "VEGA-IOS",
        roomId: "ops-room",
        authorPubkeyHex: hex(rootPub),
        deviceAttestationCid: dvaCid,
        latDeg: 38.8977,
        lonDeg: -77.0365,
        haeM: 30.0,
        timestampMs: Int64(nowMs),
        mode: .h3Coarsened,
        h3Resolution: 5
    )
    expect(h3Cot.count > 12, "H3_COARSENED $COT emitted")

    let roomKey = Data((0..<32).map { UInt8(0x77 ^ $0) })
    let nonce12 = Data((0..<12).map { UInt8(0x99 ^ $0) })
    let encPush = try SDNCoreBridge.encryptPushChat(
        messageId: "ios-msg-1",
        roomId: "ops-room",
        authorPubkeyHex: hex(rootPub),
        text: "Zero-knowledge APNs verification",
        keyEpoch: 1,
        lamportClock: 7,
        createdAtMs: nowMs,
        contentKey32: roomKey,
        nonce12: nonce12
    )
    let pushProc = SDNZeroKnowledgePushProcessor()
    let preview = try pushProc.processOpaquePayload(
        ciphertextBase64: encPush.base64EncodedString(),
        roomContentKey32: roomKey
    )
    expect(preview.body == "Zero-knowledge APNs verification", "Zero-knowledge push decrypt in Swift")

    // 4. Phase E (#3361): 30-day TTL local peer $EPM CID cache + binary persistence + pin-exempt +31d sweep
    let cacheFile = FileManager.default.temporaryDirectory
        .appendingPathComponent("sdn-swift-epm-cache-\(UUID().uuidString).bin").path
    defer { try? FileManager.default.removeItem(atPath: cacheFile) }
    do {
        let cache = try SDNPeerEPMCache(storagePath: cacheFile)
        let unpinned = try cache.put(
            peerId: "16Uiu2HAmSwiftUnpinned",
            epmFrame: epmFrame,
            revisionSeq: 3,
            nowUnixMs: nowMs,
            pinned: false
        )
        let pinned = try cache.put(
            peerId: "16Uiu2HAmSwiftPinned",
            epmFrame: epmFrame,
            revisionSeq: 1,
            nowUnixMs: nowMs,
            pinned: true
        )
        expect(unpinned.epmCid == epmCid && pinned.pinned && cache.count == 2, "Swift peer $EPM cache put")

        // Anti-rollback check
        var rollbackBlocked = false
        do {
            _ = try cache.put(
                peerId: "16Uiu2HAmSwiftUnpinned",
                epmFrame: epmFrame,
                revisionSeq: 2,
                nowUnixMs: nowMs + 1_000,
                pinned: false
            )
        } catch let err as SDNCoreError {
            rollbackBlocked = (err.code == SDN_ERR_STALE_REVISION.rawValue)
        }
        expect(rollbackBlocked, "Swift peer $EPM cache anti-rollback")
    }
    let reopened = try SDNPeerEPMCache(storagePath: cacheFile)
    expect(reopened.count == 2, "Swift peer $EPM cache persisted binary reopen")
    let plus31d = nowMs + (31 * 24 * 60 * 60 * 1_000)
    let evicted = try reopened.sweep(nowUnixMs: plus31d)
    expect(evicted == 1 && reopened.count == 1, "Swift peer $EPM cache +31d pin-exempt sweep")
    let restored = try reopened.get(peerId: "16Uiu2HAmSwiftPinned", nowUnixMs: plus31d)
    expect(restored.entry.pinned && restored.epmFrame == epmFrame, "Swift pinned peer $EPM survives +31d")

    print("[PASS] Swift 6 SDNCompanionKit + CSDNCore E2E passed (SAS=\(sasA.numeric6), DVA fail-closed Tier 4/Revoked, 6-surface identity, OPSEC gate, ZK push, 30d $EPM cache)")
} catch {
    fputs("[Swift E2E ERROR] \(error)\n", stderr)
    exit(1)
}
