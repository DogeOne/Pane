@file:OptIn(androidx.compose.material3.ExperimentalMaterial3Api::class)

package dev.pane.app.ui

import android.content.Intent
import android.os.Build
import android.provider.Settings
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.result.contract.ActivityResultContracts.RequestPermission
import androidx.compose.foundation.*
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.KeyboardActions
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.rotate
import androidx.compose.ui.focus.FocusRequester
import androidx.compose.ui.focus.focusRequester
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.semantics.stateDescription
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.input.ImeAction
import androidx.compose.ui.text.style.TextAlign
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.core.net.toUri
import dev.pane.app.MainActivity
import dev.pane.app.R
import dev.pane.app.data.RemoteAddresses
import dev.pane.app.data.target
import dev.pane.app.lan.*
import dev.pane.app.transport.isValidSignalUrl

private val cardShape = RoundedCornerShape(18.dp)
private val cardBorder = BorderStroke(1.dp, Color(0xffdce8e3))

@Composable internal fun HomeTopBar(vm: LanViewModel, activity: MainActivity) {
    var settings by remember { mutableStateOf(false) }
    var rotate by remember { mutableStateOf(false) }
    val state = vm.state
    Row(Modifier.fillMaxWidth().padding(vertical = 8.dp), verticalAlignment = Alignment.CenterVertically) {
        Row(Modifier.weight(1f), verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.spacedBy(10.dp)) {
            Text(stringResource(R.string.app_name), style = MaterialTheme.typography.headlineMedium,
                fontWeight = FontWeight.Bold, maxLines = 1)
            PathPill(state.pathMode.takeIf { state.available }, compact = true)
        }
        GlyphButton(Glyph.Add, R.string.pair_computer, enabled = !state.busy, click = vm::pairingScreen)
        GlyphButton(Glyph.Settings, R.string.settings) { settings = true }
    }
    LaunchedEffect(vm) { vm.checkAutomatically() }
    vm.update?.let { release ->
        var dismissed by remember(release.tag) { mutableStateOf(false) }
        if (!dismissed) Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
            TextButton({ settings = true }, Modifier.weight(1f)) {
                Text(stringResource(R.string.update_available, release.tag))
            }
            GlyphButton(Glyph.Close, R.string.close) { dismissed = true }
        }
    }
    if (settings) SettingsSheet(vm, activity, rotate = { settings = false; rotate = true }, dismiss = { settings = false })
    if (rotate) RetireDialog(vm, null) { rotate = false }
}

@Composable private fun PathPill(mode: TransportPathMode?, compact: Boolean = false) {
    val label = when {
        mode == null -> R.string.home_disconnected
        compact && mode == TransportPathMode.WAN_IPV6 -> R.string.home_ipv6
        compact && mode == TransportPathMode.WAN_IPV4 -> R.string.home_ipv4
        compact && mode == TransportPathMode.P2P_DIRECT -> R.string.home_p2p
        else -> mode.labelRes
    }
    val color = if (mode == null) MaterialTheme.colorScheme.onSurfaceVariant else MaterialTheme.colorScheme.primary
    Surface(shape = CircleShape, color = if (compact) color.copy(alpha = 0.09f) else Color.White.copy(alpha = 0.8f)) {
        Row(Modifier.padding(horizontal = 10.dp, vertical = 5.dp), verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.spacedBy(6.dp)) {
            Box(Modifier.size(6.dp).background(color, CircleShape))
            Text(stringResource(label), style = MaterialTheme.typography.labelMedium,
                color = color, maxLines = 1, overflow = TextOverflow.Ellipsis)
        }
    }
}

