package dev.pane.app

import com.google.gson.JsonObject
import dev.pane.app.protocol.*
import dev.pane.app.security.*
import org.bouncycastle.crypto.params.X25519PrivateKeyParameters
import org.bouncycastle.crypto.params.X25519PublicKeyParameters
import org.junit.Assert.*
import org.junit.Test
import java.security.SecureRandom
import java.time.Instant
import javax.crypto.spec.SecretKeySpec

internal fun testProtector() = GcmProtector("wrap", SecretKeySpec(ByteArray(32) { (it * 3).toByte() }, "AES"))
internal fun invite(host: DeviceIdentity) = JsonObject().apply {
    addProperty("kind", "invite")
    addProperty("hostKeyFingerprint", host.pin)
    addProperty("inviteToken", ByteArray(32) { it.toByte() }.base64Url())
    addProperty("singleUse", true)
    addProperty("expiresAt", Instant.now().plusSeconds(90).toString())
}

class ProtocolTest {
    @Test fun canonicalizationAndEcmaNumbers() {
        val json = """{"z":[333333333.33333329,1E30,4.50,2e-3,0.000000000000000000000000001,-0,1e-6,1e-7],"a":"\u20ac\n\u000f\/","😀":{},"דּ":false}"""
        val expected = """{"a":"€\n\u000f/","z":[333333333.3333333,1e+30,4.5,0.002,1e-27,0,0.000001,1e-7],"😀":{},"דּ":false}"""
        assertEquals(expected, Wire.canonical(json.toByteArray()).decodeToString())
        assertEquals(expected, Wire.canonical(expected.toByteArray()).decodeToString())
        assertEquals("ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad", "abc".toByteArray().sha256().hex())
    }

    @Test fun malformedWireRejected() {
        listOf("""{"a":1,"\u0061":2}""", """{"x":null,"x":null}""", "\uFEFF{}", "1e999", "NaN",
            "\"\\ud800\"", "[]{}", "[1,]", "{x:1}", "[01]", "[\"bad\ntext\"]", "[".repeat(70) + "]".repeat(70)
        ).forEach { bad -> assertThrows(bad, IllegalArgumentException::class.java) { Wire.parse(bad.toByteArray()) } }
        assertThrows(IllegalArgumentException::class.java) { Wire.parse(byteArrayOf(34, -64, -128, 34)) }
        listOf("AQ==", "AR", "A", "++//", "").forEach {
            assertThrows(IllegalArgumentException::class.java) { it.decodeUrl() }
        }
    }

    @Test fun sealedIdentityAndDomainSeparation() {
        val protector = testProtector()
        val phone = DeviceIdentity.generate()
        val blob = phone.seal(protector)
        assertEquals(phone.pin, DeviceIdentity.restore(phone.id, phone.spki, blob, protector).pin)
        val purpose = "pair/host/phone"
        val secret = ByteArray(32) { it.toByte() }
        val seal = protector.seal(purpose, secret)
        assertFalse(protector.seal(purpose, secret).contentEquals(seal))
        assertArrayEquals(secret, protector.open(purpose, seal))
        listOf("identity/host/phone", "pair/other/phone", "pair/host/other").forEach {
            assertThrows(Exception::class.java) { protector.open(it, seal) }
        }
        for (i in listOf(0, 1, 13, seal.lastIndex)) {
            val corrupt = seal.clone().apply { this[i] = (this[i].toInt() xor 1).toByte() }
            assertThrows(Exception::class.java) { protector.open(purpose, corrupt) }
        }
    }

    @Test fun exactChannelVectorWindowAndRollover() {
        val key = ByteArray(32) { it.toByte() }
        fun window(t: Long) = Channels.window(key, "pc", "phone", t, 60)
        val now = 1_800_000_000L
        val window = window(now)
        assertEquals("tY-6V3evMwzDUb1gyHvnJ29AFXVGNJJcpSzekZNhCqI", window[1].channelId)
        assertEquals(listOf(29999999L, 30000000L, 30000001L), window.map { it.bucket })
        assertTrue(window.none { it.grantsAuthorization })
        for (delta in -2..2) {
            val id = window(now + 60L * delta + 59)[1].channelId
            assertEquals(delta in -1..1, window.any { it.channelId == id })
        }
        assertNotEquals(window[1].channelId, Channels.window(key, "phone", "pc", now, 60)[1].channelId)
        assertThrows(IllegalArgumentException::class.java) { Channels.window(key, "pc", "phone", now, 0) }
    }

    @Test fun sasAndHkdfReference() {
        val digest = "canonical response".toByteArray().sha256()
        assertEquals("380741", Pairing.sas(digest))
        assertEquals("967295", Pairing.sas(ByteArray(32) { -1 }))
        assertEquals("000001", Pairing.sas(byteArrayOf(0, 0, 0, 1)))
        assertEquals("916f79875334a4efd9cb272d56f2a5087c80385aa02e8f295e8cfaad8761cab9",
            Pairing.derive(ByteArray(32) { it.toByte() }, digest).hex())
    }

