package dev.pane.app

import android.os.Looper
import androidx.lifecycle.ViewModelProvider
import androidx.lifecycle.ViewModelStore
import androidx.lifecycle.viewmodel.initializer
import androidx.lifecycle.viewmodel.viewModelFactory
import androidx.room.Room
import com.google.gson.JsonObject
import dev.pane.app.api.PaneLanApi
import dev.pane.app.api.RemoteAccessInfo
import dev.pane.app.api.SharePath
import dev.pane.app.api.MediaVersionMismatchException
import dev.pane.app.data.*
import dev.pane.app.lan.*
import dev.pane.app.netguard.*
import dev.pane.app.p2p.*
import dev.pane.app.protocol.*
import dev.pane.app.security.DeviceIdentity
import dev.pane.app.transport.*
import dev.pane.app.ui.*
import kotlinx.coroutines.*
import mockwebserver3.Dispatcher
import mockwebserver3.MockResponse
import mockwebserver3.MockWebServer
import mockwebserver3.RecordedRequest
import okhttp3.TlsVersion
import org.junit.*
import org.junit.Assert.*
import org.junit.runner.RunWith
import org.robolectric.RobolectricTestRunner
import org.robolectric.RuntimeEnvironment
import org.robolectric.Shadows.shadowOf
import org.robolectric.annotation.Config
import org.robolectric.annotation.ConscryptMode
import org.webrtc.RTCStats
import java.io.IOException
import java.net.*
import java.time.Duration
import java.time.Instant
import java.util.concurrent.*
import java.util.concurrent.atomic.AtomicLong
import java.util.concurrent.atomic.AtomicReference
import kotlin.concurrent.thread

@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35], shadows = [ServerSocketShadow::class, DiscoveryShadow::class])
@ConscryptMode(ConscryptMode.Mode.OFF)
class P2pTunnelAndDialerTest {
    private val app = RuntimeEnvironment.getApplication()
    private val db = Room.inMemoryDatabaseBuilder(app, PaneDatabase::class.java).allowMainThreadQueries().build()
    private val repo = PaneRepository(db, testProtector())
    private val prefs = app.getSharedPreferences("browser", 0)
    private val store = RemoteEndpointStore(prefs)
    private val host = DeviceIdentity.generate()
    private val pc = Computer("pc", "Computer", false)
    private val secret = ByteArray(32) { (it + 7).toByte() }
    private val loop = InetAddress.getByName("127.0.0.1")
    private val relay = MockWebServer()
    private val server = MockWebServer()
    private val models = ViewModelStore()
    private val permission = LocalNetworkPermissionController(36) { false }.apply { refresh() }
    private val origin get() = "http://127.0.0.1:${relay.port}"
    private val stuns = listOf("stun.example.org:3478")
    private fun channelAt(time: Instant) = Channels.window(secret, pc.id, repo.identity.id, time.epochSecond, 300)
        .single { it.bucket == time.epochSecond / 300 }.channelId
    private val channel get() = channelAt(signalTime)
    private val validPair = P2pTransportVerification(pcFp, "host", "srflx",
        "10.2.3.4", "192.0.2.4", 4080, 4647, 18)
    private var report: P2pTransportVerification? = validPair
    private val posts = CopyOnWriteArrayList<String>()
    private val polling = CountDownLatch(1)
    private var hold = false
    private var announce = false
    private var bridge = false
    private lateinit var peer: Peer

    private inner class Peer(val events: P2pEvents) : P2pPeerConnection {
        @Volatile var closed = false
        @Volatile var answered = false
        val sent = CopyOnWriteArrayList<ByteArray>()
        val buffered = AtomicLong()
        val blocked = CountDownLatch(1)
        var socket: Socket? = null

        override suspend fun createOffer(): String {
            events.onLocalCandidate(SignalCandidate(hostCandidate.replace("typ host", "typ relay"), "0", 0))
            events.onLocalCandidate(SignalCandidate(hostCandidate, "0", 0))
            return description(phoneFp)
        }
        override suspend fun setRemoteAnswer(sdp: String) {
            check(sdp == description(pcFp))
            answered = true
        }
        override fun addRemoteCandidate(ice: SignalCandidate) {
            check(ice == SignalCandidate(publicCandidate, "0", 0) && answered)
            events.onOpen()
        }
        override suspend fun inspectTransport() = report
        override fun bufferedAmount() = buffered.get().also { if (it >= 256 * 1024) blocked.countDown() }
        override fun send(bytes: ByteArray): Boolean {
            check(!closed && bytes.size in 1..MAX_CHUNK)
            sent += bytes
            if (!bridge) {
                buffered.addAndGet(bytes.size.toLong())
                return true
            }
            // Only the simulated peer has a real TCP connection. It forwards opaque chunks
            // to MockWebServer without terminating TLS or interpreting any application data.
            val remote = socket ?: Socket(loop, server.port).also { raw ->
                socket = raw
                thread(isDaemon = true) {
                    try {
                        val buffer = ByteArray(MAX_CHUNK)
                        while (true) {
                            val n = raw.getInputStream().read(buffer)
                            if (n < 0) break
                            events.onMessage(buffer.copyOf(n))
                        }
                    } catch (_: IOException) {
                        // Local shutdown interrupts the read.
                    } finally { events.onClosed() }
                }
            }
            remote.getOutputStream().write(bytes)
            return true
        }
        override fun close() {
            closed = true
            socket?.close()
        }
    }

