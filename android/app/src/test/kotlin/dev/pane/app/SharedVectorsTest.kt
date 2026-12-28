package dev.pane.app

import androidx.room.Room
import com.google.gson.JsonObject
import dev.pane.app.api.MediaVersionMismatchException
import dev.pane.app.api.PaneLanApi
import dev.pane.app.data.PaneDatabase
import dev.pane.app.data.PaneRepository
import dev.pane.app.protocol.*
import dev.pane.app.security.DeviceIdentity
import dev.pane.app.transport.BusinessClient
import dev.pane.app.transport.DirectClient
import mockwebserver3.MockResponse
import mockwebserver3.MockWebServer
import org.bouncycastle.crypto.params.Ed25519PrivateKeyParameters
import org.bouncycastle.crypto.params.X25519PrivateKeyParameters
import org.bouncycastle.crypto.signers.Ed25519Signer
import org.bouncycastle.crypto.util.SubjectPublicKeyInfoFactory
import org.junit.Assert.*
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.RobolectricTestRunner
import org.robolectric.RuntimeEnvironment
import org.robolectric.annotation.Config
import org.robolectric.annotation.ConscryptMode
import java.io.File
import java.net.InetAddress
import java.time.Instant
import java.util.concurrent.TimeUnit

private fun vectors() = Wire.parse(File("../../shared/vectors/v1-interop.json").readBytes()).asJsonObject

class SharedVectorsTest {
    @Test fun canonicalUtf8AndDigest() {
        val cases = vectors().getAsJsonArray("canonical")
        assertEquals(2, cases.size())
        for (item in cases) with(item.asJsonObject) {
            val bytes = Wire.canonical(string("input").encodeToByteArray())
            assertEquals(string("utf8Hex"), bytes.hex())
            assertEquals(string("sha256"), bytes.sha256().hex())
        }
    }

    @Test fun independentChannelWindows() {
        val pairs = vectors().getAsJsonArray("channels")
        assertEquals(2, pairs.size())
        for (pair in pairs) with(pair.asJsonObject) {
            val bucket = get("bucket").asLong
            val seconds = get("epochSeconds").asLong
            val window = Channels.window(string("keyHex").hexToByteArray(), string("host"), string("phone"),
                bucket * seconds + seconds - 1, seconds)
            assertEquals(listOf(bucket - 1, bucket, bucket + 1), window.map { it.bucket })
            assertEquals(getAsJsonArray("window").map { it.asString }, window.map { it.channelId })
            assertFalse(window.any { it.grantsAuthorization })
        }
    }

    @Test fun signedResponseAndPairingKey() {
        val v = vectors().getAsJsonObject("pairing")
        val invite = v.getAsJsonObject("invite")
        val response = v.getAsJsonObject("response")
        val challenge = response.getAsJsonObject("challenge")
        PairingExchange.validateInvite(invite, Instant.parse("2030-01-01T00:00:00Z"))
        assertEquals("response", response.string("kind"))
        assertEquals("challenge", challenge.string("kind"))
        assertEquals(invite.string("expiresAt"), challenge.string("expiresAt"))
        assertEquals(Wire.canonical(invite).sha256().hex(), challenge.string("inviteDigest"))

        fun verify(role: String): X25519PrivateKeyParameters {
            val keys = v.getAsJsonObject(role)
            val signing = Ed25519PrivateKeyParameters(keys.string("ed25519Seed").decodeUrl(32), 0)
            val spki = SubjectPublicKeyInfoFactory.createSubjectPublicKeyInfo(signing.generatePublicKey()).encoded
            assertEquals(challenge.string(role + "IdentityKey"), spki.base64Url())
            if (role == "host") assertEquals(invite.string("hostKeyFingerprint"), spki.sha256().hex())
            val proof = Pairing.proof(role, challenge)
            val signature = Ed25519Signer().run {
                init(true, signing)
                update(proof, 0, proof.size)
                generateSignature()
            }
            assertEquals(response.string(role + "Signature"), signature.base64Url())
            DeviceIdentity.verify(spki, proof, signature)
            val x = X25519PrivateKeyParameters(keys.string("x25519Private").decodeUrl(32), 0)
            assertEquals(challenge.string(role + "Nonce"), x.generatePublicKey().encoded.base64Url())
            return x
        }
        val host = verify("host")
        val phone = verify("phone")
        val digest = Wire.canonical(response).sha256()
        assertEquals(v.string("responseSha256"), digest.hex())
        assertEquals(v.string("sas"), Pairing.sas(digest))
        for ((own, peer) in listOf(host to phone, phone to host)) {
            val shared = ByteArray(32)
            own.generateSecret(peer.generatePublicKey(), shared, 0)
            assertEquals(v.string("secretHex"), Pairing.derive(shared, digest).hex())
        }
    }

