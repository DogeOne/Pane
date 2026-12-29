@file:OptIn(androidx.compose.material3.ExperimentalMaterial3Api::class)

package dev.pane.app.ui

import android.content.ActivityNotFoundException
import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.os.Build
import android.widget.Toast
import androidx.annotation.StringRes
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.unit.dp
import dev.pane.app.R
import dev.pane.app.api.RemoteDesktop
import dev.pane.app.api.RemoteMonitor
import dev.pane.app.api.RemoteQuality
import dev.pane.app.auth.AuthGate

@get:StringRes
internal val RemoteDesktop.statusLabel: Int get() = when {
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

@Composable internal fun RemoteDesktopSheet(vm: LanViewModel, gate: AuthGate, dismiss: () -> Unit) {
    val state = vm.state
    val context = LocalContext.current
    LaunchedEffect(Unit) {
        if (!state.remoteDesktopLoading && state.remoteDesktopError?.id != R.string.remote_layout_changed)
            vm.loadRemoteDesktop()
    }
    LaunchedEffect(state.available) { if (!state.available) dismiss() }
    ModalBottomSheet(onDismissRequest = dismiss, sheetState = rememberModalBottomSheetState(skipPartiallyExpanded = true)) {
        Column(
            Modifier.fillMaxWidth().verticalScroll(rememberScrollState()).padding(horizontal = 20.dp).padding(bottom = 24.dp),
            verticalArrangement = Arrangement.spacedBy(12.dp)
        ) {
            Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
                Icon(Glyph.Pip.image, null, Modifier.size(22.dp))
                Text(
                    stringResource(R.string.remote_desktop),
                    Modifier.weight(1f).padding(horizontal = 10.dp),
                    style = MaterialTheme.typography.titleMedium
                )
                TextButton(vm::loadRemoteDesktop, enabled = !state.remoteDesktopLoading && state.available) {
                    Text(stringResource(R.string.refresh))
                }
            }
            if (state.remoteDesktopLoading) {
                LinearProgressIndicator(Modifier.fillMaxWidth())
            }
            val desktop = state.remoteDesktop
            state.remoteDesktopError?.let {
                Text(it.resolve(context), style = MaterialTheme.typography.bodyMedium,
                    color = MaterialTheme.colorScheme.error)
            }
            if (desktop != null) {
                NativeRemoteCard(desktop, vm, gate)
                RemoteDesktopCard(desktop, vm, gate)
            }
        }
    }
}

@Composable internal fun RemoteQuality.label() =
    stringResource(R.string.remote_preset, if (this == RemoteQuality.BALANCED) 720 else 1080, fps)

@Composable internal fun RemoteMonitor.label(): String {
    val title = name.ifBlank { stringResource(R.string.remote_monitor, index + 1) }
    return "$title · $width × $height"
}

@Composable private fun NativeRemoteCard(desktop: RemoteDesktop, vm: LanViewModel, gate: AuthGate) {
    var quality by remember { mutableStateOf(RemoteQuality.BALANCED) }
    var monitor by remember(desktop.monitors) { mutableIntStateOf(desktop.defaultMonitor) }
    val status = when {
        !desktop.nativeSupported -> R.string.remote_unsupported
        !desktop.nativeEnabled -> R.string.remote_disabled
        !desktop.desktopOperable -> R.string.remote_locked
        else -> R.string.remote_enabled
    }
    Card(Modifier.fillMaxWidth(), colors = CardDefaults.cardColors(containerColor = MaterialTheme.colorScheme.primaryContainer)) {
        Column(Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
            Row(verticalAlignment = Alignment.CenterVertically) {
                Icon(Glyph.Computer.image, null, Modifier.size(24.dp))
                Column(Modifier.padding(start = 10.dp)) {
                    Text(stringResource(R.string.remote_native), style = MaterialTheme.typography.titleMedium)
                    Text(stringResource(status), style = MaterialTheme.typography.bodyMedium)
                }
            }
            if (desktop.nativeReady) {
                Row(Modifier.horizontalScroll(rememberScrollState()), horizontalArrangement = Arrangement.spacedBy(6.dp)) {
                    RemoteQuality.entries.forEach {
                        FilterChip(quality == it, { quality = it }, label = { Text(it.label()) })
                    }
                }
                if (desktop.monitors.size > 1) {
                    Row(Modifier.horizontalScroll(rememberScrollState()), horizontalArrangement = Arrangement.spacedBy(6.dp)) {
                        desktop.monitors.forEach {
                            FilterChip(monitor == it.index, { monitor = it.index }, label = { Text(it.label()) })
                        }
                    }
                }
                Text(stringResource(if (desktop.allowInput) R.string.remote_gestures else R.string.remote_view_only),
                    style = MaterialTheme.typography.bodySmall)
            }
            Button({ vm.startRemoteControl(gate, monitor, quality) }, Modifier.fillMaxWidth(),
                enabled = desktop.nativeReady && !vm.state.remoteDesktopLoading && !vm.state.busy && vm.state.available) {
                Text(stringResource(R.string.remote_start))
            }
        }
    }
}

@Composable internal fun RemoteDesktopCard(desktop: RemoteDesktop, vm: LanViewModel, gate: AuthGate) {
    val context = LocalContext.current
    OutlinedCard(Modifier.fillMaxWidth().padding(vertical = 4.dp)) {
        Column(Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(10.dp)) {
            Row(verticalAlignment = Alignment.CenterVertically) {
                Icon(Glyph.Pip.image, null, Modifier.size(22.dp))
                Column(Modifier.weight(1f).padding(horizontal = 10.dp)) {
                    Text(stringResource(R.string.remote_desktop), style = MaterialTheme.typography.titleSmall)
                    Text(stringResource(desktop.statusLabel), style = MaterialTheme.typography.bodySmall)
                }
            }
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
            Button(
                { vm.openRemote(gate) { openMoonlight(context) } },
                Modifier.fillMaxWidth(),
                enabled = desktop.canLaunch && !vm.state.busy && vm.state.available
            ) {
                Text(stringResource(R.string.remote_open))
            }
        }
    }
}