@Composable internal fun HomeScreen(vm: LanViewModel, activity: MainActivity) {
    val state = vm.state
    val empty = state.computers.isEmpty()
    val broad = vm.grant == LanPermission.GRANTED || vm.grant == LanPermission.NOT_REQUIRED
    val needsPermission = Build.VERSION.SDK_INT >= 37 && !broad && vm.grant != LanPermission.SYSTEM_PICKER_GRANTED
    var expanded by remember(empty) { mutableStateOf(empty || needsPermission) }
    LaunchedEffect(vm.grant) { if (needsPermission) expanded = true }
    var manual by remember(vm.selected) { mutableStateOf("") }
    var editingLan by remember { mutableStateOf<Computer?>(null) }
    var editing by remember { mutableStateOf<Computer?>(null) }
    var revoking by remember { mutableStateOf<Computer?>(null) }
    val scroll = rememberScrollState()
    val addressFocus = remember { FocusRequester() }
    var reveal by remember { mutableStateOf(false) }
    var focusAddress by remember { mutableStateOf(false) }
    fun find() {
        manual = ""
        vm.note(UiMessage(R.string.searching))
        vm.discovery.discover()
    }
    fun connect(pc: Computer) {
        vm.connect(pc, if (expanded && broad) manual else "")
    }
    Column(Modifier.fillMaxWidth().verticalScroll(scroll).padding(top = 8.dp, bottom = 24.dp),
        verticalArrangement = Arrangement.spacedBy(12.dp)) {
        if (state.available) ConnectedCard(vm)
        PendingPairingCard(vm)
        Text(stringResource(R.string.your_computers), style = MaterialTheme.typography.titleLarge,
            fontWeight = FontWeight.SemiBold, modifier = Modifier.padding(top = 4.dp))
        if (state.failedHost != null || state.handoffHost != null || state.message != null) {
            RecoveryCard(vm, activity, retry = { pc ->
                vm.connect(pc, "", useSaved = broad && vm.lanAddress(pc.id) != null)
            }, remote = { editing = it },
                discover = {
                    expanded = true
                    reveal = true
                    if (broad) find()
                },
                edit = { address ->
                    expanded = true
                    manual = address
                    focusAddress = true
                    reveal = true
                })
        }
        if (empty) WelcomeCard(vm)
        state.computers.forEach { pc ->
            key(pc.id) {
                val active = vm.isConnected(pc.id)
                ComputerCard(pc, vm.lanAddress(pc.id), vm.remoteAddresses(pc.id), active, !state.busy,
                    open = { if (active) vm.showShares() else connect(pc) },
                    editLan = { editingLan = pc }, remote = { editing = pc }, revoke = { revoking = pc })
            }
        }
        DiscoveryCard(vm, activity, expanded, { expanded = !expanded }, broad, ::find, addressFocus, manual) { manual = it }
    }

    if (expanded && reveal) LaunchedEffect(broad) {
        // The expanded field must be laid out before it can take focus.
        withFrameNanos { }
        scroll.animateScrollTo(scroll.maxValue)
        if (focusAddress && broad) addressFocus.requestFocus()
        focusAddress = false
        reveal = false
    }
    editingLan?.let { pc ->
        LanAddressDialog(pc, vm, broad, dismiss = { editingLan = null }) { address, connect ->
            manual = ""
            editingLan = null
            vm.saveLanAddress(pc.id, address, connect)
        }
    }
    editing?.let { RemoteAddressDialog(it, vm) { editing = null } }
    revoking?.let { RetireDialog(vm, it) { revoking = null } }
}

