@file:androidx.annotation.OptIn(androidx.media3.common.util.UnstableApi::class)

package dev.pane.app

import android.os.Looper
import androidx.media3.common.C
import androidx.media3.common.Format
import androidx.media3.common.Player
import androidx.media3.common.TrackGroup
import androidx.media3.common.Tracks
import com.google.gson.JsonObject
import dev.pane.app.api.*
import dev.pane.app.player.*
import dev.pane.app.protocol.*
import dev.pane.app.security.DeviceIdentity
import dev.pane.app.transport.BusinessClient
import dev.pane.app.transport.DirectClient
import dev.pane.app.ui.trackLabel
import dev.pane.app.ui.LanState
import dev.pane.app.ui.Screen
import dev.pane.app.ui.audioQueue
import mockwebserver3.Dispatcher
import mockwebserver3.MockResponse
import mockwebserver3.MockWebServer
import mockwebserver3.RecordedRequest
import org.junit.After
import org.junit.Assert.*
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.RobolectricTestRunner
import org.robolectric.RuntimeEnvironment
import org.robolectric.Shadows.shadowOf
import org.robolectric.shadows.ShadowSystemClock
import org.robolectric.annotation.Config
import org.robolectric.annotation.ConscryptMode
import java.net.InetAddress
import java.time.Duration
import java.time.Instant
import java.util.Locale
import java.util.concurrent.CountDownLatch
import java.util.concurrent.LinkedBlockingQueue
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicInteger

@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35], shadows = [ServerSocketShadow::class])
@ConscryptMode(ConscryptMode.Mode.OFF)
class PlaybackControllerTest {
    private val main get() = shadowOf(Looper.getMainLooper())
    private val movie = Movie("pc", "videos", "film.mp4", fileVersion(), 360_000, listOf(
        Track(1, "audio", "aac", "eng"), Track(2, "audio", "aac", "zho"),
        Track(3, "subtitle", "subrip", "eng", "text"), Track(4, "subtitle", "hdmv_pgs_subtitle", null, "bitmap"),
        Track(5, "subtitle", "ass", "zho", "text"), Track(6, "subtitle", "unknown")
    ))
    private val controller = PlaybackController(RuntimeEnvironment.getApplication())
    private val clock get() = checkNotNull(controller.player.clock)
    private val server = MockWebServer()
    private val starts = LinkedBlockingQueue<JsonObject>()
    private val waiting = AtomicInteger()
    private val closed = AtomicInteger()
    private val unblock = CountDownLatch(1)

