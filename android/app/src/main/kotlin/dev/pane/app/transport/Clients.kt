package dev.pane.app.transport

import com.google.gson.JsonArray
import com.google.gson.JsonObject
import com.google.gson.JsonPrimitive
import dev.pane.app.auth.*
import dev.pane.app.auth.Target
import dev.pane.app.data.PaneRepository
import dev.pane.app.lan.TransportPathMode
import dev.pane.app.netguard.DirectPathGuard
import dev.pane.app.p2p.P2pSession
import dev.pane.app.protocol.*
import dev.pane.app.security.DeviceIdentity
import okhttp3.Headers
import java.io.Closeable
import java.util.UUID
import java.io.IOException

class PairingDeniedException : IOException("Pairing denied or invite no longer available.")
class PairingRecoveryDenied : IOException("Pairing recovery is no longer available.")
private const val ACK_HEADER = "Pane-Pairing-Ack"

/** A new pinned LAN client per QR exchange or explicit recovery attempt. */
class PairingClient private constructor(
    private val phone: DeviceIdentity,
    private val guard: DirectPathGuard,
    private val repository: PaneRepository?,
    invite: JsonObject?,
    private val recovery: PendingPairing?,
    private val save: ((String, String, String, String, ByteArray) -> Unit)?
) : Closeable {
    constructor(repository: PaneRepository, guard: DirectPathGuard, invite: JsonObject) :
        this(repository.identity, guard, repository, invite, null, null)

    internal constructor(repository: PaneRepository, guard: DirectPathGuard, pending: PendingPairing) :
        this(repository.identity, guard, repository, null, pending, null)

    @androidx.annotation.VisibleForTesting
    internal constructor(phone: DeviceIdentity, guard: DirectPathGuard, invite: JsonObject,
                         save: (String, String, String, String, ByteArray) -> Unit) :
        this(phone, guard, null, invite, null, save)

    init {
        require(guard.mode == TransportPathMode.LAN)
        if (recovery != null) {
            require(guard.peer.authority() == recovery.lanAuthority)
            if (repository?.pendingPairing() != recovery) throw PairingRecoveryDenied()
        }
    }
    private val invite = invite?.deepCopy()
    private val enrollment = repository?.enrollment()
    private val client = DirectClient(guard, phone, this.invite?.string("hostKeyFingerprint") ?: checkNotNull(recovery).hostPin)
    private val registration = repository?.trackPairing(phone, client)
    private var started = false

    @Synchronized fun pair(displayName: String, displaySas: (String) -> Unit) {
        check(!started)
        started = true
        check(repository?.pendingPairing() == null)
        val exchange = PairingExchange(checkNotNull(invite), phone)
        try {
            pair(exchange, displayName, displaySas)
        } finally {
            // A rejected or interrupted challenge never reaches the sealing step.
            exchange.wipe()
        }
    }

    private fun pair(exchange: PairingExchange, displayName: String, displaySas: (String) -> Unit) {
        val headers = Headers.Builder().add("Pane-Phone-Id", phone.id)
            .add("Pane-Phone-Nonce", exchange.phoneNonce).build()
        val (challenge, reply) = post("/pair/challenge", exchange.invite, headers)
        val signature = reply.values("Pane-Host-Signature").single()
        val response = exchange.respond(challenge, signature)
        val authority = guard.peer.authority()
        val pending = enrollment?.let { exchange.consume(displayName, authority, it::stage) }
        displaySas(exchange.sas)
        val (confirmation, result) = post("/pair/response", response, Headers.Builder().add(ACK_HEADER, "1").build(),
            exchange.approvalTimeoutMs, pending)
        if (pending == null) {
            exchange.finish(confirmation) { host, secret ->
                checkNotNull(save)(host, displayName, exchange.pin, authority, secret)
            }
        } else {
            exchange.checkLive()
            checkNotNull(enrollment).confirm(pending, confirmation, challenge.string("hostIdentityKey").decodeUrl(44))
        }
        acknowledge(exchange.transcriptDigest, result)
        if (pending != null) repository?.dismissPairing(pending)
    }

    @Synchronized fun recover() {
        check(!started)
        started = true
        val pending = checkNotNull(recovery)
        if (repository?.pendingPairing() != pending) throw PairingRecoveryDenied()
        val (confirmation, result) = post("/pair/recover",
            Pairing.signedRequest("recover", pending.transcriptDigest, phone), pending = pending)
        checkNotNull(enrollment).confirm(pending, confirmation, client.verifiedHostSpki)
        acknowledge(pending.transcriptDigest, result)
        checkNotNull(repository).dismissPairing(pending)
    }

    // Only reached after Room has committed the verified pairing. A lost ACK, invalid
    // receipt or ambiguous failure leaves the seal intact for another explicit recovery.
    private fun acknowledge(digest: String, result: Headers) {
        when (result.values(ACK_HEADER)) {
            emptyList<String>(), listOf("committed") -> Unit
            listOf("required") -> {
                val (receipt, _) = post("/pair/ack", Pairing.signedRequest("ack", digest, phone))
                receipt.exactly("kind", "transcriptDigest", "committed")
                require(receipt.string("kind") == "pairing_ack_result" &&
                    receipt.string("transcriptDigest") == digest && receipt["committed"] == JsonPrimitive(true))
            }
            else -> throw InvalidResponse("Unexpected pairing acknowledgement")
        }
    }

    private fun post(path: String, value: JsonObject, headers: Headers = Headers.EMPTY,
                     approvalTimeoutMs: Long? = null, pending: PendingPairing? = null): Pair<JsonObject, Headers> {
        val request = UUID.randomUUID().toString()
        val envelope = JsonObject().apply {
            addProperty("version", 1)
            addProperty("messageId", UUID.randomUUID().toString())
            addProperty("requestId", request)
            addProperty("lane", "control")
            add("payload", value)
        }
        val reply = client.execute("POST", path, envelope, headers, approvalTimeoutMs = approvalTimeoutMs)
        if (reply.status == 403 && path != "/pair/ack") {
            if (pending != null) repository?.dismissPairing(pending)
            if (path == "/pair/recover") throw PairingRecoveryDenied()
            throw PairingDeniedException()
        }
        if (reply.status != 200) throw IOException("Pairing request failed")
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
    internal val repository: PaneRepository? = null, private val ownsConnection: Boolean = true,
    private val detach: () -> Unit
) : Closeable {
    companion object {
        internal fun connectP2p(
            repository: PaneRepository, session: P2pSession, guard: DirectPathGuard,
            invalidateCache: (Long) -> Unit = {}
        ): BusinessClient = repository.track(session.hostId, session.generation, guard.target) { pin, detach ->
            val client = DirectClient(guard, repository.identity, pin, session, invalidateCache)
            client.onHostVerified = { repository.rememberSpki(session.hostId, session.generation, pin, it) }
            BusinessClient(session.hostId, client, repository, detach = detach)
        }

        fun connect(
            repository: PaneRepository, host: String, guard: DirectPathGuard, invalidateCache: (Long) -> Unit
        ): BusinessClient = connect(repository, host, guard, null, invalidateCache = invalidateCache)

        internal fun connect(
            repository: PaneRepository, host: String, guard: DirectPathGuard,
            expected: PaneRepository.PairingGeneration?, claimDial: (() -> Boolean)? = null,
            invalidateCache: (Long) -> Unit
        ): BusinessClient = repository.track(host, expected, guard.target) { pin, detach ->
            val client = DirectClient(guard, repository.identity, pin, invalidateCache)
            val generation = checkNotNull(repository.generation(host))
            client.onHostVerified = { repository.rememberSpki(host, generation, pin, it) }
            client.claimDial = claimDial
            BusinessClient(host, client, repository, detach = detach)
        }
    }

    // Media, previews and transfers normally own independent connections. On pane-h2
    // each owns its own API scope and epoch subscription on the single multiplexed pool.
    internal fun borrowP2p(onEpoch: (Long) -> Unit): BusinessClient = synchronized(client) {
        checkNotNull(client.tunnel)
        // Subscribe and snapshot under the same lock as DirectClient.observeEpoch.
        val subscription = client.observeTunnelEpoch(onEpoch)
        BusinessClient(hostId, client, repository, ownsConnection = false) { subscription.close() }
    }

    internal val icePair get() = client.tunnel?.pair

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

    internal fun remoteAudio(id: String, call: MediaCall, read: (java.io.InputStream) -> Unit) =
        client.stream("/v1/remote-desktop/audio", mapOf("sessionId" to id), call, read)

    internal fun remoteClipboard(id: String, call: MediaCall) =
        client.execute("GET", "/v1/remote-desktop/clipboard", null, query = mapOf("sessionId" to id), mediaCall = call)

    internal fun remotePost(route: String, value: JsonObject, call: MediaCall): Reply {
        require(route in setOf("input", "clipboard", "stop"))
        return client.execute("POST", "/v1/remote-desktop/$route", value, mediaCall = call)
    }

    private val baseRevision = if (ownsConnection) 0L else client.mediaRevision
    val mediaRevision get() = client.mediaRevision - baseRevision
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
            "media/thumbnail", "media/filmstrip", "media/subtitle", "media/sidecars", "media/sidecar-vtt",
            "trash/tag", "trash/restore"))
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
        if (ownsConnection) client.close()
        detach()
    }
}
