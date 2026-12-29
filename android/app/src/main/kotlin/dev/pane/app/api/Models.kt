package dev.pane.app.api

import com.google.gson.JsonObject
import dev.pane.app.lan.Endpoint
import dev.pane.app.protocol.FileVersion
import dev.pane.app.protocol.deviceIdFormat
import dev.pane.app.transport.MediaCall
import java.io.IOException
import java.time.Instant

data class AdvertisedRemoteEndpoint(val address: String, val mode: String, val port: Int, val label: String)
data class RemoteAccessInfo(
    val enabled: Boolean = false,
    val allowOverlay: Boolean = false,
    val customEndpoint: String = "",
    val port: Int = 44771,
    val endpoints: List<AdvertisedRemoteEndpoint> = emptyList(),
    val signalUrl: String = "",
    val stunServers: List<String> = emptyList(),
    val natType: String = "unknown",
    val signalConnected: Boolean = false
)
data class Diagnostics(
    val activeShares: Int, val mdns: Boolean, val state: String? = null,
    val rttMs: Long? = null, val remoteAccess: RemoteAccessInfo? = null
)
data class RemoteMonitor(
    val index: Int, val name: String, val width: Int, val height: Int,
    val x: Int = 0, val y: Int = 0, val primary: Boolean = false, val displayId: String? = null
)

data class RemoteDesktop(
    val sunshineInstalled: Boolean = false, val sunshineRunning: Boolean = false, val sunshinePort: Int = 47984,
    val hostAddress: String = "", val moonlightUri: String = "",
    val nativeSupported: Boolean = false, val nativeEnabled: Boolean = false, val desktopOperable: Boolean = false,
    val allowInput: Boolean = false, val allowClipboard: Boolean = false, val activeSession: Boolean = false,
    val monitors: List<RemoteMonitor> = emptyList(),
    val holdLeaseSupported: Boolean = false,
    val allowAudio: Boolean = false, val audioSupported: Boolean = false
) {
    val enableAudio get() = audioSupported && allowAudio
    val nativeReady get() = nativeSupported && nativeEnabled && desktopOperable
    val defaultMonitor get() = (monitors.firstOrNull { it.primary } ?: monitors.firstOrNull())?.index ?: 0

    // Bind the confirmation to a numeric LAN address. The launcher never uses the host's URI.
    val canLaunch: Boolean get() {
        val host = if (':' in hostAddress) "[$hostAddress]" else hostAddress
        return runCatching { Endpoint.parse("$host:$sunshinePort") }.isSuccess
    }
}

enum class RemoteQuality(val maxWidth: Int, val fps: Int, val bitrateKbps: Int) {
    BALANCED(1280, 30, 4000), CRISP(1920, 30, 8000), SMOOTH(1920, 60, 12000)
}

data class RemoteControlSession(
    val sessionId: String, val monitorIndex: Int, val sourceWidth: Int, val sourceHeight: Int,
    val streamWidth: Int, val streamHeight: Int, val fps: Int, val encoder: String,
    val allowInput: Boolean, val allowClipboard: Boolean, val holdLeaseMs: Int = 0, val allowAudio: Boolean = false
)

data class Share(val id: String, val browse: Boolean, val stat: Boolean, val preview: Boolean,
                 val search: Boolean = false, val upload: Boolean = false, val download: Boolean = false,
                 val organize: Boolean = false, val recycle: Boolean = false)
enum class Organize { MKDIR, RENAME, COPY, MOVE }

private val reserved = Regex("CON|PRN|AUX|NUL|CONIN\\$|CONOUT\\$|(?:COM|LPT)[1-9¹²³]", RegexOption.IGNORE_CASE)
fun validName(name: String) = name.length in 1..255 && name.last() !in ". " &&
    name.none { it.isISOControl() || it in "/\\:*?\"<>|" } &&
    !reserved.matches(name.substringBefore('.').trimEnd())

