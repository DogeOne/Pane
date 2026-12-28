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
import dev.pane.app.ui.FilmstripScrubber
import dev.pane.app.ui.Sprite
import org.junit.Assert.*
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.Robolectric
import org.robolectric.RobolectricTestRunner
import org.robolectric.Shadows.shadowOf
import org.robolectric.annotation.Config
import org.robolectric.annotation.ConscryptMode
import java.time.Duration

@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35])
@ConscryptMode(ConscryptMode.Mode.OFF)
class ScrubberTest {
    @Test fun touchSeeksOnlyOnReleaseAndCancellationDoesNotCommit() {
        Robolectric.buildActivity(ComponentActivity::class.java).use { controller ->
            val activity = controller.setup().get()
            val main = shadowOf(Looper.getMainLooper())
            var bounds = Rect.Zero
            val preview = mutableStateOf<Long?>(null)
            val seeks = mutableListOf<Long>()
            val sheet = mutableStateOf<Sprite?>(null)
            activity.setContent {
                Box(Modifier.onGloballyPositioned { bounds = it.boundsInWindow() }) {
                    FilmstripScrubber(sheet.value, 0, 10000, preview.value, { preview.value = it }, { seeks.add(it) })
                }
            }
            main.idleFor(Duration.ofMillis(100))
            assertTrue(bounds.width > 0f)
            var start = 0L
            fun touch(action: Int, fraction: Float) {
                val now = SystemClock.uptimeMillis()
                if (action == MotionEvent.ACTION_DOWN) start = now
                val event = MotionEvent.obtain(start, now, action, bounds.left + fraction * bounds.width, bounds.center.y, 0)
                try { activity.dispatchTouchEvent(event) } finally { event.recycle() }
                main.idleFor(Duration.ofMillis(40))
            }
            touch(MotionEvent.ACTION_DOWN, .25f)
            touch(MotionEvent.ACTION_UP, .25f)
            assertEquals(listOf(2500L), seeks)
            sheet.value = Sprite(Bitmap.createBitmap(32, 18, Bitmap.Config.ARGB_8888).asImageBitmap(),
                16, 9, 2, listOf(0, 2500, 5000, 7500))
            main.idleFor(Duration.ofMillis(60))
            touch(MotionEvent.ACTION_DOWN, .25f)
            touch(MotionEvent.ACTION_MOVE, .75f)
            assertEquals(7500L, preview.value)
            assertEquals(1, seeks.size)
            touch(MotionEvent.ACTION_UP, .75f)
            assertEquals(listOf(2500L, 7500L), seeks)
            assertNull(preview.value)
            touch(MotionEvent.ACTION_DOWN, .5f)
            touch(MotionEvent.ACTION_CANCEL, .5f)
            assertNull(preview.value)
            assertEquals(2, seeks.size)
        }
    }
}
