package dev.pane.app.ui

import android.content.ActivityNotFoundException
import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.os.Build
import android.widget.Toast
import androidx.annotation.StringRes
import androidx.compose.foundation.layout.*
import androidx.compose.material3.*
import androidx.compose.runtime.Composable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.unit.dp
import dev.pane.app.R
import dev.pane.app.api.RemoteDesktop
import dev.pane.app.auth.AuthGate

@get:StringRes
internal val RemoteDesktop.statusLabel get() = when {
    sunshineRunning -> R.string.remote_sunshine_running
    sunshineInstalled -> R.string.remote_sunshine_stopped
    else -> R.string.remote_sunshine_missing
}

internal fun openMoonlight(context: Context) {
    // Launch the app without disclosing the PC's address to a URI handler.
    for (packageName in listOf("com.limelight", "com.limelight.noir")) {
        try {
            val launcher = context.packageManager.getLaunchIntentForPackage(packageName) ?: continue
            context.startActivity(launcher)
            return
        } catch (_: ActivityNotFoundException) {
            // The app may have been removed since resolution.
        } catch (_: SecurityException) {
            // Managed devices can restrict external intents.
        }
    }
    Toast.makeText(context, R.string.remote_unavailable, Toast.LENGTH_LONG).show()
}

@Composable internal fun RemoteDesktopCard(desktop: RemoteDesktop, vm: LanViewModel, gate: AuthGate) {
    val context = LocalContext.current
    OutlinedCard(Modifier.fillMaxWidth().padding(vertical = 8.dp)) {
        Column(Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(6.dp)) {
            Text(stringResource(R.string.remote_desktop), style = MaterialTheme.typography.titleMedium)
            Text(stringResource(desktop.statusLabel), style = MaterialTheme.typography.bodyMedium)
            if (desktop.hostAddress.isBlank()) {
                Text(stringResource(R.string.remote_no_ip), style = MaterialTheme.typography.bodySmall)
            } else Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
                Text(desktop.hostAddress, Modifier.weight(1f), style = MaterialTheme.typography.bodyLarge)
                TextButton({
                    val clipboard = context.getSystemService(ClipboardManager::class.java)
                    clipboard?.setPrimaryClip(ClipData.newPlainText(context.getString(R.string.remote_copy_ip), desktop.hostAddress))
                    if (Build.VERSION.SDK_INT < 33)
                        Toast.makeText(context, R.string.remote_ip_copied, Toast.LENGTH_SHORT).show()
                }) {
                    Icon(Glyph.Copy.image, null, Modifier.size(18.dp))
                    Spacer(Modifier.width(6.dp))
                    Text(stringResource(R.string.remote_copy_ip))
                }
            }
            OutlinedButton({ vm.openRemote(gate) { openMoonlight(context) } }, Modifier.fillMaxWidth(),
                enabled = desktop.canLaunch && !vm.state.busy) { Text(stringResource(R.string.remote_open)) }
        }
    }
}
