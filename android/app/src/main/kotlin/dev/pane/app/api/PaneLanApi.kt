package dev.pane.app.api

import com.google.gson.JsonElement
import com.google.gson.JsonObject
import com.google.gson.JsonPrimitive
import dev.pane.app.protocol.*
import dev.pane.app.transport.BusinessClient
import dev.pane.app.transport.InvalidResponse
import dev.pane.app.transport.MediaCall
import dev.pane.app.transport.Reply
import kotlinx.coroutines.*
import java.io.Closeable
import java.time.Instant
import java.util.UUID

private fun JsonObject.id(field: String) = string(field).also { require(it.matches(deviceIdFormat)) }
private fun JsonObject.number(field: String): Long {
    val n = get(field)
    require(n is JsonPrimitive && n.isNumber)
    return n.asString.toLong().also { require(it in 0..9007199254740991L) }
}
private fun JsonObject.flag(field: String): Boolean {
    val b = get(field)
    require(b is JsonPrimitive && b.isBoolean)
    return b.asBoolean
}
private fun JsonObject.utc(field: String) = Instant.parse(string(field).also { require(it.endsWith('Z')) })
private fun JsonObject.version() = FileVersion.parse(getAsJsonObject("fileVersion"))
private fun JsonObject.time() = with(getAsJsonObject("timeline")) {
    exactly("originalDurationMs", "originalPositionMs", "windowStartPtsMs", "windowEndPtsMs", "segmentStartPtsMs")
    Timeline(number("originalDurationMs"), number("originalPositionMs"),
        number("windowStartPtsMs"), number("windowEndPtsMs"), number("segmentStartPtsMs"))
}

private fun source(fileId: String, version: FileVersion) = JsonObject().apply {
    addProperty("fileId", fileId)
    add("fileVersion", version.json())
}
private fun session(id: String) = JsonObject().apply { addProperty("sessionId", id) }
private fun target(share: String, path: String) = JsonObject().apply {
    add("target", JsonObject().apply {
        addProperty("shareId", share)
        addProperty("relativePath", path)
    })
}
private fun JsonObject.entry(): Entry {
    exactly("kind", "fileId", "fileVersion", "expiresAt", "name", "isDirectory")
    require(string("kind") == "entry")
    val name = string("name")
    require(name.isNotBlank() && name != "." && name != ".." && name.none { it.isISOControl() || it in "/\\:" })
    return Entry(id("fileId"), version(), name, flag("isDirectory"), utc("expiresAt"))
}

private fun JsonObject.payload(request: String, lane: String): JsonObject {
    exactly("version", "messageId", "requestId", "lane", "payload")
    require(number("version") == 1L && id("requestId") == request && string("lane") == lane)
    id("messageId")
    return getAsJsonObject("payload")
}

private fun Reply.checked(expected: Int = 200, request: String? = null, lane: String = "control"): JsonElement? {
    val ok = status == expected
    val value = if (request == null || body == null) body else try {
        body.asJsonObject.payload(request, if (ok) lane else "control")
    } catch (e: RuntimeException) {
        // Never mistake a malformed or unbound denial for a failure of one item.
        if (status == 401 || status == 403) throw LanFailure(status)
        throw e
    }
    val obj = value?.takeIf { it.isJsonObject }?.asJsonObject
    val fileCode = if (obj?.get("kind") == JsonPrimitive("file_error")) {
        (obj.get("code") as? JsonPrimitive)?.takeIf { it.isString }?.asString?.takeIf { it.isNotBlank() }
    } else null
    if (status == 401 || (status == 403 && fileCode == null)) throw LanFailure(status)
    if (obj?.get("kind") == JsonPrimitive("media_abort") || obj?.get("code") == JsonPrimitive("version_mismatch"))
        throw MediaVersionMismatchException()
    if (!ok) throw LanFailure(status, fileCode)
    return value
}

private inline fun <T> decode(block: () -> T): T = try {
    block()
} catch (_: RuntimeException) {
    throw InvalidResponse("Invalid Pane response")
}

/** Blocking v1 operations. Only call on an IO dispatcher or a Media3 loader thread. */
class PaneLanApi(private val client: BusinessClient) : RangeApi, Closeable {
    private val control = CoroutineScope(SupervisorJob() + Dispatchers.IO)
    internal suspend fun flushCancellation() {
        withTimeoutOrNull(1_000L) { control.coroutineContext.job.children.toList().joinAll() }
    }
    override val mediaRevision get() = client.mediaRevision
    override fun requireActive() = client.requireActive()
    override fun close() {
        control.cancel()
        client.close()
    }

