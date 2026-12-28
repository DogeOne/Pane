@file:OptIn(androidx.compose.material3.ExperimentalMaterial3Api::class)

package dev.pane.app.ui

import android.Manifest
import android.content.Intent
import android.os.Build
import android.provider.Settings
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
import androidx.compose.ui.focus.FocusRequester
import androidx.compose.ui.focus.focusRequester
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalConfiguration
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.input.PasswordVisualTransformation
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import androidx.core.net.toUri
import dev.pane.app.MainActivity
import dev.pane.app.R
import dev.pane.app.auth.AuthGate
import dev.pane.app.data.RemoteAddresses
import dev.pane.app.data.target
import dev.pane.app.lan.*
import java.text.DateFormat
import java.time.Instant
import java.util.Date

@Composable internal fun LanApp(vm: LanViewModel, activity: MainActivity, pip: Boolean, gate: AuthGate) {
    InstallStatusReceiver.ConfirmWhenUnlocked()
    val state = vm.state
    BackHandler(state.screen != Screen.COMPUTERS || state.transfer != null && !state.collapsed) { vm.back() }
    if (state.screen == Screen.PLAYER) {
        vm.playback?.let { PlayerScreen(activity, it, pip, vm) }
        return
    }
    if (pip) {
        Box(Modifier.fillMaxSize().background(Color.Black))
        return
    }
    if (state.screen == Screen.IMAGE) {
        ImageViewer(activity, vm)
        return
    }
    state.opened?.let { item ->
        key(item) { DirectOpen(vm, item) }
        return
    }
    Column(Modifier.fillMaxSize().safeDrawingPadding().padding(horizontal = 16.dp)) {
        val folder = state.screen == Screen.FOLDER && state.share != null && state.available
        val session = state.screen == Screen.AGENT_SESSION
        if (session) {
            AgentSessionHeader(vm)
        } else if (folder) {
            Row(Modifier.fillMaxWidth().padding(vertical = 4.dp), verticalAlignment = Alignment.CenterVertically) {
                GlyphButton(Glyph.Back, R.string.back, click = vm::back)
                Box(Modifier.weight(1f)) { Breadcrumbs(state, vm) }
                ConnectionBadge(state)
            }
        } else FlowRow(Modifier.fillMaxWidth().padding(vertical = 12.dp),
            horizontalArrangement = Arrangement.SpaceBetween, verticalArrangement = Arrangement.spacedBy(4.dp)) {
            Row(verticalAlignment = Alignment.CenterVertically) {
                if (state.screen != Screen.COMPUTERS) GlyphButton(Glyph.Back, R.string.back, click = vm::back)
                Text(if (state.screen == Screen.SHARES) vm.computerName ?: stringResource(state.screen.title)
                    else stringResource(state.screen.title), style = MaterialTheme.typography.headlineMedium, maxLines = 1)
            }
            ConnectionBadge(state, Modifier.align(Alignment.CenterVertically))
        }
        if (state.busy && state.transfer == null) LinearProgressIndicator(Modifier.fillMaxWidth())
        if (state.screen == Screen.SHARES || state.screen == Screen.COMPUTERS) {
            state.activeEndpoint?.let { authority ->
                val timing = state.diagnostics?.rttMs?.let { stringResource(R.string.endpoint_rtt, it) }
                Text(listOfNotNull(authority, timing).joinToString(" · "), style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant)
            }
        }
        if (!folder && !session && !state.agentsVisible) {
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
            if (vm.remoteAddresses(id).candidates.isNotEmpty()) {
                Button(vm::switchToRemote, enabled = !state.busy) { Text(stringResource(R.string.remote_switch)) }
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
                Row {
                    TextButton(vm::retryFailed, enabled = !state.busy) { Text(stringResource(R.string.transfer_retry)) }
                    TextButton(vm::dismissRetry) { Text(stringResource(R.string.close)) }
                }
            }
        }
        when (state.screen) {
            Screen.COMPUTERS -> Computers(vm, activity)
            Screen.PAIR -> PairComputer(vm, activity)
            Screen.AGENT_SESSION -> AgentSessionScreen(vm, gate)
            else -> Browser(vm, gate, activity::pickDocument)
        }
    }
}

@Composable private fun ConnectionBadge(state: LanState, modifier: Modifier = Modifier) {
    val mode = state.pathMode.takeIf { state.available }
    val color = when (mode) {
        TransportPathMode.LAN -> Color(0xffc1f3e1)
        TransportPathMode.WAN_IPV6, TransportPathMode.WAN_IPV4 -> Color(0xffcceaff)
        TransportPathMode.OVERLAY -> Color(0xffe0e1ff)
        null -> Color(0xffffe8d0)
    }
    Surface(modifier, shape = RoundedCornerShape(20.dp), color = color) {
        Text(stringResource(mode?.labelRes ?: state.connection.labelRes), Modifier.padding(12.dp, 7.dp),
            style = MaterialTheme.typography.labelMedium)
    }
}

