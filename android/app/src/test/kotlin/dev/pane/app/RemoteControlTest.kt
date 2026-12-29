package dev.pane.app

import android.media.MediaCodec
import androidx.compose.ui.text.TextRange
import androidx.compose.ui.text.input.TextFieldValue
import android.os.Looper
import androidx.lifecycle.ViewModelProvider
import androidx.lifecycle.ViewModelStore
import androidx.lifecycle.viewmodel.initializer
import androidx.lifecycle.viewmodel.viewModelFactory
import androidx.room.Room
import dev.pane.app.api.*
import dev.pane.app.auth.*
import dev.pane.app.auth.Target
import dev.pane.app.data.PaneDatabase
import dev.pane.app.data.PaneRepository
import dev.pane.app.netguard.DirectPathState
import dev.pane.app.netguard.MonitoredPath
import dev.pane.app.protocol.Wire
import dev.pane.app.protocol.exactly
import dev.pane.app.protocol.string
import dev.pane.app.remote.*
import dev.pane.app.security.DeviceIdentity
import dev.pane.app.transport.*
import dev.pane.app.ui.*
import kotlinx.coroutines.*
import mockwebserver3.Dispatcher
import mockwebserver3.MockResponse
import mockwebserver3.MockResponseBody
import mockwebserver3.MockWebServer
import mockwebserver3.RecordedRequest
import okio.Buffer
import okio.BufferedSink
import org.junit.Assert.*
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.RobolectricTestRunner
import org.robolectric.RuntimeEnvironment
import org.robolectric.Shadows.shadowOf
import org.robolectric.annotation.Config
import org.robolectric.annotation.ConscryptMode
import java.io.Closeable
import java.io.EOFException
import java.net.InetAddress
import java.time.Duration
import java.util.concurrent.CopyOnWriteArrayList
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicInteger

private const val REMOTE = "/v1/remote-desktop"
private const val DESKTOP = """{"sunshineInstalled":true,"sunshineRunning":true,"sunshinePort":47984,
    "hostAddress":"192.168.1.2","moonlightUri":"","nativeSupported":true,"nativeEnabled":true,
    "desktopOperable":true,"allowInput":true,"allowClipboard":true,"activeSession":false,"monitors":[
    {"index":0,"name":"Main","width":1920,"height":1080,"primary":true},
    {"index":1,"name":"Side","width":1280,"height":720,"x":-1280,"y":-10}]}"""
private val picture = byteArrayOf(0, 0, 0, 1, 0x65, 0x21)
private fun packet(flags: Int, pts: Long, payload: ByteArray = picture) =
    Buffer().writeInt(payload.size).writeByte(flags).writeLong(pts).write(payload).readByteArray()

private fun audioPacket(flags: Int, pts: Long, payload: ByteArray = byteArrayOf()) =
    Buffer().writeByte(flags).writeLongLe(pts).writeIntLe(payload.size).write(payload).readByteArray()

private val audioPackets = audioPacket(FLAG_AUDIO_CONFIG, 0, byteArrayOf(0x11, 0x90.toByte())) +
    audioPacket(FLAG_AUDIO_HEARTBEAT, 42) + audioPacket(FLAG_AUDIO_FRAME, 0x102030405060708L, byteArrayOf(3, 2, 1))

@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35], shadows = [ServerSocketShadow::class])
@ConscryptMode(ConscryptMode.Mode.OFF)
class RemoteControlTest {
    @Test fun audioUsesLittleEndianHeaderWithBoundedPayloadAndDistinctHeartbeats() {
        val input = audioPackets.inputStream()
        val config = RemoteAudioReader.readFrame(input)!!
        assertEquals(1, config.flags)
        assertArrayEquals(byteArrayOf(0x11, 0x90.toByte()), config.payload)
        val beat = RemoteAudioReader.readFrame(input)!!
        assertEquals(4, beat.flags)
        assertTrue(beat.payload.isEmpty())
        val frame = RemoteAudioReader.readFrame(input)!!
        assertEquals(2, frame.flags)
        assertEquals(0x102030405060708L, frame.ptsUs)
        assertArrayEquals(byteArrayOf(3, 2, 1), frame.payload)
        assertNull(RemoteAudioReader.readFrame(input))
        val large = audioPacket(FLAG_AUDIO_FRAME, 0, ByteArray(65536))
        assertEquals(65536, RemoteAudioReader.readFrame(large.inputStream())!!.payload.size)
        assertThrows(EOFException::class.java) { RemoteAudioReader.readFrame(large.copyOf(30).inputStream()) }
        for (invalid in listOf(audioPacket(FLAG_AUDIO_CONFIG, 0, byteArrayOf(0, 0)),
            audioPacket(FLAG_AUDIO_HEARTBEAT, 0, byteArrayOf(1)), audioPacket(FLAG_AUDIO_FRAME, 0),
            Buffer().writeByte(2).writeLongLe(0).writeIntLe(65537).readByteArray(),
            Buffer().writeByte(2).writeLongLe(0).writeIntLe(-1).readByteArray())) {
            assertThrows(InvalidResponse::class.java) { RemoteAudioReader.readFrame(invalid.inputStream()) }
        }
    }

    @Test fun annexBFramingPreservesFlagsTimestampAndHeartbeats() {
        val pts = 0x0102030405060708L
        val input = (packet(FLAG_KEYFRAME or FLAG_CONFIG, pts) + packet(0, pts + 1) +
            packet(0x80, -1L, byteArrayOf())).inputStream()
        val first = RemoteStreamReader.readFrame(input)!!
        assertEquals(3, first.flags)
        assertEquals(pts, first.ptsUs)
        assertArrayEquals(picture, first.payload)
        val delta = RemoteStreamReader.readFrame(input)!!
        assertEquals(0, delta.flags)
        assertEquals(pts + 1, delta.ptsUs)
        val heartbeat = RemoteStreamReader.readFrame(input)!!
        assertEquals(128, heartbeat.flags)
        assertEquals(-1L, heartbeat.ptsUs)
        assertTrue(heartbeat.payload.isEmpty())
        assertNull(RemoteStreamReader.readFrame(input))
    }

    @Test fun eofInsideHeaderOrBodyIsNeverCleanAndUnsignedLengthIsBounded() {
        val bytes = packet(1, 100)
        for (length in 1 until bytes.size) {
            assertThrows(EOFException::class.java) { RemoteStreamReader.readFrame(bytes.inputStream(0, length)) }
        }
        for (length in listOf(2_097_153, Int.MIN_VALUE, -1)) {
            assertThrows(InvalidResponse::class.java) {
                RemoteStreamReader.readFrame(Buffer().writeInt(length).inputStream())
            }
        }
        val max = packet(0, 0, ByteArray(2_097_152)).inputStream()
        assertEquals(2_097_152, RemoteStreamReader.readFrame(max)!!.payload.size)
    }

