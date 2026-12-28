package dev.pane.app

import com.google.gson.JsonObject
import dev.pane.app.lan.Endpoint
import dev.pane.app.lan.LocalNetworkPermissionController
import dev.pane.app.netguard.DirectPathGuard
import dev.pane.app.netguard.Evidence
import dev.pane.app.protocol.*
import dev.pane.app.security.DeviceIdentity
import dev.pane.app.transport.*
import mockwebserver3.MockResponse
import mockwebserver3.MockWebServer
import mockwebserver3.Dispatcher
import mockwebserver3.RecordedRequest
import org.bouncycastle.crypto.params.X25519PrivateKeyParameters
import org.bouncycastle.crypto.params.X25519PublicKeyParameters
import okhttp3.Protocol
import okhttp3.TlsVersion
import org.junit.*
import org.junit.Assert.*
import java.io.IOException
import java.net.InetAddress
import java.security.KeyFactory
import java.security.KeyStore
import java.security.SecureRandom
import java.security.cert.CertificateFactory
import java.security.cert.X509Certificate
import java.security.spec.PKCS8EncodedKeySpec
import java.util.concurrent.*
import javax.net.ssl.*

class TransportTest {
    private val host = DeviceIdentity.generate()
    private val phone = DeviceIdentity.generate()
    private val loop = InetAddress.getByName("127.0.0.1")
    private val server = MockWebServer()
    private lateinit var guard: DirectPathGuard
    private val epochs = mutableListOf<Long>()

    private fun start(h2: Boolean = true) {
        val key = KeyFactory.getInstance("Ed25519").generatePrivate(PKCS8EncodedKeySpec(host.keys.private.encoded))
        val cert = CertificateFactory.getInstance("X.509").generateCertificate(host.certificate().encoded.inputStream())
        val store = KeyStore.getInstance("PKCS12").apply {
            load(null)
            setKeyEntry("host", key, charArrayOf(), arrayOf(cert))
        }
        val keys = KeyManagerFactory.getInstance(KeyManagerFactory.getDefaultAlgorithm()).apply { init(store, charArrayOf()) }
        val trust = object : X509TrustManager {
            override fun getAcceptedIssuers(): Array<X509Certificate> = emptyArray()
            override fun checkClientTrusted(chain: Array<out X509Certificate>, type: String) {
                check(chain.single().publicKey.encoded.sha256().hex() == phone.pin)
            }
            override fun checkServerTrusted(chain: Array<out X509Certificate>, type: String) = error("Server only")
        }
        val tls = SSLContext.getInstance("TLSv1.3").apply { init(keys.keyManagers, arrayOf(trust), null) }
        server.useHttps(tls.socketFactory)
        server.requireClientAuth()
        if (!h2) server.protocols = listOf(Protocol.HTTP_1_1)
        server.start(loop, 0)
        guard = loopbackGuard(server.port)
    }

    private fun loopbackGuard(port: Int) = DirectPathGuard(
        Endpoint(loop, port), LocalNetworkPermissionController(36) { false }, testLoopback = true
    ).apply { changed { verifiedEvidence("127.0.0.1", 8) } }

    private fun client(pin: String = host.pin) = DirectClient(guard, phone, pin) { epochs.add(it) }
    private fun DirectClient.fetch() = execute("GET", "/v1/diagnostics", null)
    private fun enqueue(epoch: String, body: String = "{}") {
        server.enqueue(MockResponse.Builder().addHeader("Pane-Media-Cache-Epoch", epoch).body(body).build())
    }

    @After fun tearDown() {
        if (::guard.isInitialized) guard.close()
        server.close()
    }

