package dev.pane.app

import androidx.room.Room
import com.google.gson.JsonObject
import dev.pane.app.auth.*
import dev.pane.app.data.*
import dev.pane.app.lan.Endpoint
import dev.pane.app.lan.LocalNetworkPermissionController
import dev.pane.app.netguard.DirectPathGuard
import dev.pane.app.security.DeviceIdentity
import dev.pane.app.transport.BusinessClient
import dev.pane.app.protocol.*
import dev.pane.app.player.Movie
import dev.pane.app.player.ResumeProgress
import dev.pane.app.ui.canResume
import dev.pane.app.api.Share
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.runBlocking
import org.junit.*
import org.junit.Assert.*
import org.junit.runner.RunWith
import org.robolectric.RobolectricTestRunner
import org.robolectric.RuntimeEnvironment
import org.robolectric.annotation.Config
import org.robolectric.annotation.ConscryptMode
import java.io.Closeable
import java.io.File
import java.io.IOException
import java.net.InetAddress
import java.net.ServerSocket
import java.util.Base64
import java.util.concurrent.Executors
import java.util.concurrent.TimeUnit

@RunWith(RobolectricTestRunner::class)
@ConscryptMode(ConscryptMode.Mode.OFF) // Keep Oracle JDK's provider for its signed JCE jar verification.
@Config(sdk = [35], manifest = Config.NONE)
class RoomTest {
    private lateinit var db: PaneDatabase
    private lateinit var repo: PaneRepository
    private val secret = ByteArray(32) { (it * 7 + 5).toByte() }
    private val pin = "ab".repeat(32)
    private var now = 1700000000L
    private val context get() = RuntimeEnvironment.getApplication()

    private fun open() {
        db = Room.databaseBuilder(context, PaneDatabase::class.java, "pane.db")
            .allowMainThreadQueries().build()
        repo = PaneRepository(db, testProtector()) { now }
    }

    @Before fun setup() {
        open()
        repo.paired("pc", "Desktop", pin, "10.1.1.2:44772", secret)
    }

    @After fun close() {
        db.close()
        context.deleteDatabase("pane.db")
    }

    @Test fun favoritesTogglePersistAndRespectPairingBoundaries() {
        val name = "电影/二.mp4"
        repo.paired("other", "Laptop", pin, null, secret)
        assertTrue(repo.toggleFavorite("pc", "movies", name, "二.mp4"))
        assertTrue(repo.toggleFavorite("other", "movies", name, "二.mp4"))
        assertFalse(repo.isFavorite("pc", "other", name))
        db.close()
        open()
        assertEquals(FavoriteEntity("pc", "movies", name, "二.mp4", now), repo.favorites("pc").single())
        assertFalse(repo.toggleFavorite("pc", "movies", name, "二.mp4"))
        assertFalse(repo.isFavorite("pc", "movies", name))
        assertTrue(repo.toggleFavorite("pc", "movies", name, "二.mp4"))
        repo.revoke("pc")
        assertTrue(repo.favorites("pc").isEmpty())
        assertTrue(repo.isFavorite("other", "movies", name))
        assertThrows(IllegalStateException::class.java) { repo.toggleFavorite("pc", "movies", name, "二.mp4") }
        repo.rotateIdentity()
        assertTrue(repo.favorites("other").isEmpty())
    }

    @Test fun verifiedCustomPortSurvivesFolderSyncAndRestartInRecencyOrder() {
        repo.paired("a", "Alpha", pin, null, secret)
        repo.paired("z", "Zulu", pin, null, secret)
        repo.connected("z", Endpoint.parse("192.168.1.1:44888"))
        repo.connected("a", Endpoint.parse("192.168.1.2:44999"))
        now++
        repo.synced("pc", Endpoint.parse("10.1.1.2:51123"))
        now++
        repo.synced("pc")
        db.close()
        open()
        assertEquals(listOf("pc", "a", "z"), repo.hosts().map { it.hostId })
        assertEquals("10.1.1.2:51123", repo.hosts().first().lanHint)
        repo.revoke("pc")
        assertNull(repo.hosts().first().lanHint)
    }

