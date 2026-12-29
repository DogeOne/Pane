package dev.pane.app.ui

import android.app.Application
import android.content.*
import android.net.Uri
import android.os.Build
import android.os.IBinder
import androidx.compose.runtime.*
import androidx.core.content.edit
import androidx.lifecycle.AndroidViewModel
import androidx.lifecycle.viewModelScope
import dev.pane.app.R
import dev.pane.app.api.*
import dev.pane.app.auth.AuthGate
import dev.pane.app.auth.OperationAuthToken
import dev.pane.app.auth.OperationType
import dev.pane.app.auth.Target
import dev.pane.app.data.*
import dev.pane.app.lan.*
import dev.pane.app.netguard.AndroidPathMonitor
import dev.pane.app.netguard.DirectPathState
import dev.pane.app.netguard.MonitoredPath
import dev.pane.app.netguard.NetworkAvailability
import dev.pane.app.netguard.awaitNetwork
import dev.pane.app.netguard.networkAvailability
import dev.pane.app.player.*
import dev.pane.app.protocol.hex
import dev.pane.app.protocol.sha256
import dev.pane.app.transport.*
import dev.pane.app.transfer.PaneTransferService
import dev.pane.app.transfer.TransferQueue
import kotlinx.coroutines.*
import kotlinx.coroutines.channels.trySendBlocking
import kotlinx.coroutines.flow.buffer
import kotlinx.coroutines.flow.channelFlow
import java.io.IOException
import java.net.Inet6Address
import java.time.Instant
import javax.net.ssl.SSLException
import kotlin.coroutines.resume

