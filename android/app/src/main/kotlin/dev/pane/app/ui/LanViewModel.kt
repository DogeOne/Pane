package dev.pane.app.ui

import android.app.Application
import android.content.*
import android.net.Uri
import android.os.Build
import android.os.IBinder
import android.os.SystemClock
import androidx.compose.runtime.*
import androidx.core.content.edit
import androidx.lifecycle.AndroidViewModel
import androidx.lifecycle.viewModelScope
import dev.pane.app.R
import dev.pane.app.updater.*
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
import dev.pane.app.netguard.networkChanges
import dev.pane.app.netguard.selectPhysicalWanNetwork
import dev.pane.app.p2p.*
import dev.pane.app.player.*
import dev.pane.app.protocol.Channels
import dev.pane.app.protocol.decodeUrl
import dev.pane.app.protocol.PendingPairing
import dev.pane.app.protocol.RENDEZVOUS_EPOCH_SECONDS
import dev.pane.app.protocol.Rendezvous
import dev.pane.app.protocol.SignalBox
import dev.pane.app.protocol.SignalBoxEnvelope
import dev.pane.app.protocol.Wire
import dev.pane.app.protocol.hex
import dev.pane.app.protocol.sha256
import dev.pane.app.remote.RemoteController
import dev.pane.app.remote.RemoteAudioDecoder
import dev.pane.app.remote.RemoteAudioSink
import dev.pane.app.remote.RemoteFrameSink
import dev.pane.app.remote.RemoteInput
import dev.pane.app.transport.*
import dev.pane.app.transfer.PaneTransferService
import dev.pane.app.transfer.TransferQueue
import kotlinx.coroutines.*
import kotlinx.coroutines.flow.emitAll
import kotlinx.coroutines.flow.flow
import java.io.Closeable
import java.io.IOException
import java.io.InterruptedIOException
import java.util.concurrent.atomic.AtomicReference
import java.net.Inet6Address
import java.net.SocketException
import java.net.SocketTimeoutException
import java.net.UnknownHostException
import java.time.Instant
import javax.net.ssl.SSLException