    @Test fun continueWatchingFiltersBoundariesHostAndPermissionsAndProtectsNewerWrites() = runBlocking {
        repo.paired("other", "Laptop", pin, null, secret)
        fun save(name: String, at: Long, age: Long, host: String = "pc") =
            PlaybackProgressEntity(host, "videos", name, fileVersion().canonical, at, 120_000, now - age)
                .also(repo::save)
        val first = save("first.mp4", 10_000, 1)
        val second = save("second.mp4", 89_999, 3)
        val third = save("third.mp4", 50_000, 4)
        save("early.mp4", 9_999, 0)
        save("late.mp4", 90_000, 0)
        save("other.mp4", 30_000, 0, "other")
        repo.save(first.copy(relativePath = "empty.mp4", durationMs = 0, positionMs = 0))
        assertEquals(listOf(first, second), repo.continueWatching("pc", 2).first())
        assertEquals(listOf(first, second, third), repo.continueWatching("pc").first())
        val allowed = Share("videos", browse = true, stat = true, preview = true)
        assertTrue(allowed.canResume(first))
        for (share in listOf(allowed.copy(id = "other"), allowed.copy(browse = false),
            allowed.copy(stat = false), allowed.copy(preview = false))) assertFalse(share.canResume(first))
        val latest = save("first.mp4", 20_000, 0)
        repo.discardProgress(first)
        repo.discardProgress(second)
        assertEquals(listOf(latest, third), repo.continueWatching("pc").first())
    }

    @Test fun offlineRestartKeepsSyncAndProgress() {
        val movie = Movie("pc", "movies", "nested/test.mp4", fileVersion(), 60000)
        fun resume(target: Movie) = ResumeProgress(target, { throw IOException() },
            { repo.progress("pc", movie.share, movie.path) }, repo::save, { _, _ -> throw IOException() })
        repo.synced("pc")
        assertThrows(IOException::class.java) { resume(movie).save(12345) }
        db.close()
        open()
        assertEquals(now, repo.settings().lastSyncUtc)
        assertEquals(now, repo.hosts().single().lastConnectedAtUtc)
        assertEquals(12345, resume(movie).load())
        assertEquals(0, resume(movie.copy(version = fileVersion(42))).load())
        repo.revoke("pc")
        assertEquals(0, resume(movie).load())
        assertThrows(IllegalStateException::class.java) { resume(movie).save(12345) }
    }

    private fun scan(identity: DeviceIdentity) {
        val privateKey = identity.keys.private.encoded
        val seed = org.bouncycastle.crypto.util.PrivateKeyFactory.createKey(privateKey)
            as org.bouncycastle.crypto.params.Ed25519PrivateKeyParameters
        val path = context.getDatabasePath("pane.db")
        val blobs = listOf(path, File(path.path + "-wal"), File(path.path + "-journal"))
            .filter { it.exists() }.map { it.readBytes().toString(Charsets.ISO_8859_1) }
        assertTrue(blobs.any { it.contains(pin) })
        assertTrue(blobs.any { it.contains(identity.id) })
        for (bytes in listOf(privateKey, seed.encoded, secret)) {
            for (needle in listOf(bytes.toString(Charsets.ISO_8859_1), bytes.hex(), bytes.base64Url(),
                Base64.getEncoder().encodeToString(bytes))) {
                assertFalse(blobs.any { it.contains(needle) })
            }
        }
    }

