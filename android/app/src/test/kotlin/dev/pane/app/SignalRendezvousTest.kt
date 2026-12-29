package dev.pane.app

import android.content.Context
import com.google.gson.JsonObject
import dev.pane.app.protocol.*
import dev.pane.app.security.DeviceIdentity
import dev.pane.app.security.crypto
import dev.pane.app.transport.SignalMailboxClient
import dev.pane.app.transport.isValidSignalUrl
import dev.pane.app.transport.normalizeSignalUrl
import mockwebserver3.Dispatcher
import mockwebserver3.MockResponse
import mockwebserver3.MockWebServer
import mockwebserver3.RecordedRequest
import org.bouncycastle.crypto.params.Ed25519PrivateKeyParameters
import org.bouncycastle.crypto.util.PrivateKeyInfoFactory
import org.bouncycastle.crypto.util.SubjectPublicKeyInfoFactory
import org.junit.Assert.*
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.RobolectricTestRunner
import org.robolectric.RuntimeEnvironment
import org.robolectric.annotation.Config
import org.robolectric.annotation.ConscryptMode
import java.io.IOException
import java.net.InetAddress
import java.security.KeyFactory
import java.security.Signature
import java.security.spec.PKCS8EncodedKeySpec
import java.time.Instant

@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35])
@ConscryptMode(ConscryptMode.Mode.OFF)
class SignalRendezvousTest {
    private val app = RuntimeEnvironment.getApplication()

    /**
     * Exact byte-for-byte mirror of Go daemon/internal/signaling/rendezvous_test.go TestBoxVector.
     */
    @Test fun crossPlatformBoxVectorMatchesDaemonByteForByte() {
        val ikm = ByteArray(32) { it.toByte() }
        val bucket = 6_000_000L
        val epochSeconds = RENDEZVOUS_EPOCH_SECONDS
        val channel = Channels.window(ikm, "pc", "phone", bucket * epochSeconds, epochSeconds)
            .single { it.bucket == bucket }
        assertEquals("G89CLcGIskGPgknrM_BxOJfVHFn4NvHE5UoHvHqHv0c", channel.channelId)

        val privParams = Ed25519PrivateKeyParameters(ikm, 0)
        val pubParams = privParams.generatePublicKey()
        val spki = SubjectPublicKeyInfoFactory.createSubjectPublicKeyInfo(pubParams).encoded
        assertEquals("MCowBQYDK2VwAyEAA6EHv_POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg", spki.base64Url())

        val pkcs8 = PrivateKeyInfoFactory.createPrivateKeyInfo(privParams).encoded
        val privKey = KeyFactory.getInstance("Ed25519", crypto).generatePrivate(PKCS8EncodedKeySpec(pkcs8))

        val content = JsonObject().apply {
            addProperty("kind", RENDEZVOUS_KIND_QUERY)
            addProperty("hostId", "pc")
            addProperty("deviceId", "phone")
            addProperty("nonce", ikm.base64Url())
            addProperty("issuedAtUtc", "2027-01-15T08:00:00Z")
            addProperty("expiresAtUtc", "2027-01-15T08:01:00Z")
        }
        val canonicalContent = Wire.canonical(content)
        val sig = Signature.getInstance("Ed25519", crypto).run {
            initSign(privKey)
            update(canonicalContent)
            sign()
        }
        DeviceIdentity.verify(spki, canonicalContent, sig)

        val signed = JsonObject().apply {
            addProperty("kind", "signed_rendezvous")
            add("content", content)
            addProperty("signature", sig.base64Url())
        }
        val plain = Wire.canonical(signed)
        val nonce = ByteArray(12) { it.toByte() }
        val box = SignalBox.sealWithNonce(ikm, channel.channelId, plain, nonce)
        val decrypted = SignalBox.open(ikm, channel.channelId, box)
        assertArrayEquals(plain, decrypted)

        val raw = Wire.canonical(box.toJson())
        assertEquals("01acd2275ade92716030c36ba5cd7b8d3bfe74464838829359cf1ec36640a567", raw.sha256().hex())
    }