internal class LanViewModel @JvmOverloads constructor(
    private val app: Application,
    val permission: LocalNetworkPermissionController = androidPermission(app),
    openRepository: () -> PaneRepository = { PaneRepository.open(app) },
    private val networks: () -> NetworkAvailability = { networkAvailability(app) },
    private val observeRemote: (RemoteTarget, (DirectPathState) -> Unit) -> MonitoredPath =
        { target, report -> AndroidPathMonitor(app, target, permission, report) },
    private val observePath: (Endpoint, (DirectPathState) -> Unit) -> MonitoredPath =
        { peer, report -> AndroidPathMonitor(app, peer, permission, report) }
) : AndroidViewModel(app), ServiceConnection {
    // An injected LAN-only monitor supplies its own hardware network.
    constructor(app: Application, openRepository: () -> PaneRepository,
                observePath: (Endpoint, (DirectPathState) -> Unit) -> MonitoredPath) :
        this(app, androidPermission(app), openRepository, { NetworkAvailability(true, false, false, null) },
            observePath = observePath)

    var state by mutableStateOf(LanState())
        private set
    var grant by mutableStateOf(permission.state)
        private set
    var discovered by mutableStateOf(listOf<DiscoveryHint>())
        private set
    var selected by mutableStateOf<DiscoveryHint?>(null)
        private set
    var playback by mutableStateOf<PlaybackController?>(null)
        private set

    private val prefs = app.getSharedPreferences("browser", Context.MODE_PRIVATE)
    private val remoteStore = RemoteEndpointStore(prefs)
    private var addresses by mutableStateOf(emptyMap<String, RemoteAddresses>())
    private var handoff: Job? = null
    fun remoteAddresses(id: String) = addresses[id] ?: RemoteAddresses()
    fun lanAddress(id: String) = saved[id]?.endpoint?.authority()
    fun saveLanAddress(id: String, address: String, connectAfterSave: Boolean = false) {
        val pc = state.computers.firstOrNull { it.id == id && !it.revoked } ?: return
        val remembered = saved[id] ?: return
        val peer = parseLanAddress(address) ?: return note(UiMessage(R.string.invalid_endpoint))
        run { repository ->
            withContext(Dispatchers.IO) {
                repository.saveLanAddress(id, peer)
                prefs.edit { putBoolean(verifiedEndpointKey(id), true) }
            }
            saved = saved + (id to remembered.copy(endpoint = peer))
            discovery.ignoreUntilNextScan(id)
            discovered = discovered.filterNot { it.id == id }
            if (selected?.id == id) selected = null
            if (connectAfterSave && foreground) connect(pc, peer.authority())
        }
    }
    fun saveRemote(id: String, address: String, overlay: Boolean = false) {
        if (state.computers.none { it.id == id && !it.revoked }) return
        remoteStore.setManual(id, address, overlay)
        addresses = addresses + (id to remoteStore.read(id))
    }
    private fun verifiedEndpointKey(id: String) = "verified_endpoint_$id"
    var autoConnect by mutableStateOf(prefs.getBoolean("autoConnect", false))
        private set
    private var recentId: String? = null

    fun rememberAutoConnect(enabled: Boolean) {
        autoConnect = enabled
        if (!enabled) handoff?.cancel()
        prefs.edit { putBoolean("autoConnect", enabled) }
    }

    // Start an open session once, then again only after a successful unlock.
    fun afterUnlock() {
        foreground()
        if (!autoConnect) return
        val generation = routeGeneration
        viewModelScope.launch {
            local.await() ?: return@launch
            if (generation != routeGeneration || !foreground || !autoConnect || api != null ||
                state.screen !in setOf(Screen.COMPUTERS, Screen.SHARES) || state.busy) return@launch
            val pc = state.computers.firstOrNull { it.id == (state.handoffHost ?: recentId) && !it.revoked } ?: return@launch
            if (state.handoffHost != null) scheduleHandoff(pc)
            else if (remoteAddresses(pc.id).candidates.isNotEmpty() || saved[pc.id]?.endpoint?.let(permission::grant) != null)
                connect(pc, "", useSaved = true)
        }
    }
    private var preferredSort = SortBy.entries.firstOrNull { it.name == prefs.getString("sort", null) } ?: SortBy.NAME
    private var preferredOrder = SortOrder.entries.firstOrNull { it.name == prefs.getString("order", null) } ?: SortOrder.ASC
    private var preferredView = ViewMode.entries.firstOrNull { it.name == prefs.getString("view", null) } ?: ViewMode.LIST
    private val folders = FolderHistory()
    val thumbnails = ThumbnailStore()
    val temporary = TemporaryOpens(app)
    private var expireHandoff: Job? = null
    private val previewJobs = mutableSetOf<Job>()
    private var filmstripLoad: Job? = null
    private var foreground = true
    private var lockDelayMs = 0L
    var sprite by mutableStateOf<Sprite?>(null)
        private set
    private data class RememberedLan(val fingerprint: String, val endpoint: Endpoint?)
    private var saved by mutableStateOf(emptyMap<String, RememberedLan>())
    // Local startup belongs to the ViewModel. A permission prompt or a route change may
    // cancel an action waiting for it, but must never cancel opening Room or loading PCs.
    private val local = viewModelScope.async {
        try {
            val repository = withContext(Dispatchers.IO) { openRepository() }
            repository.attachRemoteStore(remoteStore)
            reload(repository)
            repository
        } catch (e: CancellationException) {
            throw e
        } catch (_: Exception) {
            note(UiMessage(R.string.storage_unavailable))
            null
        }
    }
    private var host: String? = null
    fun isConnected(id: String) = state.available && host == id
    val computerName get() = state.computers.firstOrNull { it.id == host }?.name
    private var mediaOrigin: LanState? = null
    private var uploadFolder: SharePath? = null
    private var picked: List<Uri>? = null
    private var monitor: MonitoredPath? = null
    private var pickerLan = false
    private var api: PaneLanApi? = null
    private var pairing: PairingClient? = null
    private var action: Job? = null
    private var batch: TransferQueue? = null
    private var transferToken = 0
    private var uploadedWhileAway: SharePath? = null
    var retry by mutableStateOf<TransferQueue?>(null)
        private set
    private var agentObserver: Job? = null
    private var bound = false
    private var ready: PlaybackRequest? = null
    private var routeGeneration = 0L
    private val observer = permission.observe {
        app.mainExecutor.execute {
            grant = permission.state
            if (permission.grant() == null && grant != LanPermission.SYSTEM_PICKER_GRANTED) {
                selected = null
                discovered = emptyList()
                if (monitor?.guard?.mode == TransportPathMode.LAN) {
                    pathLost(DirectPathState.PAUSED_LAN_PERMISSION_MISSING)
                } else if (monitor == null && state.handoffHost == null && !state.busy &&
                    state.connection != Connection.REVOKED) {
                    // The initial Android 17 permission check can arrive after afterUnlock().
                    // Do not retire an unlocked remote attempt waiting for Room to open.
                    state = state.copy(connection = Connection.PERMISSION, message = UiMessage(grant.guidanceRes))
                }
            } else if (state.connection == Connection.PERMISSION) {
                state = state.copy(connection = Connection.OFFLINE, message = null)
            }
        }
    }
    val discovery = AndroidDiscovery(app, permission, { hint ->
        discovered = (discovered.filterNot { it.id == hint.id } + hint).takeLast(16)
        if (permission.state == LanPermission.SYSTEM_PICKER_GRANTED) select(hint)
    }, { note(UiMessage(R.string.discovery_stopped)) })

    init {
        permission.refresh()
        grant = permission.state
    }

    private suspend fun reload(repository: PaneRepository) {
        val (rows, settings) = withContext(Dispatchers.IO) { repository.hosts() to repository.settings() }
        lockDelayMs = settings.autoLockSeconds * 1000L
        saved = rows.filter { it.status == HostStatus.PAIRED }.associate { row ->
            val address = row.lanHint?.let { runCatching { Endpoint.parse(it) }.getOrNull() }
            // Older clients recorded a sync time but kept the pairing listener in lanHint.
            // An explicit edit or a successful connection disambiguates a custom port 44772.
            val business = if (address?.port == 44772 && !prefs.getBoolean(verifiedEndpointKey(row.hostId), false))
                address.copy(port = 44771) else address
            row.hostId to RememberedLan(row.hostSpkiSha256, business)
        }
        recentId = rows.firstOrNull { it.status == HostStatus.PAIRED && it.lastConnectedAtUtc != null }?.hostId
        rows.filter { it.status == HostStatus.REVOKED }.forEach { remoteStore.forget(it.hostId) }
        addresses = rows.filter { it.status == HostStatus.PAIRED }.associate { it.hostId to remoteStore.read(it.hostId) }
        state = state.copy(computers = rows.map { Computer(it.hostId, it.displayName, it.status == HostStatus.REVOKED) },
            lastSyncUtc = settings.lastSyncUtc)
    }

    fun note(message: UiMessage?) { state = state.copy(message = message) }

    private fun run(block: suspend (PaneRepository) -> Unit) {
        if (state.busy) return
        stopAgentFeed()
        state = state.copy(busy = true, message = null)
        action = viewModelScope.launch {
            try {
                val repository = local.await()
                if (repository == null) note(UiMessage(R.string.storage_unavailable))
                else block(repository)
            } catch (e: CancellationException) {
                throw e
            } catch (e: Exception) {
                if (!isActive) return@launch
                handleFailure(e)
            } finally {
                if (isActive) {
                    state = state.copy(busy = false, sas = null)
                    watchAgentSession()
                }
            }
        }
    }

    private fun handleFailure(e: Exception) {
        val route = monitor?.guard?.state
        when {
            e is HostKeyChangedException -> disconnect(Connection.UNVERIFIED, UiMessage(R.string.host_key_changed))
            e is ExpiredInvite -> note(UiMessage(R.string.invite_expired))
            e is PairingDeniedException -> note(UiMessage(R.string.pairing_denied))
            e is MediaVersionMismatchException || (e is LanFailure && e.fileIdExpired) ->
                note(UiMessage(R.string.source_changed))
            e is MutationFailure -> note(UiMessage(if (e.uncertain) R.string.operation_uncertain else R.string.operation_failed))
            e is DigestMismatch || (e is LanFailure && e.code == "digest_mismatch") ->
                note(UiMessage(R.string.digest_mismatch))
            e is DocumentFailure -> note(UiMessage(R.string.document_unavailable))
            e is IllegalArgumentException && state.available && state.share != null -> note(UiMessage(R.string.invalid_name))
            e is IllegalArgumentException -> note(UiMessage(R.string.invalid_invite))
            e is LanFailure && e.denied -> {
                clearPreviews()
                folders.clear()
                mediaOrigin = null
                state = state.denied()
            }
            e is LanFailure && e.status == 401 -> pairingRejected()
            // A paired phone can receive a bare 403 when the PC disallows this route.
            e is LanFailure && e.status == 403 -> disconnect(Connection.UNVERIFIED, UiMessage(R.string.route_refused))
            route != null && !route.isVerified -> pathLost(route)
            e is LanFailure -> note(UiMessage(R.string.request_failed, e.status))
            e is InvalidResponse -> note(UiMessage(if (state.tab == HostTab.AGENTS)
                R.string.agent_load_failed else R.string.operation_failed))
            else -> disconnect(Connection.OFFLINE, UiMessage(R.string.disconnected))
        }
    }

    private fun disconnect(reason: Connection, message: UiMessage?) {
        handoff?.cancel()
        handoff = null
        action?.cancel()
        stopAgentFeed()
        routeGeneration++
        val interrupted = batch
        stopBatch()
        retry = when {
            reason == Connection.REVOKED || message?.id == R.string.host_key_changed -> null
            else -> interrupted ?: retry
        }
        temporary.clear()
        clearPreviews()
        folders.clear()
        mediaOrigin = null
        picked = null
        uploadFolder = null
        uploadedWhileAway = null
        pairing?.close()
        pairing = null
        ready = null
        val client = api
        api = null
        playback?.finish(save = reason != Connection.REVOKED)
        client?.close()
        host = null
        monitor?.close()
        monitor = null
        pickerLan = false
        state = state.disconnected(reason, message)
    }

    fun select(hint: DiscoveryHint) {
        selected = hint
        note(UiMessage(R.string.computer_selected))
    }

    private fun pairingRejected() {
        host?.let {
            remoteStore.forget(it)
            addresses = addresses - it
        }
        disconnect(Connection.REVOKED, UiMessage(R.string.pairing_rejected))
    }

    private fun pathLost(route: DirectPathState) {
        val pc = state.computers.firstOrNull { it.id == host && !it.revoked }
        val wasConnected = api != null && state.available
        // Picker withdrawal and network loss can arrive in either order. Retire the
        // scoped LAN grant with its session and never reuse it during recovery.
        val remoteOnly = pickerLan
        disconnect(Connection.from(route), UiMessage(route.diagnosticRes))
        if (pc == null || !wasConnected) return
        if (remoteOnly && remoteAddresses(pc.id).candidates.isEmpty()) return
        if (!remoteOnly && route == DirectPathState.PAUSED_LAN_PERMISSION_MISSING) return
        state = state.copy(handoffHost = pc.id, handoffRemoteOnly = remoteOnly)
        scheduleHandoff(pc)
    }

    private fun canUseRemote(id: String, network: NetworkAvailability) = remoteAddresses(id).candidates.any {
        if (it.mode == TransportPathMode.OVERLAY) network.overlay else network.wan
    }

    private fun scheduleHandoff(pc: Computer) {
        if (pc.revoked || !foreground || !autoConnect || handoff?.isActive == true) return
        val remoteOnly = state.handoffRemoteOnly
        handoff = viewModelScope.launch {
            try {
                awaitNetwork(app, networks) { network ->
                    (!remoteOnly && network.lan && saved[pc.id]?.endpoint?.let(permission::grant) != null) ||
                        canUseRemote(pc.id, network)
                }
            } catch (_: RuntimeException) { return@launch }
            if (isActive && foreground && autoConnect && state.handoffHost == pc.id && !state.busy && api == null) {
                handoff = null
                connect(pc, "", useSaved = true, remoteOnly = remoteOnly)
            }
        }
    }

    fun switchToRemote() {
        val pc = state.computers.firstOrNull { it.id == state.handoffHost && !it.revoked } ?: return
        if (!canUseRemote(pc.id, networks())) return note(UiMessage(R.string.path_unavailable))
        connect(pc, "", remoteOnly = true)
    }

    private suspend fun verify(target: RemoteTarget): MonitoredPath {
        val ticket = ++routeGeneration
        monitor?.close()
        pickerLan = target.mode == TransportPathMode.LAN && permission.grant(target.endpoint()) == LanGrant.PICKER
        val report: (DirectPathState) -> Unit = { route ->
            app.mainExecutor.execute {
                if (routeGeneration != ticket) return@execute
                if (!route.isVerified && (api != null || pairing != null)) pathLost(route)
            }
        }
        val path = if (target.mode == TransportPathMode.LAN) observePath(target.endpoint(), report)
            else observeRemote(target, report)
        monitor = path
        // Initial network callbacks invalidate the first observation. No request until rechecked.
        delay(350)
        path.guard.requirePath()
        return path
    }

    fun pairingScreen() {
        disconnect(Connection.OFFLINE, null)
        state = state.copy(screen = Screen.PAIR)
    }

    fun pair(text: String, address: String, name: String) = run { repository ->
        val invite = try { parseInvite(text) }
            catch (expired: ExpiredInvite) { throw expired }
            catch (_: Exception) { throw IllegalArgumentException() }
        val matched = selected?.takeIf { invite.get("hostKeyFingerprint").asString.startsWith(it.fingerprintPrefix) }
        val peer = when {
            address.isNotBlank() -> Endpoint.parse(address.trim())
            matched != null -> matched.pairing
            else -> invite.getAsJsonArray("lanHints")?.firstNotNullOfOrNull {
                runCatching { Endpoint.parse(it.asString) }.getOrNull()
            } ?: throw IllegalArgumentException()
        }
        val path = verify(RemoteTarget.lan(peer))
        var opened: PairingClient? = null
        try {
            val exchange = withContext(Dispatchers.IO) {
                PairingClient(repository, path.guard, invite).also { opened = it }
            }
            pairing = exchange
            withContext(Dispatchers.IO) {
                exchange.pair(name.trim().ifBlank { app.getString(R.string.default_pc_name) }.take(48)) { code ->
                    app.mainExecutor.execute {
                        if (pairing === exchange) state = state.challenge(code)
                    }
                }
            }
            reload(repository)
            state = state.paired()
        } catch (e: Exception) {
            if (Instant.parse(invite["expiresAt"].asString) <= Instant.now()) throw ExpiredInvite()
            throw e
        } finally {
            if (pairing === opened) pairing = null
            opened?.close()
            path.close()
        }
    }

    fun connectManual(address: String) {
        if (state.busy || address.isBlank()) return
        val preferred = state.failedHost ?: state.handoffHost ?: host
        val pc = state.computers.firstOrNull { it.id == preferred && !it.revoked }
            ?: state.computers.firstOrNull { !it.revoked } ?: return
        connect(pc, address)
    }

    private fun DiscoveryHint.matches(id: String) =
        this.id == id && saved[id]?.fingerprint?.startsWith(fingerprintPrefix) == true

    private suspend fun rediscover(id: String, previous: Endpoint): Endpoint? {
        // grant() without a peer excludes a picker-only grant. Recheck after the asynchronous scan.
        if (permission.grant() == null || !networks().lan) return null
        note(UiMessage(R.string.locating_computer))
        val hint = withTimeoutOrNull(2500L) {
            discovery.find { it.matches(id) && it.business != previous }
        }
        currentCoroutineContext().ensureActive()
        note(null)
        return hint?.business?.takeIf { permission.grant() != null && networks().lan }
    }

    private suspend fun pairingStillActive(repository: PaneRepository, id: String): Boolean {
        if (withContext(Dispatchers.IO) { repository.isPaired(id) }) return true
        reload(repository)
        disconnect(Connection.REVOKED, UiMessage(R.string.pairing_revoked))
        return false
    }

    private suspend fun connectTarget(repository: PaneRepository, id: String, target: RemoteTarget) {
        host = id
        var opened: PaneLanApi? = null
        try {
            val route = verify(target)
            val client = withContext(Dispatchers.IO) {
                PaneLanApi(BusinessClient.connect(repository, id, route.guard) {}).also { opened = it }
            }
            val summary = withContext(Dispatchers.IO) { client.diagnostics() }
            client.requireActive()
            api = client
            loadShares(client, repository, target, summary)
            selected = null
        } finally {
            if (api !== opened) opened?.close()
        }
    }

    fun connect(computer: Computer, manual: String, useSaved: Boolean = false, remoteOnly: Boolean = false) {
        if (computer.revoked) return
        disconnect(Connection.CHECKING, null)
        state = state.copy(screen = Screen.COMPUTERS)
        if (retry?.host != computer.id) retry = null
        run { repository ->
            var attempted = manual.trim()
            val tried = mutableListOf<TransportPathMode>()
            try {
                val tryLan = !remoteOnly && networks().lan
                val remembered = saved[computer.id]?.endpoint
                val lan = when {
                    !tryLan -> null
                    attempted.isNotBlank() -> requireNotNull(parseLanAddress(attempted)).takeIf { permission.grant() != null }
                    useSaved -> remembered
                    else -> selected?.takeIf { it.matches(computer.id) }?.business
                        ?: discovered.lastOrNull { it.matches(computer.id) }?.business ?: remembered
                }
                val plan = ArrayDeque(buildConnectPlan(lan?.takeIf { permission.grant(it) != null }, tryLan,
                    remoteStore.read(computer.id)))
                if (plan.isEmpty()) {
                    disconnect(Connection.OFFLINE, UiMessage(R.string.path_unavailable))
                    state = state.copy(screen = Screen.COMPUTERS, failedHost = computer.id)
                    return@run
                }
                while (plan.isNotEmpty()) {
                    val target = plan.removeFirst()
                    attempted = target.authority()
                    tried += target.mode
                    try {
                        connectTarget(repository, computer.id, target)
                        return@run
                    } catch (e: IOException) {
                        currentCoroutineContext().ensureActive()
                        // Only reachability failures before authentication may try another route.
                        // Never replay a refusal, a protocol error or a TLS failure.
                        if (api != null || e is LanFailure || e is InvalidResponse || e is SSLException ||
                            e is java.net.ProtocolException) throw e
                        // Revocation also interrupts diagnostics with an IOException. Check the live
                        // pairing before discovery, and again before retrying after a suspended scan.
                        if (!pairingStillActive(repository, computer.id)) return@run
                        if (tried.size == 1 && target.mode == TransportPathMode.LAN &&
                            manual.isBlank() && target.endpoint() == remembered) {
                            rediscover(computer.id, target.endpoint())?.let { plan.addFirst(RemoteTarget.lan(it)) }
                            if (!pairingStillActive(repository, computer.id)) return@run
                        }
                        if (plan.isEmpty()) throw e
                    }
                }
            } catch (e: Exception) {
                currentCoroutineContext().ensureActive()
                when {
                    e is IllegalArgumentException -> disconnect(Connection.OFFLINE, UiMessage(R.string.invalid_endpoint))
                    else -> handleFailure(e)
                }
                if (monitor != null) disconnect(Connection.OFFLINE, state.message)
                state = state.copy(screen = Screen.COMPUTERS, failedEndpoint = attempted.takeIf { it.isNotBlank() },
                    failedHost = computer.id, tried = tried)
            }
        }
    }

    private suspend fun loadShares(client: PaneLanApi, repository: PaneRepository,
                                   target: RemoteTarget? = null, diagnostics: Diagnostics? = null) {
        val id = checkNotNull(host)
        val peer = target?.takeIf { it.mode == TransportPathMode.LAN }?.endpoint()
        val (summary, shares, sync) = withContext(Dispatchers.IO) {
            val summary = diagnostics ?: client.diagnostics()
            val shares = client.shares()
            val sync = repository.synced(id, peer)
            if (peer != null) prefs.edit { putBoolean(verifiedEndpointKey(id), true) }
            Triple(summary, shares, sync)
        }
        val mode = TransportPathMode.fromWire(summary.state) ?: when (monitor?.guard?.mode) {
            TransportPathMode.OVERLAY -> TransportPathMode.OVERLAY
            TransportPathMode.WAN_IPV4, TransportPathMode.WAN_IPV6 ->
                if (client.activeEndpoint?.address is Inet6Address) TransportPathMode.WAN_IPV6 else TransportPathMode.WAN_IPV4
            else -> TransportPathMode.LAN
        }
        if (target != null) {
            remoteStore.succeeded(id, target, mode)
            reload(repository)
            // A cached Find computers result must not override the newly verified endpoint.
            if (peer != null) discovered = discovered.filterNot { it.id == id && it.business != peer }
        } else addresses = addresses + (id to remoteStore.read(id))
        val favorites = withContext(Dispatchers.IO) { repository.favorites(id) }
        client.requireActive()
        folders.clear()
        clearPreviews()
        state = state.copy(screen = Screen.SHARES, connection = Connection.VERIFIED, diagnostics = summary,
            pathMode = mode, activeEndpoint = client.activeEndpoint?.authority() ?: target?.authority(),
            tab = HostTab.SHARES, favorites = favorites, trash = emptyList(), query = null, searchOpen = false,
            shares = shares.sortedWith { a, b -> WindowsNaturalComparator.compareNames(a.id, b.id) },
            lastSyncUtc = sync, share = null, path = "", entries = emptyList(), nextCursor = null,
            scroll = if (state.screen == Screen.SHARES) state.scroll else ScrollMemory(),
            sortBy = preferredSort, sortOrder = preferredOrder, viewMode = preferredView)
        folders.save(state)
        syncAlerts(client, repository)
        if (state.alerts.ledgerReset) refreshOverview(client)
    }

    fun showShares() {
        val snapshot = folders.visit(FolderKey(null))
        if (snapshot != null) state = snapshot.restore(state, null, "")
        else if (state.available) run { loadShares(checkNotNull(api), it) }
    }

    fun selectTab(tab: HostTab) {
        if (state.busy || !state.available || state.screen != Screen.SHARES) return
        state = state.copy(tab = tab, message = null, trash = emptyList())
        when (tab) {
            HostTab.SHARES -> Unit
            HostTab.AGENTS -> run { loadAgents(checkNotNull(api), it) }
            HostTab.FAVORITES -> run { reloadFavorites(it) }
            HostTab.TRASH -> run {
                val client = checkNotNull(api)
                val items = withContext(Dispatchers.IO) { client.listTrash() }
                state = state.copy(trash = items)
            }
        }
    }

    private suspend fun syncAlerts(client: PaneLanApi, repository: PaneRepository) {
        val alerts = try {
            state.alerts.pull(client, repository, checkNotNull(host))
        } catch (e: LanFailure) {
            if (e.status == 401 || e.status == 403) throw e
            state.alerts.copy(unavailable = true)
        } catch (_: InvalidResponse) {
            state.alerts.copy(unavailable = true)
        }
        state = state.copy(alerts = alerts)
    }

    private suspend fun loadAgents(client: PaneLanApi, repository: PaneRepository) {
        syncAlerts(client, repository)
        refreshOverview(client)
        if (foreground && state.agentsVisible) {
            val alerts = state.alerts.acknowledge(client, repository, checkNotNull(host))
            state = state.copy(alerts = alerts)
        }
    }

    private suspend fun refreshOverview(client: PaneLanApi) {
        val overview = request { client.agentsOverview(it) }
        state = state.copy(agents = overview, alerts = state.alerts.reconcile(overview.pendingApprovals))
    }

    private suspend fun loadAgentSession(client: PaneLanApi, id: String) {
        showAgentDetail(request { client.agentSession(id, it) })
    }

    private fun showAgentDetail(detail: AgentDetail, live: Boolean = false) {
        val session = detail.session
        state = state.copy(screen = Screen.AGENT_SESSION, agentDetail = detail, agentLive = live,
            alerts = state.alerts.reconcile(detail.pendingApprovals, session.sessionId))
        if (session.isActive && state.queuedPrompts.firstOrNull()?.waitAfter != null) {
            state = state.withQueue(session.sessionId, state.queuedPrompts.map { it.copy(waitAfter = null) })
        }
    }

    fun openAgentSession(id: String) {
        val client = api ?: return
        if (!foreground || !state.agentsVisible) return
        run { loadAgentSession(client, id) }
    }

    private fun refreshAgentSession() {
        val client = api ?: return
        val session = state.agentDetail?.session ?: return
        run { loadAgentSession(client, session.sessionId) }
    }

    private fun stopAgentFeed() {
        agentObserver?.cancel()
        agentObserver = null
        if (state.agentLive) state = state.copy(agentLive = false)
    }

    // One foreground observer owns both transports. A user action cancels the actual
    // HTTP/2 call, then starts a new observer after its authoritative detail read.
    private fun watchAgentSession() {
        val client = api ?: return
        val session = state.agentDetail?.session ?: return
        if (!foreground || state.screen != Screen.AGENT_SESSION) return
        val id = session.sessionId
        agentObserver = viewModelScope.launch {
            try {
                // Let the action that finished loading detail release the busy lock first.
                yield()
                if (dispatchQueued()) return@launch
                if (state.agents?.supportsOptions == true || session.isOrca) {
                    try {
                        channelFlow {
                            request { call ->
                                client.streamAgentSession(id, call) { trySendBlocking(it) }
                            }
                        }.buffer(1).collect { detail ->
                            ensureActive()
                            showAgentDetail(detail, live = true)
                            dispatchQueued()
                        }
                    } catch (e: IOException) {
                        ensureActive()
                        if (e is LanFailure || monitor?.guard?.state?.isVerified != true) throw e
                    }
                    ensureActive()
                    state = state.copy(agentLive = false)
                }
                // Legacy, 404, non-SSE, EOF and broken streams all converge here.
                while (isActive) {
                    delay(if (state.agentDetail?.session?.isActive == true) 2_500 else 12_000)
                    loadAgentSession(client, id)
                    if (dispatchQueued()) break
                }
            } catch (e: Exception) {
                ensureActive()
                handleFailure(e)
            }
        }
    }

    fun createAgentSession(provider: String, title: String, cwd: String, prompt: String,
                           options: AgentOptions? = null) {
        val client = api ?: return
        if (!foreground || !state.agentsVisible || !provider.matches(providerSlug) || prompt.isBlank()) return
        run {
            // Legacy servers reject unknown JSON keys, even for default options.
            val wire = options?.takeIf { state.agents?.supportsOptions == true }
            val session = request { call ->
                client.createAgentSession(provider, title.trim(), cwd.trim(), prompt, wire?.source,
                    wire?.workspaceId, wire?.model, wire?.effort, wire?.permissionMode?.takeIf { wire.source == "direct" }, call)
            }
            options?.save(app)
            state = state.copy(screen = Screen.AGENT_SESSION, agentDetail = AgentDetail(session, emptyList(), emptyList()))
            loadAgentSession(client, session.sessionId)
        }
    }

    fun sendAgentMessage(message: String, now: Boolean = false, sent: () -> Unit = {}) {
        val session = state.agentDetail?.session ?: return
        if (!foreground || state.busy || state.screen != Screen.AGENT_SESSION ||
            message.isBlank() || !session.canCompose || !session.canSendDirect) return
        if (session.isActive && !now) {
            state = state.withQueue(session.sessionId, state.queuedPrompts + QueuedPrompt(message))
            sent()
            return
        }
        if (now && !session.canSendNow) return
        updateAgentSession { client, id ->
            request { client.sendAgentMessage(id, message, now, it) }.also { sent() }
        }
    }

    fun cancelQueued(key: String) {
        val id = state.agentDetail?.session?.sessionId ?: return
        if (!state.busy) {
            state = state.withQueue(id, state.queuedPrompts.filterNot { it.key == key })
            dispatchQueued()
        }
    }

    // Never loop on a failed POST or send the next prompt against the same idle
    // snapshot. A manual retry reuses the key even after a cancelled HTTP call.
    fun dispatchQueued(retry: Boolean = false): Boolean {
        val session = state.agentDetail?.session ?: return false
        val head = state.queuedPrompts.firstOrNull() ?: return false
        if (state.busy || !foreground || state.screen != Screen.AGENT_SESSION || !session.canDrainQueue ||
            (head.attempted && !retry) ||
            (head.waitAfter != null && session.updatedAt <= head.waitAfter)) return false
        state = state.withQueue(session.sessionId, listOf(head.copy(attempted = true)) + state.queuedPrompts.drop(1))
        updateAgentSession { client, id ->
            val updated = request { client.sendAgentMessage(id, head.text, call = it, idempotencyKey = head.key) }
            state = state.withQueue(id, state.queuedPrompts.drop(1).map { it.copy(waitAfter = session.updatedAt) })
            updated
        }
        return true
    }

    fun interruptAgentSession() {
        if (state.agentDetail?.session?.canInterrupt != true) return
        updateAgentSession { client, id -> request { client.interruptAgentSession(id, it) } }
    }

    private fun updateAgentSession(change: suspend (PaneLanApi, String) -> AgentSession) {
        val client = api ?: return
        val detail = state.agentDetail ?: return
        if (!foreground || state.screen != Screen.AGENT_SESSION || !detail.session.canCompose) return
        val id = detail.session.sessionId
        run {
            try {
                val updated = change(client, id)
                state = state.copy(agentDetail = detail.copy(session = updated))
            } catch (e: LanFailure) {
                if (e.status != 409) throw e
                note(UiMessage(R.string.agent_session_changed))
            }
            loadAgentSession(client, id)
        }
    }

    fun decideAgentApproval(item: AgentApproval, approve: Boolean, gate: AuthGate) {
        val client = api ?: return
        if (!foreground || item !in state.approvals || item.expiresAt <= Instant.now()) return
        run { repository ->
            val decision = if (approve) "approve" else "reject"
            val token = suspendCancellableCoroutine<OperationAuthToken?> { result ->
                gate.authorize(client.approvalTarget(item.approvalId, decision)) { result.resume(it) }
            } ?: return@run note(UiMessage(R.string.verification_stopped))
            if (!foreground || api !== client || item !in state.approvals) return@run
            var closed = item.expiresAt <= Instant.now()
            if (!closed) try {
                request { client.decideAgentApproval(item.approvalId, decision, gate, token, it) }
            } catch (e: LanFailure) {
                if (e.status != 409) throw e
                closed = true
            } catch (_: IllegalStateException) {
                return@run note(UiMessage(R.string.verification_stopped))
            }
            // Remove the settled action immediately even if the follow-up read fails.
            val remaining = state.approvals - item
            state = state.copy(
                agents = state.agents?.let { it.copy(pendingApprovals = it.pendingApprovals - item) },
                agentDetail = state.agentDetail?.copy(pendingApprovals = remaining),
                alerts = state.alerts.reconcile(remaining, item.sessionId))
            if (state.agentsVisible) loadAgents(client, repository) else loadAgentSession(client, item.sessionId)
            if (closed) note(UiMessage(R.string.agent_approval_closed))
        }
    }

    // A collapsed transfer keeps updating the screen during a biometric prompt.
    // Revalidate the session and the navigation context that produced the target.
    private fun authorize(gate: AuthGate, client: PaneLanApi, target: Target, complete: (OperationAuthToken?) -> Unit) {
        val id = host ?: return
        val generation = routeGeneration
        val before = state
        fun valid(): Boolean {
            val current = state
            return foreground && !gate.locked && api === client && host == id && routeGeneration == generation &&
                current.available && !current.busy && monitor?.guard?.state?.isVerified == true &&
                current.computers.any { it.id == id && !it.revoked } &&
                current.screen == before.screen && current.tab == before.tab && current.share == before.share &&
                current.path == before.path && current.query == before.query && current.destination == null &&
                current.selection == before.selection
        }
        if (valid()) gate.authorize(target) { token -> if (valid()) complete(token) }
    }

    fun openRemote(gate: AuthGate, launch: () -> Unit) {
        val client = api ?: return
        val desktop = state.agents?.remoteDesktop ?: return
        if (!state.agentsVisible || !desktop.canLaunch) return
        val binding = checkNotNull(host) + "/" + desktop.hostAddress
        val target = Target(OperationType.REMOTE_CONTROL, desktop.hostAddress, binding.encodeToByteArray().sha256().hex())
        authorize(gate, client, target) { token ->
            if (state.agents?.remoteDesktop != desktop) return@authorize
            if (token == null || !gate.consume(token, target)) return@authorize note(UiMessage(R.string.verification_stopped))
            try {
                client.requireActive()
                launch()
            } catch (e: IOException) {
                handleFailure(e)
            }
        }
    }

    private suspend fun reloadFavorites(repository: PaneRepository) {
        val id = checkNotNull(host)
        val items = withContext(Dispatchers.IO) { repository.favorites(id) }
        state = state.copy(favorites = items)
    }

    fun toggleFavorite(item: Selection) {
        val id = host ?: return
        if (state.selection != item) return
        dismissSelection()
        run { repo ->
            withContext(Dispatchers.IO) {
                repo.toggleFavorite(id, item.path.shareId, item.path.relativePath, item.entry.name)
            }
            reloadFavorites(repo)
        }
    }

    fun unfavorite(item: FavoriteEntity) {
        if (item.hostId != host || item !in state.favorites) return
        run { repo ->
            withContext(Dispatchers.IO) { repo.unfavorite(item.hostId, item.shareId, item.relativePath) }
            reloadFavorites(repo)
        }
    }

    fun openFavorite(item: FavoriteEntity) {
        if (item.hostId != host || item !in state.favorites || !state.available) return
        val share = state.shares.find { it.id == item.shareId && it.browse } ?: return note(UiMessage(R.string.share_denied))
        run { repo ->
            val client = checkNotNull(api)
            val path = SharePath(item.shareId, item.relativePath)
            val entry = if (share.stat) request { client.stat(share.id, path.relativePath, it) }
                else client.findChild(path)
            openLocated(repo, share, Selection(entry, path))
        }
    }

    fun restoreTrash(item: TrashItem) {
        if (!state.canRestore(item) || item !in state.trash) return
        run {
            val client = checkNotNull(api)
            try {
                withContext(Dispatchers.IO) { client.restoreTrash(item.id) }
            } catch (e: LanFailure) {
                // Permissions can change after loading the list. A bare 403 still rejects the session.
                if (!e.denied) throw e
                return@run note(UiMessage(R.string.share_denied))
            }
            folders.invalidate(item.path.parent)
            state = state.copy(trash = state.trash.filterNot { it.id == item.id }, message = UiMessage(R.string.restored))
        }
    }

    fun tagTrash(item: Selection, gate: AuthGate) {
        val client = api ?: return
        val share = state.share ?: return
        if (state.screen != Screen.FOLDER || state.selection != item || !share.recycle || share.id != item.path.shareId) return
        // Retain the exact selection (including its path and version) until the prompt settles.
        val listing = state.entries
        authorize(gate, client, client.trashTarget(item.path, item.entry.version)) { token ->
            if (share !in state.shares || state.entries != listing) return@authorize
            dismissSelection()
            if (token == null) return@authorize note(UiMessage(R.string.trash_auth_failed))
            run { repo ->
                val tagged = withContext(Dispatchers.IO) {
                    client.tagTrash(item.path, item.entry.version, gate, token)
                }
                folders.invalidate(item.path.parent)
                state = state.copy(entries = state.entries.filterNot {
                    it.version == item.entry.version && it.name == item.entry.name
                }, cursorStale = state.nextCursor != null,
                    trash = listOf(tagged) + state.trash.filterNot { it.id == tagged.id },
                    message = UiMessage(R.string.trashed))
                folders.save(state)
                // Recursive search may also contain children of a newly hidden directory.
                if (state.query != null && item.entry.directory) {
                    reloadFolder(repo)
                    note(UiMessage(R.string.trashed))
                }
            }
        }
    }

    fun open(folder: Share, path: String = "", cursor: String? = null, startSearch: Boolean = false) {
        if (state.busy || !state.available || folder !in state.shares) return
        if (!folder.browse) return note(UiMessage(R.string.share_denied))
        if (cursor == null) {
            val snapshot = folders.visit(FolderKey(folder.id, path))
            val search = startSearch && folder.search
            if (snapshot != null && !snapshot.invalidated) {
                state = snapshot.restore(state, folder, path).copy(searchOpen = search)
            } else run {
                fetchFolder(it, folder, path, null, snapshot?.sortBy ?: preferredSort,
                    snapshot?.sortOrder ?: preferredOrder, restore = snapshot)
                if (search) state = state.copy(searchOpen = true)
            }
        } else if (folder == state.share && path == state.path && cursor == state.nextCursor) {
            more()
        }
    }

    private fun loadFolder(folder: Share, path: String, by: SortBy, order: SortOrder) = run { repository ->
        fetchFolder(repository, folder, path, null, by, order)
    }

    private suspend fun fetchFolder(repository: PaneRepository, folder: Share, path: String, cursor: String?,
                                    by: SortBy, order: SortOrder, query: String? = null,
                                    restore: FolderSnapshot? = null, extraPage: Boolean = false) {
        val client = checkNotNull(api)
        val id = checkNotNull(host)
        var token = cursor
        val pages = (restore?.pages ?: 1) + if (extraPage) 1 else 0
        val all = mutableListOf<Entry>()
        var loaded = 0
        do {
            val page = request {
                if (query == null) client.browse(folder.id, path, token, by, order, it)
                else client.search(folder.id, path, query, token, it)
            }
            all.addAll(page.entries)
            token = page.nextCursor
            loaded++
        } while (token != null && loaded < pages)
        val sync = withContext(Dispatchers.IO) { repository.synced(id) }
        val mode = restore?.viewMode ?: if (state.share == folder && state.path == path) state.viewMode else preferredView
        val before = state
        state = before.page(folder, path, Page(all, token), cursor).copy(lastSyncUtc = sync, sortBy = by,
            sortOrder = order, viewMode = mode, query = query, busy = true,
            pages = if (cursor == null) loaded else before.pages + loaded,
            scroll = restore?.scroll ?: if (cursor != null) before.scroll else ScrollMemory())
        folders.save(state)
    }

    fun toggleSearch() {
        if (state.busy || state.share?.search != true) return
        if (state.query != null) back() else state = state.copy(searchOpen = !state.searchOpen)
    }

    fun search(text: String) {
        val folder = state.share ?: return
        if (!folder.search || text.isBlank() || state.busy) return
        run { fetchFolder(it, folder, state.path, null, state.sortBy, state.sortOrder, text.trim()) }
    }

    fun more() {
        val folder = state.share ?: return
        val cursor = state.nextCursor ?: return
        run {
            // The daemon cursor counts visible entries. After tagging, the next unseen item may have
            // moved onto a loaded page. Rebuild the prefix once, preserving both scroll anchors.
            if (state.cursorStale) reloadFolder(it, extraPage = true)
            else fetchFolder(it, folder, state.path, cursor, state.sortBy, state.sortOrder, state.query)
        }
    }

    private suspend fun reloadFolder(repository: PaneRepository, extraPage: Boolean = false) {
        fetchFolder(repository, checkNotNull(state.share), state.path, null, state.sortBy, state.sortOrder,
            state.query, restore = FolderSnapshot(state), extraPage = extraPage)
    }

    fun refreshVisible() {
        when {
            state.screen == Screen.AGENT_SESSION -> refreshAgentSession()
            state.share != null -> run { reloadFolder(it) }
            state.tab != HostTab.SHARES -> selectTab(state.tab)
            else -> refresh()
        }
    }

    fun sort(by: SortBy, order: SortOrder) {
        val folder = state.share ?: return
        if (state.busy || (by == state.sortBy && order == state.sortOrder)) return
        preferredSort = by
        preferredOrder = order
        prefs.edit {
            putString("sort", by.name)
            putString("order", order.name)
        }
        loadFolder(folder, state.path, by, order)
    }

    fun toggleView() {
        preferredView = if (state.viewMode == ViewMode.LIST) ViewMode.GRID else ViewMode.LIST
        state = state.copy(viewMode = preferredView)
        val key = FolderKey(state.share?.id, state.path)
        if (key in folders) folders.save(state)
        prefs.edit { putString("view", preferredView.name) }
    }

    fun refresh() {
        if (state.screen == Screen.FOLDER) loadFolder(checkNotNull(state.share), state.path, state.sortBy, state.sortOrder)
        else run { loadShares(checkNotNull(api), it) }
    }

    fun actions(entry: Entry) {
        if (!state.available || state.busy || entry !in state.entries) return
        if (state.query == null) state = state.copy(selection = Selection(entry, state.directory.child(entry.name)))
        else run {
            val path = checkNotNull(api).locate(state.directory, entry)
            state = state.copy(selection = Selection(entry, path))
        }
    }

    fun dismissSelection() {
        if (!state.busy) state = state.copy(selection = null, destination = null)
    }

    fun openSelectedFolder(search: Boolean = false) {
        val item = state.selection ?: return
        val share = state.share ?: return
        if (state.busy || !foreground || !state.available || !item.entry.directory ||
            share.id != item.path.shareId || (search && !share.search)) return
        dismissSelection()
        // A recursive search result has already been resolved to its full path by actions().
        open(share, item.path.relativePath, startSearch = search)
    }

    fun pickDestination(operation: Organize) {
        val item = state.selection ?: return
        if (!state.busy && state.share?.organize == true &&
            (operation == Organize.MOVE || (operation == Organize.COPY && !item.entry.directory)))
            state = state.copy(destination = Destination(operation), message = null)
    }

    fun browseDestination(path: SharePath?, more: Boolean = false) {
        val picker = state.destination ?: return
        if (state.busy) return
        if (path == null) {
            state = state.copy(destination = Destination(picker.operation), message = null)
            return
        }
        if (state.shares.none { it.id == path.shareId && it.organize && it.browse }) return
        if (state.selection?.containsDestination(path) == true)
            return note(UiMessage(R.string.invalid_folder_move))
        val cursor = if (more) picker.cursor ?: return else null
        run {
            val client = checkNotNull(api)
            val page = request { client.browse(path.shareId, path.relativePath, cursor, call = it) }
            val children = if (more) picker.children else emptyList()
            state = state.copy(destination = Destination(picker.operation, path,
                children + page.entries.filter { it.directory }, page.nextCursor))
        }
    }

    fun organize(operation: Organize, name: String) {
        if (state.busy || !state.available || state.share?.organize != true) return
        if (!validName(name)) return note(UiMessage(R.string.invalid_name))
        val source = if (operation == Organize.MKDIR) null else state.selection ?: return
        if (operation == Organize.COPY && source?.entry?.directory == true) return
        val parent = when (operation) {
            Organize.MKDIR -> state.directory
            Organize.RENAME -> checkNotNull(source).path.parent
            else -> state.destination?.takeIf { it.operation == operation }?.folder ?: return
        }
        if (state.shares.none { it.id == parent.shareId && it.organize && it.browse }) return
        if (source?.containsDestination(parent) == true) return note(UiMessage(R.string.invalid_folder_move))
        val destination = parent.child(name)
        if (source?.path == destination) return note(UiMessage(R.string.same_destination))
        dismissSelection()
        run { repo ->
            val client = checkNotNull(api)
            val id = checkNotNull(host)
            suspend fun submit(fileId: String?) = withContext(Dispatchers.IO) {
                client.organize(operation, destination, sourceId = fileId)
            }
            if (source == null) submit(null) else {
                val canStat = state.share?.stat == true
                FileGrant(source.entry) { client.freshFile(source, canStat) }.withId { submit(it) }
            }
            folders.invalidate(parent)
            if (source != null && operation != Organize.COPY) {
                folders.invalidate(source.path.parent)
                if (source.entry.directory) {
                    folders.forgetTree(source.path)
                    folders.forgetTree(destination)
                }
                withContext(Dispatchers.IO) {
                    repo.relocateFavorite(id, source.path, destination, source.entry.directory)
                }
                reloadFavorites(repo)
            }
            reloadFolder(repo)
            note(UiMessage(R.string.operation_complete))
        }
    }

    fun prepareUpload(): Boolean {
        if (state.busy || !state.available || state.share?.upload != true) return false
        if (!canTransfer()) return false
        uploadFolder = state.directory
        return true
    }

    fun documentsPicked(uris: List<Uri>) {
        val folder = uploadFolder ?: return
        if (uris.isNotEmpty() && !foreground) {
            picked = uris
            return
        }
        picked = null
        uploadFolder = null
        if (uris.isEmpty() || state.share?.upload != true || state.directory != folder) return
        folders.invalidate(folder)
        transfer(Transfer("", true, count = uris.size)) { client, index, progress ->
            val resolver = app.contentResolver
            val uri = uris[index]
            val name = resolver.documentName(uri)
            val file = Transfer(name, true, index = index + 1, count = uris.size)
            progress(file)
            client.uploadFile(folder.child(name), { resolver.openInputStream(uri) ?: throw DocumentFailure() }) {
                done, size -> progress(file.copy(done = done, size = size))
            }
        }
    }

    fun download(item: Selection) {
        if (state.selection != item || state.share?.download != true || item.entry.directory || !canTransfer()) return
        val initial = Transfer(item.entry.name, false, size = item.entry.version.size)
        val canStat = state.share?.stat == true
        dismissSelection()
        transfer(initial) { client, _, progress ->
            // Finish retires the reader's grant. Never give it the browser's grant.
            suspend fun fresh() = client.freshFile(item, canStat)
            client.saveDownload(app, fresh(), ::fresh) { done, size ->
                progress(initial.copy(done = done, size = size))
            }
        }
    }

    private suspend fun PaneLanApi.freshFile(item: Selection, canStat: Boolean): Entry {
        val live = if (canStat) request { stat(item.path.shareId, item.path.relativePath, it) }
            else findChild(item.path)
        if (live.directory != item.entry.directory || live.version != item.entry.version || live.name != item.entry.name)
            throw MediaVersionMismatchException()
        if (live.fileId == item.entry.fileId) throw InvalidResponse("Expected a fresh file grant")
        return live
    }

    private fun canTransfer(): Boolean {
        if (batch == null && retry == null) return true
        note(UiMessage(R.string.transfer_busy))
        return false
    }

    private fun transfer(initial: Transfer, block: suspend (PaneLanApi, Int, (Transfer) -> Unit) -> Unit) {
        if (!state.available || !foreground || !canTransfer()) return
        startBatch(TransferQueue(checkNotNull(host), state.directory, initial, block))
    }

    private fun startBatch(queue: TransferQueue) {
        val guard = monitor?.guard ?: return
        if (!foreground || state.busy || batch != null || queue.host != host || !state.available) return
        val initial = queue.initial
        val token = try {
            PaneTransferService.start(app, initial, ::cancelTransfer)
        } catch (_: RuntimeException) {
            retry = queue
            return note(UiMessage(R.string.transfer_start_failed))
        }
        transferToken = token
        batch = queue
        retry = null
        state = state.copy(transfer = initial, collapsed = false, busy = true, message = null)
        viewModelScope.launch {
            val repository = checkNotNull(local.await())
            if (token != transferToken) return@launch
            queue.start(viewModelScope, { PaneLanApi(BusinessClient.connect(repository, queue.host, guard) {}) },
                progress = { item ->
                    app.mainExecutor.execute {
                        if (token == transferToken) {
                            PaneTransferService.update(token, item)
                            state = state.copy(transfer = item)
                        }
                    }
                }, finished = { error ->
                    if (token == transferToken) finishBatch(queue, error)
                })
        }
    }

    private fun finishBatch(queue: TransferQueue, error: Exception?) {
        batch = null
        stopBatch()
        val upload = queue.initial.upload
        if (upload) {
            folders.invalidate(queue.folder)
            if (!foreground && error == null) uploadedWhileAway = queue.folder
        }
        if (error != null) {
            retry = queue
            when {
                error is HostKeyChangedException || monitor?.guard?.state?.isVerified != true ||
                    error is LanFailure && (error.status == 401 || error.status == 403 && !error.denied) ->
                    handleFailure(error)
                error is MutationFailure && error.uncertain -> note(UiMessage(R.string.operation_uncertain))
                else -> note(UiMessage(R.string.transfer_failed))
            }
        } else if (upload && foreground && !state.busy && state.screen == Screen.FOLDER &&
            state.directory == queue.folder) {
            run { reloadFolder(it); note(UiMessage(R.string.uploaded)) }
        } else note(UiMessage(when {
            upload -> R.string.uploaded
            Build.VERSION.SDK_INT >= 29 -> R.string.downloaded
            else -> R.string.downloaded_private
        }))
    }

    private fun stopBatch() {
        batch?.stop()
        batch = null
        PaneTransferService.finish(transferToken)
        transferToken = 0
        if (state.transfer != null) state = state.copy(transfer = null, busy = state.collapsed && state.busy, collapsed = false)
    }

    fun retryFailed() {
        val queue = retry ?: return
        val share = state.shares.find { it.id == queue.folder.shareId }
        if (share == null || (if (queue.initial.upload) !share.upload else !share.download))
            return note(UiMessage(R.string.share_denied))
        startBatch(queue)
    }

    fun dismissRetry() { retry = null; note(null) }

    fun expandTransfer() {
        if (state.transfer != null && !state.busy) state = state.copy(collapsed = false, busy = true)
    }

    fun cancelTransfer() {
        val current = state.transfer ?: return
        stopBatch()
        note(UiMessage(if (current.upload) R.string.upload_cancelled else R.string.transfer_cancelled))
    }

    private fun clearPreviews() {
        previewJobs.toList().forEach { it.cancel() }
        filmstripLoad = null
        thumbnails.clear()
        sprite = null
    }

    // UI and cache publication run on Main. Cancel before eviction so a late decode cannot repopulate the cache.
    private suspend fun <T> preview(thumbnail: Boolean = false, block: suspend (String, PaneLanApi) -> T): T? = coroutineScope {
        val computer = host ?: return@coroutineScope null
        val client = api ?: return@coroutineScope null
        if (!foreground || !state.available || state.share?.preview != true) return@coroutineScope null
        val job = coroutineContext.job
        previewJobs.add(job)
        try {
            block(computer, client)
        } catch (e: CancellationException) {
            throw e
        } catch (e: Exception) {
            ensureActive()
            if (client === api) {
                val route = monitor?.guard?.state
                when {
                    e is HostKeyChangedException -> disconnect(Connection.UNVERIFIED, UiMessage(R.string.host_key_changed))
                    e is LanFailure && e.status == 401 -> pairingRejected()
                    route != null && !route.isVerified -> pathLost(route)
                    thumbnail && ((e is LanFailure && e.denied) || e is MediaVersionMismatchException) -> Unit
                    e is LanFailure && e.fileIdExpired -> note(UiMessage(R.string.source_changed))
                    e is LanFailure -> if (e.status == 403)
                        disconnect(Connection.UNVERIFIED, UiMessage(R.string.share_denied))
                    e is MediaVersionMismatchException -> {
                        thumbnails.clear()
                        note(UiMessage(R.string.source_changed))
                    }
                    e is DocumentFailure || e is InvalidResponse || e is android.graphics.ImageDecoder.DecodeException -> Unit
                    e is IOException -> disconnect(Connection.OFFLINE, UiMessage(R.string.disconnected))
                }
            }
            null
        } finally {
            previewJobs.remove(job)
        }
    }

    suspend fun thumbnail(entry: Entry): Preview? = preview(thumbnail = true) { computer, client ->
        val share = checkNotNull(state.share)
        val directory = state.directory
        val search = state.query != null
        val key = ThumbnailKey(computer, entry.version)
        if ((!share.stat || search) && Instant.now() >= entry.expiresAt) thumbnails[key]
        else thumbnails.load(key) {
            client.preview(entry, key.maxSize) {
                // A recursive result has no parent path. Never stat a guessed path.
                val path = if (search) client.locate(directory, entry) else directory.child(entry.name)
                client.freshFile(Selection(entry, path), share.stat)
            }
        }
    }

    // Original reads pin a grant. Close that connection as soon as this one preview is done.
    private suspend fun <T> withReader(block: suspend (PaneLanApi) -> T): T? = preview { computer, _ ->
        check(state.share?.stat == true)
        val guard = checkNotNull(monitor).guard
        val repository = checkNotNull(local.await())
        withContext(Dispatchers.IO) {
            PaneLanApi(BusinessClient.connect(repository, computer, guard) {}).use { block(it) }
        }
    }

    suspend fun imagePage(cursor: String): Page? = preview { _, client ->
        val folder = state
        val share = checkNotNull(folder.share)
        request { client.browse(share.id, folder.path, cursor, folder.sortBy, folder.sortOrder, it) }
    }

    suspend fun loadImage(entry: Entry): androidx.compose.ui.graphics.ImageBitmap? {
        val share = state.share ?: return null
        val path = childPath(entry)
        return withReader { it.image(share.id, path, entry.version) }
    }

    suspend fun loadFilmstrip(movie: Movie) {
        // Foreground and a recreated player can both request the same preview.
        if (movie.audioOnly || playback?.movie !== movie || sprite != null || filmstripLoad != null) return
        val job = currentCoroutineContext().job
        filmstripLoad = job
        try {
            val result = withReader { it.sprite(movie.share, movie.path, movie.version) }
            if (foreground && playback?.movie === movie && state.screen == Screen.PLAYER) sprite = result
        } finally {
            if (filmstripLoad === job) filmstripLoad = null
        }
    }

    private fun childPath(entry: Entry) = listOf(state.path, entry.name).filter { it.isNotEmpty() }.joinToString("/")

    fun requireInstallAccess(item: Selection) {
        check(foreground && state.opened == item && state.screen == Screen.INSTALL && state.available)
        checkNotNull(api).requireActive()
    }

    suspend fun stream(item: Selection, limit: Long = item.entry.version.size,
                       consume: (ByteArray) -> Unit): Boolean {
        if (state.opened != item || state.share?.id != item.path.shareId || state.share?.stat != true) return false
        return withReader { client ->
            client.readOriginal(item, limit) {
                try { consume(it) } catch (_: IOException) { throw DocumentFailure() }
            }
            true
        } == true && state.opened == item && foreground
    }

    suspend fun bytes(item: Selection, limit: Int): ByteArray? {
        val data = ByteArray(minOf(item.entry.version.size, limit.toLong()).toInt())
        var offset = 0
        val ok = stream(item, limit.toLong()) {
            it.copyInto(data, offset)
            offset += it.size
        }
        return data.takeIf { ok }
    }

    fun choose(entry: Entry) {
        val share = state.share ?: return
        if (!foreground || !state.available || state.busy || entry !in state.entries) return
        if (!entry.kind.opensDirectly) return actions(entry)
        if (state.query != null) {
            run { repo ->
                val path = checkNotNull(api).locate(state.directory, entry)
                openLocated(repo, share, Selection(entry, path))
            }
            return
        }
        if (entry.directory) return open(share, childPath(entry))
        if (!share.preview || !share.stat) return note(UiMessage(
            if (entry.isVideo || entry.kind == FileKind.AUDIO) R.string.play_permission else R.string.preview_permission))
        val item = Selection(entry, state.directory.child(entry.name))
        if (entry.isVideo || entry.kind == FileKind.AUDIO) run { play(it, share, item.path.relativePath, entry) }
        else openReader(share, item)
    }

    private fun openReader(share: Share, item: Selection, origin: LanState? = null) {
        val entry = item.entry
        mediaOrigin = origin
        val screen = when (entry.kind) {
            FileKind.TEXT, FileKind.CODE -> Screen.TEXT_VIEWER
            FileKind.PDF -> Screen.PDF_VIEWER
            FileKind.APK -> Screen.INSTALL
            FileKind.PHOTO -> Screen.IMAGE
            else -> Screen.DOC_VIEWER
        }
        val folder = if (origin == null) state else state.copy(share = share, path = item.path.parent.relativePath,
            entries = listOf(entry), nextCursor = null, query = null)
        state = folder.copy(screen = screen, image = entry.takeIf { it.isImage }, opened = item, message = null)
    }

    private suspend fun openLocated(repo: PaneRepository, share: Share, item: Selection) {
        val (entry, path) = item
        if (entry.directory) {
            fetchFolder(repo, share, path.relativePath, null, preferredSort, preferredOrder)
        } else if (!entry.kind.opensDirectly || !share.preview || !share.stat) {
            fetchFolder(repo, share, path.parent.relativePath, null, preferredSort, preferredOrder)
            state = state.copy(selection = item)
        } else {
            val origin = state.copy(busy = false)
            if (entry.isVideo || entry.kind == FileKind.AUDIO) play(repo, share, path.relativePath, entry, origin)
            else openReader(share, item, origin)
        }
    }

    private suspend fun play(repository: PaneRepository, share: Share, path: String, entry: Entry, origin: LanState? = null) {
        val computer = checkNotNull(host)
        val client = checkNotNull(api)
        val guard = checkNotNull(monitor).guard
        val request = withContext(Dispatchers.IO) {
            fun connect(onEpoch: (Long) -> Unit) =
                PaneLanApi(BusinessClient.connect(repository, computer, guard, onEpoch))
            // The daemon pins an open reader to the probing connection. Release it
            // before loading progress, even if the service never starts playback.
            val movie = connect {}.use { probe ->
                val grant = probe.freshGrant(share.id, path, entry.version)
                // Audio-only media has no video stream for the PC probe. Media3 extracts its timeline.
                if (entry.kind == FileKind.AUDIO) Movie(computer, share.id, path, entry.version, 0, audioOnly = true)
                else {
                    val info = grant.withId { probe.probeMedia(it, entry.version) }
                    Movie(computer, share.id, path, entry.version, info.durationMs, info.tracks)
                }
            }
            val progress = ResumeProgress(movie, repository, client)
            PlaybackRequest(movie, if (movie.audioOnly) 0 else progress.load(), progress, ::connect) { reason ->
                if (api === client) playbackClosed(reason)
            }
        }
        ready = request
        if (!bound) {
            bound = app.bindService(Intent(app, PanePlaybackService::class.java).setAction(PanePlaybackService.LOCAL),
                this, Context.BIND_AUTO_CREATE)
            check(bound)
        }
        mediaOrigin = origin
        launchPlayer()
    }

    private fun returnFromMedia(message: UiMessage? = null) {
        temporary.clear()
        val browser = mediaOrigin ?: state.copy(screen = Screen.FOLDER, image = null, opened = null)
        mediaOrigin = null
        state = browser.copy(message = message, transfer = state.transfer, collapsed = state.collapsed)
    }

    private fun playbackClosed(reason: PlaybackCloseReason) {
        filmstripLoad = null
        sprite = null
        when (reason) {
            PlaybackCloseReason.CONNECTION_LOST ->
                disconnect(Connection.OFFLINE, UiMessage(R.string.connection_lost))
            PlaybackCloseReason.HOST_KEY_CHANGED ->
                disconnect(Connection.UNVERIFIED, UiMessage(R.string.host_key_changed))
            PlaybackCloseReason.ACCESS_DENIED ->
                disconnect(Connection.UNVERIFIED, UiMessage(R.string.play_denied))
            PlaybackCloseReason.MEDIA_INVALIDATED -> returnFromMedia(UiMessage(R.string.source_changed))
            PlaybackCloseReason.UNAVAILABLE -> returnFromMedia(UiMessage(R.string.play_unavailable))
            PlaybackCloseReason.VOLUNTARY_CLOSE -> returnFromMedia()
        }
    }

    private fun launchPlayer() {
        val controller = playback ?: return
        val request = ready ?: return
        ready = null
        controller.play(request)
        state = state.copy(screen = Screen.PLAYER, share = state.shares.first { it.id == request.movie.share })
    }

    override fun onServiceConnected(name: ComponentName, binder: IBinder) {
        playback = (binder as PanePlaybackService.LocalBinder).playback
        launchPlayer()
    }

    override fun onServiceDisconnected(name: ComponentName) {
        playback = null
        disconnect(Connection.OFFLINE, UiMessage(R.string.service_stopped))
    }

    fun retire(id: String?) {
        val retired = if (id == null) state.computers.map { it.id } else listOf(id)
        disconnect(Connection.REVOKED, null)
        state = state.copy(screen = Screen.COMPUTERS)
        run { repository ->
            withContext(Dispatchers.IO) {
                if (id == null) repository.rotateIdentity() else repository.revoke(id)
                prefs.edit { retired.forEach { remove(verifiedEndpointKey(it)) } }
            }
            reload(repository)
            note(UiMessage(if (id == null) R.string.identity_rotated else R.string.pairing_revoked))
        }
    }

    fun back() {
        ready = null
        stopAgentFeed()
        if (state.transfer != null && !state.collapsed) {
            state = state.copy(collapsed = true, busy = false)
            return
        }
        if (state.screen == Screen.COMPUTERS && state.busy && state.connection == Connection.CHECKING) {
            return disconnect(Connection.OFFLINE, null)
        }
        if (state.busy && state.screen != Screen.PAIR) {
            action?.cancel()
            state = state.copy(busy = false)
        }
        when (state.screen) {
            Screen.AGENT_SESSION -> {
                state = state.copy(screen = Screen.SHARES, agentDetail = null)
                selectTab(HostTab.AGENTS)
            }
            Screen.PLAYER -> playback?.finish()
            Screen.IMAGE, Screen.PDF_VIEWER, Screen.TEXT_VIEWER, Screen.DOC_VIEWER, Screen.INSTALL -> {
                clearPreviews()
                returnFromMedia()
            }
            Screen.FOLDER -> if (state.query != null) {
                open(checkNotNull(state.share), state.path)
            } else if (state.searchOpen) {
                state = state.copy(searchOpen = false)
            } else if (state.path.isEmpty()) {
                showShares()
            } else open(checkNotNull(state.share), state.path.substringBeforeLast('/', ""))
            Screen.PAIR -> {
                disconnect(Connection.OFFLINE, null)
                state = state.copy(screen = Screen.COMPUTERS)
            }
            else -> state = state.copy(screen = Screen.COMPUTERS, message = null)
        }
    }

    fun foreground() {
        foreground = true
        val movie = playback?.movie
        if (state.screen == Screen.PLAYER && state.available && sprite == null && movie != null && !movie.audioOnly) {
            viewModelScope.launch { loadFilmstrip(movie) }
        }
        state.computers.firstOrNull { it.id == state.handoffHost }?.let(::scheduleHandoff)
        expireHandoff?.cancel()
        if (temporary.handedOff) temporary.clear()
        if (state.screen == Screen.AGENT_SESSION) refreshAgentSession()
        else if (state.agentsVisible) selectTab(HostTab.AGENTS)
        picked?.let(::documentsPicked)
        val uploaded = uploadedWhileAway
        uploadedWhileAway = null
        if (uploaded != null && state.screen == Screen.FOLDER && state.directory == uploaded && !state.busy) {
            run { reloadFolder(it); note(UiMessage(R.string.uploaded)) }
        }
    }

    fun background() {
        foreground = false
        handoff?.cancel()
        if (state.busy && state.connection == Connection.CHECKING) disconnect(Connection.OFFLINE, null)
        if (temporary.handedOff) {
            // Bound the ACTION_VIEW grant even with App lock off. Locking can clear it sooner.
            expireHandoff = viewModelScope.launch {
                delay(lockDelayMs)
                temporary.clear()
            }
        } else temporary.clear()
        stopAgentFeed()
        clearPreviews()
        ready = null
        // A pending stat/probe must not start a new movie after the gate has closed.
        if ((state.screen == Screen.FOLDER || state.screen == Screen.SHARES ||
                state.screen == Screen.AGENT_SESSION) && state.busy && (state.transfer == null || state.collapsed)) {
            action?.cancel()
            state = state.copy(busy = false)
        }
        if (state.screen == Screen.PAIR) back()
        if (grant != LanPermission.SYSTEM_PICKER_GRANTED) discovery.stop()
        playback?.checkpoint()
    }

    override fun onCleared() {
        disconnect(Connection.OFFLINE, null)
        observer.close()
        discovery.close()
        if (bound) app.unbindService(this)
    }
}
