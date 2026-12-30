@file:OptIn(androidx.compose.material3.ExperimentalMaterial3Api::class)

package dev.pane.app.ui

import android.Manifest
import android.os.Build
import androidx.activity.compose.BackHandler
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.result.contract.ActivityResultContracts.RequestPermission
import androidx.compose.foundation.*
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalConfiguration
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.input.PasswordVisualTransformation
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import dev.pane.app.MainActivity
import dev.pane.app.R
import dev.pane.app.auth.AuthGate
import dev.pane.app.lan.*
import java.text.DateFormat
import java.time.Instant
import java.util.Date

@Composable internal fun LanApp(vm: LanViewModel, activity: MainActivity, pip: Boolean, gate: AuthGate) {
    InstallStatusReceiver.ConfirmWhenUnlocked()
    val state = vm.state
    BackHandler(state.screen != Screen.COMPUTERS || state.transfer != null && !state.collapsed ||
        state.busy && state.connection == Connection.CHECKING) { vm.back() }
    if (state.screen == Screen.PLAYER) {
        vm.playback?.let { PlayerScreen(activity, it, pip, vm) }
        return
    }
    if (pip) {
        Box(Modifier.fillMaxSize().background(Color.Black))
        return
    }
    if (state.screen == Screen.REMOTE_DESKTOP) {
        RemoteControlScreen(activity, vm, gate)
        return
    }
    if (state.screen == Screen.IMAGE) {
        key(state.image) { ImageViewer(activity, vm) }
        return
    }
    state.opened?.let { item ->
        key(item) { DirectOpen(vm, item) }
        return
    }
    var remoteSheet by remember(state.activeHostId) { mutableStateOf(false) }
    LaunchedEffect(state.available, state.activeHostId) {
        if (!state.available || state.activeHostId == null) remoteSheet = false
    }
    Column(Modifier.fillMaxSize().safeDrawingPadding().padding(horizontal = 16.dp)) {
        if (state.screen == Screen.COMPUTERS) {
            HomeTopBar(vm, activity)
            if (state.busy && state.transfer == null) LinearProgressIndicator(Modifier.fillMaxWidth())
        } else {
            val folder = state.screen == Screen.FOLDER && state.share != null && state.available
            if (folder) {
                Row(Modifier.fillMaxWidth().padding(vertical = 4.dp), verticalAlignment = Alignment.CenterVertically) {
                    GlyphButton(Glyph.Back, R.string.back, click = vm::back)
                    val selected = state.multi
                    if (selected == null) {
                        Box(Modifier.weight(1f)) { Breadcrumbs(state, vm) }
                        TextButton(vm::beginSelection, enabled = !state.busy) { Text(stringResource(R.string.file_select)) }
                        GlyphButton(Glyph.Pip, R.string.remote_desktop, enabled = !state.busy) { remoteSheet = true }
                    } else {
                        Text(stringResource(R.string.selected_count, selected.items.size), Modifier.weight(1f),
                            style = MaterialTheme.typography.titleMedium)
                        TextButton(vm::selectLoaded, enabled = !state.busy && state.entries.isNotEmpty()) {
                            Text(stringResource(R.string.select_loaded))
                        }
                    }
                    ConnectionBadge(state)
                }
            } else FlowRow(Modifier.fillMaxWidth().padding(vertical = 12.dp),
                horizontalArrangement = Arrangement.SpaceBetween, verticalArrangement = Arrangement.spacedBy(4.dp)) {
                Row(verticalAlignment = Alignment.CenterVertically) {
                    GlyphButton(Glyph.Back, R.string.back, click = vm::back)
                    Text(if (state.screen == Screen.SHARES) vm.computerName ?: stringResource(state.screen.title)
                        else stringResource(state.screen.title), style = MaterialTheme.typography.headlineMedium, maxLines = 1)
                }
                Row(Modifier.align(Alignment.CenterVertically), verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(4.dp)) {
                    if (state.screen == Screen.SHARES && state.available) {
                        GlyphButton(Glyph.Pip, R.string.remote_desktop, enabled = !state.busy) { remoteSheet = true }
                    }
                    ConnectionBadge(state)
                }
            }
            if (state.busy && state.transfer == null) LinearProgressIndicator(Modifier.fillMaxWidth())
            if (state.screen == Screen.SHARES) {
                state.activeEndpoint?.let { authority ->
                    val timing = state.diagnostics?.rttMs?.let { stringResource(R.string.endpoint_rtt, it) }
                    Text(listOfNotNull(authority, timing).joinToString(" · "), style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant)
                }
            }
            if (!folder) {
                val lastSync = state.lastSyncUtc?.let {
                    DateFormat.getDateTimeInstance(DateFormat.MEDIUM, DateFormat.SHORT, LocalConfiguration.current.locales[0])
                        .format(Date.from(Instant.ofEpochSecond(it)))
                } ?: stringResource(R.string.never_synced)
                Text(stringResource(R.string.last_sync, lastSync),
                    style = MaterialTheme.typography.bodySmall, modifier = Modifier.padding(vertical = 6.dp))
            }
            state.message?.let {
                Surface(Modifier.fillMaxWidth(), shape = MaterialTheme.shapes.medium, color = Color(0xffe3edea)) {
                    Text(it.resolve(activity), Modifier.padding(14.dp))
                }
            }
            state.handoffHost?.let { id ->
                if (vm.remoteAddresses(id).hasRemotePath) {
                    Button(vm::switchToRemote, enabled = !state.busy) { Text(stringResource(R.string.remote_switch)) }
                }
            }
        }
        state.transfer?.let { item ->
            if (Build.VERSION.SDK_INT >= 33) {
                val permission = rememberLauncherForActivityResult(RequestPermission()) { }
                LaunchedEffect(Unit) {
                    if (activity.checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) !=
                        android.content.pm.PackageManager.PERMISSION_GRANTED)
                        permission.launch(Manifest.permission.POST_NOTIFICATIONS)
                }
            }
            if (state.collapsed) TextButton(vm::expandTransfer, enabled = !state.busy) {
                Text(stringResource(R.string.transfer_details))
            } else TransferBanner(item, vm::cancelTransfer)
        }
        if (state.available) vm.retry?.let { queue ->
            Column(Modifier.padding(vertical = 6.dp)) {
                Text(stringResource(R.string.transfer_results, queue.completed, queue.failed, queue.pending))
                if (queue.uncertain > 0) {
                    Text(stringResource(R.string.upload_review, queue.uncertain))
                    Text(queue.reviewPaths.joinToString(" · ", limit = 3), maxLines = 2,
                        overflow = androidx.compose.ui.text.style.TextOverflow.Ellipsis,
                        style = MaterialTheme.typography.bodySmall)
                    TextButton(vm::checkUploads, enabled = !state.busy) {
                        Text(stringResource(R.string.upload_check))
                    }
                }
                Row {
                    if (queue.remaining.isNotEmpty()) TextButton(vm::retryFailed, enabled = !state.busy) {
                        Text(stringResource(R.string.transfer_retry))
                    }
                    TextButton(vm::dismissRetry, enabled = !state.busy) { Text(stringResource(R.string.close)) }
                }
            }
        }
        when (state.screen) {
            Screen.COMPUTERS -> HomeScreen(vm, activity)
            Screen.PAIR -> PairComputer(vm, activity)
            else -> Browser(vm, gate, activity::pickDocument)
        }
    }
    if (remoteSheet && state.available && state.screen in setOf(Screen.SHARES, Screen.FOLDER)) {
        RemoteDesktopSheet(vm, gate) { remoteSheet = false }
    }
}