    @Test fun configDoesNotUnlockDeltasBeforeAQueuedKeyframeOrAfterDroppingAReference() {
        val gate = RemoteFrameGate()
        val queued = mutableListOf<Int>()
        fun feed(flags: Int, accepted: Boolean = true) {
            gate.feed(RemoteFrame(flags, 0L, picture)) { codecFlags ->
                if (accepted) queued.add(codecFlags)
                accepted
            }
        }
        feed(FLAG_CONFIG)
        feed(0)
        assertEquals(listOf(MediaCodec.BUFFER_FLAG_CODEC_CONFIG), queued)
        feed(FLAG_KEYFRAME)
        feed(0)
        assertEquals(listOf(MediaCodec.BUFFER_FLAG_KEY_FRAME, 0), queued.takeLast(2))
        queued.clear()
        feed(0, accepted = false)
        feed(FLAG_CONFIG)
        feed(FLAG_KEYFRAME, accepted = false)
        feed(0)
        feed(FLAG_CONFIG or FLAG_KEYFRAME)
        feed(0)
        assertEquals(listOf(MediaCodec.BUFFER_FLAG_CODEC_CONFIG, MediaCodec.BUFFER_FLAG_KEY_FRAME, 0), queued)
    }

    @Test fun fittedVideoRejectsLetterboxesOnEitherAxis() = with(RemoteTouchMath) {
        val portrait = fitRect(720, 1280, 1920, 1080)
        assertEquals(VideoRect(0f, 437.5f, 720f, 405f), portrait)
        assertNull(normalized(portrait, 300f, 437f))
        assertEquals(VideoPoint(.5f, .5f), normalized(portrait, 360f, 640f))
        val landscape = fitRect(2000, 900, 1920, 1080)
        assertEquals(VideoRect(200f, 0f, 1600f, 900f), landscape)
        assertNull(normalized(landscape, 1801f, 50f))
        assertEquals(VideoPoint(1f, 1f), normalized(landscape, 1800f, 900f))
    }

    @Test fun pinchAnchorsTheCentroidAndPanNeverExposesEmptySpace() = with(RemoteTouchMath) {
        val fit = fitRect(1600, 900, 1280, 720)
        val shifted = transform(fit, VideoTransform(), 2f, 160f, -90f)
        assertEquals(VideoPoint(.45f, .55f), normalized(videoRect(fit, shifted), 800f, 450f))
        val pinch = transform(fit, VideoTransform(), 2f, 0f, 0f, 400f, 225f)
        assertEquals(VideoPoint(.25f, .25f), normalized(videoRect(fit, pinch), 400f, 225f))
        assertEquals(VideoTransform(3f, 1600f, -900f), transform(fit, pinch, 10f, 9999f, -9999f))
        assertEquals(VideoTransform(), transform(fit, shifted, .1f, 700f, 400f))
        assertEquals(RemoteInput.Relative(512, -512), relative(20000f, -20000f))
        assertTrue(relative(20f, 0f).dx > 10 * relative(2f, 0f).dx)
    }

    @Test fun trackpadMotionUsesElapsedTimeAndDensityAndStaysOnScreen() = with(RemoteTouchMath) {
        val origin = VideoPoint(.5f, .5f)
        val one = trackpad(origin, 12f, 8f, 1f, 16, 1.6f)
        assertEquals(one, trackpad(origin, 36f, 24f, 3f, 16, 1.6f))
        val half = trackpad(origin, 6f, 4f, 1f, 8, 1.6f)
        val two = trackpad(half, 6f, 4f, 1f, 8, 1.6f)
        assertEquals(one.x, two.x, 1e-6f)
        assertEquals(one.y, two.y, 1e-6f)
        assertTrue(one.x > trackpad(origin, 12f, 8f, 1f, 50, 1.6f).x)
        val corner = trackpad(origin, -99999f, 99999f, 2f, 0, 1.6f)
        assertEquals(VideoPoint(0f, 1f), corner)
        assertEquals(VideoPoint(1f, 0f), trackpad(corner, 99999f, -99999f, 2f, 1000, 1.6f))
        val fit = fitRect(1600, 900, 1280, 720)
        assertEquals(corner, normalized(videoRect(fit, follow(fit, VideoTransform(3f), corner)), 0f, 900f))
    }

    @Test fun touchAndTrackpadShareTheAimPointAndWheelCannotSplitFromItsAnchor() = runBlocking {
        val pointer = DesktopPointer()
        assertEquals(VideoPoint(.5f, .5f), pointer.point)
        val point = VideoPoint(.2f, .8f)
        pointer.position(RemoteInput.Button("left", "click", point))
        assertEquals(point, pointer.point)
        val moved = VideoPoint(.9f, .1f)
        pointer.position(RemoteInput.Move(moved))
        for (action in listOf("click", "dblclick", "down", "up")) {
            for (button in listOf("left", "right")) {
                assertEquals(RemoteInput.Button(button, action, moved), pointer.position(RemoteInput.Button(button, action)))
            }
        }
        val queue = RemoteInputBatcher()
        repeat(63) { queue.offer(RemoteInput.Key(67)) }
        queue.offer(pointer.position(RemoteInput.Wheel(-120)))
        val batches = mutableListOf<List<RemoteInput>>()
        val job = launch { queue.sendBatches { batches.add(it) } }
        withTimeout(1000) { while (batches.size < 2) yield() }
        job.cancelAndJoin()
        assertEquals(listOf(63, 2), batches.map { it.size })
        assertEquals(RemoteInput.Move(moved), batches.last().first())
        assertEquals("mouse_wheel", batches.last().last().json().string("kind"))
        assertEquals(VideoPoint(.5f, .5f), DesktopPointer().point)
    }

    @Test fun movesWaitForBatchButButtonsAndKeysFlushInOrderWithAtMost64Events() = runBlocking {
        val queue = RemoteInputBatcher()
        val batches = mutableListOf<List<RemoteInput>>()
        val sender = launch(start = CoroutineStart.UNDISPATCHED) { queue.sendBatches { batches.add(it) } }
        queue.offer(RemoteInput.Move(VideoPoint(0f, 0f)))
        queue.offer(RemoteInput.Move(VideoPoint(.5f, 1f)))
        queue.offer(RemoteInput.Relative(12, -4))
        queue.offer(RemoteInput.Relative(-4, 3))
        yield()
        assertTrue(batches.isEmpty())
        queue.offer(RemoteInput.Button("left", "click"))
        repeat(65) { queue.offer(RemoteInput.Key(67)) }
        withTimeout(1000L) { while (batches.size < 2) yield() }
        assertEquals(listOf(64, 4), batches.map { it.size })
        assertEquals(RemoteInput.Move(VideoPoint(.5f, 1f)), batches[0][0])
        assertEquals(RemoteInput.Relative(8, -1), batches[0][1])
        assertEquals(RemoteInput.Button("left", "click"), batches[0][2])
        queue.offer(RemoteInput.Relative(1, 1))
        withTimeout(1000L) { while (batches.size < 3) delay(1) }
        assertEquals(listOf(RemoteInput.Relative(1, 1)), batches.last())
        sender.cancelAndJoin()
    }