    private val engine = P2pEngine { uris, listener ->
        check(uris == listOf("stun:stun.example.org:3478"))
        Peer(listener).also { peer = it }
    }

    @Before fun setup() {
        prefs.edit().clear().commit()
        repo.attachRemoteStore(store)
        repo.paired(pc.id, pc.name, host.pin, "192.168.1.8:44771", secret)
        relay.start(loop, 0)
        relay.dispatcher = object : Dispatcher() {
            private val messages = mutableListOf<JsonObject>()
            private lateinit var offer: JsonObject
            private lateinit var answer: JsonObject

            private fun add(message: JsonObject) {
                messages.add(JsonObject().apply {
                    addProperty("seq", messages.size + 1)
                    addProperty("receivedAtUtc", signalTime.toString())
                    addProperty("expiresAtUtc", signalTime.plusSeconds(90).toString())
                    add("envelope", SignalBox.seal(secret, channel, Wire.canonical(message)).toJson())
                })
            }

            @Synchronized override fun dispatch(request: RecordedRequest): MockResponse {
                val reply = MockResponse.Builder().addHeader("Pane-Relay-Boot", "one")
                check(request.target.startsWith("/v1/signal/channels/$channel/messages"))
                if (request.method == "POST") {
                    val box = SignalBoxEnvelope.parse(Wire.parse(request.body!!.toByteArray()).asJsonObject)
                    val signed = Wire.parse(SignalBox.open(secret, channel, box)).asJsonObject
                    val c = signed.content
                    DeviceIdentity.verify(repo.identity.spki, Wire.canonical(c), signed.string("signature").decodeUrl(64))
                    val kind = c.string("kind")
                    posts.add(kind)
                    add(signed)
                    val seq = messages.size
                    when (kind) {
                        "offer" -> {
                            offer = signed
                            answer = response(host, signed)
                            if (!hold) add(answer)
                        }
                        "candidate" -> {
                            check(peer.answered && c.string("candidate") == hostCandidate &&
                                c.string("offerDigest") == offer.digest() && c.string("answerDigest") == answer.digest())
                            add(response(host, offer, answer))
                        }
                        else -> check(kind == "endpoint_query")
                    }
                    return reply.code(201).body("""{"seq":$seq,"expiresAtUtc":"${signalTime.plusSeconds(90)}"}""").build()
                }
                if (announce && messages.isEmpty()) add(Rendezvous.signAnnounceForTest(
                    host, pc.id, repo.identity.id, "cone", emptyList(), signalTime))
                val after = request.target.substringAfter("after=").substringBefore('&').toInt()
                if (after > 0) check(request.headers["Pane-Relay-Boot"] == "one")
                polling.countDown()
                if (hold) reply.headersDelay(4, TimeUnit.SECONDS)
                return reply.body("""{"messages":${messages.drop(after)}}""").build()
            }
        }
    }

    @After fun cleanup() {
        models.clear()
        repo.revoke(pc.id)
        if (::peer.isInitialized) peer.close()
        relay.close()
        server.close()
        db.close()
    }

    private fun lease() = checkNotNull(repo.openSignalLease(pc.id))
    private suspend fun dial(timeout: Long = 5000) = P2pDialer(engine, store.signalReplay,
        now = { signalTime }, timeoutMs = timeout).dial(lease(), host.spki, origin, stuns)

    private fun tunnel(): P2pSession = P2pSession(lease()).also {
        peer = Peer(it)
        it.attach(peer)
        it.verify(report, setOf(pcFp))
    }

