package dev.pane.app.transport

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
        ): BusinessClient = repository.track(host) { pin, detach ->
            BusinessClient(host, DirectClient(guard, repository.identity, pin, invalidateCache), repository, detach)
        }
    }

    val activeEndpoint get() = client.activeEndpoint
    fun diagnostics() = client.execute("GET", "/v1/diagnostics", null)
    fun shares() = client.execute("GET", "/v1/shares", null)
    fun listTrash() = client.execute("GET", "/v1/trash/list", null)
    fun agentsOverview(call: MediaCall? = null) =
        client.execute("GET", "/v1/agents/overview", null, mediaCall = call)

    fun agentSession(sessionId: String, call: MediaCall? = null): Reply {
        require(sessionId.matches(deviceIdFormat))
        return client.execute("GET", "/v1/agents/session", null,
            query = mapOf("sessionId" to sessionId), mediaCall = call)
    }

    internal fun streamAgentSession(sessionId: String, call: MediaCall, onData: (String) -> Unit): Int {
        require(sessionId.matches(deviceIdFormat))
        return client.streamAgentSession(sessionId, call, onData)
    }

    val mediaRevision get() = client.mediaRevision
    fun requireActive() = client.requireActive()

    fun getPlaybackProgress(shareId: String, relativePath: String) =
        client.execute("GET", "/v1/playback/progress", null,
            query = mapOf("shareId" to shareId, "relativePath" to relativePath))

    fun savePlaybackProgress(shareId: String, relativePath: String, fileVersion: FileVersion,
                             positionMs: Long, durationMs: Long): Reply {
        require(positionMs in 0..durationMs && durationMs in 1..9007199254740991L)
        return client.execute("PUT", "/v1/playback/progress", JsonObject().apply {
            addProperty("shareId", shareId)
            addProperty("relativePath", relativePath)
            add("fileVersion", fileVersion.json())
            addProperty("positionMs", positionMs)
            addProperty("durationMs", durationMs)
        })
    }

    fun post(route: String, value: JsonObject, call: MediaCall? = null,
             query: Map<String, String> = emptyMap(), gate: AuthGate? = null, token: OperationAuthToken? = null): Reply {
        require(route in setOf("files/browse", "files/search", "files/stat", "files/organize",
            "files/upload/start", "files/upload/chunk", "files/upload/commit", "files/download/chunk",
            "files/download/finish", "media/original-range", "media/tail-read", "media/start", "media/fmp4-get",
            "media/hls-get", "media/position", "media/cancel", "media/probe", "media/hls-playlist", "media/stop",
            "media/thumbnail", "media/filmstrip", "media/subtitle", "events/catch-up", "trash/tag", "trash/restore",
            "agents/session/create", "agents/session/send", "agents/session/interrupt", "agents/approval/decide"))
        if (route == "agents/approval/decide") {
            // Enforce consent even for callers of the raw route. Send exactly the snapshot we checked.
            val snapshot = value.deepCopy()
            snapshot.exactly("approvalId", "decision", "idempotencyKey")
            val target = approvalTarget(snapshot.string("approvalId"), snapshot.string("decision"))
            check(gate != null && token != null && gate.consume(token, target))
            return client.execute("POST", "/v1/$route", snapshot, mediaCall = call)
        }
        if (route == "trash/tag") {
            val snapshot = value.deepCopy()
            check(gate != null && token != null && gate.consume(token, trashTarget(snapshot)))
            return client.execute("POST", "/v1/trash/tag", snapshot, mediaCall = call)
        }
        return client.execute("POST", "/v1/$route", value, query = query, mediaCall = call)
    }

    internal fun approvalTarget(approvalId: String, decision: String = "approve"): Target {
        require(decision == "approve" || decision == "reject")
        require(approvalId.matches(deviceIdFormat))
        val binding = JsonObject().apply {
            addProperty("hostId", hostId)
            addProperty("approvalId", approvalId)
            addProperty("decision", decision)
        }
        val operation = if (decision == "approve") OperationType.AGENT_APPROVAL else OperationType.AGENT_REJECTION
        return Target(operation, approvalId, Wire.canonical(binding).sha256().hex())
    }

    internal fun trashTarget(value: JsonObject): Target {
        value.exactly("shareId", "relativePath", "fileVersion")
        val label = hostId + " / " + value.string("shareId") + "/" + value.string("relativePath")
        return Target(OperationType.DELETE_FILE, label, Wire.canonical(value).sha256().hex())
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
