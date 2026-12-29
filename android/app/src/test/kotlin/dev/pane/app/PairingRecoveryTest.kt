package dev.pane.app

import android.content.SharedPreferences
import androidx.room.Room
import androidx.room.RoomDatabase
import com.google.gson.JsonObject
import dev.pane.app.data.*
import dev.pane.app.protocol.*
import dev.pane.app.security.DeviceIdentity
import dev.pane.app.security.KeyProtector
import dev.pane.app.transport.PairingClient
import dev.pane.app.transport.PairingRecoveryDenied
import mockwebserver3.*
import org.junit.After
import org.junit.Assert.*
import org.junit.Before
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.RobolectricTestRunner
import org.robolectric.RuntimeEnvironment
import org.robolectric.annotation.Config
import org.robolectric.annotation.ConscryptMode
import java.io.IOException
import java.net.InetAddress
import java.time.Instant
import java.util.concurrent.CompletableFuture
import java.util.concurrent.CopyOnWriteArrayList

@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35], shadows = [ServerSocketShadow::class])
@ConscryptMode(ConscryptMode.Mode.OFF)
class PairingRecoveryTest {
    private val app get() = RuntimeEnvironment.getApplication()
    private val prefs get() = app.getSharedPreferences("pairing", 0)
    private val server = MockWebServer()
    private val host = DeviceIdentity.generate()
    private val qr = invite(host)
    private val calls = CopyOnWriteArrayList<String>()
    private val wrapping = testProtector()
    private var failSave = false
    private lateinit var sealedInput: ByteArray
    private val protector = object : KeyProtector by wrapping {
        override fun seal(purpose: String, plaintext: ByteArray): ByteArray {
            if (purpose.startsWith("pairing-pending/")) sealedInput = plaintext
            if (failSave && purpose.startsWith("pair/")) throw IOException("Storage unavailable")
            return wrapping.seal(purpose, plaintext)
        }
    }
    private lateinit var db: PaneDatabase
    private lateinit var repo: PaneRepository
    private lateinit var phone: DeviceIdentity
    private lateinit var expected: CompletableFuture<Pair<String, ByteArray>>
    private var now = Instant.now().epochSecond
    private var sas = ""
    @Volatile private var drop = ""
    @Volatile private var ack: String? = "required"
    @Volatile private var reject = ""
    @Volatile private var invalid = ""
    @Volatile private var wireError: Throwable? = null

    private fun open(preferences: SharedPreferences = prefs) {
        db = Room.databaseBuilder(app, PaneDatabase::class.java, "recover.db")
            .setJournalMode(RoomDatabase.JournalMode.TRUNCATE)
            .allowMainThreadQueries().build()
        repo = PaneRepository(db, protector, preferences) { now }
    }

    @Before fun setup() {
        open()
        phone = repo.identity
        repo.paired("other", "Laptop", "ab".repeat(32), null, ByteArray(32) { 7 })
        server.useHttps(serverTls(host, phone))
        server.requireClientAuth()
        server.start(InetAddress.getByName("127.0.0.1"), 0)
        expected = server.confirmPairing(host, phone, qr)
        val standard = server.dispatcher
        server.dispatcher = object : Dispatcher() {
            private lateinit var digest: String

            override fun dispatch(request: RecordedRequest): MockResponse = try {
                handle(request)
            } catch (e: Throwable) {
                wireError = e
                MockResponse.Builder().code(500).build()
            }

            private fun handle(request: RecordedRequest): MockResponse {
                val path = request.target
                calls.add(path)
                check(request.method == "POST")
                val envelope = Wire.parse(request.body!!.toByteArray()).asJsonObject
                envelope.exactly("version", "messageId", "requestId", "lane", "payload")
                check(envelope["version"].asInt == 1 && envelope.string("lane") == "control")
                check(envelope.string("messageId").isNotBlank() && envelope.string("requestId").isNotBlank())
                val payload = envelope.getAsJsonObject("payload")
                when (path) {
                    "/pair/challenge" -> return standard.dispatch(request)
                    "/pair/response" -> {
                        check(request.headers["Pane-Pairing-Ack"] == "1")
                        standard.dispatch(request)
                        digest = Wire.canonical(payload).sha256().hex()
                        check(repo.pendingPairing()?.transcriptDigest == digest)
                        check(sealedInput.all { it == 0.toByte() })
                    }
                    "/pair/recover", "/pair/ack" -> {
                        val action = path.substringAfterLast('/')
                        payload.exactly("kind", "transcriptDigest", "phoneSignature")
                        check(payload.string("kind") == "pairing_$action" && payload.string("transcriptDigest") == digest)
                        DeviceIdentity.verify(phone.spki, "pane/v1/pairing/$action\u0000$digest".encodeToByteArray(),
                            payload.string("phoneSignature").decodeUrl(64))
                        if (action == "ack") check(db.state().host("pc")?.status == HostStatus.PAIRED)
                    }
                    else -> error("Unexpected path")
                }
                val result = MockResponse.Builder()
                if (drop == path) return result.onResponseStart(SocketEffect.CloseStream(1)).build()
                if (reject == path) return result.code(403).body("denied").build()
                val reply = JsonObject().apply {
                    addProperty("transcriptDigest", if (invalid == "digest") "0".repeat(64) else digest)
                    if (path == "/pair/ack") {
                        addProperty("kind", "pairing_ack_result")
                        addProperty("committed", invalid != "receipt")
                    } else {
                        ack?.let { result.addHeader("Pane-Pairing-Ack", it) }
                        addProperty("kind", "sas_confirmation")
                        addProperty("sas", if (invalid == "sas") "wrong" else expected.get().first)
                        addProperty("sasMatched", true)
                        addProperty("hostConfirmed", true)
                    }
                }
                envelope.addProperty("messageId", "reply")
                envelope.add("payload", reply)
                return result.body(Wire.canonical(envelope).decodeToString()).build()
            }
        }
    }