    @Test fun idempotencyDigests() {
        val ops = mutableMapOf("rename" to "rename", "upload_commit" to "upload_commit", "recoverable_delete" to "recycle")
        for (item in vectors().getAsJsonArray("idempotency")) with(item.asJsonObject) {
            val body = getAsJsonObject("body")
            body.exactly("opType", "target", "arguments")
            assertEquals(ops.remove(string("name")), body.string("opType"))
            assertEquals(string("sha256"), Wire.canonical(body).sha256().hex())
        }
        assertTrue(ops.isEmpty())
    }

    @Test fun originalAndTailOverPinnedHttp2() {
        val v = vectors().getAsJsonObject("media")
        val wire = v.getAsJsonObject("wire")
        wire.exactly("original_range", "original_bytes", "tail_read", "cancel", "media_abort")
        val file = v.string("fileId")
        val version = FileVersion.parse(v.getAsJsonObject("fileVersion"))
        val offset = v.string("offset").toLong()
        val bytes = v.string("dataHex").hexToByteArray()
        fun envelope(kind: String, id: String, request: String): JsonObject {
            val raw = wire.string(kind).encodeToByteArray()
            val obj = Wire.parse(raw).asJsonObject
            assertArrayEquals(raw, Wire.canonical(obj))
            assertEquals(id, obj.string("messageId"))
            assertEquals(request, obj.string("requestId"))
            assertEquals(kind, obj.getAsJsonObject("payload").string("kind"))
            return obj
        }
        val read = envelope("original_bytes", "m2", "r1")
        assertEquals(bytes.base64Url(), read.getAsJsonObject("payload").string("dataBase64Url"))
        val abort = envelope("media_abort", "m5", "r2")
        abort.getAsJsonObject("payload").exactly("kind", "code", "fileId")
        assertEquals("version_mismatch", abort.getAsJsonObject("payload").string("code"))
        assertEquals(file, abort.getAsJsonObject("payload").string("fileId"))
        val host = DeviceIdentity.generate()
        val phone = DeviceIdentity.generate()
        MockWebServer().use { server ->
            server.useHttps(serverTls(host, phone))
            server.requireClientAuth()
            server.start(InetAddress.getByName("127.0.0.1"), 0)
            server.enqueue(MockResponse.Builder().body(wire.string("original_bytes")).build())
            server.enqueue(MockResponse.Builder().body(wire.string("media_abort")).build())
            server.enqueue(MockResponse.Builder().code(204).build())
            loopbackGuard(server.port).use { guard ->
                PaneLanApi(BusinessClient("pc", DirectClient(guard, phone, host.pin)) {}).use { api ->
                    assertArrayEquals(bytes, api.originalRange(file, version, offset, bytes.size, "r1"))
                    assertThrows(MediaVersionMismatchException::class.java) {
                        api.tailRead(file, version, v["tailLength"].asInt, "r2")
                    }
                    api.cancelMedia("r1")
                }
            }
            val requests = listOf(Triple("original_range", "m1", "r1"), Triple("tail_read", "m3", "r2"),
                Triple("cancel", "m4", "r3"))
            for ((kind, id, requestId) in requests) {
                val request = checkNotNull(server.takeRequest(5, TimeUnit.SECONDS))
                assertEquals("/v1/media/" + kind.replace('_', '-'), request.target)
                val raw = request.body!!.toByteArray()
                val actual = Wire.parse(raw).asJsonObject
                assertArrayEquals(raw, Wire.canonical(actual))
                val expected = envelope(kind, id, requestId)
                // The live client generates fresh UUIDs for every message and for the cancel request.
                for (field in listOf("messageId", "requestId")) {
                    if (field == "requestId" && kind != "cancel") continue
                    assertTrue(actual.string(field).matches(deviceIdFormat))
                    actual.addProperty(field, expected.string(field))
                }
                assertEquals(wire.string(kind), Wire.canonical(actual).decodeToString())
            }
        }
    }
}

@RunWith(RobolectricTestRunner::class)
@ConscryptMode(ConscryptMode.Mode.OFF)
@Config(sdk = [35], manifest = Config.NONE)
class SharedLedgerVectorsTest {
    @Test fun reservationsUseTheSameEffectiveParameters() {
        val db = Room.inMemoryDatabaseBuilder(RuntimeEnvironment.getApplication(), PaneDatabase::class.java)
            .allowMainThreadQueries().build()
        try {
            val repo = PaneRepository(db, testProtector()) { 100L }
            repo.paired("pc", "Desktop", "ab".repeat(32), null, ByteArray(32) { it.toByte() })
            for (item in vectors().getAsJsonArray("idempotency")) with(item.asJsonObject) {
                val name = string("name")
                val body = getAsJsonObject("body")
                val receipt = repo.reserve("pc", name, body.string("opType"), body.getAsJsonObject("target"),
                    body.getAsJsonObject("arguments"), 100L, 30L)
                assertEquals(string("sha256"), receipt.entry.payloadDigestSha256)
            }
        } finally {
            db.close()
        }
    }
}
