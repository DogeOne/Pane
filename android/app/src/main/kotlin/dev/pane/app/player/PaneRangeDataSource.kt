@file:androidx.annotation.OptIn(androidx.media3.common.util.UnstableApi::class)

package dev.pane.app.player

import android.net.Uri
import androidx.media3.common.C
import androidx.media3.common.PlaybackException
import androidx.media3.datasource.BaseDataSource
import androidx.media3.datasource.DataSourceException
import androidx.media3.datasource.DataSpec
import dev.pane.app.api.MediaVersionMismatchException
import dev.pane.app.api.RangeApi
import dev.pane.app.protocol.FileVersion
import dev.pane.app.transport.MediaCall
import java.io.IOException
import java.io.InterruptedIOException

/** One immutable source pin per MediaSource. Never hold the state lock during a network read. */
class PaneRangeDataSource(
    private val api: RangeApi,
    private val fileId: String,
    private val version: FileVersion,
    private val revision: Long = api.mediaRevision,
    private val invalidated: () -> Unit = {}
) : BaseDataSource(true) {
    private var uri: Uri? = null
    private var cursor = 0L
    private var remaining = 0L
    private var buffer = ByteArray(0)
    private var index = 0
    private var pending: MediaCall? = null
    private var stale = false

    @Synchronized override fun getUri() = uri

    @Synchronized override fun open(dataSpec: DataSpec): Long {
        close()
        transferInitializing(dataSpec)
        checkPin()
        if (dataSpec.position !in 0..version.size)
            throw DataSourceException(PlaybackException.ERROR_CODE_IO_READ_POSITION_OUT_OF_RANGE)
        cursor = dataSpec.position
        remaining = version.size - cursor
        if (dataSpec.length != C.LENGTH_UNSET.toLong()) remaining = minOf(remaining, dataSpec.length)
        uri = dataSpec.uri
        transferStarted(dataSpec)
        return remaining
    }

    private fun checkPin() {
        if (stale || revision != api.mediaRevision) invalidate()
        api.requireActive()
    }

    @Synchronized private fun invalidate(): Nothing {
        if (!stale) {
            stale = true
            cancelPending()
            invalidated()
        }
        throw MediaVersionMismatchException()
    }

    private fun copy(dst: ByteArray, offset: Int, count: Int): Int {
        val n = minOf(count, buffer.size - index)
        buffer.copyInto(dst, offset, index, index + n)
        index += n
        cursor += n
        remaining -= n
        bytesTransferred(n)
        return n
    }

    override fun read(buffer: ByteArray, offset: Int, length: Int): Int {
        if (length == 0) return 0
        val call: MediaCall
        val start: Long
        val size: Int
        synchronized(this) {
            checkPin()
            if (uri == null) throw InterruptedIOException()
            if (remaining == 0L) return C.RESULT_END_OF_INPUT
            if (index < this.buffer.size) return copy(buffer, offset, length)
            check(pending == null)
            start = cursor
            size = minOf(remaining, 512L * 1024).toInt()
            call = MediaCall()
            pending = call
        }
        try {
            val result = if (start > 0 && version.size - start == size.toLong())
                api.tailRead(fileId, version, size, call)
            else api.originalRange(fileId, version, start, size, call)
            synchronized(this) {
                checkPin()
                if (pending !== call) throw InterruptedIOException()
                if (result.size != size) throw IOException("Incomplete range")
                this.buffer = result
                index = 0
                return copy(buffer, offset, length)
            }
        } catch (_: MediaVersionMismatchException) {
            invalidate()
        } catch (e: Exception) {
            if (revision != api.mediaRevision) invalidate()
            if (e is IOException) throw e
            throw IOException("Original read failed", e)
        } finally {
            synchronized(this) { if (pending === call) pending = null }
        }
    }

    @Synchronized internal fun cancelPending() {
        val old = pending
        pending = null
        buffer = ByteArray(0)
        index = 0
        if (old != null) api.cancel(old)
    }

    @Synchronized override fun close() {
        cancelPending()
        if (uri != null) {
            uri = null
            transferEnded()
        }
    }
}
