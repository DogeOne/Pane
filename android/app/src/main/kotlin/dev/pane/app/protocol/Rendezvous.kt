package dev.pane.app.protocol

import android.content.SharedPreferences
import androidx.core.content.edit
import com.google.gson.JsonArray
import com.google.gson.JsonObject
import dev.pane.app.lan.RemoteTarget
import dev.pane.app.lan.TransportPathMode
import dev.pane.app.security.DeviceIdentity
import java.security.SecureRandom
import java.time.Duration
import java.time.Instant

const val RENDEZVOUS_EPOCH_SECONDS = 300L
const val RENDEZVOUS_KIND_QUERY = "endpoint_query"
const val RENDEZVOUS_KIND_ANNOUNCE = "endpoint_announce"

class RendezvousReplayException : IllegalStateException("Replayed rendezvous message")

data class RendezvousEndpoint(val address: String, val mode: String)

data class RendezvousMessage(
    val kind: String,
    val hostId: String,
    val deviceId: String,
    val hostIdentityKey: String = "",
    val nonce: String,
    val issuedAtUtc: String,
    val expiresAtUtc: String,
    val natType: String = "",
    val endpoints: List<RendezvousEndpoint>? = null
)

interface RendezvousReplayCache {
    /** Atomically records [nonce] for [hostId] until [expiresAtEpochSec]. Returns false if already seen. */
    fun recordIfFresh(hostId: String, nonce: String, nowEpochSec: Long, expiresAtEpochSec: Long): Boolean
    fun forget(hostId: String)
}

/** Persists per-host recent nonces with expiry pruning in SharedPreferences so replays fail across restarts. */
internal class PrefsRendezvousReplayCache(private val prefs: SharedPreferences) : RendezvousReplayCache {
    private val cache = mutableMapOf<String, MutableMap<String, Long>>()

    private fun key(hostId: String) = "rendezvous_nonces_$hostId"

    private fun loadLocked(hostId: String): MutableMap<String, Long> = cache.getOrPut(hostId) {
        val map = mutableMapOf<String, Long>()
        val raw = prefs.getString(key(hostId), null).orEmpty()
        if (raw.isNotEmpty()) {
            for (line in raw.lineSequence()) {
                val sep = line.indexOf('|')
                if (sep <= 0) continue
                val nonce = line.substring(0, sep)
                val expiry = line.substring(sep + 1).toLongOrNull() ?: continue
                map[nonce] = expiry
            }
        }
        map
    }

    @Synchronized override fun recordIfFresh(
        hostId: String,
        nonce: String,
        nowEpochSec: Long,
        expiresAtEpochSec: Long
    ): Boolean {
        val map = loadLocked(hostId)
        val beforeSize = map.size
        map.entries.removeIf { it.value <= nowEpochSec }
        if (nonce in map) {
            if (map.size != beforeSize) persistLocked(hostId, map)
            return false
        }
        map[nonce] = expiresAtEpochSec
        if (map.size > MAX_NONCES_PER_HOST) {
            val overflow = map.entries.sortedBy { it.value }.take(map.size - MAX_NONCES_PER_HOST)
            overflow.forEach { map.remove(it.key) }
        }
        persistLocked(hostId, map)
        return true
    }

    @Synchronized override fun forget(hostId: String) {
        cache.remove(hostId)
        prefs.edit { remove(key(hostId)) }
    }

    private fun persistLocked(hostId: String, map: Map<String, Long>) {
        prefs.edit {
            if (map.isEmpty()) remove(key(hostId))
            else putString(key(hostId), map.entries.joinToString("\n") { "${it.key}|${it.value}" })
        }
    }

    companion object {
        private const val MAX_NONCES_PER_HOST = 256
    }
}

object Rendezvous {
    private const val MAX_LIFETIME_SECONDS = 120L
    private const val DEFAULT_QUERY_TTL_SECONDS = 90L
    private const val SKEW_SECONDS = 30L
    private val validNatTypes = setOf("unknown", "cone", "symmetric", "ipv6_direct")
    private val validEndpointModes = setOf("ipv4_direct", "ipv6_direct", "overlay_direct")
    private val random = SecureRandom()

    fun isValidNatType(value: String): Boolean = value in validNatTypes

    fun signQuery(
        phone: DeviceIdentity,
        hostId: String,
        now: Instant = Instant.now(),
        nonceBytes: ByteArray? = null,
        issuedAt: Instant = now,
        expiresAt: Instant = issuedAt.plusSeconds(DEFAULT_QUERY_TTL_SECONDS)
    ): JsonObject {
        require(hostId.matches(deviceIdFormat) && phone.id.matches(deviceIdFormat) && hostId != phone.id)
        require(expiresAt.isAfter(issuedAt) && Duration.between(issuedAt, expiresAt) <= Duration.ofSeconds(MAX_LIFETIME_SECONDS))
        val nonce = nonceBytes?.also { require(it.size == 32) } ?: ByteArray(32).also { random.nextBytes(it) }
        val content = JsonObject().apply {
            addProperty("kind", RENDEZVOUS_KIND_QUERY)
            addProperty("hostId", hostId)
            addProperty("deviceId", phone.id)
            addProperty("nonce", nonce.base64Url())
            addProperty("issuedAtUtc", issuedAt.toString())
            addProperty("expiresAtUtc", expiresAt.toString())
        }
        val sig = phone.sign(Wire.canonical(content)).base64Url()
        return JsonObject().apply {
            addProperty("kind", "signed_rendezvous")
            add("content", content)
            addProperty("signature", sig)
        }
    }

