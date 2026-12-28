package dev.pane.app

import com.google.gson.JsonObject
import dev.pane.app.lan.Endpoint
import dev.pane.app.lan.LocalNetworkPermissionController
import dev.pane.app.netguard.DirectPathGuard
import dev.pane.app.protocol.*
import dev.pane.app.security.DeviceIdentity
import mockwebserver3.Dispatcher
import mockwebserver3.MockResponse
import mockwebserver3.MockResponseBody
import okio.BufferedSink
import mockwebserver3.MockWebServer
import mockwebserver3.RecordedRequest
import org.bouncycastle.crypto.params.X25519PrivateKeyParameters
import org.bouncycastle.crypto.params.X25519PublicKeyParameters
import java.net.InetAddress
import java.security.KeyFactory
import java.security.KeyStore
import java.security.SecureRandom
import java.security.cert.CertificateFactory
import java.security.cert.X509Certificate
import java.security.spec.PKCS8EncodedKeySpec
import java.util.concurrent.CompletableFuture
import javax.net.ssl.*

internal fun serverTls(host: DeviceIdentity, phone: DeviceIdentity): SSLSocketFactory {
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
    return tls.socketFactory
}

internal fun loopbackGuard(port: Int) = DirectPathGuard(
    Endpoint(InetAddress.getByName("127.0.0.1"), port), LocalNetworkPermissionController(36) { false }, testLoopback = true
).apply { changed { verifiedEvidence("127.0.0.1", 8) } }

internal fun MockWebServer.confirmPairing(host: DeviceIdentity, phone: DeviceIdentity, qr: JsonObject):
    CompletableFuture<Pair<String, ByteArray>> {
    val ephemeral = X25519PrivateKeyParameters(SecureRandom())
    val expected = CompletableFuture<Pair<String, ByteArray>>()
    dispatcher = object : Dispatcher() {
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
    return expected
}

internal fun MockWebServer.serveMovie(version: FileVersion = fileVersion(), stat: Boolean = true, name: String = "film.mp4") {
    val file = """{"kind":"entry","fileId":"grant","expiresAt":"2030-01-01T00:00:00Z","fileVersion":${version.canonical},"name":"$name","isDirectory":false}"""
    dispatcher = object : Dispatcher() {
        override fun dispatch(request: RecordedRequest): MockResponse {
            val result = MockResponse.Builder().addHeader("Pane-Media-Cache-Epoch", "1")
            return when (request.target.substringBefore('?')) {
                "/v1/diagnostics" -> result.body("""{"activeShares":1,"mdns":true}""").build()
                "/v1/events/catch-up" -> result.code(204).addHeader("Pane-Latest-Seq", "0")
                    .addHeader("Pane-History-Incomplete", "false").build()
                "/v1/agents/stream" -> result.code(404).build()
                "/v1/playback/progress" -> result.code(if (request.method == "PUT") 204 else 404).build()
                "/v1/shares" -> result.body("""[{"kind":"permissions","shareId":"videos","overlapPolicy":"strictest_wins","browse":true,"search":false,"stat":$stat,"preview":true,"download":false,"upload":false,"organize":false,"recycle":false}]""").build()
                "/v1/media/probe" -> result.body("""{"durationMs":1234,"bitrate":321,"container":"mov","tracks":[{"index":0,"codec_type":"video","codec_name":"h264"}]}""").build()
                else -> {
                    val envelope = Wire.parse(request.body!!.toByteArray()).asJsonObject
                    val fields = envelope.getAsJsonObject("payload")
                    val response = when {
                        fields.getAsJsonObject("target").string("shareId") == "blocked" -> {
                            result.code(403)
                            """{"kind":"file_error","code":"access_denied"}"""
                        }
                        fields.has("cursor") -> """{"kind":"page","entries":[]}"""
                        fields.string("kind") == "browse" -> """{"kind":"page","entries":[$file],"nextCursor":"256"}"""
                        else -> file
                    }
                    envelope.add("payload", Wire.parse(response.toByteArray()))
                    result.body(envelope.toString()).build()
                }
            }
        }
    }
}

// A real streaming body, so a test can hold the next frame until the first was rendered.
internal fun agentStream(vararg frames: String, afterFirst: () -> Unit = {}): MockResponse {
    val body = object : MockResponseBody {
        override val contentLength = frames.sumOf { it.encodeToByteArray().size.toLong() }
        override fun writeTo(sink: BufferedSink) {
            frames.forEachIndexed { i, frame ->
                sink.writeUtf8(frame)
                sink.flush()
                if (i == 0) afterFirst()
            }
        }
    }
    return MockResponse.Builder().addHeader("Content-Type", "text/event-stream; charset=utf-8").body(body).build()
}
