package dev.pane.app.protocol

import android.content.SharedPreferences
import com.google.gson.JsonArray
import com.google.gson.JsonObject
import com.google.gson.JsonPrimitive
import dev.pane.app.security.DeviceIdentity
import java.security.SecureRandom
import java.time.Instant
import java.time.OffsetDateTime

// The two protocols share durability and locking, never their nonce namespaces.
internal class PrefsSignalReplayCache(prefs: SharedPreferences) :
    RendezvousReplayCache by PrefsRendezvousReplayCache(prefs, PREFIX) {
    companion object { const val PREFIX = "signed_signal_nonces_" }
}

internal val directCandidateTypes = setOf("host", "srflx", "prflx")
private val fields = Regex("\\s+")

internal data class SignalCandidate(val candidate: String, val mid: String, val index: Int) {
    fun isDirect(): Boolean {
        if (mid.isBlank() || index < 0 || candidate != candidate.trim() ||
            !candidate.startsWith("candidate:") || candidate.any { it in "\r\n\u0000" }) return false
        val parts = candidate.lowercase().split(fields)
        return parts.size >= 8 && parts[0].length > "candidate:".length &&
            parts[6] == "typ" && parts[7] in directCandidateTypes && "typ" !in parts.drop(8)
    }
}

private val colonHex = Regex("[a-fA-F0-9]{2}(:[a-fA-F0-9]{2}){31}")
internal fun normalizeFingerprint(value: String): String {
    require(colonHex.matches(value))
    return value.replace(":", "").lowercase()
}

/** Pane negotiates one application m-line. Media fingerprints override session defaults. */
internal data class SignalSdp(val pins: Set<String>, val effective: Set<String>, val mid: String) {
    companion object {
        fun parse(sdp: String): SignalSdp {
            val session = linkedSetOf<String>()
            val media = linkedSetOf<String>()
            var application = false
            var mid: String? = null
            for (line in sdp.replace("\r\n", "\n").removeSuffix("\n").split('\n')) {
                require(line.length >= 3 && line[1] == '=' && line.none { it in "\r\u0000\u000b\u000c" })
                if (line.startsWith("m=")) {
                    require(!application && line.startsWith("m=application ") && !line.startsWith("m=application 0 "))
                    application = true
                }
                when (line.substringBefore(':').lowercase()) {
                    "a=mid" -> {
                        require(application && mid == null && line.startsWith("a=mid:"))
                        mid = line.substringAfter(':').also { require(it.isNotBlank()) }
                    }
                    "a=fingerprint" -> {
                        require(line.startsWith("a=fingerprint:"))
                        val value = line.substringAfter(':')
                        require(value.substringBefore(' ').equals("sha-256", true))
                        (if (application) media else session).add(normalizeFingerprint(value.substringAfter(' ')))
                    }
                    "a=candidate" -> require(application && line.startsWith("a=candidate:") &&
                        SignalCandidate(line.drop(2), "0", 0).isDirect())
                }
            }
            require(application && (media.isNotEmpty() || session.isNotEmpty()))
            return SignalSdp(session + media, media.ifEmpty { session }, requireNotNull(mid))
        }
    }
}