@Composable private fun ConnectedCard(vm: LanViewModel) {
    val state = vm.state
    Surface(Modifier.fillMaxWidth(), shape = cardShape, color = MaterialTheme.colorScheme.primaryContainer) {
        Column(Modifier.padding(18.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
            Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                Text(vm.computerName ?: stringResource(R.string.default_pc_name), Modifier.weight(1f),
                    style = MaterialTheme.typography.titleLarge, fontWeight = FontWeight.Bold,
                    maxLines = 1, overflow = TextOverflow.Ellipsis)
                PathPill(state.pathMode)
            }
            val timing = state.diagnostics?.rttMs?.let { stringResource(R.string.endpoint_rtt, it) }
            Text(listOfNotNull(state.icePair ?: state.activeEndpoint, timing).joinToString(" · "),
                style = MaterialTheme.typography.bodyMedium, color = MaterialTheme.colorScheme.onSurfaceVariant)
            Button(vm::showShares, Modifier.fillMaxWidth().heightIn(min = 48.dp), enabled = !state.busy) {
                Icon(Glyph.Folder.image, null, Modifier.size(20.dp))
                Spacer(Modifier.width(8.dp))
                Text(stringResource(R.string.browse_shares))
            }
        }
    }
}

@Composable private fun ComputerBadge(large: Boolean = false) {
    Surface(shape = RoundedCornerShape(if (large) 20.dp else 13.dp), color = MaterialTheme.colorScheme.primaryContainer) {
        Icon(Glyph.Computer.image, null, Modifier.padding(if (large) 16.dp else 10.dp)
            .size(if (large) 36.dp else 24.dp), tint = MaterialTheme.colorScheme.primary)
    }
}

@Composable private fun WelcomeCard(vm: LanViewModel) {
    Surface(Modifier.fillMaxWidth(), shape = cardShape, border = cardBorder) {
        Column(Modifier.padding(horizontal = 22.dp, vertical = 26.dp), horizontalAlignment = Alignment.CenterHorizontally,
            verticalArrangement = Arrangement.spacedBy(12.dp)) {
            ComputerBadge(large = true)
            Text(stringResource(R.string.welcome), style = MaterialTheme.typography.titleLarge, fontWeight = FontWeight.Bold)
            Text(stringResource(R.string.no_computers), textAlign = TextAlign.Center,
                color = MaterialTheme.colorScheme.onSurfaceVariant, style = MaterialTheme.typography.bodyMedium)
            Button(vm::pairingScreen, Modifier.fillMaxWidth().heightIn(min = 48.dp), enabled = !vm.state.busy) {
                Icon(Glyph.Add.image, null, Modifier.size(20.dp))
                Spacer(Modifier.width(8.dp))
                Text(stringResource(R.string.pair_computer))
            }
        }
    }
}

@Composable private fun ComputerCard(
    pc: Computer, address: String?, remoteAddresses: RemoteAddresses, active: Boolean, enabled: Boolean,
    open: () -> Unit, editLan: () -> Unit, remote: () -> Unit, revoke: () -> Unit
) {
    var menu by remember { mutableStateOf(false) }
    val canOpen = enabled && !pc.revoked
    Surface(onClick = open, enabled = canOpen, modifier = Modifier.fillMaxWidth(),
        shape = cardShape, border = cardBorder) {
        Column(Modifier.padding(16.dp), verticalArrangement = Arrangement.spacedBy(10.dp)) {
            Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(12.dp)) {
                ComputerBadge()
                Column(Modifier.weight(1f), verticalArrangement = Arrangement.spacedBy(3.dp)) {
                    Text(pc.name, fontWeight = FontWeight.Bold, style = MaterialTheme.typography.titleMedium,
                        maxLines = 1, overflow = TextOverflow.Ellipsis)
                    if (pc.revoked) Text(stringResource(R.string.connection_revoked),
                        style = MaterialTheme.typography.labelMedium, color = MaterialTheme.colorScheme.error)
                    else ComputerAddress(address, remoteAddresses)
                }
                if (!pc.revoked) Box {
                    GlyphButton(Glyph.MoreVertical, R.string.computer_options, enabled = enabled) { menu = true }
                    DropdownMenu(menu, { menu = false }) {
                        DropdownMenuItem(text = { Text(stringResource(R.string.edit_lan_address)) },
                            onClick = { menu = false; editLan() }, enabled = enabled)
                        DropdownMenuItem(text = { Text(stringResource(R.string.remote_address)) },
                            onClick = { menu = false; remote() }, enabled = enabled)
                        DropdownMenuItem(text = { Text(stringResource(R.string.revoke), color = MaterialTheme.colorScheme.error) },
                            onClick = { menu = false; revoke() }, enabled = enabled)
                    }
                }
            }
            if (!pc.revoked) Button(open, Modifier.align(Alignment.End), enabled = canOpen) {
                Text(stringResource(if (active) R.string.open_computer else R.string.connect))
            }
        }
    }
}