    @Test fun backToBackUrgentEventsDuringMoveCoalescingNeverTriggerAnEarlyKeepalive() {
        val main = shadowOf(Looper.getMainLooper())
        val down = RemoteInput.Button("left", "down")
        val move = RemoteInput.Move(VideoPoint(.5f, .5f))
        val text = RemoteInput.Text("hello")
        val enter = RemoteInput.Key(13)
        for ((leaseMs, held) in listOf(0 to false, 4000 to false, 4000 to true)) {
            val mode = "leaseMs=$leaseMs held=$held"
            val queue = RemoteInputBatcher(android.os.SystemClock::elapsedRealtimeNanos)
            val batches = mutableListOf<List<RemoteInput>>()
            // Queue resumptions on the paused main looper so both urgent offers
            // happen before the receiver resumes from the 12 ms move wait.
            val sender = CoroutineScope(Dispatchers.Main).launch {
                queue.sendBatches(leaseMs) { batches.add(it) }
            }
            try {
                main.idle()
                if (held) {
                    queue.offer(down)
                    main.idle()
                    assertEquals(mode, listOf(listOf(down)), batches)
                    batches.clear()
                    main.idleFor(Duration.ofMillis(1000))
                }
                queue.offer(move)
                main.idle()
                assertTrue(mode, batches.isEmpty())
                queue.offer(text)
                queue.offer(enter)
                main.idle()
                val expected = mutableListOf(listOf(move, text, enter))
                assertEquals(mode, expected, batches)
                main.idleFor(Duration.ofMillis(1999))
                assertEquals(mode, expected, batches)
                main.idleFor(Duration.ofMillis(1))
                if (held) expected.add(emptyList())
                assertEquals(mode, expected, batches)
            } finally {
                sender.cancel()
                main.idle()
            }
        }
    }

    @Test fun optionalFieldsAreAbsentAndTextLimitsUseUtf16() {
        RemoteInput.Button("left", "down").json().exactly("kind", "button", "action")
        RemoteInput.Button("middle", "dblclick", VideoPoint(0f, 1f)).json().exactly("kind", "button", "action", "x", "y")
        RemoteInput.Key(8).json().exactly("kind", "vk", "action")
        RemoteInput.Key(67, setOf("ctrl")).json().exactly("kind", "vk", "action", "modifiers")
        RemoteInput.Wheel(-120).json().exactly("kind", "dx", "dy")
        RemoteInput.Text("😀".repeat(256)).json().exactly("kind", "text")
        assertThrows(IllegalArgumentException::class.java) { RemoteInput.Text("😀".repeat(256) + "a") }
    }

    @Test fun fastDragsSplitWithoutLostMovementAcrossBatchesAndWheelIsBounded() = runBlocking {
        val batcher = RemoteInputBatcher()
        val deltas = List(201) { RemoteInput.Relative(512, -41) } + List(9) { RemoteInput.Relative(3, -500) }
        deltas.forEach { assertTrue(batcher.offer(it)) }
        assertTrue(batcher.offer(RemoteInput.Wheel(Int.MIN_VALUE, Int.MAX_VALUE)))
        val batches = mutableListOf<List<RemoteInput>>()
        val sender = launch { batcher.sendBatches { batches.add(it) } }
        withTimeout(1000L) { while (batches.lastOrNull()?.lastOrNull() !is RemoteInput.Wheel) yield() }
        sender.cancelAndJoin()
        assertTrue(batches.size > 1 && batches.all { it.size in 1..64 })
        val moves = batches.flatten().filterIsInstance<RemoteInput.Relative>()
        assertTrue(moves.all { it.dx in -2000..2000 && it.dy in -2000..2000 })
        assertEquals(deltas.sumOf { it.dx }, moves.sumOf { it.dx })
        assertEquals(deltas.sumOf { it.dy }, moves.sumOf { it.dy })
        assertThrows(IllegalArgumentException::class.java) { RemoteInput.Relative(-2001, 0) }
        val wheel = batches.last().last().json()
        assertEquals(2400, wheel["dx"].asInt)
        assertEquals(-2400, wheel["dy"].asInt)
    }

    private fun await(condition: () -> Boolean) {
        val main = shadowOf(Looper.getMainLooper())
        repeat(800) {
            main.idleFor(Duration.ofMillis(20))
            if (condition()) return
            Thread.sleep(10)
        }
        fail("Timed out waiting for remote desktop")
    }

    private class Sink : RemoteFrameSink {
        val received = CopyOnWriteArrayList<RemoteFrame>()
        val closed = AtomicInteger()
        override fun submit(frame: RemoteFrame) { received.add(frame) }
        override fun close() { closed.incrementAndGet() }
    }

    private class AudioSink : RemoteAudioSink {
        val received = CopyOnWriteArrayList<RemoteFrame>()
        val closed = AtomicInteger()
        var gain = 1f
        var fail = false
        override fun submit(frame: RemoteFrame) {
            check(!fail)
            received.add(frame)
        }
        override fun setMuted(muted: Boolean) { gain = if (muted) 0f else 1f }
        override fun close() { closed.incrementAndGet() }
    }