    private fun guard(target: RemoteTarget) = DirectPathGuard(target, permission).apply {
        changed { Evidence(networkHandle = 8L, internet = true, cellular = true,
            vpn = false, redirect = false, bindNetwork = { error("TCP dial escaped tunnel") }) }
    }

    private fun startServer(identity: DeviceIdentity = host) {
        bridge = true
        server.useHttps(serverTls(identity, repo.identity))
        server.requireClientAuth()
        server.start(loop, 0)
        server.serveMovie()
    }

    @Test fun encryptedMailboxThenPinnedMutualTlsHttp2AndLargeStreamOnOneTunnel() {
        startServer()
        val payload = "0123456789abcdef".repeat(20_000)
        val normal = server.dispatcher
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest) =
                if (request.target.startsWith("/v1/remote-desktop/stream"))
                    MockResponse.Builder().body(payload).build()
                else normal.dispatch(request)
        }
        val session = runBlocking { dial() }
        assertEquals(listOf("offer", "candidate"), posts)
        assertTrue(peer.sent.isEmpty())
        val guard = guard(RemoteTarget.p2p(session.remote))
        val epochs = mutableListOf<Long>()
        BusinessClient.connectP2p(repo, session, guard) { epochs.add(it) }.use { business ->
            val api = PaneLanApi(business)
            assertEquals(1, api.diagnostics().activeShares)
            api.borrowP2p().use { assertEquals("videos", it.shares().single().id) }
            api.evictIdleConnections()
            business.remoteStream("desktop", MediaCall()) { assertEquals(payload, it.readBytes().decodeToString()) }
            assertEquals(listOf(1L), epochs)
            repeat(3) {
                val request = checkNotNull(server.takeRequest(1, TimeUnit.SECONDS))
                val handshake = checkNotNull(request.handshake)
                assertEquals(TlsVersion.TLS_1_3, handshake.tlsVersion)
                assertEquals(repo.identity.pin, handshake.peerCertificates.single().publicKey.encoded.sha256().hex())
                assertEquals("wan,no-captive-portal", request.headers["Pane-Direct-Evidence"])
                assertEquals("192.0.2.4:4647", request.headers["Pane-Server-Endpoint"])
                assertEquals("10.2.3.4:4080", request.headers["Pane-Client-Endpoint"])
            }
            assertTrue(peer.sent.isNotEmpty())
            assertArrayEquals(host.spki, store.hostSpki(pc.id, host.pin))
            repo.revoke(pc.id)
            assertTrue(peer.closed)
            assertFalse(session.isAllowed())
            assertNull(store.hostSpki(pc.id, host.pin))
            assertThrows(IOException::class.java) { business.diagnostics() }
        }
    }

    @Test fun borrowedReaderStartsAtCurrentEpochAndDetectsLaterChanges() {
        startServer()
        val epoch = AtomicLong(1)
        val data = "read after invalidation".encodeToByteArray()
        val version = fileVersion(data.size.toLong())
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse {
                val reply = MockResponse.Builder().addHeader("Pane-Media-Cache-Epoch", epoch.get().toString())
                if (request.target == "/v1/diagnostics") return reply.body("""{"activeShares":1,"mdns":true}""").build()
                val envelope = Wire.parse(request.body!!.toByteArray()).asJsonObject
                val result = when (request.target) {
                    "/v1/files/stat" -> """{"kind":"entry","fileId":"grant","expiresAt":"2030-01-01T00:00:00Z","fileVersion":${version.canonical},"name":"film.mp4","isDirectory":false}"""
                    "/v1/media/original-range" -> """{"kind":"original_bytes","fileId":"grant","fileVersion":${version.canonical},"offset":"0","dataBase64Url":"${data.base64Url()}"}"""
                    else -> error("Unexpected route ${request.target}")
                }
                envelope.add("payload", Wire.parse(result.encodeToByteArray()))
                return reply.body(envelope.toString()).build()
            }
        }
        val session = tunnel()
        BusinessClient.connectP2p(repo, session, guard(RemoteTarget.p2p(session.remote))).use { owner ->
            owner.diagnostics()
            epoch.set(2)
            owner.diagnostics()
            assertEquals(1L, owner.mediaRevision)
            val updates = mutableListOf<Long>()
            val borrowed = owner.borrowP2p { updates += it }
            PaneLanApi(borrowed).use { reader ->
                assertEquals(0L, borrowed.mediaRevision)
                val item = Selection(reader.stat("videos", "film.mp4"), SharePath("videos", "film.mp4"))
                var bytes: ByteArray? = null
                runBlocking { reader.readOriginal(item, version.size) { bytes = it } }
                assertArrayEquals(data, bytes)
                epoch.set(3)
                owner.diagnostics()
                assertEquals(2L, owner.mediaRevision)
                assertEquals(1L, borrowed.mediaRevision)
                assertEquals(listOf(2L, 3L), updates)
                assertThrows(MediaVersionMismatchException::class.java) {
                    runBlocking { reader.readOriginal(item, version.size) { fail("Stale bytes delivered") } }
                }
            }
            owner.borrowP2p {}.use { assertEquals(0L, it.mediaRevision) }
        }
    }

    private fun boundaryDial(offset: Long, skew: Long, rotate: Boolean = false) {
        val start = signalTime.minusSeconds(signalTime.epochSecond % 300).plusSeconds(offset)
        val clock = AtomicReference(start)
        val current = channelAt(start)
        val active = channelAt(start.plusSeconds(skew))
        assertNotEquals(current, active)
        val offers = CopyOnWriteArrayList<Pair<String, JsonObject>>()
        val candidates = CopyOnWriteArrayList<String>()
        val polls = ConcurrentHashMap.newKeySet<String>()
        relay.dispatcher = object : Dispatcher() {
            private val boxes = mutableMapOf<String, MutableList<JsonObject>>()
            private lateinit var answer: JsonObject

            @Synchronized override fun dispatch(request: RecordedRequest): MockResponse {
                val id = request.target.substringAfter("/channels/").substringBefore("/messages")
                check(id == current || id == active)
                val messages = boxes.getOrPut(id) { mutableListOf() }
                fun add(signed: JsonObject) {
                    messages.add(JsonObject().apply {
                        addProperty("seq", messages.size + 1)
                        addProperty("receivedAtUtc", start.toString())
                        addProperty("expiresAtUtc", start.plusSeconds(90).toString())
                        add("envelope", SignalBox.seal(secret, id, Wire.canonical(signed)).toJson())
                    })
                }
                val reply = MockResponse.Builder().addHeader("Pane-Relay-Boot", "boundary")
                if (request.method == "POST") {
                    val box = SignalBoxEnvelope.parse(Wire.parse(request.body!!.toByteArray()).asJsonObject)
                    val signed = Wire.parse(SignalBox.open(secret, id, box)).asJsonObject
                    val c = signed.content
                    DeviceIdentity.verify(repo.identity.spki, Wire.canonical(c), signed.string("signature").decodeUrl(64))
                    add(signed)
                    val seq = messages.size
                    when (c.string("kind")) {
                        "offer" -> {
                            offers.add(id to signed)
                            // The PC only listens on its own bucket. In the rotation case
                            // it misses the early copy and starts listening after both polls.
                            if (id == active && (!rotate || clock.get() != start)) {
                                answer = response(host, signed)
                                add(answer)
                            }
                        }
                        "candidate" -> {
                            candidates.add(id)
                            check(peer.answered && id == active && c.string("answerDigest") == answer.digest())
                            add(response(host, offers.first().second, answer))
                        }
                        else -> error("Unexpected signal")
                    }
                    return reply.code(201).body("""{"seq":$seq,"expiresAtUtc":"${start.plusSeconds(90)}"}""").build()
                }
                check(request.headers["Pane-Relay-Boot"] == "boundary")
                val after = request.target.substringAfter("after=").substringBefore('&').toInt()
                polls.add(id)
                if (rotate && polls.size == 2) clock.set(start.plusSeconds(2))
                if (id == current) reply.headersDelay(2, TimeUnit.SECONDS)
                // Make both initial polls observable regardless of which POST raced ahead.
                val visible = if (polls.size == 2) messages.drop(after) else emptyList()
                return reply.body("""{"messages":$visible}""").build()
            }
        }
        runBlocking {
            P2pDialer(engine, store.signalReplay, now = clock::get, timeoutMs = 5000)
                .dial(lease(), host.spki, origin, stuns).use { assertTrue(it.isAllowed()) }
        }
        assertEquals(setOf(current, active), polls)
        assertEquals(1, offers.count { it.first == current })
        assertEquals(if (rotate) 2 else 1, offers.count { it.first == active })
        assertEquals(1, offers.map { it.second.digest() }.distinct().size)
        assertEquals(listOf(active), candidates)
    }

    @Test fun pcAlreadyInNextBucketReceivesOfferAndOwnsIce() = boundaryDial(299, 10)
    @Test fun pcStillInPreviousBucketReceivesOfferAndOwnsIce() = boundaryDial(5, -10)
    @Test fun rolloverWhileAwaitingAnswerRefreshesSameOfferOnNewBucket() = boundaryDial(299, 2, rotate = true)

    @Test fun mismatchedTlsLeafNeverReachesHttp() {
        startServer(DeviceIdentity.generate())
        val session = tunnel()
        BusinessClient.connectP2p(repo, session, guard(RemoteTarget.p2p(session.remote))).use { client ->
            assertThrows(HostKeyChangedException::class.java) { client.diagnostics() }
        }
        assertEquals(0, server.requestCount)
        assertTrue(peer.closed)
    }

    @Test fun failsClosedBeforeSendingForMissingCertificateOrEitherRelay() {
        for (bad in listOf(null, validPair.copy(remoteCertSha256 = phoneFp),
                validPair.copy(localCandidateType = "relay"), validPair.copy(remoteCandidateType = "relay"))) {
            report = bad
            store.signalReplay.forget(pc.id)
            assertThrows(IOException::class.java) { runBlocking { dial() } }
            assertTrue(peer.closed)
            assertTrue(peer.sent.isEmpty())
        }
    }

    @Test fun revocationCancelsBlockedPollImmediately() = runBlocking {
        hold = true
        val attempt = async(Dispatchers.IO) { runCatching { dial() } }
        assertTrue(polling.await(3, TimeUnit.SECONDS))
        repo.revoke(pc.id)
        assertTrue(withTimeout(1500) { attempt.await() }.isFailure)
        assertTrue(peer.closed)
        assertTrue(peer.sent.isEmpty())
        assertEquals(listOf("offer"), posts)
    }

    @Test fun negotiationTimeoutClosesPeer() {
        hold = true
        assertThrows(SocketTimeoutException::class.java) { runBlocking { dial(500) } }
        assertTrue(peer.closed)
    }

    @Test fun readTimeoutPartialReadsEofAndBothQueueBounds() {
        val socket = tunnel().socket()
        socket.soTimeout = 20
        assertThrows(SocketTimeoutException::class.java) { socket.getInputStream().read() }
        peer.events.onMessage(byteArrayOf(1, 2, 3))
        assertEquals(1, socket.getInputStream().read())
        assertArrayEquals(byteArrayOf(2, 3), socket.getInputStream().readNBytes(2))
        peer.events.onMessage(ByteArray(MAX_CHUNK + 1))
        assertTrue(socket.isClosed)
        assertEquals(-1, socket.getInputStream().read())
        val second = tunnel().socket()
        repeat(128) { peer.events.onMessage(ByteArray(MAX_CHUNK)) }
        assertFalse(second.isClosed)
        peer.events.onMessage(byteArrayOf(1))
        assertTrue(second.isClosed)
        assertTrue(peer.closed)
    }

    @Test fun writerResumesOnlyAtLowWaterAndCloseWakesBothDirections() = runBlocking {
        val socket = tunnel().socket()
        val output = socket.getOutputStream()
        val writer = async(Dispatchers.IO) { output.write(ByteArray(300_000)) }
        assertTrue(peer.blocked.await(1, TimeUnit.SECONDS))
        assertEquals(16, peer.sent.size)
        peer.buffered.set(80 * 1024)
        peer.events.onBufferedAmountChange()
        delay(50)
        assertFalse(writer.isCompleted)
        peer.buffered.set(64 * 1024)
        peer.events.onBufferedAmountChange()
        withTimeout(1000) { writer.await() }
        assertEquals(300_000, peer.sent.sumOf { it.size })
        val reader = async(Dispatchers.IO) { socket.getInputStream().read() }
        peer.buffered.set(256 * 1024)
        val blocked = async(Dispatchers.IO) { runCatching { output.write(1) } }
        delay(50)
        socket.close()
        socket.close()
        assertEquals(-1, withTimeout(1000) { reader.await() })
        assertTrue(withTimeout(1000) { blocked.await() }.exceptionOrNull() is SocketException)
    }

    @Test fun stunValidationRejectsTurnAndInvalidHostsWithoutResolution() {
        assertEquals(listOf("stun:example.org:3478", "stun:[2001:db8::1]:80"),
            StunServerValidation.uris(listOf("example.org:3478", "stun:[2001:db8::1]:80")))
        for (value in listOf("turn:host:3478", "turns:host:5349", "stuns:host:80", "host:80?transport=tcp",
                "host", "a:0", "a:65536", "0.0.0.0:80", "[::]:80", "[fe80::1%1]:80", "[ff00::1]:80",
                "224.0.0.1:80", "999.0.0.1:80", "*.com:80", "turn:80", "a..b:123")) {
            assertThrows(value, IllegalArgumentException::class.java) { StunServerValidation.uris(listOf(value)) }
        }
        assertThrows(IllegalArgumentException::class.java) { StunServerValidation.uris(List(5) { stuns.first() }) }
    }

    @Test fun statsFollowOnlySelectedPairAndReferencedRemoteCertificate() {
        fun stat(id: String, type: String, vararg fields: Pair<String, Any>) = id to RTCStats(0, type, id, mapOf(*fields))
        val stats = mutableMapOf(
            stat("transport", "transport", "remoteCertificateId" to "pc", "selectedCandidatePairId" to "selected"),
            stat("pc", "certificate", "fingerprintAlgorithm" to "SHA-256",
                "fingerprint" to fingerprint(pcFp).substringAfter(' ')),
            stat("selected", "candidate-pair", "state" to "succeeded", "localCandidateId" to "l",
                "remoteCandidateId" to "r", "currentRoundTripTime" to 0.018),
            stat("l", "local-candidate", "address" to "10.2.3.4", "port" to 4080, "candidateType" to "host"),
            stat("r", "remote-candidate", "ip" to "192.0.2.4", "port" to 4647L, "candidateType" to "srflx")
        )
        assertEquals(validPair, readTransport(stats))
        stats["r"] = stat("r", "remote-candidate", "port" to 4647, "candidateType" to "relay").second
        assertNull(readTransport(stats))
        assertNull(readTransport(stats - "pc"))
    }

    private fun await(done: () -> Boolean) {
        repeat(1200) {
            shadowOf(Looper.getMainLooper()).idleFor(Duration.ofMillis(50))
            if (done()) return
            Thread.sleep(8)
        }
        fail("Operation did not settle")
    }

    @Test fun savedLanAndWanTimeoutThenVerifiedAnnouncementEnablesP2pAndLossRetiresIt() {
        startServer()
        announce = true
        store.learn(pc.id, RemoteAccessInfo(enabled = true, customEndpoint = "wan.example.org:44771",
            signalUrl = origin, stunServers = stuns))
        val attempted = mutableListOf<TransportPathMode>()
        lateinit var path: DirectPathGuard
        val factory = viewModelFactory {
            initializer {
                LanViewModel(app, permission, { repo }, { NetworkAvailability(true, true, false, 8L) },
                    observeRemote = { target, _ ->
                        attempted.add(target.mode)
                        if (target.mode != TransportPathMode.P2P_DIRECT) throw SocketTimeoutException()
                        path = guard(target)
                        object : MonitoredPath {
                            override val guard = path
                            override fun close() = guard.close()
                        }
                    }, observePath = { _, _ ->
                        attempted.add(TransportPathMode.LAN)
                        throw SocketTimeoutException()
                    }).apply {
                    epochClock = { signalTime }
                    p2pEngine = engine
                    subnetSweep = LanSubnetSweep(permission, { emptyList() })
                }
            }
        }
        val vm = ViewModelProvider.create(models, factory)[LanViewModel::class]
        await { vm.state.computers.isNotEmpty() }
        assertNull(store.hostSpki(pc.id, host.pin))
        vm.connect(pc, "", useSaved = true)
        await { !vm.state.busy }
        assertEquals(listOf(TransportPathMode.LAN, TransportPathMode.WAN_IPV4, TransportPathMode.P2P_DIRECT), attempted)
        assertTrue(vm.state.toString(), vm.state.available)
        assertEquals(TransportPathMode.P2P_DIRECT, vm.state.pathMode)
        assertEquals(18L, vm.state.diagnostics?.rttMs)
        assertEquals("videos", vm.state.shares.single().id)
        assertArrayEquals(host.spki, store.hostSpki(pc.id, host.pin))
        path.pause()
        await { !vm.state.available }
        assertTrue(peer.closed)
    }

    @Test fun failedPunchPrioritizesNatDiagnosisOverStaleAddressEvidence() {
        val evidence = ConnectEvidence().apply { p2pTried = true; signalQueried = true }
        val network = NetworkAvailability(false, true, false, 8L)
        assertEquals(ConnectDiagnosis.P2P_FAILED, evidence.diagnose(network, false, false))
        assertEquals(ConnectDiagnosis.SYMMETRIC_NAT, evidence.diagnose(network, true, false))
    }
}
