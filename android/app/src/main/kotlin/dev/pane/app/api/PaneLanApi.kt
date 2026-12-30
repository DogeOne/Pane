package dev.pane.app.api

import com.google.gson.JsonArray
import com.google.gson.JsonElement
import com.google.gson.JsonObject
import com.google.gson.JsonPrimitive
import dev.pane.app.auth.AuthGate
import dev.pane.app.auth.OperationAuthToken
import dev.pane.app.data.IdempotencyLedgerEntity
import dev.pane.app.data.LedgerState
import dev.pane.app.protocol.*
import dev.pane.app.remote.RemoteFrame
import dev.pane.app.remote.RemoteAudioReader
import dev.pane.app.remote.RemoteInput
import dev.pane.app.remote.RemoteStreamReader
import dev.pane.app.transport.BusinessClient
import dev.pane.app.transport.InvalidResponse
import dev.pane.app.transport.MediaCall
import dev.pane.app.transport.Reply
import dev.pane.app.transport.isValidSignalUrl
import dev.pane.app.transport.normalizeSignalUrl
import dev.pane.app.transport.withCall
import kotlinx.coroutines.*
import java.io.Closeable
import java.io.InputStream
import java.io.OutputStream
import java.time.Instant
import java.util.UUID

data class UploadCommit(val destination: SharePath, val entry: IdempotencyLedgerEntity) {
    val ttlSeconds get() = entry.expiresAtUtc - entry.issuedAtUtc
}

internal fun JsonObject.id(field: String) = string(field).also { require(it.matches(deviceIdFormat)) }
internal fun JsonObject.number(field: String): Long {
    val n = get(field)
    require(n is JsonPrimitive && n.isNumber)
    return n.asString.toLong().also { require(it in 0..9007199254740991L) }
}
internal fun JsonObject.flag(field: String): Boolean {
    val b = get(field)
    require(b is JsonPrimitive && b.isBoolean)
    return b.asBoolean
}
internal fun JsonObject.utc(field: String) = Instant.parse(string(field).also { require(it.endsWith('Z')) })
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
    add("target", SharePath(share, path).json())
}
private fun JsonObject.entry(): Entry {
    exactly("kind", "fileId", "fileVersion", "expiresAt", "name", "isDirectory")
    require(string("kind") == "entry")
    val name = string("name")
    require(validName(name))
    return Entry(id("fileId"), version(), name, flag("isDirectory"), utc("expiresAt"))
}

private fun JsonObject.page(): Page {
    if (has("nextCursor")) exactly("kind", "entries", "nextCursor") else exactly("kind", "entries")
    require(string("kind") == "page")
    return Page(getAsJsonArray("entries").map { it.asJsonObject.entry() }, if (has("nextCursor")) id("nextCursor") else null)
}

private fun trashRequest(path: SharePath, version: FileVersion) = path.json().apply {
    require(path.relativePath.isNotEmpty())
    add("fileVersion", version.json())
}