@Composable private fun ComputerAddress(address: String?, remote: RemoteAddresses) {
    Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(6.dp)) {
        if (address != null) Text(address, Modifier.weight(1f, fill = false),
            style = MaterialTheme.typography.bodySmall, maxLines = 1, overflow = TextOverflow.Ellipsis,
            color = MaterialTheme.colorScheme.onSurfaceVariant)
        val target = remote.candidates.firstOrNull() ?: return@Row
        val mode = if (target.address == null && target.authority() == remote.last) remote.lastMode else target.mode
        val detail = when {
            target.address == null && target.authority() != remote.last -> "DDNS"
            mode == TransportPathMode.WAN_IPV6 -> "IPv6"
            mode == TransportPathMode.WAN_IPV4 -> "IPv4"
            else -> stringResource((mode ?: target.mode).labelRes)
        }
        Surface(shape = CircleShape, color = MaterialTheme.colorScheme.primaryContainer) {
            Text(stringResource(R.string.remote_ready, detail), Modifier.padding(7.dp, 3.dp),
                style = MaterialTheme.typography.labelSmall, color = MaterialTheme.colorScheme.primary,
                maxLines = 1, overflow = TextOverflow.Ellipsis)
        }
    }
}

@Composable private fun RecoveryCard(
    vm: LanViewModel, activity: MainActivity, retry: (Computer) -> Unit,
    remote: (Computer) -> Unit, discover: () -> Unit, edit: (String) -> Unit
) {
    val state = vm.state
    val host = state.failedHost ?: state.handoffHost
    val pc = state.computers.firstOrNull { it.id == host && !it.revoked }
    val message = state.message?.resolve(activity)
    val attempted = state.failedEndpoint
    Surface(Modifier.fillMaxWidth(), shape = cardShape,
        color = if (host == null) Color(0xffe3edea) else Color(0xffffefdf)) {
        Column(Modifier.padding(14.dp), verticalArrangement = Arrangement.spacedBy(6.dp)) {
            Text(message ?: stringResource(R.string.disconnected), style = MaterialTheme.typography.bodyMedium)
            if (attempted != null) Text(stringResource(R.string.endpoint_failed, attempted),
                style = MaterialTheme.typography.bodySmall)
            if (state.tried.isNotEmpty()) {
                val paths = state.tried.map {
                    stringResource(when (it) {
                        TransportPathMode.LAN -> R.string.local_network
                        TransportPathMode.P2P_DIRECT -> R.string.home_p2p
                        else -> R.string.path_remote
                    })
                }.distinct()
                Text(stringResource(R.string.paths_attempted, paths.joinToString(" → ")), style = MaterialTheme.typography.bodySmall)
            }
            state.diagnosis.hint?.let { hint ->
                Text(stringResource(hint), style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant)
            }
            if (pc != null) FlowRow(horizontalArrangement = Arrangement.spacedBy(6.dp)) {
                if (!state.available && vm.remoteAddresses(pc.id).effectiveSignalUrl.isNotEmpty()) {
                    OutlinedButton({ vm.tryP2p(pc) }, enabled = !state.busy) { Text(stringResource(R.string.try_p2p)) }
                }
                if (!state.handoffRemoteOnly) {
                    Button({ retry(pc) }, enabled = !state.busy) { Text(stringResource(R.string.retry)) }
                }
                if (vm.remoteAddresses(pc.id).hasRemotePath) {
                    OutlinedButton({
                        if (state.handoffHost != null) vm.switchToRemote() else vm.connect(pc, "", remoteOnly = true)
                    }, enabled = !state.busy) { Text(stringResource(R.string.remote_switch)) }
                }
                TextButton(discover, enabled = !state.busy) { Text(stringResource(R.string.find_computers)) }
                TextButton({ remote(pc) }, enabled = !state.busy) { Text(stringResource(R.string.remote_address)) }
                if (attempted != null && (state.tried.isEmpty() || state.tried.last() == TransportPathMode.LAN)) {
                    TextButton({ edit(attempted) }, enabled = !state.busy) { Text(stringResource(R.string.edit_address)) }
                }
            }
        }
    }
}

