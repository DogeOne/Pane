package dev.pane.app

import android.content.res.Configuration
import android.os.Bundle
import android.os.SystemClock
import android.view.WindowManager
import androidx.activity.compose.setContent
import androidx.activity.result.contract.ActivityResultContracts
import androidx.activity.viewModels
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.unit.dp
import androidx.fragment.app.FragmentActivity
import androidx.lifecycle.lifecycleScope
import dev.pane.app.auth.*
import dev.pane.app.data.PaneRepository
import dev.pane.app.data.SecurityLevel
import dev.pane.app.ui.*
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext

class MainActivity : FragmentActivity() {
    private lateinit var prompt: AndroidPrompt
    private var auth: AuthGate? = null
    private var foreground = false
    private var unlocked by mutableStateOf(false)
    private var busy by mutableStateOf(true)
    private var problem by mutableStateOf<Int?>(null)
    private val lan by viewModels<LanViewModel>()
    private var pip by mutableStateOf(false)

    // Keep launchers registered while the document picker backgrounds and locks Pane.
    private val document = registerForActivityResult(ActivityResultContracts.OpenDocument()) {
        lan.documentsPicked(listOfNotNull(it))
    }
    private val documents = registerForActivityResult(ActivityResultContracts.OpenMultipleDocuments()) {
        lan.documentsPicked(it)
    }

    internal fun pickDocument(multiple: Boolean) {
        if (unlocked && lan.prepareUpload()) {
            try {
                (if (multiple) documents else document).launch(arrayOf("*/*"))
            } catch (_: android.content.ActivityNotFoundException) {
                lan.documentsPicked(emptyList())
                lan.note(UiMessage(R.string.document_unavailable))
            }
        }
    }

    override fun onPictureInPictureModeChanged(isInPictureInPictureMode: Boolean, newConfig: Configuration) {
        super.onPictureInPictureModeChanged(isInPictureInPictureMode, newConfig)
        pip = isInPictureInPictureMode
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        window.addFlags(WindowManager.LayoutParams.FLAG_SECURE)
        prompt = AndroidPrompt(this)
        setContent {
            MaterialTheme(colorScheme = lightColorScheme(
                primary = Color(0xff006b59), background = Color(0xfff6f9f7),
                surface = Color.White, onSurface = Color(0xff172d29)
            )) {
                Surface(Modifier.fillMaxSize(), color = MaterialTheme.colorScheme.background) {
                    if (unlocked) {
                        LanApp(lan, this@MainActivity, pip, checkNotNull(auth))
                    } else Column(
                        Modifier.safeDrawingPadding().verticalScroll(rememberScrollState()).padding(28.dp),
                        verticalArrangement = Arrangement.spacedBy(20.dp)
                    ) {
                        Spacer(Modifier.height(32.dp))
                        Text(stringResource(R.string.app_name), style = MaterialTheme.typography.displayMedium)
                        LockPanel()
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
                problem = R.string.storage_locked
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
            if (unlocked) lan.afterUnlock()
            busy = false
            problem = if (ok) null else R.string.verification_stopped
        }
    }

    override fun onStart() {
        super.onStart()
        foreground = true
        auth?.let {
            it.foreground()
            if (it.locked) {
                lan.temporary.clear()
                unlock()
            } else {
                lan.foreground()
                unlocked = true
            }
        }
    }

    override fun onResume() {
        super.onResume()
        if (unlocked) lan.permission.refresh()
    }

    override fun onStop() {
        foreground = false
        if (unlocked) lan.background()
        unlocked = false
        prompt.cancel()
        auth?.background()
        super.onStop()
    }

    @Composable private fun LockPanel() {
        Text(stringResource(R.string.lock_prompt), style = MaterialTheme.typography.titleMedium)
        problem?.let { Text(stringResource(it), color = MaterialTheme.colorScheme.error) }
        if (busy) CircularProgressIndicator() else Button(onClick = ::unlock) { Text(stringResource(R.string.unlock)) }
    }

}
