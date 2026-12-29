package dev.pane.app

import android.graphics.Bitmap
import android.os.Looper
import android.os.SystemClock
import android.view.MotionEvent
import androidx.activity.ComponentActivity
import androidx.activity.compose.setContent
import androidx.compose.foundation.layout.Box
import androidx.compose.runtime.mutableStateOf
import androidx.compose.ui.Modifier
import androidx.compose.ui.geometry.Rect
import androidx.compose.ui.graphics.asImageBitmap
import androidx.compose.ui.layout.boundsInWindow
import androidx.compose.ui.layout.onGloballyPositioned
import dev.pane.app.data.PlayerPreferences
import dev.pane.app.data.ScrubberMode
import dev.pane.app.ui.*
import org.junit.Assert.*
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.Robolectric
import org.robolectric.RobolectricTestRunner
import org.robolectric.RuntimeEnvironment
import org.robolectric.Shadows.shadowOf
import org.robolectric.annotation.Config
import org.robolectric.annotation.ConscryptMode
import java.time.Duration

@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35])
@ConscryptMode(ConscryptMode.Mode.OFF)
class FilmstripScrubberTest {
    @Test fun durationCurveRespectsBreakpointsViewportAndCap() {
        val widths = listOf(30, 300, 1800, 7200, 10800, 14400).map { centeredTrackWidthDp(it * 1000L, 360f) }
        assertEquals(listOf(180f, 1200f, 4200f, 9600f, 13200f, 15000f), widths)
        assertTrue(widths.zipWithNext().all { (a, b) -> a < b })
        assertEquals(160f, centeredTrackWidthDp(0, 240f), 0f)
        assertEquals(600f, centeredTrackWidthDp(1000, 1200f), 0f)
        assertEquals(MAX_CENTERED_TRACK_WIDTH_DP, centeredTrackWidthDp(Long.MAX_VALUE, 360f), 0f)

        // Adaptive targetTileIntervalMs aligns 1 tile (44dp) per frame and respects 36,000dp cap.
        assertEquals(44f * 40f, centeredTrackWidthDp(300_000L, 360f, 7_500L), 0.1f)
        assertEquals(44f * 720f, centeredTrackWidthDp(3_600_000L, 360f, 5_000L), 0.1f)
        assertEquals(44f * 720f, centeredTrackWidthDp(7_200_000L, 360f, 10_000L), 0.1f)
        assertEquals(MAX_CENTERED_TRACK_WIDTH_DP, centeredTrackWidthDp(10_800_000L, 360f, 10_000L), 0f)
    }

    @Test fun chunkPlannerPartitionsLongVideosClampsTailAndSkipsDenseShortVideos() {
        // Short/medium videos already covered at <=10s/frame skip detail chunking.
        assertFalse(needsDetailFilmstrip(5 * 60_000L, 30))
        assertNull(planFilmstripWindow(5 * 60_000L, 60_000L, 30))
        assertTrue(planFilmstripWindows(20 * 60_000L, 120).isEmpty())

        // <=60m long video with sparse global (>10s/frame) uses 5-minute (300,000ms) windows (~5s/frame).
        val fortyTwoMin = 42 * 60_000L
        val mediumWindows = planFilmstripWindows(fortyTwoMin, 120)
        assertEquals(9, mediumWindows.size)
        assertEquals(SpriteWindowSpec(0, 0L, 300_000L, 60, 120), mediumWindows.first())
        assertEquals(SpriteWindowSpec(8, 2_400_000L, fortyTwoMin, 60, 120), mediumWindows.last())
        assertEquals(mediumWindows[2], planFilmstripWindow(fortyTwoMin, 650_000L, 120))
        // Exact end-of-video clamps into the last valid window rather than producing a degenerate window.
        assertEquals(mediumWindows.last(), planFilmstripWindow(fortyTwoMin, fortyTwoMin, 120))

        // >60m video uses 10-minute (600,000ms) windows (~10s/frame) and clamps tail to duration.
        val twoHoursFive = 125 * 60_000L
        val longWindows = planFilmstripWindows(twoHoursFive, 120)
        assertEquals(13, longWindows.size)
        assertEquals(SpriteWindowSpec(0, 0L, 600_000L, 60, 120), longWindows.first())
        assertEquals(SpriteWindowSpec(12, 7_200_000L, twoHoursFive, 60, 120), longWindows.last())
        assertEquals(longWindows[5], planFilmstripWindow(twoHoursFive, 3_300_000L, 120))
    }

    @Test fun filmstripDeckPrefersLoadedDetailChunkAndFallsBackToGlobalSprite() {
        val globalBitmap = Bitmap.createBitmap(32, 18, Bitmap.Config.ARGB_8888).asImageBitmap()
        val chunkBitmap = Bitmap.createBitmap(32, 18, Bitmap.Config.ARGB_8888).asImageBitmap()
        val global = Sprite(globalBitmap, 16, 9, 2, listOf(0L, 300_000L, 600_000L, 900_000L))
        val chunkSprite = Sprite(chunkBitmap, 16, 9, 2, listOf(300_000L, 305_000L, 310_000L, 315_000L))
        val chunk = SpriteWindow(index = 1, startMs = 300_000L, endMs = 600_000L, sprite = chunkSprite)
        val deck = FilmstripDeck(global, listOf(chunk))

        val inside = checkNotNull(deck.resolve(312_000L, 1_200_000L))
        assertSame(chunkSprite, inside.first)
        assertEquals(2, inside.second)

        val before = checkNotNull(deck.resolve(150_000L, 1_200_000L))
        assertSame(global, before.first)
        assertEquals(0, before.second)

        val after = checkNotNull(deck.resolve(600_000L, 1_200_000L))
        assertSame(global, after.first)
        assertEquals(2, after.second)

        // Chunk covering the very end of the movie also covers exact durationMs.
        val tailChunk = SpriteWindow(index = 3, startMs = 900_000L, endMs = 1_200_000L, sprite = chunkSprite)
        val tailDeck = FilmstripDeck(global, listOf(tailChunk))
        assertSame(chunkSprite, tailDeck.resolve(1_200_000L, 1_200_000L)?.first)
    }