    @Test fun databaseAndWalNeverContainPlaintext() {
        val identity = repo.identity
        scan(identity)
        db.close()
        scan(identity)
        open()
        assertEquals(identity.pin, repo.identity.pin)
        assertEquals(3, repo.channels("pc").size)
        val row = db.state().host("pc")!!
        db.state().save(row.copy(hostSpkiSha256 = "12".repeat(32)))
        assertThrows(Exception::class.java) { repo.channels("pc") }
        assertThrows(Exception::class.java) { repo.track("pc") { _, _ -> fail(); Closeable { } } }
    }

    @Test fun rotatingRetiresAllBindingsAndPersistsOnlyTheSealedNewIdentity() {
        val old = repo.identity
        val oldChannels = repo.channels("pc").map { it.channelId }
        repo.revoke("pc")
        repo.paired("other", "Laptop", "cd".repeat(32), null, secret.reversedArray())
        repo.save(FavoriteEntity("other", "docs", "one", "One", now))
        repo.save(PlaybackProgressEntity("other", "docs", "one", "{}", 1, 10, now))
        repo.save(SyncCursorEntity("other", 1, now, false))
        val pending = repo.enrollment()
        var pairingClosed = false
        var businessClosed = false
        repo.trackPairing(old, Closeable { pairingClosed = true })
        repo.track("other") { _, detach -> Closeable { businessClosed = true; detach() } }

        val fresh = repo.rotateIdentity()
        assertTrue(pairingClosed && businessClosed)
        assertNotEquals(old.id, fresh.id)
        assertFalse(old.spki.contentEquals(fresh.spki))
        assertEquals(fresh.id, repo.identity.id)
        assertTrue(repo.hosts().all { it.status == HostStatus.REVOKED && it.sealedPairingSecret == null })
        assertTrue(repo.favorites("other").isEmpty())
        assertNull(repo.progress("other", "docs", "one"))
        assertNull(repo.cursor("other"))
        assertFalse(oldChannels.any { repo.acceptsChannel("pc", it) })
        assertThrows(IllegalStateException::class.java) { repo.channels("other") }
        assertThrows(IllegalStateException::class.java) { pending("new", "PC", pin, "10.0.0.1:1", secret) }
        assertThrows(IllegalStateException::class.java) { repo.trackPairing(old, Closeable {}) }
        scan(fresh)
        db.close()
        scan(fresh)
        open()
        assertEquals(fresh.id, repo.identity.id)
        assertArrayEquals(fresh.spki, repo.identity.spki)
        DeviceIdentity.verify(fresh.spki, secret, repo.identity.sign(secret))
        assertThrows(IllegalStateException::class.java) { repo.channels("pc") }
        repo.enrollment()("pc", "Desktop", pin, "10.0.0.1:44772", secret)
        assertEquals(3, repo.channels("pc").size)
        assertFalse(oldChannels.any { repo.acceptsChannel("pc", it) })
    }

    @Test fun cleanupIsScopedAndRevocationStopsOldClientsAndBuckets() {
        for (share in listOf("movies", "music")) {
            repo.save(FavoriteEntity("pc", share, "one", "One", now))
            repo.save(PlaybackProgressEntity("pc", share, "one", "{}", 1, 10, now))
        }
        repo.save(SyncCursorEntity("pc", 5, now, false))
        assertEquals(2, repo.favorites("pc").size)
        assertEquals(5L, repo.cursor("pc")!!.lastAckSeq)
        assertEquals(1L, repo.progress("pc", "movies", "one")!!.positionMs)
        repo.removeShare("pc", "movies")
        assertEquals("music", repo.favorites("pc").single().shareId)
        assertNull(repo.progress("pc", "movies", "one"))
        assertNull(repo.cursor("pc"))
        repo.save(SyncCursorEntity("pc", 6, now, true))
        val previous = repo.channels("pc").map { it.channelId }
        val staleApproval = repo.enrollment()
        assertTrue(previous.all { repo.acceptsChannel("pc", it) })
        var closed = false
        repo.track("pc") { stored, detach ->
            assertEquals(pin, stored)
            Closeable { closed = true; detach() }
        }
        repo.revoke("pc")
        assertFalse(previous.any { repo.acceptsChannel("pc", it) })
        assertThrows(IllegalStateException::class.java) { staleApproval("pc", "Desktop", pin, "10.0.0.1:1", secret) }
        assertTrue(closed)
        assertTrue(repo.favorites("pc").isEmpty())
        assertNull(repo.progress("pc", "music", "one"))
        assertNull(repo.cursor("pc"))
        assertNull(repo.hosts().single().sealedPairingSecret)
        assertEquals(HostStatus.REVOKED, repo.hosts().single().status)
        assertThrows(IllegalStateException::class.java) { repo.channels("pc") }
        assertThrows(IllegalStateException::class.java) { repo.save(SyncCursorEntity("pc", 7, now, false)) }
        db.close()
        open()
        assertThrows(IllegalStateException::class.java) { repo.channels("pc") }
        repo.paired("pc", "Desktop", pin, null, secret.reversedArray())
        assertTrue(repo.channels("pc").none { it.channelId in previous })
    }

