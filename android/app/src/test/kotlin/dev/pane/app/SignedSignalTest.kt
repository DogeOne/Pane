package dev.pane.app

import com.google.gson.JsonArray
import com.google.gson.JsonObject
import dev.pane.app.data.RemoteEndpointStore
import dev.pane.app.protocol.*
import dev.pane.app.security.DeviceIdentity
import org.junit.Assert.*
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.RobolectricTestRunner
import org.robolectric.RuntimeEnvironment
import org.robolectric.annotation.Config
import java.time.Instant

internal val signalTime: Instant = Instant.parse("2027-01-15T08:02:00Z")
internal val phoneFp = "ab".repeat(32)
internal val pcFp = "cd".repeat(32)
internal const val hostCandidate = "candidate:1 1 udp 2130706431 192.168.1.8 4080 typ host"
internal const val publicCandidate = "candidate:2 1 udp 1694498815 192.0.2.4 4647 typ srflx raddr 192.168.1.8 rport 4080"

internal fun fingerprint(pin: String) = "a=fingerprint:sha-256 " + pin.uppercase().chunked(2).joinToString(":")
internal fun description(pin: String) = listOf(
    "v=0", "o=- 2 2 IN IP4 127.0.0.1", "s=-", "t=0 0", "a=group:BUNDLE 0", fingerprint(pin),
    "m=application 9 UDP/DTLS/SCTP webrtc-datachannel", "c=IN IP4 0.0.0.0", "a=mid:0", "a=sctp-port:5000"
).joinToString("\r\n", postfix = "\r\n")

internal fun signResponse(host: DeviceIdentity, c: JsonObject) = JsonObject().apply {
    addProperty("kind", "signed_signal")
    add("content", c)
    addProperty("signature", host.sign(Wire.canonical(c)).base64Url())
}

internal fun JsonObject.digest() = Wire.canonical(this).sha256().hex()
internal val JsonObject.content: JsonObject get() = getAsJsonObject("content")

internal fun response(
    host: DeviceIdentity, offer: JsonObject, answer: JsonObject? = null,
    edit: JsonObject.() -> Unit = {}
): JsonObject = signResponse(host, offer.content.deepCopy().apply {
    addProperty("kind", if (answer == null) "answer" else "candidate")
    addProperty("senderDeviceId", "pc")
    addProperty("recipientDeviceId", offer.content.string("senderDeviceId"))
    addProperty("senderRole", "responder")
    addProperty("recipientRole", "initiator")
    addProperty("nonce", ByteArray(32) { if (answer == null) 5 else 6 }.base64Url())
    addProperty("answerNonce", ByteArray(32) { 7 }.base64Url())
    addProperty("offerDigest", offer.digest())
    add("dtlsFingerprints", JsonArray().apply {
        add(JsonObject().apply {
            addProperty("algorithm", "sha-256")
            addProperty("value", pcFp)
        })
    })
    if (answer == null) addProperty("sdp", description(pcFp))
    else {
        remove("sdp")
        addProperty("answerDigest", answer.digest())
        addProperty("candidate", publicCandidate)
        addProperty("sdpMid", "0")
        addProperty("sdpMLineIndex", 0)
    }
    edit()
})

@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35])
class SignedSignalTest {
    private val prefs = RuntimeEnvironment.getApplication().getSharedPreferences("signed-signal", 0)
    private val cache = PrefsSignalReplayCache(prefs)
    private val phone = DeviceIdentity.generate()
    private val host = DeviceIdentity.generate()
    private fun transcript() = SignedSignal(phone, "pc", host.pin, host.spki, cache) { signalTime }
    private val signal = transcript()
    private val offer = signal.offer(description(phoneFp) + fingerprint(phoneFp) + "\r\n")
    private val answer = response(host, offer)

    private fun reject(block: () -> Unit) {
        assertTrue("unexpected acceptance", runCatching(block).isFailure)
    }

    @Test fun bindsBothCompleteWrappersAndEachSendersOwnSet() {
        offer.exactly("kind", "content", "signature")
        assertEquals("signed_signal", offer.string("kind"))
        assertEquals(12, offer.content.size())
        for (key in listOf("sessionId", "offerNonce", "nonce")) offer.content.string(key).decodeUrl(32)
        assertEquals(signalTime.plusSeconds(90).toString(), offer.content.string("expiresAt"))
        assertEquals(1, offer.content["dtlsFingerprints"].asJsonArray.size())
        DeviceIdentity.verify(phone.spki, Wire.canonical(offer.content), offer.string("signature").decodeUrl(64))
        val ice = SignalCandidate(hostCandidate, "0", 0)
        reject { signal.candidate(ice) }
        assertEquals(description(pcFp), signal.verifyAnswer(Wire.canonical(answer)))
        val sent = signal.candidate(ice)
        assertEquals(17, sent.content.size())
        assertEquals(offer.digest(), sent.content.string("offerDigest"))
        assertEquals(answer.digest(), sent.content.string("answerDigest"))
        assertEquals(offer.content["dtlsFingerprints"], sent.content["dtlsFingerprints"])
        DeviceIdentity.verify(phone.spki, Wire.canonical(sent.content), sent.string("signature").decodeUrl(64))
        val wire = Wire.canonical(response(host, offer, answer))
        assertEquals(SignalCandidate(publicCandidate, "0", 0), signal.verifyCandidate(wire))
        reject { signal.verifyCandidate(wire) }
    }

