package dev.pane.app

import android.content.ClipboardManager
import android.os.Looper
import android.view.inspector.WindowInspector
import androidx.activity.ComponentActivity
import androidx.activity.compose.setContent
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.runtime.snapshots.Snapshot
import androidx.compose.ui.Modifier
import androidx.compose.ui.node.RootForTest
import androidx.compose.ui.semantics.*
import androidx.core.view.allViews
import androidx.lifecycle.ViewModelProvider
import androidx.lifecycle.ViewModelStore
import androidx.lifecycle.viewmodel.initializer
import androidx.lifecycle.viewmodel.viewModelFactory
import androidx.room.Room
import com.google.gson.JsonObject
import dev.pane.app.api.*
import dev.pane.app.auth.AuthGate
import dev.pane.app.auth.Prompt
import dev.pane.app.data.PaneDatabase
import dev.pane.app.data.PaneRepository
import dev.pane.app.netguard.MonitoredPath
import dev.pane.app.protocol.*
import dev.pane.app.security.DeviceIdentity
import dev.pane.app.ui.*
import mockwebserver3.Dispatcher
import mockwebserver3.MockResponse
import mockwebserver3.MockWebServer
import mockwebserver3.RecordedRequest
import org.junit.After
import org.junit.Assert.*
import org.junit.Before
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.Robolectric
import org.robolectric.RobolectricTestRunner
import org.robolectric.RuntimeEnvironment
import org.robolectric.Shadows.shadowOf
import org.robolectric.annotation.Config
import org.robolectric.annotation.ConscryptMode
import org.robolectric.shadows.ShadowChoreographer
import java.net.InetAddress
import java.time.Duration
import java.util.concurrent.CopyOnWriteArrayList

@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35], shadows = [ServerSocketShadow::class])
@ConscryptMode(ConscryptMode.Mode.OFF)
class FolderActionsTest {
    private val app = RuntimeEnvironment.getApplication()
    private val store = ViewModelStore()
    private val db = Room.inMemoryDatabaseBuilder(app, PaneDatabase::class.java).allowMainThreadQueries().build()
    private val repo = PaneRepository(db, testProtector())
    private val server = MockWebServer()
    private lateinit var vm: LanViewModel
    private val requests = CopyOnWriteArrayList<JsonObject>()
    private val source = SharePath("videos", "Trips")
    private val version = fileVersion()
    private val folder get() = vm.state.entries.single { it.name == "Trips" }

    private fun entry(name: String, id: String, directory: Boolean = true, expires: String = "2099-01-01T00:00:00Z") =
        """{"kind":"entry","fileId":"$id","expiresAt":"$expires","fileVersion":${version.canonical},"name":"$name","isDirectory":$directory}"""

