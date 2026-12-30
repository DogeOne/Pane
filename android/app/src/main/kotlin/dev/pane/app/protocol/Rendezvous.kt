package dev.pane.app.protocol

import android.annotation.SuppressLint
import android.content.SharedPreferences
import com.google.gson.JsonArray
import com.google.gson.JsonObject
import dev.pane.app.lan.RemoteTarget
import dev.pane.app.lan.TransportPathMode
import dev.pane.app.security.DeviceIdentity
import java.security.SecureRandom
import java.time.Duration
import java.time.Instant
import java.util.WeakHashMap

const val RENDEZVOUS_EPOCH_SECONDS = 300L
const val RENDEZVOUS_KIND_QUERY = "endpoint_query"
const val RENDEZVOUS_KIND_ANNOUNCE = "endpoint_announce"

class RendezvousReplayException : IllegalStateException("Replayed rendezvous message")
class RendezvousReplayCapacityException : IllegalStateException("Rendezvous replay cache full")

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
    val endpoints: List<RendezvousEndpoint>? = null,
    val issuedAt: Instant = Instant.parse(issuedAtUtc),
    val expiresAt: Instant = Instant.parse(expiresAtUtc)
)

internal fun Instant.toCeilingEpochMilli(): Long {
    val base = toEpochMilli()
    return if (nano % 1_000_000 != 0) Math.addExact(base, 1L) else base
}

interface RendezvousReplayCache {
    /**
     * Atomically checks and durably records [nonce] for [hostId] until [expiresAtEpochMs] (exact ms ceiling).
     * Returns false if [nonce] was already seen and unexpired; throws if live capacity is full or write fails.
     */
    fun recordIfFresh(hostId: String, nonce: String, nowEpochMs: Long, expiresAtEpochMs: Long): Boolean
    fun forget(hostId: String)
}

/**
 * Process-serialized, durable per-host replay ledger backed by SharedPreferences.
 * Call off the main thread. Shares one lock per SharedPreferences instance so overlapping
 * cache instances never accept a duplicate nonce, retains entries to exact ms ceiling,
 * persists via synchronous commit() before acceptance, and fails closed at capacity.
 */
internal class PrefsRendezvousReplayCache(
    private val prefs: SharedPreferences, private val namespace: String = "rendezvous_nonces_"
) : RendezvousReplayCache {
    internal val lock: Any = lockFor(prefs)

    private fun key(hostId: String) = namespace + hostId

    private fun loadLocked(hostId: String): MutableMap<String, Long> {
        val map = mutableMapOf<String, Long>()
        val raw = prefs.getString(key(hostId), null).orEmpty()
        if (raw.isNotEmpty()) {
            for (line in raw.lineSequence()) {
                val sep = line.indexOf('|')
                if (sep <= 0) continue
                val nonce = line.substring(0, sep)
                val expiryMs = line.substring(sep + 1).toLongOrNull() ?: continue
                map[nonce] = expiryMs
            }
        }
        return map
    }

    @SuppressLint("ApplySharedPref", "UseKtx")
    override fun recordIfFresh(
        hostId: String,
        nonce: String,
        nowEpochMs: Long,
        expiresAtEpochMs: Long
    ): Boolean = synchronized(lock) {
        val editor = prefs.edit()
        if (!stageNonce(editor, hostId, nonce, nowEpochMs, expiresAtEpochMs)) return@synchronized false
        check(commitStrings(editor, hostId, emptyList())) { "Failed to persist rendezvous replay nonce" }
        true
    }

    // The caller holds the shared lock from the freshness check through the endpoint + ledger commit.
    internal fun stageAnnouncement(editor: SharedPreferences.Editor, msg: RendezvousMessage, now: Instant) =
        stageNonce(editor, msg.hostId, msg.nonce, now.toEpochMilli(), msg.replayExpiryMs())

    private fun stageNonce(
        editor: SharedPreferences.Editor, hostId: String, nonce: String, nowEpochMs: Long, expiresAtEpochMs: Long
    ): Boolean {
        check(Thread.holdsLock(lock))
        val map = loadLocked(hostId)
        map.entries.removeIf { it.value <= nowEpochMs }
        if (nonce in map) return false
        if (map.size >= MAX_NONCES_PER_HOST) throw RendezvousReplayCapacityException()
        map[nonce] = expiresAtEpochMs
        editor.putString(key(hostId), map.entries.joinToString("\n") { "${it.key}|${it.value}" })
        return true
    }

    // Android updates its in-memory map before reporting a disk failure. Restore the affected
    // strings together so a rejected write cannot expose a target or consume its nonce on retry.
    @SuppressLint("ApplySharedPref", "UseKtx")
    internal fun commitStrings(editor: SharedPreferences.Editor, hostId: String, keys: Collection<String>): Boolean {
        check(Thread.holdsLock(lock))
        val before = (keys + key(hostId)).associateWith { prefs.getString(it, null) }
        if (editor.commit()) return true
        if (before.any { (k, value) -> prefs.getString(k, null) != value }) {
            val restore = prefs.edit()
            before.forEach { (k, value) -> restore.putString(k, value) }
            restore.apply()
        }
        return false
    }

    override fun forget(hostId: String) = forget(hostId) {}

    @SuppressLint("ApplySharedPref", "UseKtx")
    internal fun forget(hostId: String, clear: SharedPreferences.Editor.() -> Unit) {
        synchronized(lock) {
            check(prefs.edit().remove(key(hostId)).apply(clear).commit()) { "Failed to clear rendezvous state" }
        }
    }

    companion object {
        const val MAX_NONCES_PER_HOST = 256
        private val locks = WeakHashMap<SharedPreferences, Any>()
        private fun lockFor(prefs: SharedPreferences): Any = synchronized(locks) {
            locks.getOrPut(prefs) { Any() }
        }
    }
}

