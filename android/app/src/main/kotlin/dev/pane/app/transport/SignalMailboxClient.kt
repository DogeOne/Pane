package dev.pane.app.transport

import com.google.gson.JsonObject
import dev.pane.app.api.number
import dev.pane.app.api.utc
import dev.pane.app.protocol.*
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.RequestBody.Companion.toRequestBody
import java.io.Closeable
import java.io.IOException
import java.net.*
import java.time.Instant
import java.util.concurrent.TimeUnit
import javax.net.SocketFactory

private val signalHostname = Regex(
    "^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?(\\.[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)+$"
)
private val signalPort = Regex("[1-9][0-9]{0,4}")
private val signalOctet = Regex("0|[1-9][0-9]{0,2}")

/**
 * Matches daemon store.ValidSignalURL strictly: empty disables signaling, otherwise origin-only
 * https:// (or loopback-only http://127.0.0.1[:port] / http://[::1][:port]), <= 512 chars,
 * no userinfo, no path beyond optional trailing '/', no query/fragment/percent/backslash.
 */
fun isValidSignalUrl(raw: String): Boolean {
    if (raw.isEmpty()) return true
    if (raw.length > 512) return false
    if (raw.any { it in "?#%\\@" || it.isISOControl() || it.isWhitespace() }) return false
    val schemeEnd = raw.indexOf("://")
    if (schemeEnd <= 0) return false
    val scheme = raw.substring(0, schemeEnd)
    if (scheme != "https" && scheme != "http") return false

    val rest = raw.substring(schemeEnd + 3)
    if (rest.isEmpty()) return false
    val slash = rest.indexOf('/')
    val authority = when {
        slash == -1 -> rest
        slash == rest.length - 1 -> rest.substring(0, slash)
        else -> return false
    }
    if (authority.isEmpty() || authority.endsWith(':')) return false

    val host: String
    val port: String?
    val bracketed = authority.startsWith('[')
    if (bracketed) {
        val close = authority.indexOf(']')
        if (close <= 1) return false
        host = authority.substring(1, close)
        val tail = authority.substring(close + 1)
        port = when {
            tail.isEmpty() -> null
            tail.startsWith(':') -> tail.substring(1)
            else -> return false
        }
    } else {
        val colon = authority.indexOf(':')
        if (colon == -1) {
            host = authority
            port = null
        } else {
            if (authority.indexOf(':', colon + 1) != -1) return false
            host = authority.substring(0, colon)
            port = authority.substring(colon + 1)
        }
    }
    if (host.isEmpty()) return false
    if (port != null) {
        if (!signalPort.matches(port)) return false
        val num = port.toIntOrNull() ?: return false
        if (num !in 1..65535) return false
    }
    if (scheme == "http" && host != "127.0.0.1" && host != "::1") return false

    if (bracketed) {
        if (':' !in host || !host.all { it in '0'..'9' || it in 'a'..'f' || it in 'A'..'F' || it == ':' }) return false
        val ip = runCatching { InetAddress.getByName(host) }.getOrNull() as? Inet6Address ?: return false
        if (ip.isMulticastAddress || ip.isAnyLocalAddress) return false
        return true
    }

    if (host.all { it in '0'..'9' || it == '.' }) {
        val parts = host.split('.')
        if (parts.size != 4) return false
        val bytes = ByteArray(4)
        for (i in 0..3) {
            if (!signalOctet.matches(parts[i])) return false
            val v = parts[i].toIntOrNull() ?: return false
            if (v !in 0..255) return false
            bytes[i] = v.toByte()
        }
        val ip = runCatching { InetAddress.getByAddress(bytes) }.getOrNull() ?: return false
        return !ip.isMulticastAddress && !ip.isAnyLocalAddress
    }

    return host.length <= 253 && (signalHostname.matches(host) || host == "localhost")
}

fun normalizeSignalUrl(raw: String): String {
    val trimmed = raw.trim()
    require(isValidSignalUrl(trimmed)) { "Invalid signal URL" }
    return trimmed.trimEnd('/')
}

