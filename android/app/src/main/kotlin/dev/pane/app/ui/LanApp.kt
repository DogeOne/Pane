@file:OptIn(androidx.compose.material3.ExperimentalMaterial3Api::class)

package dev.pane.app.ui

import android.Manifest
import android.content.Intent
import android.os.Build
import android.provider.Settings
import android.text.format.Formatter
import androidx.activity.compose.BackHandler
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.result.contract.ActivityResultContracts.RequestPermission
import androidx.compose.foundation.*
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material3.*
import androidx.compose.material3.pulltorefresh.PullToRefreshBox
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.input.PasswordVisualTransformation
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import androidx.core.net.toUri
import dev.pane.app.MainActivity
import dev.pane.app.lan.*
import java.time.Instant

@Composable internal fun LanApp(vm: LanViewModel, activity: MainActivity, pip: Boolean) {
    val state = vm.state
    BackHandler(state.screen != Screen.COMPUTERS) { vm.back() }
    if (state.screen == Screen.PLAYER) {
        vm.playback?.let { PlayerScreen(activity, it, pip, vm::back) }
        return
    }
    if (pip) {
        Box(Modifier.fillMaxSize().background(Color.Black))
        return
    }
    Column(Modifier.fillMaxSize().safeDrawingPadding().padding(horizontal = 20.dp)) {
        Row(Modifier.fillMaxWidth().padding(vertical = 12.dp), verticalAlignment = Alignment.CenterVertically) {
            if (state.screen != Screen.COMPUTERS) TextButton(vm::back) { Text("Back") }
            Text(when (state.screen) {
                Screen.PAIR -> "Pair a PC"
                Screen.SHARES -> "Shares"
                Screen.FOLDER -> "Files"
                else -> "Pane"
            }, Modifier.weight(1f), style = MaterialTheme.typography.headlineMedium)
            Surface(shape = RoundedCornerShape(20.dp),
                color = if (state.available) Color(0xffc1f3e1) else Color(0xffffe8d0)) {
                Text(state.connection.label, Modifier.padding(12.dp, 7.dp), style = MaterialTheme.typography.labelMedium)
            }
        }
        if (state.busy) LinearProgressIndicator(Modifier.fillMaxWidth())
        Text("Last sync  " + (state.lastSyncUtc?.let { Instant.ofEpochSecond(it).toString() } ?: "Never"),
            style = MaterialTheme.typography.bodySmall, modifier = Modifier.padding(vertical = 6.dp))
        state.message?.let {
            Surface(Modifier.fillMaxWidth(), shape = MaterialTheme.shapes.medium, color = Color(0xffe3edea)) {
                Text(it, Modifier.padding(14.dp))
            }
        }
        when (state.screen) {
            Screen.COMPUTERS -> Computers(vm, activity)
            Screen.PAIR -> PairComputer(vm, activity)
            else -> Browser(vm, activity)
        }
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
            Text("TLS 1.3  ·  HTTP/2  ·  ${it.activeShares} shares  ·  mDNS ${if (it.mdns) "on" else "off"}")
            if (state.available) OutlinedButton(vm::refresh, enabled = !state.busy) { Text("Browse shares") }
        }
        Text("Local network", style = MaterialTheme.typography.titleLarge)
        Text(vm.grant.guidance, style = MaterialTheme.typography.bodyMedium)
        if (broad) {
            OutlinedButton({ vm.note("Looking for nearby computers…"); vm.discovery.discover() }) { Text("Find computers") }
            OutlinedTextField(manual, { manual = it }, singleLine = true, modifier = Modifier.fillMaxWidth(),
                label = { Text("Business IP and port · optional") }, placeholder = { Text("192.168.1.10:44771") })
        } else if (Build.VERSION.SDK_INT >= 37) {
            if (vm.grant != LanPermission.PERMANENTLY_DENIED) {
                Button({ ask.launch(LAN_PERMISSION) }) { Text("Allow local network") }
            }
            OutlinedButton({ vm.discovery.pick() }) { Text("Choose one computer") }
            TextButton({
                activity.startActivity(Intent(Settings.ACTION_APPLICATION_DETAILS_SETTINGS,
                    "package:${activity.packageName}".toUri()))
            }) { Text("Open app settings") }
        }
        vm.discovered.forEachIndexed { index, hint ->
            FilterChip(selected = vm.selected === hint, onClick = { vm.select(hint) },
                label = { Text("Nearby PC ${index + 1}  ·  ${hint.fingerprintPrefix.takeLast(6)}") })
        }
        HorizontalDivider()
        Text("Your computers", style = MaterialTheme.typography.titleLarge)
        if (state.computers.isEmpty()) Text("Create an invitation with panectl pair on your PC.")
        state.computers.forEach { computer ->
            ElevatedCard(Modifier.fillMaxWidth()) {
                Column(Modifier.padding(16.dp)) {
                    Text(computer.name, style = MaterialTheme.typography.titleMedium)
                    if (computer.revoked) Text("Revoked") else Row {
                        TextButton({ vm.connect(computer, manual) }, enabled = !state.busy) { Text("Connect") }
                        TextButton({ confirm = computer }, enabled = !state.busy) { Text("Revoke") }
                    }
                }
            }
        }
        Button(vm::pairingScreen, enabled = !state.busy, modifier = Modifier.fillMaxWidth()) { Text("Pair a computer") }
        TextButton({ rotate = true }, enabled = !state.busy) { Text("Rotate phone identity") }
    }
    if (rotate || confirm != null) {
        val dismiss = { rotate = false; confirm = null }
        AlertDialog(onDismissRequest = dismiss,
            title = { Text(if (rotate) "Replace this phone’s identity?" else "Revoke this local pairing?") },
            text = { Text(if (rotate) "This disconnects every computer and removes all local pairings, favorites and progress. Pair each PC again."
                else "Disconnect this PC and remove its local pairing and history. Also revoke the old phone on the PC with panectl revoke.") },
            confirmButton = { TextButton({ vm.retire(confirm?.id); dismiss() }) { Text(if (rotate) "Rotate" else "Revoke") } },
            dismissButton = { TextButton(dismiss) { Text("Cancel") } })
    }
}

