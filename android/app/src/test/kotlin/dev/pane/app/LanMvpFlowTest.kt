package dev.pane.app

import android.content.ComponentName
import android.content.Intent
import android.os.Build
import android.os.Looper
import androidx.lifecycle.ViewModelProvider
import androidx.lifecycle.ViewModelStore
import androidx.lifecycle.viewmodel.initializer
import androidx.lifecycle.viewmodel.viewModelFactory
import androidx.room.Room
import dev.pane.app.api.*
import dev.pane.app.data.PaneDatabase
import dev.pane.app.data.PaneRepository
import dev.pane.app.lan.*
import dev.pane.app.netguard.DirectPathState
import dev.pane.app.netguard.MonitoredPath
import dev.pane.app.player.PanePlaybackService
import dev.pane.app.protocol.*
import dev.pane.app.security.DeviceIdentity
import dev.pane.app.ui.*
import com.google.zxing.BarcodeFormat
import com.google.zxing.qrcode.QRCodeWriter
import mockwebserver3.MockWebServer
import mockwebserver3.RecordedRequest
import org.bouncycastle.jsse.BCSSLSocket
import org.junit.Assert.*
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.Robolectric
import org.robolectric.RobolectricTestRunner
import org.robolectric.RuntimeEnvironment
import org.robolectric.Shadows.shadowOf
import org.robolectric.annotation.Config
import org.robolectric.annotation.ConscryptMode
import org.robolectric.annotation.Implementation
import org.robolectric.annotation.Implements
import org.robolectric.util.ReflectionHelpers
import java.io.Closeable
import java.net.InetAddress
import java.net.ServerSocket
import java.net.Socket
import java.time.Duration
import java.time.Instant
import java.util.concurrent.CountDownLatch
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.TimeUnit
import javax.net.ServerSocketFactory
import javax.net.ssl.SSLSocket

// OkHttp's Android adapter doesn't recognize MockWebServer's JDK sockets for ALPN.
// Enable real HTTP/2 negotiation on the server only, leaving Pane's BCJSSE adapter intact.
@Implements(className = "android.net.ssl.SSLSockets", minSdk = 29)
internal class ServerSocketShadow {
    companion object {
        @Implementation @JvmStatic fun isSupportedSocket(socket: SSLSocket) = socket !is BCSSLSocket
        @Implementation @JvmStatic fun setUseSessionTickets(socket: SSLSocket, enabled: Boolean) = Unit
    }
}

@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35], shadows = [ServerSocketShadow::class])
@ConscryptMode(ConscryptMode.Mode.OFF)
class LanMvpFlowTest {
    private val share = Share("movies", true, true, true)
    private val entry = Entry("opaque", fileVersion(), "movie.mp4", false, Instant.now().plusSeconds(120))
    private val connected = LanState(Screen.SHARES, Connection.VERIFIED, shares = listOf(share), lastSyncUtc = 123)

    private val main get() = shadowOf(Looper.getMainLooper())

    // Drain posted callbacks without advancing the debounce or checkpoint timers.
    private fun await(condition: () -> Boolean) {
        repeat(1000) {
            main.idle()
            if (condition()) return
            Thread.sleep(10)
        }
        fail("Timed out waiting for the LAN operation")
    }

    private class Fixture : Closeable {
        val app = RuntimeEnvironment.getApplication()
        val host = DeviceIdentity.generate()
        private val db = Room.inMemoryDatabaseBuilder(app, PaneDatabase::class.java).allowMainThreadQueries().build()
        val repo = PaneRepository(db, testProtector())
        val saved = Computer("saved", "Desktop", false)
        val server = MockWebServer()
        val sockets = ConcurrentHashMap<Int, Socket>()
        private val store = ViewModelStore()
        lateinit var vm: LanViewModel
        var watching = false