    @Test fun startupRetiresOnlyPriorPendingAndPrunesStrictlyPastGrace() {
        fun row(key: String, state: LedgerState, expiry: Long, issued: Long = expiry - 60) =
            IdempotencyLedgerEntity("pc", key, "upload_commit", pin, state, issued, expiry)
        val orphan = row("orphan", LedgerState.PENDING, now + 60, now)
        val old = now - 86_401
        val kept = listOf(
            row("uncertain", LedgerState.UNCERTAIN, old),
            row("boundary", LedgerState.SUCCEEDED, old + 1),
            row("recent", LedgerState.FAILED, now - 1),
            row("active", LedgerState.SUCCEEDED, now + 30),
            row("future", LedgerState.PENDING, now + 100, now + 1)
        )
        val expired = listOf(row("done", LedgerState.SUCCEEDED, old), row("failed", LedgerState.FAILED, old))
        (kept + expired + orphan).forEach { db.state().insert(it) }
        db.close()
        open()
        kept.forEach { assertEquals(it, db.state().ledger("pc", it.idempotencyKey)) }
        expired.forEach { assertNull(db.state().ledger("pc", it.idempotencyKey)) }
        assertEquals(orphan.copy(state = LedgerState.UNCERTAIN), db.state().ledger("pc", "orphan"))
        repo.reconcileUpload(orphan, LedgerState.SUCCEEDED)
        assertEquals(LedgerState.SUCCEEDED, db.state().ledger("pc", "orphan")!!.state)
    }

    @Test fun boundedPruningNeverTakesUnresolvedOrRecentBindings() {
        val dao = db.state()
        val old = now - 86_401
        fun insert(key: String, state: LedgerState, expiry: Long) =
            dao.insert(IdempotencyLedgerEntity("pc", key, "mkdir", pin, state, expiry - 10, expiry))
        insert("pending", LedgerState.PENDING, old - 3)
        insert("uncertain", LedgerState.UNCERTAIN, old - 2)
        insert("first", LedgerState.FAILED, old - 1)
        insert("second", LedgerState.SUCCEEDED, old)
        insert("boundary", LedgerState.FAILED, old + 1)
        insert("live", LedgerState.FAILED, now + 1)
        assertEquals(1, repo.pruneResolvedLedger(Long.MAX_VALUE, 1))
        assertNull(dao.ledger("pc", "first"))
        assertNotNull(dao.ledger("pc", "second"))
        assertEquals(1, repo.pruneResolvedLedger(Long.MAX_VALUE, 10))
        assertNull(dao.ledger("pc", "second"))
        for (key in listOf("pending", "uncertain", "boundary", "live")) assertNotNull(dao.ledger("pc", key))
    }

