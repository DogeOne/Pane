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
        assertEquals(24000f, centeredTrackWidthDp(Long.MAX_VALUE, 360f), 0f)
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
