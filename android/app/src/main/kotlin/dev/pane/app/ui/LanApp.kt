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
import dev.pane.app.lan.*
import java.text.DateFormat
import java.time.Instant
import java.util.Date

@Composable internal fun LanApp(vm: LanViewModel, activity: MainActivity, pip: Boolean, gate: AuthGate) {
    val state = vm.state
    BackHandler(state.screen != Screen.COMPUTERS) { vm.back() }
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
    Column(Modifier.fillMaxSize().safeDrawingPadding().padding(horizontal = 16.dp)) {
        val folder = state.screen == Screen.FOLDER && state.share != null && state.available
        val session = state.screen == Screen.AGENT_SESSION
        if (session) {
            Row(Modifier.fillMaxWidth().padding(vertical = 4.dp), verticalAlignment = Alignment.CenterVertically) {
                GlyphButton(Glyph.Back, R.string.back, click = vm::back)
                Text(state.agentDetail?.session?.title ?: stringResource(state.screen.title), Modifier.weight(1f),
                    maxLines = 1, overflow = TextOverflow.Ellipsis, style = MaterialTheme.typography.titleLarge)
                ConnectionBadge(state)
            }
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
        when (state.screen) {
            Screen.COMPUTERS -> Computers(vm, activity)
            Screen.PAIR -> PairComputer(vm, activity)
            Screen.AGENT_SESSION -> AgentSessionScreen(vm, gate)
            else -> Browser(vm, gate, activity::pickDocument)
        }
    }
}

@Composable private fun ConnectionBadge(state: LanState, modifier: Modifier = Modifier) {
    Surface(modifier, shape = RoundedCornerShape(20.dp),
        color = if (state.available) Color(0xffc1f3e1) else Color(0xffffe8d0)) {
        Text(stringResource(state.connection.labelRes), Modifier.padding(12.dp, 7.dp), style = MaterialTheme.typography.labelMedium)
    }
}

@Composable private fun Computers(vm: LanViewModel, activity: MainActivity) {
    val state = vm.state
    var manual by remember(vm.selected) { mutableStateOf("") }
    var confirm by remember { mutableStateOf<Computer?>(null) }
    var rotate by remember { mutableStateOf(false) }
    val ask = rememberLauncherForActivityResult(RequestPermission()) {
        vm.permission.result(it, activity.shouldShowRequestPermissionRationale(LAN_PERMISSION))
    }
    val broad = vm.grant == LanPermission.GRANTED || vm.grant == LanPermission.NOT_REQUIRED
    Column(Modifier.verticalScroll(rememberScrollState()).padding(vertical = 12.dp),
        verticalArrangement = Arrangement.spacedBy(12.dp)) {
        state.diagnostics?.let {
            val mdns = stringResource(if (it.mdns) R.string.mdns_on else R.string.mdns_off)
            Text(stringResource(R.string.diagnostics, it.activeShares, mdns))
            if (state.available) OutlinedButton(vm::showShares, enabled = !state.busy) { Text(stringResource(R.string.browse_shares)) }
        }
        Text(stringResource(R.string.local_network), style = MaterialTheme.typography.titleLarge)
        Text(stringResource(vm.grant.guidanceRes), style = MaterialTheme.typography.bodyMedium)
        if (broad) {
            OutlinedButton({
                vm.note(UiMessage(R.string.searching))
                vm.discovery.discover()
            }) { Text(stringResource(R.string.find_computers)) }
            OutlinedTextField(manual, { manual = it }, singleLine = true, modifier = Modifier.fillMaxWidth(),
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
        if (state.computers.isEmpty()) Text(stringResource(R.string.no_computers))
        state.computers.forEach { computer ->
            ElevatedCard(Modifier.fillMaxWidth()) {
                Column(Modifier.padding(16.dp)) {
                    Text(computer.name, style = MaterialTheme.typography.titleMedium)
                    if (computer.revoked) Text(stringResource(R.string.connection_revoked)) else Row {
                        TextButton({ vm.connect(computer, manual) }, enabled = !state.busy) { Text(stringResource(R.string.connect)) }
                        TextButton({ confirm = computer }, enabled = !state.busy) { Text(stringResource(R.string.revoke)) }
                    }
                }
            }
        }
        Button(vm::pairingScreen, enabled = !state.busy, modifier = Modifier.fillMaxWidth()) { Text(stringResource(R.string.pair_computer)) }
        TextButton({ rotate = true }, enabled = !state.busy) { Text(stringResource(R.string.rotate_identity)) }
    }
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
