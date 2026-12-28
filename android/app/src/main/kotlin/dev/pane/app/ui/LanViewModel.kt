package dev.pane.app.ui

import android.app.Application
import android.content.*
import android.os.IBinder
import androidx.compose.runtime.*
import androidx.lifecycle.AndroidViewModel
import androidx.lifecycle.viewModelScope
import dev.pane.app.api.*
import dev.pane.app.data.*
import dev.pane.app.lan.*
import dev.pane.app.netguard.AndroidPathMonitor
import dev.pane.app.netguard.DirectPathState
import dev.pane.app.netguard.MonitoredPath
import dev.pane.app.player.*
import dev.pane.app.transport.*
import kotlinx.coroutines.*
import java.time.Instant

internal class LanViewModel @JvmOverloads constructor(
    private val app: Application,
    val permission: LocalNetworkPermissionController = androidPermission(app),
    openRepository: () -> PaneRepository = { PaneRepository.open(app) },
    private val observePath: (Endpoint, (DirectPathState) -> Unit) -> MonitoredPath =
        { peer, report -> AndroidPathMonitor(app, peer, permission, report) }
) : AndroidViewModel(app), ServiceConnection {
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

    private var saved = emptyMap<String, Endpoint>()
    // Local startup belongs to the ViewModel. A permission prompt or a route change may
    // cancel an action waiting for it, but must never cancel opening Room or loading PCs.
    private val local = viewModelScope.async {
        try {
            val repository = withContext(Dispatchers.IO) { openRepository() }
            reload(repository)
            repository
        } catch (e: CancellationException) {
            throw e
        } catch (_: Exception) {
            note("Secure storage unavailable. Reopen Pane to try again.")
            null
        }
    }
    private var host: String? = null
    private var monitor: MonitoredPath? = null
    private var api: PaneLanApi? = null
    private var pairing: PairingClient? = null
    private var action: Job? = null
    private var bound = false
    private var ready: PlaybackRequest? = null
    private var routeGeneration = 0L
    private val observer = permission.observe {
        app.mainExecutor.execute {
            grant = permission.state
            if (permission.grant() == null && grant != LanPermission.SYSTEM_PICKER_GRANTED) {
                selected = null
                discovered = emptyList()
                disconnect(Connection.PERMISSION, grant.guidance)
            } else if (state.connection == Connection.PERMISSION) {
                state = state.copy(connection = Connection.OFFLINE, message = null)
            }
        }
    }
    val discovery = AndroidDiscovery(app, permission, { hint ->
        discovered = (discovered.filterNot { it.id == hint.id } + hint).takeLast(16)
        if (permission.state == LanPermission.SYSTEM_PICKER_GRANTED) select(hint)
    }, { note("Discovery stopped. Check access or enter a local address.") })

    init {
        permission.refresh()
        grant = permission.state
    }

    private suspend fun reload(repository: PaneRepository) {
        val (rows, timestamp) = withContext(Dispatchers.IO) { repository.hosts() to repository.settings().lastSyncUtc }
        saved = rows.mapNotNull { row ->
            val address = row.lanHint?.let { runCatching { Endpoint.parse(it) }.getOrNull() }
            address?.let { row.hostId to it.copy(port = 44771) }
        }.toMap()
        state = state.copy(computers = rows.map { Computer(it.hostId, it.displayName, it.status == HostStatus.REVOKED) },
            lastSyncUtc = timestamp)
    }

    fun note(message: String?) { state = state.copy(message = message) }

    private fun run(block: suspend (PaneRepository) -> Unit) {
        if (state.busy) return
        state = state.copy(busy = true, message = null)
        action = viewModelScope.launch {
            try {
                val repository = local.await()
                if (repository == null) note("Secure storage unavailable. Reopen Pane to try again.")
                else block(repository)
            } catch (e: CancellationException) {
                throw e
            } catch (e: Exception) {
                if (!isActive) return@launch
                val route = monitor?.guard?.state
                when {
                    e is HostKeyChangedException -> disconnect(Connection.UNVERIFIED, "Host key changed. Verify the PC and pair again.")
                    e is ExpiredInvite -> note("Invitation expired. Request a fresh QR code.")
                    e is PairingDeniedException -> note("Pairing denied or expired. Request a new invitation.")
                    e is MediaVersionMismatchException -> note("Source changed. Refresh the folder.")
                    e is IllegalArgumentException -> note("Check the invitation and numeric LAN address.")
                    e is LanFailure && e.denied -> state = state.denied()
                    e is LanFailure && e.status == 403 ->
                        disconnect(Connection.UNVERIFIED, "PC could not verify the direct LAN connection.")
                    route != null && route != DirectPathState.VERIFIED_LAN ->
                        disconnect(Connection.from(route), route.diagnostic)
                    e is LanFailure -> note("The PC could not complete this request (HTTP ${e.status}).")
                    else -> disconnect(Connection.OFFLINE, "Disconnected. Check the PC, pairing and local network.")
                }
            } finally {
                if (isActive) state = state.copy(busy = false, sas = null)
            }
        }
    }

    private fun disconnect(reason: Connection, message: String?) {
        action?.cancel()
        routeGeneration++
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
        state = state.disconnected(reason, message)
    }

    fun select(hint: DiscoveryHint) {
        selected = hint
        note("Selected a nearby computer. Its identity will be checked when connecting.")
    }

    private suspend fun verify(peer: Endpoint): MonitoredPath {
        val ticket = ++routeGeneration
        monitor?.close()
        val path = observePath(peer) { route ->
            app.mainExecutor.execute {
                if (routeGeneration != ticket) return@execute
                if (route != DirectPathState.VERIFIED_LAN && (api != null || pairing != null)) {
                    disconnect(Connection.from(route), route.diagnostic)
                } else state = state.copy(connection = Connection.from(route))
            }
        }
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
        val path = verify(peer)
        var opened: PairingClient? = null
        try {
            val exchange = withContext(Dispatchers.IO) {
                PairingClient(repository, path.guard, invite).also { opened = it }
            }
            pairing = exchange
            withContext(Dispatchers.IO) {
                exchange.pair(name.trim().ifBlank { "My PC" }.take(48)) { code ->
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

    fun connect(computer: Computer, manual: String) {
        disconnect(Connection.CHECKING, null)
        run { repository ->
            val peer = when {
                manual.isNotBlank() -> permission.manual(manual.trim())
                selected?.id == computer.id -> checkNotNull(selected).business
                else -> saved[computer.id] ?: throw IllegalArgumentException()
            }
            val route = verify(peer)
            host = computer.id
            var opened: PaneLanApi? = null
            try {
                val client = withContext(Dispatchers.IO) {
                    PaneLanApi(BusinessClient.connect(repository, computer.id, route.guard) {}).also { opened = it }
                }
                api = client
                loadShares(client, repository)
            } finally {
                if (api !== opened) opened?.close()
            }
        }
    }

    private suspend fun loadShares(client: PaneLanApi, repository: PaneRepository) {
        val id = checkNotNull(host)
        val (summary, shares, sync) = withContext(Dispatchers.IO) {
            Triple(client.diagnostics(), client.shares(), repository.synced(id))
        }
        state = state.copy(screen = Screen.SHARES, connection = Connection.VERIFIED, diagnostics = summary,
            shares = shares, lastSyncUtc = sync, share = null, path = "", entries = emptyList(), nextCursor = null)
    }

    fun open(folder: Share, path: String = "", cursor: String? = null) = run { repository ->
        if (!folder.browse) {
            state = state.denied()
            return@run
        }
        val client = checkNotNull(api)
        val id = checkNotNull(host)
        val (page, sync) = withContext(Dispatchers.IO) { client.browse(folder.id, path, cursor) to repository.synced(id) }
        state = state.page(folder, path, page, cursor).copy(lastSyncUtc = sync)
    }

    fun refresh() {
        if (state.screen == Screen.FOLDER) open(checkNotNull(state.share), state.path)
        else run { loadShares(checkNotNull(api), it) }
    }

    fun choose(entry: Entry) {
        val share = state.share ?: return
        val path = listOf(state.path, entry.name).filter { it.isNotEmpty() }.joinToString("/")
        if (entry.directory) return open(share, path)
        if (!share.preview || !share.stat) return note("The PC must grant stat and preview to play this file.")
        run { repository ->
            val computer = checkNotNull(host)
            val client = checkNotNull(api)
            val guard = checkNotNull(monitor).guard
            val request = withContext(Dispatchers.IO) {
                fun connect(onEpoch: (Long) -> Unit) =
                    PaneLanApi(BusinessClient.connect(repository, computer, guard, onEpoch))
                // The daemon pins an open reader to the probing connection. Release it
                // before loading progress, even if the service never starts playback.
                val movie = connect {}.use { probe ->
                    val live = probe.stat(share.id, path)
                    if (live.directory || live.version != entry.version) throw MediaVersionMismatchException()
                    val info = probe.probeMedia(live.fileId, live.version)
                    Movie(computer, share.id, path, live.version, info.durationMs)
                }
                val progress = ResumeProgress(movie, repository, client)
                PlaybackRequest(movie, progress.load(), progress, ::connect) { reason ->
                    if (api === client) playbackClosed(reason)
                }
            }
            ready = request
            if (!bound) {
                bound = app.bindService(Intent(app, PanePlaybackService::class.java).setAction(PanePlaybackService.LOCAL),
                    this, Context.BIND_AUTO_CREATE)
                check(bound)
            }
            launchPlayer()
        }
    }

    private fun playbackClosed(reason: PlaybackCloseReason) {
        when (reason) {
            PlaybackCloseReason.CONNECTION_LOST ->
                disconnect(Connection.OFFLINE, "Connection interrupted. Check the LAN and reconnect.")
            PlaybackCloseReason.HOST_KEY_CHANGED ->
                disconnect(Connection.UNVERIFIED, "Host key changed. Verify the PC and pair again.")
            PlaybackCloseReason.ACCESS_DENIED ->
                disconnect(Connection.UNVERIFIED, "Playback authorization lost. Check access and reconnect.")
            PlaybackCloseReason.MEDIA_INVALIDATED ->
                state = state.copy(screen = Screen.FOLDER, message = "Source changed. Refresh the folder and reopen the file.")
            PlaybackCloseReason.UNAVAILABLE ->
                state = state.copy(screen = Screen.FOLDER, message = "Playback unavailable. Check the file format.")
            PlaybackCloseReason.VOLUNTARY_CLOSE -> state = state.copy(screen = Screen.FOLDER, message = null)
        }
    }

    private fun launchPlayer() {
        val controller = playback ?: return
        val request = ready ?: return
        ready = null
        controller.play(request)
        state = state.copy(screen = Screen.PLAYER)
    }

    override fun onServiceConnected(name: ComponentName, binder: IBinder) {
        playback = (binder as PanePlaybackService.LocalBinder).playback
        launchPlayer()
    }

    override fun onServiceDisconnected(name: ComponentName) {
        playback = null
        disconnect(Connection.OFFLINE, "Playback service stopped.")
    }

    fun retire(id: String?) {
        disconnect(Connection.REVOKED, null)
        state = state.copy(screen = Screen.COMPUTERS)
        run { repository ->
            withContext(Dispatchers.IO) {
                if (id == null) repository.rotateIdentity() else repository.revoke(id)
            }
            reload(repository)
            note(if (id == null) "Phone identity rotated. Pair all computers again." else "Local pairing revoked.")
        }
    }

    fun back() {
        ready = null
        if (state.busy && state.screen != Screen.PAIR) {
            action?.cancel()
            state = state.copy(busy = false)
        }
        when (state.screen) {
            Screen.PLAYER -> playback?.finish()
            Screen.FOLDER -> if (state.path.isEmpty()) {
                state = state.copy(screen = Screen.SHARES, share = null, entries = emptyList(), nextCursor = null, message = null)
            } else open(checkNotNull(state.share), state.path.substringBeforeLast('/', ""))
            Screen.PAIR -> {
                disconnect(Connection.OFFLINE, null)
                state = state.copy(screen = Screen.COMPUTERS)
            }
            else -> state = state.copy(screen = Screen.COMPUTERS, message = null)
        }
    }

    fun background() {
        ready = null
        // A pending stat/probe must not start a new movie after the gate has closed.
        if (state.screen == Screen.FOLDER && state.busy) {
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
