package dev.pane.app.remote

import android.media.MediaCodec
import android.media.MediaFormat
import android.os.Build
import android.view.Surface
import java.io.Closeable
import kotlin.concurrent.thread

internal interface RemoteFrameSink : Closeable {
    fun submit(frame: RemoteFrame)
}

/** Feed Annex-B access units on the stream thread. Drain independently so the last frame
 * of an idle desktop renders immediately, even if the next packet is a distant heartbeat. */
internal class RemoteVideoDecoder(width: Int, height: Int, surface: Surface) : RemoteFrameSink {
    private val codec: MediaCodec
    private val output: Thread
    @Volatile private var closed = false
    @Volatile private var failure: Exception? = null
    private var synchronizedVideo = false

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
                    if (index >= 0) codec.releaseOutputBuffer(index, true)
                }
            } catch (e: Exception) {
                if (!closed) failure = e
            }
        }
    }

    @Synchronized override fun submit(frame: RemoteFrame) {
        failure?.let { throw it }
        if (closed || frame.payload.isEmpty()) return
        val key = frame.flags and FLAG_KEYFRAME != 0
        val config = frame.flags and FLAG_CONFIG != 0
        if (!synchronizedVideo && !key && !config) return
        val index = codec.dequeueInputBuffer(15_000)
        if (index < 0) {
            // A dropped reference picture makes subsequent deltas unsafe.
            synchronizedVideo = false
            return
        }
        checkNotNull(codec.getInputBuffer(index)).apply { clear(); put(frame.payload) }
        // A keyframe can include inline SPS/PPS. Marking it CONFIG would discard its picture.
        val flags = when {
            key -> MediaCodec.BUFFER_FLAG_KEY_FRAME
            config -> MediaCodec.BUFFER_FLAG_CODEC_CONFIG
            else -> 0
        }
        codec.queueInputBuffer(index, 0, frame.payload.size, frame.ptsUs, flags)
        synchronizedVideo = true
    }

    @Synchronized override fun close() {
        if (closed) return
        closed = true
        try {
            output.join(100)
            codec.stop()
        } catch (_: IllegalStateException) {
            // An invalidated surface can leave a codec in the error state.
        } finally {
            codec.release()
        }
    }
}