    private class Transcript {
        val host = DeviceIdentity.generate()
        val phone = DeviceIdentity.generate()
        var now = Instant.parse("2026-12-28T00:00:00Z")
        val qr = invite(host).apply { addProperty("expiresAt", now.plusSeconds(90).toString()) }
        val exchange = PairingExchange(qr, phone) { now }
        val ephemeral = X25519PrivateKeyParameters(SecureRandom())
        val challenge = JsonObject().apply {
            addProperty("kind", "challenge")
            addProperty("hostDeviceId", host.id)
            addProperty("phoneDeviceId", phone.id)
            addProperty("hostIdentityKey", host.spki.base64Url())
            addProperty("phoneIdentityKey", phone.spki.base64Url())
            addProperty("inviteDigest", Wire.canonical(qr).sha256().hex())
            addProperty("hostNonce", ephemeral.generatePublicKey().encoded.base64Url())
            addProperty("phoneNonce", exchange.phoneNonce)
            add("expiresAt", qr["expiresAt"])
        }
        fun respond(value: JsonObject = challenge): JsonObject =
            exchange.respond(value, host.sign(Pairing.proof("host", value)).base64Url())

        fun confirmation(digest: ByteArray) = JsonObject().apply {
            addProperty("kind", "sas_confirmation")
            addProperty("transcriptDigest", digest.hex())
            addProperty("sas", Pairing.sas(digest))
            addProperty("sasMatched", true)
            addProperty("hostConfirmed", true)
        }
    }

    @Test fun rejectsReflectedIdentitiesAndNoncesEvenWithValidProof() = with(Transcript()) {
        for ((field, reflected) in listOf("hostDeviceId" to phone.id, "hostNonce" to exchange.phoneNonce)) {
            val bad = challenge.deepCopy().apply { addProperty(field, reflected) }
            assertThrows(IllegalArgumentException::class.java) { respond(bad) }
        }
    }

    @Test fun approvalTimeoutUsesRemainingInviteLifetimeWithinBounds() = with(Transcript()) {
        val issued = now
        val fiveMinutes = qr.deepCopy().apply { addProperty("expiresAt", issued.plusSeconds(300).toString()) }
        val live = PairingExchange(fiveMinutes, phone) { now }
        assertEquals(300_000L, live.approvalTimeoutMs)
        now = issued.plusSeconds(120)
        assertEquals(180_000L, live.approvalTimeoutMs)
        now = issued.plusSeconds(299)
        assertEquals(15_000L, live.approvalTimeoutMs)
        now = issued.minusSeconds(60)
        assertEquals(330_000L, live.approvalTimeoutMs)
    }

    @Test fun boundsInviteAndChallengeLifetime() = with(Transcript()) {
        val limit = now.plusSeconds(330)
        val extended = qr.deepCopy().apply { addProperty("expiresAt", limit.toString()) }
        PairingExchange(extended, phone) { now }
        extended.addProperty("expiresAt", limit.plusNanos(1).toString())
        assertThrows(IllegalArgumentException::class.java) { PairingExchange(extended, phone) { now } }
        for (seconds in listOf(0L, 91L, 331L)) {
            val bad = challenge.deepCopy().apply { addProperty("expiresAt", now.plusSeconds(seconds).toString()) }
            assertThrows(IllegalArgumentException::class.java) { respond(bad) }
        }
    }

    @Test fun expiryWhileWaitingForPcConfirmationNeverStoresKey() {
        for (lifetime in listOf(45L, 90L)) with(Transcript()) {
            challenge.addProperty("expiresAt", now.plusSeconds(lifetime).toString())
            val approved = confirmation(Wire.canonical(respond()).sha256())
            now = now.plusSeconds(lifetime)
            assertThrows(IllegalArgumentException::class.java) { exchange.finish(approved) { _, _ -> fail() } }
        }
    }

    @Test fun signedChallengeBindsQrRolesBothIdentitiesAndNonces(): Unit = with(Transcript()) {
        val proof = host.sign(Pairing.proof("host", challenge)).base64Url()
        assertThrows(Exception::class.java) { exchange.respond(challenge, host.sign(Pairing.proof("phone", challenge)).base64Url()) }
        for (field in listOf("phoneNonce", "inviteDigest", "phoneDeviceId", "hostIdentityKey", "unexpected")) {
            val bad = challenge.deepCopy().apply { addProperty(field, "other") }
            assertThrows(Exception::class.java) { exchange.respond(bad, host.sign(Pairing.proof("host", bad)).base64Url()) }
        }
        val response = exchange.respond(challenge, proof)
        DeviceIdentity.verify(phone.spki, "pane/v1/pairing/phone\u0000".toByteArray() + Wire.canonical(challenge),
            response.string("phoneSignature").decodeUrl())
        val digest = Wire.canonical(response).sha256()
        val shared = ByteArray(32)
        ephemeral.generateSecret(X25519PublicKeyParameters(exchange.phoneNonce.decodeUrl(), 0), shared, 0)
        val confirmation = confirmation(digest)
        var stored = false
        exchange.finish(confirmation) { id, key ->
            assertEquals(host.id, id)
            assertArrayEquals(Pairing.derive(shared, digest), key)
            stored = true
        }
        assertTrue(stored)
        assertThrows(IllegalStateException::class.java) { exchange.finish(confirmation) { _, _ -> fail() } }
        assertThrows(IllegalArgumentException::class.java) { PairingExchange(qr, phone) { now.plusSeconds(100) } }
    }
}
