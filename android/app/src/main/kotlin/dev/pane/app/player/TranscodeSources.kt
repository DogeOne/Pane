@file:androidx.annotation.OptIn(androidx.media3.common.util.UnstableApi::class)

package dev.pane.app.player

import android.net.Uri
import androidx.media3.common.C
import androidx.media3.common.MediaItem
import androidx.media3.datasource.*
import androidx.media3.exoplayer.hls.HlsMediaSource
import androidx.media3.exoplayer.source.MediaSource
import androidx.media3.exoplayer.source.ProgressiveMediaSource
import androidx.media3.extractor.DefaultExtractorsFactory
import androidx.media3.exoplayer.upstream.DefaultLoadErrorHandlingPolicy
import androidx.media3.extractor.*
import androidx.media3.extractor.mp4.FragmentedMp4Extractor
import androidx.media3.extractor.text.DefaultSubtitleParserFactory
import dev.pane.app.api.*
import dev.pane.app.transport.MediaCall
import kotlinx.coroutines.*
import java.io.Closeable
import java.io.IOException
import java.io.InterruptedIOException
import java.util.TreeMap
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.atomic.AtomicBoolean
import java.util.concurrent.atomic.AtomicReference
import kotlin.math.roundToLong

/** One lifetime for all Exo loaders created for one server session, including HLS reloads. */
internal class MediaLoads(val api: PaneLanApi, val renewal: GrantRenewal, val invalidated: () -> Unit) : Closeable {
    private val revision = api.mediaRevision
    private val closed = AtomicBoolean()
    private val calls = ConcurrentHashMap<MediaCall, Boolean>()
    private val sequential = CoroutineScope(SupervisorJob() + Dispatchers.IO)
    @Volatile private var range: PaneRangeDataSource? = null

    fun verify() {
        if (closed.get()) throw InterruptedIOException()
        if (api.mediaRevision != revision) {
            invalidated()
            throw MediaVersionMismatchException()
        }
        api.requireActive()
    }

    fun <T> fetch(call: MediaCall, segment: Boolean = true, block: () -> T): T {
        calls[call] = segment
        try {
            verify()
            return block().also { verify() }
        } catch (e: MediaVersionMismatchException) {
            invalidated()
            throw e
        } catch (e: Exception) {
            if (e is IOException) throw e
            throw IOException("Media load failed", e)
        } finally {
            calls.remove(call)
        }
    }

    fun next(session: String, sequence: Long) = sequential.async {
        val call = MediaCall()
        fetch(call) { api.pullFmp4Segment(session, sequence, call) }
    }

    fun original(entry: Entry, audioOnly: Boolean = false): MediaSource {
        val factory = DataSource.Factory {
            PaneRangeDataSource(api, entry.fileId, entry.version, revision, invalidated).also { range = it }
        }
        val extractors = DefaultExtractorsFactory().setConstantBitrateSeekingEnabled(audioOnly)
        return ProgressiveMediaSource.Factory(factory, extractors).createMediaSource(MediaItem.fromUri("pane://media/original"))
    }

    fun cancelRead() {
        range?.cancelPending()
        calls.forEach { (call, segment) ->
            if ((segment || closed.get()) && calls.remove(call) != null) api.cancel(call)
        }
    }

    override fun close() {
        closed.set(true)
        sequential.cancel()
        cancelRead()
        range?.close()
    }
}

/** Only pulled moof/mdat pairs enter this index. FFmpeg emits default_base_moof and local tfdt. */
internal class FragmentWindow(
    private val init: Fragment,
    private val loads: MediaLoads,
    private val update: (Timeline) -> Unit
) : SeekMap {
    private val parts = TreeMap<Long, Fragment>()
    private var nextOffset = init.bytes.size.toLong()
    private var nextSequence = 1L
    private var pending: Deferred<Fragment>? = null
    private var ended = false
    private val base = init.timeline.start
    override fun isSeekable() = true
    override fun getDurationUs() = (init.timeline.duration - base) * 1000

    @Synchronized override fun getSeekPoints(timeUs: Long): SeekMap.SeekPoints {
        val target = base + timeUs / 1000
        val part = parts.entries.lastOrNull { it.value.timeline.segmentStart <= target }
            ?: parts.firstEntry()
        return SeekMap.SeekPoints(if (part == null) SeekPoint.START
            else SeekPoint((part.value.timeline.segmentStart - base) * 1000, part.key))
    }

    @Synchronized private fun append(segment: Fragment) {
        if (segment.timeline.duration != init.timeline.duration || segment.timeline.start != base ||
            segment.sequence != nextSequence) throw IOException("Invalid fragment timeline")
        parts[nextOffset] = segment
        nextOffset = Math.addExact(nextOffset, segment.bytes.size.toLong())
        nextSequence++
        ended = segment.last
        while (parts.size > 1 && nextOffset - parts.firstKey() > 24L * 1024 * 1024) parts.pollFirstEntry()
        val first = parts.getValue(parts.firstKey())
        val start = if (first.sequence == 1L) base else first.timeline.segmentStart
        update(segment.timeline.copy(start = start))
    }

    private inner class Stream : BaseDataSource(true) {
        private var uri: Uri? = null
        private var offset = 0L
        override fun getUri() = uri
        override fun open(dataSpec: DataSpec): Long {
            transferInitializing(dataSpec)
            loads.verify()
            uri = dataSpec.uri
            offset = dataSpec.position
            transferStarted(dataSpec)
            return C.LENGTH_UNSET.toLong()
        }
        override fun read(buffer: ByteArray, position: Int, length: Int): Int {
            if (length == 0) return 0
            loads.verify()
            if (offset == nextOffset) {
                if (ended) return C.RESULT_END_OF_INPUT
                // An in-window Exo seek may interrupt the loader thread. Keep its next sequential
                // fragment in the session scope so a rewind cannot lose or request a sequence twice.
                val pull = pending ?: loads.next(init.sessionId, nextSequence).also { pending = it }
                val next = try { runBlocking { pull.await() } }
                    catch (_: InterruptedException) { throw InterruptedIOException() }
                    catch (_: CancellationException) { throw InterruptedIOException() }
                append(next)
                pending = null
            }
            val cached = synchronized(this@FragmentWindow) { parts.floorEntry(offset) }
            val data = cached?.value?.bytes ?: init.bytes
            val index = offset - (cached?.key ?: 0L)
            if (index !in 0 until data.size.toLong()) throw IOException("Fragment left window")
            val count = minOf(length, data.size - index.toInt())
            loads.verify()
            data.copyInto(buffer, position, index.toInt(), index.toInt() + count)
            offset += count
            bytesTransferred(count)
            return count
        }
        override fun close() {
            if (uri != null) {
                uri = null
                transferEnded()
            }
        }
    }

    fun mediaSource(): MediaSource {
        val extractors = ExtractorsFactory {
            arrayOf(object : ForwardingExtractor(FragmentedMp4Extractor(DefaultSubtitleParserFactory())) {
                override fun init(output: ExtractorOutput) {
                    super.init(object : ForwardingExtractorOutput(output) {
                        override fun seekMap(seekMap: SeekMap) = super.seekMap(this@FragmentWindow)
                    })
                }
            })
        }
        // Sequential pulls cannot be retried blind. The daemon may have consumed the sequence.
        return ProgressiveMediaSource.Factory(DataSource.Factory { Stream() }, extractors)
            .setLoadErrorHandlingPolicy(DefaultLoadErrorHandlingPolicy(0))
            .createMediaSource(MediaItem.fromUri("pane://media/stream.mp4"))
    }
}