    @Test fun rejectsWrongPeerSignatureFieldsTimeAndTranscriptWithoutConsumingNonce() {
        reject { SignedSignal(phone, "pc", phone.pin, host.spki, cache) }
        reject { signal.verifyAnswer(Wire.canonical(response(phone, offer))) }
        reject { signal.verifyAnswer(Wire.canonical(answer.deepCopy().apply { addProperty("extra", 1) })) }
        fun bad(edit: JsonObject.() -> Unit) = reject {
            signal.verifyAnswer(Wire.canonical(response(host, offer, edit = edit)))
        }
        for (key in listOf("sessionId", "senderDeviceId", "recipientDeviceId", "senderRole", "recipientRole",
                "offerNonce", "offerDigest", "nonce")) bad { addProperty(key, "wrong") }
        bad { addProperty("offerDigest", offer.content.digest()) }
        bad { addProperty("answerNonce", string("nonce")) }
        bad { addProperty("extra", 1) }
        bad { addProperty("issuedAt", signalTime.plusSeconds(31).toString()) }
        bad { addProperty("expiresAt", signalTime.plusSeconds(121).toString()) }
        bad { addProperty("expiresAt", string("issuedAt")) }
        bad {
            addProperty("issuedAt", signalTime.minusSeconds(100).toString())
            addProperty("expiresAt", signalTime.minusSeconds(30).toString())
        }
        val valid = response(host, offer) {
            addProperty("issuedAt", signalTime.minusSeconds(100).toString())
            addProperty("expiresAt", signalTime.minusSeconds(30).plusNanos(1).toString())
        }
        signal.verifyAnswer(Wire.canonical(valid))
        assertFalse(PrefsSignalReplayCache(prefs).recordIfFresh("pc", valid.content.string("nonce"),
            signalTime.toEpochMilli(), signalTime.plusSeconds(1).toEpochMilli()))
    }

    @Test fun rejectsFingerprintAndRelaySmugglingInBothDescriptionsAndCandidates() {
        val relay = hostCandidate.replace("typ host", "typ relay")
        for (sdp in listOf(description(pcFp) + "a=$relay\r\n", description(pcFp).replace("sha-256", "sha-1"),
                description(pcFp).replace(fingerprint(pcFp), "a=ice-lite"))) {
            reject { transcript().offer(sdp) }
            reject { signal.verifyAnswer(Wire.canonical(response(host, offer) { addProperty("sdp", sdp) })) }
        }
        for (sdp in listOf(description(phoneFp), description(pcFp) + fingerprint(phoneFp) + "\r\n")) {
            reject { signal.verifyAnswer(Wire.canonical(response(host, offer) { addProperty("sdp", sdp) })) }
        }
        signal.verifyAnswer(Wire.canonical(answer))
        for (candidate in listOf(relay, "$hostCandidate typ relay", "$hostCandidate\r\na=$relay",
                hostCandidate.replace("typ host", "typ unknown"))) {
            reject { signal.candidate(SignalCandidate(candidate, "0", 0)) }
            reject { signal.verifyCandidate(Wire.canonical(response(host, offer, answer) {
                addProperty("candidate", candidate)
            })) }
        }
        for (key in listOf("answerNonce", "offerDigest", "answerDigest", "sdpMid", "sdpMLineIndex")) {
            reject { signal.verifyCandidate(Wire.canonical(response(host, offer, answer) { addProperty(key, "bad") })) }
        }
        reject { signal.verifyCandidate(Wire.canonical(response(host, offer, answer) {
            add("dtlsFingerprints", offer.content["dtlsFingerprints"])
        })) }
        signal.verifyCandidate(Wire.canonical(response(host, offer, answer)))
    }

    @Test fun replayAndPinnedKeysSurviveReopeningAndAreForgottenTogether() {
        val store = RemoteEndpointStore(prefs)
        store.rememberSpki("pc", host.pin, host.spki)
        reject { store.rememberSpki("pc", host.pin, phone.spki) }
        assertNull(store.hostSpki("pc", phone.pin))
        val nonce = answer.content.string("nonce")
        signal.verifyAnswer(Wire.canonical(answer))
        val at = signalTime.plusSeconds(119).toEpochMilli()
        val reopened = RemoteEndpointStore(prefs)
        assertArrayEquals(host.spki, reopened.hostSpki("pc", host.pin))
        assertFalse(reopened.signalReplay.recordIfFresh("pc", nonce, at, at + 1000))
        assertTrue(reopened.replayCache.recordIfFresh("pc", nonce, at, at + 1000))
        reopened.forget("pc")
        assertNull(store.hostSpki("pc", host.pin))
        assertTrue(cache.recordIfFresh("pc", nonce, at, at + 1000))
    }
}