@Composable private fun DiscoveryCard(
    vm: LanViewModel, activity: MainActivity, expanded: Boolean, toggle: () -> Unit, broad: Boolean,
    find: () -> Unit, addressFocus: FocusRequester, manual: String, changeAddress: (String) -> Unit
) {
    val ask = rememberLauncherForActivityResult(RequestPermission()) {
        vm.permission.result(it, activity.shouldShowRequestPermissionRationale(LAN_PERMISSION))
    }
    Surface(Modifier.fillMaxWidth(), shape = cardShape, border = cardBorder) {
        Column {
            val description = stringResource(if (expanded) R.string.discovery_expanded else R.string.discovery_collapsed)
            Row(Modifier.fillMaxWidth().clickable(role = Role.Button, onClick = toggle)
                .semantics { stateDescription = description }.padding(16.dp),
                horizontalArrangement = Arrangement.spacedBy(10.dp), verticalAlignment = Alignment.CenterVertically) {
                Icon(Glyph.Search.image, null, Modifier.size(20.dp), tint = MaterialTheme.colorScheme.primary)
                Text(stringResource(R.string.discovery_title), Modifier.weight(1f), style = MaterialTheme.typography.titleSmall)
                Icon(Glyph.Expand.image, null, Modifier.size(20.dp).rotate(if (expanded) 180f else 0f))
            }
            if (expanded) Column(Modifier.padding(horizontal = 16.dp).padding(bottom = 16.dp),
                verticalArrangement = Arrangement.spacedBy(8.dp)) {
                if (broad) {
                    OutlinedButton(find, enabled = !vm.state.busy) { Text(stringResource(R.string.scan_lan)) }
                } else if (Build.VERSION.SDK_INT >= 37) {
                    if (vm.state.message?.id != vm.grant.guidanceRes) {
                        Text(stringResource(vm.grant.guidanceRes), style = MaterialTheme.typography.bodyMedium)
                    }
                    FlowRow(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                        if (vm.grant != LanPermission.PERMANENTLY_DENIED) {
                            Button({ ask.launch(LAN_PERMISSION) }) { Text(stringResource(R.string.allow_network)) }
                        }
                        OutlinedButton({ vm.discovery.pick() }) { Text(stringResource(R.string.choose_computer)) }
                        TextButton({
                            activity.startActivity(Intent(Settings.ACTION_APPLICATION_DETAILS_SETTINGS,
                                "package:${activity.packageName}".toUri()))
                        }) { Text(stringResource(R.string.open_settings)) }
                    }
                }
                if (vm.discovered.isNotEmpty()) FlowRow(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                    vm.discovered.forEachIndexed { index, hint ->
                        FilterChip(selected = vm.selected === hint, onClick = { vm.select(hint) },
                            label = { Text(stringResource(R.string.nearby_pc, index + 1, hint.fingerprintPrefix.takeLast(6))) })
                    }
                }
                if (broad) {
                    val invalid = remember(manual) { manual.isNotBlank() && parseLanAddress(manual) == null }
                    OutlinedTextField(manual, changeAddress, singleLine = true, isError = invalid,
                        modifier = Modifier.fillMaxWidth().focusRequester(addressFocus), shape = RoundedCornerShape(12.dp),
                        label = { Text(stringResource(R.string.business_address)) },
                        placeholder = { Text(stringResource(R.string.business_example)) },
                        supportingText = { Text(stringResource(if (invalid) R.string.invalid_endpoint else R.string.lan_address_hint)) },
                        keyboardOptions = KeyboardOptions(imeAction = ImeAction.Done),
                        keyboardActions = KeyboardActions(onDone = {
                            if (!invalid) {
                                defaultKeyboardAction(ImeAction.Done)
                                vm.connectManual(manual)
                            }
                        }))
                }
            }
        }
    }
}