    @After fun close() {
        server.close()
        db.close()
        app.deleteDatabase("recover.db")
        wireError?.let { throw AssertionError("Unexpected pairing wire request", it) }
    }

    private fun pair() = loopbackGuard(server.port).use { guard ->
        PairingClient(repo, guard, qr).use { it.pair("Office PC") { code -> sas = code } }
    }

    private fun recover(pending: PendingPairing = checkNotNull(repo.pendingPairing())) =
        loopbackGuard(server.port).use { guard ->
            PairingClient(repo, guard, pending).use { it.recover() }
        }

    private fun interrupt(path: String): PendingPairing {
        drop = path
        assertThrows(IOException::class.java) { pair() }
        drop = ""
        return checkNotNull(repo.pendingPairing())
    }

    private fun assertSaved() {
        val row = checkNotNull(db.state().host("pc"))
        assertEquals("Office PC", row.displayName)
        assertEquals(host.pin, row.hostSpkiSha256)
        val secret = wrapping.open("pair/pc/" + host.pin + "/" + phone.id + "/" + phone.pin, row.sealedPairingSecret!!)
        assertArrayEquals(expected.get().second, secret)
        assertEquals(expected.get().first, sas)
        assertNull(repo.pendingPairing())
        assertTrue(prefs.all.isEmpty())
    }

    @Test fun lostResponseSurvivesRestartAndInviteExpiryAndRecoversUsingOriginalSecret() {
        val pending = interrupt("/pair/response")
        assertNull(db.state().host("pc"))
        assertEquals(sas, pending.sas)
        assertEquals(host.pin, pending.hostPin)
        assertEquals("127.0.0.1:" + server.port, pending.lanAuthority)
        assertEquals(Instant.parse(qr.string("expiresAt")).epochSecond, pending.expiresAtEpochSec)
        assertTrue(pending.recoveryExpiresAtEpochSec - now in 600L..620L)
        val sealed = (prefs.all.values.single() as String).decodeUrl().decodeToString()
        assertFalse(sealed.contains("Office PC") || sealed.contains(pending.transcriptDigest))
        db.close()
        now = pending.recoveryExpiresAtEpochSec - 1
        open()
        assertEquals(pending, repo.pendingPairing())
        recover()
        assertSaved()
        assertEquals(listOf("/pair/challenge", "/pair/response", "/pair/recover", "/pair/ack"), calls)
    }

    @Test fun committedRecoveryPreservesExistingRoomRowAfterLostAck() {
        interrupt("/pair/ack")
        val original = db.state().host("pc")!!
        val generation = repo.generation("pc")
        now += 10
        ack = "committed"
        recover()
        assertSaved()
        assertSame(generation, repo.generation("pc"))
        assertArrayEquals(original.sealedPairingSecret, db.state().host("pc")!!.sealedPairingSecret)
        assertEquals(original.pairedAtUtc, db.state().host("pc")!!.pairedAtUtc)
        assertEquals(listOf("/pair/challenge", "/pair/response", "/pair/ack", "/pair/recover"), calls)
    }

