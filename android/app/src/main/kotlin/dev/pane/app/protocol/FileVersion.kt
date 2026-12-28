package dev.pane.app.protocol

import com.google.gson.JsonObject

/** The Windows object identity is separate from the expiring read capability. */
data class FileVersion(val volumeSerial: String, val fileId: String, val size: Long, val mtimeUnixNano: Long) {
    init {
        require(volumeSerial.toULong().toString() == volumeSerial && size >= 0)
        require(fileId.matches(Regex("(?:[0-9a-f]{16}|[0-9a-f]{32})")))
    }

    fun json() = JsonObject().apply {
        addProperty("volumeSerial", volumeSerial)
        addProperty("fileId", fileId)
        addProperty("size", size.toString())
        addProperty("mtimeUnixNano", mtimeUnixNano.toString())
    }

    val canonical get() = Wire.canonical(json()).decodeToString()

    companion object {
        fun parse(value: JsonObject): FileVersion = with(value) {
            exactly("volumeSerial", "fileId", "size", "mtimeUnixNano")
            FileVersion(string("volumeSerial"), string("fileId"), string("size").toLong(),
                string("mtimeUnixNano").toLong()).also { require(it.json() == value) }
        }
    }
}