    @Test fun spriteChunkCacheEnforcesBoundedLruEvictionAndClears() {
        val bitmap = Bitmap.createBitmap(16, 9, Bitmap.Config.ARGB_8888).asImageBitmap()
        fun window(i: Int) = SpriteWindow(
            index = i, startMs = i * 300_000L, endMs = (i + 1) * 300_000L,
            sprite = Sprite(bitmap, 16, 9, 1, listOf(i * 300_000L))
        )
        val cache = SpriteChunkCache(maxChunks = 5)
        for (i in 0 until 5) cache.put(window(i))
        // Touch index 0 so index 1 becomes the least recently used entry.
        assertNotNull(cache[0])
        cache.put(window(5))
        assertEquals(5, cache.snapshot().size)
        assertNotNull(cache[0])
        assertNull(cache[1])
        assertNotNull(cache[5])
        cache.clear()
        assertTrue(cache.snapshot().isEmpty())
    }

    @Test fun dragMovesContentWithFingerAndClampsBothEnds() {
        fun target(dx: Float) = centeredDragTargetMs(30_000, dx, 240f, 60_000)
        assertEquals(40_000, target(-40f))
        assertEquals(20_000, target(40f))
        assertEquals(30_000, target(0f))
        assertEquals(60_000, target(-500f))
        assertEquals(0, target(500f))
    }

    @Test fun fullBarIsDefaultAndBothModesPersistAcrossInstances() {
        val app = RuntimeEnvironment.getApplication()
        assertEquals(ScrubberMode.FULL_BAR, PlayerPreferences(app).scrubberMode)
        PlayerPreferences(app).scrubberMode = ScrubberMode.CENTERED_SCROLL
        assertEquals(ScrubberMode.CENTERED_SCROLL, PlayerPreferences(app).scrubberMode)
        PlayerPreferences(app).scrubberMode = ScrubberMode.FULL_BAR
        assertEquals(ScrubberMode.FULL_BAR, PlayerPreferences(app).scrubberMode)
    }

    @Config(instrumentedPackages = ["dev.pane.app.ui", "dev.pane.app.data"])
    @Test fun centeredGestureAnchorsAtPlaybackPositionAndCommitsOnlyOnRelease() {
        Robolectric.buildActivity(ComponentActivity::class.java).use { controller ->
            val activity = controller.setup().get()
            val main = shadowOf(Looper.getMainLooper())
            var bounds = Rect.Zero
            val preview = mutableStateOf<Long?>(null)
            val position = mutableStateOf(60_000L)
            val seeks = mutableListOf<Long>()
            val sprite = mutableStateOf<Sprite?>(null)
            activity.setContent {
                Box(Modifier.onGloballyPositioned { bounds = it.boundsInWindow() }) {
                    FilmstripScrubber(sprite.value, position.value, 120_000, preview.value, { preview.value = it },
                        { seeks.add(it) }, ScrubberMode.CENTERED_SCROLL)
                }
            }
            main.idleFor(Duration.ofMillis(100))
            assertTrue(bounds.width > 0)
            val start = SystemClock.uptimeMillis()
            fun touch(action: Int, fraction: Float) {
                val event = MotionEvent.obtain(start, SystemClock.uptimeMillis(), action,
                    bounds.left + fraction * bounds.width, bounds.center.y, 0)
                try { activity.dispatchTouchEvent(event) } finally { event.recycle() }
                main.idleFor(Duration.ofMillis(40))
            }
            touch(MotionEvent.ACTION_DOWN, .75f)
            assertEquals(60_000L, preview.value)
            position.value = 61_000L
            touch(MotionEvent.ACTION_MOVE, .6f)
            val forward = checkNotNull(preview.value)
            assertTrue(forward > 60_000L)
            assertTrue(seeks.isEmpty())
            touch(MotionEvent.ACTION_UP, .6f)
            assertEquals(listOf(forward), seeks)
            assertNull(preview.value)
            sprite.value = Sprite(Bitmap.createBitmap(32, 18, Bitmap.Config.ARGB_8888).asImageBitmap(),
                16, 9, 2, listOf(0, 30_000, 60_000, 90_000))
            main.idleFor(Duration.ofMillis(60))
            touch(MotionEvent.ACTION_DOWN, .25f)
            touch(MotionEvent.ACTION_MOVE, .4f)
            assertTrue(checkNotNull(preview.value) < 61_000L)
            touch(MotionEvent.ACTION_CANCEL, .4f)
            assertNull(preview.value)
            assertEquals(listOf(forward), seeks)
            activity.setContentView(android.view.View(activity))
            main.idleFor(Duration.ofMillis(100))
        }
    }
}