internal fun isLoopbackSignalUrl(origin: String): Boolean {
    val normalized = origin.trim().trimEnd('/')
    val rest = normalized.substringAfter("://", "")
    return rest == "127.0.0.1" || rest.startsWith("127.0.0.1:") ||
        rest == "[::1]" || rest.startsWith("[::1]:")
}

private const val BOOT_HEADER = "Pane-Relay-Boot"
internal class RelayThrottled(val retrySeconds: Long) : IOException("Signal relay HTTP 429")
data class SignalReceipt(val seq: Long, val expiresAtUtc: Instant, val boot: String? = null)
data class SignalPollResult(val plaintexts: List<ByteArray>, val nextAfter: Long)
data class SignalBoxBatch(val envelopes: List<SignalBoxEnvelope>, val nextAfter: Long, val boot: String? = null)

/**
 * Blind relay client for pane-signal. Never follows redirects, enforces 1 MiB response cap,
 * bypasses system proxies on loopback and physically bound origins, and skips malformed boxes.
 */
class SignalMailboxClient(
    origin: String,
    private val bindNetwork: ((Socket) -> Unit)? = null,
    private val resolve: ((String) -> List<InetAddress>)? = null
) : Closeable {
    val baseUrl: String = normalizeSignalUrl(origin).also { require(it.isNotEmpty()) }

    private val http: OkHttpClient = OkHttpClient.Builder().apply {
        followRedirects(false)
        followSslRedirects(false)
        retryOnConnectionFailure(false)
        connectTimeout(5, TimeUnit.SECONDS)
        writeTimeout(6, TimeUnit.SECONDS)
        readTimeout(31, TimeUnit.SECONDS)
        if (bindNetwork != null || isLoopbackSignalUrl(baseUrl)) {
            proxy(Proxy.NO_PROXY)
        }
        if (bindNetwork != null) {
            socketFactory(object : SocketFactory() {
                override fun createSocket(): Socket = object : Socket(Proxy.NO_PROXY) {
                    override fun connect(endpoint: SocketAddress, timeout: Int) {
                        bindNetwork.invoke(this)
                        super.connect(endpoint, timeout)
                    }
                }
                override fun createSocket(host: String, port: Int): Socket = throw IOException()
                override fun createSocket(host: InetAddress, port: Int): Socket = throw IOException()
                override fun createSocket(host: String, port: Int, localHost: InetAddress, localPort: Int): Socket =
                    throw IOException()
                override fun createSocket(address: InetAddress, port: Int, localAddress: InetAddress, localPort: Int): Socket =
                    throw IOException()
            })
            if (resolve != null) {
                dns { host -> resolve.invoke(host).ifEmpty { throw UnknownHostException(host) } }
            }
        }
    }.build()

    fun post(
        channelId: String,
        pairingKey: ByteArray,
        signedJson: JsonObject,
        call: MediaCall = MediaCall()
    ): SignalReceipt {
        val box = SignalBox.seal(pairingKey, channelId, Wire.canonical(signedJson))
        return postBox(channelId, box, call)
    }

    fun postBox(
        channelId: String,
        box: SignalBoxEnvelope,
        call: MediaCall = MediaCall()
    ): SignalReceipt {
        require(SignalBox.isValidChannel(channelId))
        val bodyBytes = Wire.canonical(box.toJson())
        require(bodyBytes.size <= SignalBox.MAX_BODY_BYTES)
        val request = Request.Builder()
            .url("$baseUrl/v1/signal/channels/$channelId/messages")
            .post(bodyBytes.toRequestBody("application/json".toMediaType()))
            .build()
        val (obj, boot) = executeJson(request, expectedStatus = 201, timeoutSeconds = 6L, call = call)
        return try {
            obj.exactly("seq", "expiresAtUtc")
            val seq = obj.number("seq")
            require(seq > 0)
            SignalReceipt(seq, obj.utc("expiresAtUtc"), boot)
        } catch (e: RuntimeException) {
            throw InvalidResponse("Invalid signal receipt")
        }
    }

    fun pollBoxes(
        channelId: String,
        after: Long = 0L,
        waitSeconds: Int = 0,
        call: MediaCall = MediaCall(),
        expectedBoot: String? = null
    ): SignalBoxBatch {
        require(SignalBox.isValidChannel(channelId))
        require(after >= 0L && waitSeconds in 0..25)
        val request = Request.Builder()
            .url("$baseUrl/v1/signal/channels/$channelId/messages?after=$after&wait=$waitSeconds")
            .apply { if (expectedBoot != null) header(BOOT_HEADER, expectedBoot) }
            .get()
            .build()
        val (obj, boot) = executeJson(request, expectedStatus = 200, timeoutSeconds = (waitSeconds + 6).toLong(), call = call)
        return try {
            obj.exactly("messages")
            val messagesEl = obj["messages"]
            require(messagesEl != null && messagesEl.isJsonArray)
            var cursor = after
            val out = mutableListOf<SignalBoxEnvelope>()
            for (el in messagesEl.asJsonArray) {
                val item = el as? JsonObject ?: continue
                val seq = runCatching { item.number("seq") }.getOrNull() ?: continue
                if (seq <= cursor) continue
                cursor = seq
                val envelope = runCatching {
                    item.exactly("seq", "receivedAtUtc", "expiresAtUtc", "envelope")
                    item.utc("receivedAtUtc")
                    item.utc("expiresAtUtc")
                    val envEl = item["envelope"]
                    require(envEl != null && envEl.isJsonObject)
                    SignalBoxEnvelope.parse(envEl.asJsonObject)
                }.getOrNull()
                if (envelope != null) out.add(envelope)
            }
            SignalBoxBatch(out, cursor, boot)
        } catch (e: RuntimeException) {
            throw InvalidResponse("Invalid signal batch")
        }
    }

    fun poll(
        channelId: String,
        pairingKey: ByteArray,
        after: Long = 0L,
        waitSeconds: Int = 0,
        call: MediaCall = MediaCall()
    ): SignalPollResult {
        val batch = pollBoxes(channelId, after, waitSeconds, call)
        val out = batch.envelopes.mapNotNull { envelope ->
            runCatching { SignalBox.open(pairingKey, channelId, envelope) }.getOrNull()
        }
        return SignalPollResult(out, batch.nextAfter)
    }

    private fun executeJson(
        request: Request,
        expectedStatus: Int,
        timeoutSeconds: Long,
        call: MediaCall
    ): Pair<JsonObject, String?> {
        val okCall = http.newCall(request)
        okCall.timeout().timeout(timeoutSeconds, TimeUnit.SECONDS)
        call.attach(okCall)
        okCall.execute().use { response ->
            if (response.code == 429) {
                val seconds = response.header("Retry-After")?.toLongOrNull() ?: 1L
                throw RelayThrottled(seconds.coerceIn(1L, 30L))
            }
            if (response.code != expectedStatus) {
                throw IOException("Signal relay HTTP ${response.code}")
            }
            val body = response.body
            val source = body.source()
            if (body.contentLength() > MAX_RESPONSE_BYTES || source.request(MAX_RESPONSE_BYTES + 1)) {
                throw InvalidResponse("Signal response too large")
            }
            val parsed = try {
                Wire.parse(source.readByteArray())
            } catch (_: IllegalArgumentException) {
                throw InvalidResponse("Invalid signal JSON")
            }
            if (!parsed.isJsonObject) throw InvalidResponse("Expected JSON object")
            return parsed.asJsonObject to response.header(BOOT_HEADER)?.takeIf { it.length in 1..128 && it.all { c -> c in '!'..'~' } }
        }
    }

    override fun close() {
        http.dispatcher.cancelAll()
        http.connectionPool.evictAll()
    }

    companion object {
        private const val MAX_RESPONSE_BYTES = 1L shl 20
    }
}