    private fun send(route: String, kind: String, fields: JsonObject, call: MediaCall = MediaCall(),
                     lane: String = "playback", expected: Int = 200,
                     query: Map<String, String> = emptyMap()): JsonObject {
        require(call.id.matches(deviceIdFormat))
        fields.addProperty("kind", kind)
        val envelope = JsonObject().apply {
            addProperty("version", 1)
            addProperty("messageId", UUID.randomUUID().toString())
            addProperty("requestId", call.id)
            addProperty("lane", lane)
            add("payload", fields)
        }
        val response = client.post(route, envelope, call, query).checked(expected, call.id, lane)
        return if (expected == 204) JsonObject() else requireNotNull(response).asJsonObject
    }

    fun diagnostics() = decode {
        val value = client.diagnostics().checked()!!.asJsonObject
        Diagnostics(Math.toIntExact(value.number("activeShares")), value.flag("mdns"))
    }

    fun shares() = decode {
        client.shares().checked()!!.asJsonArray.map { element ->
            with(element.asJsonObject) {
                exactly("kind", "shareId", "overlapPolicy", "browse", "search", "stat", "preview",
                    "upload", "download", "organize", "recycle")
                require(string("kind") == "permissions" && string("overlapPolicy") == "strictest_wins")
                Share(id("shareId"), flag("browse"), flag("stat"), flag("preview"))
            }
        }
    }

    fun browse(shareId: String, relativePath: String, cursor: String? = null,
               sortBy: SortBy = SortBy.NAME, sortOrder: SortOrder = SortOrder.ASC,
               call: MediaCall = MediaCall()) = decode {
        val query = if (sortBy == SortBy.NAME && sortOrder == SortOrder.ASC) emptyMap() else
            mapOf("sortBy" to sortBy.name.lowercase(), "sortOrder" to sortOrder.name.lowercase())
        val request = target(shareId, relativePath).apply { cursor?.let { addProperty("cursor", it) } }
        with(send("files/browse", "browse", request, call, lane = "control", query = query)) {
            if (has("nextCursor")) exactly("kind", "entries", "nextCursor") else exactly("kind", "entries")
            require(string("kind") == "page")
            Page(getAsJsonArray("entries").map { it.asJsonObject.entry() }, if (has("nextCursor")) id("nextCursor") else null)
        }
    }

    fun stat(shareId: String, relativePath: String, call: MediaCall = MediaCall()) = decode {
        send("files/stat", "stat", target(shareId, relativePath), call, lane = "control").entry()
    }

    fun getPlaybackProgress(shareId: String, relativePath: String): SavedProgress? = decode {
        val reply = client.getPlaybackProgress(shareId, relativePath)
        if (reply.status == 404) return@decode null
        with(reply.checked()!!.asJsonObject) {
            exactly("shareId", "relativePath", "fileVersion", "positionMs", "durationMs", "updatedAt")
            require(string("shareId") == shareId && string("relativePath") == relativePath)
            SavedProgress(version(), number("positionMs"), number("durationMs"), utc("updatedAt"))
                .also { require(it.positionMs <= it.durationMs) }
        }
    }

    fun savePlaybackProgress(shareId: String, relativePath: String, fileVersion: FileVersion,
                             positionMs: Long, durationMs: Long) {
        client.savePlaybackProgress(shareId, relativePath, fileVersion, positionMs, durationMs).checked(204)
    }

    fun originalRange(fileId: String, fileVersion: FileVersion, offset: Long, length: Int, requestId: String) =
        originalRange(fileId, fileVersion, offset, length, MediaCall(requestId))

    override fun originalRange(fileId: String, fileVersion: FileVersion, offset: Long, length: Int, call: MediaCall) =
        bytes(fileId, fileVersion, offset, length, call, false)

    fun tailRead(fileId: String, fileVersion: FileVersion, length: Int, requestId: String) =
        tailRead(fileId, fileVersion, length, MediaCall(requestId))

    override fun tailRead(fileId: String, fileVersion: FileVersion, length: Int, call: MediaCall) =
        bytes(fileId, fileVersion, (fileVersion.size - length.coerceAtLeast(0)).coerceAtLeast(0), length, call, true)

