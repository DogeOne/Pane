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
    private var generation = 0L
    private val cache = object : LruCache<ThumbnailKey, Preview>(bytes) {
        override fun sizeOf(key: ThumbnailKey, value: Preview) = value.bitmap.asAndroidBitmap().allocationByteCount
    }

    operator fun get(key: ThumbnailKey): Preview? = cache.get(key)
    suspend fun load(key: ThumbnailKey, fetch: suspend () -> Preview): Preview =
        get(key) ?: permits.withPermit {
            val ticket = generation
            get(key) ?: fetch().also {
                currentCoroutineContext().ensureActive()
                if (ticket == generation) cache.put(key, it)
            }
        }

    fun clear() {
        generation++
        cache.evictAll()
    }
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

internal const val FILMSTRIP_DETAIL_THRESHOLD_MS = 10_000L
internal const val FILMSTRIP_SHORT_WINDOW_LIMIT_MS = 60 * 60_000L
internal const val FILMSTRIP_WINDOW_5M_MS = 5 * 60_000L
internal const val FILMSTRIP_WINDOW_10M_MS = 10 * 60_000L
internal const val FILMSTRIP_CHUNK_FRAME_COUNT = 60
internal const val FILMSTRIP_CHUNK_FRAME_WIDTH = 120
internal const val FILMSTRIP_MIN_WINDOW_SPAN_MS = 4L
internal const val FILMSTRIP_BYTE_BUDGET = 16 shl 20

internal data class OverviewSpec(val count: Int?, val width: Int?)
internal fun overviewSpec(durationMs: Long) =
    if (durationMs > FILMSTRIP_WINDOW_10M_MS) OverviewSpec(24, 96) else OverviewSpec(null, null)

internal suspend fun <T> retryFilmstrip(onBusy: suspend () -> Unit = {}, load: suspend () -> T): T {
    for (attempt in 0..2) {
        try {
            return load()
        } catch (e: LanFailure) {
            if (e.status != 429 || attempt == 2) throw e
            delay(600L shl attempt)
            onBusy()
        }
    }
    error("Unreachable")
}

internal data class SpriteWindowSpec(
    val index: Int,
    val startMs: Long,
    val endMs: Long,
    val frameCount: Int = FILMSTRIP_CHUNK_FRAME_COUNT,
    val frameWidth: Int = FILMSTRIP_CHUNK_FRAME_WIDTH
)

private fun buildSpriteWindowSpec(index: Int, startMs: Long, endMs: Long): SpriteWindowSpec? {
    val span = endMs - startMs
    if (span < FILMSTRIP_MIN_WINDOW_SPAN_MS) return null
    val count = minOf(FILMSTRIP_CHUNK_FRAME_COUNT.toLong(), span).toInt().coerceAtLeast(4)
    return SpriteWindowSpec(index, startMs, endMs, count, FILMSTRIP_CHUNK_FRAME_WIDTH)
}

internal data class SpriteWindow(
    val index: Int,
    val startMs: Long,
    val endMs: Long,
    val sprite: Sprite
) {
    fun covers(ms: Long, durationMs: Long = endMs): Boolean =
        sprite.times.isNotEmpty() && (ms in startMs until endMs || (endMs == durationMs && ms == durationMs))
}

internal fun needsDetailFilmstrip(durationMs: Long, globalFrameCount: Int): Boolean {
    if (durationMs <= 0L) return false
    return if (globalFrameCount >= 2) durationMs / globalFrameCount > FILMSTRIP_DETAIL_THRESHOLD_MS
        else durationMs > 10 * 60_000L
}

internal fun detailWindowSizeMs(durationMs: Long, globalFrameCount: Int): Long? {
    if (!needsDetailFilmstrip(durationMs, globalFrameCount)) return null
    return if (durationMs <= FILMSTRIP_SHORT_WINDOW_LIMIT_MS) FILMSTRIP_WINDOW_5M_MS
        else FILMSTRIP_WINDOW_10M_MS
}

