package dev.pane.app

import android.graphics.Bitmap
import android.os.Looper
import android.os.SystemClock
import android.view.MotionEvent
import androidx.activity.ComponentActivity
import androidx.activity.compose.setContent
import androidx.compose.foundation.layout.Box
import androidx.compose.ui.Modifier
import androidx.compose.ui.geometry.Rect
import androidx.compose.ui.graphics.asImageBitmap
import androidx.compose.ui.layout.boundsInWindow
import androidx.compose.ui.layout.onGloballyPositioned
import dev.pane.app.api.Entry
import dev.pane.app.api.Page
import dev.pane.app.ui.ImageGallery
import dev.pane.app.ui.photoSelection
import dev.pane.app.ui.Connection
import dev.pane.app.api.Share
import dev.pane.app.ui.LanState
import dev.pane.app.ui.Screen
import org.junit.Assert.*
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.Robolectric
import org.robolectric.RobolectricTestRunner
import org.robolectric.Shadows.shadowOf
import org.robolectric.annotation.Config
import org.robolectric.annotation.ConscryptMode
import java.time.Duration
import java.time.Instant

@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35])
@ConscryptMode(ConscryptMode.Mode.OFF)
class ImageGestureTest {
    @Test fun galleryDownloadsRequirePermissionAndFreezeVisibleEntryFromLaterPage() {
        val first = Entry("a", fileVersion(), "one.jpg", false, Instant.MAX)
        val second = first.copy(fileId = "b", name = "two.png")
        val share = Share("photos", browse = true, stat = true, preview = true, download = true)
        val state = LanState(Screen.IMAGE, Connection.VERIFIED, entries = listOf(first), share = share,
            image = first, path = "album")
        assertNull(state.copy(share = share.copy(download = false)).photoSelection(first))
        assertNull(state.copy(share = share.copy(stat = false)).photoSelection(second))
        assertNull(state.copy(cursorStale = true).photoSelection(first))
        assertNull(state.copy(connection = Connection.OFFLINE).photoSelection(first))
        val images = listOf(first, second)
        var index = 1
        val frozen = checkNotNull(state.photoSelection(images[index]))
        index = 0
        assertEquals("album/two.png", frozen.path.relativePath)
        assertEquals(second, frozen.entry)
        assertNotEquals(images[index], frozen.entry)
    }

    @Test fun swipesFollowImagePagesWhileZoomedDragsVerticalMovesAndCancellationNeverNavigate() {
        Robolectric.buildActivity(ComponentActivity::class.java).use { controller ->
            val activity = controller.setup().get()
            val main = shadowOf(Looper.getMainLooper())
            fun entry(name: String) = Entry(name, fileVersion(), name, false, Instant.MAX)
            val first = entry("one.jpg")
            val second = entry("two.png")
            val third = entry("three.webp")
            val state = LanState(Screen.IMAGE, entries = listOf(first, second), image = first, nextCursor = "page2")
            val loaded = mutableListOf<Entry>()
            val requests = mutableListOf<String>()
            val photo = Bitmap.createBitmap(400, 400, Bitmap.Config.ARGB_8888).asImageBitmap()
            var bounds = Rect.Zero
            activity.setContent {
                Box(Modifier.onGloballyPositioned { bounds = it.boundsInWindow() }) {
                    ImageGallery(state, { loaded.add(it); photo }, { cursor ->
                        requests.add(cursor)
                        when (cursor) {
                            "page2" -> Page(listOf(entry("skip.txt")), "page3")
                            "page3" -> Page(listOf(third), null)
                            else -> error("Unexpected cursor")
                        }
                    }, {})
                }
            }
            main.idleFor(Duration.ofMillis(100))
            assertEquals(listOf(first), loaded)
            assertTrue(bounds.width > 0)
            var start = 0L
            fun touch(action: Int, x: Float, y: Float = .5f) {
                val now = SystemClock.uptimeMillis()
                if (action == MotionEvent.ACTION_DOWN) start = now
                val event = MotionEvent.obtain(start, now, action, bounds.left + x * bounds.width,
                    bounds.top + y * bounds.height, 0)
                try { activity.dispatchTouchEvent(event) } finally { event.recycle() }
                main.idleFor(Duration.ofMillis(55))
            }
            fun swipe(from: Float, to: Float, end: Int = MotionEvent.ACTION_UP) {
                touch(MotionEvent.ACTION_DOWN, from)
                touch(MotionEvent.ACTION_MOVE, to)
                touch(end, to)
            }
            fun doubleTap() {
                repeat(2) {
                    touch(MotionEvent.ACTION_DOWN, .5f)
                    touch(MotionEvent.ACTION_UP, .5f)
                }
            }
            swipe(.8f, .2f)
            assertEquals(listOf(first, second), loaded)
            doubleTap()
            swipe(.8f, .2f)
            assertTrue(requests.isEmpty())
            assertEquals(2, loaded.size)
            doubleTap()
            swipe(.8f, .2f, MotionEvent.ACTION_CANCEL)
            touch(MotionEvent.ACTION_DOWN, .5f, .7f)
            touch(MotionEvent.ACTION_MOVE, .45f, .3f)
            touch(MotionEvent.ACTION_UP, .45f, .3f)
            assertTrue(requests.isEmpty())
            swipe(.8f, .2f)
            assertEquals(listOf("page2", "page3"), requests)
            assertEquals(listOf(first, second, third), loaded)
            swipe(.2f, .8f)
            assertEquals(listOf(first, second, third, second), loaded)
            assertEquals("page2", state.nextCursor)
        }
    }
}
