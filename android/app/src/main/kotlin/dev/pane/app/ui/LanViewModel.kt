package dev.pane.app.ui

import android.app.Application
import android.content.*
import android.os.IBinder
import androidx.compose.runtime.*
import androidx.core.content.edit
import androidx.lifecycle.AndroidViewModel
import androidx.lifecycle.viewModelScope
import dev.pane.app.R
import dev.pane.app.api.*
import dev.pane.app.data.*
import dev.pane.app.lan.*
import dev.pane.app.netguard.AndroidPathMonitor
import dev.pane.app.netguard.DirectPathState
import dev.pane.app.netguard.MonitoredPath
import dev.pane.app.player.*
import dev.pane.app.transport.*
import kotlinx.coroutines.*
import java.io.IOException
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

    private val prefs = app.getSharedPreferences("browser", Context.MODE_PRIVATE)
    private var preferredSort = SortBy.entries.firstOrNull { it.name == prefs.getString("sort", null) } ?: SortBy.NAME
    private var preferredOrder = SortOrder.entries.firstOrNull { it.name == prefs.getString("order", null) } ?: SortOrder.ASC
    private var preferredView = ViewMode.entries.firstOrNull { it.name == prefs.getString("view", null) } ?: ViewMode.LIST
    private val folders = FolderHistory()
    val thumbnails = ThumbnailStore()
    private val previewJobs = mutableSetOf<Job>()
    private var foreground = true
    var sprite by mutableStateOf<Sprite?>(null)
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
            note(UiMessage(R.string.storage_unavailable))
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
                disconnect(Connection.PERMISSION, UiMessage(grant.guidanceRes))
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
        val (rows, timestamp) = withContext(Dispatchers.IO) { repository.hosts() to repository.settings().lastSyncUtc }
        saved = rows.mapNotNull { row ->
            val address = row.lanHint?.let { runCatching { Endpoint.parse(it) }.getOrNull() }
            address?.let { row.hostId to it.copy(port = 44771) }
        }.toMap()
        state = state.copy(computers = rows.map { Computer(it.hostId, it.displayName, it.status == HostStatus.REVOKED) },
            lastSyncUtc = timestamp)
    }

    fun note(message: UiMessage?) { state = state.copy(message = message) }

    private fun run(block: suspend (PaneRepository) -> Unit) {
        if (state.busy) return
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
                val route = monitor?.guard?.state
                when {
                    e is HostKeyChangedException -> disconnect(Connection.UNVERIFIED, UiMessage(R.string.host_key_changed))
                    e is ExpiredInvite -> note(UiMessage(R.string.invite_expired))
                    e is PairingDeniedException -> note(UiMessage(R.string.pairing_denied))
                    e is MediaVersionMismatchException -> note(UiMessage(R.string.source_changed))
                    e is IllegalArgumentException -> note(UiMessage(R.string.invalid_invite))
                    e is LanFailure && e.denied -> {
                        clearPreviews()
                        folders.clear()
                        state = state.denied()
                    }
                    e is LanFailure && (e.status == 401 || e.status == 403) ->
                        disconnect(Connection.UNVERIFIED, UiMessage(R.string.direct_unverified))
                    route != null && route != DirectPathState.VERIFIED_LAN ->
                        disconnect(Connection.from(route), UiMessage(route.diagnosticRes))
                    e is LanFailure -> note(UiMessage(R.string.request_failed, e.status))
                    else -> disconnect(Connection.OFFLINE, UiMessage(R.string.disconnected))
                }
            } finally {
                if (isActive) state = state.copy(busy = false, sas = null)
            }
        }
    }

    private fun disconnect(reason: Connection, message: UiMessage?) {
        action?.cancel()
        routeGeneration++
        clearPreviews()
        folders.clear()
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
        note(UiMessage(R.string.computer_selected))
    }

    private suspend fun verify(peer: Endpoint): MonitoredPath {
        val ticket = ++routeGeneration
        monitor?.close()
        val path = observePath(peer) { route ->
            app.mainExecutor.execute {
                if (routeGeneration != ticket) return@execute
                if (route != DirectPathState.VERIFIED_LAN && (api != null || pairing != null)) {
                    disconnect(Connection.from(route), UiMessage(route.diagnosticRes))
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
        folders.clear()
        clearPreviews()
        state = state.copy(screen = Screen.SHARES, connection = Connection.VERIFIED, diagnostics = summary,
            shares = shares.sortedWith { a, b -> WindowsNaturalComparator.compareNames(a.id, b.id) },
            lastSyncUtc = sync, share = null, path = "", entries = emptyList(), nextCursor = null,
            scroll = ScrollMemory(), sortBy = preferredSort, sortOrder = preferredOrder, viewMode = preferredView)
        folders.save(state)
    }

    fun showShares() {
        val snapshot = folders.visit(FolderKey(null))
        if (snapshot != null) state = snapshot.restore(state, null, "")
        else if (state.available) run { loadShares(checkNotNull(api), it) }
    }

    fun open(folder: Share, path: String = "", cursor: String? = null) {
        if (state.busy || !state.available || folder !in state.shares) return
        if (!folder.browse) return note(UiMessage(R.string.share_denied))
        if (cursor == null) {
            folders.visit(FolderKey(folder.id, path))?.let {
                state = it.restore(state, folder, path)
                return
            }
            loadFolder(folder, path, null, preferredSort, preferredOrder)
        } else if (folder == state.share && path == state.path && cursor == state.nextCursor) {
            loadFolder(folder, path, cursor, state.sortBy, state.sortOrder)
        }
    }

    private fun loadFolder(folder: Share, path: String, cursor: String?, by: SortBy, order: SortOrder) = run { repository ->
        val client = checkNotNull(api)
        val id = checkNotNull(host)
        val (page, sync) = withContext(Dispatchers.IO) {
            client.browse(folder.id, path, cursor, by, order) to repository.synced(id)
        }
        val mode = if (state.share == folder && state.path == path) state.viewMode else preferredView
        state = state.page(folder, path, page, cursor).copy(lastSyncUtc = sync, sortBy = by, sortOrder = order, viewMode = mode)
        folders.save(state)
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
        loadFolder(folder, state.path, null, by, order)
    }

    fun toggleView() {
        preferredView = if (state.viewMode == ViewMode.LIST) ViewMode.GRID else ViewMode.LIST
        state = state.copy(viewMode = preferredView)
        val key = FolderKey(state.share?.id, state.path)
        if (key in folders) folders.save(state)
        prefs.edit { putString("view", preferredView.name) }
    }

    fun refresh() {
        if (state.screen == Screen.FOLDER) loadFolder(checkNotNull(state.share), state.path, null, state.sortBy, state.sortOrder)
        else run { loadShares(checkNotNull(api), it) }
    }

    private fun clearPreviews() {
        previewJobs.toList().forEach { it.cancel() }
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
                    route != null && route != DirectPathState.VERIFIED_LAN ->
                        disconnect(Connection.from(route), UiMessage(route.diagnosticRes))
                    thumbnail && ((e is LanFailure && e.denied) || e is MediaVersionMismatchException) -> Unit
                    e is LanFailure -> if (e.status == 401 || e.status == 403)
                        disconnect(Connection.UNVERIFIED, UiMessage(R.string.share_denied))
                    e is MediaVersionMismatchException -> thumbnails.clear()
                    e is InvalidResponse || e is android.graphics.ImageDecoder.DecodeException -> Unit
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
        val path = childPath(entry)
        val key = ThumbnailKey(computer, entry.version)
        if (!share.stat && Instant.now() >= entry.expiresAt) thumbnails[key]
        else thumbnails.load(key) { client.preview(share, path, entry, key.maxSize) }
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
        if (sprite != null) return
        val result = withReader { it.sprite(movie.share, movie.path, movie.version) }
        if (foreground && playback?.movie === movie && state.screen == Screen.PLAYER) sprite = result
    }

    private fun childPath(entry: Entry) = listOf(state.path, entry.name).filter { it.isNotEmpty() }.joinToString("/")

    fun choose(entry: Entry) {
        val share = state.share ?: return
        val path = childPath(entry)
        if (entry.directory) return open(share, path)
        if (!share.preview || !share.stat) return note(UiMessage(if (entry.isImage) R.string.preview_permission else R.string.play_permission))
        if (entry.isImage) {
            state = state.copy(screen = Screen.IMAGE, image = entry, message = null)
            return
        }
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
        sprite = null
        when (reason) {
            PlaybackCloseReason.CONNECTION_LOST ->
                disconnect(Connection.OFFLINE, UiMessage(R.string.connection_lost))
            PlaybackCloseReason.HOST_KEY_CHANGED ->
                disconnect(Connection.UNVERIFIED, UiMessage(R.string.host_key_changed))
            PlaybackCloseReason.ACCESS_DENIED ->
                disconnect(Connection.UNVERIFIED, UiMessage(R.string.play_denied))
            PlaybackCloseReason.MEDIA_INVALIDATED ->
                state = state.copy(screen = Screen.FOLDER, message = UiMessage(R.string.source_changed))
            PlaybackCloseReason.UNAVAILABLE ->
                state = state.copy(screen = Screen.FOLDER, message = UiMessage(R.string.play_unavailable))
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
        disconnect(Connection.OFFLINE, UiMessage(R.string.service_stopped))
    }

    fun retire(id: String?) {
        disconnect(Connection.REVOKED, null)
        state = state.copy(screen = Screen.COMPUTERS)
        run { repository ->
            withContext(Dispatchers.IO) {
                if (id == null) repository.rotateIdentity() else repository.revoke(id)
            }
            reload(repository)
            note(UiMessage(if (id == null) R.string.identity_rotated else R.string.pairing_revoked))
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
            Screen.IMAGE -> state = state.copy(screen = Screen.FOLDER, image = null)
            Screen.FOLDER -> if (state.path.isEmpty()) {
                showShares()
            } else open(checkNotNull(state.share), state.path.substringBeforeLast('/', ""))
            Screen.PAIR -> {
                disconnect(Connection.OFFLINE, null)
                state = state.copy(screen = Screen.COMPUTERS)
            }
            else -> state = state.copy(screen = Screen.COMPUTERS, message = null)
        }
    }

    fun foreground() { foreground = true }

    fun background() {
        foreground = false
        clearPreviews()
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