    @Before fun connect() {
        val host = DeviceIdentity.generate()
        repo.paired("pc", "Desktop", host.pin, "192.168.1.2:44772", ByteArray(32) { 7 })
        server.useHttps(serverTls(host, repo.identity))
        server.requireClientAuth()
        server.start(InetAddress.getByName("127.0.0.1"), 0)
        server.serveMovie()
        val standard = server.dispatcher
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse {
                if (request.target == "/v1/shares") return MockResponse.Builder().body(
                    """[{"kind":"permissions","shareId":"videos","overlapPolicy":"strictest_wins","browse":true,"search":true,"stat":true,"preview":false,"upload":false,"download":false,"organize":true,"recycle":true}]""").build()
                if (!request.target.startsWith("/v1/files/")) return standard.dispatch(request)
                val envelope = Wire.parse(request.body!!.toByteArray()).asJsonObject
                val fields = envelope.getAsJsonObject("payload")
                requests.add(fields)
                val body = when (fields.string("kind")) {
                    "browse" -> {
                        val items = when (fields.getAsJsonObject("target").string("relativePath")) {
                            "" -> listOf(entry("Trips", "old", expires = "2020-01-01T00:00:00Z"),
                                entry("Trips2", "sibling"), entry("book.txt", "book", false))
                            "Trips" -> listOf(entry("Beach", "child"))
                            else -> emptyList()
                        }
                        """{"kind":"page","entries":[${items.joinToString()}]}"""
                    }
                    "search" -> """{"kind":"page","entries":[]}"""
                    "stat" -> entry("Trips", "renewed")
                    "organize" -> """{"kind":"record","binding":${fields["binding"]},"state":"succeeded"}"""
                    else -> error("Unexpected explorer request")
                }
                envelope.add("payload", Wire.parse(body.toByteArray()))
                return MockResponse.Builder().body(envelope.toString()).build()
            }
        }
        var watching = false
        val factory = viewModelFactory {
            initializer {
                LanViewModel(app, openRepository = { repo }) { _, _ ->
                    watching = true
                    object : MonitoredPath {
                        override val guard = loopbackGuard(server.port)
                        override fun close() = guard.close()
                    }
                }
            }
        }
        vm = ViewModelProvider.create(store, factory)[LanViewModel::class]
        vm.connect(Computer("pc", "Desktop", false), "")
        await { watching }
        shadowOf(Looper.getMainLooper()).idleFor(Duration.ofMillis(400))
        await()
        assertEquals(Screen.SHARES, vm.state.screen)
        vm.open(vm.state.shares.single())
        await()
        assertEquals(Screen.FOLDER, vm.state.screen)
    }

    private fun await(ready: () -> Boolean = { !vm.state.busy }) {
        repeat(1000) {
            shadowOf(Looper.getMainLooper()).idle()
            if (ready()) return
            Thread.sleep(10)
        }
        fail("Explorer did not settle")
    }

    @After fun close() {
        store.clear()
        server.close()
        db.close()
    }

    @Test fun directoryMoveRejectsItsSubtreeAndCopyRemainsFilesOnly() {
        vm.actions(folder)
        vm.pickDestination(Organize.COPY)
        assertNull(vm.state.destination)
        vm.pickDestination(Organize.MOVE)
        assertEquals(Organize.MOVE, vm.state.destination?.operation)
        val count = requests.size
        for (invalid in listOf(source, source.child("Beach"), SharePath("videos", "trips/Beach/Day1"))) {
            vm.browseDestination(invalid)
            assertNull(vm.state.destination?.folder)
            assertEquals(R.string.invalid_folder_move, vm.state.message?.id)
            vm.organize(Organize.MOVE, "Trips")
            assertEquals(count, requests.size)
        }
        assertFalse(checkNotNull(vm.state.selection).containsDestination(SharePath("other", "Trips/Beach")))
        vm.dismissSelection()
        vm.actions(vm.state.entries.single { !it.directory })
        vm.pickDestination(Organize.COPY)
        assertEquals(Organize.COPY, vm.state.destination?.operation)
    }

    @Test fun confirmationRechecksDestinationAgainstCurrentSource() {
        vm.actions(vm.state.entries.single { it.name == "Trips2" })
        vm.pickDestination(Organize.MOVE)
        vm.browseDestination(source.child("Beach"))
        await()
        assertEquals(source.child("Beach"), vm.state.destination?.folder)
        vm.actions(folder)
        vm.organize(Organize.MOVE, "Trips")
        assertEquals(R.string.invalid_folder_move, vm.state.message?.id)
        assertFalse(vm.state.busy)
        assertFalse(requests.any { it.string("kind") == "organize" })
    }

    @Test fun directoryRenameAndMoveSubmitRenewedGrantsAndExactTargets() {
        for ((operation, target) in listOf(Organize.RENAME to "Holidays", Organize.MOVE to "Trips2/Trips")) {
            vm.actions(folder)
            if (operation == Organize.MOVE) {
                vm.pickDestination(operation)
                vm.browseDestination(SharePath("videos", "Trips2"))
                await()
            }
            vm.organize(operation, target.substringAfterLast('/'))
            await()
            assertEquals(R.string.operation_complete, vm.state.message?.id)
            assertNull(vm.state.selection)
            assertNull(vm.state.destination)
            val request = requests.single { it.string("kind") == "organize" }
            assertEquals(operation.name.lowercase(), request.getAsJsonObject("binding").string("opType"))
            assertEquals("renewed", request.getAsJsonObject("source").string("fileId"))
            assertEquals(SharePath("videos", target).json(), request.getAsJsonObject("destination"))
            assertEquals(source.json(), requests.single { it.string("kind") == "stat" }["target"])
            requests.clear()
        }
    }

    @Test fun searchInFolderOpensAnEmptySearchBeforeSubmitting() {
        vm.actions(folder)
        vm.openSelectedFolder(search = true)
        await()
        assertEquals(source, vm.state.directory)
        assertNull(vm.state.selection)
        assertTrue(vm.state.searchOpen)
        assertNull(vm.state.query)
        assertFalse(requests.any { it.string("kind") == "search" })
        vm.search("sunset")
        await()
        val search = requests.single { it.string("kind") == "search" }
        assertEquals(source.json(), search["target"])
        assertEquals("sunset", search.string("query"))
        vm.back()
        assertEquals(source, vm.state.directory)
        assertFalse(vm.state.searchOpen)
        vm.back()
        vm.actions(folder)
        vm.openSelectedFolder(search = true)
        assertTrue(vm.state.searchOpen)
        vm.toggleSearch()
        assertFalse(vm.state.searchOpen)
        vm.back()
        vm.actions(folder)
        vm.openSelectedFolder()
        assertEquals(source, vm.state.directory)
        assertFalse(vm.state.searchOpen)
    }

    @OptIn(androidx.compose.ui.ExperimentalComposeUiApi::class)
    @Config(instrumentedPackages = ["dev.pane.app.ui", "dev.pane.app.api"])
    @Test fun folderSheetCopiesResolvedPathAndFocusesTheSearchField() {
        // The focused window schedules animation frames until the sheet has settled.
        ShadowChoreographer.setPaused(true)
        try {
            checkFolderSheet()
        } finally {
            ShadowChoreographer.setPaused(false)
        }
    }

    @OptIn(androidx.compose.ui.ExperimentalComposeUiApi::class)
    private fun checkFolderSheet() {
        Robolectric.buildActivity(ComponentActivity::class.java).use { controller ->
            val activity = controller.setup().get()
            val gate = AuthGate(Prompt { _, _, _ -> fail("Unexpected prompt") }, { 0L })
            vm.actions(folder)
            activity.setContent {
                Box(Modifier.fillMaxSize()) {
                    vm.state.selection?.let { FileActions(vm, gate, it) }
                    if (vm.state.searchOpen) FileSearch(vm)
                }
            }
            fun controls(): List<SemanticsConfiguration> {
                Snapshot.sendApplyNotifications()
                repeat(20) { shadowOf(Looper.getMainLooper()).idleFor(Duration.ofMillis(32)) }
                return WindowInspector.getGlobalWindowViews().asSequence().flatMap { it.allViews }
                    .filterIsInstance<RootForTest>()
                    .flatMap { it.semanticsOwner.getAllSemanticsNodes(mergingEnabled = true) }
                    .map { it.config }.toList()
            }
            fun buttons() = controls().filter { it.contains(SemanticsActions.OnClick) }
                .flatMap { node -> node.getOrNull(SemanticsProperties.Text).orEmpty().map { it.text to node } }.toMap()
            val actions = buttons()
            controller.windowFocusChanged(true)
            listOf(R.string.open_folder, R.string.favorite, R.string.search_in_folder, R.string.rename,
                R.string.move_to, R.string.copy_name, R.string.copy_path, R.string.item_details, R.string.move_trash)
                .forEach { assertTrue(activity.getString(it) in actions) }
            assertFalse(activity.getString(R.string.copy_to) in actions)
            assertTrue(actions.getValue(activity.getString(R.string.copy_path))[SemanticsActions.OnClick].action!!.invoke())
            assertNull(vm.state.selection)
            val clip = checkNotNull(activity.getSystemService(ClipboardManager::class.java)).primaryClip
            assertEquals("videos/Trips", clip!!.getItemAt(0).text.toString())
            vm.actions(folder)
            assertTrue(buttons().getValue(activity.getString(R.string.search_in_folder))[SemanticsActions.OnClick].action!!.invoke())
            await()
            assertEquals(source, vm.state.directory)
            assertTrue(vm.state.searchOpen)
            val search = controls().single { it.contains(SemanticsActions.SetText) }
            assertEquals(search.toString(), true, search.getOrNull(SemanticsProperties.Focused))
            activity.setContentView(android.view.View(activity))
            shadowOf(Looper.getMainLooper()).idleFor(Duration.ofMillis(100))
        }
    }

    @Test fun movingDirectoryRelocatesChildFavoritesWithoutChangingSiblings() {
        listOf("Trips", "Trips/Beach/day.jpg", "Trips2/map.jpg").forEach {
            repo.toggleFavorite("pc", "videos", it, it.substringAfterLast('/'))
        }
        vm.actions(folder)
        vm.pickDestination(Organize.MOVE)
        vm.browseDestination(SharePath("videos", "Trips2"))
        await()
        vm.organize(Organize.MOVE, "Trips")
        await()
        assertEquals(setOf("Trips2/Trips", "Trips2/Trips/Beach/day.jpg", "Trips2/map.jpg"),
            repo.favorites("pc").map { it.relativePath }.toSet())
    }
}