/** One initiator transcript. No unverified wire values select the host, key or channel. */
internal class SignedSignal(
    private val phone: DeviceIdentity, private val host: String, hostPin: String, hostSpki: ByteArray,
    private val replay: RendezvousReplayCache, private val now: () -> Instant = Instant::now
) {
    private val key = hostSpki.copyOf()
    init {
        require(host.matches(deviceIdFormat) && host != phone.id && key.size == 44 && key.sha256().hex() == hostPin)
    }

    private val sessionId = nonce()
    private val offerNonce = nonce()
    private lateinit var local: SignalSdp
    private lateinit var offerDigest: String
    private lateinit var answerNonce: String
    private lateinit var answerDigest: String
    private lateinit var remote: SignalSdp
    val remoteFingerprints get() = remote.effective

    private fun content(kind: String, sdp: SignalSdp): JsonObject = JsonObject().apply {
        val issued = now()
        addProperty("kind", kind)
        addProperty("sessionId", sessionId)
        addProperty("senderDeviceId", phone.id)
        addProperty("recipientDeviceId", host)
        addProperty("senderRole", "initiator")
        addProperty("recipientRole", "responder")
        addProperty("nonce", nonce())
        addProperty("offerNonce", offerNonce)
        addProperty("issuedAt", issued.toString())
        addProperty("expiresAt", issued.plusSeconds(90).toString())
        add("dtlsFingerprints", JsonArray().apply {
            sdp.pins.forEach { pin ->
                add(JsonObject().apply {
                    addProperty("algorithm", "sha-256")
                    addProperty("value", pin)
                })
            }
        })
    }

    private fun sign(content: JsonObject) = JsonObject().apply {
        addProperty("kind", "signed_signal")
        add("content", content)
        addProperty("signature", phone.sign(Wire.canonical(content)).base64Url())
    }

    fun offer(sdp: String): JsonObject {
        check(!::offerDigest.isInitialized)
        local = SignalSdp.parse(sdp)
        return sign(content("offer", local).apply { addProperty("sdp", sdp) })
            .also { offerDigest = Wire.canonical(it).sha256().hex() }
    }

    fun candidate(ice: SignalCandidate): JsonObject {
        check(::answerDigest.isInitialized)
        require(ice.isDirect() && ice.mid == local.mid && ice.index == 0)
        return sign(content("candidate", local).apply {
            addProperty("offerDigest", offerDigest)
            addProperty("answerNonce", answerNonce)
            addProperty("answerDigest", answerDigest)
            addProperty("candidate", ice.candidate)
            addProperty("sdpMid", ice.mid)
            addProperty("sdpMLineIndex", ice.index)
        })
    }

    private fun <T> verified(wire: ByteArray, kind: String, parse: (JsonObject, Set<String>) -> T): T {
        val wrapper = Wire.parse(wire).asJsonObject
        wrapper.exactly("kind", "content", "signature")
        require(wrapper.string("kind") == "signed_signal")
        val c = wrapper["content"].asJsonObject
        require(c.keySet() == if (kind == "answer") answerFields else candidateFields)
        require(c.string("kind") == kind && c.string("sessionId") == sessionId &&
            c.string("senderDeviceId") == host && c.string("recipientDeviceId") == phone.id &&
            c.string("senderRole") == "responder" && c.string("recipientRole") == "initiator" &&
            c.string("offerNonce") == offerNonce && c.string("offerDigest") == offerDigest)
        val nonce = c.string("nonce")
        val answer = c.string("answerNonce")
        nonce.decodeUrl(32)
        answer.decodeUrl(32)
        require(nonce != answer && nonce != offerNonce && answer != offerNonce)
        DeviceIdentity.verify(key, Wire.canonical(c), wrapper.string("signature").decodeUrl(64))
        val issued = time(c.string("issuedAt"))
        val expires = time(c.string("expiresAt"))
        val at = now()
        require(expires > issued && expires <= issued.plusSeconds(120) &&
            issued <= at.plusSeconds(30) && expires.plusSeconds(30) > at)
        val pins = mutableSetOf<String>()
        for (element in c["dtlsFingerprints"].asJsonArray) {
            val fp = element.asJsonObject
            fp.exactly("algorithm", "value")
            val value = fp.string("value")
            require(fp.string("algorithm") == "sha-256" && value.matches(pinFormat) && pins.add(value))
        }
        val result = parse(c, pins)
        require(replay.recordIfFresh(host, nonce, at.toEpochMilli(), expires.plusSeconds(30).toCeilingEpochMilli()))
        return result
    }

    fun verifyAnswer(wire: ByteArray): String {
        check(!::answerDigest.isInitialized)
        val (sdp, description, nonce) = verified(wire, "answer") { c, pins ->
            val sdp = c.string("sdp")
            val parsed = SignalSdp.parse(sdp)
            require(parsed.mid == local.mid && parsed.pins == pins)
            Triple(sdp, parsed, c.string("answerNonce"))
        }
        remote = description
        answerNonce = nonce
        answerDigest = Wire.canonical(wire).sha256().hex()
        return sdp
    }

    fun verifyCandidate(wire: ByteArray) = verified(wire, "candidate") { c, pins ->
        require(c.string("answerNonce") == answerNonce && c.string("answerDigest") == answerDigest &&
            pins == remote.pins && c.string("sdpMid") == remote.mid)
        val index = c["sdpMLineIndex"]
        require(index is JsonPrimitive && index.isNumber && index.asString == "0")
        SignalCandidate(c.string("candidate"), remote.mid, 0).also { require(it.isDirect()) }
    }

    companion object {
        private val random = SecureRandom()
        private fun nonce() = ByteArray(32).also(random::nextBytes).base64Url()
        private val utc = Regex("""\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d{1,9})?Z""")
        private fun time(value: String) = OffsetDateTime.parse(value.also { require(it.matches(utc)) }).toInstant()
        private val common = setOf("kind", "sessionId", "senderDeviceId", "recipientDeviceId", "senderRole",
            "recipientRole", "nonce", "offerNonce", "issuedAt", "expiresAt", "dtlsFingerprints", "offerDigest", "answerNonce")
        private val answerFields = common + "sdp"
        private val candidateFields = common + setOf("answerDigest", "candidate", "sdpMid", "sdpMLineIndex")
    }
}
