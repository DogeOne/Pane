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
import dev.pane.app.player.*
import dev.pane.app.transport.*
import kotlinx.coroutines.*
import java.time.Instant

internal class LanViewModel(private val app: Application) : AndroidViewModel(app), ServiceConnection {
    var state by mutableStateOf(LanState())
        private set
    val permission = androidPermission(app)
    var grant by mutableStateOf(permission.state)
        private set
    var discovered by mutableStateOf(listOf<DiscoveryHint>())
        private set
    var selected by mutableStateOf<DiscoveryHint?>(null)
        private set
    var playback by mutableStateOf<PlaybackController?>(null)
        private set

    private lateinit var repository: PaneRepository
    private var saved = emptyMap<String, Endpoint>()
    private var host: String? = null
    private var monitor: AndroidPathMonitor? = null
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
        run {
            repository = withContext(Dispatchers.IO) { PaneRepository.open(app) }
            reload()
        }
    }

    private suspend fun reload() {
        val (rows, timestamp) = withContext(Dispatchers.IO) { repository.hosts() to repository.settings().lastSyncUtc }
        saved = rows.mapNotNull { row ->
            val address = row.lanHint?.let { runCatching { Endpoint.parse(it) }.getOrNull() }
            address?.let { row.hostId to it.copy(port = 44771) }
        }.toMap()
        state = state.copy(computers = rows.map { Computer(it.hostId, it.displayName, it.status == HostStatus.REVOKED) },
            lastSyncUtc = timestamp)
    }

    fun note(message: String?) { state = state.copy(message = message) }

    private fun run(block: suspend () -> Unit) {
        if (state.busy) return
        state = state.copy(busy = true, message = null)
        action = viewModelScope.launch {
            try {
                block()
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
        playback?.finish(save = reason != Connection.REVOKED)
        api?.close()
        api = null
        host = null
        monitor?.close()
        monitor = null
        state = state.disconnected(reason, message)
    }

    fun select(hint: DiscoveryHint) {
        selected = hint
        note("Selected a nearby computer. Its identity will be checked when connecting.")
    }

    private suspend fun verify(peer: Endpoint): AndroidPathMonitor {
        val ticket = ++routeGeneration
        monitor?.close()
        val path = AndroidPathMonitor(app, peer, permission) { route ->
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

    fun pair(text: String, address: String, name: String) = run {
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
            reload()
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
        run {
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
                loadShares(client)
            } finally {
                if (api !== opened) opened?.close()
            }
        }
    }

    private suspend fun loadShares(client: PaneLanApi) {
        val id = checkNotNull(host)
        val (summary, shares, sync) = withContext(Dispatchers.IO) {
            Triple(client.diagnostics(), client.shares(), repository.synced(id))
        }
        state = state.copy(screen = Screen.SHARES, connection = Connection.VERIFIED, diagnostics = summary,
            shares = shares, lastSyncUtc = sync, share = null, path = "", entries = emptyList(), nextCursor = null)
    }

    fun open(folder: Share, path: String = "", cursor: String? = null) = run {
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
        else run { loadShares(checkNotNull(api)) }
    }

    fun choose(entry: Entry) {
        val share = state.share ?: return
        val path = listOf(state.path, entry.name).filter { it.isNotEmpty() }.joinToString("/")
        if (entry.directory) return open(share, path)
        if (!share.preview || !share.stat) return note("The PC must grant stat and preview to play this file.")
        run {
            val computer = checkNotNull(host)
            val client = checkNotNull(api)
            val guard = checkNotNull(monitor).guard
            val request = withContext(Dispatchers.IO) {
                val live = client.stat(share.id, path)
                if (live.version != entry.version) throw MediaVersionMismatchException()
                val probe = client.probeMedia(live.fileId, live.version)
                val movie = Movie(computer, share.id, path, live.version, probe.durationMs)
                val progress = ResumeProgress(movie, repository, client)
                PlaybackRequest(movie, progress.load(), progress,
                    { onEpoch -> PaneLanApi(BusinessClient.connect(repository, computer, guard, onEpoch)) }) { message ->
                    if (api === client) state = state.copy(screen = Screen.FOLDER, message = message)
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
        run {
            withContext(Dispatchers.IO) {
                if (id == null) repository.rotateIdentity() else repository.revoke(id)
            }
            reload()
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
