package dev.pane.app.transport

import com.google.gson.JsonElement
import com.google.gson.JsonPrimitive
import dev.pane.app.api.LanFailure
import dev.pane.app.lan.Endpoint
import dev.pane.app.lan.TransportPathMode
import dev.pane.app.netguard.DirectPathGuard
import dev.pane.app.netguard.VerifiedPath
import dev.pane.app.p2p.P2pSession
import dev.pane.app.protocol.Wire
import dev.pane.app.security.DeviceIdentity
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.suspendCancellableCoroutine
import kotlinx.coroutines.withContext
import kotlin.coroutines.resume
import kotlin.coroutines.resumeWithException
import okhttp3.*
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.RequestBody.Companion.toRequestBody
import okhttp3.internal.http2.ConnectionShutdownException
import okhttp3.internal.http2.ErrorCode
import okhttp3.internal.http2.StreamResetException
import java.io.Closeable
import java.io.EOFException
import java.io.IOException
import java.io.InputStream
import java.io.InterruptedIOException
import java.net.*
import java.util.WeakHashMap
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicBoolean
import java.util.concurrent.atomic.AtomicLong
import javax.net.SocketFactory
import javax.net.ssl.SSLPeerUnverifiedException
import javax.net.ssl.SSLSocket
import java.security.cert.X509Certificate

internal fun IOException.isTerminalProbeFailure(): Boolean = generateSequence<Throwable>(this) { it.cause }.any {
    it is javax.net.ssl.SSLException || it is ProtocolException || it is InvalidResponse ||
        it is HostKeyChangedException || it is LanFailure ||
        (it is StreamResetException && it.errorCode == ErrorCode.PROTOCOL_ERROR)
}

internal fun IOException.isCallDeadline(callCancelled: Boolean, token: MediaCall?): Boolean =
    javaClass == InterruptedIOException::class.java && message == "timeout" && callCancelled &&
        token?.isCancelled != true && !isTerminalProbeFailure()

internal class InvalidResponse(message: String) : IOException(message)

/** Cancel the actual HTTP/2 stream even while the IO thread is blocked in execute(). */
internal suspend fun <T> withCall(block: (MediaCall) -> T): T = withContext(Dispatchers.IO) {
    suspendCancellableCoroutine { continuation ->
        val call = MediaCall()
        continuation.invokeOnCancellation { call.cancel() }
        try {
            continuation.resume(block(call))
        } catch (e: Exception) {
            continuation.resumeWithException(e)
        }
    }
}

class Reply internal constructor(val status: Int, val body: JsonElement?, val headers: Headers, val epoch: Long?)

/** Cancellation may race construction of the HTTP/2 stream. Remember it even before attach. */
class MediaCall(val id: String = java.util.UUID.randomUUID().toString()) {
    private var call: Call? = null
    private var cancelled = false
    @get:Synchronized internal val isCancelled: Boolean get() = cancelled
    @Synchronized internal fun attach(value: Call, replace: Boolean = false) {
        if (cancelled) throw java.io.InterruptedIOException()
        check(replace || call == null)
        call = value
    }
    @Synchronized fun cancel() {
        cancelled = true
        call?.cancel()
    }
}

