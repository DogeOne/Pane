package dev.pane.app

import android.app.Notification
import android.content.Intent
import android.os.Looper
import androidx.core.content.FileProvider
import dev.pane.app.transfer.PaneTransferService
import dev.pane.app.ui.TemporaryOpens
import dev.pane.app.ui.Transfer
import org.junit.Assert.*
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.Robolectric
import org.robolectric.RobolectricTestRunner
import org.robolectric.RuntimeEnvironment
import org.robolectric.Shadows.shadowOf
import org.robolectric.annotation.Config
import org.robolectric.annotation.ConscryptMode
import java.io.File
import java.time.Duration

@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35])
@ConscryptMode(ConscryptMode.Mode.OFF)
class TransferServiceTest {
    private val app get() = RuntimeEnvironment.getApplication()

    @Test fun notificationTracksCurrentItemAndCancelTargetsOnlyTheCurrentBatch() {
        val controller = Robolectric.buildService(PaneTransferService::class.java).create()
        val service = controller.get()
        val item = Transfer("test.zip", true, done = 3, size = 5, index = 2, count = 4)
        var cancelled = false
        val token = PaneTransferService.start(app, item) { cancelled = true }
        try {
            service.onStartCommand(Intent(), 0, 1)
            val notification = shadowOf(service).lastForegroundNotification
            assertEquals(item.name, notification.extras.getCharSequence(Notification.EXTRA_TITLE))
            assertTrue(notification.flags and Notification.FLAG_ONGOING_EVENT != 0)
            assertEquals(60, notification.extras.getInt(Notification.EXTRA_PROGRESS))
            assertEquals(app.getString(R.string.transfer_notification, 2, 4, 60),
                notification.extras.getCharSequence(Notification.EXTRA_TEXT))
            PaneTransferService.update(token, item.copy(done = 4))
            shadowOf(Looper.getMainLooper()).idleFor(Duration.ofMillis(400))
            assertEquals(80, shadowOf(service).lastForegroundNotification.extras.getInt(Notification.EXTRA_PROGRESS))
            val cancel = shadowOf(notification.actions.single().actionIntent).savedIntent
            service.onStartCommand(Intent(cancel).putExtra("token", token - 1), 0, 2)
            assertFalse(cancelled)
            service.onStartCommand(cancel, 0, 3)
            assertTrue(cancelled)
        } finally {
            PaneTransferService.finish(token)
            controller.destroy()
        }
    }

    @Test fun providerRejectsOtherCachePathsAndOnlyGrantsTemporaryReadAccess() {
        // AndroidX checks root + '/' even when Robolectric is running on Windows.
        // Preserve the real canonical root and emulate Android's child separator only.
        fun child(path: String) = object : File(app.cacheDir, path) {
            override fun getCanonicalPath() = parentFile!!.canonicalPath + "/" + name
        }
        val file = child("temp_open/test.docx")
        file.parentFile!!.mkdirs()
        file.writeText("test")
        val opens = TemporaryOpens(app)
        try {
            val authority = app.packageName + ".fileprovider"
            val info = checkNotNull(app.packageManager.resolveContentProvider(authority, android.content.pm.PackageManager.GET_META_DATA))
            assertFalse(info.exported)
            assertTrue(info.grantUriPermissions)
            FileProvider().attachInfo(app, info)
            val uri = FileProvider.getUriForFile(app, authority, file)
            assertEquals("content", uri.scheme)
            assertEquals("/temp_open/test.docx", uri.path)
            assertThrows(IllegalArgumentException::class.java) {
                FileProvider.getUriForFile(app, authority, child("secret"))
            }
            Robolectric.buildActivity(android.app.Activity::class.java).use { controller ->
                opens.handoff(controller.setup().get(), file)
                val intent = shadowOf(app).nextStartedActivity
                assertEquals(Intent.ACTION_VIEW, intent.action)
                assertEquals(uri, intent.data)
                assertEquals(0, intent.flags and Intent.FLAG_GRANT_WRITE_URI_PERMISSION)
                assertNotEquals(0, intent.flags and Intent.FLAG_GRANT_READ_URI_PERMISSION)
            }
        } finally { kotlinx.coroutines.runBlocking { opens.clear().join() } }
        assertFalse(file.exists())
    }
}