    private fun bytes(file: String, version: FileVersion, offset: Long, length: Int, call: MediaCall, tail: Boolean) = decode {
        require(offset in 0 until version.size && length in 1..(5 shl 20))
        val body = source(file, version).apply {
            addProperty("length", length)
            if (!tail) addProperty("offset", offset.toString())
        }
        val kind = if (tail) "tail_read" else "original_range"
        with(send("media/" + kind.replace('_', '-'), kind, body, call)) {
            exactly("kind", "fileId", "fileVersion", "offset", "dataBase64Url")
            require(string("kind") == "original_bytes" && string("offset") == offset.toString())
            if (id("fileId") != file || version() != version) throw MediaVersionMismatchException()
            string("dataBase64Url").decodeUrl(minOf(length.toLong(), version.size - offset).toInt())
        }
    }

    override fun cancel(call: MediaCall) {
        call.cancel()
        control.launch { runCatching { cancelMedia(call.id) } }
    }

    fun cancelMedia(targetRequestId: String) {
        send("media/cancel", "cancel", JsonObject().apply { addProperty("targetRequestId", targetRequestId) },
            lane = "control", expected = 204)
    }

    private fun JsonObject.checkPreview(fileId: String, fileVersion: FileVersion) {
        if (id("fileId") != fileId || version() != fileVersion) throw MediaVersionMismatchException()
        require(string("contentType") == "image/jpeg")
    }

    fun thumbnail(fileId: String, fileVersion: FileVersion, maxSize: Int = 320,
                  call: MediaCall = MediaCall()) = decode {
        require(maxSize in 64..512)
        val body = source(fileId, fileVersion).apply { addProperty("maxSize", maxSize) }
        with(client.post("media/thumbnail", body, call).checked()!!.asJsonObject) {
            checkPreview(fileId, fileVersion)
            val fields = setOf("fileId", "fileVersion", "contentType", "width", "height", "dataBase64Url")
            require(keySet() == fields || keySet() == fields + "durationMs")
            val width = Math.toIntExact(number("width"))
            val height = Math.toIntExact(number("height"))
            require(width in 1..maxSize && height in 1..maxSize)
            Thumbnail(width, height, if (has("durationMs")) number("durationMs") else null,
                string("dataBase64Url").decodeUrl())
        }
    }

    fun filmstrip(fileId: String, fileVersion: FileVersion, frameCount: Int = 24, frameWidth: Int = 160,
                  call: MediaCall = MediaCall()) = decode {
        require(frameCount in 4..40 && frameWidth in 80..240)
        val body = source(fileId, fileVersion).apply {
            addProperty("frameCount", frameCount)
            addProperty("frameWidth", frameWidth)
        }
        with(client.post("media/filmstrip", body, call).checked()!!.asJsonObject) {
            checkPreview(fileId, fileVersion)
            exactly("fileId", "fileVersion", "contentType", "durationMs", "frameWidth", "frameHeight",
                "cols", "rows", "timestampsMs", "dataBase64Url")
            val duration = number("durationMs")
            val width = Math.toIntExact(number("frameWidth"))
            val height = Math.toIntExact(number("frameHeight"))
            val cols = Math.toIntExact(number("cols"))
            val rows = Math.toIntExact(number("rows"))
            require(duration > 0 && width == frameWidth && height in 1..(2 * frameWidth))
            require(cols in 1..frameCount && rows in 1..frameCount && width.toLong() * height * cols * rows <= 5_000_000)
            val times = getAsJsonArray("timestampsMs")
            require(times.size() in 1..minOf(frameCount, cols * rows))
            val stamps = times.map {
                require(it is JsonPrimitive && it.isNumber)
                it.asString.toLong().also { t -> require(t in 0..duration) }
            }
            require(stamps.zipWithNext().all { (a, b) -> a <= b })
            Filmstrip(duration, width, height, cols, rows, stamps, string("dataBase64Url").decodeUrl())
        }
    }

    fun probeMedia(fileId: String, fileVersion: FileVersion) = decode {
        with(client.post("media/probe", source(fileId, fileVersion)).checked()!!.asJsonObject) {
            exactly("container", "durationMs", "bitrate", "tracks")
            Probe(number("durationMs").also { require(it > 0) }, string("container"), number("bitrate"),
                getAsJsonArray("tracks").map {
                    with(it.asJsonObject) { Track(number("index"), string("codec_type"), string("codec_name")) }
                })
        }
    }

