package dev.pane.app

import android.content.Intent
import android.os.Build
import android.os.Bundle
import android.os.SystemClock
import android.provider.Settings
import android.view.WindowManager
import androidx.activity.compose.setContent
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.unit.dp
import androidx.fragment.app.FragmentActivity
import androidx.core.net.toUri
import androidx.lifecycle.lifecycleScope
import dev.pane.app.auth.*
import dev.pane.app.data.PaneRepository
import dev.pane.app.data.SecurityLevel
import dev.pane.app.lan.*
import dev.pane.app.netguard.AndroidPathMonitor
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext

class MainActivity : FragmentActivity() {
    private lateinit var prompt: AndroidPrompt
    private var auth: AuthGate? = null
    private var foreground = false
    private var unlocked by mutableStateOf(false)
    private var busy by mutableStateOf(true)
    private var problem by mutableStateOf<String?>(null)
    private val permission by lazy { androidPermission(this) }
    private var grant by mutableStateOf(LanPermission.UNKNOWN)
    private var status by mutableStateOf("")
    private var monitor: AndroidPathMonitor? = null
    private lateinit var discovery: AndroidDiscovery
    private val request = registerForActivityResult(ActivityResultContracts.RequestPermission()) {
        permission.result(it, shouldShowRequestPermissionRationale(LAN_PERMISSION))
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        window.addFlags(WindowManager.LayoutParams.FLAG_SECURE)
        prompt = AndroidPrompt(this)
        discovery = AndroidDiscovery(this, permission, { hint ->
            inspect(hint.business)
        }, { status = "Discovery stopped. Check access or enter a local address." })
        permission.observe {
            grant = permission.state
            status = ""
        }
        setContent {
            MaterialTheme(colorScheme = lightColorScheme(
                primary = Color(0xff006b59), background = Color(0xfff6f9f7),
                surface = Color.White, onSurface = Color(0xff172d29)
            )) {
                Surface(Modifier.fillMaxSize(), color = MaterialTheme.colorScheme.background) {
                    Column(
                        Modifier.safeDrawingPadding().verticalScroll(rememberScrollState()).padding(28.dp),
                        verticalArrangement = Arrangement.spacedBy(20.dp)
                    ) {
                        Spacer(Modifier.height(32.dp))
                        Text("Pane", style = MaterialTheme.typography.displayMedium)
                        if (unlocked) NetworkPanel() else LockPanel()
                    }
                }
            }
        }
        loadGate()
    }

    private fun loadGate() {
        busy = true
        lifecycleScope.launch {
            val settings = withContext(Dispatchers.IO) {
                runCatching { PaneRepository.open(applicationContext).settings() }.getOrNull()
            }
            busy = false
            if (settings == null) {
                problem = "Secure storage unavailable. Unlock your device and retry."
                return@launch
            }
            val policy = if (settings.securityLevel == SecurityLevel.STRONG) Policy.STRONG else Policy.STRONG_OR_CREDENTIAL
            auth = AuthGate(prompt, SystemClock::elapsedRealtime, settings.autoLockSeconds * 1000, policy)
            if (foreground) unlock()
        }
    }

    private fun unlock() {
        val gate = auth ?: return loadGate()
        busy = true
        gate.unlock { ok ->
            unlocked = ok && foreground
            busy = false
            problem = if (ok) null else "Verification stopped. Check biometric enrollment and try again."
        }
    }

    override fun onStart() {
        super.onStart()
        foreground = true
        auth?.let {
            it.foreground()
            if (it.locked) unlock() else unlocked = true
        }
    }

    override fun onResume() {
        super.onResume()
        permission.refresh()
        grant = permission.state
    }

    override fun onStop() {
        foreground = false
        unlocked = false
        prompt.cancel()
        auth?.background()
        monitor?.close()
        monitor = null
        discovery.stop()
        status = ""
        super.onStop()
    }

    override fun onDestroy() {
        discovery.close()
        super.onDestroy()
    }

    private fun inspect(peer: Endpoint) {
        if (!unlocked || permission.grant(peer) == null) return
        monitor?.close()
        monitor = AndroidPathMonitor(this, peer, permission) { state ->
            mainExecutor.execute { if (unlocked) status = state.diagnostic }
        }
        status = monitor!!.guard.state.diagnostic
    }

    @Composable private fun LockPanel() {
        Text("Verify your identity to access your computers.", style = MaterialTheme.typography.titleMedium)
        problem?.let { Text(it, color = MaterialTheme.colorScheme.error) }
        if (busy) CircularProgressIndicator() else Button(onClick = ::unlock) { Text("Unlock Pane") }
    }

    @Composable private fun NetworkPanel() {
        var manual by remember { mutableStateOf("") }
        Text("Local network", style = MaterialTheme.typography.headlineSmall)
        Text(grant.guidance)
        if (grant == LanPermission.GRANTED || grant == LanPermission.NOT_REQUIRED) {
            Button(onClick = { status = "Looking for Pane computers…"; discovery.discover() }) {
                Text("Find computers")
            }
            OutlinedTextField(
                manual, { manual = it }, singleLine = true, modifier = Modifier.fillMaxWidth(),
                label = { Text("Local IP and port") }, placeholder = { Text("192.168.1.10:44772") }
            )
            OutlinedButton(onClick = {
                val address = runCatching { permission.manual(manual) }.getOrNull()
                if (address != null) inspect(address) else status = "Check access and enter a local IP and port."
            }) { Text("Check route") }
        } else if (Build.VERSION.SDK_INT >= 37) {
            if (grant != LanPermission.PERMANENTLY_DENIED) {
                Button(onClick = { request.launch(LAN_PERMISSION) }) { Text("Allow local network") }
            }
            OutlinedButton(onClick = { discovery.pick() }) { Text("Choose one computer") }
            TextButton(onClick = {
                startActivity(Intent(Settings.ACTION_APPLICATION_DETAILS_SETTINGS, "package:$packageName".toUri()))
            }) { Text("Open app settings") }
        }
        if (status.isNotEmpty()) Card(Modifier.fillMaxWidth()) {
            Text(status, Modifier.padding(20.dp).align(Alignment.Start))
        }
        Text("Discovery only checks the route. Pairing requires a QR code from your computer.",
            style = MaterialTheme.typography.bodyMedium)
    }
}