    internal fun signAnnounceForTest(
        host: DeviceIdentity,
        hostId: String,
        deviceId: String,
        natType: String,
        endpoints: List<RendezvousEndpoint>,
        now: Instant = Instant.now(),
        nonceBytes: ByteArray? = null,
        issuedAt: Instant = now,
        expiresAt: Instant = issuedAt.plusSeconds(DEFAULT_QUERY_TTL_SECONDS),
        hostIdentityKeyOverride: String? = null
    ): JsonObject {
        val nonce = nonceBytes ?: ByteArray(32).also { random.nextBytes(it) }
        val eps = JsonArray().apply {
            endpoints.forEach { ep ->
                add(JsonObject().apply {
                    addProperty("address", ep.address)
                    addProperty("mode", ep.mode)
                })
            }
        }
        val content = JsonObject().apply {
            addProperty("kind", RENDEZVOUS_KIND_ANNOUNCE)
            addProperty("hostId", hostId)
            addProperty("deviceId", deviceId)
            addProperty("hostIdentityKey", hostIdentityKeyOverride ?: host.spki.base64Url())
            addProperty("nonce", nonce.base64Url())
            addProperty("issuedAtUtc", issuedAt.toString())
            addProperty("expiresAtUtc", expiresAt.toString())
            addProperty("natType", natType)
            add("endpoints", eps)
        }
        val sig = host.sign(Wire.canonical(content)).base64Url()
        return JsonObject().apply {
            addProperty("kind", "signed_rendezvous")
            add("content", content)
            addProperty("signature", sig)
        }
    }

    fun verifyAnnounce(
        wire: ByteArray,
        expectedHostId: String,
        expectedHostPin: String,
        phoneId: String,
        replayCache: RendezvousReplayCache? = null,
        now: Instant = Instant.now()
    ): RendezvousMessage {
        require(expectedHostId.matches(deviceIdFormat) && phoneId.matches(deviceIdFormat) && expectedHostId != phoneId)
        require(expectedHostPin.matches(pinFormat))
        val parsed = Wire.parse(wire)
        require(parsed.isJsonObject)
        val obj = parsed.asJsonObject
        obj.exactly("kind", "content", "signature")
        require(obj.string("kind") == "signed_rendezvous")
        val contentElement = obj["content"]
        require(contentElement != null && contentElement.isJsonObject)
        val content = contentElement.asJsonObject
        content.exactly(
            "kind", "hostId", "deviceId", "hostIdentityKey",
            "nonce", "issuedAtUtc", "expiresAtUtc", "natType", "endpoints"
        )
        require(content.string("kind") == RENDEZVOUS_KIND_ANNOUNCE)
        val hostId = content.string("hostId")
        val deviceId = content.string("deviceId")
        require(hostId.matches(deviceIdFormat) && deviceId.matches(deviceIdFormat) && hostId != deviceId)
        require(hostId == expectedHostId && deviceId == phoneId)

        val hostKeyStr = content.string("hostIdentityKey")
        val spki = hostKeyStr.decodeUrl()
        require(spki.sha256().hex() == expectedHostPin)

        val sig = obj.string("signature").decodeUrl(64)
        DeviceIdentity.verify(spki, Wire.canonical(content), sig)

        val issuedStr = content.string("issuedAtUtc").also { require(it.endsWith('Z')) }
        val expiresStr = content.string("expiresAtUtc").also { require(it.endsWith('Z')) }
        val issued = Instant.parse(issuedStr)
        val expires = Instant.parse(expiresStr)
        require(expires.isAfter(issued))
        require(Duration.between(issued, expires) <= Duration.ofSeconds(MAX_LIFETIME_SECONDS))
        require(!issued.isAfter(now.plusSeconds(SKEW_SECONDS)))
        require(expires.plusSeconds(SKEW_SECONDS).isAfter(now))

        val nonce = content.string("nonce")
        nonce.decodeUrl(32)

        val natType = content.string("natType")
        require(natType in validNatTypes)

        val endpointsEl = content["endpoints"]
        require(endpointsEl != null && endpointsEl.isJsonArray)
        val endpoints = endpointsEl.asJsonArray.map { el ->
            require(el.isJsonObject)
            val ep = el.asJsonObject
            ep.exactly("address", "mode")
            val address = ep.string("address")
            val mode = ep.string("mode")
            require(mode in validEndpointModes)
            val parsedMode = requireNotNull(TransportPathMode.fromWire(mode))
            val target = RemoteTarget.parse(address, parsedMode)
            require(target.mode != TransportPathMode.LAN)
            RendezvousEndpoint(address, mode)
        }

        if (replayCache != null) {
            val fresh = replayCache.recordIfFresh(
                hostId = expectedHostId,
                nonce = nonce,
                nowEpochSec = now.epochSecond,
                expiresAtEpochSec = expires.plusSeconds(SKEW_SECONDS).epochSecond
            )
            if (!fresh) throw RendezvousReplayException()
        }

        return RendezvousMessage(
            kind = RENDEZVOUS_KIND_ANNOUNCE,
            hostId = hostId,
            deviceId = deviceId,
            hostIdentityKey = hostKeyStr,
            nonce = nonce,
            issuedAtUtc = issuedStr,
            expiresAtUtc = expiresStr,
            natType = natType,
            endpoints = endpoints
        )
    }
}
