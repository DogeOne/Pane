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
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextAlign
import androidx.compose.ui.unit.dp
import androidx.fragment.app.FragmentActivity
import androidx.lifecycle.lifecycleScope
import dev.pane.app.auth.*
import dev.pane.app.data.AppLockMode
import dev.pane.app.data.PaneRepository
import dev.pane.app.data.SecurityLevel
import dev.pane.app.data.SecurityPreferences
import dev.pane.app.data.SecuritySettings
import dev.pane.app.ui.*
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext

class MainActivity : FragmentActivity() {
    private lateinit var prompt: AndroidPrompt
    private lateinit var auth: AuthGate
    private val preferences by lazy { SecurityPreferences(this) }
    internal var security by mutableStateOf(SecuritySettings())
        private set
    internal var securityFailureMessage = R.string.verification_stopped
        private set
    internal var unlocked by mutableStateOf(false)
        private set
    private var loadingPolicy: Job? = null
    private var foreground = false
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
        if (foreground && unlocked && lan.prepareUpload()) {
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
        security = preferences.read()
        applyScreenshotPolicy()
        prompt = AndroidPrompt(this)
        val timeout = security.appLockMode.timeoutMs
        auth = AuthGate(prompt, SystemClock::elapsedRealtime, autoLockMs = timeout ?: 0L, requireUnlock = timeout != null)
        setContent {
            MaterialTheme(colorScheme = lightColorScheme(
                primary = Color(0xff006b59), primaryContainer = Color(0xffdef3ec), background = Color(0xfff6f9f7),
                surface = Color.White, onSurface = Color(0xff172d29)
            )) {
                Surface(Modifier.fillMaxSize(), color = MaterialTheme.colorScheme.background) {
                    if (unlocked) {
                        LanApp(lan, this@MainActivity, pip, auth)
                    } else if (auth.locked) {
                        LockPanel()
                    }
                }
            }
        }
    }

    private fun applyScreenshotPolicy() {
        if (security.blockScreenshots) window.addFlags(WindowManager.LayoutParams.FLAG_SECURE)
        else window.clearFlags(WindowManager.LayoutParams.FLAG_SECURE)
    }

    internal fun changeSecurity(next: SecuritySettings, result: (Boolean) -> Unit) {
        securityFailureMessage = R.string.verification_stopped
        if (!foreground || !unlocked) return result(false)
        // Relaxing either protection always requires a strong biometric, even with credential unlock.
        val enablingLock = next.appLockMode != AppLockMode.OFF && next.appLockMode != security.appLockMode
        val enablingBlock = next.blockScreenshots && !security.blockScreenshots
        if ((enablingLock || enablingBlock) && !prompt.strongAvailable()) {
            securityFailureMessage = R.string.strong_biometric_required
            return result(false)
        }
        preferences.update(next, auth) { applied ->
            if (applied) {
                security = next
                auth.updateLockTimeout(next.appLockMode.timeoutMs)
                applyScreenshotPolicy()
            }
            result(applied)
        }
    }

    private fun unlock() {
        busy = true
        problem = null
        loadingPolicy = lifecycleScope.launch {
            // Only an opted-in lock needs Room's existing biometric vs. credential policy.
            val settings = withContext(Dispatchers.IO) {
                runCatching { PaneRepository.open(applicationContext).settings() }.getOrNull()
            }
            if (settings == null) {
                busy = false
                problem = R.string.storage_locked
                return@launch
            }
            val policy = if (settings.securityLevel == SecurityLevel.STRONG) Policy.STRONG else Policy.STRONG_OR_CREDENTIAL
            auth.unlock(policy) { ok ->
                unlocked = ok && foreground
                if (unlocked) lan.afterUnlock()
                busy = false
                problem = if (ok) null else R.string.verification_stopped
            }
        }
    }

    override fun onStart() {
        super.onStart()
        foreground = true
        auth.foreground()
        if (auth.locked) {
            if (unlocked) lan.temporary.clear()
            unlocked = false
            unlock()
        } else {
            if (unlocked) lan.foreground() else lan.afterUnlock()
            unlocked = true
        }
    }

    override fun onResume() {
        super.onResume()
        if (unlocked) lan.permission.refresh()
    }

    override fun onTrimMemory(level: Int) {
        super.onTrimMemory(level)
        if (unlocked) lan.trimPreviews()
    }

    override fun onStop() {
        foreground = false
        loadingPolicy?.cancel()
        if (unlocked) lan.background()
        prompt.cancel()
        auth.background()
        if (unlocked && auth.locked) {
            unlocked = false
            lan.temporary.clear()
        }
        super.onStop()
    }

    @Composable private fun LockPanel() {
        Column(Modifier.fillMaxSize().safeDrawingPadding().verticalScroll(rememberScrollState()).padding(28.dp),
            horizontalAlignment = Alignment.CenterHorizontally,
            verticalArrangement = Arrangement.spacedBy(16.dp, Alignment.CenterVertically)) {
            Surface(shape = RoundedCornerShape(24.dp), color = MaterialTheme.colorScheme.primaryContainer) {
                Icon(Glyph.Lock.image, null, Modifier.padding(22.dp).size(36.dp), tint = MaterialTheme.colorScheme.primary)
            }
            Text(stringResource(R.string.app_name), style = MaterialTheme.typography.headlineLarge, fontWeight = FontWeight.Bold)
            Text(stringResource(R.string.lock_prompt), textAlign = TextAlign.Center, color = MaterialTheme.colorScheme.onSurfaceVariant)
            problem?.let { Text(stringResource(it), color = MaterialTheme.colorScheme.error, textAlign = TextAlign.Center) }
            if (busy) CircularProgressIndicator() else Button(::unlock, Modifier.widthIn(min = 200.dp).heightIn(min = 50.dp)) {
                Text(stringResource(R.string.unlock_action))
            }
        }
    }
}