/** One paired trust anchor, destination and connection pool per client. Only DDNS uses network DNS. */
internal class DirectClient(
    private val guard: DirectPathGuard, identity: DeviceIdentity, pin: String,
    internal val tunnel: P2pSession?, private val onEpochChanged: (Long) -> Unit
) : Closeable {
    constructor(guard: DirectPathGuard, identity: DeviceIdentity, pin: String, onEpochChanged: (Long) -> Unit = {}) :
        this(guard, identity, pin, null, onEpochChanged)

    init {
        require((guard.mode == TransportPathMode.P2P_DIRECT) == (tunnel != null))
        if (tunnel != null) require(guard.peer == tunnel.remote)
    }

    private val epochListeners = mutableSetOf<(Long) -> Unit>()
    @Synchronized fun observeTunnelEpoch(listener: (Long) -> Unit): Closeable {
        checkPath()
        epochs.values.firstOrNull()?.let(listener)
        epochListeners.add(listener)
        return Closeable { synchronized(this) { epochListeners.remove(listener) } }
    }
    private val closed = AtomicBoolean()
    // Installed before the first call. Only one guarded route may proceed to TLS.
    @Volatile internal var claimDial: (() -> Boolean)? = null
    private val trust = HostTrust(pin)
    @Volatile var verifiedHostSpki: ByteArray? = null
        private set
    internal var onHostVerified: ((ByteArray) -> Unit)? = null
    private val peer = guard.target
    @Volatile var activeEndpoint: Endpoint? = null
        private set
    private val epochs = WeakHashMap<Connection, Long>()
    private val seenConnections = WeakHashMap<Connection, Boolean>()
    private var observedEpoch = false
    @Volatile var mediaRevision = 0L
        private set

    fun requireActive() { checkPath() }
    fun evictIdleConnections() { if (tunnel == null) http.connectionPool.evictAll() }
    private class Exchange(val verified: VerifiedPath) {
        var connection: Connection? = null
        @Volatile var reusedConnection: Boolean = false
        @Volatile var headersCommitted: Boolean = false
    }
    private val sockets = ConcurrentHashMap.newKeySet<Socket>()
    private val socketCreationCount = AtomicLong()
    private val base = HttpUrl.Builder().scheme("https").host(peer.host).port(peer.port).build()

    private fun checkPath(expected: VerifiedPath? = null): VerifiedPath {
        if (closed.get() || tunnel?.isAllowed() == false) throw IOException("Client closed")
        return guard.requirePath(expected)
    }

    // Intercept creation before connect and keep raw sockets reachable even during handshakes.
    private val socketFactory = object : SocketFactory() {
        override fun createSocket(): Socket {
            val verified = checkPath()
            socketCreationCount.incrementAndGet()
            if (tunnel != null) return tunnel.socket()
            val socket = object : Socket(Proxy.NO_PROXY) {
                override fun connect(endpoint: SocketAddress, timeout: Int) {
                    checkPath(verified)
                    if (endpoint !is InetSocketAddress || endpoint.isUnresolved || endpoint.port != peer.port ||
                        !guard.accepts(endpoint.address)) throw IOException("Endpoint mismatch")
                    verified.bindNetwork?.invoke(this)
                    verified.local?.let { bind(InetSocketAddress(it, 0)) }
                    super.connect(endpoint, timeout)
                    checkPath(verified)
                    claimDial?.let { claim ->
                        if (!claim()) {
                            close()
                            throw SocketException("Another route connected")
                        }
                        claimDial = null
                    }
                }
                override fun close() {
                    sockets.remove(this)
                    super.close()
                }
            }
            sockets.add(socket)
            try { checkPath(verified) } catch (e: IOException) { socket.close(); throw e }
            return socket
        }
        override fun createSocket(host: String, port: Int): Socket = throw IOException()
        override fun createSocket(host: InetAddress, port: Int): Socket = throw IOException()
        override fun createSocket(host: String, port: Int, local: InetAddress, p: Int): Socket = throw IOException()
        override fun createSocket(host: InetAddress, port: Int, local: InetAddress, p: Int): Socket = throw IOException()
    }

    private val http = OkHttpClient.Builder()
        .apply {
            if (tunnel != null) {
                connectionPool(ConnectionPool(1, 24, TimeUnit.HOURS))
                pingInterval(20, TimeUnit.SECONDS)
            }
        }
        .proxy(Proxy.NO_PROXY)
        .dns { host ->
            if (host != base.host) throw UnknownHostException()
            val path = checkPath()
            peer.address?.let { listOf(it) } ?: run {
                val answers = path.resolve?.invoke(host) ?: throw UnknownHostException()
                checkPath(path)
                answers.filter(guard::accepts).distinct().sortedBy { it !is Inet6Address }
                    .ifEmpty { throw UnknownHostException() }
            }
        }
        .fastFallback(true)
        .socketFactory(socketFactory)
        .sslSocketFactory(tls(identity, trust).socketFactory, trust)
        .hostnameVerifier { _, session ->
            // Numeric hints change. The QR's full leaf SPKI is the sole host identity.
            (session.peerCertificates.firstOrNull() as? X509Certificate)?.let(trust::matches) == true
        }
        .connectionSpecs(listOf(ConnectionSpec.Builder(ConnectionSpec.RESTRICTED_TLS).tlsVersions(TlsVersion.TLS_1_3).build()))
        // OkHttp requires HTTP_1_1 in an HTTPS protocol list. Reject before writing any HTTP request.
        .protocols(listOf(Protocol.HTTP_2, Protocol.HTTP_1_1))
        .retryOnConnectionFailure(false).followRedirects(false).followSslRedirects(false)
        .readTimeout(2, TimeUnit.MINUTES)
        .addNetworkInterceptor { chain ->
            val connection = chain.connection() ?: throw IOException("Missing connection")
            val socket = connection.socket()
            val handshake = connection.handshake()
            if (connection.protocol() != Protocol.HTTP_2 || handshake?.tlsVersion != TlsVersion.TLS_1_3 ||
                handshake.localCertificates.isEmpty() || connection.route().proxy.type() != Proxy.Type.DIRECT) {
                socket.close()
                throw SSLPeerUnverifiedException("TLS 1.3, HTTP/2 and client authentication required")
            }
            val request = chain.request()
            if (verifiedHostSpki == null) {
                // OkHttp's platform chain cleaner may return no CA chain for a pinned,
                // self-signed peer. Read the actual BCJSSE session authenticated above.
                val leaf = (socket as? SSLSocket)?.session?.peerCertificates?.firstOrNull() as? X509Certificate
                if (leaf == null || !trust.matches(leaf)) {
                    socket.close()
                    throw SSLPeerUnverifiedException("Missing pinned host key")
                }
                val spki = leaf.publicKey.encoded
                onHostVerified?.invoke(spki)
                verifiedHostSpki = spki
            }
            val exchange = request.tag(Exchange::class.java) ?: throw IOException("Missing path authorization")
            val verified = checkPath(exchange.verified)
            exchange.connection = connection
            exchange.reusedConnection = synchronized(this) { seenConnections.put(connection, true) != null }
            if ((verified.local != null && socket.localAddress != verified.local) ||
                !guard.accepts(socket.inetAddress) || socket.port != peer.port) {
                socket.close()
                throw IOException("Unverified socket route")
            }
            // A device-local IPv6 scope ID has no meaning on the PC. The WAN tuple
            // contains the actual address bytes and ports, without an Android zone.
            fun endpoint(ip: InetAddress, port: Int) = Endpoint(
                if (verified.mode == TransportPathMode.LAN) ip else InetAddress.getByAddress(ip.address), port)
            val observed = endpoint(socket.localAddress, socket.localPort)
            val server = endpoint(socket.inetAddress, socket.port)
            activeEndpoint = server
            val response = chain.proceed(request.newBuilder()
                .header("Pane-Client-Endpoint", observed.authority())
                .header("Pane-Server-Endpoint", server.authority())
                .header("Pane-LAN-Permission", verified.grant.header)
                .header("Pane-Direct-Evidence", verified.evidence)
                .build())
            exchange.headersCommitted = true
            try {
                checkPath(verified)
                if (!response.rejectedProbe) observeEpoch(connection, response.headers)
                response
            } catch (e: Exception) { response.close(); throw e }
        }.build()

    private val subscription = guard.onPause { cancel() }
    init {
        tunnel?.onLoss { if (!closed.get()) guard.pause() }
    }

    private val Response.rejectedProbe get() =
        request.url.encodedPath == "/v1/diagnostics" && (code == 401 || code == 403)

    @Synchronized private fun observeEpoch(connection: Connection, headers: Headers) {
        val current = epoch(headers) ?: return
        val prior = epochs[connection]
        if (prior != null && current < prior) throw InvalidResponse("Stale media epoch")
        if (prior != current) {
            // A replacement connection also has a new grant namespace, even at epoch zero.
            if (observedEpoch) mediaRevision++
            observedEpoch = true
            epochs[connection] = current
            onEpochChanged(current)
            epochListeners.forEach { it(current) }
        }
    }

    private fun epoch(headers: Headers): Long? {
        val entries = headers.values("Pane-Media-Cache-Epoch")
        if (entries.isEmpty()) return null
        return entries.singleOrNull()?.takeIf { it.matches(Regex("0|[1-9][0-9]{0,18}")) }?.toLongOrNull()
            ?: throw InvalidResponse("Invalid media epoch")
    }

    private fun IOException.isStalePooledSocketFailure(exchange: Exchange?): Boolean = when (this) {
        is ConnectionShutdownException, is EOFException, is SocketException -> true
        is StreamResetException -> errorCode == ErrorCode.REFUSED_STREAM ||
            (errorCode == ErrorCode.CANCEL && exchange?.connection?.socket()?.isClosed == true)
        else -> false
    }

    fun execute(method: String, path: String, body: JsonElement?, headers: Headers = Headers.EMPTY,
                query: Map<String, String> = emptyMap(), mediaCall: MediaCall? = null,
                approvalTimeoutMs: Long? = null): Reply {
        var attempt = 0
        while (true) {
            val socketsBefore = socketCreationCount.get()
            var currentExchange: Exchange? = null
            try {
                return exchange(method, path, body, headers, query, mediaCall, approvalTimeoutMs, replaceCall = attempt > 0,
                    onExchange = { currentExchange = it }) { response, exchange, _ ->
                    // A slow, oversized or malformed denial body must never turn a rejected
                    // pairing into a timeout that would trigger another connection attempt.
                    if (response.rejectedProbe || path.startsWith("/pair/") && response.code == 403)
                        return@exchange Reply(response.code, null, response.headers, null)
                    val limit = when {
                        path == "/v1/media/thumbnail" -> 3L shl 20
                        path == "/v1/media/filmstrip" -> 7L shl 20
                        path == "/v1/trash/list" -> 8L shl 20
                        path.startsWith("/v1/media/") || path == "/v1/files/download/chunk" -> 32L shl 20
                        else -> 2L shl 20
                    }
                    val value = if (path == "/v1/media/sidecar-vtt" && response.code == 200) {
                        val type = response.body.contentType()
                        val source = response.body.source()
                        val maxVtt = 8L shl 20
                        if (type?.type != "text" || type.subtype != "vtt" || source.request(maxVtt + 1))
                            throw InvalidResponse("Invalid WebVTT response")
                        JsonPrimitive(source.readByteArray().decodeToString(throwOnInvalidSequence = true))
                    } else response.readJson(limit)
                    checkPath(exchange.verified)
                    val received = epoch(response.headers)
                    // An HTTP/2 stream may finish after a newer epoch on another stream.
                    synchronized(this) {
                        if (received != null && epochs[exchange.connection] != received) throw InvalidResponse("Stale media epoch")
                        Reply(response.code, value, response.headers, received)
                    }
                }
            } catch (e: IOException) {
                val ex = currentExchange
                val usedPooled = ex?.reusedConnection == true ||
                    (ex?.connection == null && socketCreationCount.get() == socketsBefore && activeEndpoint != null)
                val retryable = tunnel == null && attempt == 0 &&
                    method == "GET" &&
                    !closed.get() &&
                    !trust.changed &&
                    mediaCall?.isCancelled != true &&
                    ex?.headersCommitted != true &&
                    usedPooled &&
                    e.isStalePooledSocketFailure(ex)
                if (retryable) {
                    try {
                        checkPath()
                    } catch (_: IOException) {
                        throw e
                    }
                    evictIdleConnections()
                    attempt++
                    continue
                }
                throw e
            }
        }
    }

    private fun Response.readJson(limit: Long): JsonElement? {
        val source = body.source()
        if (body.contentLength() > limit || source.request(limit + 1)) throw InvalidResponse("Response too large")
        if (code == 204 || (!isSuccessful && source.exhausted())) return null
        val bytes = source.readByteArray()
        return try { Wire.parse(bytes) }
        catch (_: IllegalArgumentException) {
            if (isSuccessful) throw InvalidResponse("Invalid response JSON")
            // Keep plain-text errors confined to desktop codes. The API verifies the matching status.
            if (request.url.encodedPath.startsWith("/v1/remote-desktop") && bytes.size <= 64) {
                val code = bytes.decodeToString().trim()
                if (code in setOf("remote_control_disabled", "remote_input_disabled", "remote_clipboard_disabled",
                        "remote_audio_disabled", "audio_attached", "audio_unavailable",
                        "desktop_unavailable", "clipboard_no_text", "ffmpeg_unavailable")) return JsonPrimitive(code)
            }
            null
        }
    }

    // A stream belongs to a single session. Use the verified exchange directly, without GET retries.
    fun stream(path: String, query: Map<String, String>, call: MediaCall, read: (InputStream) -> Unit): Reply =
        exchange("GET", path, null, Headers.EMPTY, query, call) { response, exchange, _ ->
            val error = if (response.code == 200) {
                read(response.body.byteStream())
                null
            } else response.readJson(65536)
            checkPath(exchange.verified)
            Reply(response.code, error, response.headers, null)
        }

    private fun <T> exchange(method: String, path: String, body: JsonElement?, headers: Headers,
                             query: Map<String, String>, mediaCall: MediaCall?, approvalTimeoutMs: Long? = null,
                             replaceCall: Boolean = false, onExchange: (Exchange) -> Unit = {},
                             read: (Response, Exchange, Call) -> T): T {
        val verified = checkPath()
        val payload = body?.let(Wire::canonical)
        val limit = when (path) {
            "/v1/files/upload/chunk" -> 1500 * 1024
            "/v1/remote-desktop/input", "/v1/remote-desktop/clipboard" -> 512 * 1024
            else -> 65_536
        }
        require((payload?.size ?: 0) <= limit)
        val url = base.newBuilder().encodedPath(path).apply {
            query.forEach { (name, value) -> addQueryParameter(name, value) }
        }.build()
        val exchange = Exchange(verified).also(onExchange)
        val dialer = when {
            path == "/pair/response" -> http.newBuilder()
                .readTimeout(checkNotNull(approvalTimeoutMs), TimeUnit.MILLISECONDS).build()
            // An outer family race already occupies both dial slots. Do not start nested DNS races.
            claimDial != null && peer.mode != TransportPathMode.LAN -> http.newBuilder().fastFallback(false).build()
            else -> http
        }
        val requestBody = payload?.toRequestBody("application/json".toMediaType())
        // Also suppress HTTP follow-ups such as 503 Retry-After: 0 on this single-use response.
        val singleUse = if (path == "/pair/response" && requestBody != null) object : RequestBody() {
            override fun contentType() = requestBody.contentType()
            override fun contentLength() = requestBody.contentLength()
            override fun writeTo(sink: okio.BufferedSink) = requestBody.writeTo(sink)
            override fun isOneShot() = true
        } else requestBody
        val call = dialer.newCall(Request.Builder().url(url).headers(headers)
            .tag(Exchange::class.java, exchange)
            .method(method, singleUse).build())
        // Whole-call deadlines include socket setup, TLS and reading the response body.
        val deadlineMs = when (path) {
            "/v1/diagnostics" -> if (activeEndpoint != null) 4_000L
                else if (peer.mode == TransportPathMode.LAN) 2_500L else 8_000L
            "/v1/shares", "/v1/media/probe", "/v1/media/sidecars" -> 8_000L
            "/pair/ack", "/pair/recover" -> 15_000L
            "/v1/media/position", "/v1/playback/progress", "/v1/remote-desktop/clipboard" -> 3_000L
            "/v1/remote-desktop/input" -> 2_000L
            "/v1/remote-desktop/stop", "/v1/media/stop", "/v1/media/cancel" -> 1_500L
            else -> null
        }
        deadlineMs?.let { call.timeout().timeout(it, TimeUnit.MILLISECONDS) }
        mediaCall?.attach(call, replace = replaceCall)
        try {
            call.execute().use { response ->
                checkPath(verified)
                return read(response, exchange, call)
            }
        } catch (e: IOException) {
            if (trust.changed) {
                close()
                throw HostKeyChangedException()
            }
            // OkHttp cancels its own call on deadline. An explicit MediaCall cancel, a retired
            // client or a changed path must never masquerade as a carrier timeout.
            if (path == "/v1/diagnostics" && e.isCallDeadline(call.isCanceled(), mediaCall)) {
                checkPath(verified)
                throw SocketTimeoutException("Diagnostics deadline").apply { initCause(e) }
            }
            throw e
        }
    }

    private fun cancel() {
        tunnel?.close()
        sockets.forEach { runCatching { it.close() } }
        http.dispatcher.cancelAll()
        http.connectionPool.evictAll()
    }

    override fun close() {
        if (closed.compareAndSet(false, true)) {
            subscription.close()
            cancel()
        }
    }
}