@Composable private fun RemoteAddressDialog(pc: Computer, vm: LanViewModel, dismiss: () -> Unit) {
    val addresses = vm.remoteAddresses(pc.id)
    var value by remember(pc.id) { mutableStateOf(addresses.manual) }
    var mesh by remember(pc.id) { mutableStateOf(addresses.manualTarget?.mode == TransportPathMode.OVERLAY) }
    val parsed = remember(value) { runCatching { RemoteTarget.parse(value) }.getOrNull() }
    val privateAddress = parsed?.mode == TransportPathMode.LAN && parsed.address?.isLinkLocalAddress == false
    val valid = value.isEmpty() || (parsed != null && (parsed.mode != TransportPathMode.LAN || (mesh && privateAddress)))
    AlertDialog(onDismissRequest = dismiss,
        title = { Text(stringResource(R.string.remote_address)) },
        text = {
            Column(Modifier.verticalScroll(rememberScrollState()), verticalArrangement = Arrangement.spacedBy(8.dp)) {
                Text(pc.name, style = MaterialTheme.typography.titleSmall)
                OutlinedTextField(value, { value = it; mesh = false }, singleLine = true,
                    label = { Text(stringResource(R.string.remote_manual)) },
                    isError = !valid && !privateAddress, modifier = Modifier.fillMaxWidth())
                if (privateAddress) {
                    Row(verticalAlignment = Alignment.CenterVertically) {
                        Checkbox(mesh, { mesh = it })
                        Text(stringResource(R.string.remote_private), style = MaterialTheme.typography.bodySmall)
                    }
                } else if (!valid) {
                    Text(stringResource(R.string.remote_invalid), color = MaterialTheme.colorScheme.error)
                }
                Text(stringResource(R.string.remote_hint), style = MaterialTheme.typography.bodySmall)
                if (value.isNotEmpty()) TextButton({ value = ""; mesh = false }) {
                    Text(stringResource(R.string.remote_clear))
                }
                HorizontalDivider()
                Text(stringResource(R.string.remote_synced), style = MaterialTheme.typography.titleSmall)
                if (addresses.synced.isEmpty()) Text(stringResource(R.string.remote_sync_hint))
                addresses.synced.forEach { item ->
                    item.target()?.let { target ->
                        Text(listOf(stringResource(target.mode.labelRes), item.label).filter { it.isNotBlank() }
                            .distinct().joinToString(" · "), style = MaterialTheme.typography.labelMedium)
                        Text(target.authority(), fontFamily = FontFamily.Monospace, style = MaterialTheme.typography.bodySmall)
                    }
                }
            }
        },
        confirmButton = {
            TextButton({ vm.saveRemote(pc.id, value, mesh && privateAddress); dismiss() }, enabled = valid) {
                Text(stringResource(R.string.remote_save))
            }
        },
        dismissButton = { TextButton(dismiss) { Text(stringResource(R.string.cancel)) } })
}

@Composable private fun RemoteSummary(addresses: RemoteAddresses) {
    val target = addresses.candidates.firstOrNull() ?: return
    val mode = if (target.address == null && target.authority() == addresses.last) addresses.lastMode else target.mode
    val detail = if (target.address == null && target.authority() != addresses.last) "DDNS"
        else stringResource((mode ?: target.mode).labelRes)
    Text(stringResource(R.string.remote_ready, detail), style = MaterialTheme.typography.labelMedium,
        color = MaterialTheme.colorScheme.primary)
}