    private fun play(finished: (PlaybackCloseReason) -> Unit = {}) {
        val host = DeviceIdentity.generate()
        val phone = DeviceIdentity.generate()
        server.useHttps(serverTls(host, phone))
        server.requireClientAuth()
        server.start(InetAddress.getByName("127.0.0.1"), 0)
        server.serveMovie()
        val normal = server.dispatcher
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse {
                when (request.target) {
                    "/v1/media/subtitle" -> {
                        val fields = Wire.parse(request.body!!.toByteArray()).asJsonObject
                        if (fields.string("trackId") == "5") {
                            waiting.incrementAndGet()
                            unblock.await(15, TimeUnit.SECONDS)
                        }
                        val text = "WEBVTT\n\n00:50.000 --> 00:55.000\nHello\n"
                        fields.addProperty("contentType", "text/vtt")
                        fields.addProperty("dataBase64Url", text.toByteArray().base64Url())
                        return MockResponse.Builder().addHeader("Pane-Media-Cache-Epoch", "1").body(fields.toString()).build()
                    }
                    "/v1/media/start" -> {
                        starts.add(Wire.parse(request.body!!.toByteArray()).asJsonObject.getAsJsonObject("payload"))
                        return MockResponse.Builder().code(429).build()
                    }
                    "/v1/media/cancel" -> return MockResponse.Builder().code(204).build()
                    else -> return normal.dispatch(request)
                }
            }
        }
        val guard = loopbackGuard(server.port)
        val progress = ResumeProgress(movie, { null }, { null }, {}, { _, _ -> })
        controller.play(PlaybackRequest(movie, 54_321, progress, { onEpoch ->
            PaneLanApi(BusinessClient("pc", DirectClient(guard, phone, host.pin, onEpoch)) { closed.incrementAndGet() })
        }, finished = finished))
    }

    private fun await(condition: () -> Boolean) {
        // Keep the playback debounce paused while letting IO callbacks reach the controller.
        repeat(1000) {
            main.idle()
            if (condition()) return
            Thread.sleep(10)
        }
        fail("Timed out waiting for track change")
    }

    @After fun close() {
        unblock.countDown()
        controller.release()
        server.close()
    }

    @Test fun bareDiscoveryRefusalClosesPlayback() = assertSidecarAccessDenied("sidecars", 403)

    @Test fun revokedDeviceDuringDiscoveryClosesPlayback() = assertSidecarAccessDenied("sidecars", 401)

    @Test fun bareSidecarVttRefusalClosesPlayback() = assertSidecarAccessDenied("sidecar-vtt", 403)

    @Test fun revokedDeviceDuringSidecarVttLoadClosesPlayback() = assertSidecarAccessDenied("sidecar-vtt", 401)

    private fun assertSidecarAccessDenied(route: String, status: Int) {
        var reason: PlaybackCloseReason? = null
        play { reason = it }
        val normal = server.dispatcher
        val attempts = AtomicInteger()
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse {
                val result = MockResponse.Builder()
                if (request.target == "/v1/media/$route") {
                    attempts.incrementAndGet()
                    return result.code(status).build()
                }
                return when (request.target) {
                    "/v1/media/sidecars" -> result.body("""{"sidecars":[{"fileId":"sub",
                        "fileVersion":${fileVersion(321).canonical},"name":"Movie.zh.srt","language":"zh","format":"srt"}]}""").build()
                    "/v1/media/original-range", "/v1/media/tail-read" -> {
                        unblock.await(15, TimeUnit.SECONDS)
                        result.code(503).build()
                    }
                    else -> normal.dispatch(request)
                }
            }
        }
        main.idleFor(Duration.ofMillis(110))
        if (route == "sidecar-vtt") {
            await { controller.subtitleTracks.any { it.id == "sidecar:sub" } }
            controller.selectSubtitleTrack("sidecar:sub")
        }
        await { reason != null }
        assertEquals(1, attempts.get())
        assertEquals(PlaybackCloseReason.ACCESS_DENIED, reason)
        assertNull(controller.movie)
        assertFalse(controller.subtitleUnavailable)
    }

    @Test fun sidecarSwitchesCancelStaleCuesAndOptionalErrorsStayLocal() {
        play()
        val normal = server.dispatcher
        val outcome = AtomicInteger(200)
        val calls = AtomicInteger()
        val blocked = CountDownLatch(1)
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse {
                val result = MockResponse.Builder()
                return when (request.target) {
                    "/v1/media/sidecars" -> {
                        val id = "sub-${calls.incrementAndGet()}"
                        result.body("""{"sidecars":[{"fileId":"$id","fileVersion":${fileVersion(321).canonical},
                            "name":"Movie.zh.srt","language":"zh","format":"srt"}]}""").build()
                    }
                    "/v1/media/sidecar-vtt" -> {
                        val fields = Wire.parse(request.body!!.toByteArray()).asJsonObject
                        val code = if (fields.string("fileId") == "sub-${calls.get()}") outcome.get() else 403
                        if (code == 0) {
                            waiting.incrementAndGet()
                            blocked.await(15, TimeUnit.SECONDS)
                        } else if (code == 403) {
                            return result.code(code).body("""{"kind":"file_error","code":"access_denied"}""").build()
                        } else if (code == 409) {
                            return result.code(code).body("""{"kind":"file_error","code":"version_mismatch"}""").build()
                        } else if (code != 200) return result.code(code).build()
                        result.addHeader("Content-Type", "text/vtt; charset=utf-8")
                            .body("WEBVTT\n\n00:50.000 --> 00:55.000\n外部字幕\n").build()
                    }
                    "/v1/media/original-range", "/v1/media/tail-read" -> {
                        unblock.await(15, TimeUnit.SECONDS)
                        result.code(503).build()
                    }
                    else -> normal.dispatch(request)
                }
            }
        }
        try {
            main.idleFor(Duration.ofMillis(110))
            await { controller.subtitleTracks.size == 4 }
            val track = controller.subtitleTracks.last()
            assertEquals("sidecar:sub-1", track.id)
            assertEquals("Movie.zh.srt", trackLabel(track, Locale.US))
            controller.selectSubtitleTrack("5")
            await { waiting.get() == 1 }
            controller.selectSubtitleTrack(track.id)
            await { controller.activeSubtitleCues.isNotEmpty() }
            assertEquals("外部字幕", CaptionIndex(controller.activeSubtitleCues).at(54_321).single().text)
            controller.selectSubtitleTrack("none")
            assertTrue(controller.activeSubtitleCues.isEmpty())
            outcome.set(0)
            controller.selectSubtitleTrack(track.id)
            await { waiting.get() == 2 }
            controller.selectSubtitleTrack("3")
            await { controller.activeSubtitleCues.singleOrNull()?.text == "Hello" }
            blocked.countDown()
            for (code in listOf(403, 404, 409)) {
                outcome.set(code)
                controller.selectSubtitleTrack(track.id)
                await { controller.subtitleUnavailable }
                assertEquals("none", controller.selectedSubtitleTrackId)
                assertSame(movie, controller.movie)
                assertTrue(controller.activeSubtitleCues.isEmpty())
            }
            assertTrue(starts.isEmpty())
        } finally {
            controller.finish()
            blocked.countDown()
            unblock.countDown()
        }
    }

    private fun playQueue() {
        fun entry(name: String, dir: Boolean = false) = Entry(name, fileVersion(), name, dir, Instant.MAX)
        val folder = LanState(screen = Screen.FOLDER, share = Share("songs", true, true, true), path = "Album",
            entries = listOf(entry("sub.mp3", true), entry("1.flac"), entry("2.mp3"), entry("3.mp4"), entry("10.ogg")))
        val queue = folder.audioQueue("pc")
        assertEquals(listOf("Album/1.flac", "Album/2.mp3", "Album/10.ogg"), queue.map { it.path })
        assertTrue(folder.copy(query = "song").audioQueue("pc").isEmpty())
        val progress = ResumeProgress(queue[1], { null }, { null }, { fail("Audio checkpoint") }, { _, _ -> })
        // Commands arrive before the service debounce. No live extractor or media socket is needed.
        controller.play(PlaybackRequest(queue[1], 0, progress, { error("Unexpected connect") }, audioQueue = queue) {})
    }

    @Test fun folderQueueHonorsPreviousNextBoundariesAndEndsWithoutWrapping() {
        playQueue()
        assertEquals(1, controller.queueIndex)
        controller.moveAudio(-1)
        controller.moveAudio(-1)
        assertEquals(0, controller.queueIndex)
        assertEquals("Album/1.flac", controller.movie?.path)
        controller.moveAudio(1)
        controller.setTimer(SleepTimer.THIRTY)
        controller.onPlaybackStateChanged(Player.STATE_ENDED)
        assertEquals(2, controller.queueIndex)
        assertEquals("Album/10.ogg", controller.movie?.path)
        assertEquals(SleepTimer.THIRTY, controller.sleepTimer)
        controller.moveAudio(1)
        controller.onPlaybackStateChanged(Player.STATE_ENDED)
        assertEquals(2, controller.queueIndex)
        controller.player.refresh()
        assertFalse(controller.player.playWhenReady)
    }

    @Test fun endOfItemPausesBeforeAutoAdvanceAndClearsTimer() {
        playQueue()
        controller.setTimer(SleepTimer.END_OF_ITEM)
        controller.onPlaybackStateChanged(Player.STATE_ENDED)
        controller.player.refresh()
        assertFalse(controller.player.playWhenReady)
        assertEquals(1, controller.queueIndex)
        assertEquals(SleepTimer.OFF, controller.sleepTimer)
    }

    @Test fun elapsedDeadlineWinsWhenEndedArrivesBeforeScheduledTick() {
        playQueue()
        controller.setTimer(SleepTimer.FIFTEEN)
        ShadowSystemClock.advanceBy(Duration.ofMinutes(15))
        controller.onPlaybackStateChanged(Player.STATE_ENDED)
        controller.player.refresh()
        assertFalse(controller.player.playWhenReady)
        assertEquals(1, controller.queueIndex)
        assertEquals(SleepTimer.OFF, controller.sleepTimer)
    }

    @Test fun timerCountsElapsedTimeAndPausesWithoutClosingMovie() {
        play()
        controller.setTimer(SleepTimer.SIXTY)
        assertEquals(3_600_000L, controller.sleepRemainingMs)
        controller.setTimer(SleepTimer.OFF)
        assertEquals(0L, controller.sleepRemainingMs)
        controller.setTimer(SleepTimer.FIFTEEN)
        ShadowSystemClock.advanceBy(Duration.ofSeconds(1))
        main.idle()
        assertEquals(899_000L, controller.sleepRemainingMs)
        ShadowSystemClock.advanceBy(Duration.ofSeconds(899))
        main.idle()
        controller.player.refresh()
        assertFalse(controller.player.playWhenReady)
        assertSame(movie, controller.movie)
        assertEquals(SleepTimer.OFF, controller.sleepTimer)
        assertEquals(0L, controller.sleepRemainingMs)
    }

    @Test fun timedRenewalKeepsOldGrantUntilStatAndUsesPlayheadAtHandoff() {
        play()
        val normal = server.dispatcher
        val stats = AtomicInteger()
        val fresh = CountDownLatch(1)
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse {
                when (request.target) {
                    "/v1/files/stat" -> if (stats.incrementAndGet() == 2) fresh.await(10, TimeUnit.SECONDS)
                    "/v1/media/original-range", "/v1/media/tail-read" -> {
                        // Hold the extractor at its first read. No real movie or decoder is needed.
                        unblock.await(15, TimeUnit.SECONDS)
                        return MockResponse.Builder().code(503).build()
                    }
                }
                return normal.dispatch(request)
            }
        }
        try {
            main.idleFor(Duration.ofMillis(110))
            await { clock.pending == null }
            main.idleFor(Duration.ofSeconds(95))
            await { stats.get() == 2 }
            assertNull(clock.pending)
            assertEquals(0, closed.get())
            controller.player.seekTo(30_000)
            controller.player.skip(true)
            controller.player.skip(true)
            assertEquals(50_000, controller.player.currentPosition)
            fresh.countDown()
            // No extra virtual time for the 100 ms user-seek debounce.
            await { closed.get() == 1 && clock.pending == null }
            assertEquals(50_000, clock.window.position)
            assertEquals(2, stats.get())
        } finally {
            fresh.countDown()
            controller.finish()
            unblock.countDown()
        }
    }

    @Test fun nativeAudioUsesSupportedMedia3GroupAndRestoresItWhenReturningToOriginal() {
        play()
        fun group(language: String, support: Int = C.FORMAT_HANDLED): Tracks.Group {
            val format = Format.Builder().setSampleMimeType("audio/mp4a-latm").setLanguage(language).build()
            return Tracks.Group(TrackGroup(language, format), false, intArrayOf(support), booleanArrayOf(false))
        }
        val english = group("en")
        val chinese = group("zh")
        val tracks = Tracks(listOf(chinese, english))
        assertEquals(chinese.mediaTrackGroup, nativeAudioOverride(tracks, movie.audioTracks, "2")?.mediaTrackGroup)
        assertNull(nativeAudioOverride(Tracks(listOf(english, group("zh", C.FORMAT_UNSUPPORTED_TYPE))), movie.audioTracks, "2"))
        assertEquals("中文 (AAC)", trackLabel(movie.audioTracks[1], Locale.SIMPLIFIED_CHINESE))
        assertEquals("English (SRT)", trackLabel(movie.subtitleTracks.first(), Locale.US))
        assertEquals("PGS", trackLabel(movie.subtitleTracks[1], Locale.US))
        assertEquals(3, movie.subtitleTracks.size)

        controller.selectAudioTrack("2") // no groups loaded yet, use server selection
        assertEquals(Quality.AUTO, clock.quality)
        controller.quality(Quality.ORIGINAL)
        assertTrue(clock.install(checkNotNull(clock.pending), null))
        controller.onTracksChanged(tracks)
        controller.player.refresh()
        val parameters = controller.player.trackSelectionParameters
        assertEquals(listOf(0), parameters.overrides[chinese.mediaTrackGroup]?.trackIndices)
        assertTrue(C.TRACK_TYPE_TEXT in parameters.disabledTrackTypes)
        assertNull(clock.pending)
        controller.selectAudioTrack("default")
        controller.player.refresh()
        assertTrue(controller.player.trackSelectionParameters.overrides.isEmpty())
        assertNull(clock.pending)
    }

    @Test fun audioAndBitmapRestartsRetainPositionQualityAndSendBothSelections() {
        play()
        assertEquals("default", controller.selectedAudioTrackId)
        assertEquals("none", controller.selectedSubtitleTrackId)
        controller.selectSubtitleTrack("4")
        assertEquals(Quality.FULL_HD, clock.quality)
        assertEquals(54_321L, clock.pending?.target)
        controller.selectSubtitleTrack("none")
        assertEquals(Quality.ORIGINAL, clock.quality)
        controller.quality(Quality.HD)
        controller.selectSubtitleTrack("4")
        controller.selectAudioTrack("2")
        val plan = clock.pending
        controller.selectAudioTrack("2")
        controller.selectSubtitleTrack("6")
        assertSame(plan, clock.pending)
        assertEquals("4", controller.selectedSubtitleTrackId)
        assertEquals("2", controller.selectedAudioTrackId)
        main.idleFor(Duration.ofMillis(110))
        await { starts.isNotEmpty() }
        val start = starts.remove()
        assertEquals("720p", start.string("quality"))
        assertEquals(54_321L, start["targetPtsMs"].asLong)
        assertEquals("2", start.string("audioTrack"))
        assertEquals("4", start.string("subtitleTrack"))
    }

    @Test fun softCaptionsSurviveQualityChangesAndReplaceBurnInWithoutRestartingTextPlayback() {
        play()
        val original = clock.pending
        controller.selectSubtitleTrack("3")
        await { controller.activeSubtitleCues.isNotEmpty() }
        assertSame(original, clock.pending)
        val cues = controller.activeSubtitleCues
        assertEquals("Hello", WebVttParser.activeAt(cues, controller.player.currentPosition).single().text)
        controller.quality(Quality.AUTO)
        assertSame(cues, controller.activeSubtitleCues)
        val transcode = clock.pending
        controller.selectSubtitleTrack("none")
        assertTrue(controller.activeSubtitleCues.isEmpty())
        controller.selectSubtitleTrack("3")
        await { controller.activeSubtitleCues.isNotEmpty() }
        assertSame(transcode, clock.pending)
        controller.selectSubtitleTrack("4")
        assertTrue(controller.activeSubtitleCues.isEmpty())
        val burning = clock.pending
        controller.selectSubtitleTrack("3")
        assertNotSame(burning, clock.pending)
        assertEquals(Quality.AUTO, clock.quality)
        assertEquals(54_321L, clock.pending?.target)
        await { controller.activeSubtitleCues.isNotEmpty() }
        main.idleFor(Duration.ofMillis(110))
        await { starts.isNotEmpty() }
        assertEquals("none", starts.remove().string("subtitleTrack"))
    }

    @Test fun switchingAndClosingCancelBlockedSubtitleRequestsBeforeServerReplies() {
        play()
        controller.selectSubtitleTrack("5")
        await { waiting.get() == 1 }
        controller.selectSubtitleTrack("3")
        await { closed.get() == 2 && controller.activeSubtitleCues.isNotEmpty() }
        assertEquals("3", controller.selectedSubtitleTrackId)
        controller.selectSubtitleTrack("5")
        await { waiting.get() == 2 }
        controller.finish()
        await { closed.get() == 3 }
        assertTrue(controller.activeSubtitleCues.isEmpty())
        assertEquals("none", controller.selectedSubtitleTrackId)
    }
}