    @Test fun signalBoxRejectsTamperingWrongKeyWrongChannelAndInvalidJson() {
        val key = ByteArray(32) { (it + 7).toByte() }
        val channel = Channels.window(key, "pc", "phone", 123L * 300L, 300L).single { it.bucket == 123L }.channelId
        val data = """{"message":"中文"}""".encodeToByteArray()

        val first = SignalBox.seal(key, channel, data)
        val second = SignalBox.seal(key, channel, data)
        assertNotEquals(first.nonce, second.nonce)
        assertArrayEquals(data, SignalBox.open(key, channel, first))

        val tampered = listOf(
            first.copy(version = 2),
            first.copy(nonce = first.nonce + "="),
            first.copy(nonce = second.nonce),
            first.copy(ciphertext = first.ciphertext.take(10)),
            first.copy(ciphertext = second.ciphertext)
        )
        for (bad in tampered) {
            assertThrows(IllegalArgumentException::class.java) { SignalBox.open(key, channel, bad) }
        }
        val otherChannel = Channels.window(key, "pc", "phone", 124L * 300L, 300L).single { it.bucket == 124L }.channelId
        assertThrows(IllegalArgumentException::class.java) { SignalBox.open(key, otherChannel, first) }
        assertThrows(IllegalArgumentException::class.java) { SignalBox.open(ByteArray(32), channel, first) }
        assertThrows(IllegalArgumentException::class.java) { SignalBox.seal(key.copyOf(31), channel, data) }
        assertThrows(IllegalArgumentException::class.java) { SignalBox.seal(key, channel, "not json".encodeToByteArray()) }
    }

