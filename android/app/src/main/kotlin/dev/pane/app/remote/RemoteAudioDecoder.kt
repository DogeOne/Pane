package dev.pane.app.remote

import android.media.AudioAttributes
import android.media.AudioFormat
import android.media.AudioTrack
import android.media.MediaCodec
import android.media.MediaFormat
import java.io.Closeable
import java.nio.ByteBuffer
import kotlin.concurrent.thread

internal interface RemoteAudioSink : Closeable {
    fun submit(frame: RemoteFrame)
    fun setMuted(muted: Boolean)
}

/** One raw AAC access unit per input buffer. Drain independently during desktop silence.
 * No PCM queue beyond the codec and a short AudioTrack buffer. */
internal class RemoteAudioDecoder(private val failed: () -> Unit) : RemoteAudioSink {
    private var decoder: MediaCodec? = null
    private var track: AudioTrack? = null
    private var output: Thread? = null
    private var muted = false
    @Volatile private var closed = false

    @Synchronized override fun setMuted(muted: Boolean) {
        this.muted = muted
        track?.let { check(it.setVolume(if (muted) 0f else 1f) == AudioTrack.SUCCESS) }
    }

    @Synchronized override fun submit(frame: RemoteFrame) {
        if (closed || frame.flags == FLAG_AUDIO_HEARTBEAT) return
        if (frame.flags == FLAG_AUDIO_CONFIG) {
            if (decoder == null) start(frame.payload)
            return
        }
        val codec = checkNotNull(decoder)
        val index = codec.dequeueInputBuffer(10_000)
        if (index < 0) return // Drop late audio instead of accumulating latency.
        checkNotNull(codec.getInputBuffer(index)).apply { clear(); put(frame.payload) }
        codec.queueInputBuffer(index, 0, frame.payload.size, frame.ptsUs, 0)
    }

    private fun start(config: ByteArray) {
        val rate = 48_000
        val stereo = AudioFormat.CHANNEL_OUT_STEREO
        val pcm = AudioFormat.ENCODING_PCM_16BIT
        val format = MediaFormat.createAudioFormat(MediaFormat.MIMETYPE_AUDIO_AAC, rate, 2).apply {
            setByteBuffer("csd-0", ByteBuffer.wrap(config))
            setInteger(MediaFormat.KEY_PCM_ENCODING, pcm)
            setInteger(MediaFormat.KEY_MAX_INPUT_SIZE, MAX_AUDIO_BYTES)
        }
        // Publish each resource before the next fallible step so close also handles partial startup.
        val codec = MediaCodec.createDecoderByType(MediaFormat.MIMETYPE_AUDIO_AAC)
        decoder = codec
        codec.configure(format, null, null, 0)
        codec.start()
        val minimum = AudioTrack.getMinBufferSize(rate, stereo, pcm)
        check(minimum > 0)
        val sink = AudioTrack.Builder()
            .setAudioAttributes(AudioAttributes.Builder().setUsage(AudioAttributes.USAGE_MEDIA)
                .setContentType(AudioAttributes.CONTENT_TYPE_UNKNOWN).build())
            .setAudioFormat(AudioFormat.Builder().setSampleRate(rate).setChannelMask(stereo).setEncoding(pcm).build())
            .setPerformanceMode(AudioTrack.PERFORMANCE_MODE_LOW_LATENCY)
            .setBufferSizeInBytes(maxOf(minimum, 2 * 1024 * 4))
            .build()
        track = sink
        setMuted(muted)
        sink.play()
        output = thread(name = "Pane AAC output") {
            try {
                drain(codec, sink)
            } catch (_: Exception) {
                if (!closed) failed()
            }
        }
    }

    private fun drain(codec: MediaCodec, sink: AudioTrack) {
        val info = MediaCodec.BufferInfo()
        while (!closed) {
            val index = codec.dequeueOutputBuffer(info, 5_000)
            if (index < 0) continue
            try {
                if (info.size == 0) continue
                val buffer = checkNotNull(codec.getOutputBuffer(index))
                buffer.position(info.offset).limit(info.offset + info.size)
                while (!closed && buffer.hasRemaining()) {
                    val written = sink.write(buffer, buffer.remaining(), AudioTrack.WRITE_NON_BLOCKING)
                    check(written >= 0)
                    if (written == 0) Thread.sleep(2)
                }
            } finally {
                codec.releaseOutputBuffer(index, false)
            }
        }
    }

    @Synchronized override fun close() {
        if (closed) return
        closed = true
        // Only bounded dequeue and nonblocking writes on the output thread. It never takes this lock.
        val worker = output
        var interrupted = false
        while (worker?.isAlive == true) {
            try { worker.join() } catch (_: InterruptedException) { interrupted = true }
        }
        if (interrupted) Thread.currentThread().interrupt()
        runCatching { track?.pause() }
        runCatching { track?.flush() }
        try {
            track?.release()
        } finally {
            decoder?.release()
        }
    }
}
