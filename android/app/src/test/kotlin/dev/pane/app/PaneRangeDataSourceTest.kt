@file:androidx.annotation.OptIn(androidx.media3.common.util.UnstableApi::class)

package dev.pane.app

import android.net.Uri
import androidx.media3.common.C
import androidx.media3.datasource.DataSourceException
import androidx.media3.datasource.DataSpec
import dev.pane.app.api.*
import dev.pane.app.player.PaneRangeDataSource
import dev.pane.app.protocol.FileVersion
import dev.pane.app.transport.MediaCall
import org.junit.Assert.*
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.RobolectricTestRunner
import org.robolectric.annotation.Config
import org.robolectric.annotation.ConscryptMode
import java.io.IOException
import java.io.InterruptedIOException
import java.util.concurrent.*

internal fun fileVersion(size: Long = 2L shl 20) = FileVersion("18446744073709551615", "ab".repeat(16), size, -10)

@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35], manifest = Config.NONE)
@ConscryptMode(ConscryptMode.Mode.OFF)
class PaneRangeDataSourceTest {
    private val version = fileVersion()
    private val requests = mutableListOf<Triple<Long, Int, Boolean>>()
    private val cancelled = mutableListOf<String>()
    private var invalidations = 0
    private var paused = false
    private var hook: (MediaCall) -> Unit = {}
    private val api = object : RangeApi {
        override var mediaRevision = 0L
        override fun requireActive() { if (paused) throw IOException() }
        override fun originalRange(fileId: String, fileVersion: FileVersion, offset: Long, length: Int, call: MediaCall): ByteArray {
            assertEquals("grant", fileId)
            requests.add(Triple(offset, length, false))
            hook(call)
            return ByteArray(length) { (offset + it).toByte() }
        }
        override fun tailRead(fileId: String, fileVersion: FileVersion, length: Int, call: MediaCall): ByteArray {
            requests.add(Triple(fileVersion.size - length, length, true))
            hook(call)
            return ByteArray(length) { (fileVersion.size - length + it).toByte() }
        }
        override fun cancel(call: MediaCall) {
            call.cancel()
            cancelled.add(call.id)
        }
    }
    private fun source(pin: FileVersion = version) = PaneRangeDataSource(api, "grant", pin) { invalidations++ }
    private fun spec(offset: Long, size: Long = -1L) =
        DataSpec.Builder().setUri(Uri.parse("pane://media/original")).setPosition(offset).setLength(size).build()

    @Test fun boundedReadCachesThenReopensAtExactMiddleOffset() {
        val data = source()
        assertEquals(version.size, data.open(spec(0)))
        val output = ByteArray(8)
        assertEquals(3, data.read(output, 1, 3))
        assertEquals(2, data.read(output, 4, 2))
        assertArrayEquals(byteArrayOf(0, 0, 1, 2, 3, 4, 0, 0), output)
        assertEquals(1, requests.size)
        assertEquals(512 * 1024, requests.single().second)
        assertEquals(4L, data.open(spec(1_000_007, 4)))
        assertEquals(4, data.read(output, 0, 8))
        assertEquals(1_000_007.toByte(), output[0])
        assertEquals(Triple(1_000_007L, 4, false), requests.last())
        assertEquals(C.RESULT_END_OF_INPUT, data.read(output, 0, 1))
        data.close()
        assertNull(data.uri)
    }

    @Test fun readsMoovTailAndHonorsShortSubrange() {
        val data = source()
        data.open(spec(version.size - 20))
        val bytes = ByteArray(32)
        assertEquals(20, data.read(bytes, 0, 32))
        assertEquals(Triple(version.size - 20, 20, true), requests.single())
        assertEquals((-1).toByte(), bytes[19])
        data.open(spec(version.size - 20, 10))
        data.read(bytes, 0, 1)
        assertFalse(requests.last().third)
    }

    @Test fun eofEmptyPastEndAndOverflowSafeBounds() {
        val data = source(fileVersion(Long.MAX_VALUE))
        val output = ByteArray(8)
        assertEquals(4, data.open(spec(Long.MAX_VALUE - 4, 4)))
        assertEquals(4, data.read(output, 0, 8))
        assertEquals(C.RESULT_END_OF_INPUT, data.read(output, 0, 1))
        val short = source()
        assertEquals(0, short.open(spec(version.size)))
        assertEquals(0, short.read(output, 0, 0))
        assertEquals(C.RESULT_END_OF_INPUT, short.read(output, 0, 1))
        assertThrows(DataSourceException::class.java) { short.open(spec(version.size + 1)) }
        assertEquals(0, source(fileVersion(0)).open(spec(0)))
    }

    @Test fun rapidOpenAndCloseCancelExactlyTheActiveCallAndIgnoreLateBytes() {
        val data = source()
        val pool = Executors.newSingleThreadExecutor()
        try {
            for (reopen in listOf(true, false)) {
                val waiting = CompletableFuture<String>()
                val release = CountDownLatch(1)
                hook = { waiting.complete(it.id); release.await(3, TimeUnit.SECONDS) }
                data.open(spec(0, 8))
                val old = ByteArray(8) { 99 }
                val read = pool.submit<Int> { data.read(old, 0, 8) }
                val id = waiting.get(3, TimeUnit.SECONDS)
                if (reopen) {
                    data.open(spec(88, 1))
                    data.open(spec(99, 1))
                } else data.close()
                assertEquals(id, cancelled.last())
                release.countDown()
                assertTrue(assertThrows(ExecutionException::class.java) { read.get(2, TimeUnit.SECONDS) }.cause is InterruptedIOException)
                assertArrayEquals(ByteArray(8) { 99 }, old)
                if (reopen) {
                    hook = {}
                    val target = ByteArray(1)
                    data.read(target, 0, 1)
                    assertEquals(99.toByte(), target.single())
                }
            }
            assertEquals(2, cancelled.distinct().size)
        } finally { pool.shutdownNow() }
    }

    @Test fun abortLatchesAndInvalidatesOnlyOnce() {
        val data = source()
        data.open(spec(0))
        hook = { throw MediaVersionMismatchException() }
        assertThrows(MediaVersionMismatchException::class.java) { data.read(ByteArray(8), 0, 8) }
        assertThrows(MediaVersionMismatchException::class.java) { data.open(spec(90)) }
        assertEquals(1, invalidations)
    }

    @Test fun epochDuringReadOrWithCachedBytesCannotReachExtractor() {
        for (during in listOf(true, false)) {
            val data = source()
            data.open(spec(1, 32))
            if (during) hook = { api.mediaRevision++ }
            else {
                hook = {}
                data.read(ByteArray(1), 0, 1)
                api.mediaRevision++
            }
            val dst = ByteArray(3)
            assertThrows(MediaVersionMismatchException::class.java) { data.read(dst, 0, 3) }
            assertArrayEquals(ByteArray(3), dst)
        }
        assertEquals(2, invalidations)
    }

    @Test fun cachedReadsRespectPathPause() {
        val data = source()
        data.open(spec(0, 9))
        data.read(ByteArray(1), 0, 1)
        paused = true
        assertThrows(IOException::class.java) { data.read(ByteArray(1), 0, 1) }
        assertThrows(IOException::class.java) { data.open(spec(1)) }
        assertEquals(1, requests.size)
    }
}
