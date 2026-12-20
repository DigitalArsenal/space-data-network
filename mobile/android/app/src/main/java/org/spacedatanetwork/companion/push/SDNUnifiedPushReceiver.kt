package org.spacedatanetwork.companion.push

import android.content.Context
import org.unifiedpush.android.connector.MessagingReceiver

/**
 * Zero-knowledge UnifiedPush receiver supporting de-Googled, self-hosted, and
 * air-gapped defense Android deployments without Google Play Services / FCM.
 *
 * Receives raw opaque `$ENC + $CHT/$ORD` bytes and decrypts locally in
 * `libsdncore.so` via `ZeroKnowledgePushHandler`.
 */
class SDNUnifiedPushReceiver : MessagingReceiver() {
    override fun onMessage(context: Context, message: ByteArray, instance: String) {
        ZeroKnowledgePushHandler.handleOpaquePushBytes(
            context = context,
            wireBytes = message,
            contentKeyLookup = { _, _ -> null }
        )
    }

    override fun onNewEndpoint(context: Context, endpoint: String, instance: String) {
        // Persist UnifiedPush endpoint for operator's SDN node push relay registration
    }

    override fun onRegistrationFailed(context: Context, instance: String) {
        // Fallback to WSS /ws light-client filter when push distributor unavailable
    }

    override fun onUnregistered(context: Context, instance: String) {
        // Clear stored distributor endpoint
    }
}
