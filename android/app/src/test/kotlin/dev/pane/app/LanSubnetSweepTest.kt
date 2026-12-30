package dev.pane.app

import dev.pane.app.lan.*
import dev.pane.app.netguard.Prefix
import dev.pane.app.security.DeviceIdentity
import kotlinx.coroutines.*
import mockwebserver3.MockWebServer
import org.junit.Assert.*
import org.junit.Test
import java.net.*
import java.util.concurrent.ConcurrentLinkedQueue
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit

internal fun testSweepLink(ip: String, bits: Int, bind: (Socket) -> Unit = {}) =
    SweepLink(listOf(Prefix(InetAddress.getByName(ip), bits)), bind) { AutoCloseable {} }

/** The production planner and pin checks run unchanged. Only TCP destinations are mapped to loopback. */
internal class SweepTestSocket(private val portFor: (String) -> Int) : Socket(Proxy.NO_PROXY) {
    override fun connect(endpoint: SocketAddress, timeout: Int) {
        assertEquals(250, timeout)
        val port = portFor((endpoint as InetSocketAddress).address.hostAddress!!)
        super.connect(InetSocketAddress(InetAddress.getByName("127.0.0.1"), port), timeout)
    }
}

class LanSubnetSweepTest {
    private val legacy = LocalNetworkPermissionController(36) { false }
    private val phone by lazy { DeviceIdentity.generate() }
    private val host by lazy { DeviceIdentity.generate() }
    private val previous = Endpoint.parse("192.168.8.103:51000")
    private val local = testSweepLink("192.168.8.98", 29)

    @Test fun nearestDhcpNeighborsFirstExcludingFailedAndAllLocalAddresses() {
        val links = listOf(testSweepLink("192.168.8.120", 24), testSweepLink("192.168.8.121", 24))
        val peers = sweepPlan(links, previous)!!.second
        val octets = peers.map { it.address.address.last().toInt() and 255 }
        assertEquals(listOf(102, 104, 101, 105, 100, 106), octets.take(6))
        assertEquals((1..254).toSet() - setOf(103, 120, 121), octets.toSet())
        assertEquals(251, peers.size)
        assertTrue(peers.all { it.port == 51000 })
    }

    @Test fun smallerPrefixesExcludeTheActualNetworkAndBroadcastAndDoNotReachOtherBlocks() {
        val peers = sweepPlan(listOf(local), previous)!!.second
        assertEquals(setOf(97, 99, 100, 101, 102), peers.map { it.address.address.last().toInt() }.toSet())
        assertNull(sweepPlan(listOf(testSweepLink("192.168.8.102", 31)), previous))
        assertNull(sweepPlan(listOf("127.0.0.1", "169.254.2.1", "8.8.8.8", "fd00::1")
            .map { testSweepLink(it, 24) }, previous))
    }

    @Test fun onlyAnOnLinkSavedAddressMayMoveTheSearchToAnother24() {
        val link = testSweepLink("192.168.10.20", 22)
        val peers = sweepPlan(listOf(testSweepLink("10.0.0.1", 16), link), previous)!!
        assertSame(link, peers.first)
        assertEquals(253, peers.second.size)
        assertEquals("192.168.8.102:51000", peers.second.first().authority())
        assertTrue(peers.second.all { it.authority().startsWith("192.168.8.") && it != previous })
        val outside = sweepPlan(listOf(link), Endpoint.parse("192.168.12.103:44771"))!!.second
        assertTrue(outside.all { it.authority().startsWith("192.168.10.") })
        assertEquals("192.168.10.19:44771", outside.first().authority())
        assertTrue(outside.take(24).any { it.authority() == "192.168.10.2:44771" })
        assertTrue(outside.size <= 254)
    }

    @Test fun absentOrPickerOnlyPermissionNeverInspectsLinksOrOpensSockets() = runBlocking {
        val permission = LocalNetworkPermissionController(37) { false }
        val sweep = LanSubnetSweep(permission, { error("Inspected networks") }) { error("Opened socket") }
        suspend fun blocked(expected: LanPermission) {
            assertEquals(expected, permission.state)
            assertEquals(SweepResult(), sweep.find(previous, phone, host.pin))
        }
        blocked(LanPermission.UNKNOWN)
        permission.refresh()
        blocked(LanPermission.PROMPT_REQUIRED)
        permission.result(false, true)
        blocked(LanPermission.DENIED)
        permission.result(false, false)
        blocked(LanPermission.PERMANENTLY_DENIED)
        permission.revoked()
        blocked(LanPermission.REVOKED_AT_RUNTIME)
        val fields = mapOf("v" to "1", "id" to "pc", "fp" to host.pin.take(16),
            "pair" to "44772", "mtls" to "51000").mapValues { it.value.toByteArray() }
        permission.picked(DiscoveryHint.parse(PANE_NSD, previous.address, previous.port, fields), 7)
        assertEquals(LanGrant.PICKER, permission.grant(previous))
        blocked(LanPermission.SYSTEM_PICKER_GRANTED)
    }

    private fun server(identity: DeviceIdentity) = MockWebServer().apply {
        useHttps(serverTls(identity, phone))
        requireClientAuth()
        start(InetAddress.getByName("127.0.0.1"), 0)
    }

