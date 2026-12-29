package dev.pane.app

import android.content.ComponentName
import android.content.Intent
import android.graphics.Bitmap
import android.os.Looper
import androidx.lifecycle.ViewModelProvider
import androidx.lifecycle.ViewModelStore
import androidx.lifecycle.viewModelScope
import androidx.lifecycle.viewmodel.initializer
import androidx.lifecycle.viewmodel.viewModelFactory
import androidx.room.Room
import dev.pane.app.api.*
import dev.pane.app.auth.AuthGate
import dev.pane.app.auth.OperationType
import dev.pane.app.auth.Policy
import dev.pane.app.auth.Prompt
import dev.pane.app.auth.Target
import dev.pane.app.data.PaneDatabase
import dev.pane.app.data.PaneRepository
import dev.pane.app.lan.DiscoveryHint
import dev.pane.app.lan.Endpoint
import dev.pane.app.lan.LocalNetworkPermissionController
import dev.pane.app.lan.PANE_NSD
import dev.pane.app.netguard.DirectPathGuard
import dev.pane.app.netguard.DirectPathState
import dev.pane.app.netguard.Evidence
import dev.pane.app.netguard.MonitoredPath
import dev.pane.app.netguard.NetworkAvailability
import dev.pane.app.player.PanePlaybackService
import dev.pane.app.protocol.*
import dev.pane.app.security.DeviceIdentity
import dev.pane.app.ui.*
import kotlinx.coroutines.launch
import mockwebserver3.Dispatcher
import mockwebserver3.MockResponse
import mockwebserver3.MockWebServer
import mockwebserver3.RecordedRequest
import org.junit.Assert.*
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.Robolectric
import org.robolectric.RobolectricTestRunner
import org.robolectric.RuntimeEnvironment
import org.robolectric.Shadows.shadowOf
import org.robolectric.annotation.Config
import org.robolectric.annotation.ConscryptMode
import java.io.ByteArrayOutputStream
import java.io.Closeable
import java.net.InetAddress
import java.net.ServerSocket
import java.net.Socket
import java.time.Duration
import java.util.concurrent.CopyOnWriteArrayList
import java.util.concurrent.atomic.AtomicInteger
import javax.net.ServerSocketFactory

@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35], shadows = [ServerSocketShadow::class])
@ConscryptMode(ConscryptMode.Mode.OFF)
class T31ResilienceAndRemoteDesktopTest {
    private val main get() = shadowOf(Looper.getMainLooper())

    private fun await(advance: Boolean = false, condition: () -> Boolean) {
        repeat(1000) {
            if (advance) main.idleFor(Duration.ofMillis(50)) else main.idle()
            if (condition()) return
            Thread.sleep(10)
        }
        fail("Timed out waiting for condition")
    }

    private inner class Fixture : Closeable {
        val app = RuntimeEnvironment.getApplication()
        val host = DeviceIdentity.generate()
        private val db = Room.inMemoryDatabaseBuilder(app, PaneDatabase::class.java).allowMainThreadQueries().build()
        val repo = PaneRepository(db, testProtector())
        val saved = Computer("saved", "Desktop", false)
        val server = MockWebServer()
        val acceptedSockets = CopyOnWriteArrayList<Socket>()
        private val store = ViewModelStore()
        var now = 1_000L
        var connectCalls = 0
        var activeMonitors = 0
        val routeAttempts = CopyOnWriteArrayList<String>()
        var network = NetworkAvailability(true, false, false, null)
        lateinit var reportPath: (DirectPathState) -> Unit
        lateinit var vm: LanViewModel

        init {
            repo.paired(saved.id, saved.name, host.pin, "192.168.1.2:44771", ByteArray(32) { 7 })
            server.serverSocketFactory = object : ServerSocketFactory() {
                override fun createServerSocket() = object : ServerSocket() {
                    override fun accept(): Socket = super.accept().also { acceptedSockets.add(it) }
                }
                override fun createServerSocket(port: Int) = ServerSocket(port)
                override fun createServerSocket(port: Int, backlog: Int) = ServerSocket(port, backlog)
                override fun createServerSocket(port: Int, backlog: Int, address: InetAddress) =
                    ServerSocket(port, backlog, address)
            }
            server.useHttps(serverTls(host, repo.identity))
            server.requireClientAuth()
            server.start(InetAddress.getByName("127.0.0.1"), 0)
            server.serveMovie()
        }

        fun launch(permission: LocalNetworkPermissionController = LocalNetworkPermissionController(36) { false }) {
            store.clear()
            val factory = viewModelFactory {
                initializer {
                    LanViewModel(
                        app = app,
                        permission = permission,
                        openRepository = { repo },
                        networks = { network },
                        observeRemote = { target, report ->
                            connectCalls++
                            activeMonitors++
                            routeAttempts.add("remote")
                            reportPath = report
                            val guard = DirectPathGuard(target, permission, testLoopback = true)
                            guard.changed {
                                Evidence(
                                    networkHandle = network.handle,
                                    internet = true,
                                    cellular = true,
                                    vpn = false,
                                    redirect = false,
                                    bindNetwork = {},
                                    resolve = { listOf(InetAddress.getByName("127.0.0.1")) }
                                )
                            }
                            object : MonitoredPath {
                                override val guard = guard
                                override fun close() {
                                    activeMonitors--
                                    guard.close()
                                }
                            }
                        },
                        observePath = { _, report ->
                            connectCalls++
                            activeMonitors++
                            routeAttempts.add("lan")
                            reportPath = report
                            object : MonitoredPath {
                                override val guard = loopbackGuard(server.port)
                                override fun close() {
                                    activeMonitors--
                                    guard.close()
                                }
                            }
                        }
                    ).apply { clockMs = { now } }
                }
            }
            vm = ViewModelProvider.create(store, factory)[LanViewModel::class]
            await { vm.state.computers.isNotEmpty() }
        }

        fun connectHost() {
            launch()
            vm.connect(saved, "")
            await(advance = true) { !vm.state.busy && vm.state.available }
            assertEquals(Screen.SHARES, vm.state.screen)
        }

        override fun close() {
            store.clear()
            server.close()
            db.close()
        }
    }