    fun startPlayback(startRequest: StartRequest, call: MediaCall = MediaCall()): Delivery = decode {
        with(startRequest) {
            val fields = source(fileId, version).apply {
                addProperty("targetPtsMs", targetPtsMs)
                addProperty("quality", quality.label)
                addProperty("mode", if (audioOnly) "audio_only" else "transcode")
                addProperty("audioTrack", "default")
                addProperty("subtitleTrack", "none")
                add("delivery", JsonObject().apply {
                    if (hls) {
                        addProperty("format", "hls")
                        addProperty("scope", "session")
                        addProperty("prepopulate", false)
                    } else {
                        addProperty("format", "fmp4")
                        addProperty("sequential", true)
                    }
                })
            }
            val response = send("media/start", "start_playback", fields, call)
            val initial = if (hls) playlist(response) else fragment(response, 0)
            require(initial.timeline.start == targetPtsMs && initial.timeline.position == targetPtsMs)
            initial
        }
    }

    private fun fragment(value: JsonObject, sequence: Long) = with(value) {
        exactly("kind", "sessionId", "sequence", "segmentType", "isLast", "timeline", "dataBase64Url")
        require(string("kind") == "fmp4_segment" && number("sequence") == sequence)
        require(string("segmentType") == if (sequence == 0L) "init" else "media")
        require(sequence > 0 || !flag("isLast"))
        Fragment(id("sessionId"), time(), sequence, flag("isLast"), string("dataBase64Url").decodeUrl())
    }

    fun pullFmp4Segment(sessionId: String, sequence: Long, call: MediaCall = MediaCall()) = decode {
        require(sequence > 0)
        val fields = session(sessionId).apply { addProperty("sequence", sequence) }
        fragment(send("media/fmp4-get", "fmp4_get", fields, call), sequence)
            .also { require(it.sessionId == sessionId) }
    }

    fun getHlsPlaylist(sessionId: String, call: MediaCall = MediaCall()) = decode {
        playlist(client.post("media/hls-playlist", session(sessionId), call).checked()!!.asJsonObject)
            .also { require(it.sessionId == sessionId) }
    }

    fun getHlsSegment(sessionId: String, segmentId: String, call: MediaCall = MediaCall()) = decode {
        val fields = session(sessionId).apply { addProperty("segmentId", segmentId) }
        with(send("media/hls-get", "hls_get", fields, call)) {
            exactly("kind", "sessionId", "segmentId", "dataBase64Url")
            require(string("kind") == "hls_segment" && id("sessionId") == sessionId && id("segmentId") == segmentId)
            string("dataBase64Url").decodeUrl()
        }
    }

    fun reportPosition(sessionId: String, timeline: Timeline) = decode {
        val fields = session(sessionId).apply {
            add("timeline", JsonObject().apply {
                addProperty("originalDurationMs", timeline.duration)
                addProperty("originalPositionMs", timeline.position)
                addProperty("windowStartPtsMs", timeline.start)
                addProperty("windowEndPtsMs", timeline.end)
                addProperty("segmentStartPtsMs", timeline.segmentStart)
            })
        }
        with(send("media/position", "position", fields)) {
            exactly("kind", "sessionId", "timeline")
            require(string("kind") == "position" && id("sessionId") == sessionId)
            time()
        }
    }

    fun stopPlayback(sessionId: String) {
        client.post("media/stop", session(sessionId)).checked(204)
    }

    companion object {
        internal fun playlist(value: JsonObject) = with(value) {
            exactly("kind", "sessionId", "timeline", "segments")
            require(string("kind") == "hls_playlist")
            val timeline = time()
            val parts = getAsJsonArray("segments").map {
                with(it.asJsonObject) {
                    exactly("segmentId", "startPtsMs", "durationMs", "ready")
                    require(flag("ready"))
                    val start = number("startPtsMs")
                    val duration = number("durationMs")
                    require(start in timeline.start until timeline.end && duration in 1..(timeline.end - start))
                    ReadySegment(id("segmentId"), start, duration)
                }
            }
            require(parts.isNotEmpty() && parts.zipWithNext().all { (a, b) -> a.start < b.start })
            require(parts.map { it.id }.toSet().size == parts.size)
            Playlist(id("sessionId"), timeline, parts)
        }
    }
}
