import Foundation
import Security

#if canImport(UserNotifications)
import UserNotifications
#endif

/// Minimal App Group Keychain reader/writer for 32-byte room content keys.
///
/// Designed strictly for iOS `UNNotificationServiceExtension` (< 24 MB jetsam
/// ceiling, targeting < 16 MiB RSS): reads keys directly from Keychain with
/// `kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly` and ZERO SQLite/FlatSQL
/// or orbit catalog initialization (eliminating `0xdead10cc` file-lock kills).
public struct SDNAppGroupRoomKeychain: Sendable {
    public let service: String
    public let accessGroup: String?

    public init(
        service: String = "org.spacedatanetwork.companion.room-keys",
        accessGroup: String? = "group.org.spacedatanetwork.companion"
    ) {
        self.service = service
        self.accessGroup = accessGroup
    }

    private func accountName(roomId: String, keyEpoch: UInt64) -> String {
        "\(roomId)::\(keyEpoch)"
    }

    public func storeRoomContentKey(_ key32: Data, roomId: String, keyEpoch: UInt64) throws {
        guard key32.count == 32 else {
            throw SDNCoreError.status(-1, "room content key must be 32 bytes")
        }
        var baseQuery: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrAccount as String: accountName(roomId: roomId, keyEpoch: keyEpoch),
        ]
        if let accessGroup, !accessGroup.isEmpty {
            baseQuery[kSecAttrAccessGroup as String] = accessGroup
        }

        SecItemDelete(baseQuery as CFDictionary)

        var addQuery = baseQuery
        addQuery[kSecValueData as String] = key32
        addQuery[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly
        let status = SecItemAdd(addQuery as CFDictionary, nil)
        guard status == errSecSuccess else {
            throw SDNCoreError.status(Int32(status), "Keychain SecItemAdd failed (\(status))")
        }
    }

    public func loadRoomContentKey(roomId: String, keyEpoch: UInt64) -> Data? {
        var query: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrAccount as String: accountName(roomId: roomId, keyEpoch: keyEpoch),
            kSecReturnData as String: true,
            kSecMatchLimit as String: kSecMatchLimitOne,
        ]
        if let accessGroup, !accessGroup.isEmpty {
            query[kSecAttrAccessGroup as String] = accessGroup
        }
        var item: CFTypeRef?
        let status = SecItemCopyMatching(query as CFDictionary, &item)
        guard status == errSecSuccess, let data = item as? Data, data.count == 32 else {
            return nil
        }
        return data
    }
}

/// Stateless, low-memory (< 16 MiB RSS) zero-knowledge push payload processor shared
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
/// Uses strictly App Group Keychain (`kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly`)
/// and NEVER opens SQLite/orbit stores inside the extension process.
open class SDNNotificationService: UNNotificationServiceExtension {
    private var contentHandler: ((UNNotificationContent) -> Void)?
    private var bestAttemptContent: UNMutableNotificationContent?
    private let processor = SDNZeroKnowledgePushProcessor()

    /// Override to customize the shared App Group Keychain identifier.
    open var appGroupKeychainAccessGroup: String? {
        "group.org.spacedatanetwork.companion"
    }

    /// Reads the active room content key directly from App Group Keychain
    /// (`kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly`) with zero SQLite/orbit memory load.
    open func lookupRoomContentKey(roomId: String, keyEpoch: UInt64) -> Data? {
        let keychain = SDNAppGroupRoomKeychain(accessGroup: appGroupKeychainAccessGroup)
        return keychain.loadRoomContentKey(roomId: roomId, keyEpoch: keyEpoch)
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
              let epochNum = (userInfo["sdn_key_epoch"] as? NSNumber)?.uint64Value,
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