    @Test fun wrongPinIsSkippedAndLaterVerifiedPeerCancelsBlockedSibling() = runBlocking {
        val sockets = ConcurrentLinkedQueue<Socket>()
        val wrongClosed = CountDownLatch(1)
        val blocked = CountDownLatch(1)
        val cancelled = CountDownLatch(1)
        val permission = LocalNetworkPermissionController(37) { true }.apply { refresh() }
        val link = testSweepLink("192.168.8.98", 29) { sockets.add(it) }
        server(DeviceIdentity.generate()).use { wrong ->
            server(host).use { right ->
                val sweep = LanSubnetSweep(permission, { listOf(link) }) {
                    object : Socket(Proxy.NO_PROXY) {
                        private var ip = ""
                        override fun connect(endpoint: SocketAddress, timeout: Int) {
                            assertTrue(this in sockets)
                            assertEquals(250, timeout)
                            assertEquals(previous.port, (endpoint as InetSocketAddress).port)
                            ip = endpoint.address.hostAddress!!
                            val serverPort = when (ip) {
                                "192.168.8.102" -> wrong.port
                                "192.168.8.100" -> {
                                    assertTrue(wrongClosed.await(3, TimeUnit.SECONDS))
                                    assertTrue(blocked.await(1, TimeUnit.SECONDS))
                                    right.port
                                }
                                "192.168.8.101" -> {
                                    blocked.countDown()
                                    assertTrue(cancelled.await(5, TimeUnit.SECONDS))
                                    throw SocketException("Closed")
                                }
                                else -> throw SocketTimeoutException()
                            }
                            super.connect(InetSocketAddress("127.0.0.1", serverPort), timeout)
                        }
                        override fun close() {
                            super.close()
                            if (ip == "192.168.8.102") wrongClosed.countDown()
                            if (ip == "192.168.8.101") cancelled.countDown()
                        }
                    }
                }
                assertEquals(Endpoint.parse("192.168.8.100:51000"), sweep.find(previous, phone, host.pin).endpoint)
                assertEquals(0L, cancelled.count)
                assertTrue(sockets.all { it.isClosed })
                assertEquals(0, wrong.requestCount + right.requestCount)
            }
        }
    }

    @Test fun wrongPinAloneDoesNotProduceAMatch() = runBlocking {
        server(DeviceIdentity.generate()).use { other ->
            val sweep = LanSubnetSweep(legacy, { listOf(local) }) { SweepTestSocket { other.port } }
            assertEquals(SweepResult(exhausted = true), sweep.find(previous, phone, host.pin))
            assertEquals(0, other.requestCount)
        }
    }

    @Test fun aMatchingServerKeyStillRequiresH2AndClientAuthentication() = runBlocking {
        for (noClientAuth in listOf(true, false)) {
            MockWebServer().use { peer ->
                peer.useHttps(serverTls(host, phone))
                if (!noClientAuth) {
                    peer.requireClientAuth()
                    peer.protocols = listOf(okhttp3.Protocol.HTTP_1_1)
                }
                peer.start(InetAddress.getByName("127.0.0.1"), 0)
                val sweep = LanSubnetSweep(legacy, { listOf(local) }) { SweepTestSocket { peer.port } }
                assertEquals(SweepResult(exhausted = true), sweep.find(previous, phone, host.pin))
                assertEquals(0, peer.requestCount)
            }
        }
    }

    @Test fun nonTlsAndHangingListenersCannotMatchOrLeakSockets() = runBlocking {
        val sockets = ConcurrentLinkedQueue<Socket>()
        ServerSocket(0, 5, InetAddress.getByName("127.0.0.1")).use { listener ->
            val garbage = launch(Dispatchers.IO) {
                listener.accept().use { it.getOutputStream().write("garbage".toByteArray()) }
            }
            val sweep = LanSubnetSweep(legacy, { listOf(local) }) {
                SweepTestSocket { listener.localPort }.also { sockets.add(it) }
            }
            assertEquals(SweepResult(exhausted = true), sweep.find(previous, phone, host.pin))
            garbage.join()
            assertEquals(5, sockets.size)
            assertTrue(sockets.all { it.isClosed })
        }
    }

    @Test fun losingPermissionNetworkOrParentImmediatelyClosesAllBoundSockets() = runBlocking {
        for (loss in listOf("permission", "network", "parent")) {
            val permission = LocalNetworkPermissionController(37) { true }.apply { refresh() }
            val opened = ConcurrentLinkedQueue<Socket>()
            val ready = CompletableDeferred<Unit>()
            lateinit var lost: () -> Unit
            var unregistered = false
            val link = SweepLink(listOf(Prefix(InetAddress.getByName("192.168.8.98"), 24)), {}) {
                lost = it
                AutoCloseable { unregistered = true }
            }
            val sweep = LanSubnetSweep(permission, { listOf(link) }) {
                object : Socket() {
                    private val closed = CountDownLatch(1)
                    override fun connect(endpoint: SocketAddress, timeout: Int) {
                        if (opened.size == 24) ready.complete(Unit)
                        assertTrue(closed.await(5, TimeUnit.SECONDS))
                        throw SocketException("Closed")
                    }
                    override fun close() {
                        super.close()
                        closed.countDown()
                    }
                }.also { opened.add(it) }
            }
            val job = async { sweep.find(previous, phone, host.pin) }
            withTimeout(3000) { ready.await() }
            when (loss) {
                "permission" -> permission.revoked()
                "network" -> lost()
                else -> job.cancel()
            }
            withTimeout(1000) { job.join() }
            if (!job.isCancelled) assertEquals(SweepResult(), job.await())
            assertTrue(unregistered)
            assertEquals(24, opened.size)
            assertTrue(opened.all { it.isClosed })
        }
    }
}