private fun JsonObject.trashItem(): TrashItem {
    exactly("id", "shareId", "relativePath", "name", "isDirectory", "fileVersion", "taggedByDevice", "taggedAt")
    val path = SharePath(id("shareId"), string("relativePath"))
    require(validName(string("name")) && string("name") == path.relativePath.substringAfterLast('/'))
    return TrashItem(id("id"), path, string("name"), flag("isDirectory"), version(), id("taggedByDevice"), utc("taggedAt"))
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

private fun JsonObject.remoteAccessInfo(): RemoteAccessInfo {
    fun JsonObject.port(fallback: Int) = if (has("port")) Math.toIntExact(number("port")) else fallback
    val port = port(44771)
    val endpoints = get("endpoints")?.takeIf { it.isJsonArray }?.asJsonArray?.mapNotNull {
        // A malformed or future endpoint must not break access to the paired PC.
        try {
            with(it.asJsonObject) {
                AdvertisedRemoteEndpoint(string("address"), string("mode"), port(port),
                    if (has("label")) string("label") else "")
            }
        } catch (_: RuntimeException) { null }
    }.orEmpty()
    val signalUrl = get("signalUrl")?.takeIf { it.isJsonPrimitive && it.asJsonPrimitive.isString }
        ?.asString?.trim()?.takeIf { isValidSignalUrl(it) }?.let(::normalizeSignalUrl).orEmpty()
    val stunServers = get("stunServers")?.takeIf { it.isJsonArray }?.asJsonArray?.mapNotNull { el ->
        el.takeIf { it.isJsonPrimitive && it.asJsonPrimitive.isString }?.asString?.trim()?.takeIf { it.isNotEmpty() }
    }.orEmpty()
    val natType = get("natType")?.takeIf { it.isJsonPrimitive && it.asJsonPrimitive.isString }
        ?.asString?.takeIf { Rendezvous.isValidNatType(it) } ?: "unknown"
    val signalConnected = get("signalConnected")?.takeIf { it.isJsonPrimitive && it.asJsonPrimitive.isBoolean }
        ?.asBoolean == true
    return RemoteAccessInfo(
        enabled = has("enabled") && flag("enabled"),
        allowOverlay = has("allowOverlay") && flag("allowOverlay"),
        customEndpoint = if (has("customEndpoint")) string("customEndpoint") else "",
        port = port,
        endpoints = endpoints,
        signalUrl = signalUrl,
        stunServers = stunServers,
        natType = natType,
        signalConnected = signalConnected
    )
}

private fun JsonObject.positiveInt(field: String) = Math.toIntExact(number(field)).also { require(it > 0) }
private fun JsonObject.optionalFlag(field: String) = has(field) && flag(field)
private fun JsonObject.coordinate(field: String): Int {
    val value = get(field) ?: return 0
    require(value is JsonPrimitive && value.isNumber)
    return value.asString.toInt()
}

private fun remoteOptions(monitorIndex: Int, quality: RemoteQuality, displayId: String?,
                          holdLeaseSupported: Boolean, enableAudio: Boolean) = JsonObject().apply {
    require(monitorIndex >= 0)
    addProperty("monitorIndex", monitorIndex)
    if (!displayId.isNullOrBlank()) addProperty("displayId", displayId)
    if (holdLeaseSupported) addProperty("holdLeaseMs", 4000)
    if (enableAudio) addProperty("enableAudio", true)
    addProperty("maxWidth", quality.maxWidth)
    addProperty("fps", quality.fps)
    addProperty("bitrateKbps", quality.bitrateKbps)
}

// Only recognized desktop errors are local to the viewer. A bare denial still rejects the route.
private fun Reply.remoteChecked(expected: Int = 200): JsonElement? {
    val obj = body as? JsonObject
    val code = ((obj?.get("code") ?: obj?.get("error") ?: body) as? JsonPrimitive)?.takeIf { it.isString }?.asString
    val recognized = when (code) {
        "remote_control_disabled", "remote_input_disabled", "remote_clipboard_disabled", "remote_audio_disabled" -> status == 403
        "desktop_unavailable", "clipboard_no_text", "monitor_changed", "audio_attached" -> status == 409
        "ffmpeg_unavailable", "audio_unavailable" -> status == 503
        else -> false
    }
    if (recognized) throw LanFailure(status, code)
    return checked(expected)
}

/** Blocking v1 operations. Only call on an IO dispatcher or a Media3 loader thread. */
class PaneLanApi(private val client: BusinessClient) : RangeApi, Closeable {
    internal val icePair get() = client.icePair
    internal fun borrowP2p(onEpoch: (Long) -> Unit = {}) = PaneLanApi(client.borrowP2p(onEpoch))
    private val control = CoroutineScope(SupervisorJob() + Dispatchers.IO)
    internal suspend fun flushCancellation() {
        withTimeoutOrNull(1_000L) { control.coroutineContext.job.children.toList().joinAll() }
    }
    override val mediaRevision get() = client.mediaRevision
    override fun requireActive() = client.requireActive()
    fun evictIdleConnections() = client.evictIdleConnections()
    override fun close() {
        control.cancel()
        client.close()
    }

    private fun envelope(kind: String, fields: JsonObject, call: MediaCall, lane: String): JsonObject {
        require(call.id.matches(deviceIdFormat))
        fields.addProperty("kind", kind)
        return JsonObject().apply {
            addProperty("version", 1)
            addProperty("messageId", UUID.randomUUID().toString())
            addProperty("requestId", call.id)
            addProperty("lane", lane)
            add("payload", fields)
        }
    }

    private fun send(route: String, kind: String, fields: JsonObject, call: MediaCall = MediaCall(),
                     lane: String = "playback", expected: Int = 200,
                     query: Map<String, String> = emptyMap()): JsonObject {
        val response = client.post(route, envelope(kind, fields, call, lane), call, query).checked(expected, call.id, lane)
        return if (expected == 204) JsonObject() else requireNotNull(response).asJsonObject
    }

    val activeEndpoint get() = client.activeEndpoint
    fun diagnostics(call: MediaCall = MediaCall()) = decode {
        val value = client.diagnostics(call).checked()!!.asJsonObject
        val netguard = value.get("netguard")?.takeIf { it.isJsonObject }?.asJsonObject
        fun field(name: String) = listOfNotNull(value, netguard).firstOrNull { it.has(name) && !it[name].isJsonNull }
        Diagnostics(Math.toIntExact(value.number("activeShares")), value.flag("mdns"),
            field("state")?.string("state"), field("rttMs")?.number("rttMs"),
            value.get("remoteAccess")?.takeIf { it.isJsonObject }?.asJsonObject?.remoteAccessInfo()).also {
            it.remoteAccess?.let { info -> client.repository?.learnRemote(client.hostId, client, info) }
        }
    }

    suspend fun remoteDesktop(): RemoteDesktop = withCall { call ->
        decode {
            with(client.remoteDesktop(call).remoteChecked()!!.asJsonObject) {
                RemoteDesktop(
                    sunshineInstalled = optionalFlag("sunshineInstalled"),
                    sunshineRunning = optionalFlag("sunshineRunning"),
                    sunshinePort = if (has("sunshinePort")) positiveInt("sunshinePort").also { require(it <= 65535) } else 47984,
                    hostAddress = if (has("hostAddress")) string("hostAddress") else "",
                    moonlightUri = if (has("moonlightUri")) string("moonlightUri") else "",
                    nativeSupported = optionalFlag("nativeSupported"),
                    nativeEnabled = optionalFlag("nativeEnabled"),
                    desktopOperable = optionalFlag("desktopOperable"),
                    allowInput = optionalFlag("allowInput"),
                    allowClipboard = optionalFlag("allowClipboard"),
                    allowAudio = optionalFlag("allowAudio"),
                    audioSupported = optionalFlag("audioSupported"),
                    holdLeaseSupported = optionalFlag("holdLeaseSupported"),
                    activeSession = optionalFlag("activeSession"),
                    monitors = get("monitors")?.takeUnless { it.isJsonNull }?.asJsonArray?.map { el ->
                        with(el.asJsonObject) {
                            RemoteMonitor(Math.toIntExact(number("index")), string("name"), positiveInt("width"),
                                positiveInt("height"), coordinate("x"), coordinate("y"), optionalFlag("primary"),
                                get("displayId")?.takeUnless { it.isJsonNull }?.let { string("displayId").takeIf(String::isNotBlank) })
                        }
                    }.orEmpty()
                )
            }
        }
    }

    fun remoteTarget(monitorIndex: Int, quality: RemoteQuality, displayId: String? = null,
                     holdLeaseSupported: Boolean = false, enableAudio: Boolean = false) =
        client.remoteTarget(remoteOptions(monitorIndex, quality, displayId, holdLeaseSupported, enableAudio))

    fun startRemoteControl(monitorIndex: Int, quality: RemoteQuality, gate: AuthGate, token: OperationAuthToken,
                           call: MediaCall = MediaCall(), displayId: String? = null,
                           holdLeaseSupported: Boolean = false, enableAudio: Boolean = false): RemoteControlSession {
        val options = remoteOptions(monitorIndex, quality, displayId, holdLeaseSupported, enableAudio)
        val reply = client.startRemote(options, gate, token, call)
        return decode {
            with(reply.remoteChecked()!!.asJsonObject) {
                RemoteControlSession(id("sessionId"), Math.toIntExact(number("monitorIndex")),
                    positiveInt("sourceWidth"), positiveInt("sourceHeight"), positiveInt("streamWidth"),
                    positiveInt("streamHeight"), positiveInt("fps"), string("encoder"),
                    flag("allowInput"), flag("allowClipboard"),
                    if (holdLeaseSupported && has("holdLeaseMs")) Math.toIntExact(number("holdLeaseMs")) else 0,
                    enableAudio && optionalFlag("allowAudio"))
            }
        }
    }

    fun streamRemote(sessionId: String, call: MediaCall, frame: (RemoteFrame) -> Unit) {
        client.remoteStream(sessionId, call) { input ->
            while (!call.isCancelled) {
                val next = RemoteStreamReader.readFrame(input) ?: break
                if (!call.isCancelled) frame(next)
            }
        }.remoteChecked()
    }

    fun streamRemoteAudio(sessionId: String, call: MediaCall, frame: (RemoteFrame) -> Unit) {
        client.remoteAudio(sessionId, call) { input ->
            while (!call.isCancelled) {
                val next = RemoteAudioReader.readFrame(input) ?: break
                if (!call.isCancelled) frame(next)
            }
        }.remoteChecked()
    }

    fun remoteInput(sessionId: String, events: List<RemoteInput>, call: MediaCall = MediaCall()) {
        require(events.size in 1..64)
        client.remotePost("input", session(sessionId).apply {
            add("events", JsonArray().apply { events.forEach { add(it.json()) } })
        }, call).remoteChecked(204)
    }

    internal fun keepRemoteInput(session: RemoteControlSession, call: MediaCall) {
        require(session.allowInput && session.holdLeaseMs > 0)
        client.remotePost("input", session(session.sessionId).apply {
            add("events", JsonArray())
            addProperty("keepalive", true)
        }, call).remoteChecked(204)
    }

    fun pullRemoteClipboard(sessionId: String, call: MediaCall = MediaCall()): String = decode {
        client.remoteClipboard(sessionId, call).remoteChecked()!!.asJsonObject.string("text")
    }

    fun pushRemoteClipboard(sessionId: String, text: String, call: MediaCall = MediaCall()) {
        require(text.length <= 65_536 && '\u0000' !in text)
        require(text.encodeToByteArray(throwOnInvalidSequence = true).size <= 65_536)
        client.remotePost("clipboard", session(sessionId).apply { addProperty("text", text) }, call).remoteChecked(204)
    }

    fun stopRemoteControl(sessionId: String, call: MediaCall = MediaCall()) {
        client.remotePost("stop", session(sessionId), call).remoteChecked(204)
    }

    fun shares(call: MediaCall = MediaCall()) = decode {
        client.shares(call).checked()!!.asJsonArray.map { element ->
            with(element.asJsonObject) {
                exactly("kind", "shareId", "overlapPolicy", "browse", "search", "stat", "preview",
                    "upload", "download", "organize", "recycle")
                require(string("kind") == "permissions" && string("overlapPolicy") == "strictest_wins")
                Share(id("shareId"), flag("browse"), flag("stat"), flag("preview"), flag("search"),
                    flag("upload"), flag("download"), flag("organize"), flag("recycle"))
            }
        }
    }

    fun browse(shareId: String, relativePath: String, cursor: String? = null,
               sortBy: SortBy = SortBy.NAME, sortOrder: SortOrder = SortOrder.ASC,
               call: MediaCall = MediaCall()) = decode {
        val query = if (sortBy == SortBy.NAME && sortOrder == SortOrder.ASC) emptyMap() else
            mapOf("sortBy" to sortBy.name.lowercase(), "sortOrder" to sortOrder.name.lowercase())
        val request = target(shareId, relativePath).apply { cursor?.let { addProperty("cursor", it) } }
        send("files/browse", "browse", request, call, lane = "control", query = query).page()
    }

    fun search(shareId: String, relativePath: String, query: String, cursor: String? = null,
               call: MediaCall = MediaCall()) = decode {
        val fields = target(shareId, relativePath).apply {
            require(query.isNotBlank())
            addProperty("query", query)
            cursor?.let { addProperty("cursor", it) }
        }
        send("files/search", "search", fields, call, lane = "control").page()
    }

    // A legacy daemon has no route. T43 also uses a structured 404 for expired grants.
    fun resolveSearchHit(root: SharePath, hit: Entry, call: MediaCall = MediaCall()): SharePath? = decode {
        val request = source(hit.fileId, hit.version).apply {
            addProperty("shareId", root.shareId)
            addProperty("rootPath", root.relativePath)
        }
        val reply = client.post("files/resolve", request, call)
        if (reply.status == 404) {
            if ((reply.body as? JsonObject)?.get("code") == JsonPrimitive("file_id_expired"))
                throw MediaVersionMismatchException()
            return@decode null
        }
        with(reply.checked()!!.asJsonObject) {
            exactly("shareId", "relativePath")
            val path = SharePath(id("shareId"), string("relativePath"))
            require(path.shareId == root.shareId && path.relativePath.substringAfterLast('/') == hit.name)
            require(root.relativePath.isEmpty() || path.relativePath.startsWith(root.relativePath + "/"))
            path
        }
    }

    fun trashTarget(path: SharePath, version: FileVersion) = client.trashTarget(trashRequest(path, version))

    fun tagTrash(path: SharePath, version: FileVersion, gate: AuthGate, token: OperationAuthToken): TrashItem {
        val reply = client.post("trash/tag", trashRequest(path, version), gate = gate, token = token)
        return decode {
            reply.checked()!!.asJsonObject.trashItem().also { require(it.path == path && it.version == version) }
        }
    }

    internal fun trashBatchTarget(items: List<Pair<SharePath, FileVersion>>) =
        client.trashBatchTarget(items.map { (path, version) -> trashRequest(path, version) })

    internal fun authorizeTrashBatch(items: List<Pair<SharePath, FileVersion>>, gate: AuthGate,
                                     token: OperationAuthToken): List<() -> TrashItem> {
        val requests = items.map { (path, version) -> trashRequest(path, version) }
        return client.authorizeTrashBatch(requests, gate, token).mapIndexed { index, send ->
            val (path, version) = items[index]
            val tag: () -> TrashItem = {
                val reply = send()
                decode {
                    reply.checked()!!.asJsonObject.trashItem().also { require(it.path == path && it.version == version) }
                }
            }
            tag
        }
    }

    fun listTrash() = decode {
        client.listTrash().checked()!!.asJsonArray.map { it.asJsonObject.trashItem() }
    }

    fun restoreTrash(id: String) {
        require(id.matches(deviceIdFormat))
        client.post("trash/restore", JsonObject().apply { addProperty("id", id) }).checked(204)
    }

    fun organize(operation: Organize, destination: SharePath, source: SharePath? = null, sourceId: String? = null) {
        require(source == null || (sourceId == null && source.relativePath.isNotEmpty()))
        val ref = source?.json() ?: sourceId?.let {
            require(it.matches(deviceIdFormat))
            JsonObject().apply { addProperty("fileId", it) }
        }
        require((operation == Organize.MKDIR) == (ref == null))
        val args = JsonObject().apply { ref?.let { add("source", it) } }
        val fields = args.deepCopy().apply { add("destination", destination.json()) }
        mutate("files/organize", "organize", operation.name.lowercase(), destination, args, fields, MediaCall())
    }

    // v1 calls the SHA-256 field payloadDigest. The ledger hashes the effective target and arguments,
    // including upload size and collision policy even though they are absent from the commit request.
    private fun mutate(route: String, kind: String, op: String, destination: SharePath, args: JsonObject,
                       fields: JsonObject, call: MediaCall, onCommit: ((UploadCommit) -> Unit)? = null) {
        require(destination.relativePath.isNotEmpty())
        val repository = checkNotNull(client.repository)
        val entry = repository.reserveFile(client.hostId, op, destination.json(), args)
        val binding = JsonObject().apply {
            addProperty("idempotencyKey", entry.idempotencyKey)
            addProperty("deviceId", repository.identity.id)
            addProperty("opType", op)
            addProperty("payloadDigest", entry.payloadDigestSha256)
            addProperty("issuedAt", Instant.ofEpochSecond(entry.issuedAtUtc).toString())
            addProperty("ttlSeconds", entry.expiresAtUtc - entry.issuedAtUtc)
        }
        fields.add("binding", binding)
        var outcome = LedgerState.UNCERTAIN
        try {
            if (call.isCancelled) throw CancellationException()
            onCommit?.invoke(UploadCommit(destination, entry))
            outcome = decode {
                with(send(route, kind, fields, call, lane = "control")) {
                    if (string("kind") == "receipt" && !has("binding")) exactly("kind", "state")
                    else {
                        exactly("kind", "binding", "state")
                        require(string("kind") in setOf("record", "receipt") && get("binding") == binding)
                    }
                    when (string("state")) {
                        "succeeded" -> LedgerState.SUCCEEDED
                        "failed" -> LedgerState.FAILED
                        "uncertain", "pending" -> LedgerState.UNCERTAIN
                        else -> error("Invalid receipt")
                    }
                }
            }
        } catch (e: LanFailure) {
            if (e.fileIdExpired) outcome = LedgerState.FAILED
            throw e
        } finally {
            repository.settle(entry, outcome)
        }
        if (outcome != LedgerState.SUCCEEDED) throw MutationFailure(outcome == LedgerState.UNCERTAIN)
    }

    /** Reopen the document after hashing. Never cache the full document or trust provider-reported lengths. */
    suspend fun uploadFile(destination: SharePath, open: () -> InputStream,
                           onCommit: (UploadCommit) -> Unit = {},
                           progress: (Long, Long) -> Unit = { _, _ -> }) = withContext(Dispatchers.IO) {
        require(destination.relativePath.isNotEmpty())
        val (size, sum) = open().use { it.hashFile { count, _ -> progress(count, -1) } }
        val spec = JsonObject().apply {
            add("destination", destination.json())
            addProperty("size", size.toString())
            addProperty("sha256", sum)
            addProperty("collision", "keep_both")
        }
        fun ready(route: String, kind: String, body: JsonObject, offset: Long, call: MediaCall) = decode {
            with(send(route, kind, body, call, lane = "transfer")) {
                exactly("kind", "uploadId", "verifiedBytes")
                require(string("kind") == "upload_ready" && string("verifiedBytes") == offset.toString())
                id("uploadId")
            }
        }
        progress(0, size)
        val upload = withCall { ready("files/upload/start", "upload", spec, 0, it) }
        open().use { input ->
            val second = input.hashFile { count, bytes ->
                if (count > size) throw DigestMismatch()
                val chunk = JsonObject().apply {
                    addProperty("uploadId", upload)
                    addProperty("offset", (count - bytes.size).toString())
                    addProperty("dataBase64Url", bytes.base64Url())
                    addProperty("sha256", bytes.sha256().hex())
                }
                val ack = withCall { ready("files/upload/chunk", "upload_chunk", chunk, count, it) }
                if (ack != upload) throw InvalidResponse("Wrong upload")
                progress(count, size)
            }
            if (second != (size to sum)) throw DigestMismatch()
        }
        val fields = JsonObject().apply {
            addProperty("uploadId", upload)
            addProperty("sha256", sum)
        }
        val args = fields.deepCopy().apply {
            add("size", spec["size"])
            add("collision", spec["collision"])
        }
        withCall { mutate("files/upload/commit", "upload_commit", "upload_commit", destination, args, fields, it, onCommit) }
    }

    internal suspend fun uploadStatus(commit: UploadCommit): LedgerState = withCall { call ->
        val entry = commit.entry
        require(entry.hostId == client.hostId && entry.opType == "upload_commit")
        val reply = client.post("files/upload/status", JsonObject().apply {
            addProperty("idempotencyKey", entry.idempotencyKey)
            addProperty("payloadDigest", entry.payloadDigestSha256)
            addProperty("ttlSeconds", commit.ttlSeconds)
        }, call)
        // Neither an unsupported endpoint nor a conflicting binding authorizes a new upload.
        if (reply.status == 404 || reply.status == 409) return@withCall LedgerState.UNCERTAIN
        val result = decode {
            val body = reply.checked()!!.asJsonObject
            require(body.keySet().all { it in setOf("state", "fileId", "relativePath") })
            when (body.string("state")) {
                "succeeded" -> LedgerState.SUCCEEDED
                "failed" -> LedgerState.FAILED
                else -> LedgerState.UNCERTAIN
            }
        }
        if (result != LedgerState.UNCERTAIN) checkNotNull(client.repository).reconcileUpload(entry, result)
        result
    }

    /** Both streams refer to the same unpublished staging item. Verify the bytes read back after close. */
    suspend fun downloadFile(entry: Entry, write: () -> OutputStream, read: () -> InputStream,
                             renew: (suspend () -> Entry)? = null,
                             progress: (Long, Long) -> Unit = { _, _ -> }) = withContext(Dispatchers.IO) {
        require(!entry.directory)
        val size = entry.version.size
        val grant = FileGrant(entry, renew)
        suspend fun download(finish: Boolean, offset: Long = 0): JsonObject = grant.withId { fileId ->
            val body = source(fileId, entry.version)
            if (!finish) {
                body.addProperty("offset", offset.toString())
                body.addProperty("length", CHUNK)
            }
            withCall { call -> decode {
                val response = if (finish)
                    send("files/download/finish", "finish_download", body, call, lane = "transfer")
                else send("files/download/chunk", "download", body, call, lane = "transfer")
                if (response.id("fileId") != fileId || response.version() != entry.version)
                    throw MediaVersionMismatchException()
                response
            } }
        }
        var offset = 0L
        progress(offset, size)
        write().use { output ->
            while (offset < size) {
                val response = download(false, offset)
                val bytes = decode {
                    with(response) {
                        exactly("kind", "fileId", "fileVersion", "offset", "dataBase64Url", "sha256")
                        require(string("kind") == "download_chunk" && string("offset") == offset.toString())
                        string("dataBase64Url").decodeUrl(minOf(size - offset, CHUNK.toLong()).toInt()).also {
                            if (it.sha256().hex() != string("sha256")) throw DigestMismatch()
                        }
                    }
                }
                output.write(bytes)
                offset += bytes.size
                progress(offset, size)
            }
        }
        val complete = download(true)
        val sum = decode {
            with(complete) {
                exactly("kind", "fileId", "fileVersion", "wholeFileSha256")
                require(string("kind") == "download_complete")
                string("wholeFileSha256")
            }
        }
        if (read().use { it.hashFile() } != (size to sum)) throw DigestMismatch()
        ensureActive()
        requireActive()
    }

    private suspend fun InputStream.hashFile(chunk: suspend (Long, ByteArray) -> Unit = { _, _ -> }): Pair<Long, String> {
        val digest = java.security.MessageDigest.getInstance("SHA-256")
        var count = 0L
        val buffer = ByteArray(CHUNK)
        while (true) {
            var used = 0
            while (used < buffer.size) {
                currentCoroutineContext().ensureActive()
                val n = read(buffer, used, buffer.size - used)
                if (n < 0) break
                if (n == 0) throw java.io.IOException("No progress reading document")
                used += n
            }
            if (used == 0) break
            digest.update(buffer, 0, used)
            count = Math.addExact(count, used.toLong())
            chunk(count, if (used == buffer.size) buffer else buffer.copyOf(used))
        }
        return count to digest.digest().hex()
    }

    fun stat(shareId: String, relativePath: String, call: MediaCall = MediaCall()) = decode {
        send("files/stat", "stat", target(shareId, relativePath), call, lane = "control").entry()
    }

    fun getPlaybackProgress(shareId: String, relativePath: String, call: MediaCall = MediaCall()): SavedProgress? = decode {
        val reply = client.getPlaybackProgress(shareId, relativePath, call)
        if (reply.status == 404) return@decode null
        with(reply.checked()!!.asJsonObject) {
            exactly("shareId", "relativePath", "fileVersion", "positionMs", "durationMs", "updatedAt")
            require(string("shareId") == shareId && string("relativePath") == relativePath)
            SavedProgress(version(), number("positionMs"), number("durationMs"), utc("updatedAt"))
                .also { require(it.positionMs <= it.durationMs) }
        }
    }

    fun savePlaybackProgress(shareId: String, relativePath: String, fileVersion: FileVersion,
                             positionMs: Long, durationMs: Long, call: MediaCall = MediaCall()) {
        client.savePlaybackProgress(shareId, relativePath, fileVersion, positionMs, durationMs, call).checked(204)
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

    fun filmstrip(fileId: String, fileVersion: FileVersion, frameCount: Int? = null, frameWidth: Int? = null,
                  startMs: Long? = null, endMs: Long? = null, call: MediaCall = MediaCall()) = decode {
        require(frameCount == null || frameCount in 4..120)
        require(frameWidth == null || frameWidth in 80..240)
        require((startMs == null) == (endMs == null))
        if (startMs != null && endMs != null) {
            require(startMs in 0L until endMs && endMs <= 9007199254740991L)
        }
        val body = source(fileId, fileVersion).apply {
            frameCount?.let { addProperty("frameCount", it) }
            frameWidth?.let { addProperty("frameWidth", it) }
            if (startMs != null && endMs != null) {
                addProperty("startMs", startMs)
                addProperty("endMs", endMs)
            }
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
            val maxFrames = frameCount ?: 120
            require(duration > 0)
            if (frameWidth != null) require(width == frameWidth) else require(width in 80..240)
            require(height in 1..(2 * width))
            require(cols in 1..maxFrames && rows in 1..maxFrames && width.toLong() * height * cols * rows <= 5_000_000)
            val times = getAsJsonArray("timestampsMs")
            require(times.size() in 1..minOf(maxFrames, cols * rows))
            val stamps = times.map {
                require(it is JsonPrimitive && it.isNumber)
                it.asString.toLong().also { t -> require(t in 0..duration) }
            }
            require(stamps.zipWithNext().all { (a, b) -> a <= b })
            Filmstrip(duration, width, height, cols, rows, stamps, string("dataBase64Url").decodeUrl())
        }
    }

    fun probeMedia(fileId: String, fileVersion: FileVersion, call: MediaCall = MediaCall()) = decode {
        with(client.post("media/probe", source(fileId, fileVersion), call).checked()!!.asJsonObject) {
            exactly("container", "durationMs", "bitrate", "tracks")
            Probe(number("durationMs").also { require(it > 0) }, string("container"), number("bitrate"),
                getAsJsonArray("tracks").map {
                    with(it.asJsonObject) {
                        Track(number("index"), string("codec_type"), string("codec_name"),
                            if (has("language")) string("language") else null,
                            if (has("subtitleKind")) string("subtitleKind") else null)
                    }
                })
        }
    }

    fun sidecars(fileId: String, version: FileVersion, call: MediaCall = MediaCall()): List<Sidecar> = decode {
        val reply = client.post("media/sidecars", source(fileId, version), call)
        if (reply.status == 404) return@decode emptyList()
        reply.checked()!!.asJsonObject.getAsJsonArray("sidecars").map {
            with(it.asJsonObject) {
                Sidecar(id("fileId"), version(), string("name").also { name -> require(validName(name)) },
                    if (has("language")) string("language") else null, string("format"))
            }
        }
    }

    fun sidecarVtt(sidecar: Sidecar, call: MediaCall = MediaCall()): String = decode {
        client.post("media/sidecar-vtt", source(sidecar.fileId, sidecar.version), call).checked()!!.asString
    }

    fun subtitle(fileId: String, version: FileVersion, trackId: String, call: MediaCall = MediaCall()): String = decode {
        val body = source(fileId, version).apply { addProperty("trackId", trackId) }
        with(client.post("media/subtitle", body, call).checked()!!.asJsonObject) {
            exactly("fileId", "fileVersion", "trackId", "contentType", "dataBase64Url")
            if (id("fileId") != fileId || version() != version) throw MediaVersionMismatchException()
            require(id("trackId") == trackId && string("contentType") == "text/vtt")
            string("dataBase64Url").decodeUrl().decodeToString(throwOnInvalidSequence = true)
        }
    }

    fun startPlayback(startRequest: StartRequest, call: MediaCall = MediaCall()): Delivery = decode {
        with(startRequest) {
            val fields = source(fileId, version).apply {
                addProperty("targetPtsMs", targetPtsMs)
                addProperty("quality", quality.label)
                addProperty("mode", if (audioOnly) "audio_only" else "transcode")
                addProperty("audioTrack", audioTrack)
                addProperty("subtitleTrack", subtitleTrack)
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

    fun reportPosition(sessionId: String, timeline: Timeline, call: MediaCall = MediaCall()) = decode {
        val fields = session(sessionId).apply {
            add("timeline", JsonObject().apply {
                addProperty("originalDurationMs", timeline.duration)
                addProperty("originalPositionMs", timeline.position)
                addProperty("windowStartPtsMs", timeline.start)
                addProperty("windowEndPtsMs", timeline.end)
                addProperty("segmentStartPtsMs", timeline.segmentStart)
            })
        }
        with(send("media/position", "position", fields, call)) {
            exactly("kind", "sessionId", "timeline")
            require(string("kind") == "position" && id("sessionId") == sessionId)
            time()
        }
    }

    fun stopPlayback(sessionId: String, call: MediaCall = MediaCall()) {
        client.post("media/stop", session(sessionId), call).checked(204)
    }

    companion object {
        private const val CHUNK = 512 * 1024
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