data class SharePath(val shareId: String, val relativePath: String = "") {
    init {
        require(shareId.matches(deviceIdFormat))
        require(relativePath.isEmpty() || relativePath.split('/').all(::validName))
    }
    fun child(name: String): SharePath {
        require(validName(name))
        return copy(relativePath = if (relativePath.isEmpty()) name else "$relativePath/$name")
    }
    val parent get() = copy(relativePath = relativePath.substringBeforeLast('/', ""))
    internal fun json() = JsonObject().apply {
        addProperty("shareId", shareId)
        addProperty("relativePath", relativePath)
    }
}

data class TrashItem(val id: String, val path: SharePath, val name: String, val directory: Boolean,
                     val version: FileVersion, val taggedByDevice: String, val taggedAt: Instant)
class DigestMismatch : IOException()
class MutationFailure(val uncertain: Boolean) : IOException()
data class Entry(val fileId: String, val version: FileVersion, val name: String,
                 val directory: Boolean, val expiresAt: Instant)
data class Page(val entries: List<Entry>, val nextCursor: String?)
enum class SortBy { NAME, MODIFIED, SIZE, TYPE }
enum class SortOrder { ASC, DESC }

data class Thumbnail(val width: Int, val height: Int, val durationMs: Long?, val bytes: ByteArray)
data class Filmstrip(val durationMs: Long, val frameWidth: Int, val frameHeight: Int, val cols: Int,
                     val rows: Int, val timestampsMs: List<Long>, val bytes: ByteArray)

data class Probe(val durationMs: Long, val container: String, val bitrate: Long, val tracks: List<Track>)
data class Sidecar(val fileId: String, val version: FileVersion, val name: String, val language: String?, val format: String)
data class Track(val index: Long, val type: String, val codec: String,
                 val language: String? = null, val subtitleKind: String? = null, val sidecar: Sidecar? = null) {
    val id get() = sidecar?.let { "sidecar:${it.fileId}" } ?: index.toString()
}
data class SavedProgress(val version: FileVersion, val positionMs: Long, val durationMs: Long, val updatedAt: Instant)
data class Timeline(val duration: Long, val position: Long, val start: Long, val end: Long, val segmentStart: Long) {
    init {
        require(duration in 1..9007199254740991L && position in 0..duration)
        require(start in 0..end && end <= duration && segmentStart in start..end)
    }
}

/** These values go on the wire. Display labels are resolved separately in the UI. */
enum class Quality(val label: String) {
    ORIGINAL("original"), AUTO("auto"), FULL_HD("1080p"), HD("720p"), SD("480p")
}
data class StartRequest(val fileId: String, val version: FileVersion, val targetPtsMs: Long,
                        val quality: Quality, val hls: Boolean = false, val audioOnly: Boolean = false,
                        val audioTrack: String = "default", val subtitleTrack: String = "none")

sealed interface Delivery {
    val sessionId: String
    val timeline: Timeline
}
data class Fragment(override val sessionId: String, override val timeline: Timeline,
                    val sequence: Long, val last: Boolean, val bytes: ByteArray) : Delivery
data class ReadySegment(val id: String, val start: Long, val duration: Long)
data class Playlist(override val sessionId: String, override val timeline: Timeline,
                    val segments: List<ReadySegment>) : Delivery

/** Only a recognized operation error carries a code. A bare 403 rejects the route. */
class LanFailure(val status: Int, val code: String? = null) : IOException("LAN request failed ($status)") {
    val denied get() = status == 403 && code != null
    val fileIdExpired get() = denied && code == "file_id_expired"
}
class MediaVersionMismatchException : IOException("Media version mismatch")

interface RangeApi {
    val mediaRevision: Long
    fun requireActive()
    fun originalRange(fileId: String, fileVersion: FileVersion, offset: Long, length: Int, call: MediaCall): ByteArray
    fun tailRead(fileId: String, fileVersion: FileVersion, length: Int, call: MediaCall): ByteArray
    /** Cancel the stream now and queue control traffic independently of the loader. */
    fun cancel(call: MediaCall)
}