    private inner class Fixture : Closeable {
        val app = RuntimeEnvironment.getApplication()
        private val db = Room.inMemoryDatabaseBuilder(app, PaneDatabase::class.java).allowMainThreadQueries().build()
        private val repo = PaneRepository(db, testProtector())
        private val store = ViewModelStore()
        private val host = DeviceIdentity.generate()
        private val server = MockWebServer()
        private val unblock = CountDownLatch(1)
        var replacementFrames = false
        val detached = CountDownLatch(1)
        val recreated = CountDownLatch(1)
        val nextKeyframe = CountDownLatch(1)
        private val pc = Computer("paired", "PC", false)
        val requests = CopyOnWriteArrayList<RecordedRequest>()
        val prompts = mutableListOf<Pair<Target?, Policy>>()
        var approve = true
        val gate = AuthGate(Prompt { target, policy, result ->
            prompts.add(target to policy)
            result(approve)
        }, { 10L }, openPolicy = Policy.STRONG_OR_CREDENTIAL, requireUnlock = false)
        @Volatile var status = DESKTOP
        val audio = AudioSink()
        lateinit var outputFailed: () -> Unit
        @Volatile var grantAudio = false
        fun enableAudio(supported: Boolean = true, allowed: Boolean = true) {
            status = DESKTOP.dropLast(1) + ""","audioSupported":$supported,"allowAudio":$allowed}"""
            grantAudio = true
        }
        @Volatile var leaseMs: Int? = null
        @Volatile var viewOnly = false
        @Volatile var denial: Pair<String, MockResponse>? = null
        lateinit var vm: LanViewModel
        lateinit var report: (DirectPathState) -> Unit
        private var connections = 0

        init {
            repo.paired(pc.id, pc.name, host.pin, "192.168.1.2:44771", ByteArray(32) { 7 })
            server.useHttps(serverTls(host, repo.identity))
            server.requireClientAuth()
            server.start(InetAddress.getByName("127.0.0.1"), 0)
            server.serveMovie()
            val normal = server.dispatcher
            server.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    if (!request.target.startsWith(REMOTE)) return normal.dispatch(request)
                    requests.add(request)
                    val route = request.target.removePrefix(REMOTE).substringBefore('?')
                    denial?.let { if (it.first == route) return it.second }
                    val response = MockResponse.Builder()
                    return when (route) {
                        "" -> response.body(status).build()
                        "/session" -> {
                            val index = request.json().number("monitorIndex")
                            val lease = leaseMs?.let { ""","holdLeaseMs":$it""" }.orEmpty()
                            val audio = if (grantAudio) ""","allowAudio":true""" else ""
                            response.body("""{"sessionId":"sid-$index","monitorIndex":$index,"sourceWidth":1920,
                                "sourceHeight":1080,"streamWidth":1280,"streamHeight":720,"fps":30,
                                "encoder":"libx264","allowInput":${!viewOnly},"allowClipboard":${!viewOnly}$lease$audio}""").build()
                        }
                        "/audio" -> response.body(object : MockResponseBody {
                            override val contentLength = -1L
                            override fun writeTo(sink: BufferedSink) {
                                sink.write(audioPackets).flush()
                                unblock.await(15, TimeUnit.SECONDS)
                            }
                        }).build()
                        "/stream" -> response.body(object : MockResponseBody {
                            private val first = packet(FLAG_KEYFRAME, 1234)
                            override val contentLength = if (replacementFrames) -1L else first.size.toLong() + 13
                            override fun writeTo(sink: BufferedSink) {
                                sink.write(first).flush()
                                if (replacementFrames) {
                                    detached.await(6, TimeUnit.SECONDS)
                                    sink.write(packet(FLAG_KEYFRAME, 2000)).flush()
                                    recreated.await(6, TimeUnit.SECONDS)
                                    sink.write(packet(0, 3000)).flush()
                                    nextKeyframe.await(6, TimeUnit.SECONDS)
                                    sink.write(packet(FLAG_KEYFRAME, 4000)).flush()
                                }
                                // An open body forces the client to cancel its HTTP/2 read before it can stop.
                                unblock.await(15, TimeUnit.SECONDS)
                                sink.write(packet(0, 0, byteArrayOf()))
                            }
                        }).build()
                        "/input", "/stop" -> response.code(204).build()
                        "/clipboard" -> if (request.method == "POST") response.code(204).build()
                            else response.body("""{"text":"from PC 你好"}""").build()
                        else -> response.code(404).build()
                    }
                }
            }
        }

        fun connect() {
            val factory = viewModelFactory {
                initializer {
                    LanViewModel(app, { repo }) { _, notify ->
                        connections++
                        report = notify
                        object : MonitoredPath {
                            override val guard = loopbackGuard(server.port)
                            override fun close() = guard.close()
                        }
                    }
                }
            }
            vm = ViewModelProvider.create(store, factory)[LanViewModel::class]
            vm.audioFactory = { outputFailed = it; audio }
            await { vm.state.computers.isNotEmpty() }
            vm.connect(pc, "")
            await { vm.state.available && !vm.state.busy }
            load()
        }

        fun load() {
            vm.loadRemoteDesktop()
            await { !vm.state.remoteDesktopLoading }
            assertNotNull(vm.state.remoteDesktop)
        }

        fun start() {
            vm.startRemoteControl(gate, 0, RemoteQuality.BALANCED)
            await { vm.state.remoteSession != null }
            assertEquals(Screen.REMOTE_DESKTOP, vm.state.screen)
        }

        fun display(): Sink {
            val sink = Sink()
            assertNotNull(vm.displayRemote(vm.state.remoteSession!!) { sink })
            await { sink.received.isNotEmpty() }
            return sink
        }

        fun count(route: String) = requests.count { it.target.substringBefore('?') == REMOTE + route }

        fun assertCanAutoReconnect() {
            assertEquals(Connection.VERIFIED, vm.state.connection)
            assertTrue(vm.isConnected(pc.id))
            vm.rememberAutoConnect(true)
            val before = connections
            report(DirectPathState.OFFLINE)
            await { connections > before && vm.state.available && !vm.state.busy }
            assertEquals(Screen.SHARES, vm.state.screen)
        }

        fun clipboard(push: String?): String? {
            var result: String? = null
            var completed = false
            vm.remoteClipboard(push) { result = it; completed = true }
            await { completed }
            return result
        }

        fun api() = PaneLanApi(BusinessClient(pc.id, DirectClient(loopbackGuard(server.port), repo.identity, host.pin)) {})

        override fun close() {
            store.clear()
            detached.countDown()
            recreated.countDown()
            nextKeyframe.countDown()
            unblock.countDown()
            server.close()
            db.close()
        }
    }

    private fun RecordedRequest.json() = Wire.parse(body!!.toByteArray()).asJsonObject

    private fun Fixture.inputs() = requests.filter { it.target == "$REMOTE/input" }.map { it.json() }

    private fun advanceMain(millis: Long) {
        shadowOf(Looper.getMainLooper()).idleFor(Duration.ofMillis(millis))
        Thread.sleep(50)
        shadowOf(Looper.getMainLooper()).idle()
    }

    @Test fun unsupportedAndUnnegotiatedLeasesNeverSendEmptyBatches() {
        for (supported in listOf(false, true)) Fixture().use { f ->
            f.status = DESKTOP.replaceFirst("{", """{"holdLeaseSupported":$supported,""")
            f.connect()
            f.start()
            val options = f.requests.single { it.target == "$REMOTE/session" }.json()
            assertEquals(supported, options.has("holdLeaseMs"))
            assertEquals(0, f.vm.state.remoteSession!!.holdLeaseMs)
            f.vm.remoteInput(RemoteInput.Button("left", "down"))
            await { f.count("/input") == 1 }
            advanceMain(100)
            advanceMain(6000)
            assertEquals(1, f.count("/input"))
            f.vm.back()
            await { f.count("/stop") == 1 }
        }
    }

    @Test fun negotiatedLeaseRenewsMixedHoldsAndStopsOnReleaseOrExit() = Fixture().use { f ->
        f.status = DESKTOP.replaceFirst("{", """{"holdLeaseSupported":true,""")
        f.leaseMs = 4000
        f.connect()
        f.start()
        assertEquals(4000, f.requests.single { it.target == "$REMOTE/session" }.json()["holdLeaseMs"].asInt)
        assertEquals(4000, f.vm.state.remoteSession!!.holdLeaseMs)
        f.vm.remoteInput(RemoteInput.Button("left", "down"))
        await { f.inputs().size == 1 }
        advanceMain(100)
        advanceMain(1100)
        f.vm.remoteInput(RemoteInput.Move(VideoPoint(.6f, .1f)))
        await { f.inputs().size == 2 }
        advanceMain(100)
        advanceMain(1100)
        assertEquals(2, f.inputs().size)
        await { f.inputs().size >= 4 }
        val renewal = Wire.parse("""{"sessionId":"sid-0","events":[],"keepalive":true}""".toByteArray())
        assertEquals(listOf(renewal, renewal), f.inputs().drop(2))
        f.vm.remoteInput(RemoteInput.Key(17, action = "down"))
        f.vm.remoteInput(RemoteInput.Button("left", "up"))
        f.vm.remoteInput(RemoteInput.Key(67, setOf("ctrl")))
        await { f.inputs().count { it == renewal } == 3 }
        f.vm.remoteInput(RemoteInput.Key(17, action = "up"))
        await { f.inputs().last().getAsJsonArray("events").lastOrNull()?.asJsonObject?.get("action")?.asString == "up" }
        advanceMain(100)
        advanceMain(5000)
        assertEquals(3, f.inputs().count { it == renewal })
        f.vm.remoteInput(RemoteInput.Key(16, action = "down"))
        await { f.inputs().count { it == renewal } == 4 }
        f.vm.back()
        await { f.count("/stop") == 1 }
        advanceMain(5000)
        assertEquals(4, f.inputs().count { it == renewal })
    }

    @Test fun deniedRenewalDowngradesInputAndCancelsTimer() = Fixture().use { f ->
        f.status = DESKTOP.replaceFirst("{", """{"holdLeaseSupported":true,""")
        f.leaseMs = 1000
        f.connect()
        f.start()
        f.vm.remoteInput(RemoteInput.Key(17, action = "down"))
        await { f.count("/input") == 1 }
        f.denial = "/input" to MockResponse.Builder().code(403).body("remote_input_disabled").build()
        await { f.vm.state.remoteSession?.allowInput == false }
        advanceMain(5000)
        assertEquals(2, f.count("/input"))
        assertTrue(f.inputs().last()["keepalive"].asBoolean)
        assertEquals("from PC 你好", f.clipboard(null))
        f.vm.back()
        await { f.count("/stop") == 1 }
    }

    @Test fun legacyStatusDefaultsToUnsupportedAndExtendedStatusDecodesSignedMonitorOrigins() = Fixture().use { f ->
        f.status = """{"sunshineInstalled":true,"sunshineRunning":false,"hostAddress":"192.168.1.2"}"""
        f.connect()
        assertEquals(RemoteDesktop(sunshineInstalled = true, hostAddress = "192.168.1.2"), f.vm.state.remoteDesktop)
        f.vm.startRemoteControl(f.gate, 0, RemoteQuality.BALANCED)
        assertTrue(f.prompts.isEmpty())
        f.status = DESKTOP
        f.load()
        val info = f.vm.state.remoteDesktop!!
        assertTrue(info.nativeReady && info.allowInput && info.allowClipboard && info.sunshineRunning)
        assertFalse(info.activeSession)
        assertEquals(0, info.defaultMonitor)
        assertEquals(RemoteMonitor(1, "Side", 1280, 720, -1280, -10), info.monitors.last())
    }

    @Test fun audioRequiresBothStatusFlagsAndAnExplicitSessionGrant() {
        for ((supported, allowed) in listOf(false to true, true to false, true to true)) Fixture().use { f ->
            f.enableAudio(supported, allowed)
            f.grantAudio = false
            f.connect()
            f.start()
            val body = f.requests.single { it.target == "$REMOTE/session" }.json()
            if (supported && allowed) assertTrue(body["enableAudio"].asBoolean)
            else assertFalse(body.has("enableAudio"))
            assertFalse(f.vm.state.remoteSession!!.allowAudio)
            assertEquals(0, f.count("/audio"))
            f.vm.back()
            await { f.count("/stop") == 1 }
        }
    }

    @Test fun muteNeverReattachesAndLeavingSynchronouslyClosesAudioWhileReadIsBlocked() {
        for (background in listOf(false, true)) Fixture().use { f ->
            f.enableAudio()
            f.connect()
            f.start()
            val video = f.display()
            await { f.audio.received.size == 2 }
            assertEquals(listOf(FLAG_AUDIO_CONFIG, FLAG_AUDIO_FRAME), f.audio.received.map { it.flags })
            assertEquals("GET", f.requests.single { it.target == "$REMOTE/audio?sessionId=sid-0" }.method)
            f.vm.toggleRemoteMute()
            assertEquals(0f, f.audio.gain)
            f.vm.toggleRemoteMute()
            assertEquals(1f, f.audio.gain)
            assertEquals(1, f.count("/audio"))
            assertEquals(0, video.closed.get())
            if (background) f.vm.background() else f.vm.back()
            assertEquals(1, f.audio.closed.get())
            await { f.count("/stop") == 1 && video.closed.get() == 1 }
            assertEquals(1, f.audio.closed.get())
        }
    }

    @Test fun asynchronousOutputFailureDuringSilenceDowngradesTheLiveSession() = Fixture().use { f ->
        f.enableAudio()
        f.connect()
        f.start()
        val video = f.display()
        await { f.audio.received.size == 2 }
        f.outputFailed()
        await { f.vm.state.remoteSession?.allowAudio == false }
        assertEquals(1, f.audio.closed.get())
        assertEquals(0, video.closed.get())
        assertEquals(1, f.count("/stream"))
        assertEquals(0, f.count("/stop"))
        f.vm.back()
        await { f.count("/stop") == 1 }
    }

    @Test fun bareAudioDenialRejectsTheRouteAndClosesTheRemoteSession() = Fixture().use { f ->
        f.enableAudio()
        f.denial = "/audio" to MockResponse.Builder().code(403).build()
        f.connect()
        // The refusal can arrive before the UI has observed the initial session.
        f.vm.startRemoteControl(f.gate, 0, RemoteQuality.BALANCED)
        await { f.vm.state.connection == Connection.UNVERIFIED && f.count("/stop") == 1 }
        assertEquals("GET", f.requests.single { it.target == "$REMOTE/audio?sessionId=sid-0" }.method)
        assertEquals(R.string.route_refused, f.vm.state.message?.id)
        assertNull(f.vm.state.remoteSession)
        assertEquals(1, f.audio.closed.get())
    }

    @Test fun optionalAudioFailuresNeverStopVideoInputOrThePairedRoute() {
        for ((status, code) in listOf(403 to """{"code":"remote_audio_disabled"}""",
            403 to "remote_audio_disabled", 404 to "", 409 to "audio_attached",
            503 to "audio_unavailable", 200 to "", 200 to "codec")) Fixture().use { f ->
            f.enableAudio()
            if (code == "codec") f.audio.fail = true
            else f.denial = "/audio" to MockResponse.Builder().code(status).body(code).build()
            f.connect()
            f.start()
            val video = f.display()
            await { f.vm.state.remoteSession?.allowAudio == false }
            assertEquals(1, f.count("/audio"))
            assertEquals(1, f.audio.closed.get())
            assertEquals(0, video.closed.get())
            assertEquals(0, f.count("/stop"))
            assertTrue(f.vm.state.remoteSession!!.allowInput)
            assertEquals(Connection.VERIFIED, f.vm.state.connection)
            assertEquals("from PC 你好", f.clipboard(null))
            f.vm.back()
            await { f.count("/stop") == 1 }
        }
    }

    @Test fun authorizationIsStrongSingleUseAndBoundToTheRequestedMonitorAndPreset() = Fixture().use { f ->
        f.connect()
        f.approve = false
        f.vm.startRemoteControl(f.gate, 0, RemoteQuality.BALANCED)
        assertEquals(OperationType.REMOTE_CONTROL, f.prompts.single().first!!.operationType)
        assertEquals(Policy.STRONG, f.prompts.single().second)
        assertEquals(R.string.verification_stopped, f.vm.state.remoteDesktopError?.id)
        f.approve = true
        f.api().use { api ->
            var token: OperationAuthToken? = null
            f.gate.authorize(api.remoteTarget(0, RemoteQuality.BALANCED)) { token = it }
            assertThrows(IllegalStateException::class.java) {
                api.startRemoteControl(1, RemoteQuality.SMOOTH, f.gate, token!!)
            }
            assertThrows(IllegalStateException::class.java) {
                api.startRemoteControl(0, RemoteQuality.BALANCED, f.gate, token!!)
            }
        }
        assertEquals(0, f.count("/session"))
    }

    @Test fun pinnedSessionStreamsInputAndClipboardThenBackCancelsBlockedReadAndStops() = Fixture().use { f ->
        f.connect()
        f.vm.open(f.vm.state.shares.single(), "folder")
        await { !f.vm.state.busy }
        f.start()
        val sink = f.display()
        assertArrayEquals(picture, sink.received.single().payload)
        assertEquals(1234L, sink.received.single().ptsUs)
        assertEquals("libx264", f.vm.state.remoteSession!!.encoder)
        val start = f.requests.first { it.target == "$REMOTE/session" }
        assertEquals("POST", start.method)
        assertEquals(Wire.parse("""{"monitorIndex":0,"maxWidth":1280,"fps":30,"bitrateKbps":4000}""".toByteArray()), start.json())
        f.vm.remoteInput(RemoteInput.Move(VideoPoint(.5f, .5f)))
        f.vm.remoteInput(RemoteInput.Button("left", "click"))
        f.vm.remoteInput(RemoteInput.Key(67, setOf("ctrl")))
        f.vm.remoteInput(RemoteInput.Text("你好"))
        // Main.immediate may flush the click before the key and text are submitted.
        fun inputs() = f.requests.filter { it.target == "$REMOTE/input" }.map { it.json() }
        await { inputs().sumOf { it.getAsJsonArray("events").size() } == 4 }
        val posts = inputs()
        val events = posts.flatMap { post ->
            post.exactly("sessionId", "events")
            assertEquals("sid-0", post.string("sessionId"))
            assertFalse(post.toString().contains("null"))
            post.getAsJsonArray("events")
        }
        assertEquals(listOf("mouse_move", "mouse_button", "key", "text"), events.map { it.asJsonObject.string("kind") })
        events[1].asJsonObject.exactly("kind", "action", "button")
        assertEquals("ctrl", events[2].asJsonObject.getAsJsonArray("modifiers")[0].asString)
        var pulled: String? = null
        f.vm.remoteClipboard(null) { pulled = it }
        await { pulled != null }
        assertEquals("from PC 你好", pulled)
        var pushed = false
        f.vm.remoteClipboard("phone") { pushed = it == "phone" }
        await { pushed }
        f.vm.back()
        await { sink.closed.get() == 1 && f.count("/stop") == 1 }
        assertEquals(Screen.FOLDER, f.vm.state.screen)
        assertEquals("folder", f.vm.state.path)
        val commands = f.requests.drop(1).map { it.method + " " + it.target.removePrefix(REMOTE) }
        assertEquals(listOf("POST /session", "GET /stream?sessionId=sid-0") + List(posts.size) { "POST /input" } +
            listOf("GET /clipboard?sessionId=sid-0", "POST /clipboard", "POST /stop"), commands)
        val push = f.requests.first { it.target == "$REMOTE/clipboard" }.json()
        push.exactly("sessionId", "text")
        assertEquals("phone", push.string("text"))
        assertEquals("sid-0", f.requests.last().json().string("sessionId"))
    }

    @Test fun viewOnlySuppressesInputAndClipboardAndBackgroundClosesStream() = Fixture().use { f ->
        f.viewOnly = true
        f.connect()
        f.start()
        val sink = f.display()
        f.vm.remoteInput(RemoteInput.Key(67))
        f.vm.remoteClipboard("denied") { fail("Clipboard was allowed") }
        f.vm.background()
        await { sink.closed.get() == 1 && f.count("/stop") == 1 }
        assertEquals(Screen.SHARES, f.vm.state.screen)
        f.vm.foreground()
        assertNull(f.vm.state.remoteSession)
        assertEquals(0, f.count("/input"))
        assertEquals(0, f.count("/clipboard"))
        assertEquals(1, f.count("/stream"))
    }

    @Test fun pathDisconnectCancelsStreamWithoutReopeningIt() = Fixture().use { f ->
        f.connect()
        f.start()
        val sink = f.display()
        f.report(DirectPathState.PAUSED_NETWORK_CHANGE)
        await { sink.closed.get() == 1 && f.vm.state.remoteSession == null }
        assertEquals(1, f.count("/stream"))
        assertNotEquals(Screen.REMOTE_DESKTOP, f.vm.state.screen)
    }

    @Test fun changingMonitorStopsAndReauthorizesBeforeAnotherSession() = Fixture().use { f ->
        f.connect()
        f.start()
        val sink = f.display()
        f.vm.startRemoteControl(f.gate, 1, RemoteQuality.SMOOTH)
        await { f.vm.state.remoteSession?.monitorIndex == 1 }
        assertEquals(2, f.prompts.size)
        assertEquals(1, sink.closed.get())
        assertEquals(listOf("$REMOTE/stop", "$REMOTE/session"), f.requests.takeLast(2).map { it.target })
        val newRequest = f.requests.last().json()
        assertEquals(60L, newRequest.number("fps"))
        assertEquals(1920L, newRequest.number("maxWidth"))
        f.vm.back()
        await { f.count("/stop") == 2 }
    }

    @Test fun displayBindingRefreshesOnTopologyConflictAndRequiresAnotherChoice() = Fixture().use { f ->
        f.status = DESKTOP.replace("\"Main\"", "\"Main\",\"displayId\":\"display-A\"")
        f.connect()
        assertEquals("display-A", f.vm.state.remoteDesktop!!.monitors.first().displayId)
        f.status = f.status.replace("display-A", "display-B")
        f.denial = "/session" to MockResponse.Builder().code(409).body("""{"code":"monitor_changed"}""").build()
        f.vm.startRemoteControl(f.gate, 0, RemoteQuality.BALANCED)
        await { f.vm.state.remoteDesktop?.monitors?.firstOrNull()?.displayId == "display-B" }
        assertEquals("display-A", f.requests.single { it.target.endsWith("/session") }.json().string("displayId"))
        assertEquals(R.string.remote_layout_changed, f.vm.state.message?.id)
        assertEquals(0, f.count("/stream"))
        assertTrue(f.vm.isConnected("paired"))
        assertEquals(1, f.prompts.size)
        f.denial = null
        f.start()
        assertEquals("display-B", f.requests.last().json().string("displayId"))
        assertEquals(2, f.prompts.size)
    }

    @Test fun blankDisplayIdIsOmittedForLegacySessions() = Fixture().use { f ->
        f.status = DESKTOP.replace("\"Main\"", "\"Main\",\"displayId\":\"  \"")
        f.connect()
        f.start()
        assertFalse(f.requests.last().json().has("displayId"))
    }

    @Test fun desktopUnavailableAndStreamDisabledReturnToBrowserWithoutRevokingPairing() = Fixture().use { f ->
        f.connect()
        f.denial = "/session" to MockResponse.Builder().code(409).body("""{"code":"desktop_unavailable"}""").build()
        f.vm.startRemoteControl(f.gate, 0, RemoteQuality.BALANCED)
        await { f.vm.state.screen == Screen.SHARES }
        assertEquals(R.string.remote_locked, f.vm.state.message?.id)
        assertTrue(f.vm.state.available)
        f.denial = "/session" to MockResponse.Builder().code(503).body("""{"code":"ffmpeg_unavailable"}""").build()
        f.vm.startRemoteControl(f.gate, 0, RemoteQuality.BALANCED)
        await { f.vm.state.screen == Screen.SHARES }
        assertEquals(R.string.remote_ended, f.vm.state.message?.id)
        assertTrue(f.vm.state.available)
        f.denial = "/stream" to MockResponse.Builder().code(403).body("""{"error":"remote_control_disabled"}""").build()
        f.start()
        val sink = Sink()
        f.vm.displayRemote(f.vm.state.remoteSession!!) { fail("No keyframe was received"); sink }
        await { f.count("/stop") == 1 }
        assertEquals(0, sink.closed.get())
        assertEquals(Screen.SHARES, f.vm.state.screen)
        assertEquals(R.string.remote_disabled, f.vm.state.message?.id)
        f.assertCanAutoReconnect()
    }

    @Test fun inputRevocationDropsQueuedEventsAndKeepsVideoClipboardAndReconnect() = Fixture().use { f ->
        f.connect()
        f.start()
        val sink = f.display()
        val session = checkNotNull(f.vm.state.remoteSession)
        f.denial = "/input" to MockResponse.Builder().code(403).body("""{"code":"remote_input_disabled"}""").build()
        f.vm.remoteInput(RemoteInput.Key(67))
        f.vm.remoteInput(RemoteInput.Key(68))
        await { f.vm.state.remoteSession?.allowInput == false }
        assertEquals(session.copy(allowInput = false), f.vm.state.remoteSession)
        assertFalse(checkNotNull(f.vm.state.remoteDesktop).allowInput)
        assertEquals(Screen.REMOTE_DESKTOP, f.vm.state.screen)
        f.vm.remoteInput(RemoteInput.Key(69))
        assertEquals("from PC 你好", f.clipboard(null))
        assertEquals(1, f.count("/input"))
        assertEquals(1, f.count("/stream"))
        assertEquals(0, f.count("/stop"))
        assertEquals(0, sink.closed.get())
        f.vm.back()
        await { f.count("/stop") == 1 && sink.closed.get() == 1 }
        f.assertCanAutoReconnect()
    }

    @Test fun clipboardPermissionDenialsAreLocalToPullAndPushAndDoNotSuppressReconnect() = Fixture().use { f ->
        f.connect()
        f.start()
        val sink = f.display()
        f.denial = "/clipboard" to MockResponse.Builder().code(403).body("""{"code":"remote_clipboard_disabled"}""").build()
        assertNull(f.clipboard(null))
        assertNull(f.clipboard("phone"))
        assertEquals(2, f.count("/clipboard"))
        assertEquals(Screen.REMOTE_DESKTOP, f.vm.state.screen)
        assertEquals(Connection.VERIFIED, f.vm.state.connection)
        f.vm.remoteInput(RemoteInput.Key(67))
        await { f.count("/input") == 1 }
        f.denial = null
        assertEquals("retry", f.clipboard("retry"))
        assertEquals(0, sink.closed.get())
        assertEquals(0, f.count("/stop"))
        f.vm.back()
        await { f.count("/stop") == 1 && sink.closed.get() == 1 }
        f.assertCanAutoReconnect()
    }

    @Test fun bareClipboardDenialStillRejectsTheRoute() = Fixture().use { f ->
        f.connect()
        f.start()
        val sink = f.display()
        f.denial = "/clipboard" to MockResponse.Builder().code(403).build()
        f.vm.remoteClipboard(null) { fail("Bare denial was treated as a clipboard error") }
        await { f.vm.state.connection == Connection.UNVERIFIED && sink.closed.get() == 1 }
        assertEquals(R.string.route_refused, f.vm.state.message?.id)
    }

    @Test fun disabledDuringInputImmediatelyCancelsVideoAndStops() = Fixture().use { f ->
        f.connect()
        f.start()
        val sink = f.display()
        f.denial = "/input" to MockResponse.Builder().code(403).body("remote_control_disabled\n").build()
        f.vm.remoteInput(RemoteInput.Key(27))
        await { sink.closed.get() == 1 && f.count("/stop") == 1 }
        assertEquals(R.string.remote_disabled, f.vm.state.message?.id)
        assertTrue(f.vm.state.available)
    }

    @Test fun escapedClipboardAndInputFitTheRemoteBodyLimitAndBadClipboardNeverLeavesPhone() = Fixture().use { f ->
        f.connect()
        f.start()
        val sink = f.display()
        val escaped = "\n".repeat(65_536)
        assertEquals(escaped, f.clipboard(escaped))
        val request = f.requests.single { it.target == "$REMOTE/clipboard" }
        assertTrue(request.body!!.size > 65_536)
        assertEquals(escaped, request.json().string("text"))
        assertNull(f.clipboard("a".repeat(65_537)))
        assertNull(f.clipboard("é".repeat(32_769)))
        assertNull(f.clipboard("a\u0000b"))
        assertEquals(1, f.count("/clipboard"))
        assertEquals("from PC 你好", f.clipboard(null))
        assertEquals(0, sink.closed.get())
        assertEquals(Screen.REMOTE_DESKTOP, f.vm.state.screen)
        f.api().use { api ->
            api.remoteInput("sid-0", List(64) { RemoteInput.Text("\u0001".repeat(512)) })
        }
        val input = f.requests.single { it.target == "$REMOTE/input" }
        assertTrue(input.body!!.size > 65_536)
        assertEquals(64, input.json().getAsJsonArray("events").size())
        f.vm.back()
        await { f.count("/stop") == 1 }
    }

    @Test fun forbiddenShortcutInvalidVirtualKeysAndNulTextStayLocalWhileValidInputContinues() = Fixture().use { f ->
        f.connect()
        f.start()
        val sink = f.display()
        val sticky = setOf("ctrl", "alt", "shift")
        assertNull(RemoteInput.Key.tapOrNull(46, sticky))
        assertThrows(IllegalArgumentException::class.java) { RemoteInput.Key(46, sticky) }
        for (vk in listOf(0, 255)) {
            assertNull(RemoteInput.Key.tapOrNull(vk, emptySet()))
            assertThrows(IllegalArgumentException::class.java) { RemoteInput.Key(vk) }
        }
        assertNotNull(RemoteInput.Key.tapOrNull(254, emptySet()))
        for (invalid in listOf("hello\u0000world", "😀".repeat(256) + "x")) {
            assertFalse(RemoteInput.Text.allowed(invalid))
            assertThrows(IllegalArgumentException::class.java) { RemoteInput.Text(invalid) }
        }
        f.vm.remoteInput(checkNotNull(RemoteInput.Key.tapOrNull(46, emptySet())))
        await { f.count("/input") == 1 }
        val key = f.requests.single { it.target == "$REMOTE/input" }.json().getAsJsonArray("events").single().asJsonObject
        assertEquals(46, key["vk"].asInt)
        assertFalse(key.has("modifiers"))
        assertEquals("from PC 你好", f.clipboard(null))
        assertEquals(0, sink.closed.get())
        assertEquals(Screen.REMOTE_DESKTOP, f.vm.state.screen)
        f.vm.back()
        await { f.count("/stop") == 1 }
    }

    @Test fun replacingTheSurfaceKeepsOneGetAndWaitsForTheNextKeyframe() = Fixture().use { f ->
        f.connect()
        f.start()
        f.replacementFrames = true
        val session = checkNotNull(f.vm.state.remoteSession)
        val original = Sink()
        val replacement = Sink()
        val handle = checkNotNull(f.vm.displayRemote(session) { original })
        await { original.received.size == 1 }
        val bytes = checkNotNull(f.vm.remoteCounters()).second
        val packetSize = bytes.get()
        handle.close()
        assertEquals(1, original.closed.get())
        f.detached.countDown()
        await { bytes.get() == 2 * packetSize }
        val factories = AtomicInteger()
        val next = checkNotNull(f.vm.displayRemote(session) { factories.incrementAndGet(); replacement })
        handle.close()
        f.recreated.countDown()
        await { bytes.get() == 3 * packetSize }
        assertEquals(0, factories.get())
        f.nextKeyframe.countDown()
        await { replacement.received.isNotEmpty() }
        assertEquals(4000L, replacement.received.single().ptsUs)
        assertEquals(1, f.count("/stream"))
        assertEquals(0, f.count("/stop"))
        next.close()
        assertEquals(1, replacement.closed.get())
        shadowOf(Looper.getMainLooper()).idleFor(Duration.ofMillis(3001))
        await { f.count("/stop") == 1 }
        assertNull(f.vm.state.remoteSession)
        assertTrue(f.vm.state.available)
    }

    @Test fun inputTimeoutDiscardsQueuedGesturesAndStopsTheViewerOnce() = Fixture().use { f ->
        f.connect()
        f.start()
        val sink = f.display()
        f.denial = "/input" to MockResponse.Builder().code(204).headersDelay(5, TimeUnit.SECONDS).build()
        val start = System.nanoTime()
        f.vm.remoteInput(RemoteInput.Key(65))
        await { f.count("/input") == 1 }
        f.vm.remoteInput(RemoteInput.Key(66))
        f.vm.remoteInput(RemoteInput.Relative(4, -2))
        await { f.count("/stop") == 1 }
        assertTrue(TimeUnit.NANOSECONDS.toMillis(System.nanoTime() - start) in 1500..3500)
        assertEquals(1, f.count("/input"))
        assertEquals(1, sink.closed.get())
        assertNull(f.vm.state.remoteSession)
        assertEquals(Screen.SHARES, f.vm.state.screen)
        assertTrue(f.vm.state.available)
    }

    @Test fun noTextConflictLeavesTheLocalClipboardUntouched() = Fixture().use { f ->
        f.connect()
        f.start()
        val clipboard = checkNotNull(f.app.getSystemService(android.content.ClipboardManager::class.java))
        clipboard.setPrimaryClip(android.content.ClipData.newPlainText("phone", "original"))
        for (body in listOf("clipboard_no_text", """{"code":"clipboard_no_text"}""")) {
            f.denial = "/clipboard" to MockResponse.Builder().code(409).body(body).build()
            f.vm.remoteClipboard(null) { clipboard.setPrimaryClip(android.content.ClipData.newPlainText("pc", it)) }
            await { f.vm.state.message?.id == R.string.remote_no_text }
            assertEquals("original", clipboard.primaryClip!!.getItemAt(0).text.toString())
            assertNotNull(f.vm.state.remoteSession)
            f.vm.note(null)
        }
        f.vm.back()
        await { f.count("/stop") == 1 }
    }

    @Test fun composedDraftSurvivesCollapseAndOnlyExplicitSendCanAppendEnter() {
        val draft = RemoteDraft()
        val events = mutableListOf<RemoteInput>()
        draft.edit(TextFieldValue("Pane 中文", selection = TextRange(7), composition = TextRange(5, 7)))
        assertFalse(draft.ready)
        draft.submit(true, events::add)
        assertTrue(events.isEmpty())
        draft.finishComposition()
        assertEquals("Pane 中文", draft.value.text)
        assertTrue(draft.ready)
        draft.submit(true, events::add)
        assertEquals(listOf(RemoteInput.Text("Pane 中文"), RemoteInput.Key(13)), events)
        assertTrue(draft.value.text.isEmpty())
        draft.edit(TextFieldValue("abc"))
        draft.submit(false, events::add)
        assertEquals(RemoteInput.Text("abc"), events.last())
        assertEquals(3, events.size)
    }

    @Test fun closingSurfaceReleasesItsDecoderAndNoInvalidBatchesReachTheServer() = Fixture().use { f ->
        f.api().use { api ->
            assertThrows(IllegalArgumentException::class.java) { api.remoteInput("id", emptyList()) }
            assertThrows(IllegalArgumentException::class.java) { api.remoteInput("id", List(65) { RemoteInput.Key(8) }) }
        }
        f.connect()
        f.start()
        val sink = Sink()
        val handle = checkNotNull(f.vm.displayRemote(f.vm.state.remoteSession!!) { sink })
        await { sink.received.size == 1 }
        handle.close()
        assertEquals(1, sink.closed.get())
        handle.close()
        f.vm.back()
        await { f.count("/stop") == 1 }
        assertEquals(0, f.count("/input"))
        assertEquals(1, sink.closed.get())
    }

    @Test fun surfaceCloseReleasesSinkSynchronouslyEvenWhileItsProducerIsSubmitting() = Fixture().use { f ->
        f.connect()
        f.start()
        val entered = CountDownLatch(1)
        val release = CountDownLatch(1)
        val done = CountDownLatch(1)
        val closed = AtomicInteger()
        var timedOut = false
        val sink = object : RemoteFrameSink {
            override fun submit(frame: RemoteFrame) {
                entered.countDown()
                timedOut = !release.await(3, TimeUnit.SECONDS)
                done.countDown()
            }

            override fun close() {
                closed.incrementAndGet()
                release.countDown()
            }
        }
        val handle = checkNotNull(f.vm.displayRemote(f.vm.state.remoteSession!!) { sink })
        await { entered.count == 0L }
        handle.close()
        assertEquals("close must not wait for the main looper", 1, closed.get())
        assertTrue(done.await(1, TimeUnit.SECONDS))
        assertFalse("submit held the display lock", timedOut)
        assertEquals(Screen.REMOTE_DESKTOP, f.vm.state.screen)
        f.vm.back()
        await { f.count("/stop") == 1 }
        assertEquals(1, closed.get())
    }

    @Test fun unauthorizedControlRequestRetiresPairingAndStream() = Fixture().use { f ->
        f.enableAudio()
        f.connect()
        f.start()
        val sink = f.display()
        await { f.audio.received.size == 2 }
        f.denial = "/input" to MockResponse.Builder().code(401).build()
        f.vm.remoteInput(RemoteInput.Key(27))
        await { sink.closed.get() == 1 && f.vm.state.connection == Connection.REVOKED }
        assertEquals(1, f.audio.closed.get())
        assertNull(f.vm.state.remoteSession)
        assertEquals(Screen.COMPUTERS, f.vm.state.screen)
    }
}