        init {
            repo.paired(saved.id, saved.name, host.pin, "192.168.1.2:44772", ByteArray(32) { 7 })
            server.serverSocketFactory = object : ServerSocketFactory() {
                override fun createServerSocket() = object : ServerSocket() {
                    override fun accept(): Socket = super.accept().also { sockets[it.port] = it }
                }
                override fun createServerSocket(port: Int) = ServerSocket(port)
                override fun createServerSocket(port: Int, backlog: Int) = ServerSocket(port, backlog)
                override fun createServerSocket(port: Int, backlog: Int, address: InetAddress) =
                    ServerSocket(port, backlog, address)
            }
            server.useHttps(serverTls(host, repo.identity))
            server.requireClientAuth()
            server.start(InetAddress.getByName("127.0.0.1"), 0)
        }

        fun launch(open: () -> PaneRepository = { repo }) {
            val factory = viewModelFactory {
                initializer {
                    LanViewModel(app, openRepository = open) { _, _ ->
                        watching = true
                        object : MonitoredPath {
                            override val guard = loopbackGuard(server.port)
                            override fun close() {
                                watching = false
                                guard.close()
                            }
                        }
                    }
                }
            }
            vm = ViewModelProvider.create(store, factory)[LanViewModel::class]
        }

        fun connection(request: RecordedRequest): Socket {
            val port = checkNotNull(request.headers["Pane-Client-Endpoint"]).substringAfterLast(':').toInt()
            return sockets.getValue(port)
        }

        override fun close() {
            store.clear()
            server.close()
            db.close()
        }
    }

    @Test fun api37FirstPromptCannotCancelSavedComputersOrSubsequentPairing() = Fixture().use {
        with(it) {
            val release = CountDownLatch(1)
            val sdk = Build.VERSION.SDK_INT
            shadowOf(app).denyPermissions(LAN_PERMISSION)
            try {
                // The staged framework is API 35. Exercise the actual 37 permission adapter at startup.
                ReflectionHelpers.setStaticField(Build.VERSION::class.java, "SDK_INT", 37)
                launch { check(release.await(10, TimeUnit.SECONDS)); repo }
                main.idle()
                assertEquals(LanPermission.PROMPT_REQUIRED, vm.grant)
                assertEquals(Connection.PERMISSION, vm.state.connection)
            } finally {
                ReflectionHelpers.setStaticField(Build.VERSION::class.java, "SDK_INT", sdk)
                release.countDown()
            }
            await { vm.state.computers.isNotEmpty() }
            assertEquals(listOf(saved), vm.state.computers)
            val hint = DiscoveryHint.parse(PANE_NSD, InetAddress.getByName("192.168.1.2"), 44771,
                mapOf("v" to "1", "id" to "pc", "pair" to "44772", "mtls" to "44771",
                    "fp" to host.pin.take(16)).mapValues { pair -> pair.value.toByteArray() })
            vm.permission.picked(hint, 42L)
            main.idle()
            assertEquals(LanPermission.SYSTEM_PICKER_GRANTED, vm.grant)
            assertEquals(listOf(saved), vm.state.computers)
            shadowOf(app).grantPermissions(LAN_PERMISSION)
            vm.permission.refresh()
            main.idle()
            assertEquals(LanPermission.GRANTED, vm.grant)
            assertEquals(listOf(saved), vm.state.computers)

            val qr = invite(host)
            server.confirmPairing(host, repo.identity, qr)
            vm.pairingScreen()
            vm.pair(Wire.canonical(qr).decodeToString(), hint.pairing.authority(), "Laptop")
            main.idleFor(Duration.ofMillis(400))
            await { !vm.state.busy }
            assertEquals(vm.state.message?.resolve(app), Screen.COMPUTERS, vm.state.screen)
            assertEquals(setOf(saved, Computer("pc", "Laptop", false)), vm.state.computers.toSet())
            assertEquals(2, server.requestCount)
        }
    }

