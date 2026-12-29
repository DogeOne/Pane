package dev.pane.app.transport

import com.google.gson.JsonArray
import com.google.gson.JsonObject
import com.google.gson.JsonPrimitive
import dev.pane.app.auth.*
import dev.pane.app.auth.Target
import dev.pane.app.data.PaneRepository
import dev.pane.app.lan.TransportPathMode
import dev.pane.app.netguard.DirectPathGuard
import dev.pane.app.protocol.*
import dev.pane.app.security.DeviceIdentity
import okhttp3.Headers
import java.io.Closeable
import java.util.UUID
import java.io.IOException

class PairingDeniedException : IOException("Pairing denied or invite no longer available.")

/** One QR invitation per client. Only the verified, matching PC response can reach the store. */
class PairingClient internal constructor(
    private val phone: DeviceIdentity,
    private val guard: DirectPathGuard,
    invite: JsonObject,
    repository: PaneRepository? = null,
    private val save: (String, String, String, String, ByteArray) -> Unit
) : Closeable {
    constructor(repository: PaneRepository, guard: DirectPathGuard, invite: JsonObject) :
        this(repository.identity, guard, invite, repository, repository.enrollment())

    init { require(guard.mode == TransportPathMode.LAN) }
    private val exchange = PairingExchange(invite, phone)
    private val client = DirectClient(guard, phone, exchange.pin)
    private val registration = repository?.trackPairing(phone, client)
    private var started = false

    @Synchronized fun pair(displayName: String, displaySas: (String) -> Unit) {
        check(!started)
        started = true
        val headers = Headers.Builder().add("Pane-Phone-Id", phone.id)
            .add("Pane-Phone-Nonce", exchange.phoneNonce).build()
        val (challenge, reply) = post("/pair/challenge", exchange.invite, headers)
        val signature = reply.values("Pane-Host-Signature").single()
        val response = exchange.respond(challenge, signature)
        displaySas(exchange.sas)
        val (confirmation, _) = post("/pair/response", response, Headers.Builder().build())
        exchange.finish(confirmation) { host, secret ->
            save(host, displayName, exchange.pin, guard.peer.authority(), secret)
        }
    }

    private fun post(path: String, value: JsonObject, headers: Headers): Pair<JsonObject, Headers> {
        val request = UUID.randomUUID().toString()
        val envelope = JsonObject().apply {
            addProperty("version", 1)
            addProperty("messageId", UUID.randomUUID().toString())
            addProperty("requestId", request)
            addProperty("lane", "control")
            add("payload", value)
        }
        val reply = client.execute("POST", path, envelope, headers)
        if (reply.status != 200) throw PairingDeniedException()
        val message = requireNotNull(reply.body).asJsonObject
        message.exactly("version", "messageId", "requestId", "lane", "payload")
        require(message["version"] == JsonPrimitive(1) && message.string("messageId").matches(deviceIdFormat))
        require(message.string("lane") == "control" && message.string("requestId") == request)
        return message.getAsJsonObject("payload") to reply.headers
    }

    override fun close() {
        client.close()
        registration?.close()
    }
}

