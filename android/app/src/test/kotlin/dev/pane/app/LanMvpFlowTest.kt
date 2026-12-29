package dev.pane.app

import android.graphics.Bitmap
import androidx.activity.ComponentActivity
import androidx.activity.compose.setContent
import androidx.compose.foundation.pager.VerticalPager
import androidx.compose.runtime.snapshots.Snapshot
import androidx.compose.ui.graphics.asImageBitmap
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.CoroutineStart
import kotlinx.coroutines.cancelAndJoin
import kotlinx.coroutines.joinAll
import kotlinx.coroutines.launch
import kotlinx.coroutines.runBlocking
import mockwebserver3.Dispatcher
import mockwebserver3.MockResponse
import android.content.ComponentName
import android.content.ContentProvider
import android.content.ContentValues
import android.content.Intent
import android.database.MatrixCursor
import android.net.Uri
import android.provider.OpenableColumns
import android.os.Build
import android.os.Looper
import androidx.lifecycle.viewModelScope
import androidx.lifecycle.ViewModelProvider
import androidx.lifecycle.ViewModelStore
import androidx.lifecycle.viewmodel.initializer
import androidx.lifecycle.viewmodel.viewModelFactory
import androidx.room.Room
import dev.pane.app.api.*
import dev.pane.app.auth.AuthGate
import dev.pane.app.auth.OperationType
import dev.pane.app.auth.Policy
import dev.pane.app.auth.Prompt
import dev.pane.app.data.PaneDatabase
import dev.pane.app.data.PaneRepository
import dev.pane.app.data.PlaybackProgressEntity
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
import org.robolectric.shadows.ShadowContentResolver
import org.robolectric.annotation.Config
import org.robolectric.annotation.ConscryptMode
import org.robolectric.annotation.Implementation
import org.robolectric.annotation.Implements
import org.robolectric.util.ReflectionHelpers
import java.io.ByteArrayOutputStream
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
        val repo = PaneRepository(db, testProtector(), app.getSharedPreferences("pairing", 0))
        val saved = Computer("saved", "Desktop", false)
        val server = MockWebServer()
        val sockets = ConcurrentHashMap<Int, Socket>()
        private val store = ViewModelStore()
        lateinit var vm: LanViewModel
        var watching = false
        var attempted: Endpoint? = null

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
            store.clear()
            val factory = viewModelFactory {
                initializer {
                    LanViewModel(app, openRepository = open) { endpoint, _ ->
                        attempted = endpoint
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

    private fun permissions(id: String, stat: Boolean = false, preview: Boolean = false, download: Boolean = false,
                            organize: Boolean = false, recycle: Boolean = false) =
        """{"kind":"permissions","shareId":"$id","overlapPolicy":"strictest_wins","browse":true,"search":false,"stat":$stat,"preview":$preview,"upload":false,"download":$download,"organize":$organize,"recycle":$recycle}"""

    private fun Fixture.connectHost() {
        launch()
        vm.connect(saved, "")
        await { watching }
        main.idleFor(Duration.ofMillis(400))
        await { !vm.state.busy }
        assertEquals(Screen.SHARES, vm.state.screen)
    }

    @Test fun finishingDownloadsNeverRetiresTheListingAndRenameCanRenewAnExpiredSource() {
        for (stat in listOf(true, false)) Fixture().use { fixture ->
            with(fixture) {
                val data = byteArrayOf(1, 2, 3, 4)
                val version = fileVersion(data.size.toLong())
                val digest = data.sha256().hex()
                val retired = mutableSetOf<String>()
                val sources = mutableListOf<String>()
                val resolutions = mutableListOf<String>()
                var name = "film.mp4"
                server.serveMovie(version)
                val normal = server.dispatcher
                server.dispatcher = object : Dispatcher() {
                    override fun dispatch(request: RecordedRequest): MockResponse {
                        if (request.target == "/v1/shares") return MockResponse.Builder().body(
                            "[${permissions("videos", stat = stat, download = true, organize = true)}]").build()
                        if (!request.target.startsWith("/v1/files/")) return normal.dispatch(request)
                        val envelope = Wire.parse(request.body!!.toByteArray()).asJsonObject
                        val fields = envelope.getAsJsonObject("payload")
                        val response = MockResponse.Builder()
                        val kind = fields.string("kind")
                        fun expired(): String {
                            response.code(403)
                            envelope.addProperty("lane", "control")
                            return """{"kind":"file_error","code":"file_id_expired"}"""
                        }
                        val body = when (kind) {
                            "browse", "stat" -> {
                                resolutions.add(kind)
                                val file = """{"kind":"entry","fileId":"id${resolutions.size}","expiresAt":"2030-01-01T00:00:00Z","fileVersion":${version.canonical},"name":"$name","isDirectory":false}"""
                                if (kind == "stat") file else """{"kind":"page","entries":[$file]}"""
                            }
                            "organize" -> {
                                val source = fields.getAsJsonObject("source").string("fileId")
                                sources.add(source)
                                if (source in retired || (!stat && source == "id1")) expired() else {
                                    name = fields.getAsJsonObject("destination").string("relativePath")
                                    """{"kind":"record","binding":${fields["binding"]},"state":"succeeded"}"""
                                }
                            }
                            else -> {
                                val id = fields.string("fileId")
                                if (id in retired) expired() else if (kind == "download") {
                                    """{"kind":"download_chunk","fileId":"$id","fileVersion":${version.canonical},"offset":"0","dataBase64Url":"${data.base64Url()}","sha256":"$digest"}"""
                                } else {
                                    retired.add(id)
                                    """{"kind":"download_complete","fileId":"$id","fileVersion":${version.canonical},"wholeFileSha256":"$digest"}"""
                                }
                            }
                        }
                        envelope.add("payload", Wire.parse(body.toByteArray()))
                        return response.body(envelope.toString()).build()
                    }
                }
                connectHost()
                vm.open(vm.state.shares.single())
                await { !vm.state.busy }
                val listing = vm.state.entries
                val scroll = vm.state.scroll
                scroll[ViewMode.LIST] = ScrollPosition(12, 43)
                val sdk = Build.VERSION.SDK_INT
                try {
                    ReflectionHelpers.setStaticField(Build.VERSION::class.java, "SDK_INT", 28)
                    repeat(2) {
                        vm.actions(listing.single())
                        vm.download(checkNotNull(vm.state.selection))
                        await { !vm.state.busy }
                        assertEquals(UiMessage(R.string.downloaded_private), vm.state.message)
                        assertSame(listing, vm.state.entries)
                        assertSame(scroll, vm.state.scroll)
                    }
                } finally {
                    ReflectionHelpers.setStaticField(Build.VERSION::class.java, "SDK_INT", sdk)
                }
                assertEquals(setOf("id2", "id3"), retired)
                vm.actions(listing.single())
                vm.organize(Organize.RENAME, "new.mp4")
                await { !vm.state.busy }
                assertEquals(UiMessage(R.string.operation_complete), vm.state.message)
                assertEquals(if (stat) listOf("id1") else listOf("id1", "id4"), sources)
                assertEquals(if (stat) listOf("browse", "stat", "stat", "browse") else List(5) { "browse" }, resolutions)
                assertEquals("new.mp4", vm.state.entries.single().name)
                assertSame(scroll, vm.state.scroll)
                assertEquals(ScrollPosition(12, 43), scroll[ViewMode.LIST])
            }
        }
    }

    @Test fun restoreRequiresRecycleOnTheMatchingShareAndPermissionLossPreservesTheList() = Fixture().use {
        with(it) {
            server.serveMovie()
            val normal = server.dispatcher
            fun tag(id: String) = """{"id":"tag-$id","shareId":"$id","relativePath":"film.mp4","name":"film.mp4","isDirectory":false,"fileVersion":${fileVersion().canonical},"taggedByDevice":"${repo.identity.id}","taggedAt":"2026-12-28T01:02:03Z"}"""
            server.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse = when (request.target) {
                    "/v1/shares" -> MockResponse.Builder().body(
                        "[${permissions("read")},${permissions("full", recycle = true)}]").build()
                    "/v1/trash/list" -> MockResponse.Builder().body("[${tag("read")},${tag("full")}]").build()
                    "/v1/trash/restore" -> MockResponse.Builder().code(403)
                        .body("""{"kind":"file_error","code":"access_denied"}""").build()
                    else -> normal.dispatch(request)
                }
            }
            connectHost()
            vm.selectTab(HostTab.TRASH)
            await { !vm.state.busy }
            val items = vm.state.trash
            val before = server.requestCount
            assertFalse(vm.state.canRestore(items.first()))
            vm.restoreTrash(items.first())
            await { !vm.state.busy }
            assertEquals(before, server.requestCount)
            assertTrue(vm.state.canRestore(items.last()))
            vm.restoreTrash(items.last())
            await { !vm.state.busy }
            assertEquals(before + 1, server.requestCount)
            assertEquals(UiMessage(R.string.share_denied), vm.state.message)
            assertTrue(vm.state.available)
            assertSame(items, vm.state.trash)
        }
    }

    @Test fun mediaFavoritesWithoutPreviewOrStatOpenTheParentAndOfferAllowedActions() = Fixture().use {
        with(it) {
            val path = "series/film.mp4"
            for (id in listOf("nostat", "nopreview")) repo.toggleFavorite(saved.id, id, path, "film.mp4")
            server.serveMovie()
            val normal = server.dispatcher
            server.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    if (request.target == "/v1/shares") return MockResponse.Builder().body(
                        "[${permissions("nostat", preview = true, download = true)},${permissions("nopreview", stat = true, download = true)}]"
                    ).build()
                    return normal.dispatch(request)
                }
            }
            connectHost()
            for (id in listOf("nostat", "nopreview")) {
                vm.selectTab(HostTab.FAVORITES)
                await { !vm.state.busy }
                vm.openFavorite(vm.state.favorites.single { favorite -> favorite.shareId == id })
                await { !vm.state.busy }
                assertEquals(Screen.FOLDER, vm.state.screen)
                assertEquals(SharePath(id, "series"), vm.state.directory)
                assertEquals(SharePath(id, path), vm.state.selection?.path)
                assertTrue(vm.state.share!!.download)
                assertNull(vm.state.message)
                vm.dismissSelection()
                vm.showShares()
            }
        }
    }

    @Test fun selectedDocumentsWaitForUnlockAndUploadInOrderWithoutResettingScroll() = uploadBatch()

    @Test fun collapsedBatchCompletesInBackgroundAndOnlyRetriesFailedItems() = uploadBatch(interrupt = "fail")

    @Test fun explicitCancellationStopsTheQueue() = uploadBatch(interrupt = "cancel")

    @Test fun disconnectStopsTheQueue() = uploadBatch(interrupt = "disconnect")

    @Test fun collapsedUploadProgressDoesNotDiscardPendingTrashConfirmation() = uploadBatch(interrupt = "auth")

    private fun uploadBatch(interrupt: String? = null) = Fixture().use {
        with(it) {
            val provider = object : ContentProvider() {
                override fun onCreate() = true
                override fun getType(uri: Uri) = "application/octet-stream"
                override fun insert(uri: Uri, values: ContentValues?) = error("Read only")
                override fun update(uri: Uri, values: ContentValues?, selection: String?, args: Array<out String>?) = 0
                override fun delete(uri: Uri, selection: String?, args: Array<out String>?) = 0
                override fun query(uri: Uri, projection: Array<out String>?, selection: String?,
                                   args: Array<out String>?, order: String?) =
                    MatrixCursor(arrayOf(OpenableColumns.DISPLAY_NAME)).apply { addRow(arrayOf(uri.lastPathSegment)) }
            }
            ShadowContentResolver.registerProviderInternal("documents", provider)
            val documents = listOf("first.bin", "second.bin").map { name ->
                Uri.parse("content://documents/$name").also {
                    shadowOf(app.contentResolver).registerInputStreamSupplier(it) { name.byteInputStream() }
                }
            }
            server.serveMovie()
            val normal = server.dispatcher
            val destinations = mutableListOf<String>()
            val started = CountDownLatch(1)
            val release = CountDownLatch(1)
            val finishSecond = CountDownLatch(1)
            server.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    if (request.target == "/v1/shares") return MockResponse.Builder().body(
                        """[{"kind":"permissions","shareId":"videos","overlapPolicy":"strictest_wins","browse":true,"search":false,"stat":true,"preview":false,"upload":true,"download":false,"organize":false,"recycle":${interrupt == "auth"}}]"""
                    ).build()
                    if (request.target == "/v1/trash/tag") return MockResponse.Builder().body(
                        """{"id":"tag","shareId":"videos","relativePath":"film.mp4","name":"film.mp4","isDirectory":false,"fileVersion":${fileVersion().canonical},"taggedByDevice":"${repo.identity.id}","taggedAt":"2026-12-28T01:02:03Z"}"""
                    ).build()
                    if (!request.target.startsWith("/v1/files/upload/")) return normal.dispatch(request)
                    val envelope = Wire.parse(request.body!!.toByteArray()).asJsonObject
                    val payload = envelope.getAsJsonObject("payload")
                    val result = when (payload.string("kind")) {
                        "upload" -> {
                            destinations.add(payload.getAsJsonObject("destination").string("relativePath"))
                            if (interrupt != null && destinations.size == 1) {
                                started.countDown()
                                release.await(12, TimeUnit.SECONDS)
                            }
                            if (interrupt == "fail" && destinations.size == 2)
                                return MockResponse.Builder().code(500).body("{}").build()
                            if (interrupt == "auth" && destinations.size == 2) finishSecond.await(12, TimeUnit.SECONDS)
                            """{"kind":"upload_ready","uploadId":"u${destinations.size}","verifiedBytes":"0"}"""
                        }
                        "upload_chunk" -> {
                            val count = payload.string("dataBase64Url").decodeUrl().size
                            """{"kind":"upload_ready","uploadId":"u${destinations.size}","verifiedBytes":"$count"}"""
                        }
                        else -> """{"kind":"record","binding":${payload["binding"]},"state":"succeeded"}"""
                    }
                    envelope.add("payload", Wire.parse(result.toByteArray()))
                    return MockResponse.Builder().body(envelope.toString()).build()
                }
            }
            launch()
            vm.connect(saved, "")
            await { watching }
            main.idleFor(Duration.ofMillis(400))
            await { !vm.state.busy }
            vm.open(vm.state.shares.single())
            await { !vm.state.busy }
            val scroll = vm.state.scroll
            scroll[ViewMode.GRID] = ScrollPosition(22, 31)
            val before = server.requestCount
            assertTrue(vm.prepareUpload())
            vm.background()
            vm.documentsPicked(documents)
            main.idle()
            assertEquals(before, server.requestCount)
            vm.foreground()
            if (interrupt != null) {
                try {
                    await { started.count == 0L }
                    vm.back()
                    assertTrue(vm.state.collapsed)
                    assertFalse(vm.state.busy)
                    if (interrupt == "auth") {
                        var answer: ((Boolean) -> Unit)? = null
                        val gate = AuthGate(Prompt { target, _, done ->
                            if (target == null) done(true) else answer = done
                        }, { 10L })
                        gate.unlock { assertTrue(it) }
                        vm.actions(vm.state.entries.single())
                        vm.tagTrash(checkNotNull(vm.state.selection), gate)
                        assertNotNull(answer)
                        assertEquals(1, vm.state.transfer?.index)
                        release.countDown()
                        await { vm.state.transfer?.index == 2 }
                        checkNotNull(answer)(true)
                        await { !vm.state.busy }
                        assertEquals(UiMessage(R.string.trashed), vm.state.message)
                        assertTrue(vm.state.entries.isEmpty())
                        finishSecond.countDown()
                        await { vm.state.transfer == null && !vm.state.busy }
                        return@use
                    }
                    vm.background()
                    assertNotNull(vm.state.transfer)
                    if (interrupt == "cancel") vm.cancelTransfer()
                    if (interrupt == "disconnect") vm.pairingScreen()
                } finally {
                    release.countDown()
                    finishSecond.countDown()
                }
                if (interrupt != "fail") {
                    assertNull(vm.state.transfer)
                    assertEquals(listOf("first.bin"), destinations)
                    return@use
                }
                await { vm.retry != null }
                assertNull(vm.state.transfer)
                assertEquals(1, vm.retry?.completed)
                assertEquals(1, vm.retry?.failed)
                assertEquals(listOf(1), vm.retry?.remaining)
                vm.foreground()
                vm.retryFailed()
            }
            await { !vm.state.busy }
            assertEquals(vm.state.message?.resolve(app), UiMessage(R.string.uploaded), vm.state.message)
            assertEquals(if (interrupt == "fail") listOf("first.bin", "second.bin", "second.bin")
                else listOf("first.bin", "second.bin"), destinations)
            assertNull(vm.retry)
            assertSame(scroll, vm.state.scroll)
            assertNull(vm.state.transfer)
        }
    }

    @Test fun galleryRefreshesShiftedPrefixAndDownloadsSwipedPhotoWithFreshStat() = Fixture().use { fixture ->
        with(fixture) {
            val bytes = byteArrayOf(1, 2, 3, 4)
            val version = fileVersion(bytes.size.toLong()).canonical
            val hash = bytes.sha256().hex()
            server.serveMovie()
            val normal = server.dispatcher
            val seen = java.util.concurrent.CopyOnWriteArrayList<String>()
            val identity = repo.identity.id
            fun photo(name: String, grant: String) =
                """{"kind":"entry","fileId":"$grant","name":"$name.jpg","isDirectory":false,"fileVersion":$version,"expiresAt":"2030-01-01T00:00:00Z"}"""
            server.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    val result = MockResponse.Builder()
                    if (request.target == "/v1/shares") return result.body(
                        "[${permissions("videos", stat = true, preview = true, download = true, recycle = true)}]").build()
                    if (request.target == "/v1/trash/tag") {
                        seen.add("trash")
                        return result.body("""{"id":"tag","shareId":"videos","relativePath":"a.jpg","name":"a.jpg","isDirectory":false,"fileVersion":$version,"taggedByDevice":"$identity","taggedAt":"2026-12-28T01:02:03Z"}""").build()
                    }
                    if (!request.target.startsWith("/v1/files/")) return normal.dispatch(request)
                    val envelope = Wire.parse(request.body!!.toByteArray()).asJsonObject
                    val fields = envelope.getAsJsonObject("payload")
                    val body = when (fields.string("kind")) {
                        "browse" -> if ("trash" in seen) {
                            """{"kind":"page","entries":[${photo("b", "fresh")},${photo("c", "next")}],"nextCursor":"updated"}"""
                        } else """{"kind":"page","entries":[${photo("a", "a")},${photo("b", "b")}],"nextCursor":"stale"}"""
                        "stat" -> {
                            seen.add(fields.getAsJsonObject("target").string("relativePath"))
                            photo("c", "download")
                        }
                        "download" -> {
                            seen.add(fields.string("fileId"))
                            """{"kind":"download_chunk","fileId":"download","fileVersion":$version,"offset":"0","dataBase64Url":"${bytes.base64Url()}","sha256":"$hash"}"""
                        }
                        else -> """{"kind":"download_complete","fileId":"download","fileVersion":$version,"wholeFileSha256":"$hash"}"""
                    }
                    envelope.add("payload", Wire.parse(body.toByteArray()))
                    return result.body(envelope.toString()).build()
                }
            }
            connectHost()
            vm.open(vm.state.shares.single())
            await { !vm.state.busy }
            val tapped = vm.state.entries.last()
            val gate = AuthGate(Prompt { _, _, done -> done(true) }, { 10L })
            gate.unlock { assertTrue(it) }
            vm.actions(vm.state.entries.first())
            vm.tagTrash(checkNotNull(vm.state.selection), gate)
            await { !vm.state.busy }
            assertTrue(vm.state.cursorStale)
            vm.choose(tapped)
            await { !vm.state.busy }
            assertEquals(Screen.IMAGE, vm.state.screen)
            assertEquals("fresh", vm.state.image?.fileId)
            assertEquals("updated", vm.state.nextCursor)
            assertEquals(listOf("b.jpg", "c.jpg"), vm.state.entries.map { it.name })
            val swiped = checkNotNull(vm.state.photoSelection(vm.state.entries.last()))
            val sdk = Build.VERSION.SDK_INT
            try {
                ReflectionHelpers.setStaticField(Build.VERSION::class.java, "SDK_INT", 28)
                vm.savePhoto(swiped)
                await { !vm.state.busy }
                assertEquals(UiMessage(R.string.downloaded_private), vm.state.message)
                assertEquals(listOf("trash", "c.jpg", "download"), seen)
                assertEquals(Screen.IMAGE, vm.state.screen)
            } finally {
                ReflectionHelpers.setStaticField(Build.VERSION::class.java, "SDK_INT", sdk)
            }
        }
    }

    @Test fun softTrashRequiresStrongApprovalPreservesBothScrollAnchorsAndRestores() = Fixture().use {
        with(it) {
            server.serveMovie()
            val normal = server.dispatcher
            val permissions = """[{"kind":"permissions","shareId":"videos","overlapPolicy":"strictest_wins","browse":true,"search":true,"stat":true,"preview":true,"upload":true,"download":true,"organize":true,"recycle":true}]"""
            val tagged = """{"id":"trash-1","shareId":"videos","relativePath":"film.mp4","name":"film.mp4","isDirectory":false,"fileVersion":${fileVersion().canonical},"taggedByDevice":"${repo.identity.id}","taggedAt":"2026-12-28T01:02:03Z"}"""
            server.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse = when (request.target) {
                    "/v1/shares" -> MockResponse.Builder().body(permissions).build()
                    "/v1/trash/tag" -> MockResponse.Builder().body(tagged).build()
                    "/v1/trash/list" -> MockResponse.Builder().body("[$tagged]").build()
                    "/v1/trash/restore" -> MockResponse.Builder().code(204).build()
                    else -> normal.dispatch(request)
                }
            }
            launch()
            vm.connect(saved, "")
            await { watching }
            main.idleFor(Duration.ofMillis(400))
            await { !vm.state.busy }
            val share = vm.state.shares.single()
            assertEquals(Share("videos", true, true, true, true, true, true, true, true), share)
            vm.open(share)
            await { !vm.state.busy }
            val scroll = vm.state.scroll
            scroll[ViewMode.LIST] = ScrollPosition(13, 28)
            scroll[ViewMode.GRID] = ScrollPosition(8, 35)
            vm.refreshVisible()
            await { !vm.state.busy }
            assertSame(scroll, vm.state.scroll)
            val file = vm.state.entries.single()
            vm.actions(file)
            vm.toggleFavorite(checkNotNull(vm.state.selection))
            await { !vm.state.busy }
            assertTrue(repo.isFavorite(saved.id, "videos", file.name))
            val before = server.requestCount
            var answer: ((Boolean) -> Unit)? = null
            val gate = AuthGate(Prompt { target, policy, done ->
                if (target == null) done(true) else {
                    assertEquals(Policy.STRONG, policy)
                    assertEquals(OperationType.DELETE_FILE, target.operationType)
                    assertTrue(target.targetId.contains(file.name))
                    answer = done
                }
            }, { 10L }, openPolicy = Policy.STRONG_OR_CREDENTIAL)
            gate.unlock { assertTrue(it) }
            vm.actions(file)
            vm.tagTrash(checkNotNull(vm.state.selection), gate)
            vm.dismissSelection()
            checkNotNull(answer)(true)
            assertFalse(vm.state.busy)
            assertEquals(before, server.requestCount)
            for (confirm in listOf(false, true)) {
                vm.actions(file)
                vm.tagTrash(checkNotNull(vm.state.selection), gate)
                assertEquals(before, server.requestCount)
                checkNotNull(answer)(confirm)
                answer = null
                await { !vm.state.busy }
                if (!confirm) {
                    assertEquals(listOf(file), vm.state.entries)
                    assertEquals(UiMessage(R.string.trash_auth_failed), vm.state.message)
                }
            }
            assertEquals(before + 1, server.requestCount)
            assertEquals(UiMessage(R.string.trashed), vm.state.message)
            assertTrue(vm.state.cursorStale)
            assertTrue(vm.state.entries.isEmpty())
            assertEquals(ScrollPosition(13, 28), vm.state.scroll[ViewMode.LIST])
            assertEquals(ScrollPosition(8, 35), vm.state.scroll[ViewMode.GRID])
            vm.back()
            vm.open(share)
            assertSame(scroll, vm.state.scroll)
            assertTrue(vm.state.entries.isEmpty())
            vm.back()
            vm.selectTab(HostTab.TRASH)
            await { !vm.state.busy }
            val item = vm.state.trash.single()
            assertEquals(Instant.parse("2026-12-28T01:02:03Z"), item.taggedAt)
            assertEquals(file.version, item.version)
            vm.restoreTrash(item)
            await { !vm.state.busy }
            assertTrue(vm.state.trash.isEmpty())
            assertEquals(UiMessage(R.string.restored), vm.state.message)
            val requests = List(server.requestCount) { checkNotNull(server.takeRequest(3, TimeUnit.SECONDS)) }.drop(before)
            assertEquals(listOf("/v1/trash/tag", "/v1/trash/list", "/v1/trash/restore"), requests.map { it.target })
            assertEquals(listOf("POST", "GET", "POST"), requests.map { it.method })
            val tag = Wire.parse(requests.first().body!!.toByteArray()).asJsonObject
            tag.exactly("shareId", "relativePath", "fileVersion")
            assertEquals("videos", tag.string("shareId"))
            assertEquals("film.mp4", tag.string("relativePath"))
            assertEquals(file.version.json(), tag["fileVersion"])
            assertEquals("""{"id":"trash-1"}""", requests.last().body!!.toByteArray().decodeToString())
            vm.selectTab(HostTab.SHARES)
            vm.open(share)
            await { !vm.state.busy }
            assertSame(scroll, vm.state.scroll)
            assertFalse(vm.state.cursorStale)
            assertEquals(file, vm.state.entries.single())
            vm.back()
            vm.selectTab(HostTab.FAVORITES)
            await { !vm.state.busy }
            vm.unfavorite(vm.state.favorites.single())
            await { !vm.state.busy }
            assertTrue(vm.state.favorites.isEmpty())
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

    @Test fun interruptedPairingReturnsOnStartupUntilDismissedWithoutAnotherResponse() = Fixture().use { f ->
        val qr = invite(f.host)
        val expected = f.server.confirmPairing(f.host, f.repo.identity, qr)
        val regular = f.server.dispatcher
        f.server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse {
                val response = regular.dispatch(request)
                if (request.target != "/pair/response") return response
                return MockResponse.Builder().onResponseStart(mockwebserver3.SocketEffect.CloseStream(1)).build()
            }
        }
        f.launch()
        await { f.vm.state.computers.isNotEmpty() }
        f.vm.pairingScreen()
        f.vm.pair(Wire.canonical(qr).decodeToString(), "192.168.1.2:44772", "Office")
        main.idleFor(Duration.ofMillis(400))
        await { !f.vm.state.busy }
        assertEquals(R.string.pairing_interrupted, f.vm.state.message?.id)
        val pending = checkNotNull(f.vm.pendingPairing)
        assertEquals("Office", pending.displayName)
        assertEquals(expected.get().first, pending.sas)
        f.launch()
        await { f.vm.state.computers.isNotEmpty() }
        assertEquals(pending, f.vm.pendingPairing)
        f.vm.dismissPairing()
        await { !f.vm.state.busy }
        assertNull(f.vm.pendingPairing)
        assertNull(f.repo.pendingPairing())
        assertEquals(listOf(f.saved), f.vm.state.computers)
        assertEquals(2, f.server.requestCount)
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
                    vm.state.scroll[ViewMode.LIST] = ScrollPosition(17, 41)
                    vm.state.scroll[ViewMode.GRID] = ScrollPosition(8, 52)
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
        assertEquals(ScrollPosition(17, 41), vm.state.scroll[ViewMode.LIST])
        assertEquals(ScrollPosition(8, 52), vm.state.scroll[ViewMode.GRID])
        assertTrue(watching)
        assertNull(vm.playback?.player?.clock)
        vm.open(checkNotNull(vm.state.share), vm.state.path, vm.state.nextCursor)
        await { !vm.state.busy }
        assertTrue(vm.state.available)
        assertNull(vm.state.nextCursor)
        assertEquals(before.entries, vm.state.entries)
    }

    @Test fun cachedSharesNestedFoldersImagesAndPaginationSurviveRoundTripsButRefreshStartsAtZero() = Fixture().use {
        with(it) {
            server.serveMovie()
            val normal = server.dispatcher
            server.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    if (!request.target.startsWith("/v1/files/browse")) return normal.dispatch(request)
                    val envelope = Wire.parse(request.body!!.toByteArray()).asJsonObject
                    val start = if (envelope.getAsJsonObject("payload").has("cursor")) 25 else 0
                    val files = (start until start + 25).joinToString(",") { i ->
                        """{"kind":"entry","fileId":"grant$i","expiresAt":"2030-01-01T00:00:00Z","fileVersion":${fileVersion().canonical},"name":"$i.JPG","isDirectory":false}"""
                    }
                    val page = """{"kind":"page","entries":[$files],"nextCursor":"${start + 25}"}"""
                    envelope.add("payload", Wire.parse(page.toByteArray()))
                    return MockResponse.Builder().body(envelope.toString()).build()
                }
            }
            launch()
            vm.connect(saved, "")
            await { watching }
            main.idleFor(Duration.ofMillis(400))
            await { !vm.state.busy }
            val share = vm.state.shares.single()
            vm.state.scroll[ViewMode.LIST] = ScrollPosition(3, 5)
            vm.open(share)
            await { !vm.state.busy }
            vm.state.scroll[ViewMode.LIST] = ScrollPosition(13, 27)
            vm.open(share, "a")
            await { !vm.state.busy }
            vm.open(share, "a", vm.state.nextCursor)
            await { !vm.state.busy }
            vm.state.scroll[ViewMode.LIST] = ScrollPosition(32, 26)
            vm.state.scroll[ViewMode.GRID] = ScrollPosition(24, 74)
            val snapshot = vm.state
            assertEquals(50, snapshot.entries.size)
            vm.choose(snapshot.entries[32])
            assertEquals(Screen.IMAGE, vm.state.screen)
            vm.back()
            assertEquals(snapshot, vm.state)
            vm.toggleView()
            assertEquals(ViewMode.GRID, vm.state.viewMode)
            vm.open(share, "a/b")
            await { !vm.state.busy }
            vm.toggleView()
            assertEquals(ViewMode.LIST, vm.state.viewMode)
            val requests = server.requestCount
            vm.back()
            assertEquals(ViewMode.GRID, vm.state.viewMode)
            assertSame(snapshot.entries, vm.state.entries)
            assertEquals("50", vm.state.nextCursor)
            assertEquals(ScrollPosition(32, 26), vm.state.scroll[ViewMode.LIST])
            assertEquals(ScrollPosition(24, 74), vm.state.scroll[ViewMode.GRID])
            vm.back()
            assertEquals(ScrollPosition(13, 27), vm.state.scroll[ViewMode.LIST])
            vm.back()
            assertEquals(Screen.SHARES, vm.state.screen)
            assertEquals(ScrollPosition(3, 5), vm.state.scroll[ViewMode.LIST])
            vm.open(share, "a")
            assertEquals(requests, server.requestCount)
            vm.sort(SortBy.SIZE, SortOrder.DESC)
            await { !vm.state.busy }
            assertEquals(SortBy.SIZE, vm.state.sortBy)
            assertEquals(SortOrder.DESC, vm.state.sortOrder)
            assertEquals(ScrollPosition(), vm.state.scroll[ViewMode.LIST])
            assertEquals(25, vm.state.entries.size)
            vm.state.scroll[ViewMode.GRID] = ScrollPosition(14, 91)
            vm.refresh()
            await { !vm.state.busy }
            assertEquals(ScrollPosition(), vm.state.scroll[ViewMode.GRID])
            vm.back()
            assertEquals(ViewMode.LIST, vm.state.viewMode)
            assertEquals(SortBy.NAME, vm.state.sortBy)
            assertEquals(ScrollPosition(13, 27), vm.state.scroll[ViewMode.LIST])
        }
    }

    private fun Fixture.openMovieFolder(stat: Boolean = true) {
        server.serveMovie(stat = stat)
        launch()
        vm.connect(saved, "")
        await { watching || !vm.state.busy }
        main.idleFor(Duration.ofMillis(400))
        await { !vm.state.busy }
        vm.open(vm.state.shares.single())
        await { !vm.state.busy }
        assertEquals(Screen.FOLDER, vm.state.screen)
        assertEquals(stat, vm.state.share?.stat)
        vm.state.scroll[ViewMode.LIST] = ScrollPosition(12, 43)
    }

    private fun Fixture.thumbnailFor(item: Entry): Preview? {
        var result: Preview? = null
        val job = vm.viewModelScope.launch { result = vm.thumbnail(item) }
        await { job.isCompleted }
        return result
    }

    @Test fun apkThumbnailUnsupportedLeavesRobotAndBrowserIntact() = Fixture().use {
        with(it) {
            server.serveMovie(name = "new.APK")
            connectHost()
            vm.open(vm.state.shares.single())
            await { !vm.state.busy }
            val previous = vm.state
            val apk = previous.entries.single()
            assertEquals(FileKind.APK, apk.kind)
            assertTrue(apk.kind.thumbnail)
            var requested = false
            server.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    requested = request.target == "/v1/media/thumbnail"
                    return MockResponse.Builder().code(422).body("{}").build()
                }
            }
            assertNull(thumbnailFor(apk))
            assertTrue(requested)
            assertEquals(previous, vm.state)
            vm.choose(apk)
            assertEquals(Screen.INSTALL, vm.state.screen)
            vm.back()
            assertSame(previous.scroll, vm.state.scroll)
        }
    }

    @Test fun apkSessionIsAbandonedOnVersionChangeBeforeWritingAnyBytes() = Fixture().use {
        with(it) {
            server.serveMovie(name = "update.apk")
            connectHost()
            vm.open(vm.state.shares.single())
            await { !vm.state.busy }
            vm.choose(vm.state.entries.single())
            val version = vm.state.entries.single().version
            server.serveMovie(fileVersion(version.size + 1), name = "update.apk")
            val installer = app.packageManager.packageInstaller
            val before = server.requestCount
            var progress = 0f
            var failed = false
            val job = vm.viewModelScope.launch {
                try { streamInstall(app, vm, checkNotNull(vm.state.opened)) { progress = it } }
                catch (_: IllegalStateException) { failed = true }
            }
            await { job.isCompleted }
            assertTrue(failed)
            assertEquals(0f, progress, 0f)
            assertEquals(before + 1, server.requestCount)
            assertTrue(installer.mySessions.isEmpty())
            assertEquals(UiMessage(R.string.source_changed), vm.state.message)
            vm.back()
        }
    }

    @Test fun originalReaderUsesFreshStatAndVersionedRangeBeforeRestoringScroll() = Fixture().use {
        with(it) {
            val data = "测试文档".toByteArray()
            val version = fileVersion(data.size.toLong())
            server.serveMovie(version, name = "中文.txt")
            val normal = server.dispatcher
            val routes = mutableListOf<String>()
            server.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    routes.add(request.target)
                    if (request.target != "/v1/media/original-range") return normal.dispatch(request)
                    val body = Wire.parse(request.body!!.toByteArray()).asJsonObject
                    val response = """{"kind":"original_bytes","fileId":"grant","fileVersion":${version.canonical},"offset":"0","dataBase64Url":"${data.base64Url()}"}"""
                    body.add("payload", Wire.parse(response.toByteArray()))
                    return MockResponse.Builder().addHeader("Pane-Media-Cache-Epoch", "1").body(body.toString()).build()
                }
            }
            connectHost()
            vm.open(vm.state.shares.single())
            await { !vm.state.busy }
            val scroll = vm.state.scroll
            scroll[ViewMode.GRID] = ScrollPosition(23, 15)
            vm.choose(vm.state.entries.single())
            assertEquals(Screen.TEXT_VIEWER, vm.state.screen)
            val key = ThumbnailKey(saved.id, version)
            val preview = Preview(Bitmap.createBitmap(5, 5, Bitmap.Config.ARGB_8888).asImageBitmap(), null)
            runBlocking { vm.thumbnails.load(key) { preview } }
            var result: ByteArray? = null
            val read = vm.viewModelScope.launch { result = vm.bytes(checkNotNull(vm.state.opened), TEXT_LIMIT) }
            await { read.isCompleted }
            assertArrayEquals(data, result)
            assertEquals(listOf("/v1/files/stat", "/v1/media/original-range"), routes.takeLast(2))
            vm.back()
            assertSame(preview, vm.thumbnails[key])
            vm.trimPreviews()
            assertNull(vm.thumbnails[key])
            assertSame(scroll, vm.state.scroll)
            assertEquals(ScrollPosition(23, 15), vm.state.scroll[ViewMode.GRID])
        }
    }

    // Compose caches its Android UI dispatcher. Like the other activity tests, isolate its looper.
    @Config(instrumentedPackages = ["dev.pane.app.ui", "dev.pane.app.transport"])
    @Test fun foregroundReturnRestagesAPrivatePdfWithoutResettingItsPage() = Fixture().use { fixture ->
        with(fixture) {
            val data = "private test document".toByteArray()
            val version = fileVersion(data.size.toLong())
            server.serveMovie(version, name = "read.pdf")
            val normal = server.dispatcher
            val reads = java.util.concurrent.atomic.AtomicInteger()
            server.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    if (request.target != "/v1/media/original-range") return normal.dispatch(request)
                    reads.incrementAndGet()
                    val body = Wire.parse(request.body!!.toByteArray()).asJsonObject
                    val response = """{"kind":"original_bytes","fileId":"grant","fileVersion":${version.canonical},"offset":"0","dataBase64Url":"${data.base64Url()}"}"""
                    body.add("payload", Wire.parse(response.toByteArray()))
                    return MockResponse.Builder().addHeader("Pane-Media-Cache-Epoch", "1").body(body.toString()).build()
                }
            }
            connectHost()
            vm.open(vm.state.shares.single())
            await { !vm.state.busy }
            vm.choose(vm.state.entries.single())
            val item = checkNotNull(vm.state.opened)
            val initial = vm.previewGeneration
            Robolectric.buildActivity(ComponentActivity::class.java).use { controller ->
                var source: PdfSource? = null
                controller.setup().get().setContent {
                    // Only the native PDF parser is substituted. Drive the actual effect, staging and pager.
                    val current = rememberPdfSource(vm, item) { 12 }
                    source = current
                    if (current.file != null) VerticalPager(current.pager) {}
                }
                fun frame() {
                    Snapshot.sendApplyNotifications()
                    main.idleFor(Duration.ofMillis(32))
                }
                await { frame(); source?.let { it.file != null || it.failed } == true }
                assertFalse("Staging failed after ${reads.get()} reads, state ${vm.state.screen} ${vm.state.message}", source!!.failed)
                val first = checkNotNull(source?.file)
                assertArrayEquals(data, first.readBytes())
                val pager = checkNotNull(source?.pager)
                vm.viewModelScope.launch { pager.scrollToPage(6) }
                await { frame(); pager.currentPage == 6 }
                vm.background()
                await { !first.exists() }
                vm.foreground()
                vm.foreground()
                assertEquals(initial + 1, vm.previewGeneration)
                await { frame(); source?.let { it.failed || (it.file != null && it.file != first) } == true }
                assertFalse("Restaging failed after ${reads.get()} reads", source!!.failed)
                assertArrayEquals(data, checkNotNull(source?.file).readBytes())
                assertEquals(6, source?.pager?.currentPage)
                assertEquals(2, reads.get())
            }
            vm.back()
        }
    }

    @Test fun temporaryOpensCleanOnCloseBackgroundDisconnectAndRevoke() = Fixture().use {
        with(it) {
            server.serveMovie(name = "read.pdf")
            connectHost()
            vm.open(vm.state.shares.single())
            await { !vm.state.busy }
            val root = java.io.File(app.cacheDir, "temp_open").apply { mkdirs() }
            val pdf = java.io.File(root, "private.pdf")
            fun stage() { pdf.writeText("test") }
            vm.choose(vm.state.entries.single())
            assertEquals(Screen.PDF_VIEWER, vm.state.screen)
            stage()
            vm.back()
            await { !pdf.exists() }
            stage()
            vm.background()
            await { !pdf.exists() }
            vm.foreground()
            stage()
            vm.pairingScreen()
            await { !pdf.exists() }
            stage()
            vm.retire(saved.id)
            await { !vm.state.busy }
            await { !pdf.exists() }
        }
    }

    @Test fun openingAudioAfterMutedVideoRestoresVolumeOnTheSamePlayer() = playing {
        val player = checkNotNull(vm.playback).player
        player.volume = 0f
        assertEquals(0f, player.volume, 0f)
        vm.back()
        assertEquals(Screen.FOLDER, vm.state.screen)
        server.serveMovie(name = "song.flac")
        vm.refresh()
        await { !vm.state.busy }
        vm.choose(vm.state.entries.single())
        await { vm.state.screen == Screen.PLAYER || vm.state.message != null }
        assertTrue(vm.playback?.movie?.audioOnly == true)
        assertSame(player, vm.playback?.player)
        assertEquals(1f, player.volume, 0f)
        vm.back()
    }

    @Test fun shelfChecksLiveVersionResumesAndReturnsToSharesAndDropsMissingItems() {
        val service = Robolectric.buildService(PanePlaybackService::class.java).create()
        try {
            Fixture().use { f ->
                with(f) {
                    shadowOf(app).setComponentNameAndServiceForBindService(
                        ComponentName(app, PanePlaybackService::class.java),
                        service.get().onBind(Intent(PanePlaybackService.LOCAL)))
                    server.serveMovie()
                    val normal = server.dispatcher
                    server.dispatcher = object : Dispatcher() {
                        override fun dispatch(request: RecordedRequest): MockResponse {
                            if (request.target == "/v1/media/probe") return MockResponse.Builder().body(
                                """{"durationMs":120000,"bitrate":321,"container":"mov","tracks":[]}""").build()
                            if (request.target == "/v1/files/stat" && request.body!!.utf8().contains("missing.mp4"))
                                return MockResponse.Builder().code(404).build()
                            return normal.dispatch(request)
                        }
                    }
                    val item = PlaybackProgressEntity(saved.id, "videos", "film.mp4", fileVersion().canonical,
                        25_000, 120_000, 123)
                    val stale = item.copy(relativePath = "missing.mp4")
                    repo.save(item)
                    repo.save(stale)
                    connectHost()
                    vm.resumeMovie(stale)
                    await { !vm.state.busy }
                    assertNull(repo.progress(saved.id, "videos", stale.relativePath))
                    assertTrue(vm.state.available)
                    vm.resumeMovie(item)
                    await { vm.state.screen == Screen.PLAYER || vm.state.message != null }
                    assertEquals(25_000L, vm.playback?.player?.currentPosition)
                    vm.back()
                    assertEquals(Screen.SHARES, vm.state.screen)
                    assertTrue(vm.state.available)
                }
            }
        } finally { service.destroy() }
    }

    @Test fun audioChoosesOriginalWithoutVideoProbeOrTranscode() {
        val service = Robolectric.buildService(PanePlaybackService::class.java).create()
        try {
            Fixture().use { fixture ->
                with(fixture) {
                    shadowOf(app).setComponentNameAndServiceForBindService(
                        ComponentName(app, PanePlaybackService::class.java),
                        service.get().onBind(Intent(PanePlaybackService.LOCAL)))
                    server.serveMovie(name = "song.flac")
                    connectHost()
                    vm.open(vm.state.shares.single())
                    await { !vm.state.busy }
                    vm.choose(vm.state.entries.single())
                    await { vm.state.screen == Screen.PLAYER || vm.state.message != null }
                    assertTrue(vm.playback?.movie?.audioOnly == true)
                    assertEquals(dev.pane.app.player.Mode.ORIGINAL, vm.playback?.player?.clock?.mode)
                    val paths = List(server.requestCount) { server.takeRequest().target }
                    assertEquals("/v1/files/stat", paths.last())
                    assertFalse(paths.contains("/v1/media/probe"))
                    vm.back()
                    assertEquals(Screen.FOLDER, vm.state.screen)
                }
            }
        } finally { service.destroy() }
    }

    @Test fun upgradedPreviouslySyncedHostUsesBusinessPortInsteadOfPairingHint() = Fixture().use {
        with(it) {
            repo.synced(saved.id)
            assertNotNull(repo.hosts().single().lastConnectedAtUtc)
            assertEquals("192.168.1.2:44772", repo.hosts().single().lanHint)
            server.serveMovie()
            connectHost()
            assertEquals(Endpoint.parse("192.168.1.2:44771"), attempted)
        }
    }

    @Test fun verifiedBusinessPortsSurviveViewModelRecreationEvenOn44772() = Fixture().use {
        with(it) {
            server.serveMovie()
            for (port in listOf(44772, 45000)) {
                val address = "192.168.1.2:$port"
                launch()
                vm.connect(saved, address)
                await { watching }
                main.idleFor(Duration.ofMillis(400))
                await { !vm.state.busy }
                assertEquals(Screen.SHARES, vm.state.screen)
                assertEquals(address, repo.hosts().single().lanHint)
                connectHost()
                assertEquals(Endpoint.parse(address), attempted)
            }
        }
    }

    @Test fun autoConnectRunsAfterUnlockUsingLastVerifiedNonRevokedEndpoint() = Fixture().use {
        with(it) {
            val address = Endpoint.parse("10.8.0.15:48888")
            repo.connected(saved.id, address)
            repo.paired("retired", "AAA", host.pin, null, ByteArray(32))
            repo.connected("retired", Endpoint.parse("10.8.0.17:47777"))
            repo.revoke("retired")
            server.serveMovie()
            launch()
            await { vm.state.computers.isNotEmpty() }
            assertFalse(vm.autoConnect)
            vm.afterUnlock()
            main.idle()
            assertFalse(watching)
            vm.rememberAutoConnect(true)
            assertTrue(app.getSharedPreferences("browser", 0).getBoolean("autoConnect", false))
            vm.foreground()
            assertFalse(watching)
            vm.afterUnlock()
            await { watching }
            main.idleFor(Duration.ofMillis(400))
            await { !vm.state.busy }
            assertEquals(address, attempted)
            assertEquals(Screen.SHARES, vm.state.screen)
            vm.rememberAutoConnect(false)
        }
    }

    @Test fun aFailedAttemptDisplaysTheExactAddressWithoutReplacingTheLastSuccess() = Fixture().use {
        with(it) {
            server.serveMovie()
            launch()
            vm.connect(saved, "192.168.1.3:55001")
            await { watching }
            main.idleFor(Duration.ofMillis(400))
            await { !vm.state.busy }
            assertEquals("192.168.1.3:55001", repo.hosts().single().lanHint)
            vm.back()
            server.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest) = MockResponse.Builder().code(503).body("{}").build()
            }
            vm.connect(saved, "192.168.1.3:55555")
            await { watching }
            main.idleFor(Duration.ofMillis(400))
            await { !vm.state.busy }
            assertEquals("192.168.1.3:55555", vm.state.failedEndpoint)
            assertEquals("192.168.1.3:55001", repo.hosts().single().lanHint)
            assertEquals(Screen.COMPUTERS, vm.state.screen)
        }
    }

    @Test fun individualThumbnailDenialsPreserveFolderAndScrollButDeviceRejectionDisconnects() = Fixture().use {
        with(it) {
            openMovieFolder(stat = false)
            val before = vm.state
            val item = before.entries.single()
            val key = ThumbnailKey(saved.id, fileVersion(57))
            val preview = Preview(Bitmap.createBitmap(5, 5, Bitmap.Config.ARGB_8888).asImageBitmap(), null)
            runBlocking { vm.thumbnails.load(key) { preview } }
            val requests = server.requestCount
            assertNull(thumbnailFor(item.copy(expiresAt = Instant.EPOCH)))
            assertEquals(requests, server.requestCount)
            for (code in listOf("file_id_expired", "access_denied", "version_mismatch", null)) {
                server.dispatcher = object : Dispatcher() {
                    override fun dispatch(request: RecordedRequest): MockResponse {
                        if (request.target == "/v1/files/browse") {
                            val envelope = Wire.parse(request.body!!.toByteArray()).asJsonObject
                            val fresh = """{"kind":"entry","fileId":"fresh","expiresAt":"2030-01-01T00:00:00Z","fileVersion":${item.version.canonical},"name":"film.mp4","isDirectory":false}"""
                            envelope.add("payload", Wire.parse("""{"kind":"page","entries":[$fresh]}""".toByteArray()))
                            return MockResponse.Builder().body(envelope.toString()).build()
                        }
                        val body = if (code == null) """{"code":"access_denied"}"""
                            else """{"kind":"file_error","code":"$code"}"""
                        return MockResponse.Builder().code(403).body(body).build()
                    }
                }
                assertNull(thumbnailFor(item))
                if (code != null) {
                    assertTrue(watching)
                    assertTrue(vm.state.available)
                    assertSame(before.entries, vm.state.entries)
                    assertEquals(before, vm.state)
                    assertEquals(ScrollPosition(12, 43), vm.state.scroll[ViewMode.LIST])
                    assertSame(preview, vm.thumbnails[key])
                }
            }
            // Only explicit expiry triggers the additional parent browse and single retry.
            assertEquals(requests + 6, server.requestCount)
            assertEquals(Connection.UNVERIFIED, vm.state.connection)
            assertFalse(watching)
            assertTrue(vm.state.entries.isEmpty())
            assertNull(vm.thumbnails[key])
        }
    }

    @Test fun expiredThumbnailRetriesOnceWithFreshStatOnlyForTheListedVersion() = Fixture().use {
        with(it) {
            openMovieFolder()
            val before = vm.state
            val item = before.entries.single()
            var renewed = item.version
            val routes = mutableListOf<String>()
            server.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    val body = Wire.parse(request.body!!.toByteArray()).asJsonObject
                    if (request.target == "/v1/files/stat") {
                        routes.add("stat")
                        val live = """{"kind":"entry","fileId":"new","expiresAt":"2030-01-01T00:00:00Z","fileVersion":${renewed.canonical},"name":"film.mp4","isDirectory":false}"""
                        body.add("payload", Wire.parse(live.toByteArray()))
                        return MockResponse.Builder().body(body.toString()).build()
                    }
                    routes.add(body.string("fileId"))
                    return MockResponse.Builder().code(403)
                        .body("""{"kind":"file_error","code":"file_id_expired"}""").build()
                }
            }
            assertNull(thumbnailFor(item))
            assertEquals(listOf("grant", "stat", "new"), routes)
            routes.clear()
            renewed = fileVersion(521)
            assertNull(thumbnailFor(item))
            assertEquals(listOf("grant", "stat"), routes)
            assertEquals(before, vm.state)
            assertTrue(watching)
        }
    }

    @Test fun lostThumbnailTransportPreservesTheVerifiedBrowser() = Fixture().use {
        with(it) {
            openMovieFolder()
            server.close()
            val before = vm.state
            assertNull(thumbnailFor(vm.state.entries.single()))
            assertEquals(before, vm.state)
            assertTrue(watching)
        }
    }

    @Test fun thumbnailLruIsByteBoundedAndClearsOnLockAndDisconnect() = Fixture().use {
        with(it) {
            launch()
            val key = ThumbnailKey(saved.id, fileVersion())
            val other = key.copy(hostId = "another")
            val bitmap = Bitmap.createBitmap(10, 10, Bitmap.Config.ARGB_8888)
            val preview = Preview(bitmap.asImageBitmap(), 521L)
            val small = ThumbnailStore(bitmap.allocationByteCount)
            runBlocking {
                small.load(key) { preview }
                assertSame(preview, small.load(key) { error("unexpected fetch") })
                small.load(other) { preview }
                assertNull(small[key])
                assertSame(preview, small[other])
                vm.thumbnails.load(key) { preview }
                vm.background()
                assertNull(vm.thumbnails[key])
                vm.foreground()
                vm.thumbnails.load(key) { preview }
                vm.pairingScreen()
                assertNull(vm.thumbnails[key])
            }
        }
    }

    @Test fun thumbnailWorkIsLimitedAndCancelledFetchDoesNotRepopulateCache() {
        val store = ThumbnailStore()
        val bitmap = Bitmap.createBitmap(10, 10, Bitmap.Config.ARGB_8888)
        val preview = Preview(bitmap.asImageBitmap(), null)
        val release = CompletableDeferred<Unit>()
        var started = 0
        runBlocking {
            val keys = List(8) { ThumbnailKey("host", fileVersion(it + 1L)) }
            val jobs = keys.map { key ->
                launch(start = CoroutineStart.UNDISPATCHED) {
                    store.load(key) {
                        started++
                        release.await()
                        preview
                    }
                }
            }
            assertEquals(3, started)
            jobs.first().cancelAndJoin()
            release.complete(Unit)
            jobs.joinAll()
            assertEquals(8, started)
            assertNull(store[keys.first()])
            assertSame(preview, store[keys.last()])
        }
    }

    @Test fun globalFilmstripResetIsLocalAndDoesNotStopPlayback() = playing {
        val playback = checkNotNull(vm.playback)
        val movie = checkNotNull(playback.movie)
        val normal = server.dispatcher
        val reset = CountDownLatch(1)
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse {
                if (request.target != "/v1/media/filmstrip") return normal.dispatch(request)
                reset.countDown()
                return MockResponse.Builder().onResponseStart(mockwebserver3.SocketEffect.CloseStream(8)).build()
            }
        }
        val job = vm.viewModelScope.launch { vm.loadFilmstrip(movie) }
        await { job.isCompleted }
        assertEquals(0L, reset.count)
        assertNull(vm.sprite)
        assertSame(movie, playback.movie)
        assertTrue(vm.isConnected(saved.id))
        assertSame(playback, vm.playback)
        assertEquals(Screen.PLAYER, vm.state.screen)
        vm.back()
        assertEquals(Screen.FOLDER, vm.state.screen)
    }

    @Test fun decodedFilmstripIsEvictedInBackgroundAndReloadedForTheSameMovieOnReturn() = playing {
        val playback = checkNotNull(vm.playback)
        val movie = checkNotNull(vm.playback?.movie)
        val requests = java.util.concurrent.atomic.AtomicInteger()
        val normal = server.dispatcher
        val bytes = ByteArrayOutputStream()
        val jpeg = Bitmap.createBitmap(960, 360, Bitmap.Config.ARGB_8888)
        assertTrue(jpeg.compress(Bitmap.CompressFormat.JPEG, 85, bytes))
        val data = bytes.toByteArray().base64Url()
        val times = (0..23).joinToString(",") { (movie.duration * it / 24).toString() }
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse {
                if (request.target != "/v1/media/filmstrip") return normal.dispatch(request)
                requests.incrementAndGet()
                val body = """{"fileId":"grant","fileVersion":${movie.version.canonical},"durationMs":${movie.duration},"contentType":"image/jpeg","frameWidth":160,"frameHeight":90,"cols":6,"rows":4,"timestampsMs":[$times],"dataBase64Url":"$data"}"""
                return MockResponse.Builder().body(body).build()
            }
        }
        val job = vm.viewModelScope.launch { vm.loadFilmstrip(movie) }
        await { job.isCompleted }
        val sprite = checkNotNull(vm.sprite)
        assertEquals(960, sprite.bitmap.width)
        assertEquals(360, sprite.bitmap.height)
        assertEquals(24, sprite.times.size)
        vm.background()
        assertNull(vm.sprite)
        assertEquals(1, requests.get())
        vm.foreground()
        await { vm.sprite != null }
        assertSame(playback, vm.playback)
        assertSame(movie, vm.playback?.movie)
        assertNotSame(sprite, vm.sprite)
        assertEquals(sprite.times, vm.sprite?.times)
        assertEquals(2, requests.get())
        vm.back()
        assertEquals(Screen.FOLDER, vm.state.screen)
        assertNull(vm.sprite)
    }

    @Test fun backAfterDeniedRootRefreshReloadsSharesWithoutRetryingTheDeniedFolder() = playing {
        vm.back()
        val normal = server.dispatcher
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse {
                if (!request.target.startsWith("/v1/files/browse")) return normal.dispatch(request)
                val envelope = Wire.parse(request.body!!.toByteArray()).asJsonObject
                envelope.add("payload", Wire.parse("""{"kind":"file_error","code":"access_denied"}""".toByteArray()))
                return MockResponse.Builder().code(403).body(envelope.toString()).build()
            }
        }
        vm.refresh()
        await { !vm.state.busy }
        assertEquals(UiMessage(R.string.share_denied), vm.state.message)
        assertTrue(vm.state.entries.isEmpty())
        vm.toggleView()
        vm.back()
        await { !vm.state.busy }
        assertEquals(Screen.SHARES, vm.state.screen)
        assertEquals("videos", vm.state.shares.single().id)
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