@Composable private fun Computers(vm: LanViewModel, activity: MainActivity) {
    val state = vm.state
    var manual by remember(vm.selected) { mutableStateOf("") }
    val addressFocus = remember { FocusRequester() }
    var confirm by remember { mutableStateOf<Computer?>(null) }
    var editing by remember { mutableStateOf<Computer?>(null) }
    var rotate by remember { mutableStateOf(false) }
    val ask = rememberLauncherForActivityResult(RequestPermission()) {
        vm.permission.result(it, activity.shouldShowRequestPermissionRationale(LAN_PERMISSION))
    }
    val broad = vm.grant == LanPermission.GRANTED || vm.grant == LanPermission.NOT_REQUIRED
    fun rediscover() {
        manual = ""
        vm.note(UiMessage(R.string.searching))
        vm.discovery.discover()
    }
    Column(Modifier.verticalScroll(rememberScrollState()).padding(vertical = 12.dp),
        verticalArrangement = Arrangement.spacedBy(12.dp)) {
        state.computers.firstOrNull { it.id == state.failedHost && !it.revoked }?.let { pc ->
            Surface(shape = MaterialTheme.shapes.large, color = MaterialTheme.colorScheme.errorContainer) {
                Column(Modifier.fillMaxWidth().padding(12.dp)) {
                    val attempted = state.failedEndpoint
                    if (attempted != null) Text(stringResource(R.string.endpoint_failed, attempted))
                    if (state.tried.isNotEmpty()) {
                        val paths = state.tried.map {
                            stringResource(if (it == TransportPathMode.LAN) R.string.local_network else R.string.path_remote)
                        }.distinct()
                        Text(stringResource(R.string.paths_attempted, paths.joinToString(" → ")))
                    }
                    FlowRow {
                        TextButton({ vm.connect(pc, manual) }, enabled = !state.busy) { Text(stringResource(R.string.agent_retry)) }
                        TextButton({
                            if (broad) rediscover()
                            else if (Build.VERSION.SDK_INT >= 37) vm.discovery.pick()
                        }) {
                            Text(stringResource(R.string.find_computers))
                        }
                        TextButton({ editing = pc }) { Text(stringResource(R.string.remote_edit)) }
                        if (attempted != null && state.tried.lastOrNull() == TransportPathMode.LAN) {
                            TextButton({
                                manual = attempted
                                addressFocus.requestFocus()
                            }, enabled = broad) { Text(stringResource(R.string.edit_address)) }
                        }
                    }
                }
            }
        }
        state.diagnostics?.let {
            val mdns = stringResource(if (it.mdns) R.string.mdns_on else R.string.mdns_off)
            Text(stringResource(R.string.diagnostics, it.activeShares, mdns))
            if (state.available) OutlinedButton(vm::showShares, enabled = !state.busy) { Text(stringResource(R.string.browse_shares)) }
        }
        Text(stringResource(R.string.local_network), style = MaterialTheme.typography.titleLarge)
        Text(stringResource(vm.grant.guidanceRes), style = MaterialTheme.typography.bodyMedium)
        if (broad) {
            if (state.failedHost == null) OutlinedButton(::rediscover) { Text(stringResource(R.string.find_computers)) }
            OutlinedTextField(manual, { manual = it }, singleLine = true, modifier = Modifier.fillMaxWidth().focusRequester(addressFocus),
                label = { Text(stringResource(R.string.business_address)) }, placeholder = { Text(stringResource(R.string.business_example)) })
        } else if (Build.VERSION.SDK_INT >= 37) {
            if (vm.grant != LanPermission.PERMANENTLY_DENIED) {
                Button({ ask.launch(LAN_PERMISSION) }) { Text(stringResource(R.string.allow_network)) }
            }
            OutlinedButton({ vm.discovery.pick() }) { Text(stringResource(R.string.choose_computer)) }
            TextButton({
                activity.startActivity(Intent(Settings.ACTION_APPLICATION_DETAILS_SETTINGS,
                    "package:${activity.packageName}".toUri()))
            }) { Text(stringResource(R.string.open_settings)) }
        }
        vm.discovered.forEachIndexed { index, hint ->
            FilterChip(selected = vm.selected === hint, onClick = { vm.select(hint) },
                label = { Text(stringResource(R.string.nearby_pc, index + 1, hint.fingerprintPrefix.takeLast(6))) })
        }
        HorizontalDivider()
        Text(stringResource(R.string.your_computers), style = MaterialTheme.typography.titleLarge)
        Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
            Text(stringResource(R.string.auto_connect), Modifier.weight(1f))
            Switch(vm.autoConnect, vm::rememberAutoConnect)
        }
        if (state.computers.isEmpty()) Text(stringResource(R.string.no_computers))
        state.computers.forEach { computer ->
            ElevatedCard(Modifier.fillMaxWidth()) {
                Column(Modifier.padding(16.dp)) {
                    Text(computer.name, style = MaterialTheme.typography.titleMedium)
                    if (computer.revoked) Text(stringResource(R.string.connection_revoked)) else {
                        vm.lanAddress(computer.id)?.let {
                            Text(stringResource(R.string.lan_address, it), style = MaterialTheme.typography.bodySmall)
                        }
                        RemoteSummary(vm.remoteAddresses(computer.id))
                        FlowRow {
                            TextButton({ vm.connect(computer, manual) }, enabled = !state.busy) { Text(stringResource(R.string.connect)) }
                            TextButton({ editing = computer }, enabled = !state.busy) { Text(stringResource(R.string.remote_address)) }
                            TextButton({ confirm = computer }, enabled = !state.busy) { Text(stringResource(R.string.revoke)) }
                        }
                    }
                }
            }
        }
        Button(vm::pairingScreen, enabled = !state.busy, modifier = Modifier.fillMaxWidth()) { Text(stringResource(R.string.pair_computer)) }
        TextButton({ rotate = true }, enabled = !state.busy) { Text(stringResource(R.string.rotate_identity)) }
    }
    editing?.let { RemoteAddressDialog(it, vm) { editing = null } }
    if (rotate || confirm != null) {
        val dismiss = { rotate = false; confirm = null }
        AlertDialog(onDismissRequest = dismiss,
            title = { Text(stringResource(if (rotate) R.string.rotate_title else R.string.revoke_title)) },
            text = { Text(stringResource(if (rotate) R.string.rotate_details else R.string.revoke_details)) },
            confirmButton = {
                TextButton({ vm.retire(confirm?.id); dismiss() }) {
                    Text(stringResource(if (rotate) R.string.rotate_confirm else R.string.revoke))
                }
            },
            dismissButton = { TextButton(dismiss) { Text(stringResource(R.string.cancel)) } })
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
