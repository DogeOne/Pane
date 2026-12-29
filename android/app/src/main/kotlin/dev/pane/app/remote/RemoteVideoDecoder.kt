package dev.pane.app.remote

import android.media.MediaCodec
import android.media.MediaFormat
import android.os.Build
import android.view.Surface
import java.io.Closeable
import kotlin.concurrent.thread

/** close() can race submission on the stream thread. It must return with the surface released. */
internal interface RemoteFrameSink : Closeable {
    fun submit(frame: RemoteFrame)
}

/** A standalone SPS/PPS config is not a reference picture, even if the codec accepts it. */
internal class RemoteFrameGate {
    private var synchronizedVideo = false

    fun feed(frame: RemoteFrame, enqueue: (Int) -> Boolean) {
        if (frame.payload.isEmpty()) return
        val key = frame.flags and FLAG_KEYFRAME != 0
        val config = frame.flags and FLAG_CONFIG != 0
        if (!synchronizedVideo && !key && !config) return
        // A keyframe can include inline SPS/PPS. Marking it CONFIG would discard its picture.
        val flags = when {
            key -> MediaCodec.BUFFER_FLAG_KEY_FRAME
            config -> MediaCodec.BUFFER_FLAG_CODEC_CONFIG
            else -> 0
        }
        if (!enqueue(flags)) synchronizedVideo = false
        else if (key) synchronizedVideo = true
    }
}

/** Feed Annex-B access units on the stream thread. Drain independently so the last frame
 * of an idle desktop renders immediately, even if the next packet is a distant heartbeat. */
internal class RemoteVideoDecoder(width: Int, height: Int, surface: Surface, rendered: () -> Unit) : RemoteFrameSink {
    private val codec: MediaCodec
    private val output: Thread
    @Volatile private var closed = false
    @Volatile private var failure: Exception? = null
    private val gate = RemoteFrameGate()
    private val renderLock = Any()

    init {
        fun start(lowLatency: Boolean): MediaCodec {
            val decoder = MediaCodec.createDecoderByType(MediaFormat.MIMETYPE_VIDEO_AVC)
            try {
                val format = MediaFormat.createVideoFormat(MediaFormat.MIMETYPE_VIDEO_AVC, width, height)
                format.setInteger(MediaFormat.KEY_MAX_INPUT_SIZE, MAX_FRAME_BYTES)
                if (Build.VERSION.SDK_INT >= 30 && lowLatency) format.setInteger(MediaFormat.KEY_LOW_LATENCY, 1)
                decoder.configure(format, surface, null, 0)
                decoder.start()
                return decoder
            } catch (e: Exception) {
                decoder.release()
                throw e
            }
        }
        codec = if (Build.VERSION.SDK_INT < 30) start(false) else try {
            start(true)
        } catch (_: Exception) {
            start(false)
        }
        output = thread(name = "Pane AVC output") {
            val info = MediaCodec.BufferInfo()
            try {
                while (!closed) {
                    val index = codec.dequeueOutputBuffer(info, 5_000)
                    if (index >= 0) synchronized(renderLock) {
                        if (!closed) {
                            codec.releaseOutputBuffer(index, true)
                            if (info.size > 0) rendered()
                        }
                    }
                }
            } catch (e: Exception) {
                if (!closed) failure = e
            }
        }
    }

    @Synchronized override fun submit(frame: RemoteFrame) {
        if (closed) return
        failure?.let { throw it }
        gate.feed(frame) { flags ->
            val index = codec.dequeueInputBuffer(15_000)
            if (index < 0) return@feed false
            checkNotNull(codec.getInputBuffer(index)).apply { clear(); put(frame.payload) }
            codec.queueInputBuffer(index, 0, frame.payload.size, frame.ptsUs, flags)
            true
        }
    }

    @Synchronized override fun close() {
        if (closed) return
        // Output never acquires the submit lock. Exclude late renders even if dequeue outlasts join.
        synchronized(renderLock) { closed = true }
        try {
            output.join(100)
            codec.stop()
        } catch (_: InterruptedException) {
            Thread.currentThread().interrupt()
        } catch (_: IllegalStateException) {
            // An invalidated surface can leave a codec in the error state.
        } finally {
            codec.release()
        }
    }
}