    @Test fun rendezvousVerifyEnforcesSignaturePinLifetimeEndpointsAndPersistentReplay() {
        val host = DeviceIdentity.generate()
        val phone = DeviceIdentity.generate()
        val other = DeviceIdentity.generate()
        val now = Instant.parse("2027-01-15T08:00:00Z")
        val prefs = app.getSharedPreferences("rendezvous_replay_test", Context.MODE_PRIVATE)
        prefs.edit().clear().commit()
        val replay = PrefsRendezvousReplayCache(prefs)

        val endpoints = listOf(
            RendezvousEndpoint("[2408::1]:44771", "ipv6_direct"),
            RendezvousEndpoint("203.0.113.1:44771", "ipv4_direct"),
            RendezvousEndpoint("100.64.1.2:44771", "overlay_direct")
        )
        val valid = Rendezvous.signAnnounceForTest(
            host = host,
            hostId = "pc",
            deviceId = phone.id,
            natType = "cone",
            endpoints = endpoints,
            now = now
        )
        val raw = Wire.canonical(valid)

        // Wrong direction (query instead of announce) rejected.
        val queryRaw = Wire.canonical(Rendezvous.signQuery(phone, "pc", now))
        assertThrows(IllegalArgumentException::class.java) {
            Rendezvous.verifyAnnounce(queryRaw, "pc", host.pin, phone.id, replay, now)
        }

        // Duplicate key, unknown key, tampered signature, wrong pin rejected.
        val rawText = raw.decodeToString()
        val malformed = listOf(
            rawText.replace("natType", "natTypeX"),
            rawText.replace("\"natType\":", "\"natType\":\"cone\",\"natType\":"),
            rawText.replace(valid.string("signature"), ByteArray(64) { 1 }.base64Url())
        )
        for (bad in malformed) {
            assertThrows(IllegalArgumentException::class.java) {
                Rendezvous.verifyAnnounce(bad.encodeToByteArray(), "pc", host.pin, phone.id, replay, now)
            }
        }
        assertThrows(IllegalArgumentException::class.java) {
            Rendezvous.verifyAnnounce(raw, "pc", other.pin, phone.id, replay, now)
        }

        // Signed but semantically invalid content rejected.
        val invalidCases = listOf(
            Rendezvous.signAnnounceForTest(other, "pc", phone.id, "cone", endpoints, now),
            Rendezvous.signAnnounceForTest(host, "pc", phone.id, "cone", endpoints, now, hostIdentityKeyOverride = other.spki.base64Url()),
            Rendezvous.signAnnounceForTest(host, "pc", "wrong-phone", "cone", endpoints, now),
            Rendezvous.signAnnounceForTest(host, "pc", phone.id, "cone", endpoints, now, nonceBytes = ByteArray(31)),
            Rendezvous.signAnnounceForTest(host, "pc", phone.id, "cone", endpoints, now, issuedAt = now, expiresAt = now.plusSeconds(121)),
            Rendezvous.signAnnounceForTest(host, "pc", phone.id, "cone", endpoints, now, issuedAt = now.plusSeconds(35), expiresAt = now.plusSeconds(90)),
            Rendezvous.signAnnounceForTest(host, "pc", phone.id, "cone", endpoints, now, issuedAt = now.minusSeconds(60), expiresAt = now.minusSeconds(31)),
            Rendezvous.signAnnounceForTest(host, "pc", phone.id, "turn", endpoints, now),
            Rendezvous.signAnnounceForTest(host, "pc", phone.id, "cone", listOf(RendezvousEndpoint("turn:bad:1", "relay")), now),
            Rendezvous.signAnnounceForTest(host, "pc", phone.id, "cone", listOf(RendezvousEndpoint("127.0.0.1:44771", "ipv4_direct")), now),
            Rendezvous.signAnnounceForTest(host, "pc", phone.id, "cone", listOf(RendezvousEndpoint("192.168.1.9:44771", "ipv4_direct")), now)
        )
        for (bad in invalidCases) {
            assertThrows(IllegalArgumentException::class.java) {
                Rendezvous.verifyAnnounce(Wire.canonical(bad), "pc", host.pin, phone.id, replay, now)
            }
        }

        // Valid announce accepted once.
        val verified = Rendezvous.verifyAnnounce(raw, "pc", host.pin, phone.id, replay, now)
        assertEquals(RENDEZVOUS_KIND_ANNOUNCE, verified.kind)
        assertEquals("cone", verified.natType)
        assertEquals(endpoints, verified.endpoints)

        // Immediate replay rejected.
        assertThrows(RendezvousReplayException::class.java) {
            Rendezvous.verifyAnnounce(raw, "pc", host.pin, phone.id, replay, now)
        }

        // Replay still rejected after reload (new cache instance reading same SharedPreferences).
        val reloaded = PrefsRendezvousReplayCache(prefs)
        assertThrows(RendezvousReplayException::class.java) {
            Rendezvous.verifyAnnounce(raw, "pc", host.pin, phone.id, reloaded, now)
        }
    }

    @Test fun signalUrlValidationMatchesDaemonRules() {
        val valid = listOf(
            "",
            "https://signal.example.com",
            "https://signal.example.com/",
            "https://signal.example.com:8443",
            "https://[2408::1]:8443",
            "https://203.0.113.10:443",
            "http://127.0.0.1:8787",
            "http://127.0.0.1",
            "http://[::1]:8787"
        )
        for (u in valid) {
            assertTrue("Expected valid: $u", isValidSignalUrl(u))
        }
        assertEquals("https://signal.example.com", normalizeSignalUrl("  https://signal.example.com/  "))

        val invalid = listOf(
            "http://signal.example.com",
            "http://localhost:8787",
            "http://192.168.1.5:8787",
            "https://user:pass@signal.example.com",
            "https://signal.example.com/v1",
            "https://signal.example.com?a=1",
            "https://signal.example.com#frag",
            "https://signal.example.com:0",
            "https://signal.example.com:65536",
            "https://signal.example.com:",
            "https://0.0.0.0:443",
            "https://224.0.0.1:443",
            "ftp://signal.example.com",
            "https://bad\\host.example.com",
            "https://bad%20host.example.com",
            "https://" + "a".repeat(510) + ".com"
        )
        for (u in invalid) {
            assertFalse("Expected invalid: $u", isValidSignalUrl(u))
        }
    }