    @Test fun originalDigestAndExpiryAreImmutableAcrossRetries() {
        val target = JsonObject().apply { addProperty("fileId", "one") }
        val args = JsonObject().apply { addProperty("failClosed", true) }
        val issued = now
        fun reserve(op: String = "recycle", start: Long = issued, ttl: Long = 30) =
            repo.reserve("pc", "key", op, target, args, start, ttl)
        val pool = Executors.newFixedThreadPool(4)
        val results = try {
            List(8) { pool.submit<PaneRepository.Reservation> { reserve() } }.map { it.get(5, TimeUnit.SECONDS) }
        } finally { pool.shutdownNow() }
        assertEquals(1, results.count { it.first })
        assertEquals(LedgerState.PENDING, results.first().entry.state)
        val canonical = """{"arguments":{"failClosed":true},"opType":"recycle","target":{"fileId":"one"}}"""
        assertEquals(canonical.toByteArray().sha256().hex(), results.first().entry.payloadDigestSha256)
        repo.settle(results.first().entry, LedgerState.UNCERTAIN)
        assertEquals(LedgerState.UNCERTAIN, reserve().entry.state)
        assertFalse(reserve().first)
        assertThrows(IllegalStateException::class.java) { reserve(op = "copy") }
        assertThrows(IllegalStateException::class.java) { reserve(ttl = 31) }
        args.addProperty("failClosed", false)
        assertThrows(IllegalStateException::class.java) { reserve() }
        args.addProperty("failClosed", true)
        now += 30
        assertThrows(IllegalStateException::class.java) { reserve() }
        assertThrows(IllegalStateException::class.java) { reserve(start = now) }
        assertThrows(ArithmeticException::class.java) { reserve(start = Long.MAX_VALUE) }
    }

    @Test fun localRevocationTearsDownAnInFlightHandshake() {
        val loop = InetAddress.getByName("127.0.0.1")
        val pool = Executors.newSingleThreadExecutor()
        try {
            ServerSocket(0, 1, loop).use { server ->
                server.soTimeout = 5000
                val guard = DirectPathGuard(Endpoint(loop, server.localPort),
                    LocalNetworkPermissionController(36) { false }, testLoopback = true)
                guard.changed { verifiedEvidence("127.0.0.1", 8) }
                BusinessClient.connect(repo, "pc", guard) {}.use { client ->
                    val call = pool.submit<Boolean> {
                        try { client.diagnostics(); false } catch (_: IOException) { true }
                    }
                    server.accept().use { socket ->
                        socket.soTimeout = 2500
                        val input = socket.getInputStream()
                        assertEquals(22, input.read()) // TLS ClientHello, no server reply yet.
                        repo.revoke("pc")
                        assertTrue(call.get(2, TimeUnit.SECONDS))
                        val buffer = ByteArray(8192)
                        while (input.read(buffer) >= 0) Unit
                        assertThrows(IOException::class.java) { client.diagnostics() }
                        assertThrows(IllegalStateException::class.java) { BusinessClient.connect(repo, "pc", guard) {} }
                    }
                }
                guard.close()
            }
        } finally { pool.shutdownNow() }
    }

    @Test fun securityDowngradeConsumesFreshAuthorization() {
        var success = false
        val gate = AuthGate(Prompt { _, _, done -> done(success) }, { now })
        val lower = repo.settings().copy(securityLevel = SecurityLevel.CREDENTIAL_ALLOWED)
        assertThrows(IllegalStateException::class.java) { repo.updateSettings(lower, gate) }
        success = true
        gate.unlock { assertTrue(it) }
        var token: OperationAuthToken? = null
        val target = repo.settingsTarget(lower)
        gate.authorize(target) { token = it }
        repo.updateSettings(lower, gate, token)
        assertEquals(lower, repo.settings())
        repo.updateSettings(AppSettingsEntity(), gate)
        assertThrows(IllegalStateException::class.java) { repo.updateSettings(lower, gate, token) }
        assertThrows(IllegalStateException::class.java) { repo.updateSettings(lower.copy(autoLockSeconds = 60), gate) }
    }
}