/** The sequence follows overlapping snapshots. Segment IDs are opaque, even if they look numeric. */
internal class ReadyManifest {
    private var previous = emptyList<ReadySegment>()
    private var sequence = 0L
    private var targetSeconds = 0L

    @Synchronized fun encode(playlist: Playlist): String {
        val parts = playlist.segments
        // paned forces one-second keyframes. Keep the target stable across reloads.
        if (targetSeconds == 0L) targetSeconds = maxOf(1L, (parts.maxOf { it.duration } / 1000.0).roundToLong())
        val dropped = previous.indexOfFirst { it.id == parts.first().id }
        sequence += if (dropped < 0) previous.size else dropped
        previous = parts
        return buildString {
            appendLine("#EXTM3U")
            appendLine("#EXT-X-VERSION:3")
            appendLine("#EXT-X-TARGETDURATION:$targetSeconds")
            appendLine("#EXT-X-MEDIA-SEQUENCE:$sequence")
            appendLine("#EXT-X-START:TIME-OFFSET=0,PRECISE=YES")
            parts.forEachIndexed { i, segment ->
                // AAC may overlap the next video access point. Preserve the original PTS deltas.
                val duration = parts.getOrNull(i + 1)?.let { it.start - segment.start } ?: segment.duration
                appendLine("#EXTINF:${duration / 1000.0},")
                appendLine("${segment.id}.ts")
            }
            if (playlist.timeline.end == playlist.timeline.duration) appendLine("#EXT-X-ENDLIST")
        }
    }
}

internal class ReadyHls(
    initial: Playlist, private val loads: MediaLoads, private val update: (Timeline) -> Unit
) {
    private val session = initial.sessionId
    private val first = AtomicReference<Playlist?>(initial)
    private val manifest = ReadyManifest()
    @Volatile private var ready = initial
    private inner class Resource : BaseDataSource(true) {
        private var data = ByteArray(0)
        private var index = 0
        private var uri: Uri? = null
        private var active: MediaCall? = null
        override fun getUri() = uri
        override fun open(dataSpec: DataSpec): Long {
            transferInitializing(dataSpec)
            val name = dataSpec.uri.lastPathSegment ?: throw IOException()
            val call = MediaCall()
            active = call
            try {
                data = loads.fetch(call, segment = name != "ready.m3u8") {
                    if (name == "ready.m3u8") {
                        val page = first.getAndSet(null) ?: loads.api.getHlsPlaylist(session, call)
                        if (page.timeline.duration != ready.timeline.duration) throw MediaVersionMismatchException()
                        ready = page
                        update(page.timeline)
                        manifest.encode(page).encodeToByteArray()
                    } else {
                        val segment = ready.segments.find { it.id + ".ts" == name } ?: throw IOException("Segment expired")
                        loads.api.getHlsSegment(session, segment.id, call)
                    }
                }
            } finally { active = null }
            if (dataSpec.position > data.size) throw IOException("Invalid HLS offset")
            uri = dataSpec.uri
            index = dataSpec.position.toInt()
            transferStarted(dataSpec)
            return (data.size - index).toLong()
        }
        override fun read(buffer: ByteArray, offset: Int, length: Int): Int {
            loads.verify()
            if (length == 0) return 0
            if (index == data.size) return C.RESULT_END_OF_INPUT
            val count = minOf(data.size - index, length)
            data.copyInto(buffer, offset, index, index + count)
            index += count
            bytesTransferred(count)
            return count
        }
        override fun close() {
            active?.let(loads.api::cancel)
            data = ByteArray(0)
            if (uri != null) {
                uri = null
                transferEnded()
            }
        }
    }

    fun mediaSource(): MediaSource = HlsMediaSource.Factory(DataSource.Factory { Resource() })
        .createMediaSource(MediaItem.fromUri("pane://media/ready.m3u8"))
}
