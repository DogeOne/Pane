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
import dev.pane.app.player.*
import dev.pane.app.protocol.hex
import dev.pane.app.protocol.sha256
import dev.pane.app.transport.*
import kotlinx.coroutines.*
import java.io.IOException
import java.time.Instant
import kotlin.coroutines.resume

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
    val computerName get() = state.computers.firstOrNull { it.id == host }?.name
    private var mediaOrigin: LanState? = null
    private var uploadFolder: SharePath? = null
    private var picked: List<Uri>? = null
    private var monitor: MonitoredPath? = null
    private var api: PaneLanApi? = null
    private var pairing: PairingClient? = null
    private var action: Job? = null
    private var agentPoll: Job? = null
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
        agentPoll?.cancel()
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
                    state = state.copy(busy = false, sas = null, transfer = null)
                    pollAgentSession()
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
            e is LanFailure && (e.status == 401 || e.status == 403) ->
                disconnect(Connection.UNVERIFIED, UiMessage(R.string.direct_unverified))
            route != null && route != DirectPathState.VERIFIED_LAN ->
                disconnect(Connection.from(route), UiMessage(route.diagnosticRes))
            e is LanFailure -> note(UiMessage(R.string.request_failed, e.status))
            state.transfer != null -> note(UiMessage(R.string.transfer_failed))
            e is InvalidResponse -> note(UiMessage(if (state.tab == HostTab.AGENTS)
                R.string.agent_load_failed else R.string.operation_failed))
            else -> disconnect(Connection.OFFLINE, UiMessage(R.string.disconnected))
        }
    }

    private fun disconnect(reason: Connection, message: UiMessage?) {
        action?.cancel()
        agentPoll?.cancel()
        routeGeneration++
        clearPreviews()
        folders.clear()
        mediaOrigin = null
        picked = null
        uploadFolder = null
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
        val favorites = withContext(Dispatchers.IO) { repository.favorites(id) }
        folders.clear()
        clearPreviews()
        state = state.copy(screen = Screen.SHARES, connection = Connection.VERIFIED, diagnostics = summary,
            tab = HostTab.SHARES, favorites = favorites, trash = emptyList(), query = null,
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
        val detail = request { client.agentSession(id, it) }
        state = state.copy(screen = Screen.AGENT_SESSION, agentDetail = detail,
            alerts = state.alerts.reconcile(detail.pendingApprovals, id))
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

    // Polls do not take the busy lock. User actions cancel even an in-flight HTTP/2 stream
    // and only resume polling after their own authoritative detail refresh has completed.
    private fun pollAgentSession() {
        val client = api ?: return
        val session = state.agentDetail?.session ?: return
        if (!foreground || state.screen != Screen.AGENT_SESSION || !session.active) return
        agentPoll = viewModelScope.launch {
            while (state.agentDetail?.session?.active == true) {
                delay(2_500)
                try {
                    loadAgentSession(client, session.sessionId)
                } catch (e: Exception) {
                    ensureActive()
                    handleFailure(e)
                    break
                }
            }
        }
    }

    fun createAgentSession(provider: String, title: String, cwd: String, prompt: String) {
        val client = api ?: return
        if (!foreground || !state.agentsVisible || provider !in agentProviders || prompt.isBlank()) return
        run {
            val session = request { client.createAgentSession(provider, title.trim(), cwd.trim(), prompt, it) }
            state = state.copy(screen = Screen.AGENT_SESSION, agentDetail = AgentDetail(session, emptyList(), emptyList()))
            loadAgentSession(client, session.sessionId)
        }
    }

    fun sendAgentMessage(message: String, sent: () -> Unit = {}) {
        if (message.isBlank() || state.agentDetail?.session?.canSend != true) return
        updateAgentSession { client, id ->
            request { client.sendAgentMessage(id, message, it) }.also { sent() }
        }
    }

    fun interruptAgentSession() {
        if (state.agentDetail?.session?.canInterrupt != true) return
        updateAgentSession { client, id -> request { client.interruptAgentSession(id, it) } }
    }

    private fun updateAgentSession(change: suspend (PaneLanApi, String) -> AgentSession) {
        val client = api ?: return
        val detail = state.agentDetail ?: return
        if (!foreground || state.screen != Screen.AGENT_SESSION || !detail.session.writable) return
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
            val token = if (approve) {
                suspendCancellableCoroutine<OperationAuthToken?> { result ->
                    gate.authorize(client.approvalTarget(item.approvalId)) { result.resume(it) }
                } ?: return@run note(UiMessage(R.string.verification_stopped))
            } else null
            if (!foreground || api !== client || item !in state.approvals) return@run
            var closed = item.expiresAt <= Instant.now()
            if (!closed) try {
                request { client.decideAgentApproval(item.approvalId, if (approve) "approve" else "reject", gate, token, it) }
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

    fun openRemote(gate: AuthGate, launch: () -> Unit) {
        val client = api ?: return
        val snapshot = state
        val desktop = snapshot.agents?.remoteDesktop ?: return
        if (!foreground || !snapshot.agentsVisible || snapshot.busy || !desktop.canLaunch) return
        val binding = checkNotNull(host) + "/" + desktop.hostAddress
        val target = Target(OperationType.REMOTE_CONTROL, desktop.hostAddress, binding.encodeToByteArray().sha256().hex())
        gate.authorize(target) { token ->
            if (!foreground || api !== client || state !== snapshot) return@authorize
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
        if (!foreground || state.busy || state.selection != item || state.share?.recycle != true) return
        dismissSelection()
        val snapshot = state
        gate.authorize(client.trashTarget(item.path, item.entry.version)) { token ->
            if (!foreground || api !== client || state !== snapshot) return@authorize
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

    fun open(folder: Share, path: String = "", cursor: String? = null) {
        if (state.busy || !state.available || folder !in state.shares) return
        if (!folder.browse) return note(UiMessage(R.string.share_denied))
        if (cursor == null) {
            folders.visit(FolderKey(folder.id, path))?.let { snapshot ->
                if (snapshot.invalidated) run {
                    fetchFolder(it, folder, path, null, snapshot.sortBy, snapshot.sortOrder, restore = snapshot)
                } else state = snapshot.restore(state, folder, path)
                return
            }
            loadFolder(folder, path, preferredSort, preferredOrder)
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

    fun pickDestination(operation: Organize) {
        if (state.share?.organize == true && state.selection?.entry?.directory == false &&
            operation in setOf(Organize.COPY, Organize.MOVE))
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
        val source = if (operation == Organize.MKDIR) null else state.selection?.takeUnless { it.entry.directory } ?: return
        val parent = when (operation) {
            Organize.MKDIR -> state.directory
            Organize.RENAME -> checkNotNull(source).path.parent
            else -> state.destination?.takeIf { it.operation == operation }?.folder ?: return
        }
        if (state.shares.none { it.id == parent.shareId && it.organize && it.browse }) return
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
                withContext(Dispatchers.IO) {
                    repo.relocateFavorite(id, source.path, destination)
                }
                reloadFavorites(repo)
            }
            reloadFolder(repo)
            note(UiMessage(R.string.operation_complete))
        }
    }

    fun prepareUpload(): Boolean {
        if (state.busy || !state.available || state.share?.upload != true) return false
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
        if (state.selection != item || state.share?.download != true || item.entry.directory) return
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
        if (live.directory || live.version != item.entry.version || live.name != item.entry.name)
            throw MediaVersionMismatchException()
        if (live.fileId == item.entry.fileId) throw InvalidResponse("Expected a fresh file grant")
        return live
    }

    // A dedicated, guarded connection releases upload staging and download pins on every exit.
    private fun transfer(initial: Transfer, block: suspend (PaneLanApi, Int, (Transfer) -> Unit) -> Unit) = run { repo ->
        val id = checkNotNull(host)
        val guard = checkNotNull(monitor).guard
        state = state.copy(transfer = initial)
        val job = currentCoroutineContext().job
        withContext(Dispatchers.IO) {
            transferGroups(initial.count, { PaneLanApi(BusinessClient.connect(repo, id, guard) {}) }) { client, index ->
                block(client, index) { progress ->
                    app.mainExecutor.execute {
                        if (job.isActive && state.transfer != null) state = state.copy(transfer = progress)
                    }
                }
            }
        }
        state = state.copy(transfer = null)
        if (initial.upload) {
            reloadFolder(repo)
            note(UiMessage(R.string.uploaded))
        } else note(UiMessage(if (Build.VERSION.SDK_INT >= 29) R.string.downloaded else R.string.downloaded_private))
    }

    fun cancelTransfer() {
        val current = state.transfer ?: return
        action?.cancel()
        state = state.copy(transfer = null, busy = false, message = UiMessage(
            if (current.upload) R.string.upload_cancelled else R.string.transfer_cancelled))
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
                    e is LanFailure && e.fileIdExpired -> note(UiMessage(R.string.source_changed))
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
        if (sprite != null) return
        val result = withReader { it.sprite(movie.share, movie.path, movie.version) }
        if (foreground && playback?.movie === movie && state.screen == Screen.PLAYER) sprite = result
    }

    private fun childPath(entry: Entry) = listOf(state.path, entry.name).filter { it.isNotEmpty() }.joinToString("/")

    fun choose(entry: Entry) {
        val share = state.share ?: return
        if (state.busy || entry !in state.entries) return
        if (!entry.directory && !entry.isImage && !entry.isVideo) return actions(entry)
        if (state.query != null) {
            run { repo ->
                val path = checkNotNull(api).locate(state.directory, entry)
                openLocated(repo, share, Selection(entry, path))
            }
            return
        }
        val path = childPath(entry)
        if (entry.directory) return open(share, path)
        if (!share.preview || !share.stat) return note(UiMessage(if (entry.isImage) R.string.preview_permission else R.string.play_permission))
        if (entry.isImage) {
            state = state.copy(screen = Screen.IMAGE, image = entry, message = null)
            return
        }
        run { play(it, share, path, entry) }
    }

    private suspend fun openLocated(repo: PaneRepository, share: Share, item: Selection) {
        val (entry, path) = item
        if (entry.directory) {
            fetchFolder(repo, share, path.relativePath, null, preferredSort, preferredOrder)
        } else if ((!entry.isImage && !entry.isVideo) || !share.preview || !share.stat) {
            fetchFolder(repo, share, path.parent.relativePath, null, preferredSort, preferredOrder)
            state = state.copy(selection = item)
        } else {
            val origin = state.copy(busy = false)
            if (entry.isImage) {
                mediaOrigin = origin
                state = state.copy(screen = Screen.IMAGE, share = share, path = path.parent.relativePath,
                    entries = listOf(entry), image = entry, nextCursor = null, query = null)
            } else play(repo, share, path.relativePath, entry, origin)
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
                val info = grant.withId { probe.probeMedia(it, entry.version) }
                Movie(computer, share.id, path, entry.version, info.durationMs, info.tracks)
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
        mediaOrigin = origin
        launchPlayer()
    }

    private fun returnFromMedia(message: UiMessage? = null) {
        val browser = mediaOrigin ?: state.copy(screen = Screen.FOLDER, image = null)
        mediaOrigin = null
        state = browser.copy(message = message)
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
        agentPoll?.cancel()
        if (state.transfer != null) return cancelTransfer()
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
            Screen.IMAGE -> returnFromMedia()
            Screen.FOLDER -> if (state.query != null) {
                open(checkNotNull(state.share), state.path)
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
        if (state.screen == Screen.AGENT_SESSION) refreshAgentSession()
        else if (state.agentsVisible) selectTab(HostTab.AGENTS)
        picked?.let(::documentsPicked)
    }

    fun background() {
        foreground = false
        agentPoll?.cancel()
        clearPreviews()
        ready = null
        if (state.transfer != null) cancelTransfer()
        // A pending stat/probe must not start a new movie after the gate has closed.
        if ((state.screen == Screen.FOLDER || state.screen == Screen.SHARES ||
                state.screen == Screen.AGENT_SESSION) && state.busy) {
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