@Composable private fun RetireDialog(vm: LanViewModel, pc: Computer?, dismiss: () -> Unit) {
    val rotate = pc == null
    AlertDialog(onDismissRequest = dismiss,
        title = { Text(stringResource(if (rotate) R.string.rotate_title else R.string.revoke_title)) },
        text = { Text(stringResource(if (rotate) R.string.rotate_details else R.string.revoke_details)) },
        confirmButton = {
            TextButton({ vm.retire(pc?.id); dismiss() }, enabled = !vm.state.busy) {
                Text(stringResource(if (rotate) R.string.rotate_confirm else R.string.revoke))
            }
        },
        dismissButton = { TextButton(dismiss) { Text(stringResource(R.string.cancel)) } })
}

@Composable private fun LanAddressDialog(
    pc: Computer, vm: LanViewModel, broad: Boolean, dismiss: () -> Unit, save: (String, Boolean) -> Unit
) {
    var value by remember(pc.id) { mutableStateOf(vm.lanAddress(pc.id).orEmpty()) }
    val valid = remember(value) { parseLanAddress(value) != null }
    val invalid = value.isNotBlank() && !valid
    val enabled = valid && !vm.state.busy
    AlertDialog(onDismissRequest = dismiss,
        title = { Text(stringResource(R.string.edit_lan_address)) },
        text = {
            Column(Modifier.verticalScroll(rememberScrollState()), verticalArrangement = Arrangement.spacedBy(8.dp)) {
                Text(pc.name, style = MaterialTheme.typography.titleSmall)
                OutlinedTextField(value, { value = it }, singleLine = true, isError = invalid,
                    modifier = Modifier.fillMaxWidth(), label = { Text(stringResource(R.string.business_address)) },
                    supportingText = { Text(stringResource(if (invalid) R.string.invalid_endpoint else R.string.lan_address_hint)) })
                if (!broad) Text(stringResource(vm.grant.guidanceRes), style = MaterialTheme.typography.bodySmall)
            }
        },
        confirmButton = {
            Button({ save(value, broad) }, enabled = enabled) {
                Text(stringResource(if (broad) R.string.save_and_connect else R.string.remote_save))
            }
        },
        dismissButton = {
            Row {
                TextButton(dismiss) { Text(stringResource(R.string.cancel)) }
                if (broad) TextButton({ save(value, false) }, enabled = enabled) {
                    Text(stringResource(R.string.save_only))
                }
            }
        })
}