    @Test fun mutualTlsAndEvidenceHeadersWithMonotonicEpoch() {
        start()
        for (epoch in listOf("1", "1", "4", "3", "bad")) enqueue(epoch)
        client().use { client ->
            assertEquals(1L, client.fetch().epoch)
            val request = server.takeRequest()
            assertEquals("HTTP/2", request.version)
            assertEquals(TlsVersion.TLS_1_3, request.handshake!!.tlsVersion)
            assertEquals(phone.pin, request.handshake!!.peerCertificates.single().publicKey.encoded.sha256().hex())
            assertEquals("interfaces,routes,no-proxy,no-redirect", request.headers["Pane-Direct-Evidence"])
            assertEquals("not_required", request.headers["Pane-LAN-Permission"])
            assertTrue(request.headers["Pane-Client-Endpoint"]!!.matches(Regex("127[.]0[.]0[.]1:[0-9]+")))
            assertEquals("127.0.0.1:" + server.port, request.headers["Pane-Server-Endpoint"])
            assertEquals(1L, client.fetch().epoch)
            assertEquals(4L, client.fetch().epoch)
            assertThrows(IOException::class.java) { client.fetch() }
            assertThrows(IOException::class.java) { client.fetch() }
            assertEquals(listOf(1L, 4L), epochs)
        }
    }

