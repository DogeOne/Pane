@file:OptIn(androidx.compose.material3.ExperimentalMaterial3Api::class)

package dev.pane.app.ui

import androidx.annotation.StringRes
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.selection.toggleable
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp
import androidx.compose.ui.window.SecureFlagPolicy
import dev.pane.app.MainActivity
import dev.pane.app.R
import dev.pane.app.data.AppLockMode
import dev.pane.app.data.SecuritySettings

@Composable internal fun SettingsSheet(
    vm: LanViewModel, activity: MainActivity, rotate: () -> Unit, dismiss: () -> Unit
) {
    val security = activity.security
    var verifying by remember { mutableStateOf(false) }
    var error by remember { mutableStateOf<Int?>(null) }
    fun change(next: SecuritySettings) {
        if (next == security || verifying) return
        error = null
        verifying = true
        activity.changeSecurity(next) { applied ->
            verifying = false
            if (!applied) error = activity.securityFailureMessage
        }
    }

    ModalBottomSheet(onDismissRequest = dismiss, containerColor = MaterialTheme.colorScheme.surface,
        sheetState = rememberModalBottomSheetState(skipPartiallyExpanded = true),
        properties = ModalBottomSheetProperties(
            securePolicy = if (security.blockScreenshots) SecureFlagPolicy.SecureOn else SecureFlagPolicy.SecureOff
        )) {
        Column(Modifier.fillMaxWidth().verticalScroll(rememberScrollState()).padding(horizontal = 24.dp)
            .padding(bottom = 24.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
            Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
                Text(stringResource(R.string.settings), Modifier.weight(1f),
                    style = MaterialTheme.typography.headlineSmall, fontWeight = FontWeight.Bold)
                GlyphButton(Glyph.Close, R.string.close, click = dismiss)
            }
            SectionTitle(R.string.settings_connection)
            SettingSwitch(R.string.auto_connect, vm.autoConnect, change = vm::rememberAutoConnect)
            HorizontalDivider()
            SectionTitle(R.string.update_title)
            Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
                Text(stringResource(R.string.update_version, vm.currentVersion), Modifier.weight(1f))
                TextButton(vm::checkUpdates, enabled = vm.updateStatus != R.string.update_checking &&
                    vm.updateProgress == null) { Text(stringResource(R.string.update_check)) }
            }
            SettingSwitch(R.string.update_automatic, vm.automaticChecks, change = vm::setUpdateChecks)
            vm.updateStatus?.let { Text(stringResource(it), style = MaterialTheme.typography.bodyMedium) }
            vm.update?.let { release ->
                Text(stringResource(R.string.update_available, release.tag))
                val progress = vm.updateProgress
                if (progress != null) {
                    LinearProgressIndicator({ progress }, Modifier.fillMaxWidth())
                    TextButton(vm::cancelUpdate) { Text(stringResource(R.string.cancel)) }
                } else {
                    Button({ vm.downloadUpdate(activity) }, enabled = vm.updateStatus != R.string.update_checking) {
                        Text(stringResource(R.string.update_download))
                    }
                }
            }
            HorizontalDivider()
            SectionTitle(R.string.settings_security)
            Text(stringResource(R.string.app_lock), style = MaterialTheme.typography.titleMedium)
            Text(stringResource(R.string.app_lock_hint), style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant)
            FlowRow(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                for (mode in AppLockMode.entries) {
                    val label = when (mode) {
                        AppLockMode.OFF -> R.string.app_lock_off
                        AppLockMode.AFTER_5_MIN -> R.string.app_lock_5_min
                        AppLockMode.AFTER_30_MIN -> R.string.app_lock_30_min
                        AppLockMode.ALWAYS -> R.string.app_lock_always
                    }
                    FilterChip(selected = security.appLockMode == mode, enabled = !verifying,
                        onClick = { change(security.copy(appLockMode = mode)) },
                        label = { Text(stringResource(label)) }, shape = CircleShape,
                        colors = FilterChipDefaults.filterChipColors(selectedContainerColor = MaterialTheme.colorScheme.primaryContainer,
                            selectedLabelColor = MaterialTheme.colorScheme.primary))
                }
            }
            SettingSwitch(R.string.block_screenshots, security.blockScreenshots, enabled = !verifying) {
                change(security.copy(blockScreenshots = it))
            }
            error?.let { Text(stringResource(it), style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.error) }
            HorizontalDivider()
            SectionTitle(R.string.settings_identity)
            OutlinedButton(rotate, enabled = !vm.state.busy && !verifying) {
                Icon(Glyph.Rotate.image, null, Modifier.size(18.dp))
                Spacer(Modifier.width(8.dp))
                Text(stringResource(R.string.rotate_identity))
            }
        }
    }
}

@Composable private fun SectionTitle(@StringRes title: Int) {
    Text(stringResource(title), Modifier.padding(top = 8.dp), style = MaterialTheme.typography.labelLarge,
        color = MaterialTheme.colorScheme.primary, fontWeight = FontWeight.Bold)
}

@Composable private fun SettingSwitch(
    @StringRes label: Int, checked: Boolean, enabled: Boolean = true, change: (Boolean) -> Unit
) {
    Row(Modifier.fillMaxWidth().heightIn(min = 52.dp).toggleable(checked, enabled, Role.Switch, change),
        verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(12.dp)) {
        Text(stringResource(label), Modifier.weight(1f), style = MaterialTheme.typography.titleMedium)
        Switch(checked, onCheckedChange = null, enabled = enabled)
    }
}