@Composable private fun RemoteAddressDialog(pc: Computer, vm: LanViewModel, dismiss: () -> Unit) {
    val addresses = vm.remoteAddresses(pc.id)
    var value by remember(pc.id) { mutableStateOf(addresses.manual) }
    var mesh by remember(pc.id) { mutableStateOf(addresses.manualTarget?.mode == TransportPathMode.OVERLAY) }
    var signalUrl by remember(pc.id) { mutableStateOf(addresses.effectiveSignalUrl) }
    val parsed = remember(value) { runCatching { RemoteTarget.parse(value) }.getOrNull() }
    val privateAddress = parsed?.mode == TransportPathMode.LAN && parsed.address?.isLinkLocalAddress == false
    val valid = value.isEmpty() || (parsed != null && (parsed.mode != TransportPathMode.LAN || (mesh && privateAddress)))
    val trimmedSignal = signalUrl.trim()
    val signalValid = remember(trimmedSignal) { isValidSignalUrl(trimmedSignal) }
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
                OutlinedTextField(signalUrl, { signalUrl = it }, singleLine = true,
                    label = { Text(stringResource(R.string.signal_url_label)) },
                    isError = !signalValid,
                    supportingText = {
                        Text(stringResource(if (signalValid) R.string.signal_url_hint else R.string.signal_url_invalid))
                    },
                    modifier = Modifier.fillMaxWidth())
                HorizontalDivider()
                NetworkDiagnostics(vm, addresses)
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
            TextButton({
                vm.saveRemote(pc.id, value, mesh && privateAddress)
                if (trimmedSignal != addresses.effectiveSignalUrl || addresses.manualSignalUrl.isNotEmpty()) {
                    vm.saveSignalUrl(pc.id, if (trimmedSignal == addresses.syncedSignalUrl) "" else trimmedSignal)
                }
                dismiss()
            }, enabled = valid && signalValid) {
                Text(stringResource(R.string.remote_save))
            }
        },
        dismissButton = { TextButton(dismiss) { Text(stringResource(R.string.cancel)) } })
}

@Composable private fun NetworkDiagnostics(vm: LanViewModel, addresses: RemoteAddresses) {
    val network by remember(vm) { vm.observeNetworks() }.collectAsState(initial = null)
    val nat = when (addresses.natType) {
        "ipv6_direct" -> R.string.nat_ipv6_direct
        "cone" -> R.string.nat_cone
        "symmetric" -> R.string.nat_symmetric
        else -> R.string.nat_unknown
    }
    val source = when {
        addresses.manualSignalUrl.isNotEmpty() -> R.string.signal_manual
        addresses.syncedSignalUrl.isNotEmpty() -> R.string.signal_synced
        else -> R.string.signal_not_configured
    }
    Text(stringResource(R.string.network_diagnostics), style = MaterialTheme.typography.titleSmall)
    network?.let { phone ->
        Text(stringResource(R.string.diagnostics_phone), style = MaterialTheme.typography.labelMedium)
        FlowRow(horizontalArrangement = Arrangement.spacedBy(5.dp), verticalArrangement = Arrangement.spacedBy(4.dp)) {
            val labels = listOf(
                if (phone.lan) R.string.diagnostics_lan else R.string.diagnostics_no_lan,
                when {
                    phone.hasGlobalIpv6 -> R.string.diagnostics_ipv6
                    phone.wan -> R.string.diagnostics_ipv4
                    else -> R.string.diagnostics_no_wan
                },
                if (phone.overlayActive) R.string.diagnostics_overlay else R.string.diagnostics_no_overlay
            )
            labels.forEach { label ->
                Surface(shape = CircleShape, color = MaterialTheme.colorScheme.secondaryContainer) {
                    Text(stringResource(label), Modifier.padding(8.dp, 4.dp), style = MaterialTheme.typography.labelSmall)
                }
            }
        }
    }
    Text(stringResource(R.string.diagnostics_pc), style = MaterialTheme.typography.labelMedium)
    Text(stringResource(R.string.nat_signal_status, stringResource(nat), stringResource(source)),
        style = MaterialTheme.typography.bodySmall)
    if (addresses.effectiveSignalUrl.isNotEmpty()) {
        Text(stringResource(if (addresses.signalConnected) R.string.signal_connected else R.string.signal_configured),
            style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
    }
    Text(stringResource(R.string.diagnostics_stun, addresses.stunServers.size), style = MaterialTheme.typography.bodySmall)
    if (addresses.stunServers.isNotEmpty()) {
        Text(addresses.stunServers.joinToString("\n"), fontFamily = FontFamily.Monospace,
            style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
    }
}