internal data class ResumeLocation(
    val hostId: String,
    val screen: Screen,
    val shareId: String? = null,
    val path: String = "",
    val tab: HostTab = HostTab.SHARES,
    val remoteOnly: Boolean = false
)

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
    internal var clockMs: () -> Long = SystemClock::elapsedRealtime
    internal var subnetSweep = LanSubnetSweep(permission, { hardwareLans(app) })
    fun observeNetworks() = networkChanges(app, networks)
    private val relayCursors = RelayCursors()
    internal var signalClientFactory: (String) -> SignalMailboxClient = { origin -> defaultSignalClient(app, origin) }
    internal var epochClock: () -> Instant = Instant::now
    internal var p2pEngine: P2pEngine = WebRtcP2pEngine(app)
    // An injected LAN-only monitor supplies its own hardware network.
    constructor(app: Application, openRepository: () -> PaneRepository,
                observePath: (Endpoint, (DirectPathState) -> Unit) -> MonitoredPath) :
        this(app, androidPermission(app), openRepository, { NetworkAvailability(true, false, false, null) },
            observePath = observePath)

    companion object {
        private fun defaultSignalClient(app: Application, origin: String): SignalMailboxClient {
            if (isLoopbackSignalUrl(origin)) return SignalMailboxClient(origin)
            val phys = runCatching { selectPhysicalWanNetwork(app) }.getOrNull()
            return if (phys != null) {
                SignalMailboxClient(
                    origin = origin,
                    bindNetwork = { socket -> phys.bindSocket(socket) },
                    resolve = { name -> phys.getAllByName(name).toList() }
                )
            } else {
                SignalMailboxClient(origin)
            }
        }
    }

    var state by mutableStateOf(LanState())
        private set
    var pendingPairing by mutableStateOf<PendingPairing?>(null)
        private set
    private var pairingExpiry: Job? = null
    var grant by mutableStateOf(permission.state)
        private set
    var discovered by mutableStateOf(listOf<DiscoveryHint>())
        private set
    var selected by mutableStateOf<DiscoveryHint?>(null)
        private set
    var playback by mutableStateOf<PlaybackController?>(null)
        private set

    private val prefs = app.getSharedPreferences("browser", Context.MODE_PRIVATE)
    private val updater by lazy { AppUpdater() }
    val currentVersion by lazy { app.packageManager.getPackageInfo(app.packageName, 0).versionName.orEmpty() }
    var update by mutableStateOf<Release?>(null)
        private set
    var updateStatus by mutableStateOf<Int?>(null)
        private set
    var updateProgress by mutableStateOf<Float?>(null)
        private set
    var automaticChecks by mutableStateOf(prefs.getBoolean("automaticChecks", false))
        private set
    private var updateJob: Job? = null
    private var lastCheck = 0L

    fun setUpdateChecks(enabled: Boolean) {
        automaticChecks = enabled
        prefs.edit { putBoolean("automaticChecks", enabled) }
        checkAutomatically()
    }

    fun checkAutomatically() {
        if (automaticChecks && (lastCheck == 0L || clockMs() - lastCheck >= 86_400_000L)) checkUpdates()
    }

    // Neither the updater nor its status shares the connection / transfer job or banners.
    fun checkUpdates() {
        if (updateJob?.isCompleted == false) return
        lastCheck = clockMs()
        updateStatus = R.string.update_checking
        updateJob = viewModelScope.launch {
            try {
                update = withContext(Dispatchers.IO) { updater.check(currentVersion) }
                updateStatus = if (update == null) R.string.update_current else null
            } catch (e: CancellationException) {
                throw e
            } catch (e: Exception) {
                updateStatus = if (e is InvalidUpdate) R.string.update_invalid else R.string.update_failed
            }
        }
    }

    fun downloadUpdate(activity: Context) {
        val release = update ?: return
        if (updateJob?.isCompleted == false) return
        if (!app.packageManager.canRequestPackageInstalls()) {
            updateStatus = R.string.allow_install
            try {
                activity.startActivity(Intent(android.provider.Settings.ACTION_MANAGE_UNKNOWN_APP_SOURCES,
                    Uri.fromParts("package", app.packageName, null)))
            } catch (_: RuntimeException) { updateStatus = R.string.install_failed }
            return
        }
        updateStatus = null
        updateProgress = 0f
        updateJob = viewModelScope.launch {
            try {
                withContext(Dispatchers.IO) {
                    updater.download(release, { updateProgress = it }) { size, write ->
                        installSession(app, size, app.packageName, write = write)
                    }
                }
                updateStatus = R.string.update_verified
            } catch (e: CancellationException) {
                updateStatus = R.string.update_cancelled
                throw e
            } catch (e: Exception) {
                updateStatus = if (!isActive) R.string.update_cancelled
                    else if (e is InvalidUpdate) R.string.update_invalid else R.string.install_failed
            } finally {
                updateProgress = null
            }
        }
    }

    fun cancelUpdate() { if (updateProgress != null) updateJob?.cancel() }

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
    fun saveSignalUrl(id: String, url: String) {
        if (state.computers.none { it.id == id && !it.revoked }) return
        remoteStore.setManualSignalUrl(id, url)
        addresses = addresses + (id to remoteStore.read(id))
    }
    private fun verifiedEndpointKey(id: String) = "verified_endpoint_$id"
    var autoConnect by mutableStateOf(prefs.getBoolean("autoConnect", false))
        private set
    private var recentId: String? = null
    private var suppressAutoConnect = false

    fun rememberAutoConnect(enabled: Boolean) {
        autoConnect = enabled
        if (!enabled) {
            handoff?.cancel()
            handoff = null
            handoffActive = false
        }
        prefs.edit { putBoolean("autoConnect", enabled) }
    }

    // Start an open session once, then again only after a successful unlock.
    fun afterUnlock() {
        foreground()
        if (!autoConnect || suppressAutoConnect || state.connection == Connection.REVOKED) return
        val generation = routeGeneration
        viewModelScope.launch {
            local.await() ?: return@launch
            if (generation != routeGeneration || !foreground || !autoConnect || suppressAutoConnect || pendingPairing != null ||
                api != null || state.screen !in setOf(Screen.COMPUTERS, Screen.SHARES) || state.busy) return@launch
            val pc = state.computers.firstOrNull { it.id == (state.handoffHost ?: recentId) && !it.revoked } ?: return@launch
            if (state.handoffHost != null) scheduleHandoff(pc)
            else if (canUseRemote(pc.id, networks()) || saved[pc.id]?.endpoint?.let(permission::grant) != null)
                connectInternal(pc, "", useSaved = true, remoteOnly = false, inPlace = null)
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
    private var filmstripChunkLoad: Job? = null
    private var loadingChunkIndex: Int? = null
    private val spriteChunkCache = SpriteChunkCache()
    private var remoteDesktopJob: Job? = null
    private var remoteController: RemoteController? = null
    private var remoteJob: Job? = null
    internal var audioFactory: (() -> Unit) -> RemoteAudioSink = ::RemoteAudioDecoder
    var remoteMuted by mutableStateOf(false)
        private set
    private var remoteOrigin: Screen? = null
    var previewGeneration by mutableLongStateOf(0)
        private set
    private var foreground = true
    private var backgroundedAtMs: Long? = null
    private var handoffActive by mutableStateOf(false)
    private var resumeLocation by mutableStateOf<ResumeLocation?>(null)
    val isReconnecting: Boolean get() = !state.available && (state.busy || handoffActive)
    val canReconnectInPlace: Boolean get() {
        val id = resumeLocation?.hostId ?: state.handoffHost ?: return false
        return state.connection != Connection.REVOKED && state.computers.any { it.id == id && !it.revoked }
    }
    private var lockDelayMs = 0L
    var overviewAttempted by mutableStateOf(false)
        private set
    var sprite by mutableStateOf<Sprite?>(null)
        private set
    var spriteChunks by mutableStateOf<List<SpriteWindow>>(emptyList())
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
    private var hostGeneration: PaneRepository.PairingGeneration? = null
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
        val (rows, settings, pending) = withContext(Dispatchers.IO) {
            Triple(repository.hostsAndCleanRevoked(), repository.settings(), repository.pendingPairing())
        }
        showPending(repository, pending)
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
        addresses = rows.filter { it.status == HostStatus.PAIRED }.associate { it.hostId to remoteStore.read(it.hostId) }
        state = state.copy(computers = rows.map { Computer(it.hostId, it.displayName, it.status == HostStatus.REVOKED) },
            lastSyncUtc = settings.lastSyncUtc)
    }

    private fun showPending(repository: PaneRepository, pending: PendingPairing?) {
        pendingPairing = pending
        pairingExpiry?.cancel()
        pairingExpiry = pending?.let {
            viewModelScope.launch {
                delay((it.recoveryExpiresAtEpochSec * 1000 - System.currentTimeMillis()).coerceAtLeast(1L))
                val current = try {
                    withContext(Dispatchers.IO) { repository.pendingPairing() }
                } catch (e: CancellationException) {
                    throw e
                } catch (_: Exception) {
                    note(UiMessage(R.string.storage_unavailable))
                    null
                }
                if (pendingPairing == it) {
                    showPending(repository, current)
                    if (current == null && state.message?.id == R.string.pairing_interrupted)
                        note(UiMessage(R.string.pairing_recovery_denied))
                }
            }
        }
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
                handleFailure(e)
            } finally {
                if (isActive) {
                    state = state.copy(busy = false, sas = null)
                }
            }
        }
    }

    private suspend fun handleFailure(e: Exception) {
        val route = monitor?.guard?.state
        when {
            e is HostKeyChangedException -> disconnect(Connection.UNVERIFIED, UiMessage(R.string.host_key_changed))
            e is ExpiredInvite -> note(UiMessage(R.string.invite_expired))
            e is PairingDeniedException -> note(UiMessage(R.string.pairing_denied))
            e is PairingRecoveryDenied -> note(UiMessage(R.string.pairing_recovery_denied))
            state.screen == Screen.PAIR && pendingPairing != null && route != null && !route.isVerified -> pathLost(route)
            state.screen == Screen.PAIR && pendingPairing != null -> note(UiMessage(R.string.pairing_interrupted))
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
            e is InvalidResponse -> note(UiMessage(R.string.operation_failed))
            else -> disconnect(Connection.OFFLINE, UiMessage(R.string.disconnected), recoverable = true)
        }
    }

    private fun captureResumeLocation(remoteOnly: Boolean = false): ResumeLocation? {
        val id = host ?: return null
        val pending = resumeLocation?.takeIf { it.hostId == id }
        if (pending != null) {
            return pending.copy(remoteOnly = pending.remoteOnly || remoteOnly)
        }
        val origin = mediaOrigin ?: state
        val screen = when (origin.screen) {
            Screen.SHARES, Screen.FOLDER -> origin.screen
            Screen.PLAYER, Screen.IMAGE, Screen.TEXT_VIEWER, Screen.PDF_VIEWER, Screen.DOC_VIEWER, Screen.INSTALL ->
                if (origin.share != null) Screen.FOLDER else Screen.SHARES
            else -> return null
        }
        return ResumeLocation(
            hostId = id,
            screen = screen,
            shareId = origin.share?.id,
            path = if (origin.share != null) origin.path else "",
            tab = if (screen == Screen.SHARES) origin.tab else HostTab.SHARES,
            remoteOnly = remoteOnly
        )
    }

    private fun disconnect(
        reason: Connection,
        message: UiMessage?,
        recoverable: Boolean = false,
        preserveResume: ResumeLocation? = null,
        remoteOnly: Boolean = false
    ) {
        leaveRemoteControl()
        val terminal = reason == Connection.REVOKED ||
            message?.id in setOf(R.string.host_key_changed, R.string.route_refused, R.string.play_denied)
        if (terminal) suppressAutoConnect = true
        val captured = when {
            terminal -> null
            preserveResume != null -> preserveResume.copy(remoteOnly = preserveResume.remoteOnly || remoteOnly)
            recoverable -> captureResumeLocation(remoteOnly)
            else -> null
        }
        resumeLocation = captured
        handoff?.cancel()
        handoff = null
        handoffActive = false
        action?.cancel()
        remoteDesktopJob?.cancel()
        remoteDesktopJob = null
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
        val path = monitor
        val stopping = remoteJob
        remoteJob = null
        if (stopping != null && !stopping.isCompleted) {
            // The stream is already cancelled. Give stop one bounded attempt on the original verified path.
            stopping.invokeOnCompletion { client?.close(); path?.close() }
        } else {
            client?.close()
            path?.close()
        }
        host = null
        hostGeneration = null
        monitor = null
        pickerLan = false
        val disconnected = state.disconnected(reason, message)
        state = if (captured?.remoteOnly == true && reason != Connection.CHECKING) {
            disconnected.copy(handoffHost = captured.hostId, handoffRemoteOnly = true)
        } else {
            disconnected
        }
    }

    fun select(hint: DiscoveryHint) {
        selected = hint
        note(UiMessage(R.string.computer_selected))
    }

    private suspend fun pairingRejected() {
        val id = host
        val generation = hostGeneration
        if (id != null && generation != null) {
            val repository = local.await()
            val cleared = withContext(NonCancellable + Dispatchers.IO) {
                try {
                    repository?.forgetRejected(id, generation)
                    true
                } catch (_: IllegalStateException) {
                    false
                }
            }
            currentCoroutineContext().ensureActive()
            if (hostGeneration !== generation) return
            addresses = addresses - id
            if (!cleared) return disconnect(Connection.REVOKED, UiMessage(R.string.storage_unavailable))
        }
        disconnect(Connection.REVOKED, UiMessage(R.string.pairing_rejected))
    }

    private fun pathLost(route: DirectPathState) {
        val pc = state.computers.firstOrNull { it.id == host && !it.revoked }
        val wasConnected = api != null && state.available
        // Picker withdrawal and network loss can arrive in either order. Retire the
        // scoped LAN grant with its session and never reuse it during recovery.
        val remoteOnly = pickerLan
        val canRecover = wasConnected && pc != null &&
            !(remoteOnly && !remoteAddresses(pc.id).hasRemotePath) &&
            !(!remoteOnly && route == DirectPathState.PAUSED_LAN_PERMISSION_MISSING)
        disconnect(Connection.from(route), UiMessage(route.diagnosticRes), recoverable = canRecover, remoteOnly = remoteOnly)
        if (!canRecover) return
        val target = checkNotNull(pc)
        state = state.copy(handoffHost = target.id, handoffRemoteOnly = remoteOnly)
        scheduleHandoff(target)
    }

    private fun canUseRemote(id: String, network: NetworkAvailability): Boolean {
        val remote = remoteAddresses(id)
        return remote.candidates.any {
            if (it.mode == TransportPathMode.OVERLAY) network.overlay else network.wan
        } || (remote.effectiveSignalUrl.isNotEmpty() && (network.wan || network.overlay))
    }

    private fun scheduleHandoff(pc: Computer) {
        if (pc.revoked || !foreground || !autoConnect || suppressAutoConnect || handoff?.isActive == true) return
        val remoteOnly = state.handoffRemoteOnly || (resumeLocation?.hostId == pc.id && resumeLocation?.remoteOnly == true)
        handoffActive = true
        handoff = viewModelScope.launch {
            val job = coroutineContext.job
            try {
                try {
                    awaitNetwork(app, networks) { network ->
                        (!remoteOnly && network.lan && saved[pc.id]?.endpoint?.let(permission::grant) != null) ||
                            canUseRemote(pc.id, network)
                    }
                } catch (_: RuntimeException) { return@launch }
                if (isActive && foreground && autoConnect && !suppressAutoConnect &&
                    (state.handoffHost == pc.id || resumeLocation?.hostId == pc.id) && !state.busy && api == null) {
                    val inPlace = resumeLocation?.takeIf { it.hostId == pc.id }?.copy(remoteOnly = remoteOnly)
                        ?: if (state.screen in setOf(Screen.SHARES, Screen.FOLDER, Screen.PLAYER))
                            ResumeLocation(pc.id, Screen.SHARES, remoteOnly = remoteOnly) else null
                    handoff = null
                    handoffActive = false
                    connectInternal(pc, "", useSaved = true, remoteOnly = remoteOnly, inPlace = inPlace)
                }
            } finally {
                if (handoff === job) {
                    handoff = null
                    handoffActive = false
                }
            }
        }
    }

    fun switchToRemote() {
        val id = state.handoffHost ?: resumeLocation?.hostId ?: return
        val pc = state.computers.firstOrNull { it.id == id && !it.revoked } ?: return
        if (!canUseRemote(pc.id, networks())) return note(UiMessage(R.string.path_unavailable))
        suppressAutoConnect = false
        val inPlace = resumeLocation?.takeIf { it.hostId == pc.id }?.copy(remoteOnly = true)
        connectInternal(pc, "", useSaved = true, remoteOnly = true, inPlace = inPlace)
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
        if (pendingPairing != null) return@run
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
        try {
            pairingOnLan(repository, peer, { PairingClient(repository, it.guard, invite) }) { exchange ->
                exchange.pair(name.trim().ifBlank { app.getString(R.string.default_pc_name) }.take(48)) { code ->
                    app.mainExecutor.execute {
                        if (pairing === exchange) state = state.challenge(code)
                    }
                }
            }
            state = state.paired()
        } catch (e: Exception) {
            if (e !is CancellationException && pendingPairing == null &&
                Instant.parse(invite["expiresAt"].asString) <= Instant.now()) throw ExpiredInvite()
            throw e
        }
    }

    fun resumePairing() {
        val pending = pendingPairing ?: return
        if (state.busy) return
        pairingScreen()
        run { repository ->
            pairingOnLan(repository, Endpoint.parse(pending.lanAuthority),
                { PairingClient(repository, it.guard, pending) }, PairingClient::recover)
            state = state.copy(screen = Screen.COMPUTERS, message = UiMessage(R.string.paired))
        }
    }

    fun dismissPairing() = run { repository ->
        val pending = pendingPairing ?: return@run
        withContext(Dispatchers.IO) { repository.dismissPairing(pending) }
        reload(repository)
    }

    private suspend fun pairingOnLan(repository: PaneRepository, peer: Endpoint,
                                    open: (MonitoredPath) -> PairingClient, perform: (PairingClient) -> Unit) {
        val path = verify(RemoteTarget.lan(peer))
        var opened: PairingClient? = null
        try {
            val exchange = withContext(Dispatchers.IO) { open(path).also { opened = it } }
            pairing = exchange
            withContext(Dispatchers.IO) { perform(exchange) }
            suppressAutoConnect = false
        } finally {
            if (pairing === opened) pairing = null
            opened?.close()
            if (monitor === path) monitor = null
            path.close()
            // A path change or background cancellation may interrupt the response or
            // ACK after the seal or Room write. Refresh both even on that path.
            withContext(NonCancellable) { reload(repository) }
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

    private suspend fun rediscover(
        repository: PaneRepository, id: String, generation: PaneRepository.PairingGeneration, previous: Endpoint
    ): SweepResult {
        // No peer argument: a picker-only grant never authorizes LAN-wide discovery.
        fun allowed() = foreground && permission.grant() != null && networks().lan &&
            repository.isGenerationLive(id, generation)
        if (!allowed()) return SweepResult()
        note(UiMessage(R.string.locating_computer))
        val found = coroutineScope {
            val result = CompletableDeferred<SweepResult>()
            val candidates = SweepQueue()
            val mdns = launch {
                val hint = withTimeoutOrNull(3500L) {
                    discovery.find { it.matches(id) && it.business != previous }
                }
                // Early mDNS and addresses outside the sweep use the ordinary guarded mTLS path.
                // A hint inside an active sweep must pass the same verification as its neighbors.
                if (hint != null && !candidates.prioritize(hint.business)) result.complete(SweepResult(hint.business))
            }
            launch {
                delay(500)
                val sweep = if (!allowed()) null else withContext(Dispatchers.IO) {
                    // The paired host ID selects the exact pin and phone identity. Reuse the revocable
                    // lease without decrypting the signaling secret or sending an application request.
                    repository.openSignalLease(id) { result.complete(SweepResult()) }?.use { lease ->
                        if (lease.generation !== generation || !lease.isAlive()) return@use null
                        subnetSweep.find(previous, lease.phone, lease.hostPin, candidates) {
                            repository.rememberSpki(id, generation, lease.hostPin, it)
                        }
                    }
                }
                if (sweep?.endpoint == null) mdns.join()
                result.complete(sweep ?: SweepResult())
            }
            try { result.await() } finally { coroutineContext.cancelChildren() }
        }
        currentCoroutineContext().ensureActive()
        note(null)
        return if (allowed()) found else SweepResult()
    }

    private suspend fun pairingStillActive(repository: PaneRepository, id: String): Boolean {
        if (withContext(Dispatchers.IO) { repository.isPaired(id) }) return true
        reload(repository)
        disconnect(Connection.REVOKED, UiMessage(R.string.pairing_revoked))
        return false
    }

    private fun IOException.canFallBack() = !isTerminalProbeFailure() &&
        (this !is InterruptedIOException || this is SocketTimeoutException)

    // LAN stays serial, including picker scope and rediscovery. Remote candidates each own a monitor,
    // client and cancellable call. The TCP winner alone is allowed to start TLS and send diagnostics.
    private suspend fun connectTargets(
        repository: PaneRepository, id: String, generation: PaneRepository.PairingGeneration,
        plan: ArrayDeque<RemoteTarget>, attempted: (RemoteTarget) -> Unit
    ) = coroutineScope {
        val lan = plan.first().mode == TransportPathMode.LAN
        if (!lan && monitor != null) {
            // Retire any failed LAN attempt, including its permission and callback scope.
            routeGeneration++
            monitor?.close()
            monitor = null
            pickerLan = false
        }
        val count = if (lan || plan.size == 1) 1 else 2
        val winner = AtomicReference<MonitoredPath?>()
        var lastFailure: IOException? = null
        val workers = mutableListOf<Job>()
        suspend fun dial() {
            val job = currentCoroutineContext().job
            while (plan.isNotEmpty() && winner.get() == null) {
                job.ensureActive()
                val target = plan.removeFirst()
                if (!repository.isGenerationLive(id, generation)) throw IOException("Pairing retired")
                if (!remoteStore.permits(id, target)) continue
                attempted(target)
                var path: MonitoredPath? = null
                var opened: PaneLanApi? = null
                var published = false
                try {
                    val route = if (lan) verify(target) else observeRemote(target) { state ->
                        app.mainExecutor.execute {
                            if (path != null && monitor === path && api != null && !state.isVerified) pathLost(state)
                        }
                    }
                    path = route
                    route.guard.requirePath()
                    val claim = {
                        if (job.isActive && winner.compareAndSet(null, route)) {
                            workers.forEach { if (it !== job) it.cancel() }
                        }
                        job.isActive && winner.get() === route
                    }
                    // Single candidates retain OkHttp's normal IPv6/IPv4 DNS fallback.
                    val dialGate = if (count == 1) null else claim
                    val client = withContext(Dispatchers.IO) {
                        var firstEpoch = true
                        PaneLanApi(BusinessClient.connect(repository, id, route.guard, generation, dialGate) {
                            if (firstEpoch) firstEpoch = false
                            else app.mainExecutor.execute { if (monitor === route) clearPreviews() }
                        }).also { opened = it }
                    }
                    val summary = withCall { client.diagnostics(it) }
                    client.requireActive()
                    check((count == 1 || winner.get() === route) && repository.isGenerationLive(id, generation))
                    monitor = route
                    host = id
                    hostGeneration = generation
                    api = client
                    published = true
                    loadShares(client, repository, target, summary)
                    selected = null
                    return
                } catch (e: IOException) {
                    job.ensureActive()
                    if (e is LanFailure && e.status == 401) {
                        // The rejection belongs to this generation even before publication.
                        host = id
                        hostGeneration = generation
                    }
                    if (count == 1 || (path != null && winner.get() === path) ||
                        !e.canFallBack() || !repository.isGenerationLive(id, generation))
                        throw e
                    lastFailure = e
                } finally {
                    // A cancelled alternate never authenticated. It remains eligible if the winner
                    // later times out before diagnostics, but never after a refusal.
                    if (winner.get() != null && winner.get() !== path) plan.addFirst(target)
                    // Once ownership transfers, disconnect is solely responsible for cleanup,
                    // including Back while the shares request is still blocked.
                    if (!published) {
                        opened?.close()
                        if (!lan) path?.close()
                    }
                }
            }
        }
        repeat(count) { index ->
            workers += launch(start = CoroutineStart.LAZY) {
                if (index != 0) delay(250)
                dial()
            }
        }
        workers.forEach { it.start() }
        workers.joinAll()
        if (api == null) throw lastFailure ?: IOException("No eligible path")
    }

    fun connect(computer: Computer, manual: String, useSaved: Boolean = false, remoteOnly: Boolean = false) {
        suppressAutoConnect = false
        connectInternal(computer, manual, useSaved, remoteOnly, inPlace = null)
    }

    fun reconnectInPlace() {
        if (state.busy || api != null) return
        val base = resumeLocation ?: state.handoffHost?.let {
            ResumeLocation(it, Screen.SHARES, remoteOnly = state.handoffRemoteOnly)
        } ?: return
        val remoteOnly = base.remoteOnly || state.handoffRemoteOnly
        val target = base.copy(remoteOnly = remoteOnly)
        val pc = state.computers.firstOrNull { it.id == target.hostId && !it.revoked } ?: return
        suppressAutoConnect = false
        connectInternal(pc, "", useSaved = true, remoteOnly = remoteOnly, inPlace = target)
    }

    private data class RendezvousDiscoveryResult(
        val generation: PaneRepository.PairingGeneration,
        val targets: List<RemoteTarget>,
        val natType: String
    )

    private suspend fun discoverViaSignal(
        repository: PaneRepository,
        hostId: String,
        expected: PaneRepository.PairingGeneration,
        remoteInfo: RemoteAddresses,
        network: NetworkAvailability,
        alreadyTriedKeys: Set<Pair<String, Int>>,
        evidence: ConnectEvidence
    ): RendezvousDiscoveryResult? {
        val signalUrl = remoteInfo.effectiveSignalUrl
        if (signalUrl.isEmpty() || (!network.wan && !network.overlay)) return null
        note(UiMessage(R.string.signaling_fetching))
        try {
            val result = withContext(Dispatchers.IO) {
                val lease = repository.openSignalLease(hostId) ?: return@withContext null
                try {
                    if (lease.generation !== expected) return@withContext null
                    withTimeoutOrNull(5_500L) {
                        lookup(lease, signalUrl, network, alreadyTriedKeys, evidence)
                    }
                } finally {
                    lease.close()
                }
            } ?: return null
            if (!repository.isGenerationLive(hostId, result.generation)) return null
            evidence.announcementReceived = true
            addresses = addresses + (hostId to remoteStore.read(hostId))
            return result.copy(targets = result.targets.filter { remoteStore.permits(hostId, it) })
        } finally {
            if (currentCoroutineContext().isActive && state.message?.id == R.string.signaling_fetching) {
                note(null)
            }
        }
    }

    private suspend fun lookup(
        lease: PaneRepository.SignalLease,
        signalUrl: String,
        network: NetworkAvailability,
        alreadyTriedKeys: Set<Pair<String, Int>>,
        evidence: ConnectEvidence
    ): RendezvousDiscoveryResult? {
        val hostId = lease.hostId
        val deadlineMs = clockMs() + 5_200L
        val now = epochClock()
        val bucket = Math.floorDiv(now.epochSecond, RENDEZVOUS_EPOCH_SECONDS)
        val offset = Math.floorMod(now.epochSecond, RENDEZVOUS_EPOCH_SECONDS)
        val channels: List<String> = lease.withKey { key ->
            val window = Channels.window(key, hostId, lease.phone.id, now.epochSecond, RENDEZVOUS_EPOCH_SECONDS)
            buildList<String> {
                window.firstOrNull { it.bucket == bucket }?.channelId?.let(::add)
                if (offset < 35L && bucket > 0L) window.firstOrNull { it.bucket == bucket - 1L }?.channelId?.let(::add)
                if (offset >= 265L) window.firstOrNull { it.bucket == bucket + 1L }?.channelId?.let(::add)
            }
        } ?: return null
        if (channels.isEmpty() || !lease.isAlive()) return null

        val cursors = relayCursors.origin(normalizeSignalUrl(signalUrl))
        // Each call shares the same deadline. A stalled sibling must not erase a completed reply.
        suspend fun <T> call(channel: String, block: (MediaCall) -> T): T? = withTimeoutOrNull(deadlineMs - clockMs()) {
            try {
                withCall { call ->
                    val registration = lease.attach(Closeable { call.cancel() })
                    try { block(call) } finally { registration.close() }
                }
            } catch (e: CancellationException) {
                throw e
            } catch (e: RelayThrottled) {
                cursors.throttle(channel, clockMs() + e.retrySeconds * 1000L)
                null
            } catch (_: IOException) {
                null
            }
        }

        fun applyNewest(batches: List<Pair<String, List<SignalBoxEnvelope>>>): RendezvousDiscoveryResult? {
            val verifyNow = epochClock()
            val verified = batches.flatMap { (channel, envelopes) ->
                val plaintexts = lease.withKey { key ->
                    envelopes.mapNotNull { runCatching { SignalBox.open(key, channel, it) }.getOrNull() }
                } ?: return null
                plaintexts.mapNotNull { wire ->
                    runCatching {
                        Rendezvous.verifyAnnounceSignatureAndContent(
                            wire, hostId, lease.hostPin, lease.phone.id, verifyNow
                        )
                    }.getOrNull()
                }
            }
            val newest = verified.maxByOrNull { it.issuedAt } ?: return null
            return lease.commitIfAlive {
                remoteStore.rememberSpki(hostId, lease.hostPin, newest.hostIdentityKey.decodeUrl(44))
                val applied = remoteStore.applyRendezvous(newest, verifyNow, signalUrl)
                if (!applied.applied) return@commitIfAlive null
                val targets = applied.targets.filter { target ->
                    val usable = if (target.mode == TransportPathMode.OVERLAY) network.overlay else network.wan
                    usable && target.canonicalKey() !in alreadyTriedKeys
                }
                RendezvousDiscoveryResult(lease.generation, targets, newest.natType)
            }
        }

        val client = try { signalClientFactory(signalUrl) } catch (_: IOException) {
            evidence.signalQueried = true
            return null
        }
        suspend fun poll(channel: String, wait: Int = 0): List<SignalBoxEnvelope> {
            repeat(2) { attempt ->
                val cursor = cursors.begin(channel, clockMs()) ?: return emptyList()
                val batch = call(channel) {
                    evidence.signalQueried = true
                    client.pollBoxes(channel, cursor.after, if (attempt == 0) wait else 0, it, cursor.boot)
                } ?: return emptyList()
                evidence.signalResponded = true
                if (cursors.received(channel, cursor, batch)) return batch.envelopes
            }
            return emptyList()
        }

        val registration = try { lease.attach(client) } catch (_: IOException) { return null }
        try {
            val polls = coroutineScope {
                channels.map { ch ->
                    async { ch to poll(ch) }
                }.awaitAll()
            }
            val initial = applyNewest(polls)
            if (initial?.targets?.isNotEmpty() == true || !lease.isAlive()) return initial

            val replies = coroutineScope {
                channels.map { ch ->
                    async {
                        val cursor = cursors.begin(ch, clockMs()) ?: return@async ch to emptyList<SignalBoxEnvelope>()
                        val box = lease.withKey { key ->
                            val query = Rendezvous.signQuery(lease.phone, hostId, epochClock())
                            SignalBox.seal(key, ch, Wire.canonical(query))
                        } ?: return@async ch to emptyList<SignalBoxEnvelope>()
                        val receipt = call(ch) { client.postBox(ch, box, call = it) }
                        val missed = if (receipt != null && cursors.posted(ch, cursor, receipt)) poll(ch) else emptyList()
                        val wait = ((deadlineMs - clockMs()) / 1000L).toInt().coerceIn(1, 4)
                        ch to (missed + poll(ch, wait))
                    }
                }.awaitAll()
            }
            currentCoroutineContext().ensureActive()
            return applyNewest(replies) ?: initial
        } finally {
            registration.close()
            client.close()
        }
    }

    fun tryP2p(computer: Computer) {
        if (!state.busy && !state.available) connectInternal(computer, "", false, true, null, p2pOnly = true)
    }

    private suspend fun connectP2p(
        repository: PaneRepository, id: String, generation: PaneRepository.PairingGeneration,
        info: RemoteAddresses, spki: ByteArray
    ) {
        routeGeneration++
        monitor?.close()
        monitor = null
        pickerLan = false
        note(UiMessage(R.string.p2p_connecting))
        var lease: PaneRepository.SignalLease? = null
        var session: P2pSession? = null
        var route: MonitoredPath? = null
        var opened: PaneLanApi? = null
        var published = false
        try {
            val active = withContext(Dispatchers.IO) { repository.openSignalLease(id).also { lease = it } }
            if (active == null || active.generation !== generation) throw IOException("Pairing retired")
            val tunnel = P2pDialer(p2pEngine, remoteStore.signalReplay, signalClientFactory, relayCursors,
                epochClock, clockMs).dial(active, spki, info.effectiveSignalUrl, info.stunServers)
            session = tunnel
            if (!pairingStillActive(repository, id) || !repository.isGenerationLive(id, generation))
                throw IOException("Pairing retired")
            fun lost(reason: DirectPathState) {
                app.mainExecutor.execute {
                    if (route != null && monitor === route && state.available && !reason.isVerified) pathLost(reason)
                }
            }
            val path = observeRemote(RemoteTarget.p2p(tunnel.remote), ::lost)
            route = path
            path.guard.requirePath()
            path.guard.onPause { lost(path.guard.state) }
            val client = withContext(Dispatchers.IO) {
                var firstEpoch = true
                PaneLanApi(BusinessClient.connectP2p(repository, tunnel, path.guard) {
                    if (firstEpoch) firstEpoch = false
                    else app.mainExecutor.execute { if (monitor === path) clearPreviews() }
                }).also { opened = it }
            }
            val summary = withCall { client.diagnostics(it) }
            if (!pairingStillActive(repository, id) || !repository.isGenerationLive(id, generation))
                throw IOException("Pairing retired")
            client.requireActive()
            monitor = path
            host = id
            hostGeneration = generation
            api = client
            published = true
            note(null)
            loadShares(client, repository, diagnostics = summary)
            selected = null
        } catch (e: IOException) {
            if (e is LanFailure && e.status == 401) {
                host = id
                hostGeneration = generation
            }
            if (!repository.isGenerationLive(id, generation)) pairingStillActive(repository, id)
            throw e
        } finally {
            if (!published) {
                opened?.close()
                route?.close()
                session?.close()
                lease?.close()
            }
        }
    }

    private fun connectInternal(
        computer: Computer, manual: String, useSaved: Boolean, remoteOnly: Boolean, inPlace: ResumeLocation?,
        p2pOnly: Boolean = false
    ) {
        if (computer.revoked) return
        disconnect(Connection.CHECKING, null, preserveResume = inPlace)
        if (inPlace == null) state = state.copy(screen = Screen.COMPUTERS)
        else state = state.copy(screen = Screen.SHARES, connection = Connection.CHECKING)
        if (retry?.host != computer.id) retry = null
        run { repository ->
            var attempted = manual.trim()
            val tried = mutableListOf<TransportPathMode>()
            val attemptedKeys = mutableSetOf<Pair<String, Int>>()
            val evidence = ConnectEvidence()
            var rendezvousTried = false
            var symmetricNatDetected = false
            try {
                val netSnapshot = networks()
                val tryLan = !remoteOnly && netSnapshot.lan
                val remembered = saved[computer.id]?.endpoint
                val lan = when {
                    !tryLan -> null
                    attempted.isNotBlank() -> requireNotNull(parseLanAddress(attempted)).takeIf { permission.grant() != null }
                    useSaved -> remembered
                    else -> selected?.takeIf { it.matches(computer.id) }?.business
                        ?: discovered.lastOrNull { it.matches(computer.id) }?.business ?: remembered
                }
                val generation = repository.generation(computer.id)
                if (generation == null) {
                    pairingStillActive(repository, computer.id)
                    return@run
                }
                val initialRemote = remoteStore.read(computer.id)
                fun cachedSpki() = saved[computer.id]?.let { remoteStore.hostSpki(computer.id, it.fingerprint) }
                val initial = if (p2pOnly) emptyList()
                    else buildConnectPlan(lan?.takeIf { permission.grant(it) != null }, tryLan, initialRemote)
                val plan = ArrayDeque(interleaveRoutes(initial))
                if (plan.isEmpty() && (!p2pOnly || cachedSpki() == null) &&
                    initialRemote.effectiveSignalUrl.isNotEmpty() && (netSnapshot.wan || netSnapshot.overlay)) {
                    rendezvousTried = true
                    discoverViaSignal(repository, computer.id, generation, initialRemote, netSnapshot, attemptedKeys, evidence)?.let { res ->
                        if (res.natType == "symmetric") symmetricNatDetected = true
                        if (!p2pOnly) plan.addAll(interleaveRoutes(res.targets))
                    }
                    if (!pairingStillActive(repository, computer.id)) return@run
                }
                var lastFailure: IOException? = null
                while (plan.isNotEmpty()) {
                    val target = plan.first()
                    if (!repository.isGenerationLive(computer.id, generation)) {
                        if (pairingStillActive(repository, computer.id)) disconnect(Connection.OFFLINE, null)
                        return@run
                    }
                    if (!remoteStore.permits(computer.id, target)) {
                        plan.removeFirst()
                        continue
                    }
                    try {
                        connectTargets(repository, computer.id, generation, plan) { candidate ->
                            attempted = candidate.authority()
                            if (attemptedKeys.add(candidate.canonicalKey())) {
                                tried += candidate.mode
                                if (candidate.mode != TransportPathMode.LAN) evidence.remoteAttempts += candidate
                            }
                        }
                        if (inPlace != null) {
                            restoreLocation(repository, inPlace)
                            if (resumeLocation == inPlace) resumeLocation = null
                        } else {
                            resumeLocation = null
                        }
                        return@run
                    } catch (e: IOException) {
                        currentCoroutineContext().ensureActive()
                        // Only reachability failures before authentication may try another route.
                        // Never replay a refusal, a protocol error or a TLS failure.
                        if (api != null || !e.canFallBack()) throw e
                        // Revocation also interrupts diagnostics with an IOException. Check the live
                        // pairing before discovery, and again before retrying after a suspended scan.
                        if (!pairingStillActive(repository, computer.id)) return@run
                        if (tried.size == 1 && target.mode == TransportPathMode.LAN &&
                            manual.isBlank() && target.endpoint() == remembered) {
                            val found = rediscover(repository, computer.id, generation, target.endpoint())
                            if (!pairingStillActive(repository, computer.id)) return@run
                            if (permission.grant() != null && networks().lan && repository.isGenerationLive(computer.id, generation)) {
                                evidence.lanSweepExhausted = found.exhausted
                                found.endpoint?.let { plan.addFirst(RemoteTarget.lan(it)) }
                            }
                        }
                        if (plan.isEmpty() && !rendezvousTried) {
                            rendezvousTried = true
                            val currentNet = networks()
                            val remoteInfo = remoteStore.read(computer.id)
                            if (remoteInfo.effectiveSignalUrl.isNotEmpty() && (currentNet.wan || currentNet.overlay)) {
                                discoverViaSignal(repository, computer.id, generation, remoteInfo, currentNet, attemptedKeys, evidence)?.let { res ->
                                    if (res.natType == "symmetric") symmetricNatDetected = true
                                    plan.addAll(interleaveRoutes(res.targets))
                                }
                                if (!pairingStillActive(repository, computer.id)) return@run
                            }
                        }
                        lastFailure = e
                    }
                }
                val currentNet = networks()
                val info = remoteStore.read(computer.id)
                val spki = cachedSpki()
                if (info.effectiveSignalUrl.isNotEmpty() && (currentNet.wan || currentNet.overlay) && spki != null) {
                    if (!pairingStillActive(repository, computer.id)) return@run
                    tried += TransportPathMode.P2P_DIRECT
                    evidence.p2pTried = true
                    connectP2p(repository, computer.id, generation, info, spki)
                    if (inPlace != null) restoreLocation(repository, inPlace)
                    if (resumeLocation == inPlace) resumeLocation = null
                    return@run
                }
                lastFailure?.let { throw it }
                disconnect(Connection.OFFLINE, UiMessage(R.string.path_unavailable), preserveResume = inPlace)
                state = state.copy(
                    screen = if (inPlace == null) Screen.COMPUTERS else Screen.SHARES,
                    diagnosis = evidence.diagnose(currentNet, symmetricNatDetected, unreachable = false),
                    failedHost = computer.id
                )
            } catch (e: Exception) {
                currentCoroutineContext().ensureActive()
                val reachabilityFailure = api == null && e is IOException && e.canFallBack()
                when {
                    e is IllegalArgumentException -> disconnect(Connection.OFFLINE, UiMessage(R.string.invalid_endpoint))
                    else -> handleFailure(e)
                }
                val terminal = state.connection == Connection.REVOKED ||
                    state.message?.id in setOf(R.string.host_key_changed, R.string.route_refused)
                val keepResume = if (terminal) null else inPlace
                if (monitor != null || state.connection == Connection.CHECKING) disconnect(Connection.OFFLINE, state.message, preserveResume = keepResume)
                else resumeLocation = keepResume
                val destination = if (inPlace != null && !terminal) Screen.SHARES else Screen.COMPUTERS
                val unreachable = e is SocketTimeoutException || e is SocketException || e is UnknownHostException
                val showSymmetricHint = !terminal && (unreachable || evidence.p2pTried && reachabilityFailure) &&
                    (symmetricNatDetected || (tried.any { it != TransportPathMode.LAN } &&
                        remoteStore.read(computer.id).natType == "symmetric"))
                state = state.copy(
                    screen = destination,
                    failedEndpoint = attempted.takeIf { it.isNotBlank() },
                    failedHost = computer.id,
                    symmetricNatHint = showSymmetricHint,
                    diagnosis = if (reachabilityFailure && !terminal)
                        evidence.diagnose(networks(), showSymmetricHint, unreachable) else ConnectDiagnosis.NONE,
                    tried = tried,
                    handoffHost = if (keepResume?.remoteOnly == true) keepResume.hostId else state.handoffHost,
                    handoffRemoteOnly = if (keepResume?.remoteOnly == true) true else state.handoffRemoteOnly
                )
            }
        }
    }

    private suspend fun restoreLocation(repository: PaneRepository, location: ResumeLocation) {
        val client = api ?: return
        if (location.screen == Screen.FOLDER && location.shareId != null) {
            val folder = state.shares.firstOrNull { it.id == location.shareId && it.browse } ?: return
            try {
                fetchFolder(repository, folder, location.path, null, preferredSort, preferredOrder)
            } catch (e: LanFailure) {
                if (e.status == 401 || (e.status == 403 && !e.denied)) throw e
                if (location.path.isNotEmpty()) {
                    try {
                        fetchFolder(repository, folder, "", null, preferredSort, preferredOrder)
                    } catch (fallbackError: LanFailure) {
                        if (fallbackError.status == 401 || (fallbackError.status == 403 && !fallbackError.denied))
                            throw fallbackError
                    }
                }
            }
        } else if (location.screen == Screen.SHARES && location.tab != HostTab.SHARES) {
            state = state.copy(tab = location.tab, message = null, trash = emptyList())
            when (location.tab) {
                HostTab.FAVORITES -> reloadFavorites(repository)
                HostTab.TRASH -> {
                    val items = withContext(Dispatchers.IO) { client.listTrash() }
                    state = state.copy(trash = items)
                }
                HostTab.SHARES -> Unit
            }
        }
    }

    private suspend fun loadShares(client: PaneLanApi, repository: PaneRepository,
                                   target: RemoteTarget? = null, diagnostics: Diagnostics? = null) {
        val id = checkNotNull(host)
        val peer = target?.takeIf { it.mode == TransportPathMode.LAN }?.endpoint()
        val summary = diagnostics ?: withCall { client.diagnostics(it) }
        val shares = withCall { client.shares(it) }
        val sync = withContext(Dispatchers.IO) {
            val sync = repository.synced(id, peer)
            if (peer != null) prefs.edit { putBoolean(verifiedEndpointKey(id), true) }
            sync
        }
        val pair = client.icePair
        val mode = if (pair != null) TransportPathMode.P2P_DIRECT else TransportPathMode.fromWire(summary.state) ?: when (monitor?.guard?.mode) {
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
        state = state.copy(screen = Screen.SHARES, connection = Connection.VERIFIED,
            diagnostics = if (pair == null) summary else summary.copy(rttMs = pair.rttMs ?: summary.rttMs),
            icePair = pair?.let { "${it.localCandidateType} → ${it.remoteCandidateType} · ${client.activeEndpoint?.authority()}" },
            activeHostId = id, pathMode = mode, activeEndpoint = client.activeEndpoint?.authority() ?: target?.authority(),
            tab = HostTab.SHARES, favorites = favorites, trash = emptyList(), query = null, searchOpen = false,
            multi = null, selection = null, destination = null,
            shares = shares.sortedWith { a, b -> WindowsNaturalComparator.compareNames(a.id, b.id) },
            lastSyncUtc = sync, share = null, path = "", entries = emptyList(), nextCursor = null,
            scroll = if (state.screen == Screen.SHARES) state.scroll else ScrollMemory(),
            sortBy = preferredSort, sortOrder = preferredOrder, viewMode = preferredView)
        folders.save(state)
    }

    fun continueWatching(id: String) = flow {
        local.await()?.let { emitAll(it.continueWatching(id)) }
    }

    fun resumeMovie(item: PlaybackProgressEntity) {
        val client = api ?: return
        if (!foreground || !state.available || state.screen != Screen.SHARES || state.tab != HostTab.SHARES ||
            host != item.hostId) return
        val share = state.shares.firstOrNull { it.canResume(item) } ?: return
        run { repository ->
            val entry = try {
                request { client.stat(share.id, item.relativePath, it) }.also {
                    if (!it.isVideo || it.name != item.relativePath.substringAfterLast('/') ||
                        it.version.canonical != item.fileVersionJson) throw MediaVersionMismatchException()
                }
            } catch (e: Exception) {
                // Missing paths may be deliberately reported as an authenticated file denial.
                if (e !is MediaVersionMismatchException && !(e is LanFailure && (e.status == 404 || e.denied))) throw e
                withContext(Dispatchers.IO) { repository.discardProgress(item) }
                return@run note(UiMessage(if (e is LanFailure && e.denied) R.string.share_denied else R.string.source_changed))
            }
            play(repository, share, item.relativePath, entry, state.copy(busy = false))
        }
    }

    fun showShares() {
        resumeLocation = null
        val snapshot = folders.visit(FolderKey(null))
        if (snapshot != null) state = snapshot.restore(state, null, "")
        else if (state.available) run { loadShares(checkNotNull(api), it) }
    }

    fun selectTab(tab: HostTab) {
        if (state.busy || !state.available || state.screen != Screen.SHARES) return
        resumeLocation = null
        state = state.copy(tab = tab, message = null, trash = emptyList())
        when (tab) {
            HostTab.SHARES -> Unit
            HostTab.FAVORITES -> run { reloadFavorites(it) }
            HostTab.TRASH -> run {
                val client = checkNotNull(api)
                val items = withContext(Dispatchers.IO) { client.listTrash() }
                state = state.copy(trash = items)
            }
        }
    }

    fun loadRemoteDesktop() = refreshDesktop(layoutChanged = false)

    private fun refreshDesktop(layoutChanged: Boolean) {
        val client = api ?: return
        if (!state.available || state.screen == Screen.REMOTE_DESKTOP) return
        remoteDesktopJob?.cancel()
        state = state.copy(remoteDesktopLoading = true, remoteDesktopError = null)
        remoteDesktopJob = viewModelScope.launch {
            try {
                val desktop = client.remoteDesktop()
                if (api === client && state.available) {
                    val notice = if (layoutChanged) UiMessage(R.string.remote_layout_changed) else null
                    state = state.copy(remoteDesktop = desktop, remoteDesktopLoading = false,
                        remoteDesktopError = notice, message = notice ?: state.message)
                }
            } catch (e: CancellationException) {
                throw e
            } catch (e: Exception) {
                if (api !== client) return@launch
                val route = monitor?.guard?.state
                when {
                    e is HostKeyChangedException -> disconnect(Connection.UNVERIFIED, UiMessage(R.string.host_key_changed))
                    e is LanFailure && e.status == 401 -> pairingRejected()
                    e is LanFailure && e.status == 403 && !e.denied ->
                        disconnect(Connection.UNVERIFIED, UiMessage(R.string.route_refused))
                    route != null && !route.isVerified -> pathLost(route)
                    else -> state = state.copy(remoteDesktop = null, remoteDesktopLoading = false,
                        remoteDesktopError = remoteError(e, R.string.remote_load_failed))
                }
            }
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
                current.selection == before.selection && current.multi === before.multi
        }
        if (valid()) gate.authorize(target) { token -> if (valid()) complete(token) }
    }

    fun openRemote(gate: AuthGate, launch: () -> Unit) {
        val client = api ?: return
        val desktop = state.remoteDesktop ?: return
        if (!state.available || state.screen !in setOf(Screen.SHARES, Screen.FOLDER) || !desktop.canLaunch) return
        val binding = checkNotNull(host) + "/" + desktop.hostAddress
        val target = Target(OperationType.REMOTE_CONTROL, desktop.hostAddress, binding.encodeToByteArray().sha256().hex())
        authorize(gate, client, target) { token ->
            if (state.remoteDesktop != desktop) return@authorize
            if (token == null || !gate.consume(token, target)) return@authorize note(UiMessage(R.string.verification_stopped))
            try {
                client.requireActive()
                launch()
            } catch (e: IOException) {
                viewModelScope.launch { handleFailure(e) }
            }
        }
    }

    private fun remoteError(e: Exception, fallback: Int) = UiMessage(when ((e as? LanFailure)?.code) {
        "remote_control_disabled" -> R.string.remote_disabled
        "desktop_unavailable" -> R.string.remote_locked
        else -> fallback
    })

    fun startRemoteControl(gate: AuthGate, monitorIndex: Int, quality: RemoteQuality) {
        val client = api ?: return
        val desktop = state.remoteDesktop ?: return
        val current = state.remoteSession
        if (!desktop.nativeReady || state.remoteDesktopLoading ||
            state.screen !in setOf(Screen.SHARES, Screen.FOLDER, Screen.REMOTE_DESKTOP) ||
            (state.screen == Screen.REMOTE_DESKTOP && current == null) ||
            (desktop.monitors.isEmpty() && monitorIndex != 0) ||
            (desktop.monitors.isNotEmpty() && desktop.monitors.none { it.index == monitorIndex })) return

        val displayId = desktop.monitors.firstOrNull { it.index == monitorIndex }?.displayId
        val target = client.remoteTarget(monitorIndex, quality, displayId, desktop.holdLeaseSupported, desktop.enableAudio)
        authorize(gate, client, target) { token ->
            if (state.remoteDesktop !== desktop || state.remoteDesktopLoading || state.remoteSession !== current) return@authorize
            if (token == null) {
                val error = UiMessage(R.string.verification_stopped)
                if (current == null) state = state.copy(remoteDesktopError = error) else note(error)
                return@authorize
            }
            val previous = remoteJob
            previous?.cancel()
            remoteController?.closeAudio()
            if (current == null) remoteOrigin = state.screen
            clearPreviews()
            if (current == null) remoteMuted = false
            val controller = RemoteController(client, audioFactory)
            controller.setMuted(remoteMuted)
            remoteController = controller
            state = state.copy(screen = Screen.REMOTE_DESKTOP, remoteSession = null, remoteQuality = quality,
                remoteDesktopError = null, message = null)
            remoteJob = viewModelScope.launch {
                // A PC allows only one live session. Finish the old stop before creating its replacement.
                if (previous != null) withContext(NonCancellable) { previous.join() }
                ensureActive()
                controller.run(monitorIndex, quality, gate, token, displayId,
                    desktop.holdLeaseSupported, desktop.enableAudio, onSession = { session ->
                    if (remoteController === controller) state = state.copy(
                        remoteSession = session,
                        remoteDesktop = state.remoteDesktop?.copy(allowInput = session.allowInput, allowClipboard = session.allowClipboard)
                    )
                }, failed = { error ->
                    if (remoteController === controller) {
                        if (error is LanFailure && error.code == "monitor_changed") {
                            leaveRemoteControl()
                            state = state.copy(remoteDesktop = null)
                            refreshDesktop(layoutChanged = true)
                            return@run
                        }
                        leaveRemoteControl(remoteError(error, R.string.remote_ended))
                        if (error is HostKeyChangedException || error is LanFailure &&
                            (error.status == 401 || error.status == 403 && !error.denied)) {
                            viewModelScope.launch { if (api === client) handleFailure(error) }
                        }
                    }
                })
            }
        }
    }

    fun displayRemote(session: RemoteControlSession, factory: () -> RemoteFrameSink): Closeable? =
        if (state.remoteSession === session) remoteController?.display(factory) else null

    fun remoteCounters() = remoteController?.let { it.decoded to it.bytes }

    fun toggleRemoteMute() {
        if (!foreground || state.remoteSession?.allowAudio != true) return
        remoteMuted = !remoteMuted
        remoteController?.setMuted(remoteMuted)
    }

    fun remoteInput(event: RemoteInput) {
        if (!foreground || state.remoteSession?.allowInput != true) return
        if (remoteController?.offer(event) == false) leaveRemoteControl(UiMessage(R.string.remote_ended))
    }

    fun remoteClipboard(push: String?, complete: (String?) -> Unit) {
        if (foreground && state.remoteSession?.allowClipboard == true) remoteController?.clipboard(push, {
            note(UiMessage(R.string.remote_no_text))
        }, complete)
    }

    private fun leaveRemoteControl(message: UiMessage? = null) {
        val origin = remoteOrigin ?: return
        remoteOrigin = null
        remoteController?.closeAudio()
        remoteController = null
        remoteJob?.cancel()
        state = state.copy(screen = origin, remoteSession = null, message = message)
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
        resumeLocation = null
        if (!folder.browse) return note(UiMessage(R.string.share_denied))
        if (cursor == null) {
            state = state.copy(multi = null, destination = null)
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
        state = before.page(folder, path, Page(all, token), cursor, query).copy(lastSyncUtc = sync, sortBy = by,
            sortOrder = order, viewMode = mode, busy = true,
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
        if (!folder.search || text.isBlank() || state.busy || state.multi != null) return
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

    private fun canSelect() = state.available && !state.busy && foreground && state.screen == Screen.FOLDER &&
        state.share?.browse == true && state.selection == null && state.destination == null

    fun beginSelection() {
        if (canSelect() && state.multi == null) state = state.copy(multi = FileSelection(), message = null)
    }

    fun toggleSelected(entry: Entry) {
        if (!canSelect() || entry !in state.entries) return
        val selected = state.multi ?: FileSelection()
        fun toggle(path: SharePath) {
            state = state.copy(multi = selected.toggle(Selection(entry, path)), message = null)
        }
        if (state.query == null) toggle(state.directory.child(entry.name))
        else run { toggle(checkNotNull(api).locate(state.directory, entry)) }
    }

    fun selectLoaded() {
        val selected = state.multi ?: return
        if (!canSelect()) return
        val root = state.directory
        val entries = state.entries
        if (state.query == null) {
            state = state.copy(multi = selected.plus(entries.map { Selection(it, root.child(it.name)) }))
        } else run {
            val client = checkNotNull(api)
            val loaded = entries.map { Selection(it, client.locate(root, it)) }
            state = state.copy(multi = selected.plus(loaded))
        }
    }

    private fun currentBatch(): FileSelection? {
        val share = state.share ?: return null
        if (state.busy || !foreground || !state.available || state.screen != Screen.FOLDER ||
            share !in state.shares || !share.browse) return null
        return state.multi?.takeIf { selected ->
            selected.items.isNotEmpty() && selected.items.all { it.path.shareId == share.id }
        }
    }

    fun downloadSelected() {
        val files = currentBatch()?.files ?: return
        if (files.isEmpty() || state.share?.download != true || !canTransfer()) return
        state = state.copy(multi = null)
        saveFiles(files)
    }

    fun pickBatchDestination() {
        if (currentBatch() != null && state.share?.organize == true)
            state = state.copy(destination = Destination(Organize.MOVE), message = null)
    }

    fun moveSelected() {
        val selected = currentBatch() ?: return
        val parent = state.destination?.folder ?: return
        val share = state.share ?: return
        if (!share.organize || !selected.canMoveTo(state, parent)) return
        selected.moveError(parent)?.let { return note(it) }
        val client = api ?: return
        val id = host ?: return
        run { repo ->
            // Include files and all later pages, which the folder picker does not display.
            if (client.hasCollision(parent, selected.items)) return@run note(UiMessage(R.string.batch_collision))
            folders.invalidate(parent)
            executeBatch(repo, selected) { _, source ->
                val target = parent.child(source.entry.name)
                FileGrant(source.entry) { client.freshFile(source, share.stat) }.withId { fileId ->
                    withContext(Dispatchers.IO) { client.organize(Organize.MOVE, target, sourceId = fileId) }
                }
                if (source.entry.directory) folders.forgetTree(target)
                withContext(Dispatchers.IO) {
                    repo.relocateFavorite(id, source.path, target, source.entry.directory)
                }
            }
        }
    }

    fun trashSelected(reviewed: FileSelection, gate: AuthGate) {
        val client = api ?: return
        val share = state.share ?: return
        if (currentBatch() !== reviewed || !share.recycle || !share.organize || state.destination != null) return
        val items = reviewed.items.map { it.path to it.entry.version }
        val listing = state.entries
        authorize(gate, client, client.trashBatchTarget(items)) { token ->
            if (currentBatch() !== reviewed || state.entries !== listing) return@authorize
            if (token == null) return@authorize note(UiMessage(R.string.trash_auth_failed))
            val tags = try {
                client.authorizeTrashBatch(items, gate, token)
            } catch (_: IllegalStateException) {
                return@authorize note(UiMessage(R.string.trash_auth_failed))
            }
            run { repo ->
                executeBatch(repo, reviewed) { index, _ ->
                    val tagged = withContext(Dispatchers.IO) { tags[index]() }
                    state = state.copy(trash = listOf(tagged) + state.trash.filterNot { it.id == tagged.id })
                }
            }
        }
    }

    private suspend fun executeBatch(repo: PaneRepository, selected: FileSelection,
                                     apply: suspend (Int, Selection) -> Unit) {
        state = state.copy(multi = null, destination = null)
        var succeeded = 0
        var uncertain = 0
        selected.items.forEachIndexed { index, source ->
            currentCoroutineContext().ensureActive()
            folders.invalidate(source.path.parent)
            if (source.entry.directory) folders.forgetTree(source.path)
            try {
                apply(index, source)
                succeeded++
            } catch (e: MutationFailure) {
                if (e.uncertain) uncertain++
            } catch (e: LanFailure) {
                // Only an item-level rejection may be skipped. Pairing and route failures abort.
                if (e.status == 401 || e.status == 403 && !e.denied) throw e
            } catch (_: MediaVersionMismatchException) {
                // The snapshot no longer identifies this item. Do not substitute a new version.
            }
        }
        val result = BatchResult(succeeded, selected.items.size - succeeded - uncertain, uncertain)
        reloadFavorites(repo)
        reloadFolder(repo)
        note(UiMessage(R.string.batch_result, batch = result))
    }

    fun actions(entry: Entry) {
        if (state.multi != null) return toggleSelected(entry)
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
        if (state.selection?.containsDestination(path) == true || state.multi?.items?.any { it.containsDestination(path) } == true)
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
        transfer(Transfer("", true, count = uris.size)) { client, index, commit, progress ->
            val resolver = app.contentResolver
            val uri = uris[index]
            val name = resolver.documentName(uri)
            val file = Transfer(name, true, index = index + 1, count = uris.size)
            progress(file)
            client.uploadFile(folder.child(name), { resolver.openInputStream(uri) ?: throw DocumentFailure() }, commit) {
                done, size -> progress(file.copy(done = done, size = size))
            }
        }
    }

    fun download(item: Selection) {
        if (state.selection != item || state.share?.download != true || item.entry.directory || !canTransfer()) return
        dismissSelection()
        saveFiles(listOf(item))
    }

    fun savePhoto(item: Selection) {
        if (state.photoSelection(item.entry) != item || state.busy || !canTransfer()) return
        saveFiles(listOf(item))
    }

    private fun saveFiles(items: List<Selection>) {
        fun file(index: Int) = Transfer(items[index].entry.name, false, size = items[index].entry.version.size,
            index = index + 1, count = items.size)
        val canStat = state.share?.stat == true
        transfer(file(0)) { client, index, _, progress ->
            val initial = file(index)
            val item = items[index]
            progress(initial)
            // Finish retires the reader's grant. Never give it the browser's grant.
            suspend fun fresh() = client.freshFile(item, canStat)
            client.saveDownload(app, fresh(), ::fresh) { done, size ->
                progress(initial.copy(done = done, size = size))
            }
        }
    }

    fun sharePhoto(activity: Context, item: Selection) {
        if (!foreground || state.photoSelection(item.entry) != item || state.busy || !canTransfer()) return
        val ticket = previewGeneration
        run {
            val file = withReader(optional = true) { reader ->
                suspend fun fresh() = reader.freshFile(item, true)
                temporary.stagePhoto(reader, fresh(), ::fresh)
            }
            if (file == null) {
                if (state.message == null) note(UiMessage(R.string.transfer_failed))
            } else if (foreground && ticket == previewGeneration && state.photoSelection(item.entry) == item) {
                temporary.share(activity, file)
            } else temporary.clear()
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

    private fun transfer(initial: Transfer, block: suspend (PaneLanApi, Int, (UploadCommit) -> Unit, (Transfer) -> Unit) -> Unit) {
        if (!state.available || !foreground || !canTransfer()) return
        startBatch(TransferQueue(checkNotNull(host), state.directory, initial, block))
    }

    private fun startBatch(queue: TransferQueue) {
        val guard = monitor?.guard ?: return
        val owner = api ?: return
        if (!foreground || state.busy || batch != null || queue.host != host || !state.available) return
        val generation = hostGeneration ?: return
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
            queue.start(viewModelScope, {
                if (owner.icePair != null) owner.borrowP2p()
                else PaneLanApi(BusinessClient.connect(repository, queue.host, guard, generation) {})
            },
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
        if (error == null && queue.uncertain > 0) {
            retry = queue
            note(null)
        } else if (error != null) {
            retry = queue
            when {
                error is HostKeyChangedException || monitor?.guard?.state?.isVerified != true ||
                    error is LanFailure && (error.status == 401 || error.status == 403 && !error.denied) ->
                    viewModelScope.launch { handleFailure(error) }
                queue.uncertain > 0 -> note(null) // The queue shows the review action.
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

    fun checkUploads() {
        val queue = retry ?: return
        if (queue.host != host || !state.available || queue.uncertain == 0) return
        run { repository ->
            folders.invalidate(queue.folder)
            queue.checkResults(checkNotNull(api))
            when {
                queue.uncertain > 0 -> note(UiMessage(R.string.upload_still_pending))
                queue.remaining.isNotEmpty() -> note(UiMessage(R.string.transfer_failed))
                else -> {
                    retry = null
                    if (state.screen == Screen.FOLDER && state.directory == queue.folder) reloadFolder(repository)
                    note(UiMessage(R.string.uploaded))
                }
            }
        }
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
        // The IO writer may still be entering commit. A subsequent run joins it before
        // deciding which items are retryable.
        if (current.upload) retry = batch
        stopBatch()
        note(UiMessage(if (current.upload) R.string.upload_cancelled else R.string.transfer_cancelled))
    }

    fun trimPreviews() = thumbnails.clear()

    private fun clearPreviews(evictThumbnails: Boolean = true) {
        previewJobs.toList().forEach { it.cancel() }
        filmstripLoad?.cancel()
        filmstripLoad = null
        filmstripChunkLoad?.cancel()
        filmstripChunkLoad = null
        loadingChunkIndex = null
        spriteChunkCache.clear()
        if (evictThumbnails) thumbnails.clear()
        overviewAttempted = false
        sprite = null
        spriteChunks = emptyList()
    }

    // UI and cache publication run on Main. Cancel before eviction so a late decode cannot repopulate the cache.
    private suspend fun <T> preview(thumbnail: Boolean = false, optional: Boolean = thumbnail,
                                    block: suspend (String, PaneLanApi) -> T): T? = coroutineScope {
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
                    e is LanFailure && e.status == 403 && !e.denied ->
                        disconnect(Connection.UNVERIFIED, UiMessage(R.string.route_refused))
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
                    optional && e is IOException && e !is SSLException && route?.isVerified == true -> {
                        val generation = hostGeneration
                        if (generation == null || local.await()?.isGenerationLive(computer, generation) != true) {
                            disconnect(Connection.REVOKED, UiMessage(R.string.pairing_revoked))
                        } else try {
                            client.requireActive()
                        } catch (_: IOException) {
                            pathLost(monitor?.guard?.state?.takeUnless { it.isVerified }
                                ?: DirectPathState.PAUSED_NETWORK_CHANGE)
                        }
                    }
                    e is IOException -> disconnect(Connection.OFFLINE, UiMessage(R.string.disconnected), recoverable = true)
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
    private suspend fun <T> withReader(optional: Boolean = false, block: suspend (PaneLanApi) -> T): T? =
        preview(optional = optional) { computer, owner ->
            check(state.share?.stat == true)
            val guard = checkNotNull(monitor).guard
            val repository = checkNotNull(local.await())
            val generation = checkNotNull(hostGeneration)
            withContext(Dispatchers.IO) {
                val reader = if (owner.icePair != null) owner.borrowP2p()
                    else PaneLanApi(BusinessClient.connect(repository, computer, guard, generation) {})
                reader.use { block(it) }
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
            val spec = overviewSpec(movie.duration)
            val result = withReader(optional = true) { reader ->
                retryFilmstrip(onBusy = { withContext(Dispatchers.Main) { filmstripChunkLoad?.join() } }) {
                    try {
                        reader.sprite(movie.share, movie.path, movie.version, spec.count, spec.width)
                    } catch (e: LanFailure) {
                        if (e.status == 429) withContext(Dispatchers.Main) {
                            if (filmstripLoad === job) overviewAttempted = true
                        }
                        throw e
                    }
                }
            }
            if (foreground && playback?.movie === movie && state.screen == Screen.PLAYER) {
                if (result != null) spriteChunks = spriteChunkCache.reserveOverview(result)
                sprite = result
                overviewAttempted = true
            }
        } finally {
            if (filmstripLoad === job) filmstripLoad = null
        }
    }

    fun cancelFilmstripWindow() {
        filmstripChunkLoad?.cancel()
        filmstripChunkLoad = null
        loadingChunkIndex = null
    }

    fun requestFilmstripWindow(movie: Movie, timestampMs: Long, debounceMs: Long = 0) {
        val spec = planFilmstripWindow(movie.duration, timestampMs, sprite?.times?.size ?: 0)
            ?: return cancelFilmstripWindow()
        if (movie.audioOnly || playback?.movie !== movie || !foreground || !state.available ||
            state.screen != Screen.PLAYER || state.share?.preview != true || state.share?.stat != true) return
        if (loadingChunkIndex == spec.index && filmstripChunkLoad?.isActive == true) return
        cancelFilmstripWindow()
        if (spriteChunkCache[spec.index] != null) return
        loadingChunkIndex = spec.index
        filmstripChunkLoad = viewModelScope.launch {
            val job = coroutineContext.job
            try {
                delay(debounceMs)
                val chunk = withReader(optional = true) { reader ->
                    retryFilmstrip {
                        reader.sprite(movie.share, movie.path, movie.version, spec.frameCount, spec.frameWidth,
                            spec.startMs, spec.endMs)
                    }
                } ?: return@launch
                if (foreground && playback?.movie === movie && state.screen == Screen.PLAYER &&
                    filmstripChunkLoad === job) {
                    spriteChunks = spriteChunkCache.put(SpriteWindow(spec.index, spec.startMs, spec.endMs, chunk))
                }
            } finally {
                if (filmstripChunkLoad === job) {
                    filmstripChunkLoad = null
                    loadingChunkIndex = null
                }
            }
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
        if (state.multi != null) return toggleSelected(entry)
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
        if (entry.isImage && state.cursorStale) run { repo ->
            reloadFolder(repo)
            val fresh = state.entries.singleOrNull {
                it.isImage && state.directory.child(it.name) == item.path && it.version == entry.version
            } ?: return@run note(UiMessage(R.string.source_changed))
            openReader(share, Selection(fresh, item.path))
        } else if (entry.isVideo || entry.kind == FileKind.AUDIO) run { play(it, share, item.path.relativePath, entry) }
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
            entries = listOf(entry), nextCursor = null, query = null, cursorStale = false)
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
        val generation = checkNotNull(hostGeneration)
        val route = routeGeneration
        val queue = if (entry.kind == FileKind.AUDIO && origin == null) state.audioQueue(computer) else emptyList()
        val request = withContext(Dispatchers.IO) {
            fun connect(onEpoch: (Long) -> Unit) =
                if (client.icePair != null) client.borrowP2p(onEpoch)
                else PaneLanApi(BusinessClient.connect(repository, computer, guard, generation, invalidateCache = onEpoch))
            // The daemon pins an open reader to the probing connection. Release it
            // before loading progress, even if the service never starts playback.
            val movie = connect {}.use { probe ->
                val grant = probe.freshGrant(share.id, path, entry.version)
                // Audio-only media has no video stream for the PC probe. Media3 extracts its timeline.
                if (entry.kind == FileKind.AUDIO) Movie(computer, share.id, path, entry.version, 0, audioOnly = true)
                else {
                    val info = grant.withId { id -> withCall { probe.probeMedia(id, entry.version, it) } }
                    Movie(computer, share.id, path, entry.version, info.durationMs, info.tracks)
                }
            }
            val progress = ResumeProgress(movie, repository, client,
                app.getSharedPreferences("playback_ack", Context.MODE_PRIVATE), generation)
            PlaybackRequest(movie, if (movie.audioOnly) 0 else withCall { progress.load(it) }, progress, ::connect, {
                api === client && routeGeneration == route && monitor?.guard === guard && guard.state.isVerified &&
                    repository.isGenerationLive(computer, generation)
            }, audioQueue = queue) { reason ->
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
        filmstripLoad?.cancel()
        filmstripLoad = null
        filmstripChunkLoad?.cancel()
        filmstripChunkLoad = null
        loadingChunkIndex = null
        spriteChunkCache.clear()
        overviewAttempted = false
        sprite = null
        spriteChunks = emptyList()
        when (reason) {
            PlaybackCloseReason.CONNECTION_LOST ->
                disconnect(Connection.OFFLINE, UiMessage(R.string.connection_lost), recoverable = true)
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
        if (state.screen == Screen.REMOTE_DESKTOP) return leaveRemoteControl()
        ready = null
        if (state.transfer != null && !state.collapsed) {
            state = state.copy(collapsed = true, busy = false)
            return
        }
        if (state.screen in setOf(Screen.COMPUTERS, Screen.SHARES) && !state.available &&
            (state.busy || state.connection == Connection.CHECKING || monitor != null || handoff != null || api != null)) {
            disconnect(Connection.OFFLINE, null)
            state = state.copy(screen = Screen.COMPUTERS, message = null, handoffHost = null, handoffRemoteOnly = false)
            return
        }
        if (state.busy && state.screen != Screen.PAIR) {
            action?.cancel()
            state = state.copy(busy = false)
        }
        if (state.screen == Screen.FOLDER && state.multi != null) {
            state = state.copy(multi = null, destination = null, message = null)
            return
        }
        when (state.screen) {
            Screen.PLAYER -> playback?.finish()
            Screen.IMAGE, Screen.PDF_VIEWER, Screen.TEXT_VIEWER, Screen.DOC_VIEWER, Screen.INSTALL -> {
                val origin = mediaOrigin
                clearPreviews(evictThumbnails = origin != null &&
                    (origin.share?.id != state.share?.id || origin.path != state.path))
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
            else -> {
                handoff?.cancel()
                handoff = null
                handoffActive = false
                resumeLocation = null
                state = state.copy(screen = Screen.COMPUTERS, message = null, handoffHost = null, handoffRemoteOnly = false)
            }
        }
    }

    fun foreground() {
        if (!foreground) previewGeneration++
        foreground = true
        val awayMs = backgroundedAtMs?.let { clockMs() - it } ?: 0L
        backgroundedAtMs = null
        val activeClient = api
        if (activeClient != null && state.available && awayMs >= 10_000L &&
            batch == null && playback?.movie == null) {
            activeClient.evictIdleConnections()
        }
        val movie = playback?.movie
        if (state.screen == Screen.PLAYER && state.available && sprite == null && movie != null && !movie.audioOnly) {
            viewModelScope.launch { loadFilmstrip(movie) }
        }
        val resume = resumeLocation
        if (resume != null && !state.busy && state.connection != Connection.REVOKED &&
            state.computers.any { it.id == resume.hostId && !it.revoked }) {
            val remoteOnly = resume.remoteOnly || state.handoffRemoteOnly
            if (api == null && state.screen in setOf(Screen.SHARES, Screen.FOLDER, Screen.PLAYER)) {
                if (!remoteOnly) {
                    reconnectInPlace()
                } else if (autoConnect && !suppressAutoConnect) {
                    val pc = state.computers.first { it.id == resume.hostId && !it.revoked }
                    if (canUseRemote(pc.id, networks())) reconnectInPlace()
                    else scheduleHandoff(pc)
                }
            } else if (api != null && state.available && host == resume.hostId && state.screen == Screen.SHARES) {
                run { repository ->
                    restoreLocation(repository, resume)
                    if (resumeLocation == resume) resumeLocation = null
                }
            } else {
                state.computers.firstOrNull { it.id == state.handoffHost }?.let(::scheduleHandoff)
            }
        } else {
            state.computers.firstOrNull { it.id == state.handoffHost }?.let(::scheduleHandoff)
        }
        expireHandoff?.cancel()
        if (temporary.handedOff) temporary.clear()
        picked?.let(::documentsPicked)
        val uploaded = uploadedWhileAway
        uploadedWhileAway = null
        if (uploaded != null && state.screen == Screen.FOLDER && state.directory == uploaded && !state.busy) {
            run { reloadFolder(it); note(UiMessage(R.string.uploaded)) }
        }
    }

    fun background() {
        foreground = false
        leaveRemoteControl()
        backgroundedAtMs = backgroundedAtMs ?: clockMs()
        handoff?.cancel()
        handoff = null
        handoffActive = false
        if (state.busy && state.connection == Connection.CHECKING) disconnect(Connection.OFFLINE, null, preserveResume = resumeLocation)
        if (state.screen == Screen.IMAGE && state.transfer == null && state.busy) {
            action?.cancel()
            state = state.copy(busy = false)
        }
        if (temporary.handedOff) {
            // Bound the ACTION_VIEW or ACTION_SEND grant even with App lock off. Locking can clear it sooner.
            expireHandoff = viewModelScope.launch {
                delay(lockDelayMs)
                temporary.clear()
            }
        } else temporary.clear()
        clearPreviews()
        ready = null
        // A pending stat/probe must not start a new movie after the gate has closed.
        if ((state.screen == Screen.FOLDER || state.screen == Screen.SHARES) &&
            state.busy && (state.transfer == null || state.collapsed)) {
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