    @Test fun signalMailboxClientRejectsRedirectsAndRoundTripsEncryptedRendezvous() {
        val dest = MockWebServer()
        val origin = MockWebServer()
        dest.start(InetAddress.getByName("127.0.0.1"), 0)
        origin.start(InetAddress.getByName("127.0.0.1"), 0)
        try {
            var leaked = false
            dest.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    leaked = true
                    return MockResponse.Builder().code(200).body("""{"messages":[]}""").build()
                }
            }
            origin.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse = MockResponse.Builder()
                    .code(307)
                    .addHeader("Location", "http://127.0.0.1:${dest.port}${request.target}")
                    .build()
            }

            val key = ByteArray(32) { (it + 3).toByte() }
            val phone = DeviceIdentity.generate()
            val host = DeviceIdentity.generate()
            val channel = Channels.window(key, "pc", phone.id, 1_750_000_000L, RENDEZVOUS_EPOCH_SECONDS)[1].channelId

            SignalMailboxClient("http://127.0.0.1:${origin.port}").use { client ->
                assertThrows(IOException::class.java) { client.poll(channel, key, after = 0, waitSeconds = 0) }
                assertThrows(IOException::class.java) {
                    client.post(channel, key, Rendezvous.signQuery(phone, "pc"))
                }
            }
            assertFalse("Redirect must never be followed", leaked)

            // Full encrypted round-trip with an undecryptable noise envelope mixed in.
            val now = Instant.now()
            val announce = Rendezvous.signAnnounceForTest(
                host = host,
                hostId = "pc",
                deviceId = phone.id,
                natType = "ipv6_direct",
                endpoints = listOf(RendezvousEndpoint("[2408::99]:44771", "ipv6_direct")),
                now = now
            )
            val goodBox = SignalBox.seal(key, channel, Wire.canonical(announce))
            val junkBox = SignalBox.seal(ByteArray(32) { 9 }, channel, """{"noise":true}""".encodeToByteArray())
            var postedBoxJson: String? = null

            origin.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    assertEquals("/v1/signal/channels/$channel/messages", request.target.substringBefore('?'))
                    return when (request.method) {
                        "POST" -> {
                            postedBoxJson = request.body?.utf8()
                            MockResponse.Builder().code(201)
                                .body("""{"seq":1,"expiresAtUtc":"2027-01-15T08:05:00Z"}""").build()
                        }
                        "GET" -> {
                            val body = """{"messages":[
                                {"seq":1,"receivedAtUtc":"2027-01-15T08:00:00Z","expiresAtUtc":"2027-01-15T08:01:00Z","envelope":${Wire.canonical(junkBox.toJson()).decodeToString()}},
                                {"seq":2,"receivedAtUtc":"2027-01-15T08:00:01Z","expiresAtUtc":"2027-01-15T08:01:01Z","envelope":${Wire.canonical(goodBox.toJson()).decodeToString()}}
                            ]}"""
                            MockResponse.Builder().code(200).body(body).build()
                        }
                        else -> MockResponse.Builder().code(405).build()
                    }
                }
            }

            SignalMailboxClient("http://127.0.0.1:${origin.port}").use { client ->
                val receipt = client.post(channel, key, Rendezvous.signQuery(phone, "pc", now))
                assertEquals(1L, receipt.seq)
                val posted = Wire.parse(checkNotNull(postedBoxJson).encodeToByteArray()).asJsonObject
                val openedQuery = SignalBox.open(key, channel, SignalBoxEnvelope.parse(posted))
                val queryObj = Wire.parse(openedQuery).asJsonObject
                assertEquals("signed_rendezvous", queryObj.string("kind"))
                assertEquals(RENDEZVOUS_KIND_QUERY, queryObj.getAsJsonObject("content").string("kind"))

                val polled = client.poll(channel, key, after = 0L, waitSeconds = 0)
                assertEquals(2L, polled.nextAfter)
                assertEquals(1, polled.plaintexts.size)
                val verified = Rendezvous.verifyAnnounce(polled.plaintexts.single(), "pc", host.pin, phone.id, now = now)
                assertEquals("ipv6_direct", verified.natType)
                assertEquals("[2408::99]:44771", verified.endpoints!!.single().address)
            }
        } finally {
            origin.close()
            dest.close()
        }
    }
}