    @Test fun backgroundDisconnectPreservesFolderAndForegroundAutoReconnectsInPlace() = Fixture().use { f ->
        with(f) {
            val normal = server.dispatcher
            val failBrowse = java.util.concurrent.atomic.AtomicBoolean(false)
            server.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    if (failBrowse.get() && request.target == "/v1/files/browse") {
                        return MockResponse.Builder().code(200).body("{}").build()
                    }
                    return normal.dispatch(request)
                }
            }
            connectHost()
            val share = vm.state.shares.single()
            vm.open(share, "movies/2026")
            await { !vm.state.busy }
            assertEquals(Screen.FOLDER, vm.state.screen)
            assertEquals("movies/2026", vm.state.path)

            // Simulate a backgrounded socket IO failure while browsing this folder.
            vm.background()
            val oldServer = server
            // Drop all live sockets + close an active request by triggering an IO error on browse.
            val deadPort = oldServer.port
            val replacement = MockWebServer()
            replacement.useHttps(serverTls(host, repo.identity))
            replacement.requireClientAuth()
            replacement.serveMovie()
            try {
                // Close server socket briefly during refresh to trigger Connection.OFFLINE disconnect.
                acceptedSockets.forEach { runCatching { it.close() } }
                server.dispatcher = object : Dispatcher() {
                    override fun dispatch(request: RecordedRequest): MockResponse {
                        if (request.target == "/v1/files/browse") {
                            acceptedSockets.forEach { runCatching { it.close() } }
                        }
                        return normal.dispatch(request)
                    }
                }
                vm.refresh()
                await { !vm.state.busy && !vm.state.available }
                assertEquals(Connection.OFFLINE, vm.state.connection)
                assertEquals(Screen.SHARES, vm.state.screen)
                assertTrue(vm.canReconnectInPlace)

                // Restore normal responses and return to foreground -> auto-reconnects right into movies/2026!
                server.dispatcher = normal
                val beforeReconnects = connectCalls
                vm.foreground()
                await(advance = true) { !vm.state.busy && vm.state.available }
                assertTrue(connectCalls > beforeReconnects)
                assertEquals(Screen.FOLDER, vm.state.screen)
                assertEquals("videos", vm.state.share?.id)
                assertEquals("movies/2026", vm.state.path)
            } finally {
                replacement.close()
            }
        }
    }

    @Test fun backgroundPlaybackConnectionLostAutoReconnectsAndRestoresFolderOnForeground() {
        val service = Robolectric.buildService(PanePlaybackService::class.java).create()
        try {
            Fixture().use { f ->
                with(f) {
                    shadowOf(app).setComponentNameAndServiceForBindService(
                        ComponentName(app, PanePlaybackService::class.java),
                        service.get().onBind(Intent(PanePlaybackService.LOCAL))
                    )
                    connectHost()
                    vm.open(vm.state.shares.single(), "series")
                    await { !vm.state.busy }
                    vm.choose(vm.state.entries.single())
                    await { vm.state.screen == Screen.PLAYER }

                    // Background while playing, then simulate OS killing playback sockets -> CONNECTION_LOST.
                    vm.background()
                    val before = connectCalls
                    vm.playback?.finish(dev.pane.app.player.PlaybackCloseReason.CONNECTION_LOST)
                    main.idle()
                    assertEquals(Connection.OFFLINE, vm.state.connection)
                    assertEquals(Screen.SHARES, vm.state.screen)
                    assertTrue(vm.canReconnectInPlace)

                    // Returning to foreground auto-reconnects in place and restores the folder without COMPUTERS!
                    vm.foreground()
                    await(advance = true) { !vm.state.busy && vm.state.available }
                    assertEquals(before + 1, connectCalls)
                    assertEquals(Screen.FOLDER, vm.state.screen)
                    assertEquals("videos", vm.state.share?.id)
                    assertEquals("series", vm.state.path)
                }
            }
        } finally {
            service.destroy()
        }
    }

    @Test fun terminalDisconnectsAndExplicitBackNeverAutoReconnectOnForeground() = Fixture().use { f ->
        with(f) {
            val normal = server.dispatcher

            // 1. Explicit Back to COMPUTERS clears resume state.
            connectHost()
            vm.open(vm.state.shares.single())
            await { !vm.state.busy }
            vm.back()
            vm.back()
            assertEquals(Screen.COMPUTERS, vm.state.screen)
            val afterBack = connectCalls
            vm.background()
            vm.foreground()
            main.idleFor(Duration.ofMillis(400))
            assertEquals(afterBack, connectCalls)

            // 2. 401 REVOKED never auto-reconnects.
            vm.connect(saved, "")
            await(advance = true) { !vm.state.busy && vm.state.available }
            server.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest) = MockResponse.Builder().code(401).build()
            }
            vm.refresh()
            await { !vm.state.busy && !vm.state.available }
            assertEquals(Connection.REVOKED, vm.state.connection)
            assertFalse(vm.canReconnectInPlace)
            val afterRevoke = connectCalls
            vm.background()
            vm.foreground()
            main.idleFor(Duration.ofMillis(400))
            assertEquals(afterRevoke, connectCalls)

            // 3. 403 route_refused never auto-reconnects.
            server.dispatcher = normal
            vm.connect(saved, "")
            await(advance = true) { !vm.state.busy && vm.state.available }
            server.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest) = MockResponse.Builder().code(403).build()
            }
            vm.refresh()
            await { !vm.state.busy && !vm.state.available }
            assertEquals(Connection.UNVERIFIED, vm.state.connection)
            assertEquals(R.string.route_refused, vm.state.message?.id)
            assertFalse(vm.canReconnectInPlace)
            val afterRefused = connectCalls
            vm.background()
            vm.foreground()
            main.idleFor(Duration.ofMillis(400))
            assertEquals(afterRefused, connectCalls)

            // 4. HostKeyChangedException never auto-reconnects.
            server.dispatcher = normal
            vm.connect(saved, "")
            await(advance = true) { !vm.state.busy && vm.state.available }
            vm.open(vm.state.shares.single())
            await { !vm.state.busy }
            server.useHttps(serverTls(DeviceIdentity.generate(), repo.identity))
            // Force a fresh socket by aging background > 10s so the host key check triggers.
            vm.background()
            now += 15_000L
            vm.foreground()
            vm.refresh()
            await { !vm.state.busy && !vm.state.available }
            assertEquals(R.string.host_key_changed, vm.state.message?.id)
            assertFalse(vm.canReconnectInPlace)
            val afterPin = connectCalls
            vm.background()
            vm.foreground()
            main.idleFor(Duration.ofMillis(400))
            assertEquals(afterPin, connectCalls)
        }
    }

    @Test fun foregroundAfterTenSecondsEvictsIdleConnectionsForFreshSocket() = Fixture().use { f ->
        with(f) {
            connectHost()
            val socketsBefore = acceptedSockets.size
            assertTrue(socketsBefore >= 1)

            // Short background (< 10s) keeps pooled connection intact.
            vm.background()
            now += 5_000L
            vm.foreground()
            vm.refresh()
            await { !vm.state.busy }
            assertEquals(socketsBefore, acceptedSockets.size)

            // Long background (>= 10s) evicts idle connections so next request opens a fresh TLS 1.3 socket.
            vm.background()
            now += 12_000L
            vm.foreground()
            vm.refresh()
            await { !vm.state.busy }
            assertEquals(socketsBefore + 1, acceptedSockets.size)
            assertTrue(vm.state.available)
        }
    }

    @Test fun manualInPlaceReconnectFromOfflineBrowserRestoresLocation() = Fixture().use { f ->
        with(f) {
            val normal = server.dispatcher
            connectHost()
            vm.open(vm.state.shares.single(), "clips")
            await { !vm.state.busy }
            assertEquals("clips", vm.state.path)

            // Trigger recoverable offline disconnect while staying in foreground.
            server.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    acceptedSockets.forEach { runCatching { it.close() } }
                    return normal.dispatch(request)
                }
            }
            vm.refresh()
            await { !vm.state.busy && !vm.state.available }
            assertEquals(Screen.SHARES, vm.state.screen)
            assertTrue(vm.canReconnectInPlace)

            // Tapping in-place Reconnect button restores clips without visiting COMPUTERS.
            server.dispatcher = normal
            vm.reconnectInPlace()
            await(advance = true) { !vm.state.busy && vm.state.available }
            assertEquals(Screen.FOLDER, vm.state.screen)
            assertEquals("videos", vm.state.share?.id)
            assertEquals("clips", vm.state.path)
        }
    }

    @Test fun longVideoLoadsGlobalAndWindowedFilmstripChunksWith422FallbackAndBackgroundEviction() {
        val service = Robolectric.buildService(PanePlaybackService::class.java).create()
        try {
            Fixture().use { f ->
                with(f) {
                    shadowOf(app).setComponentNameAndServiceForBindService(
                        ComponentName(app, PanePlaybackService::class.java),
                        service.get().onBind(Intent(PanePlaybackService.LOCAL))
                    )
                    val durationMs = 45 * 60_000L // 45 min -> 5m windows
                    val normal = server.dispatcher
                    val filmstripPayloads = CopyOnWriteArrayList<String>()
                    val failChunk = java.util.concurrent.atomic.AtomicBoolean(false)

                    val overviewJpeg = ByteArrayOutputStream().apply {
                        assertTrue(Bitmap.createBitmap(192, 136, Bitmap.Config.ARGB_8888)
                            .compress(Bitmap.CompressFormat.JPEG, 85, this))
                    }.toByteArray().base64Url()
                    val jpegBytes = ByteArrayOutputStream().apply {
                        assertTrue(Bitmap.createBitmap(240, 136, Bitmap.Config.ARGB_8888)
                            .compress(Bitmap.CompressFormat.JPEG, 85, this))
                    }.toByteArray().base64Url()

                    server.dispatcher = object : Dispatcher() {
                        override fun dispatch(request: RecordedRequest): MockResponse {
                            if (request.target == "/v1/media/probe") {
                                return MockResponse.Builder().addHeader("Pane-Media-Cache-Epoch", "1")
                                    .body("""{"durationMs":$durationMs,"bitrate":321,"container":"mov","tracks":[{"index":0,"codec_type":"video","codec_name":"h264"}]}""")
                                    .build()
                            }
                            if (request.target == "/v1/media/filmstrip") {
                                val reqJson = request.body!!.toByteArray().decodeToString()
                                filmstripPayloads.add(reqJson)
                                val parsed = Wire.parse(reqJson.toByteArray()).asJsonObject
                                if (filmstripPayloads.size == 1) return MockResponse.Builder().code(429).build()
                                val width = parsed["frameWidth"].asInt
                                val jpeg = if (width == 96) overviewJpeg else jpegBytes
                                if (parsed.has("startMs") && failChunk.get()) {
                                    return MockResponse.Builder().code(422).body("{}").build()
                                }
                                val start = if (parsed.has("startMs")) parsed["startMs"].asLong else 0L
                                val end = if (parsed.has("endMs")) parsed["endMs"].asLong else durationMs
                                val stamps = (0..3).map { start + (end - start) * it / 4 }.joinToString(",")
                                val body = """{"fileId":"grant","fileVersion":${fileVersion().canonical},"durationMs":$durationMs,"contentType":"image/jpeg","frameWidth":$width,"frameHeight":68,"cols":2,"rows":2,"timestampsMs":[$stamps],"dataBase64Url":"$jpeg"}"""
                                return MockResponse.Builder().body(body).build()
                            }
                            return normal.dispatch(request)
                        }
                    }

                    connectHost()
                    vm.open(vm.state.shares.single())
                    await { !vm.state.busy }
                    vm.choose(vm.state.entries.single())
                    await { vm.state.screen == Screen.PLAYER }
                    val movie = checkNotNull(vm.playback?.movie)
                    assertEquals(durationMs, movie.duration)

                    // A busy overview must not block a settled detail request.
                    val globalJob = vm.viewModelScope.launch { vm.loadFilmstrip(movie) }
                    await { vm.overviewAttempted }
                    assertNull(vm.sprite)
                    val globalReq = Wire.parse(filmstripPayloads.first().toByteArray()).asJsonObject
                    globalReq.exactly("fileId", "fileVersion", "frameWidth", "frameCount")
                    assertEquals(96, globalReq["frameWidth"].asInt)
                    assertEquals(24, globalReq["frameCount"].asInt)

                    // Level 2: request chunk for window 1 (5:00..10:00).
                    vm.requestFilmstripWindow(movie, 320_000L, debounceMs = 0L)
                    await { vm.spriteChunks.any { it.index == 1 } }
                    val chunkReq = Wire.parse(filmstripPayloads.last().toByteArray()).asJsonObject
                    chunkReq.exactly("fileId", "fileVersion", "frameCount", "frameWidth", "startMs", "endMs")
                    assertEquals(300_000L, chunkReq["startMs"].asLong)
                    assertEquals(600_000L, chunkReq["endMs"].asLong)
                    assertEquals(60, chunkReq["frameCount"].asInt)
                    assertEquals(120, chunkReq["frameWidth"].asInt)

                    main.idleFor(Duration.ofMillis(700))
                    await { globalJob.isCompleted }
                    assertNotNull(vm.sprite)
                    val count = filmstripPayloads.size
                    vm.requestFilmstripWindow(movie, 650_000L, debounceMs = 180L)
                    vm.requestFilmstripWindow(movie, 320_000L)
                    main.idleFor(Duration.ofMillis(200))
                    assertEquals(count, filmstripPayloads.size)

                    // 422 on another chunk silently falls back to global sprite without disconnecting or stopping playback.
                    failChunk.set(true)
                    val countBefore422 = filmstripPayloads.size
                    vm.requestFilmstripWindow(movie, 920_000L, debounceMs = 0L)
                    await { filmstripPayloads.size > countBefore422 }
                    repeat(5) { main.idle(); Thread.sleep(10) }
                    assertTrue(vm.state.available)
                    assertEquals(Screen.PLAYER, vm.state.screen)
                    assertNotNull(vm.sprite)
                    assertEquals(1, vm.spriteChunks.size)

                    // Small sheets that fit in the byte budget stay available.
                    failChunk.set(false)
                    for (idx in 2..6) {
                        vm.requestFilmstripWindow(movie, idx * 300_000L + 10_000L, debounceMs = 0L)
                        await { vm.spriteChunks.any { it.index == idx } }
                    }
                    assertEquals(6, vm.spriteChunks.size)
                    assertTrue(vm.spriteChunks.any { it.index == 1 })

                    // background() evicts both global sprite and windowed chunks.
                    vm.background()
                    assertNull(vm.sprite)
                    assertTrue(vm.spriteChunks.isEmpty())
                }
            }
        } finally {
            service.destroy()
        }
    }

    @Test fun remoteDesktopLoadsStatusAndLaunchesMoonlightWithStrongAuthProtection() = Fixture().use { f ->
        with(f) {
            assertEquals(listOf(HostTab.SHARES, HostTab.FAVORITES, HostTab.TRASH), HostTab.entries)
            val normal = server.dispatcher
            val desktopCalls = AtomicInteger()
            server.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    if (request.target == "/v1/remote-desktop") {
                        desktopCalls.incrementAndGet()
                        return MockResponse.Builder()
                            .body("""{"sunshineInstalled":true,"sunshineRunning":true,"sunshinePort":47984,"hostAddress":"192.168.8.107","moonlightUri":"moonlight://192.168.8.107:47984"}""")
                            .build()
                    }
                    return normal.dispatch(request)
                }
            }

            connectHost()
            vm.loadRemoteDesktop()
            await { !vm.state.remoteDesktopLoading && vm.state.remoteDesktop != null }
            assertEquals(1, desktopCalls.get())
            val desktop = checkNotNull(vm.state.remoteDesktop)
            assertTrue(desktop.sunshineRunning)
            assertEquals("192.168.8.107", desktop.hostAddress)
            assertTrue(desktop.canLaunch)

            val prompted = mutableListOf<Pair<Target?, Policy>>()
            val gate = AuthGate(Prompt { target, policy, done ->
                prompted.add(target to policy)
                done(true)
            }, { now }, requireUnlock = false)

            var launches = 0
            vm.openRemote(gate) { launches++ }
            assertEquals(1, launches)
            assertEquals(OperationType.REMOTE_CONTROL, prompted.last().first?.operationType)
            assertEquals(Policy.STRONG, prompted.last().second)

            // Also works from inside a FOLDER screen.
            vm.open(vm.state.shares.single())
            await { !vm.state.busy }
            assertEquals(Screen.FOLDER, vm.state.screen)
            vm.openRemote(gate) { launches++ }
            assertEquals(2, launches)
        }
    }

    @Test fun networkChangePauseWithAutoConnectOffDoesNotStickBrowserOnReconnecting() = Fixture().use { f ->
        with(f) {
            connectHost()
            assertFalse(vm.autoConnect)
            vm.open(vm.state.shares.single(), "clips")
            await { !vm.state.busy }
            reportPath(DirectPathState.PAUSED_NETWORK_CHANGE)
            main.idleFor(Duration.ofSeconds(3))
            assertEquals(Connection.CHECKING, vm.state.connection)
            assertFalse(vm.isReconnecting)
            assertTrue(vm.canReconnectInPlace)
            assertEquals(Screen.SHARES, vm.state.screen)
        }
    }

    @Test fun autoHandoffRestoresCapturedFolderAndExplicitBackCancelsPendingHandoff() = Fixture().use { f ->
        with(f) {
            connectHost()
            vm.rememberAutoConnect(true)
            vm.open(vm.state.shares.single(), "clips")
            await { !vm.state.busy }
            assertEquals("clips", vm.state.path)

            // (a) Automatic route handoff restores the exact captured folder in place.
            val before = connectCalls
            reportPath(DirectPathState.OFFLINE)
            await(advance = true) { connectCalls > before && !vm.state.busy && vm.state.available }
            assertEquals(Screen.FOLDER, vm.state.screen)
            assertEquals("videos", vm.state.share?.id)
            assertEquals("clips", vm.state.path)

            // (b) Pressing Back during pending handoff cancels it and yields 0 subsequent connect attempts.
            network = NetworkAvailability(false, false, false, null)
            reportPath(DirectPathState.OFFLINE)
            main.idle()
            assertEquals(saved.id, vm.state.handoffHost)
            assertTrue(vm.isReconnecting)
            val afterDrop = connectCalls
            vm.back()
            assertEquals(Screen.COMPUTERS, vm.state.screen)
            assertNull(vm.state.handoffHost)
            assertFalse(vm.isReconnecting)
            network = NetworkAvailability(true, false, false, null)
            main.idleFor(Duration.ofSeconds(3))
            assertEquals(afterDrop, connectCalls)
        }
    }

    @Test fun backDuringInPlaceVerificationAndDelayedLoadSharesCleansUpConnectionState() = Fixture().use { f ->
        with(f) {
            val normal = server.dispatcher
            connectHost()
            vm.open(vm.state.shares.single(), "clips")
            await { !vm.state.busy }

            // Trigger recoverable offline disconnect.
            reportPath(DirectPathState.OFFLINE)
            main.idle()
            assertTrue(vm.canReconnectInPlace)
            assertEquals(0, activeMonitors)

            // (a) Press Back during the 350ms in-place path verification window.
            vm.reconnectInPlace()
            await { activeMonitors == 1 }
            vm.back()
            main.idleFor(Duration.ofMillis(500))
            assertEquals(Screen.COMPUTERS, vm.state.screen)
            assertEquals(Connection.OFFLINE, vm.state.connection)
            assertFalse(vm.state.busy)
            assertFalse(vm.isReconnecting)
            assertEquals(0, activeMonitors)

            // (b) Reconnect again, then press Back while /v1/shares is blocked after diagnostics succeeded.
            connectHost()
            vm.open(vm.state.shares.single(), "clips")
            await { !vm.state.busy }
            reportPath(DirectPathState.OFFLINE)
            main.idle()

            val sharesEntered = java.util.concurrent.CountDownLatch(1)
            val releaseShares = java.util.concurrent.CountDownLatch(1)
            server.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    if (request.target == "/v1/shares") {
                        sharesEntered.countDown()
                        releaseShares.await(10, java.util.concurrent.TimeUnit.SECONDS)
                    }
                    return normal.dispatch(request)
                }
            }
            try {
                vm.reconnectInPlace()
                await(advance = true) { sharesEntered.count == 0L }
                vm.back()
            } finally {
                releaseShares.countDown()
            }
            main.idleFor(Duration.ofMillis(200))
            assertEquals(Screen.COMPUTERS, vm.state.screen)
            assertEquals(Connection.OFFLINE, vm.state.connection)
            assertFalse(vm.state.busy)
            assertFalse(vm.state.available)
            assertEquals(0, activeMonitors)
        }
    }

    @Test fun afterUnlockDoesNotAutoReconnectAfterTerminalRejection() = Fixture().use { f ->
        with(f) {
            val normal = server.dispatcher
            connectHost()
            vm.rememberAutoConnect(true)

            // 401 terminal rejection -> lock -> afterUnlock() must make 0 automatic connect attempts.
            server.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest) = MockResponse.Builder().code(401).build()
            }
            vm.refresh()
            await { !vm.state.busy && !vm.state.available }
            assertEquals(Connection.REVOKED, vm.state.connection)
            val after401 = connectCalls
            vm.background()
            vm.afterUnlock()
            main.idleFor(Duration.ofSeconds(1))
            assertEquals(after401, connectCalls)

            // Explicit user connect clears suppression; 403 route_refused suppresses again across afterUnlock().
            server.dispatcher = normal
            vm.connect(saved, "")
            await(advance = true) { !vm.state.busy && vm.state.available }
            server.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest) = MockResponse.Builder().code(403).build()
            }
            vm.refresh()
            await { !vm.state.busy && !vm.state.available }
            assertEquals(R.string.route_refused, vm.state.message?.id)
            val after403 = connectCalls
            vm.background()
            vm.afterUnlock()
            main.idleFor(Duration.ofSeconds(1))
            assertEquals(after403, connectCalls)
        }
    }

    @Test fun secondBackgroundDuringFolderRestoreResumesTargetFolderOnReturn() = Fixture().use { f ->
        with(f) {
            val normal = server.dispatcher
            connectHost()
            vm.open(vm.state.shares.single(), "clips")
            await { !vm.state.busy }
            assertEquals("clips", vm.state.path)

            // Disconnect recoverably while in background.
            vm.background()
            reportPath(DirectPathState.OFFLINE)
            main.idle()
            assertTrue(vm.canReconnectInPlace)

            // Block /v1/files/browse during the first foreground restore.
            val browseEntered = java.util.concurrent.CountDownLatch(1)
            val releaseBrowse = java.util.concurrent.CountDownLatch(1)
            val blockOnce = java.util.concurrent.atomic.AtomicBoolean(true)
            server.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    if (request.target == "/v1/files/browse" && blockOnce.compareAndSet(true, false)) {
                        browseEntered.countDown()
                        releaseBrowse.await(10, java.util.concurrent.TimeUnit.SECONDS)
                    }
                    return normal.dispatch(request)
                }
            }
            try {
                vm.foreground()
                await(advance = true) { browseEntered.count == 0L }
                assertTrue(vm.state.available)
                assertEquals(Screen.SHARES, vm.state.screen)
                // Second background cancels in-flight restore without losing "clips".
                vm.background()
            } finally {
                releaseBrowse.countDown()
            }
            main.idleFor(Duration.ofMillis(100))
            assertTrue(vm.state.available)
            assertEquals(Screen.SHARES, vm.state.screen)

            // Next foreground resumes restoring "clips" cleanly over the verified connection!
            vm.foreground()
            await { !vm.state.busy && vm.state.screen == Screen.FOLDER }
            assertEquals("videos", vm.state.share?.id)
            assertEquals("clips", vm.state.path)
        }
    }

    @Test fun failedRemoteDesktopRefreshClearsStaleStatusAndActiveHostIdClearsOnDisconnect() = Fixture().use { f ->
        with(f) {
            val normal = server.dispatcher
            val failRemote = java.util.concurrent.atomic.AtomicBoolean(false)
            server.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    if (request.target == "/v1/remote-desktop") {
                        return if (failRemote.get()) MockResponse.Builder().code(500).body("{}").build()
                        else MockResponse.Builder()
                            .body("""{"sunshineInstalled":true,"sunshineRunning":true,"sunshinePort":47984,"hostAddress":"192.168.8.107","moonlightUri":"moonlight://192.168.8.107:47984"}""")
                            .build()
                    }
                    return normal.dispatch(request)
                }
            }
            connectHost()
            assertEquals(saved.id, vm.state.activeHostId)

            vm.loadRemoteDesktop()
            await { !vm.state.remoteDesktopLoading && vm.state.remoteDesktop != null }
            assertTrue(vm.state.remoteDesktop!!.sunshineRunning)

            // Refresh fails with 500 -> stale remoteDesktop is cleared, error is set, launch is blocked.
            failRemote.set(true)
            vm.loadRemoteDesktop()
            await { !vm.state.remoteDesktopLoading && vm.state.remoteDesktopError != null }
            assertNull(vm.state.remoteDesktop)
            assertEquals(UiMessage(R.string.remote_load_failed), vm.state.remoteDesktopError)

            val gate = AuthGate(Prompt { _, _, done -> done(true) }, { now }, requireUnlock = false)
            var launches = 0
            vm.openRemote(gate) { launches++ }
            assertEquals(0, launches)

            // Disconnect clears activeHostId so parent LanApp resets remoteSheet across sessions.
            reportPath(DirectPathState.OFFLINE)
            main.idle()
            assertNull(vm.state.activeHostId)
        }
    }

    @Test fun bare403ThumbnailDuringPreviewSuppressesAutoReconnectOnUnlock() = Fixture().use { f ->
        with(f) {
            val normal = server.dispatcher
            val thumbCalls = AtomicInteger()
            server.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    if (request.target == "/v1/media/thumbnail") {
                        thumbCalls.incrementAndGet()
                        return MockResponse.Builder().code(403).body("").build()
                    }
                    return normal.dispatch(request)
                }
            }
            connectHost()
            vm.rememberAutoConnect(true)
            vm.open(vm.state.shares.single(), "clips")
            await { !vm.state.busy }
            assertEquals(1, connectCalls)
            val entry = vm.state.entries.single()

            val job = vm.viewModelScope.launch { vm.thumbnail(entry) }
            await { job.isCompleted }
            assertEquals(1, thumbCalls.get())
            assertEquals(Connection.UNVERIFIED, vm.state.connection)
            assertEquals(R.string.route_refused, vm.state.message?.id)
            assertFalse(vm.canReconnectInPlace)

            // Neither foreground() nor lock -> afterUnlock() may auto-reconnect after bare 403 refusal.
            vm.background()
            vm.afterUnlock()
            main.idleFor(Duration.ofSeconds(1))
            assertEquals(1, connectCalls)
            assertFalse(vm.state.available)
        }
    }

    @Test fun secondOfflineDuringFolderRestorePreservesPendingFolder() = Fixture().use { f ->
        with(f) {
            val normal = server.dispatcher
            connectHost()
            vm.rememberAutoConnect(true)
            vm.open(vm.state.shares.single(), "clips")
            await { !vm.state.busy }
            assertEquals("clips", vm.state.path)

            // Hold the first /v1/files/browse during auto-handoff folder restore.
            val browseEntered = java.util.concurrent.CountDownLatch(1)
            val releaseBrowse = java.util.concurrent.CountDownLatch(1)
            val blockOnce = java.util.concurrent.atomic.AtomicBoolean(true)
            server.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    if (request.target == "/v1/files/browse" && blockOnce.compareAndSet(true, false)) {
                        browseEntered.countDown()
                        releaseBrowse.await(10, java.util.concurrent.TimeUnit.SECONDS)
                    }
                    return normal.dispatch(request)
                }
            }
            try {
                // First OFFLINE triggers Auto-connect -> verification + shares succeed, then blocks in browse.
                reportPath(DirectPathState.OFFLINE)
                await(advance = true) { browseEntered.count == 0L }
                assertTrue(vm.state.available)
                assertEquals(Screen.SHARES, vm.state.screen)

                // Background, then report a SECOND OFFLINE on the current monitor before releasing browse.
                vm.background()
                reportPath(DirectPathState.OFFLINE)
                main.idle()
                assertFalse(vm.state.available)
                assertTrue(vm.canReconnectInPlace)
            } finally {
                releaseBrowse.countDown()
            }

            // Return to foreground -> must still restore videos/clips (NOT empty root path!).
            vm.foreground()
            await(advance = true) { !vm.state.busy && vm.state.available && vm.state.screen == Screen.FOLDER }
            assertEquals("videos", vm.state.share?.id)
            assertEquals("clips", vm.state.path)
        }
    }

    @Test fun interruptedPickerHandoffPreservesRemoteOnlyAndNeverRetriesLan() = Fixture().use { f ->
        with(f) {
            val lanPeer = Endpoint.parse("192.168.1.2:44771")
            val permission = LocalNetworkPermissionController(37) { false }
            val txt = mapOf(
                "v" to "1",
                "id" to saved.id,
                "fp" to host.pin.take(16),
                "pair" to "44772",
                "mtls" to lanPeer.port.toString()
            ).mapValues { it.value.toByteArray() }
            network = NetworkAvailability(lan = true, wan = true, overlay = false, handle = 1L)
            permission.picked(DiscoveryHint.parse(PANE_NSD, lanPeer.address, lanPeer.port, txt), 1L)

            launch(permission)
            vm.rememberAutoConnect(true)
            vm.saveRemote(saved.id, "home.example.com:${server.port}")

            // Initial connect over picker-scoped LAN.
            vm.connect(saved, "")
            await(advance = true) { !vm.state.busy && vm.state.available }
            assertEquals(listOf("lan"), routeAttempts)
            vm.open(vm.state.shares.single(), "clips")
            await { !vm.state.busy }
            assertEquals("clips", vm.state.path)

            // PAUSED_NETWORK_CHANGE while picker grant is still present -> remote-only handoff starts after debounce.
            reportPath(DirectPathState.PAUSED_NETWORK_CHANGE)
            // Advance 50ms at a time until remote verification begins (still inside the 350ms verify delay).
            await(advance = true) { routeAttempts.size == 2 }
            assertEquals(listOf("lan", "remote"), routeAttempts)
            assertTrue(vm.state.busy)
            assertEquals(Connection.CHECKING, vm.state.connection)

            // Background during the 350ms remote verification delay.
            vm.background()
            main.idle()
            assertFalse(vm.state.available)
            assertTrue(vm.state.handoffRemoteOnly)

            // Return to foreground -> must stay remote-only (LAN -> remote -> remote, NEVER a 2nd LAN attempt!).
            vm.foreground()
            await(advance = true) { !vm.state.busy && vm.state.available && vm.state.screen == Screen.FOLDER }
            assertEquals(listOf("lan", "remote", "remote"), routeAttempts)
            assertEquals("videos", vm.state.share?.id)
            assertEquals("clips", vm.state.path)
        }
    }
}
