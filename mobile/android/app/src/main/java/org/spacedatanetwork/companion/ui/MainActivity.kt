package org.spacedatanetwork.companion.ui

import android.os.Bundle
import androidx.activity.ComponentActivity
import androidx.activity.compose.setContent
import androidx.compose.foundation.background
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.material3.Button
import androidx.compose.material3.ButtonDefaults
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.NavigationBar
import androidx.compose.material3.NavigationBarItem
import androidx.compose.material3.Scaffold
import androidx.compose.material3.Switch
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.unit.dp
import org.spacedatanetwork.companion.core.SDNCoreNative

class MainActivity : ComponentActivity() {
    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        setContent {
            MaterialTheme {
                SDNCompanionScreen()
            }
        }
    }
}

@Composable
fun SDNCompanionScreen() {
    var selectedTab by remember { mutableIntStateOf(0) }
    var opsecMode by remember { mutableIntStateOf(SDNCoreNative.OPSEC_LOCAL_ONLY) }
    var privateE2ee by remember { mutableStateOf(false) }

    val tabs = listOf("Identity", "Share", "Overflight", "OPSEC", "Console")

    Scaffold(
        topBar = {
            if (opsecMode != SDNCoreNative.OPSEC_LOCAL_ONLY) {
                Row(
                    modifier = Modifier
                        .fillMaxWidth()
                        .background(Color(0x33FF9800))
                        .padding(horizontal = 12.dp, vertical = 8.dp),
                    horizontalArrangement = Arrangement.SpaceBetween,
                    verticalAlignment = Alignment.CenterVertically
                ) {
                    Text("LIVE GNSS BEACON ACTIVE (mode=$opsecMode)")
                    Button(
                        onClick = { opsecMode = SDNCoreNative.OPSEC_LOCAL_ONLY },
                        colors = ButtonDefaults.buttonColors(containerColor = Color.Red)
                    ) {
                        Text("KILL")
                    }
                }
            }
        },
        bottomBar = {
            NavigationBar {
                tabs.forEachIndexed { idx, label ->
                    NavigationBarItem(
                        selected = selectedTab == idx,
                        onClick = { selectedTab = idx },
                        icon = { Text(label.take(2)) },
                        label = { Text(label) }
                    )
                }
            }
        }
    ) { padding ->
        Column(
            modifier = Modifier
                .fillMaxSize()
                .padding(padding)
                .padding(16.dp),
            verticalArrangement = Arrangement.spacedBy(12.dp)
        ) {
            when (selectedTab) {
                0 -> {
                    Text("SDN Hardware-Backed Identity ($DVA)", style = MaterialTheme.typography.titleMedium)
                    Text("Keystore: Android StrongBox HSM (Trust Tier 5) • Instant Single-Device Revocation")
                }
                1 -> {
                    Text("6-Surface Identity Sharing", style = MaterialTheme.typography.titleMedium)
                    Text("• NFC HCE Tap-to-Share (org.spacedatanetwork:id)")
                    Text("• Nearby Connections Offline Mesh")
                    Text("• vCard 3.0 ($VCF §21 aliases) & $ABA Contacts Sync")
                    Text("• QR + X-Wing + 6-Digit / 4-Emoji SAS")
                    Text("• Google Wallet Pass (Zero Private Keys)")
                }
                2 -> {
                    Text("100% Offline Overflight & Swath Predictor", style = MaterialTheme.typography.titleMedium)
                    Text("Computes AOS / TCA / LOS & $SNR sensor swath locally via libsdncore.so — zero GPS egress.")
                }
                3 -> {
                    Text("OPSEC Live GNSS Gate ($COT / $TRK)", style = MaterialTheme.typography.titleMedium)
                    Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                        Text("Private E2EE Compartment:")
                        Switch(checked = privateE2ee, onCheckedChange = { privateE2ee = it })
                    }
                    Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                        Button(onClick = { opsecMode = SDNCoreNative.OPSEC_LOCAL_ONLY }) { Text("Local Only") }
                        Button(onClick = { opsecMode = SDNCoreNative.OPSEC_H3_COARSENED }) { Text("H3 Cell") }
                        Button(onClick = { opsecMode = SDNCoreNative.OPSEC_SYNTHETIC_OFFSET }) { Text("Synthetic") }
                    }
                }
                else -> {
                    Text("One-Tap Console Login & Zero-Knowledge Push", style = MaterialTheme.typography.titleMedium)
                    Text("Supports FCM data-only AND self-hosted UnifiedPush (zero plaintext on relays).")
                }
            }
        }
    }
}
