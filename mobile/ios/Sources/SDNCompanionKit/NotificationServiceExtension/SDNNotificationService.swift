import Foundation

#if canImport(UserNotifications)
import UserNotifications
#endif

/// Stateless, low-memory (< 24 MB) zero-knowledge push payload processor shared
/// between the iOS `UNNotificationServiceExtension` and in-app background fetch.
///
/// APNs relays carry ONLY opaque base64-encoded canonical SDS `$ENC + $CHT/$ORD`
/// ciphertext bytes (`sdn_cipher_b64`). Plaintext is decrypted exclusively inside
/// the device enclave/extension via C++17 `SDNCoreBridge.decryptPush`.
public struct SDNZeroKnowledgePushProcessor: Sendable {
    public init() {}

    public func processOpaquePayload(
        ciphertextBase64: String,
        roomContentKey32: Data
    ) throws -> SDNPushPreview {
        guard let wireBytes = Data(base64Encoded: ciphertextBase64) else {
            throw SDNCoreError.status(-2, "invalid base64 ciphertext in push payload")
        }
        return try SDNCoreBridge.decryptPush(encryptedFrame: wireBytes, contentKey32: roomContentKey32)
    }
}

#if os(iOS) && canImport(UserNotifications)
/// Apple iOS Notification Service Extension decrypting zero-knowledge `$ENC` +
/// `$CHT`/`$ORD` frames locally before the OS displays the notification banner.
open class SDNNotificationService: UNNotificationServiceExtension {
    private var contentHandler: ((UNNotificationContent) -> Void)?
    private var bestAttemptContent: UNMutableNotificationContent?
    private let processor = SDNZeroKnowledgePushProcessor()

    /// Subclasses or app-group Keychain provider supply the active room content key
    /// unlocked from `kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly` App Group Keychain.
    open func lookupRoomContentKey(roomId: String, keyEpoch: UInt64) -> Data? {
        return nil
    }

    open override func didReceive(
        _ request: UNNotificationRequest,
        withContentHandler contentHandler: @escaping (UNNotificationContent) -> Void
    ) {
        self.contentHandler = contentHandler
        let mutable = (request.content.mutableCopy() as? UNMutableNotificationContent) ?? UNMutableNotificationContent()
        self.bestAttemptContent = mutable

        let userInfo = request.content.userInfo
        guard let cipherB64 = userInfo["sdn_cipher_b64"] as? String,
              let roomId = userInfo["sdn_room_id"] as? String,
              let epochNum = userInfo["sdn_key_epoch"] as? UInt64,
              let key = lookupRoomContentKey(roomId: roomId, keyEpoch: epochNum) else {
            mutable.title = "SDN Encrypted Message"
            mutable.body = "Open SDN Companion to unlock."
            contentHandler(mutable)
            return
        }

        do {
            let preview = try processor.processOpaquePayload(ciphertextBase64: cipherB64, roomContentKey32: key)
            mutable.title = preview.title
            mutable.body = preview.body
            mutable.threadIdentifier = preview.roomId
            if preview.urgent {
                mutable.interruptionLevel = .timeSensitive
            }
        } catch {
            mutable.title = "SDN Encrypted Message"
            mutable.body = "Decryption pending key sync."
        }
        contentHandler(mutable)
    }

    open override func serviceExtensionTimeWillExpire() {
        if let contentHandler, let bestAttemptContent {
            contentHandler(bestAttemptContent)
        }
    }
}
#endif