@Composable private fun PairComputer(vm: LanViewModel, activity: MainActivity) {
    var invite by remember { mutableStateOf("") }
    var address by remember { mutableStateOf("") }
    var name by remember { mutableStateOf("My PC") }
    var scanning by remember { mutableStateOf(false) }
    val camera = rememberLauncherForActivityResult(RequestPermission()) {
        scanning = it
        if (!it) vm.note("Camera access denied. Paste the invitation below.")
    }
    val state = vm.state
    Column(Modifier.verticalScroll(rememberScrollState()).padding(vertical = 16.dp),
        verticalArrangement = Arrangement.spacedBy(14.dp)) {
        if (state.sas != null) {
            Text("核对码  ·  Verification code", style = MaterialTheme.typography.titleLarge)
            Text(state.sas, fontSize = 44.sp, letterSpacing = 5.sp, fontFamily = FontFamily.Monospace)
            Text("Compare all six digits with panectl pair. Confirm on the PC only if they match.")
            Text("Waiting for the PC…")
            OutlinedButton(vm::back) { Text("Cancel") }
            return@Column
        }
        Text("Scan the QR code from panectl pair, or paste its invitation. Scanning works offline.")
        if (scanning) {
            OfflineScanner(activity) {
                scanning = false
                if (it == null) vm.note("Camera unavailable. Paste the invitation below.")
                else { invite = it; vm.note("Scan complete. Check the address and continue.") }
            }
            TextButton({ scanning = false }) { Text("Stop scanning") }
        } else OutlinedButton({ camera.launch(Manifest.permission.CAMERA) }, enabled = !state.busy) { Text("Scan QR code") }
        OutlinedTextField(invite, { invite = it }, modifier = Modifier.fillMaxWidth(), maxLines = 3,
            label = { Text("Pairing link or invite JSON") }, visualTransformation = PasswordVisualTransformation())
        OutlinedTextField(address, { address = it }, modifier = Modifier.fillMaxWidth(), singleLine = true,
            label = { Text("Pairing IP and port · optional") }, placeholder = { Text("192.168.1.10:44772") })
        OutlinedTextField(name, { name = it }, modifier = Modifier.fillMaxWidth(), singleLine = true,
            label = { Text("Computer name") })
        Button({ scanning = false; vm.pair(invite, address, name) }, enabled = !state.busy && invite.isNotBlank(),
            modifier = Modifier.fillMaxWidth()) { Text("Verify invitation") }
    }
}

@Composable private fun Browser(vm: LanViewModel, activity: MainActivity) {
    val state = vm.state
    if (!state.available) {
        Text("Browsing paused. Reconnect from Your computers.", Modifier.padding(vertical = 20.dp))
        Button(vm::back) { Text("Your computers") }
        return
    }
    if (state.share != null) {
        Row(Modifier.horizontalScroll(rememberScrollState())) {
            TextButton({ vm.open(state.share) }) { Text(state.share.id) }
            val parts = state.path.split('/').filter { it.isNotEmpty() }
            parts.forEachIndexed { i, name ->
                TextButton({ vm.open(state.share, parts.take(i + 1).joinToString("/")) }) { Text("/  $name") }
            }
        }
    }
    PullToRefreshBox(isRefreshing = state.busy, onRefresh = vm::refresh, modifier = Modifier.fillMaxSize()) {
        key(state.share, state.path) {
            LazyColumn(Modifier.fillMaxSize(), contentPadding = PaddingValues(vertical = 12.dp),
                verticalArrangement = Arrangement.spacedBy(8.dp)) {
                if (state.empty) item {
                    Text(if (state.screen == Screen.SHARES) "No authorized shares. Add a share on the PC."
                        else "This folder is empty.", Modifier.padding(16.dp))
                }
                if (state.screen == Screen.SHARES) items(state.shares) { share ->
                    FileRow(share.id, when {
                        !share.browse -> "Browse permission denied"
                        !share.preview || !share.stat -> "Browse only"
                        else -> "Browse and play"
                    }, !state.busy) { vm.open(share) }
                } else items(state.entries) { entry ->
                    val type = entry.name.substringAfterLast('.', "File").uppercase().take(12)
                    FileRow(entry.name, if (entry.directory) "Folder" else
                        "$type  ·  " + Formatter.formatFileSize(activity, entry.version.size), !state.busy) { vm.choose(entry) }
                }
                if (state.nextCursor != null && state.share != null) item {
                    OutlinedButton({ vm.open(state.share, state.path, state.nextCursor) },
                        modifier = Modifier.fillMaxWidth(), enabled = !state.busy) { Text("Load more") }
                }
            }
        }
    }
}

@Composable private fun FileRow(title: String, detail: String, enabled: Boolean, choose: () -> Unit) {
    Surface(onClick = choose, enabled = enabled, shape = MaterialTheme.shapes.medium, modifier = Modifier.fillMaxWidth()) {
        ListItem(headlineContent = { Text(title, maxLines = 2, overflow = TextOverflow.Ellipsis) },
            supportingContent = { Text(detail) }, trailingContent = { Text("›", fontSize = 24.sp) })
    }
}