    @Test fun deniedRecoveryClearsOnlyThePendingExchange() {
        val other = repo.generation("other")
        interrupt("/pair/response")
        reject = "/pair/recover"
        assertThrows(PairingRecoveryDenied::class.java) { recover() }
        assertNull(repo.pendingPairing())
        assertSame(phone, repo.identity)
        assertSame(other, repo.generation("other"))
        assertEquals("other", repo.hosts().single().hostId)
        assertEquals(3, repo.channels("other").size)
    }

    @Test fun legacyPairingNeedsNoAck() {
        ack = null
        pair()
        assertSaved()
        assertEquals(listOf("/pair/challenge", "/pair/response"), calls)
    }

    @Test fun failedSealCommitNeverDispatchesResponseOrLeavesPhantomRecovery() {
        db.close()
        open(object : SharedPreferences by prefs {
            override fun edit(): SharedPreferences.Editor {
                val delegate = prefs.edit()
                return object : SharedPreferences.Editor by delegate {
                    override fun commit(): Boolean {
                        delegate.apply()
                        return false
                    }
                }
            }
        })
        assertThrows(IllegalStateException::class.java) { pair() }
        assertEquals(listOf("/pair/challenge"), calls)
        assertTrue(sealedInput.all { it == 0.toByte() })
        assertNull(repo.pendingPairing())
        assertNull(db.state().host("pc"))
    }

    @Test fun deniedAckIsRecoverableAndAbsentRecoveryHeaderCompletesOnlyOnce() {
        reject = "/pair/ack"
        assertThrows(IOException::class.java) { pair() }
        assertNotNull(repo.pendingPairing())
        assertNotNull(db.state().host("pc"))
        ack = null
        recover()
        assertEquals(listOf("/pair/challenge", "/pair/response", "/pair/ack", "/pair/recover"), calls)
        assertSaved()
    }

    @Test fun recoveryDenialAfterLostAckKeepsBothRoomHosts() {
        interrupt("/pair/ack")
        reject = "/pair/recover"
        assertThrows(PairingRecoveryDenied::class.java) { recover() }
        assertSaved()
        assertEquals(setOf("pc", "other"), repo.hosts().map { it.hostId }.toSet())
        assertSame(phone, repo.identity)
    }

    @Test fun storageFailureAndInvalidConfirmationsNeverAcknowledgeOrOverwrite() {
        failSave = true
        assertThrows(IOException::class.java) { pair() }
        failSave = false
        for (field in listOf("digest", "sas")) {
            invalid = field
            assertThrows(IllegalArgumentException::class.java) { recover() }
            assertNotNull(repo.pendingPairing())
            assertNull(db.state().host("pc"))
            assertFalse("/pair/ack" in calls)
        }
        invalid = "receipt"
        assertThrows(IllegalArgumentException::class.java) { recover() }
        assertNotNull(repo.pendingPairing())
        assertNotNull(db.state().host("pc"))
        invalid = ""
        recover()
        assertSaved()
        assertEquals(1, calls.count { it == "/pair/response" })
    }

    @Test fun expiryAndExplicitDismissalCannotBeBypassedWithCachedMetadata() {
        val first = interrupt("/pair/response")
        now = first.recoveryExpiresAtEpochSec
        assertNull(repo.pendingPairing())
        assertThrows(PairingRecoveryDenied::class.java) { recover(first) }
        now = Instant.now().epochSecond
        val second = interrupt("/pair/response")
        repo.dismissPairing(first)
        assertEquals(second, repo.pendingPairing())
        repo.dismissPairing(second)
        assertThrows(PairingRecoveryDenied::class.java) { recover(second) }
        assertFalse("/pair/recover" in calls)
        assertSame(phone, repo.identity)
    }

    @Test fun localRevocationInvalidatesRecoveryAndNeverReplacesThePin() {
        val pending = interrupt("/pair/ack")
        repo.revoke("pc")
        assertThrows(PairingRecoveryDenied::class.java) { recover(pending) }
        assertThrows(IllegalStateException::class.java) {
            repo.paired("pc", "Office PC", "ff".repeat(32), null, ByteArray(32))
        }
        assertEquals(host.pin, db.state().host("pc")!!.hostSpkiSha256)
        assertEquals(HostStatus.REVOKED, db.state().host("pc")!!.status)
    }
}