private fun RendezvousMessage.replayExpiryMs() =
    expiresAt.plusSeconds(Rendezvous.SKEW_SECONDS).toCeilingEpochMilli()

object Rendezvous {
    private const val MAX_LIFETIME_SECONDS = 120L
    private const val DEFAULT_QUERY_TTL_SECONDS = 90L
    internal const val SKEW_SECONDS = 30L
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

    /**
     * Verifies structure, direction, host SPKI pin, Ed25519 signature, lifetime/skew, NAT type,
     * and endpoints. When [replayCache] is provided, atomically records the nonce with exact
     * millisecond retention until end of acceptance (expiresAt + 30s).
     */
    fun verifyAnnounce(
        wire: ByteArray,
        expectedHostId: String,
        expectedHostPin: String,
        phoneId: String,
        replayCache: RendezvousReplayCache? = null,
        now: Instant = Instant.now()
    ): RendezvousMessage {
        val msg = verifyAnnounceSignatureAndContent(wire, expectedHostId, expectedHostPin, phoneId, now)
        if (replayCache != null) {
            recordNonce(replayCache, msg, now)
        }
        return msg
    }

    internal fun verifyAnnounceSignatureAndContent(
        wire: ByteArray,
        expectedHostId: String,
        expectedHostPin: String,
        phoneId: String,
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

        return RendezvousMessage(
            kind = RENDEZVOUS_KIND_ANNOUNCE,
            hostId = hostId,
            deviceId = deviceId,
            hostIdentityKey = hostKeyStr,
            nonce = nonce,
            issuedAtUtc = issuedStr,
            expiresAtUtc = expiresStr,
            natType = natType,
            endpoints = endpoints,
            issuedAt = issued,
            expiresAt = expires
        )
    }

    internal fun recordNonce(replayCache: RendezvousReplayCache, msg: RendezvousMessage, now: Instant) {
        val fresh = replayCache.recordIfFresh(
            hostId = msg.hostId,
            nonce = msg.nonce,
            nowEpochMs = now.toEpochMilli(),
            expiresAtEpochMs = msg.replayExpiryMs()
        )
        if (!fresh) throw RendezvousReplayException()
    }
}