    private fun playing(check: Fixture.() -> Unit) {
        val service = Robolectric.buildService(PanePlaybackService::class.java).create()
        try {
            Fixture().use { fixture ->
                with(fixture) {
                    shadowOf(app).setComponentNameAndServiceForBindService(
                        ComponentName(app, PanePlaybackService::class.java),
                        service.get().onBind(Intent(PanePlaybackService.LOCAL)))
                    server.serveMovie()
                    launch()
                    // Connect before startup completes. The saved hint is only available after Room loads.
                    vm.connect(saved, "")
                    await { watching || !vm.state.busy }
                    main.idleFor(Duration.ofMillis(400))
                    await { !vm.state.busy }
                    assertEquals(vm.state.message?.resolve(app), Screen.SHARES, vm.state.screen)
                    vm.open(vm.state.shares.single())
                    await { !vm.state.busy }
                    assertEquals("256", vm.state.nextCursor)
                    vm.choose(vm.state.entries.single())
                    await { vm.state.screen == Screen.PLAYER || vm.state.message != null }
                    assertEquals(vm.state.message?.resolve(app), Screen.PLAYER, vm.state.screen)
                    assertNotNull(vm.playback?.player?.clock)
                    check()
                }
            }
        } finally { service.destroy() }
    }

    private fun Fixture.assertDisconnected(reason: Connection, message: String) {
        // Let the real PlaybackController open its first range connection.
        main.idleFor(Duration.ofMillis(150))
        await { vm.state.screen != Screen.PLAYER }
        assertEquals(Screen.SHARES, vm.state.screen)
        assertEquals(reason, vm.state.connection)
        assertFalse(vm.state.available)
        assertFalse(watching)
        assertNull(vm.playback?.player?.clock)
        assertNull(vm.state.share)
        assertNull(vm.state.nextCursor)
        assertNull(vm.state.diagnostics)
        assertTrue(vm.state.shares.isEmpty() && vm.state.entries.isEmpty())
        assertTrue(vm.state.message?.resolve(app).orEmpty().startsWith(message))
        assertEquals(listOf(saved), vm.state.computers)
        assertNotNull(vm.state.lastSyncUtc)
        assertNull(shadowOf(app).nextStartedActivity)
    }

    @Test fun playbackIoFailureDisconnectsBrowserAndDiscardsFolder() = playing {
        server.close()
        assertDisconnected(Connection.OFFLINE, "Connection interrupted")
    }

    @Test fun playbackHostKeyChangeDiscardsVerifiedFolderWithoutClaimingRevocation() = playing {
        val browser = connection(checkNotNull(server.takeRequest(3, TimeUnit.SECONDS)))
        assertFalse(browser.isClosed)
        server.useHttps(serverTls(DeviceIdentity.generate(), repo.identity))
        assertDisconnected(Connection.UNVERIFIED, "Host key changed")
        await { browser.isClosed }
    }

    @Test fun voluntaryCloseReturnsToLivePaginatedFolder() = playing {
        val before = vm.state
        vm.back()
        assertEquals(before.copy(screen = Screen.FOLDER), vm.state)
        assertTrue(watching)
        assertNull(vm.playback?.player?.clock)
        vm.open(checkNotNull(vm.state.share), vm.state.path, vm.state.nextCursor)
        await { !vm.state.busy }
        assertTrue(vm.state.available)
        assertNull(vm.state.nextCursor)
        assertEquals(before.entries, vm.state.entries)
    }

    @Test fun movieProbeDoesNotPinTheBrowserConnectionAfterPlayerCloses() = playing {
        val requests = List(server.requestCount) { checkNotNull(server.takeRequest(3, TimeUnit.SECONDS)) }
        vm.back()
        fun socket(path: String) = connection(requests.single { it.target.substringBefore('?') == path })
        val browser = socket("/v1/files/browse")
        val probe = socket("/v1/media/probe")
        assertSame(browser, socket("/v1/playback/progress"))
        assertSame(probe, socket("/v1/files/stat"))
        assertNotSame(browser, probe)
        await { probe.isClosed }
        assertFalse(browser.isClosed)
        assertEquals(Screen.FOLDER, vm.state.screen)
    }

    @Test fun offlineScannerReadsARealQrLumaPlaneAndIgnoresBlankFrames() {
        val invite = invite(DeviceIdentity.generate())
        val text = "pane://pair?invite=" + Wire.canonical(invite).base64Url()
        val image = QRCodeWriter().encode(text, BarcodeFormat.QR_CODE, 600, 600)
        val buffer = ByteArray(image.width * image.height) {
            if (image[it % image.width, it / image.width]) 0 else (-1).toByte()
        }
        assertEquals(invite, parseInvite(checkNotNull(decodeQr(buffer, image.width, image.height))))
        assertNull(decodeQr(ByteArray(buffer.size), image.width, image.height))
    }