class BusinessClient internal constructor(
    internal val hostId: String, private val client: DirectClient,
    internal val repository: PaneRepository? = null, private val detach: () -> Unit
) : Closeable {
    companion object {
        fun connect(
            repository: PaneRepository, host: String, guard: DirectPathGuard, invalidateCache: (Long) -> Unit
        ): BusinessClient = connect(repository, host, guard, null, invalidateCache = invalidateCache)

        internal fun connect(
            repository: PaneRepository, host: String, guard: DirectPathGuard,
            expected: PaneRepository.PairingGeneration?, claimDial: (() -> Boolean)? = null,
            invalidateCache: (Long) -> Unit
        ): BusinessClient = repository.track(host, expected, guard.target) { pin, detach ->
            val client = DirectClient(guard, repository.identity, pin, invalidateCache)
            client.claimDial = claimDial
            BusinessClient(host, client, repository, detach)
        }
    }

    val activeEndpoint get() = client.activeEndpoint
    fun diagnostics(call: MediaCall = MediaCall()) = client.execute("GET", "/v1/diagnostics", null, mediaCall = call)
    fun shares(call: MediaCall = MediaCall()) = client.execute("GET", "/v1/shares", null, mediaCall = call)
    fun listTrash() = client.execute("GET", "/v1/trash/list", null)
    fun remoteDesktop(call: MediaCall? = null) = client.execute("GET", "/v1/remote-desktop", null, mediaCall = call)

    internal fun remoteTarget(options: JsonObject) =
        Target(OperationType.REMOTE_CONTROL, hostId, Wire.canonical(options).sha256().hex())

    internal fun startRemote(options: JsonObject, gate: AuthGate, token: OperationAuthToken, call: MediaCall): Reply {
        val snapshot = options.deepCopy()
        check(gate.consume(token, remoteTarget(snapshot)))
        return client.execute("POST", "/v1/remote-desktop/session", snapshot, mediaCall = call)
    }

    internal fun remoteStream(id: String, call: MediaCall, read: (java.io.InputStream) -> Unit) =
        client.stream("/v1/remote-desktop/stream", mapOf("sessionId" to id), call, read)

    internal fun remoteClipboard(id: String, call: MediaCall) =
        client.execute("GET", "/v1/remote-desktop/clipboard", null, query = mapOf("sessionId" to id), mediaCall = call)

    internal fun remotePost(route: String, value: JsonObject, call: MediaCall): Reply {
        require(route in setOf("input", "clipboard", "stop"))
        return client.execute("POST", "/v1/remote-desktop/$route", value, mediaCall = call)
    }

    val mediaRevision get() = client.mediaRevision
    fun requireActive() = client.requireActive()
    fun evictIdleConnections() = client.evictIdleConnections()

    fun getPlaybackProgress(shareId: String, relativePath: String, call: MediaCall = MediaCall()) =
        client.execute("GET", "/v1/playback/progress", null,
            query = mapOf("shareId" to shareId, "relativePath" to relativePath), mediaCall = call)

    fun savePlaybackProgress(shareId: String, relativePath: String, fileVersion: FileVersion,
                             positionMs: Long, durationMs: Long, call: MediaCall = MediaCall()): Reply {
        require(positionMs in 0..durationMs && durationMs in 1..9007199254740991L)
        return client.execute("PUT", "/v1/playback/progress", JsonObject().apply {
            addProperty("shareId", shareId)
            addProperty("relativePath", relativePath)
            add("fileVersion", fileVersion.json())
            addProperty("positionMs", positionMs)
            addProperty("durationMs", durationMs)
        }, mediaCall = call)
    }

    fun post(route: String, value: JsonObject, call: MediaCall? = null,
             query: Map<String, String> = emptyMap(), gate: AuthGate? = null, token: OperationAuthToken? = null): Reply {
        require(route in setOf("files/browse", "files/search", "files/resolve", "files/stat", "files/organize",
            "files/upload/start", "files/upload/chunk", "files/upload/commit", "files/upload/status", "files/download/chunk",
            "files/download/finish", "media/original-range", "media/tail-read", "media/start", "media/fmp4-get",
            "media/hls-get", "media/position", "media/cancel", "media/probe", "media/hls-playlist", "media/stop",
            "media/thumbnail", "media/filmstrip", "media/subtitle", "trash/tag", "trash/restore"))
        if (route == "trash/tag") {
            val snapshot = value.deepCopy()
            check(gate != null && token != null && gate.consume(token, trashTarget(snapshot)))
            return client.execute("POST", "/v1/trash/tag", snapshot, mediaCall = call)
        }
        return client.execute("POST", "/v1/$route", value, query = query, mediaCall = call)
    }

    internal fun trashTarget(value: JsonObject): Target {
        value.exactly("shareId", "relativePath", "fileVersion")
        val label = hostId + " / " + value.string("shareId") + "/" + value.string("relativePath")
        return Target(OperationType.DELETE_FILE, label, Wire.canonical(value).sha256().hex())
    }

    internal fun trashBatchTarget(requests: List<JsonObject>): Target {
        require(requests.isNotEmpty())
        val snapshot = JsonArray()
        requests.forEach {
            it.exactly("shareId", "relativePath", "fileVersion")
            snapshot.add(it)
        }
        return Target(OperationType.DELETE_FILE, hostId, Wire.canonical(snapshot).sha256().hex())
    }

    // Consume the strong grant exactly once. Each resulting operation can send only its
    // own frozen payload, only once, even on an ambiguous network failure.
    internal fun authorizeTrashBatch(requests: List<JsonObject>, gate: AuthGate, token: OperationAuthToken): List<() -> Reply> {
        val snapshot = requests.map { it.deepCopy() }
        check(gate.consume(token, trashBatchTarget(snapshot)))
        return snapshot.map { request ->
            val used = java.util.concurrent.atomic.AtomicBoolean()
            val send: () -> Reply = {
                check(used.compareAndSet(false, true))
                client.execute("POST", "/v1/trash/tag", request)
            }
            send
        }
    }

    fun deleteTarget(envelope: JsonObject): Target {
        val payload = envelope.getAsJsonObject("payload")
        require(payload.string("kind") == "recoverable_delete")
        return Target(OperationType.DELETE_FILE, hostId, Wire.canonical(payload).sha256().hex())
    }

    fun recycle(envelope: JsonObject, gate: AuthGate, token: OperationAuthToken): Reply {
        val snapshot = envelope.deepCopy()
        check(gate.consume(token, deleteTarget(snapshot)))
        return client.execute("POST", "/v1/files/recycle", snapshot)
    }

    override fun close() {
        client.close()
        detach()
    }
}