internal fun planFilmstripWindow(durationMs: Long, timestampMs: Long, globalFrameCount: Int): SpriteWindowSpec? {
    val windowSize = detailWindowSizeMs(durationMs, globalFrameCount) ?: return null
    val clamped = timestampMs.coerceIn(0L, (durationMs - 1L).coerceAtLeast(0L))
    val index = (clamped / windowSize).toInt()
    val startMs = index * windowSize
    val endMs = minOf(startMs + windowSize, durationMs)
    return buildSpriteWindowSpec(index, startMs, endMs)
}

internal fun planFilmstripWindows(durationMs: Long, globalFrameCount: Int): List<SpriteWindowSpec> {
    val windowSize = detailWindowSizeMs(durationMs, globalFrameCount) ?: return emptyList()
    return buildList {
        var index = 0
        var startMs = 0L
        while (startMs < durationMs) {
            val endMs = minOf(startMs + windowSize, durationMs)
            buildSpriteWindowSpec(index, startMs, endMs)?.let(::add)
            startMs += windowSize
            index++
        }
    }
}

internal data class FilmstripDeck(
    val global: Sprite? = null,
    val chunks: List<SpriteWindow> = emptyList()
) {
    val covered = chunks.filter { it.sprite.times.isNotEmpty() && it.endMs > it.startMs }.sortedBy { it.startMs }
    val hasAny: Boolean get() = global != null || chunks.any { it.sprite.times.isNotEmpty() }

    fun resolve(ms: Long, durationMs: Long): Pair<Sprite, Int>? {
        val chunk = chunks.firstOrNull { it.covers(ms, durationMs) }
        if (chunk != null) return chunk.sprite to frameIndex(chunk.sprite.times, ms)
        val fallback = global?.takeIf { it.times.isNotEmpty() } ?: return null
        return fallback to frameIndex(fallback.times, ms)
    }

    fun targetTileIntervalMs(durationMs: Long): Long? {
        if (durationMs <= 0L) return null
        val count = global?.times?.size ?: 0
        val detailWindow = detailWindowSizeMs(durationMs, count)
        if (detailWindow != null) return (detailWindow / FILMSTRIP_CHUNK_FRAME_COUNT).coerceAtLeast(1_000L)
        if (count >= 2) return (durationMs / count).coerceAtLeast(1_000L)
        return null
    }
}

internal class SpriteChunkCache(private val budget: Int = FILMSTRIP_BYTE_BUDGET) {
    private val entries = LinkedHashMap<Int, SpriteWindow>(8, 0.75f, true)
    private val Sprite.bytes get() = bitmap.asAndroidBitmap().allocationByteCount.toLong()
    private var globalBytes = 0L

    operator fun get(index: Int): SpriteWindow? = entries[index]

    fun reserveOverview(sprite: Sprite): List<SpriteWindow> {
        globalBytes = sprite.bytes
        return trim()
    }

    fun put(window: SpriteWindow): List<SpriteWindow> {
        entries[window.index] = window
        return trim()
    }

    private fun trim(): List<SpriteWindow> {
        var bytes = globalBytes + entries.values.sumOf { it.sprite.bytes }
        val iterator = entries.values.iterator()
        while (bytes > budget && iterator.hasNext()) {
            bytes -= iterator.next().sprite.bytes
            iterator.remove()
        }
        return snapshot()
    }

    fun snapshot(): List<SpriteWindow> = entries.values.toList()

    fun clear() {
        globalBytes = 0
        entries.clear()
    }
}

internal suspend fun PaneLanApi.sprite(
    share: String, path: String, version: FileVersion,
    frameCount: Int? = null, frameWidth: Int? = null, startMs: Long? = null, endMs: Long? = null
): Sprite {
    val strip = freshGrant(share, path, version).withId { id ->
        request { filmstrip(id, version, frameCount, frameWidth, startMs, endMs, it) }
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
