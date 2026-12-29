@file:androidx.annotation.OptIn(androidx.media3.common.util.UnstableApi::class)

package dev.pane.app

import android.os.Looper
import androidx.media3.common.C
import androidx.media3.common.Format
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
import org.robolectric.annotation.Config
import org.robolectric.annotation.ConscryptMode
import java.net.InetAddress
import java.time.Duration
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

    private fun play() {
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
        }) {})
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