    @Test fun pairingOnlyPersistsAfterPinnedPcConfirmation() {
        start()
        val qr = invite(host)
        val ephemeral = X25519PrivateKeyParameters(SecureRandom())
        val expected = CompletableFuture<Pair<String, ByteArray>>()
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse {
                return try {
                    val message = Wire.parse(request.body!!.toByteArray()).asJsonObject
                    val value = message.getAsJsonObject("payload")
                    val response = MockResponse.Builder()
                    val reply = when (request.target) {
                        "/pair/challenge" -> {
                            check(qr == value && request.headers["Pane-Phone-Id"] == phone.id)
                            val challenge = JsonObject().apply {
                                addProperty("kind", "challenge")
                                addProperty("hostDeviceId", "pc")
                                addProperty("phoneDeviceId", phone.id)
                                addProperty("hostIdentityKey", host.spki.base64Url())
                                addProperty("phoneIdentityKey", phone.spki.base64Url())
                                addProperty("inviteDigest", Wire.canonical(value).sha256().hex())
                                addProperty("phoneNonce", request.headers["Pane-Phone-Nonce"])
                                addProperty("hostNonce", ephemeral.generatePublicKey().encoded.base64Url())
                                add("expiresAt", qr["expiresAt"])
                            }
                            response.addHeader("Pane-Host-Signature", host.sign(Pairing.proof("host", challenge)).base64Url())
                            challenge
                        }
                        "/pair/response" -> {
                            val challenge = value.getAsJsonObject("challenge")
                            DeviceIdentity.verify(phone.spki, Pairing.proof("phone", challenge),
                                value.string("phoneSignature").decodeUrl())
                            val digest = Wire.canonical(value).sha256()
                            val bytes = ByteArray(32)
                            ephemeral.generateSecret(X25519PublicKeyParameters(challenge.string("phoneNonce").decodeUrl(), 0), bytes, 0)
                            expected.complete(Pairing.sas(digest) to Pairing.derive(bytes, digest))
                            JsonObject().apply {
                                addProperty("kind", "sas_confirmation")
                                addProperty("transcriptDigest", digest.hex())
                                addProperty("sas", Pairing.sas(digest))
                                addProperty("sasMatched", true)
                                addProperty("hostConfirmed", true)
                            }
                        }
                        else -> error("Unexpected pairing path")
                    }
                    message.addProperty("messageId", "reply")
                    message.add("payload", reply)
                    response.body(Wire.canonical(message).decodeToString()).build()
                } catch (error: Exception) {
                    expected.completeExceptionally(error)
                    MockResponse.Builder().code(400).body("{}").build()
                }
            }
        }
        var displayed: String? = null
        var saved = false
        PairingClient(phone, guard, qr) { id, _, pin, _, key ->
            assertEquals("pc", id)
            assertEquals(host.pin, pin)
            assertEquals(expected.get().first, displayed)
            assertArrayEquals(expected.get().second, key)
            saved = true
        }.use { pairing ->
            pairing.pair("PC") { assertFalse(saved); displayed = it }
            assertThrows(IllegalStateException::class.java) { pairing.pair("PC") { fail() } }
        }
        assertTrue(saved)
        assertEquals(2, server.requestCount)
    }

    @Test fun wrongLeafPinAndPausedPathDeliverNoRequests() {
        start()
        enqueue("1")
        client(phone.pin).use { assertThrows(HostKeyChangedException::class.java) { it.fetch() } }
        guard.changed { Evidence(vpn = false) }
        client().use { assertThrows(IOException::class.java) { it.fetch() } }
        assertEquals(0, server.requestCount)
    }

    @Test fun http11NeverReceivesBusinessRequest() {
        start(h2 = false)
        enqueue("1")
        client().use { assertThrows(IOException::class.java) { it.fetch() } }
        assertEquals(0, server.requestCount)
    }

    @Test fun refusesTls12AtHandshake() {
        val listener = SSLServerSocketFactory.getDefault().createServerSocket(0, 1, loop) as SSLServerSocket
        listener.enabledProtocols = arrayOf("TLSv1.2")
        guard = loopbackGuard(listener.localPort)
        val executor = Executors.newSingleThreadExecutor()
        try {
            val accepted = executor.submit<Boolean> {
                (listener.accept() as SSLSocket).use {
                    try { it.startHandshake(); true } catch (_: SSLException) { false }
                }
            }
            client().use { assertThrows(IOException::class.java) { it.fetch() } }
            assertFalse(accepted.get(4, TimeUnit.SECONDS))
        } finally { listener.close(); executor.shutdownNow() }
    }

    @Test fun rejectsMalformedAndOversizedBodies() {
        start()
        enqueue("1", """{"a":1,"a":1}""")
        enqueue("1", " ".repeat(2 * 1024 * 1024 + 1))
        client().use {
            assertThrows(IOException::class.java) { it.fetch() }
            assertThrows(IOException::class.java) { it.fetch() }
        }
    }

    @Test fun errorStatusSurvivesEmptyOrNonJsonBodies() {
        start()
        client().use { client ->
            for ((status, text) in listOf(400 to "", 403 to "Forbidden\n", 413 to "", 429 to "Busy", 204 to "")) {
                server.enqueue(MockResponse.Builder().code(status).body(text).build())
                val reply = client.fetch()
                assertEquals(status, reply.status)
                assertNull(reply.body)
            }
            server.enqueue(MockResponse.Builder().code(409).body("""{"code":"idempotency_conflict"}""").build())
            val conflict = client.fetch()
            assertEquals(409, conflict.status)
            assertEquals("idempotency_conflict", conflict.body!!.asJsonObject.string("code"))
            for (bad in listOf("", "Forbidden", """{"code":1,"code":2}""")) {
                server.enqueue(MockResponse.Builder().code(200).body(bad).build())
                val error = assertThrows(IOException::class.java) { client.fetch() }
                assertEquals("Invalid response JSON", error.message)
            }
        }
    }

    @Test fun cancellationClosesActiveStreamsAndPreventsReuse() {
        start()
        val pool = Executors.newSingleThreadExecutor()
        try {
            client().use { c ->
                for (revoke in listOf(false, true)) {
                    server.enqueue(MockResponse.Builder().body("{}").bodyDelay(4, TimeUnit.SECONDS).build())
                    val blocked = pool.submit<Boolean> {
                        try { c.fetch(); false } catch (_: IOException) { true }
                    }
                    assertNotNull(server.takeRequest(3, TimeUnit.SECONDS))
                    if (revoke) c.close() else guard.pause()
                    assertTrue(blocked.get(2, TimeUnit.SECONDS))
                    assertThrows(IOException::class.java) { c.fetch() }
                    guard.changed { verifiedEvidence("127.0.0.1", 8) }
                }
                assertThrows(IOException::class.java) { c.fetch() }
            }
        } finally { pool.shutdownNow() }
    }
}