    @Test fun qrAndManualInviteLeadToSixDigitSasThenExplicitConfirmation() {
        val invite = invite(DeviceIdentity.generate())
        val bytes = Wire.canonical(invite)
        assertEquals(invite, parseInvite(bytes.decodeToString()))
        assertEquals(invite, parseInvite("pane://pair?invite=" + bytes.base64Url()))
        val pairing = LanState(screen = Screen.PAIR)
        assertThrows(IllegalStateException::class.java) { pairing.paired() }
        assertThrows(IllegalArgumentException::class.java) { pairing.challenge("123") }
        val pending = pairing.challenge("012345")
        assertTrue(pending.busy)
        assertEquals("012345", pending.sas)
        assertNull(pending.paired().sas)
        assertEquals(Screen.COMPUTERS, pending.paired().screen)
    }

    @Test fun malformedExpiredAndDuplicateInviteFieldsAreRejected() {
        val invite = invite(DeviceIdentity.generate())
        val text = Wire.canonical(invite).decodeToString()
        val payload = text.toByteArray().base64Url()
        for (value in listOf("pane://pair?invite=$payload=", "pane://pair?invite=$payload&extra=1",
            "https://example.invalid/pair?invite=$payload", text.replace("true", "false"),
            text.replace("{", """{"kind":"invite","""), text.replace("inviteToken", "token"))) {
            assertThrows(IllegalArgumentException::class.java) { parseInvite(value) }
        }
        assertThrows(ExpiredInvite::class.java) { parseInvite(text, Instant.now().plusSeconds(400)) }
    }

    @Test fun pinChangeAndRevocationClearSasAndAllReadCapabilities() {
        val pending = LanState(Screen.PAIR).challenge("543210")
        val failed = pending.disconnected(Connection.UNVERIFIED, UiMessage(R.string.host_key_changed))
        assertNull(failed.sas)
        assertFalse(failed.busy)
        val folder = connected.page(share, "folder", Page(listOf(entry), "cursor"), null)
        val revoked = folder.disconnected(Connection.REVOKED, null)
        assertEquals(Screen.COMPUTERS, revoked.screen)
        assertTrue(revoked.entries.isEmpty() && revoked.shares.isEmpty())
        assertNull(revoked.nextCursor)
        assertNull(revoked.share)
        assertThrows(IllegalArgumentException::class.java) { revoked.page(share, "", Page(emptyList(), null), null) }
    }

    @Test fun cursorBoundToItsFolderRefreshReplacesAndDenialIsNotAnEmptyPage() {
        val first = connected.page(share, "", Page(listOf(entry), "next"), null)
        val second = first.page(share, "", Page(listOf(entry.copy(name = "more")), null), "next")
        assertEquals(listOf("movie.mp4", "more"), second.entries.map { it.name })
        assertNull(second.nextCursor)
        assertThrows(IllegalArgumentException::class.java) { first.page(share, "other", Page(emptyList(), null), "next") }
        assertTrue(second.page(share, "", Page(emptyList(), null), null).empty)
        assertTrue(connected.copy(shares = emptyList()).empty)
        assertFalse(first.denied().empty)
        assertNull(first.denied().nextCursor)
        assertTrue(first.denied().entries.isEmpty())
    }

    @Test fun everyUnsafePathStopsPlaybackInAppAndRetainsOnlySyncTime() {
        val app = shadowOf(RuntimeEnvironment.getApplication())
        val playing = connected.page(share, "folder", Page(listOf(entry), "cursor"), null).copy(screen = Screen.PLAYER)
        for (path in DirectPathState.entries.filterNot { it == DirectPathState.VERIFIED_LAN }) {
            val paused = playing.disconnected(Connection.from(path), UiMessage(path.diagnosticRes))
            assertFalse(paused.available)
            assertEquals(Screen.SHARES, paused.screen)
            assertTrue(paused.entries.isEmpty())
            assertEquals(123L, paused.lastSyncUtc)
            assertFalse(paused.toString().contains(entry.fileId))
            assertNull(app.nextStartedActivity)
        }
    }
}
