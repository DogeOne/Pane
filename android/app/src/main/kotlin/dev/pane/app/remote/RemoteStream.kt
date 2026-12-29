package dev.pane.app.remote

import dev.pane.app.transport.InvalidResponse
import java.io.DataInputStream
import java.io.InputStream
import java.nio.ByteBuffer

const val FLAG_KEYFRAME = 0x01
const val FLAG_CONFIG = 0x02
internal const val MAX_FRAME_BYTES = 2_097_152

data class RemoteFrame(val flags: Int, val ptsUs: Long, val payload: ByteArray)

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
