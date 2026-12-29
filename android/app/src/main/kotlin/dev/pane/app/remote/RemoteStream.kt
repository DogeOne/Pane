package dev.pane.app.remote

import dev.pane.app.transport.InvalidResponse
import java.io.DataInputStream
import java.io.InputStream
import java.nio.ByteBuffer
import java.nio.ByteOrder

const val FLAG_KEYFRAME = 0x01
const val FLAG_CONFIG = 0x02
internal const val MAX_FRAME_BYTES = 2_097_152

data class RemoteFrame(val flags: Int, val ptsUs: Long, val payload: ByteArray)

const val FLAG_AUDIO_CONFIG = 0x01
const val FLAG_AUDIO_FRAME = 0x02
const val FLAG_AUDIO_HEARTBEAT = 0x04
internal const val MAX_AUDIO_BYTES = 65_536

// Audio has its own little-endian header. Video's length prefix is big-endian.
object RemoteAudioReader {
    fun readFrame(input: InputStream): RemoteFrame? {
        val flags = input.read()
        if (flags == -1) return null
        val data = DataInputStream(input)
        val fields = ByteBuffer.wrap(ByteArray(12).also(data::readFully)).order(ByteOrder.LITTLE_ENDIAN)
        val pts = fields.long
        val size = fields.int
        val valid = when (flags) {
            FLAG_AUDIO_CONFIG -> size == 2
            FLAG_AUDIO_FRAME -> size in 1..MAX_AUDIO_BYTES
            FLAG_AUDIO_HEARTBEAT -> size == 0
            else -> false
        }
        if (!valid) throw InvalidResponse("Invalid remote audio header")
        val payload = ByteArray(size).also(data::readFully)
        if (flags == FLAG_AUDIO_CONFIG && !payload.contentEquals(byteArrayOf(0x11, 0x90.toByte())))
            throw InvalidResponse("Unsupported remote audio format")
        return RemoteFrame(flags, pts, payload)
    }
}

object RemoteStreamReader {
    fun readFrame(input: InputStream): RemoteFrame? {
        val first = input.read()
        if (first == -1) return null
        val data = DataInputStream(input)
        val header = ByteArray(13)
        header[0] = first.toByte()
        data.readFully(header, 1, 3)
        val fields = ByteBuffer.wrap(header)
        val length = fields.int
        // The high bit of an unsigned length also exceeds our allocation limit.
        if (length !in 0..MAX_FRAME_BYTES) throw InvalidResponse("Invalid remote frame length")
        data.readFully(header, 4, 9)
        return RemoteFrame(fields.get().toInt() and 255, fields.long, ByteArray(length).also { data.readFully(it) })
    }
}
