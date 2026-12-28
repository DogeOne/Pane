package dev.pane.app.data

import android.content.Context
import androidx.core.content.edit
import dev.pane.app.R
import dev.pane.app.auth.AuthGate
import dev.pane.app.auth.OperationType
import dev.pane.app.auth.Target
import dev.pane.app.protocol.hex
import dev.pane.app.protocol.sha256

enum class AppLockMode(val timeoutMs: Long?) {
    OFF(null), AFTER_5_MIN(5 * 60_000L), AFTER_30_MIN(30 * 60_000L), ALWAYS(0L)
}

internal data class SecuritySettings(
    val appLockMode: AppLockMode = AppLockMode.OFF,
    val blockScreenshots: Boolean = false
)

internal class SecurityPreferences(private val context: Context) {
    private val prefs = context.getSharedPreferences("security", Context.MODE_PRIVATE)

    fun read(): SecuritySettings {
        val mode = prefs.getString("appLockMode", null)
        return SecuritySettings(
            AppLockMode.entries.firstOrNull { it.name == mode } ?: AppLockMode.OFF,
            prefs.getBoolean("blockScreenshots", false)
        )
    }

    /** Only the exact relaxation confirmed by the user may be committed. */
    fun update(next: SecuritySettings, gate: AuthGate, result: (Boolean) -> Unit) {
        val old = read()
        fun save() {
            prefs.edit {
                putString("appLockMode", next.appLockMode.name)
                putBoolean("blockScreenshots", next.blockScreenshots)
            }
            result(true)
        }
        val longer = (next.appLockMode.timeoutMs ?: Long.MAX_VALUE) > (old.appLockMode.timeoutMs ?: Long.MAX_VALUE)
        if (!longer && !(old.blockScreenshots && !next.blockScreenshots)) return save()

        val label = if (longer) R.string.app_lock else R.string.block_screenshots
        val binding = "${old.appLockMode}/${old.blockScreenshots}>${next.appLockMode}/${next.blockScreenshots}"
        val target = Target(OperationType.REDUCE_SECURITY_LEVEL, context.getString(label), binding.encodeToByteArray().sha256().hex())
        gate.authorize(target) { token ->
            if (token != null && gate.consume(token, target) && read() == old) save()
            else result(false)
        }
    }
}