@Composable private fun ConnectionBadge(state: LanState, modifier: Modifier = Modifier) {
    val mode = state.pathMode.takeIf { state.available }
    val color = when (mode) {
        TransportPathMode.LAN -> Color(0xffc1f3e1)
        TransportPathMode.WAN_IPV6, TransportPathMode.WAN_IPV4 -> Color(0xffcceaff)
        TransportPathMode.OVERLAY -> Color(0xffe0e1ff)
        TransportPathMode.P2P_DIRECT -> Color(0xffc7eff2)
        null -> Color(0xffffe8d0)
    }
    Surface(modifier, shape = RoundedCornerShape(20.dp), color = color) {
        Text(stringResource(mode?.labelRes ?: state.connection.labelRes), Modifier.padding(12.dp, 7.dp),
            style = MaterialTheme.typography.labelMedium)
    }
}

@Composable internal fun PendingPairingCard(vm: LanViewModel) {
    val pending = vm.pendingPairing ?: return
    val enabled = !vm.state.busy
    Card(Modifier.fillMaxWidth()) {
        Column(Modifier.padding(16.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
            Text(pending.displayName, style = MaterialTheme.typography.titleMedium)
            Text(stringResource(R.string.verification_code), style = MaterialTheme.typography.labelLarge)
            Text(pending.sas, fontFamily = FontFamily.Monospace, fontSize = 28.sp, letterSpacing = 4.sp)
            FlowRow(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                Button(vm::resumePairing, enabled = enabled) { Text(stringResource(R.string.resume_pairing)) }
                TextButton(vm::dismissPairing, enabled = enabled) { Text(stringResource(R.string.dismiss_pairing)) }
            }
        }
    }
}

@Composable private fun PairComputer(vm: LanViewModel, activity: MainActivity) {
    var invite by remember { mutableStateOf("") }
    var address by remember { mutableStateOf("") }
    val defaultName = stringResource(R.string.default_pc_name)
    var name by remember(defaultName) { mutableStateOf(defaultName) }
    var scanning by remember { mutableStateOf(false) }
    val camera = rememberLauncherForActivityResult(RequestPermission()) {
        scanning = it
        if (!it) vm.note(UiMessage(R.string.camera_denied))
    }
    val state = vm.state
    Column(Modifier.verticalScroll(rememberScrollState()).padding(vertical = 16.dp),
        verticalArrangement = Arrangement.spacedBy(14.dp)) {
        if (state.sas != null) {
            Text(stringResource(R.string.verification_code), style = MaterialTheme.typography.titleLarge)
            Text(state.sas, fontSize = 44.sp, letterSpacing = 5.sp, fontFamily = FontFamily.Monospace)
            Text(stringResource(R.string.compare_code))
            Text(stringResource(R.string.waiting_for_pc))
            OutlinedButton(vm::back) { Text(stringResource(R.string.cancel)) }
            return@Column
        }
        if (vm.pendingPairing != null) {
            PendingPairingCard(vm)
            return@Column
        }
        Text(stringResource(R.string.scan_instructions))
        if (scanning) {
            OfflineScanner(activity) {
                scanning = false
                if (it == null) vm.note(UiMessage(R.string.camera_unavailable))
                else { invite = it; vm.note(UiMessage(R.string.scan_complete)) }
            }
            TextButton({ scanning = false }) { Text(stringResource(R.string.stop_scanning)) }
        } else OutlinedButton({ camera.launch(Manifest.permission.CAMERA) }, enabled = !state.busy) {
            Text(stringResource(R.string.scan_qr))
        }
        OutlinedTextField(invite, { invite = it }, modifier = Modifier.fillMaxWidth(), maxLines = 3,
            label = { Text(stringResource(R.string.pairing_invite)) }, visualTransformation = PasswordVisualTransformation())
        OutlinedTextField(address, { address = it }, modifier = Modifier.fillMaxWidth(), singleLine = true,
            label = { Text(stringResource(R.string.pairing_address)) }, placeholder = { Text(stringResource(R.string.pairing_example)) })
        OutlinedTextField(name, { name = it }, modifier = Modifier.fillMaxWidth(), singleLine = true,
            label = { Text(stringResource(R.string.computer_name)) })
        Button({ scanning = false; vm.pair(invite, address, name) }, enabled = !state.busy && invite.isNotBlank(),
            modifier = Modifier.fillMaxWidth()) { Text(stringResource(R.string.verify_invite)) }
    }
}
