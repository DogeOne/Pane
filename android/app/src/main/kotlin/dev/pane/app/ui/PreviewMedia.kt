package dev.pane.app.ui

import android.graphics.BitmapFactory
import android.graphics.ImageDecoder
import android.util.LruCache
import androidx.compose.ui.graphics.ImageBitmap
import androidx.compose.ui.graphics.asAndroidBitmap
import androidx.compose.ui.graphics.asImageBitmap
import dev.pane.app.api.*
import dev.pane.app.protocol.FileVersion
import dev.pane.app.transport.InvalidResponse
import dev.pane.app.transport.MediaCall
import kotlinx.coroutines.*
import kotlinx.coroutines.sync.Semaphore
import kotlinx.coroutines.sync.withPermit
import java.nio.ByteBuffer
import dev.pane.app.transport.withCall

internal data class ThumbnailKey(val hostId: String, val version: FileVersion, val maxSize: Int = 320)
internal data class Preview(val bitmap: ImageBitmap, val durationMs: Long?)

internal class ThumbnailStore(bytes: Int = 24 shl 20) {
    private val permits = Semaphore(3)
    private val cache = object : LruCache<ThumbnailKey, Preview>(bytes) {
        override fun sizeOf(key: ThumbnailKey, value: Preview) = value.bitmap.asAndroidBitmap().allocationByteCount
    }

    operator fun get(key: ThumbnailKey): Preview? = cache.get(key)
    suspend fun load(key: ThumbnailKey, fetch: suspend () -> Preview): Preview =
        get(key) ?: permits.withPermit {
            get(key) ?: fetch().also {
                currentCoroutineContext().ensureActive()
                cache.put(key, it)
            }
        }

    fun clear() = cache.evictAll()
}

internal suspend fun <T> request(block: (MediaCall) -> T): T = withCall(block)

internal suspend fun PaneLanApi.freshGrant(share: String, path: String, expected: FileVersion): FileGrant {
    suspend fun resolve(): Entry {
        val entry = request { stat(share, path, it) }
        if (entry.directory || entry.version != expected || entry.name != path.substringAfterLast('/'))
            throw MediaVersionMismatchException()
        return entry
    }
    return FileGrant(resolve(), ::resolve)
}

private fun jpeg(bytes: ByteArray, width: Int, height: Int): ImageBitmap {
    val bounds = BitmapFactory.Options().apply { inJustDecodeBounds = true }
    BitmapFactory.decodeStream(bytes.inputStream(), null, bounds)
    if (bounds.outMimeType != "image/jpeg" || bounds.outWidth != width || bounds.outHeight != height)
        throw InvalidResponse("Invalid preview dimensions")
    return BitmapFactory.decodeByteArray(bytes, 0, bytes.size)?.asImageBitmap() ?: throw InvalidResponse("Invalid JPEG")
}

internal suspend fun PaneLanApi.preview(entry: Entry, size: Int, renew: suspend () -> Entry): Preview {
    val thumb = FileGrant(entry, renew).withId { id ->
        request { thumbnail(id, entry.version, size, it) }
    }
    return withContext(Dispatchers.Default) {
        Preview(jpeg(thumb.bytes, thumb.width, thumb.height), thumb.durationMs)
    }
}

internal data class Sprite(val bitmap: ImageBitmap, val width: Int, val height: Int, val columns: Int,
                           val times: List<Long>)

internal suspend fun PaneLanApi.sprite(share: String, path: String, version: FileVersion): Sprite {
    val strip = freshGrant(share, path, version).withId { id ->
        request { filmstrip(id, version, call = it) }
    }
    return withContext(Dispatchers.Default) {
        val bitmap = jpeg(strip.bytes, strip.frameWidth * strip.cols, strip.frameHeight * strip.rows)
        Sprite(bitmap, strip.frameWidth, strip.frameHeight, strip.cols, strip.timestampsMs)
    }
}

internal const val MAX_IMAGE_BYTES = 24L shl 20

// Every direct open owns a fresh connection. Never append data from a replacement epoch.
internal suspend fun PaneLanApi.readOriginal(item: Selection, limit: Long,
                                             consume: (ByteArray) -> Unit) {
    val version = item.entry.version
    val grant = freshGrant(item.path.shareId, item.path.relativePath, version)
    val size = minOf(version.size, limit)
    var offset = 0L
    while (offset < size) {
        currentCoroutineContext().ensureActive()
        val length = minOf(1L shl 20, size - offset).toInt()
        val bytes = grant.withId { id -> request { originalRange(id, version, offset, length, it) } }
        requireActive()
        if (mediaRevision != 0L || bytes.size != length) throw MediaVersionMismatchException()
        consume(bytes)
        offset += length
    }
    currentCoroutineContext().ensureActive()
    requireActive()
}

internal suspend fun PaneLanApi.image(share: String, path: String, version: FileVersion): ImageBitmap {
    require(version.size in 1..MAX_IMAGE_BYTES)
    val grant = freshGrant(share, path, version)
    val bytes = ByteArray(version.size.toInt())
    var at = 0
    while (at < bytes.size) {
        val length = minOf(1 shl 20, bytes.size - at)
        val chunk = grant.withId { id -> request { originalRange(id, version, at.toLong(), length, it) } }
        chunk.copyInto(bytes, at)
        at += chunk.size
    }
    return withContext(Dispatchers.Default) {
        // ImageDecoder applies EXIF orientation. Bound decoded pixels separately from compressed size.
        ImageDecoder.decodeBitmap(ImageDecoder.createSource(ByteBuffer.wrap(bytes))) { decoder, info, _ ->
            val (w, h) = info.size.run { width to height }
            require(w > 0 && h > 0)
            var sample = 1
            while (w.toLong() / sample * (h / sample) > 6_000_000 || maxOf(w, h) / sample > 4096)
                sample *= 2
            decoder.setTargetSampleSize(sample)
        }.asImageBitmap()
    }
}
