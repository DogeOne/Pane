@file:Suppress("DEPRECATION")

package dev.pane.app

import android.app.Application
import android.content.SharedPreferences
import android.net.ConnectivityManager
import android.net.LinkAddress
import android.net.LinkProperties
import android.net.Network
import android.net.NetworkCapabilities.*
import android.net.NetworkInfo
import android.os.Looper
import androidx.lifecycle.ViewModelProvider
import androidx.lifecycle.ViewModelStore
import androidx.lifecycle.viewmodel.initializer
import androidx.lifecycle.viewmodel.viewModelFactory
import androidx.room.Room
import dev.pane.app.api.AdvertisedRemoteEndpoint
import dev.pane.app.api.RemoteAccessInfo
import dev.pane.app.data.PaneDatabase
import dev.pane.app.data.PaneRepository
import dev.pane.app.data.RemoteAddresses
import dev.pane.app.data.RemoteEndpointStore
import dev.pane.app.lan.LocalNetworkPermissionController
import dev.pane.app.lan.RemoteTarget
import dev.pane.app.lan.TransportPathMode
import dev.pane.app.lan.hardwareLans
import dev.pane.app.netguard.*
import dev.pane.app.netguard.DirectPathState.*
import dev.pane.app.protocol.*
import dev.pane.app.security.DeviceIdentity
import dev.pane.app.transport.SignalMailboxClient
import dev.pane.app.transport.RelayCursors
import dev.pane.app.transport.RelayThrottled
import dev.pane.app.transport.SignalBoxBatch
import dev.pane.app.transport.SignalReceipt
import dev.pane.app.ui.Computer
import dev.pane.app.ui.ConnectDiagnosis
import dev.pane.app.ui.LanViewModel
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.delay
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeout
import mockwebserver3.Dispatcher
import mockwebserver3.MockResponse
import mockwebserver3.MockWebServer
import mockwebserver3.RecordedRequest
import okhttp3.TlsVersion
import org.junit.Assert.*
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.RobolectricTestRunner
import org.robolectric.RuntimeEnvironment
import org.robolectric.Shadows.shadowOf
import org.robolectric.annotation.Config
import org.robolectric.annotation.ConscryptMode
import org.robolectric.shadows.ShadowNetwork
import org.robolectric.shadows.ShadowNetworkCapabilities
import org.robolectric.shadows.ShadowNetworkInfo
import java.io.Closeable
import java.io.IOException
import java.net.InetAddress
import java.net.Socket
import java.net.SocketTimeoutException
import java.time.Duration
import java.time.Instant
import java.util.concurrent.CopyOnWriteArrayList
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicInteger

@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35], shadows = [ServerSocketShadow::class])
@ConscryptMode(ConscryptMode.Mode.OFF)
class T33SignalAndVpnTest {
    private val app = RuntimeEnvironment.getApplication()
    private val main get() = shadowOf(Looper.getMainLooper())
    private val denied = LocalNetworkPermissionController(37) { false }.apply { refresh() }

    private fun linkAddress(ip: String, prefixLen: Int): LinkAddress {
        val ctor = LinkAddress::class.java.getDeclaredConstructor(InetAddress::class.java, Int::class.javaPrimitiveType)
        ctor.isAccessible = true
        return ctor.newInstance(InetAddress.getByName(ip), prefixLen)
    }

    @Test fun phoneVpnCoexistsWithPhysicalCellularDirectWanAndStillRejectsCaptivePortal() {
        val cm = checkNotNull(app.getSystemService(ConnectivityManager::class.java))
        val shadowCm = shadowOf(cm)
        shadowCm.clearAllNetworks()

        @Suppress("DEPRECATION")
        val vpnInfo = ShadowNetworkInfo.newInstance(
            NetworkInfo.DetailedState.CONNECTED, ConnectivityManager.TYPE_VPN, 0, true, NetworkInfo.State.CONNECTED
        )
        @Suppress("DEPRECATION")
        shadowCm.setActiveNetworkInfo(vpnInfo)
        val vpnNet = checkNotNull(cm.activeNetwork)
        val vpnCaps = ShadowNetworkCapabilities.newInstance().also {
            shadowOf(it).addTransportType(TRANSPORT_VPN)
            shadowOf(it).removeCapability(NET_CAPABILITY_NOT_VPN)
            shadowOf(it).addCapability(NET_CAPABILITY_INTERNET)
        }
        val cellNet = ShadowNetwork.newInstance(202)
        val cellCaps = ShadowNetworkCapabilities.newInstance().also {
            shadowOf(it).addTransportType(TRANSPORT_CELLULAR)
            shadowOf(it).addCapability(NET_CAPABILITY_INTERNET)
            shadowOf(it).addCapability(NET_CAPABILITY_NOT_VPN)
            shadowOf(it).addCapability(NET_CAPABILITY_VALIDATED)
        }
        val cellLinks = LinkProperties().apply {
            interfaceName = "rmnet0"
            setLinkAddresses(listOf(linkAddress("2408:8207:1234::5", 64)))
        }
        @Suppress("DEPRECATION")
        val cellInfo = ShadowNetworkInfo.newInstance(
            NetworkInfo.DetailedState.CONNECTED, ConnectivityManager.TYPE_MOBILE, 0, true, NetworkInfo.State.CONNECTED
        )
        shadowCm.addNetwork(vpnNet, vpnInfo)
        shadowCm.setNetworkCapabilities(vpnNet, vpnCaps)
        shadowCm.setLinkProperties(vpnNet, LinkProperties().apply {
            setLinkAddresses(listOf(linkAddress("2408::1", 64), linkAddress("10.4.0.1", 24)))
        })
        shadowCm.addNetwork(cellNet, cellInfo)
        shadowCm.setNetworkCapabilities(cellNet, cellCaps)
        shadowCm.setLinkProperties(cellNet, cellLinks)
        shadowCm.setDefaultNetworkActive(true)
        assertEquals(vpnNet, cm.activeNetwork)

        val avail = networkAvailability(app)
        assertTrue("Physical 5G under VPN must report wan=true", avail.wan)
        assertTrue("Active VPN must report overlay=true", avail.overlay)
        assertTrue(avail.overlayActive)
        assertTrue(avail.hasGlobalIpv6)
        assertFalse(avail.lan)
        assertTrue(hardwareLans(app).isEmpty())

        for ((authority, expectedState) in listOf(
            "[2408:8207::1]:44771" to VERIFIED_WAN_IPV6,
            "203.0.113.9:44771" to VERIFIED_WAN_IPV4
        )) {
            var boundNetwork: Network? = null
            AndroidPathMonitor(
                app, RemoteTarget.parse(authority), denied,
                bindSocket = { net, _ -> boundNetwork = net }
            ).use { monitor ->
                assertEquals(expectedState, monitor.guard.state)
                val path = monitor.guard.requirePath()
                assertEquals(cellNet.networkHandle, path.networkHandle)
                Socket().use { checkNotNull(path.bindNetwork).invoke(it) }
                assertSame("Direct WAN must bind to underlying physical 5G network", cellNet, boundNetwork)

                // Unrelated VPN callback events must NOT pause the bound physical cellular path.
                val callbacks = shadowCm.networkCallbacks.toList()
                assertEquals(2, callbacks.size)
                callbacks.forEach { it.onAvailable(vpnNet); it.onCapabilitiesChanged(vpnNet, vpnCaps) }
                main.idle()
                assertSame(path, monitor.guard.requirePath(path))

                // Captive portal on physical cellular STILL fails closed with PAUSED_PROXY_OR_REDIRECT_RISK.
                shadowOf(cellCaps).addCapability(NET_CAPABILITY_CAPTIVE_PORTAL)
                assertFalse(networkAvailability(app).hasGlobalIpv6)
                callbacks.first().onCapabilitiesChanged(cellNet, cellCaps)
                assertEquals(PAUSED_PROXY_OR_REDIRECT_RISK, monitor.guard.state)
                assertThrows(IOException::class.java) { monitor.guard.requirePath() }
                main.idle()
                assertEquals(PAUSED_PROXY_OR_REDIRECT_RISK, monitor.guard.state)

                shadowOf(cellCaps).removeCapability(NET_CAPABILITY_CAPTIVE_PORTAL)
                callbacks.first().onCapabilitiesChanged(cellNet, cellCaps)
                main.idle()
                assertEquals(expectedState, monitor.guard.state)
            }
        }

        // Overlay target keeps system/VPN routing (bindNetwork == null).
        AndroidPathMonitor(app, RemoteTarget.parse("100.64.0.1:44771"), denied).use { monitor ->
            assertEquals(VERIFIED_OVERLAY, monitor.guard.state)
            assertNull(monitor.guard.requirePath().bindNetwork)
        }
        shadowCm.setLinkProperties(cellNet, LinkProperties().apply {
            setLinkAddresses(listOf("fe80::1", "fd00::1", "fd7a:115c:a1e0::2", "::1").map { linkAddress(it, 64) })
        })
        assertFalse(networkAvailability(app).hasGlobalIpv6)
    }

    @Test fun sweepLinkWatchesTheChosenHardwareOnlyAndStopsOnAddressChangeOrLoss() {
        val cm = checkNotNull(app.getSystemService(ConnectivityManager::class.java))
        val manager = shadowOf(cm)
        manager.clearAllNetworks()
        val wifi = ShadowNetwork.newInstance(221)
        manager.addNetwork(wifi, ShadowNetworkInfo.newInstance(
            NetworkInfo.DetailedState.CONNECTED, ConnectivityManager.TYPE_WIFI, 0, true, NetworkInfo.State.CONNECTED))
        val caps = ShadowNetworkCapabilities.newInstance().also {
            shadowOf(it).addTransportType(TRANSPORT_WIFI)
            shadowOf(it).addCapability(NET_CAPABILITY_NOT_VPN)
        }
        manager.setNetworkCapabilities(wifi, caps)
        val properties = LinkProperties().apply { setLinkAddresses(listOf(linkAddress("192.168.7.45", 22))) }
        manager.setLinkProperties(wifi, properties)
        val link = hardwareLans(app).single()
        assertEquals(listOf(Prefix(InetAddress.getByName("192.168.7.45"), 22)), link.prefixes)
        var stops = 0
        link.watchLoss { stops++ }.use {
            val callback = manager.networkCallbacks.single()
            callback.onLost(ShadowNetwork.newInstance(321))
            callback.onLinkPropertiesChanged(wifi, properties)
            assertEquals(0, stops)
            callback.onLinkPropertiesChanged(wifi, LinkProperties())
            callback.onLost(wifi)
            shadowOf(caps).addCapability(NET_CAPABILITY_CAPTIVE_PORTAL)
            callback.onCapabilitiesChanged(wifi, caps)
            assertEquals(3, stops)
            assertTrue(hardwareLans(app).isEmpty())
        }
        assertTrue(manager.networkCallbacks.isEmpty())
    }

    @Test fun wanIpv6PrefersPhysicalNetworkWithGlobalIpv6OverIpv4OnlyWifi() {
        val cm = checkNotNull(app.getSystemService(ConnectivityManager::class.java))
        val shadowCm = shadowOf(cm)
        shadowCm.clearAllNetworks()

        @Suppress("DEPRECATION")
        val vpnInfo = ShadowNetworkInfo.newInstance(
            NetworkInfo.DetailedState.CONNECTED, ConnectivityManager.TYPE_VPN, 0, true, NetworkInfo.State.CONNECTED
        )
        @Suppress("DEPRECATION")
        shadowCm.setActiveNetworkInfo(vpnInfo)
        val vpnNet = checkNotNull(cm.activeNetwork)
        val vpnCaps = ShadowNetworkCapabilities.newInstance().also {
            shadowOf(it).addTransportType(TRANSPORT_VPN)
            shadowOf(it).removeCapability(NET_CAPABILITY_NOT_VPN)
        }
        val wifiV4 = ShadowNetwork.newInstance(202)
        val wifiCaps = ShadowNetworkCapabilities.newInstance().also {
            shadowOf(it).addTransportType(TRANSPORT_WIFI)
            shadowOf(it).addCapability(NET_CAPABILITY_INTERNET)
            shadowOf(it).addCapability(NET_CAPABILITY_NOT_VPN)
            shadowOf(it).addCapability(NET_CAPABILITY_VALIDATED)
        }
        val wifiLinks = LinkProperties().apply {
            interfaceName = "wlan0"
            setLinkAddresses(listOf(linkAddress("192.168.1.50", 24)))
        }
        val cellV6 = ShadowNetwork.newInstance(303)
        val cellCaps = ShadowNetworkCapabilities.newInstance().also {
            shadowOf(it).addTransportType(TRANSPORT_CELLULAR)
            shadowOf(it).addCapability(NET_CAPABILITY_INTERNET)
            shadowOf(it).addCapability(NET_CAPABILITY_NOT_VPN)
            shadowOf(it).addCapability(NET_CAPABILITY_VALIDATED)
        }
        val cellLinks = LinkProperties().apply {
            interfaceName = "rmnet0"
            setLinkAddresses(listOf(linkAddress("2408:8207:abcd::9", 64)))
        }
        @Suppress("DEPRECATION")
        val wifiInfo = ShadowNetworkInfo.newInstance(
            NetworkInfo.DetailedState.CONNECTED, ConnectivityManager.TYPE_WIFI, 0, true, NetworkInfo.State.CONNECTED
        )
        @Suppress("DEPRECATION")
        val cellInfo = ShadowNetworkInfo.newInstance(
            NetworkInfo.DetailedState.CONNECTED, ConnectivityManager.TYPE_MOBILE, 0, true, NetworkInfo.State.CONNECTED
        )
        shadowCm.addNetwork(vpnNet, vpnInfo)
        shadowCm.setNetworkCapabilities(vpnNet, vpnCaps)
        shadowCm.addNetwork(wifiV4, wifiInfo)
        shadowCm.setNetworkCapabilities(wifiV4, wifiCaps)
        shadowCm.setLinkProperties(wifiV4, wifiLinks)
        shadowCm.addNetwork(cellV6, cellInfo)
        shadowCm.setNetworkCapabilities(cellV6, cellCaps)
        shadowCm.setLinkProperties(cellV6, cellLinks)
        assertEquals(vpnNet, cm.activeNetwork)

        AndroidPathMonitor(app, RemoteTarget.parse("[2408:8207::1]:44771"), denied).use { monitor ->
            assertEquals(VERIFIED_WAN_IPV6, monitor.guard.state)
            assertEquals(cellV6.networkHandle, monitor.guard.requirePath().networkHandle)
        }
    }

    @Test fun remoteEndpointStoreSyncsValidatesAndForgetsSignalAndNatState() {
        val prefs = app.getSharedPreferences("t33_store_test", 0)
        prefs.edit().clear().commit()
        val store = RemoteEndpointStore(prefs)

        store.learn("pc", RemoteAccessInfo(
            enabled = true,
            allowOverlay = true,
            port = 44771,
            endpoints = listOf(AdvertisedRemoteEndpoint("2408::1", "ipv6_direct", 44771, "IPv6")),
            signalUrl = "https://signal.example.com/",
            stunServers = listOf("stun.l.google.com:19302"),
            natType = "ipv6_direct",
            signalConnected = true
        ))
        val synced = store.read("pc")
        assertEquals("https://signal.example.com", synced.syncedSignalUrl)
        assertEquals("https://signal.example.com", synced.effectiveSignalUrl)
        assertEquals(listOf("stun.l.google.com:19302"), synced.stunServers)
        assertEquals("ipv6_direct", synced.natType)
        assertTrue(synced.signalConnected)

        // Manual signal URL overrides synced signal URL and survives PC disabling remote access.
        assertThrows(IllegalArgumentException::class.java) { store.setManualSignalUrl("pc", "http://evil.example.com") }
        store.setManualSignalUrl("pc", "https://custom-signal.example.com:8443/")
        assertEquals("https://custom-signal.example.com:8443", store.read("pc").effectiveSignalUrl)

        store.learn("pc", RemoteAccessInfo(enabled = false))
        val afterDisable = store.read("pc")
        assertEquals("", afterDisable.syncedSignalUrl)
        assertEquals("https://custom-signal.example.com:8443", afterDisable.manualSignalUrl)
        assertEquals("https://custom-signal.example.com:8443", afterDisable.effectiveSignalUrl)
        assertEquals("unknown", afterDisable.natType)
        assertFalse(afterDisable.signalConnected)

        // applyRendezvous persists verified endpoints + natType and records per-origin signalConnected.
        val t1 = Instant.parse("2027-01-15T08:00:00Z")
        val applied = store.applyRendezvous(
            "pc", t1, "cone",
            listOf(RendezvousEndpoint("[2408::2]:44771", "ipv6_direct"), RendezvousEndpoint("100.64.1.1:44771", "overlay_direct")),
            allowOverlay = false,
            signalOrigin = "https://custom-signal.example.com:8443"
        )
        assertTrue(applied.applied)
        assertEquals(listOf("[2408::2]:44771"), applied.targets.map { it.authority() })
        assertEquals("cone", store.read("pc").natType)
        assertTrue(store.read("pc").signalConnected)

        // M5: Changing or clearing signalUrl invalidates per-origin signalConnected.
        store.setManualSignalUrl("pc", "https://other-signal.example.com")
        assertFalse(store.read("pc").signalConnected)
        store.setManualSignalUrl("pc", "")
        assertEquals("", store.read("pc").effectiveSignalUrl)
        assertFalse(store.read("pc").signalConnected)

        // Record a replay nonce, then forget() clears EVERYTHING cleanly.
        val nowMs = t1.toEpochMilli()
        assertTrue(store.replayCache.recordIfFresh("pc", "nonce1", nowMs, nowMs + 60_000L))
        assertFalse(store.replayCache.recordIfFresh("pc", "nonce1", nowMs, nowMs + 60_000L))
        store.forget("pc")
        assertEquals(RemoteAddresses(), store.read("pc"))
        assertTrue(store.replayCache.recordIfFresh("pc", "nonce1", nowMs, nowMs + 60_000L))
    }

    @Test fun wanIpv6RanksGlobalIpv6CellularAheadOfDefaultIpv4OnlyWifiAndPreservesBoundStability() {
        val cm = checkNotNull(app.getSystemService(ConnectivityManager::class.java))
        val shadowCm = shadowOf(cm)
        shadowCm.clearAllNetworks()

        val wifiInfo = ShadowNetworkInfo.newInstance(
            NetworkInfo.DetailedState.CONNECTED, ConnectivityManager.TYPE_WIFI, 0, true, NetworkInfo.State.CONNECTED
        )
        shadowCm.setActiveNetworkInfo(wifiInfo)
        val wifiV4 = checkNotNull(cm.activeNetwork)
        val wifiCaps = ShadowNetworkCapabilities.newInstance().also {
            shadowOf(it).addTransportType(TRANSPORT_WIFI)
            shadowOf(it).addCapability(NET_CAPABILITY_INTERNET)
            shadowOf(it).addCapability(NET_CAPABILITY_NOT_VPN)
            shadowOf(it).addCapability(NET_CAPABILITY_VALIDATED)
        }
        val wifiLinks = LinkProperties().apply {
            interfaceName = "wlan0"
            setLinkAddresses(listOf(linkAddress("192.168.1.50", 24)))
        }

        val cellV6 = ShadowNetwork.newInstance(303)
        val cellInfo = ShadowNetworkInfo.newInstance(
            NetworkInfo.DetailedState.CONNECTED, ConnectivityManager.TYPE_MOBILE, 0, true, NetworkInfo.State.CONNECTED
        )
        val cellCaps = ShadowNetworkCapabilities.newInstance().also {
            shadowOf(it).addTransportType(TRANSPORT_CELLULAR)
            shadowOf(it).addCapability(NET_CAPABILITY_INTERNET)
            shadowOf(it).addCapability(NET_CAPABILITY_NOT_VPN)
            shadowOf(it).addCapability(NET_CAPABILITY_VALIDATED)
        }
        val cellLinks = LinkProperties().apply {
            interfaceName = "rmnet0"
            setLinkAddresses(listOf(linkAddress("2408:8207:abcd::9", 64)))
        }

        shadowCm.addNetwork(wifiV4, wifiInfo)
        shadowCm.setNetworkCapabilities(wifiV4, wifiCaps)
        shadowCm.setLinkProperties(wifiV4, wifiLinks)
        shadowCm.addNetwork(cellV6, cellInfo)
        shadowCm.setNetworkCapabilities(cellV6, cellCaps)
        shadowCm.setLinkProperties(cellV6, cellLinks)
        assertEquals(wifiV4, cm.activeNetwork)

        // I6: Even when IPv4-only Wi-Fi is the default network, WAN_IPV6 must pick the global-IPv6 cellular link!
        AndroidPathMonitor(app, RemoteTarget.parse("[2408:8207::1]:44771"), denied).use { monitor ->
            assertEquals(VERIFIED_WAN_IPV6, monitor.guard.state)
            val initial = monitor.guard.requirePath()
            assertEquals(cellV6.networkHandle, initial.networkHandle)

            // Non-bound churn on Wi-Fi must not disturb the bound IPv6 cellular link.
            val callbacks = shadowCm.networkCallbacks.toList()
            callbacks.forEach { it.onAvailable(wifiV4); it.onCapabilitiesChanged(wifiV4, wifiCaps) }
            main.idle()
            assertSame(initial, monitor.guard.requirePath(initial))

            // Even if Wi-Fi later gains IPv6, keeping the still-suitable bound cellular link avoids churn.
            shadowCm.setLinkProperties(wifiV4, LinkProperties().apply {
                interfaceName = "wlan0"
                setLinkAddresses(listOf(linkAddress("2408:8207:9999::2", 64)))
            })
            callbacks.forEach { it.onLinkPropertiesChanged(wifiV4, checkNotNull(cm.getLinkProperties(wifiV4))) }
            main.idle()
            assertSame(initial, monitor.guard.requirePath(initial))
        }
    }

    private fun await(done: () -> Boolean) {
        repeat(1200) {
            main.idleFor(Duration.ofMillis(50))
            if (done()) return
            Thread.sleep(8)
        }
        fail("Operation did not settle")
    }

    private inner class SignalFixture : Closeable {
        val pc = Computer("pc", "Home PC", false)
        val host = DeviceIdentity.generate()
        val pairingKey = ByteArray(32) { (it + 11).toByte() }
        val server = MockWebServer()
        val relay = MockWebServer()
        val db = Room.inMemoryDatabaseBuilder(app, PaneDatabase::class.java).build()
        val repo = runBlocking(Dispatchers.IO) { PaneRepository(db, testProtector()) }
        val store = ViewModelStore()
        val attempts = mutableListOf<String>()
        val signalRequests = AtomicInteger(0)
        val staleEndpoint = "old.example.com:44771"
        val freshEndpoint get() = "fresh.example.com:${server.port}"
        var fixedNow: Instant = Instant.parse("2027-01-15T08:02:00Z")
        @Volatile var diagStatus = 200
        @Volatile var diagEndpointsJson: String? = null
        @Volatile var diagAllowOverlay = true
        lateinit var vm: LanViewModel

        init {
            app.getSharedPreferences("browser", 0).edit().clear().commit()
            runBlocking(Dispatchers.IO) { repo.paired(pc.id, pc.name, host.pin, "192.168.1.50:44771", pairingKey) }
            server.useHttps(serverTls(host, repo.identity))
            server.requireClientAuth()
            server.start(InetAddress.getByName("127.0.0.1"), 0)
            server.serveMovie()
            relay.start(InetAddress.getByName("127.0.0.1"), 0)
            val normal = server.dispatcher
            server.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    if (request.target != "/v1/diagnostics") return normal.dispatch(request)
                    if (diagStatus != 200) return MockResponse.Builder().code(diagStatus).build()
                    val eps = diagEndpointsJson ?: """[{"address":"$freshEndpoint","port":${server.port},"mode":"ipv6_direct","label":"IPv6"}]"""
                    val custom = if (diagEndpointsJson == "[]") "" else freshEndpoint
                    val body = """{
                        "activeShares":1,
                        "mdns":true,
                        "netguard":{"state":"ipv6_direct","rttMs":21},
                        "remoteAccess":{
                            "enabled":true,
                            "allowOverlay":$diagAllowOverlay,
                            "port":${server.port},
                            "customEndpoint":"$custom",
                            "signalUrl":"http://127.0.0.1:${relay.port}",
                            "stunServers":["stun.l.google.com:19302"],
                            "natType":"ipv6_direct",
                            "signalConnected":true,
                            "endpoints":$eps
                        }
                    }"""
                    return MockResponse.Builder().code(200).body(body).build()
                }
            }
        }

        val prefs get() = app.getSharedPreferences("browser", 0)
        val endpoints get() = RemoteEndpointStore(prefs)
        val origin get() = "http://127.0.0.1:${relay.port}"

        fun trackerCount(): Int = synchronized(repo) {
            val field = PaneRepository::class.java.getDeclaredField("clients").apply { isAccessible = true }
            ((field.get(repo) as Map<*, *>)[pc.id] as? Set<*>)?.size ?: 0
        }

        fun announcement(
            request: RecordedRequest,
            issued: Instant = fixedNow,
            targets: List<RendezvousEndpoint> = listOf(RendezvousEndpoint(freshEndpoint, "ipv6_direct")),
            seq: Int = 1,
            delayMs: Long = 0
        ): MockResponse {
            val channel = request.target.substringAfter("/channels/").substringBefore("/messages")
            val signed = Rendezvous.signAnnounceForTest(host, pc.id, repo.identity.id, "cone", targets, issued)
            val box = SignalBox.seal(pairingKey, channel, Wire.canonical(signed))
            val envelope = Wire.canonical(box.toJson()).decodeToString()
            return MockResponse.Builder().headersDelay(delayMs, TimeUnit.MILLISECONDS).body(
                """{"messages":[{"seq":$seq,"receivedAtUtc":"$issued","expiresAtUtc":"${issued.plusSeconds(90)}","envelope":$envelope}]}"""
            ).build()
        }

        fun connectViaSignal() {
            launch()
            vm.saveSignalUrl(pc.id, origin)
            vm.connect(pc, "")
        }

        fun serveFresh() {
            relay.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest) = announcement(request)
            }
        }

        fun launch(
            network: NetworkAvailability = NetworkAvailability(lan = false, wan = true, overlay = true, handle = 2L),
            application: Application = app
        ) {
            store.clear()
            val factory = viewModelFactory {
                initializer {
                    LanViewModel(
                        app = application,
                        permission = denied,
                        openRepository = { repo },
                        networks = { network },
                        observeRemote = { target, _ ->
                            attempts.add(target.authority())
                            if (target.authority() == staleEndpoint) throw SocketTimeoutException("stale IPv6 timed out")
                            val guard = DirectPathGuard(target, denied, testLoopback = true)
                            guard.changed {
                                Evidence(
                                    networkHandle = network.handle,
                                    internet = true,
                                    cellular = true,
                                    vpn = false,
                                    redirect = false,
                                    bindNetwork = {},
                                    resolve = { listOf(InetAddress.getByName("127.0.0.1")) }
                                )
                            }
                            object : MonitoredPath {
                                override val guard = guard
                                override fun close() = guard.close()
                            }
                        },
                        observePath = { _, _ -> error("LAN should not be called in WAN test") }
                    ).apply {
                        signalClientFactory = { origin -> SignalMailboxClient(origin) }
                        epochClock = { fixedNow }
                    }
                }
            }
            vm = ViewModelProvider.create(store, factory)[LanViewModel::class]
            await { vm.state.computers.isNotEmpty() }
        }

        override fun close() {
            store.clear()
            server.close()
            relay.close()
            db.close()
        }
    }

    @Test fun relayFailureIsDistinctFromAnEmptySuccessfulPoll() = SignalFixture().use { fx ->
        with(fx) {
            launch()
            vm.saveSignalUrl(pc.id, origin)
            vm.signalClientFactory = { throw IOException("No network") }
            vm.connect(pc, "")
            await { !vm.state.busy }
            assertEquals(ConnectDiagnosis.SIGNAL_UNREACHABLE, vm.state.diagnosis)
            vm.signalClientFactory = { SignalMailboxClient(it) }
            relay.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest) = MockResponse.Builder().code(503).build()
            }
            vm.connect(pc, "")
            await { !vm.state.busy }
            assertEquals(ConnectDiagnosis.SIGNAL_UNREACHABLE, vm.state.diagnosis)
            relay.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest) = if (request.method == "POST")
                    MockResponse.Builder().code(201).body("""{"seq":1,"expiresAtUtc":"${fixedNow.plusSeconds(60)}"}""").build()
                else MockResponse.Builder().body("""{"messages":[]}""").build()
            }
            vm.connect(pc, "")
            await { !vm.state.busy }
            assertEquals(ConnectDiagnosis.SIGNAL_NO_ANNOUNCEMENT, vm.state.diagnosis)
            assertTrue(attempts.isEmpty())
        }
    }

    @Test fun channelOffsetsRecoverFromBootAndPostRegressionWithoutResettingSignedState(): Unit = SignalFixture().use { fx ->
        with(fx) {
            val signed = Rendezvous.signAnnounceForTest(host, pc.id, repo.identity.id, "cone", emptyList(), fixedNow)
            val message = Rendezvous.verifyAnnounceSignatureAndContent(Wire.canonical(signed), pc.id, host.pin, repo.identity.id, fixedNow)
            assertTrue(endpoints.applyRendezvous(message, fixedNow, origin).applied)
            val channels = Channels.window(pairingKey, pc.id, repo.identity.id, fixedNow.epochSecond, RENDEZVOUS_EPOCH_SECONDS)
            val first = channels[0].channelId
            val second = channels[1].channelId
            val cursors = RelayCursors()
            val relayState = cursors.origin(origin)
            fun cursor(ch: String) = checkNotNull(relayState.begin(ch, 0L))
            val foreign = SignalBox.seal(ByteArray(32), first, Wire.canonical(signed))
            val noise = """{"messages":[{"seq":17,"receivedAtUtc":"$fixedNow","expiresAtUtc":"$fixedNow",
                "envelope":${Wire.canonical(foreign.toJson()).decodeToString()}},{"seq":18,"envelope":{}},
                {"seq":19,"receivedAtUtc":"$fixedNow","expiresAtUtc":"$fixedNow","envelope":{"version":999}}]}"""
            fun enqueue(code: Int, boot: String, body: String) {
                relay.enqueue(MockResponse.Builder().code(code).addHeader("Pane-Relay-Boot", boot).body(body).build())
            }
            SignalMailboxClient(origin).use { client ->
                enqueue(200, "a", noise)
                val batch = client.pollBoxes(first)
                assertEquals(1, batch.envelopes.size)
                assertTrue(runCatching { SignalBox.open(pairingKey, first, batch.envelopes.single()) }.isFailure)
                assertTrue(relayState.received(first, cursor(first), batch))
                assertEquals(19L, cursor(first).after)
                assertEquals(0L, cursor(second).after)
                assertEquals(0L, cursors.origin("other").begin(first, 0)!!.after)
                assertTrue(relayState.received(second, cursor(second), SignalBoxBatch(emptyList(), 5L, "a")))
                val late = cursor(second)
                enqueue(200, "b", """{"messages":[]}""")
                val restart = client.pollBoxes(first, 19, expectedBoot = cursor(first).boot)
                assertFalse(relayState.received(first, cursor(first), restart))
                assertFalse(relayState.received(second, late, SignalBoxBatch(emptyList(), 999L, "a")))
                assertEquals(0L, cursor(first).after)
                assertEquals(0L, cursor(second).after)
                assertEquals("b", cursor(first).boot)
                relay.takeRequest()
                assertEquals("a", relay.takeRequest().headers["Pane-Relay-Boot"])
                assertTrue(relayState.received(first, cursor(first), SignalBoxBatch(emptyList(), 30L, "b")))
                enqueue(201, "b", """{"seq":1,"expiresAtUtc":"$fixedNow"}""")
                val receipt = client.postBox(first, foreign)
                assertEquals("b", receipt.boot)
                assertTrue(relayState.posted(first, cursor(first), receipt))
                assertEquals(0L, cursor(first).after)
                assertTrue(relayState.received(first, cursor(first), SignalBoxBatch(emptyList(), 7L, "b")))
                assertTrue(relayState.posted(second, cursor(second), SignalReceipt(100, fixedNow, "c")))
                assertEquals(0L, cursor(first).after)
                assertEquals(0L, cursor(second).after)
            }
            assertEquals(fixedNow, endpoints.latestAnnouncedIssuedAt(pc.id))
            assertFalse(endpoints.applyRendezvous(pc.id, fixedNow.minusSeconds(1), "symmetric", emptyList()).applied)
            assertThrows(RendezvousReplayException::class.java) { Rendezvous.recordNonce(endpoints.replayCache, message, fixedNow) }
        }
    }

    @Test fun throttlingIsBoundedAndDoesNotConsumeOrResetACursor() = SignalFixture().use { fx ->
        with(fx) {
            val channel = Channels.window(pairingKey, pc.id, repo.identity.id, fixedNow.epochSecond, RENDEZVOUS_EPOCH_SECONDS)[1].channelId
            val cursors = RelayCursors().origin(origin)
            cursors.received(channel, cursors.begin(channel, 0L)!!, SignalBoxBatch(emptyList(), 73L, "old"))
            relay.enqueue(MockResponse.Builder().code(429).addHeader("Retry-After", "600").addHeader("Pane-Relay-Boot", "new").build())
            SignalMailboxClient(origin).use { client ->
                val error = assertThrows(RelayThrottled::class.java) { client.pollBoxes(channel, 73) }
                assertEquals(30L, error.retrySeconds)
                cursors.throttle(channel, error.retrySeconds * 1000)
                assertNull(cursors.begin(channel, 29999))
                val next = cursors.begin(channel, 30000)!!
                assertEquals(73L, next.after)
                assertEquals("old", next.boot)
            }
        }
    }

    @Test fun lookupImmediatelyRePollsAtZeroWhenRelayRestartsDuringQuery() = SignalFixture().use { fx ->
        with(fx) {
            val offsets = CopyOnWriteArrayList<Long>()
            relay.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    if (request.method == "POST") return MockResponse.Builder().code(201)
                        .addHeader("Pane-Relay-Boot", "old").body("""{"seq":1,"expiresAtUtc":"$fixedNow"}""").build()
                    offsets.add(request.target.substringAfter("after=").substringBefore('&').toLong())
                    if (offsets.size == 3) return announcement(request)
                    return MockResponse.Builder().addHeader("Pane-Relay-Boot", if (offsets.size == 1) "old" else "new")
                        .body("""{"messages":[]}""").build()
                }
            }
            connectViaSignal()
            await { !vm.state.busy }
            assertEquals(listOf(0L, 1L, 0L), offsets.toList())
            assertTrue(vm.state.available)
        }
    }

    @Test fun productionRoom() = SignalFixture().use { fx ->
        with(fx) {
            assertThrows(IllegalStateException::class.java) { repo.hosts() }
            serveFresh()
            connectViaSignal()
            await { !vm.state.busy }
            assertEquals(listOf(freshEndpoint), attempts)
            assertTrue(vm.state.available)
            assertEquals(fixedNow, endpoints.latestAnnouncedIssuedAt(pc.id))
        }
    }

    @Test fun repairAfterCommit() = SignalFixture().use { fx ->
        with(fx) {
            val retired = checkNotNull(repo.generation(pc.id))
            serveFresh()
            connectViaSignal()
            // Do not drain Main until IO has committed and detached the lease.
            runBlocking(Dispatchers.IO) {
                withTimeout(5_000) {
                    while (endpoints.latestAnnouncedIssuedAt(pc.id) == null || trackerCount() != 0) delay(5)
                }
                repo.revoke(pc.id)
                repo.paired(pc.id, pc.name, host.pin, null, ByteArray(32) { 99 })
                assertThrows(IllegalStateException::class.java) {
                    repo.track(pc.id, retired) { _, _ -> Closeable {} }
                }
            }
            assertTrue(endpoints.read(pc.id).announced.isEmpty())
            await { !vm.state.busy }
            assertTrue(attempts.isEmpty())
            assertFalse(vm.state.available)
        }
    }

    @Test fun staleOverlayPermission() = SignalFixture().use { fx ->
        with(fx) {
            val info = RemoteAccessInfo(enabled = true, allowOverlay = true, signalUrl = origin)
            endpoints.learn(pc.id, info)
            val overlay = RendezvousEndpoint("10.3.3.2:44771", "overlay_direct")
            relay.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    if (request.method == "POST") return MockResponse.Builder().code(503).build()
                    if (request.target.contains("after=0")) {
                        repo.track(pc.id) { _, detach -> Closeable { detach() } }.use {
                            repo.learnRemote(pc.id, it, info.copy(allowOverlay = false))
                        }
                        return announcement(request, targets = listOf(overlay))
                    }
                    return MockResponse.Builder().body("""{"messages":[]}""").build()
                }
            }
            launch()
            vm.connect(pc, "")
            await { !vm.state.busy }
            assertFalse(endpoints.read(pc.id).allowOverlay)
            assertEquals(fixedNow, endpoints.latestAnnouncedIssuedAt(pc.id))
            assertTrue(endpoints.read(pc.id).announced.isEmpty())
            assertTrue(attempts.isEmpty())
        }
    }

    @Test fun simultaneousQueriesNewerWithdrawal() = SignalFixture().use { fx ->
        with(fx) {
            fixedNow = Instant.parse("2027-01-15T08:04:59.950Z")
            val newer = Instant.parse("2027-01-15T08:05:00.100Z")
            val current = Channels.window(pairingKey, pc.id, repo.identity.id, fixedNow.epochSecond,
                RENDEZVOUS_EPOCH_SECONDS).single { it.bucket == fixedNow.epochSecond / RENDEZVOUS_EPOCH_SECONDS }
            val waiting = CountDownLatch(2)
            relay.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    if (request.method == "POST") return MockResponse.Builder().code(201)
                        .body("""{"seq":1,"expiresAtUtc":"2027-01-15T08:07:00Z"}""").build()
                    if (request.target.contains("after=0")) return MockResponse.Builder().body("""{"messages":[]}""").build()
                    waiting.countDown()
                    waiting.await(2, TimeUnit.SECONDS)
                    return if (request.target.contains(current.channelId)) announcement(request, seq = 2)
                    else announcement(request, newer, emptyList(), seq = 2, delayMs = 250)
                }
            }
            connectViaSignal()
            await { !vm.state.busy }
            assertEquals(0L, waiting.count)
            assertEquals(newer, endpoints.latestAnnouncedIssuedAt(pc.id))
            assertTrue(endpoints.read(pc.id).announced.isEmpty())
            assertTrue(attempts.isEmpty())
        }
    }

    @Test fun completedReplySurvivesAdjacentTimeout() = SignalFixture().use { fx ->
        with(fx) {
            fixedNow = Instant.parse("2027-01-15T08:04:59Z")
            val waits = AtomicInteger()
            relay.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    if (request.method == "POST") return MockResponse.Builder().code(201)
                        .body("""{"seq":1,"expiresAtUtc":"2027-01-15T08:07:00Z"}""").build()
                    if (request.target.contains("after=0")) return MockResponse.Builder().body("""{"messages":[]}""").build()
                    return if (waits.incrementAndGet() == 1) announcement(request, seq = 2)
                    else MockResponse.Builder().headersDelay(2, TimeUnit.SECONDS).body("""{"messages":[]}""").build()
                }
            }
            launch()
            // Leave one second of the shared budget for the two waiting GETs.
            vm.clockMs = { if (relay.requestCount >= 3) 4_200L else 0L }
            vm.saveSignalUrl(pc.id, origin)
            vm.connect(pc, "")
            await { !vm.state.busy }
            assertEquals(2, waits.get())
            assertEquals(listOf(freshEndpoint), attempts)
            assertTrue(vm.state.available)
        }
    }

    @Test fun disabledWatermark() {
        val prefs = app.getSharedPreferences("disabled-watermark", 0)
        val now = Instant.parse("2027-01-15T08:02:00Z")
        val store = RemoteEndpointStore(prefs)
        assertTrue(store.applyRendezvous("pc", now, "cone", emptyList()).applied)
        store.learn("pc", RemoteAccessInfo(enabled = false))
        val reopened = RemoteEndpointStore(prefs)
        val stale = listOf(RendezvousEndpoint("stale.example.com:44771", "ipv4_direct"))
        assertFalse(reopened.applyRendezvous("pc", now.minusSeconds(1), "cone", stale).applied)
        assertEquals(now, reopened.latestAnnouncedIssuedAt("pc"))
        assertTrue(reopened.read("pc").announced.isEmpty())
        reopened.forget("pc")
        assertNull(store.latestAnnouncedIssuedAt("pc"))
    }

    private fun observeCommits(prefs: SharedPreferences, commit: (SharedPreferences.Editor) -> Boolean) =
        object : SharedPreferences by prefs {
            override fun edit(): SharedPreferences.Editor {
                val editor = prefs.edit()
                return object : SharedPreferences.Editor by editor {
                    override fun remove(key: String?) = apply { editor.remove(key) }
                    override fun commit() = commit(editor)
                }
            }
        }

    @Test fun failingPrefCommit() {
        val prefs = app.getSharedPreferences("failing-commit", 0)
        val now = Instant.parse("2027-01-15T08:02:00Z")
        val host = DeviceIdentity.generate()
        val signed = Rendezvous.signAnnounceForTest(host, "pc", "phone", "cone",
            listOf(RendezvousEndpoint("fresh.example.com:44771", "ipv4_direct")), now)
        val msg = Rendezvous.verifyAnnounceSignatureAndContent(Wire.canonical(signed), "pc", host.pin, "phone", now)
        var commits = 0
        val store = RemoteEndpointStore(observeCommits(prefs) { editor ->
            when (++commits) {
                1 -> false
                2 -> {
                    editor.apply() // Android can publish the in-memory changes before disk failure.
                    false
                }
                else -> editor.commit()
            }
        })
        val failed = store.applyRendezvous(msg, now, "")
        assertFalse(failed.applied)
        assertTrue(failed.targets.isEmpty())
        assertNull(store.latestAnnouncedIssuedAt("pc"))
        assertTrue(store.read("pc").announced.isEmpty())
        assertFalse(store.applyRendezvous(msg, now, "").applied)
        assertNull(store.latestAnnouncedIssuedAt("pc"))
        assertTrue(store.read("pc").announced.isEmpty())
        assertTrue(store.applyRendezvous(msg, now, "").applied)
        assertEquals(3, commits)
        assertThrows(RendezvousReplayException::class.java) { Rendezvous.recordNonce(store.replayCache, msg, now) }
    }

    @Test fun serverErrorHint() = SignalFixture().use { fx ->
        with(fx) {
            endpoints.learn(pc.id, RemoteAccessInfo(enabled = true, natType = "symmetric"))
            launch()
            vm.saveRemote(pc.id, freshEndpoint)
            diagStatus = 500
            vm.connect(pc, "")
            await { !vm.state.busy }
            assertEquals(1, server.requestCount)
            assertEquals(R.string.request_failed, vm.state.message?.id)
            assertFalse(vm.state.symmetricNatHint)
        }
    }

    @Test fun backBeforeLeaseReturn() = SignalFixture().use { fx ->
        with(fx) {
            launch()
            vm.saveSignalUrl(pc.id, origin)
            val release = CountDownLatch(1)
            vm.signalClientFactory = { url ->
                release.await(5, TimeUnit.SECONDS)
                SignalMailboxClient(url)
            }
            vm.connect(pc, "")
            try {
                runBlocking(Dispatchers.IO) {
                    withTimeout(5_000) { while (trackerCount() == 0) delay(5) }
                }
                vm.back()
            } finally {
                release.countDown()
            }
            await { trackerCount() == 0 }
            assertTrue(attempts.isEmpty())
            assertEquals(0, relay.requestCount)
        }
    }

    @Test fun rejectedAndRevokedCleanupCommitsOffMain() = SignalFixture().use { fx ->
        with(fx) {
            val threads = CopyOnWriteArrayList<Thread>()
            val observed = observeCommits(prefs) { editor ->
                threads.add(Thread.currentThread())
                editor.commit()
            }
            val trackingApp = object : Application() {
                init { attachBaseContext(app) }
                override fun getSharedPreferences(name: String?, mode: Int) =
                    if (name == "browser") observed else super.getSharedPreferences(name, mode)
            }
            runBlocking(Dispatchers.IO) {
                repo.paired("other", "Other", host.pin, null, pairingKey)
                repo.revoke("other")
            }
            endpoints.setManual("other", staleEndpoint)
            launch(application = trackingApp)
            assertTrue(threads.isNotEmpty())
            assertEquals(RemoteAddresses(), endpoints.read("other"))
            val before = threads.size
            vm.saveRemote(pc.id, freshEndpoint)
            diagStatus = 401
            vm.connect(pc, "")
            await { !vm.state.busy }
            assertEquals(R.string.pairing_rejected, vm.state.message?.id)
            assertTrue(threads.size > before)
            assertEquals(RemoteAddresses(), endpoints.read(pc.id))
            assertFalse(threads.contains(Looper.getMainLooper().thread))
        }
    }

    @Test fun dynamicAddressChangeRecoversViaEncryptedA1RendezvousAndPersistsFreshEndpoint() = SignalFixture().use { fx ->
        with(fx) {
            val expectedChannel = Channels.window(
                pairingKey, pc.id, repo.identity.id, fixedNow.epochSecond, RENDEZVOUS_EPOCH_SECONDS
            ).single { it.bucket == Math.floorDiv(fixedNow.epochSecond, RENDEZVOUS_EPOCH_SECONDS) }.channelId

            var sawSignedQuery = false
            relay.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    signalRequests.incrementAndGet()
                    assertEquals("/v1/signal/channels/$expectedChannel/messages", request.target.substringBefore('?'))
                    return when (request.method) {
                        "GET" -> {
                            val after = request.target.substringAfter("after=").substringBefore('&').toLong()
                            if (after == 0L) {
                                // Empty initially -> forces phone to POST a signed endpoint_query!
                                MockResponse.Builder().code(200).body("""{"messages":[]}""").build()
                            } else {
                                // PC responds with fresh signed endpoint_announce!
                                val announce = Rendezvous.signAnnounceForTest(
                                    host = host,
                                    hostId = pc.id,
                                    deviceId = repo.identity.id,
                                    natType = "ipv6_direct",
                                    endpoints = listOf(RendezvousEndpoint(freshEndpoint, "ipv6_direct")),
                                    now = fixedNow
                                )
                                val box = SignalBox.seal(pairingKey, expectedChannel, Wire.canonical(announce))
                                val msg = """{"messages":[{"seq":2,"receivedAtUtc":"2027-01-15T08:02:01Z","expiresAtUtc":"2027-01-15T08:03:01Z","envelope":${Wire.canonical(box.toJson()).decodeToString()}}]}"""
                                MockResponse.Builder().code(200).body(msg).build()
                            }
                        }
                        "POST" -> {
                            val boxObj = Wire.parse(request.body!!.toByteArray()).asJsonObject
                            val plain = SignalBox.open(pairingKey, expectedChannel, SignalBoxEnvelope.parse(boxObj))
                            val q = Wire.parse(plain).asJsonObject
                            assertEquals("signed_rendezvous", q.string("kind"))
                            assertEquals(RENDEZVOUS_KIND_QUERY, q.getAsJsonObject("content").string("kind"))
                            DeviceIdentity.verify(
                                repo.identity.spki,
                                Wire.canonical(q.getAsJsonObject("content")),
                                q.string("signature").decodeUrl(64)
                            )
                            sawSignedQuery = true
                            MockResponse.Builder().code(201)
                                .body("""{"seq":1,"expiresAtUtc":"2027-01-15T08:03:00Z"}""").build()
                        }
                        else -> MockResponse.Builder().code(405).build()
                    }
                }
            }

            launch()
            // Seed stale endpoint + signaling URL.
            vm.saveRemote(pc.id, staleEndpoint)
            vm.saveSignalUrl(pc.id, "http://127.0.0.1:${relay.port}")

            vm.connect(pc, "")
            await { !vm.state.busy }

            assertTrue("Phone must post a signed endpoint_query when channel is empty", sawSignedQuery)
            assertEquals(listOf(staleEndpoint, freshEndpoint), attempts)
            assertTrue("Should connect via fresh dynamic endpoint", vm.state.available)
            assertEquals(TransportPathMode.WAN_IPV6, vm.state.pathMode)
            assertEquals("ipv6_direct", vm.remoteAddresses(pc.id).natType)
            assertTrue(vm.remoteAddresses(pc.id).signalConnected)
            assertTrue(vm.remoteAddresses(pc.id).candidates.any { it.authority() == freshEndpoint })

            val handshake = checkNotNull(server.takeRequest(1, TimeUnit.SECONDS)?.handshake)
            assertEquals(TlsVersion.TLS_1_3, handshake.tlsVersion)
        }
    }

    @Test fun symmetricNatSurfacesOverlayHintWhenDynamicEndpointsStillFail() = SignalFixture().use { fx ->
        with(fx) {
            val expectedChannel = Channels.window(
                pairingKey, pc.id, repo.identity.id, fixedNow.epochSecond, RENDEZVOUS_EPOCH_SECONDS
            ).single { it.bucket == Math.floorDiv(fixedNow.epochSecond, RENDEZVOUS_EPOCH_SECONDS) }.channelId

            relay.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    signalRequests.incrementAndGet()
                    if (request.method == "POST") {
                        return MockResponse.Builder().code(201)
                            .body("""{"seq":2,"expiresAtUtc":"2027-01-15T08:03:00Z"}""").build()
                    }
                    val announce = Rendezvous.signAnnounceForTest(
                        host = host,
                        hostId = pc.id,
                        deviceId = repo.identity.id,
                        natType = "symmetric",
                        endpoints = listOf(RendezvousEndpoint(staleEndpoint, "ipv4_direct")),
                        now = fixedNow
                    )
                    val box = SignalBox.seal(pairingKey, expectedChannel, Wire.canonical(announce))
                    val after = request.target.substringAfter("after=").substringBefore('&').toLong()
                    val body = if (after == 0L) {
                        """{"messages":[{"seq":1,"receivedAtUtc":"2027-01-15T08:02:01Z","expiresAtUtc":"2027-01-15T08:03:01Z","envelope":${Wire.canonical(box.toJson()).decodeToString()}}]}"""
                    } else {
                        """{"messages":[]}"""
                    }
                    return MockResponse.Builder().code(200).body(body).build()
                }
            }

            launch()
            vm.saveRemote(pc.id, staleEndpoint)
            vm.saveSignalUrl(pc.id, "http://127.0.0.1:${relay.port}")
            vm.connect(pc, "")
            await { !vm.state.busy }

            assertFalse(vm.state.available)
            assertTrue("Symmetric NAT hint must be surfaced on failed connect", vm.state.symmetricNatHint)
            assertEquals("symmetric", vm.remoteAddresses(pc.id).natType)
        }
    }

    @Test fun terminalAuthAndPinErrorsNeverTriggerSignalingLookup() = SignalFixture().use { fx ->
        with(fx) {
            relay.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    signalRequests.incrementAndGet()
                    return MockResponse.Builder().code(200).body("""{"messages":[]}""").build()
                }
            }

            launch()
            vm.saveRemote(pc.id, freshEndpoint)
            vm.saveSignalUrl(pc.id, "http://127.0.0.1:${relay.port}")

            // 403 route refusal -> NEVER touch signaling.
            diagStatus = 403
            vm.connect(pc, "")
            await { !vm.state.busy }
            assertEquals(R.string.route_refused, vm.state.message?.id)
            assertEquals(0, signalRequests.get())

            // Wrong host pin -> NEVER touch signaling.
            diagStatus = 200
            server.useHttps(serverTls(DeviceIdentity.generate(), repo.identity))
            vm.connect(pc, "")
            await { !vm.state.busy }
            assertEquals(R.string.host_key_changed, vm.state.message?.id)
            assertEquals(0, signalRequests.get())

            // 401 pairing rejected -> NEVER touch signaling.
            server.useHttps(serverTls(host, repo.identity))
            diagStatus = 401
            vm.connect(pc, "")
            await { !vm.state.busy }
            assertEquals(R.string.pairing_rejected, vm.state.message?.id)
            assertEquals(0, signalRequests.get())
            assertFalse("Terminal errors must never show symmetric NAT hint", vm.state.symmetricNatHint)
        }
    }

    @Test fun overlayPermissionRequiredBeforeSavingOrDialingLearnedOverlayEndpoints() = SignalFixture().use { fx ->
        with(fx) {
            val expectedChannel = Channels.window(
                pairingKey, pc.id, repo.identity.id, fixedNow.epochSecond, RENDEZVOUS_EPOCH_SECONDS
            ).single { it.bucket == Math.floorDiv(fixedNow.epochSecond, RENDEZVOUS_EPOCH_SECONDS) }.channelId
            val privateOverlay = "10.3.3.2:${server.port}"

            fun serveOverlay(seqBase: Long, issuedAt: Instant) {
                relay.dispatcher = object : Dispatcher() {
                    override fun dispatch(request: RecordedRequest): MockResponse {
                        if (request.method == "POST") {
                            return MockResponse.Builder().code(201)
                                .body("""{"seq":${seqBase + 1},"expiresAtUtc":"2027-01-15T08:05:00Z"}""").build()
                        }
                        val after = request.target.substringAfter("after=").substringBefore('&').toLong()
                        if (after > 0L) return MockResponse.Builder().code(200).body("""{"messages":[]}""").build()
                        val announce = Rendezvous.signAnnounceForTest(
                            host = host, hostId = pc.id, deviceId = repo.identity.id,
                            natType = "cone",
                            endpoints = listOf(RendezvousEndpoint(privateOverlay, "overlay_direct")),
                            now = issuedAt, issuedAt = issuedAt, expiresAt = issuedAt.plusSeconds(90)
                        )
                        val box = SignalBox.seal(pairingKey, expectedChannel, Wire.canonical(announce))
                        val msg = """{"messages":[{"seq":$seqBase,"receivedAtUtc":"2027-01-15T08:02:01Z","expiresAtUtc":"2027-01-15T08:03:01Z","envelope":${Wire.canonical(box.toJson()).decodeToString()}}]}"""
                        return MockResponse.Builder().code(200).body(msg).build()
                    }
                }
            }

            // I2a: allowOverlay = false even with network.overlay = true -> NEVER save, NEVER dial private overlay.
            val remoteStore = RemoteEndpointStore(app.getSharedPreferences("browser", 0))
            remoteStore.learn(pc.id, RemoteAccessInfo(enabled = true, allowOverlay = false, signalUrl = "http://127.0.0.1:${relay.port}"))
            serveOverlay(1L, fixedNow)
            launch(NetworkAvailability(lan = false, wan = true, overlay = true, handle = 2L))
            vm.saveRemote(pc.id, staleEndpoint)
            vm.connect(pc, "")
            await { !vm.state.busy }
            assertEquals(listOf(staleEndpoint), attempts)
            assertTrue(vm.remoteAddresses(pc.id).announced.isEmpty())

            // I2b: allowOverlay = true with network.overlay = false -> saved in announced, NOT dialed until overlay route exists.
            remoteStore.learn(pc.id, RemoteAccessInfo(enabled = true, allowOverlay = true, signalUrl = "http://127.0.0.1:${relay.port}"))
            serveOverlay(10L, fixedNow.plusSeconds(5))
            launch(NetworkAvailability(lan = false, wan = true, overlay = false, handle = 2L))
            vm.connect(pc, "")
            await { !vm.state.busy }
            assertEquals(listOf(staleEndpoint, staleEndpoint), attempts)
            assertEquals(listOf(privateOverlay), vm.remoteAddresses(pc.id).announced.map { it.address })

            // I2c: allowOverlay = true with network.overlay = true -> dials authorized overlay!
            launch(NetworkAvailability(lan = false, wan = true, overlay = true, handle = 2L))
            vm.connect(pc, "")
            await { !vm.state.busy }
            assertTrue(attempts.contains(privateOverlay))
        }
    }

    @Test fun revokingDuringInitialRelayPollStopsImmediatelyWithZeroFollowUpPostsOrCommits() = SignalFixture().use { fx ->
        with(fx) {
            val expectedChannel = Channels.window(
                pairingKey, pc.id, repo.identity.id, fixedNow.epochSecond, RENDEZVOUS_EPOCH_SECONDS
            ).single { it.bucket == Math.floorDiv(fixedNow.epochSecond, RENDEZVOUS_EPOCH_SECONDS) }.channelId

            relay.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    val count = signalRequests.incrementAndGet()
                    if (count == 1) {
                        repo.revoke(pc.id)
                    }
                    val announce = Rendezvous.signAnnounceForTest(
                        host = host, hostId = pc.id, deviceId = repo.identity.id,
                        natType = "ipv6_direct",
                        endpoints = listOf(RendezvousEndpoint(freshEndpoint, "ipv6_direct")),
                        now = fixedNow
                    )
                    val box = SignalBox.seal(pairingKey, expectedChannel, Wire.canonical(announce))
                    val msg = """{"messages":[{"seq":1,"receivedAtUtc":"2027-01-15T08:02:01Z","expiresAtUtc":"2027-01-15T08:03:01Z","envelope":${Wire.canonical(box.toJson()).decodeToString()}}]}"""
                    return MockResponse.Builder().code(200).body(msg).build()
                }
            }

            launch()
            vm.saveRemote(pc.id, staleEndpoint)
            vm.saveSignalUrl(pc.id, "http://127.0.0.1:${relay.port}")
            vm.connect(pc, "")
            await { !vm.state.busy }

            // I3: Must stop after the first GET with ZERO follow-up POSTs and ZERO persisted endpoints!
            assertEquals(1, signalRequests.get())
            assertEquals(listOf(staleEndpoint), attempts)
            assertTrue(RemoteEndpointStore(app.getSharedPreferences("browser", 0)).read(pc.id).announced.isEmpty())
            assertEquals(dev.pane.app.ui.Connection.REVOKED, vm.state.connection)
        }
    }

    @Test fun revokeAndRepairDuringDelayedRelayResponseRejectsStaleLease() = SignalFixture().use { fx ->
        with(fx) {
            val expectedChannel = Channels.window(
                pairingKey, pc.id, repo.identity.id, fixedNow.epochSecond, RENDEZVOUS_EPOCH_SECONDS
            ).single { it.bucket == Math.floorDiv(fixedNow.epochSecond, RENDEZVOUS_EPOCH_SECONDS) }.channelId

            relay.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    signalRequests.incrementAndGet()
                    // Revoke and immediately re-pair under a new pairing generation during the relay GET!
                    repo.revoke(pc.id)
                    repo.paired(pc.id, pc.name, host.pin, "192.168.1.50:44771", ByteArray(32) { 99 })
                    val announce = Rendezvous.signAnnounceForTest(
                        host = host, hostId = pc.id, deviceId = repo.identity.id,
                        natType = "ipv6_direct",
                        endpoints = listOf(RendezvousEndpoint(freshEndpoint, "ipv6_direct")),
                        now = fixedNow
                    )
                    val box = SignalBox.seal(pairingKey, expectedChannel, Wire.canonical(announce))
                    val msg = """{"messages":[{"seq":1,"receivedAtUtc":"2027-01-15T08:02:01Z","expiresAtUtc":"2027-01-15T08:03:01Z","envelope":${Wire.canonical(box.toJson()).decodeToString()}}]}"""
                    return MockResponse.Builder().code(200).body(msg).build()
                }
            }

            launch()
            vm.saveRemote(pc.id, staleEndpoint)
            vm.saveSignalUrl(pc.id, "http://127.0.0.1:${relay.port}")
            vm.connect(pc, "")
            await { !vm.state.busy }

            // I3: Stale lease must not post a second request or commit announced endpoints to the new pairing!
            assertEquals(1, signalRequests.get())
            assertEquals(listOf(staleEndpoint), attempts)
            assertTrue(RemoteEndpointStore(app.getSharedPreferences("browser", 0)).read(pc.id).announced.isEmpty())
        }
    }

    @Test fun clockSkewAcross300sEpochBoundarySucceedsInBothDirections() {
        val cases = listOf(
            // Phone behind PC (phone 08:04:50Z, PC 08:05:10Z -> bucket + 1)
            Instant.parse("2027-01-15T08:04:50Z") to Instant.parse("2027-01-15T08:05:10Z"),
            // Phone ahead of PC (phone 08:05:10Z, PC 08:04:50Z -> bucket - 1)
            Instant.parse("2027-01-15T08:05:10Z") to Instant.parse("2027-01-15T08:04:50Z")
        )
        for ((phoneTime, pcTime) in cases) {
            SignalFixture().use { fx ->
                with(fx) {
                    fixedNow = phoneTime
                    val pcBucket = Math.floorDiv(pcTime.epochSecond, RENDEZVOUS_EPOCH_SECONDS)
                    val pcChannel = Channels.window(
                        pairingKey, pc.id, repo.identity.id, pcTime.epochSecond, RENDEZVOUS_EPOCH_SECONDS
                    ).single { it.bucket == pcBucket }.channelId

                    relay.dispatcher = object : Dispatcher() {
                        override fun dispatch(request: RecordedRequest): MockResponse {
                            val ch = request.target.substringAfter("/v1/signal/channels/").substringBefore("/messages")
                            if (request.method == "POST") {
                                return MockResponse.Builder().code(201)
                                    .body("""{"seq":1,"expiresAtUtc":"2027-01-15T08:07:00Z"}""").build()
                            }
                            if (ch != pcChannel) {
                                return MockResponse.Builder().code(200).body("""{"messages":[]}""").build()
                            }
                            val after = request.target.substringAfter("after=").substringBefore('&').toLong()
                            if (after == 0L) {
                                return MockResponse.Builder().code(200).body("""{"messages":[]}""").build()
                            }
                            val announce = Rendezvous.signAnnounceForTest(
                                host = host, hostId = pc.id, deviceId = repo.identity.id,
                                natType = "ipv6_direct",
                                endpoints = listOf(RendezvousEndpoint(freshEndpoint, "ipv6_direct")),
                                now = pcTime, issuedAt = pcTime, expiresAt = pcTime.plusSeconds(90)
                            )
                            val box = SignalBox.seal(pairingKey, pcChannel, Wire.canonical(announce))
                            val msg = """{"messages":[{"seq":2,"receivedAtUtc":"2027-01-15T08:05:00Z","expiresAtUtc":"2027-01-15T08:06:30Z","envelope":${Wire.canonical(box.toJson()).decodeToString()}}]}"""
                            return MockResponse.Builder().code(200).body(msg).build()
                        }
                    }

                    launch()
                    vm.saveRemote(pc.id, staleEndpoint)
                    vm.saveSignalUrl(pc.id, "http://127.0.0.1:${relay.port}")
                    vm.connect(pc, "")
                    await { !vm.state.busy }
                    assertTrue("Failed skew case phone=$phoneTime pc=$pcTime", vm.state.available)
                    assertEquals(listOf(staleEndpoint, freshEndpoint), attempts)
                }
            }
        }
    }

    @Test fun signaledStunEndpointSurvivesDiagnosticsAndEmptyAnnouncementWithdrawsIt() = SignalFixture().use { fx ->
        with(fx) {
            diagEndpointsJson = "[]" // Diagnostics report local NICs only (no STUN IPv4!)
            val stunEndpoint = "stun-mapped.example.com:${server.port}"
            val expectedChannel = Channels.window(
                pairingKey, pc.id, repo.identity.id, fixedNow.epochSecond, RENDEZVOUS_EPOCH_SECONDS
            ).single { it.bucket == Math.floorDiv(fixedNow.epochSecond, RENDEZVOUS_EPOCH_SECONDS) }.channelId

            relay.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    val announce = Rendezvous.signAnnounceForTest(
                        host = host, hostId = pc.id, deviceId = repo.identity.id,
                        natType = "cone",
                        endpoints = listOf(RendezvousEndpoint(stunEndpoint, "ipv4_direct")),
                        now = fixedNow, issuedAt = fixedNow, expiresAt = fixedNow.plusSeconds(90)
                    )
                    val box = SignalBox.seal(pairingKey, expectedChannel, Wire.canonical(announce))
                    val msg = """{"messages":[{"seq":1,"receivedAtUtc":"2027-01-15T08:02:01Z","expiresAtUtc":"2027-01-15T08:03:01Z","envelope":${Wire.canonical(box.toJson()).decodeToString()}}]}"""
                    return MockResponse.Builder().code(200).body(msg).build()
                }
            }

            launch()
            vm.saveSignalUrl(pc.id, "http://127.0.0.1:${relay.port}")
            vm.connect(pc, "")
            await { !vm.state.busy }

            // I5a: Signaled-only STUN endpoint + last/lastMode SURVIVE enabled diagnostics with empty endpoints!
            assertTrue(vm.state.available)
            val afterConnect = RemoteEndpointStore(app.getSharedPreferences("browser", 0)).read(pc.id)
            assertEquals(listOf(stunEndpoint), afterConnect.announced.map { it.address })
            assertEquals(stunEndpoint, afterConnect.last)
            assertNotNull(afterConnect.lastMode)

            // I5b: Newer empty signed announcement withdraws the previously announced endpoint cleanly!
            val withdrawn = RemoteEndpointStore(app.getSharedPreferences("browser", 0)).applyRendezvous(
                pc.id, fixedNow.plusSeconds(10), "cone", emptyList(), allowOverlay = true
            )
            assertTrue(withdrawn.applied)
            val afterWithdraw = RemoteEndpointStore(app.getSharedPreferences("browser", 0)).read(pc.id)
            assertTrue(afterWithdraw.announced.isEmpty())
            assertTrue(afterWithdraw.candidates.isEmpty())
            assertNull(afterWithdraw.last)
        }
    }

    @Test fun newestSignedIssuedAtWinsOverRelayOrderAndPreventsRollback() = SignalFixture().use { fx ->
        with(fx) {
            val expectedChannel = Channels.window(
                pairingKey, pc.id, repo.identity.id, fixedNow.epochSecond, RENDEZVOUS_EPOCH_SECONDS
            ).single { it.bucket == Math.floorDiv(fixedNow.epochSecond, RENDEZVOUS_EPOCH_SECONDS) }.channelId

            // Batch delivers NEWER (working) first and OLDER (stale) second!
            val newer = Rendezvous.signAnnounceForTest(
                host = host, hostId = pc.id, deviceId = repo.identity.id,
                natType = "ipv6_direct",
                endpoints = listOf(RendezvousEndpoint(freshEndpoint, "ipv6_direct")),
                now = fixedNow, issuedAt = fixedNow, expiresAt = fixedNow.plusSeconds(90)
            )
            val older = Rendezvous.signAnnounceForTest(
                host = host, hostId = pc.id, deviceId = repo.identity.id,
                natType = "cone",
                endpoints = listOf(RendezvousEndpoint("older-bad.example.com:44771", "ipv4_direct")),
                now = fixedNow, issuedAt = fixedNow.minusSeconds(5), expiresAt = fixedNow.plusSeconds(85)
            )
            val boxNewer = SignalBox.seal(pairingKey, expectedChannel, Wire.canonical(newer))
            val boxOlder = SignalBox.seal(pairingKey, expectedChannel, Wire.canonical(older))

            relay.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    val msg = """{"messages":[
                        {"seq":1,"receivedAtUtc":"2027-01-15T08:02:01Z","expiresAtUtc":"2027-01-15T08:03:01Z","envelope":${Wire.canonical(boxNewer.toJson()).decodeToString()}},
                        {"seq":2,"receivedAtUtc":"2027-01-15T08:02:02Z","expiresAtUtc":"2027-01-15T08:03:02Z","envelope":${Wire.canonical(boxOlder.toJson()).decodeToString()}}
                    ]}"""
                    return MockResponse.Builder().code(200).body(msg).build()
                }
            }

            launch()
            vm.saveRemote(pc.id, staleEndpoint)
            vm.saveSignalUrl(pc.id, "http://127.0.0.1:${relay.port}")
            vm.connect(pc, "")
            await { !vm.state.busy }

            // I7: Only the newer announcement's endpoint is tried; older delivered later is ignored!
            assertTrue(vm.state.available)
            assertEquals(listOf(staleEndpoint, freshEndpoint), attempts)
            assertEquals(listOf(freshEndpoint), vm.remoteAddresses(pc.id).announced.map { it.address })

            // I7 rollback guard: a newer empty withdrawal cannot be rolled back by an older timestamp.
            val store = RemoteEndpointStore(app.getSharedPreferences("browser", 0))
            assertTrue(store.applyRendezvous(pc.id, fixedNow.plusSeconds(20), "cone", emptyList(), true).applied)
            assertFalse(store.applyRendezvous(pc.id, fixedNow.plusSeconds(10), "ipv6_direct",
                listOf(RendezvousEndpoint(freshEndpoint, "ipv6_direct")), true).applied)
            assertTrue(store.read(pc.id).announced.isEmpty())
        }
    }

    @Test fun signalOnlyHostAutoConnectsAfterUnlockAndRespectsTerminalSuppression() = SignalFixture().use { fx ->
        with(fx) {
            runBlocking(Dispatchers.IO) { repo.connected(pc.id) } // Mark host as recently connected so afterUnlock targets it.
            val expectedChannel = Channels.window(
                pairingKey, pc.id, repo.identity.id, fixedNow.epochSecond, RENDEZVOUS_EPOCH_SECONDS
            ).single { it.bucket == Math.floorDiv(fixedNow.epochSecond, RENDEZVOUS_EPOCH_SECONDS) }.channelId

            relay.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    signalRequests.incrementAndGet()
                    val announce = Rendezvous.signAnnounceForTest(
                        host = host, hostId = pc.id, deviceId = repo.identity.id,
                        natType = "ipv6_direct",
                        endpoints = listOf(RendezvousEndpoint(freshEndpoint, "ipv6_direct")),
                        now = fixedNow
                    )
                    val box = SignalBox.seal(pairingKey, expectedChannel, Wire.canonical(announce))
                    val msg = """{"messages":[{"seq":1,"receivedAtUtc":"2027-01-15T08:02:01Z","expiresAtUtc":"2027-01-15T08:03:01Z","envelope":${Wire.canonical(box.toJson()).decodeToString()}}]}"""
                    return MockResponse.Builder().code(200).body(msg).build()
                }
            }

            // M1: Signal-only host (zero cached endpoints, no LAN grant) auto-connects on afterUnlock().
            RemoteEndpointStore(app.getSharedPreferences("browser", 0))
                .setManualSignalUrl(pc.id, "http://127.0.0.1:${relay.port}")
            launch()
            vm.rememberAutoConnect(true)
            vm.afterUnlock()
            await { vm.state.available && !vm.state.busy }
            assertEquals(listOf(freshEndpoint), attempts)
            assertTrue(signalRequests.get() >= 1)

            // M1 + M5: Terminal 403 suppresses auto-connect and hides symmetric NAT hint even if NAT=symmetric.
            RemoteEndpointStore(app.getSharedPreferences("browser", 0))
                .applyRendezvous(pc.id, fixedNow.plusSeconds(30), "symmetric", emptyList(), true)
            diagStatus = 403
            val before = signalRequests.get()
            vm.connect(pc, "")
            await { !vm.state.busy }
            assertEquals(R.string.route_refused, vm.state.message?.id)
            assertFalse(vm.state.symmetricNatHint)
            vm.afterUnlock()
            main.idleFor(Duration.ofSeconds(1))
            assertEquals(before, signalRequests.get())
        }
    }

    @Test fun equivalentIpv6SpellingsDeduplicateAcrossPlanAndAnnouncements() = SignalFixture().use { fx ->
        with(fx) {
            val expanded = "[2408:0:0:0:0:0:0:1]:44771"
            val compressed = "[2408::1]:44771"
            val expectedChannel = Channels.window(
                pairingKey, pc.id, repo.identity.id, fixedNow.epochSecond, RENDEZVOUS_EPOCH_SECONDS
            ).single { it.bucket == Math.floorDiv(fixedNow.epochSecond, RENDEZVOUS_EPOCH_SECONDS) }.channelId

            relay.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    if (request.method == "POST") {
                        return MockResponse.Builder().code(201)
                            .body("""{"seq":2,"expiresAtUtc":"2027-01-15T08:05:00Z"}""").build()
                    }
                    val after = request.target.substringAfter("after=").substringBefore('&').toLong()
                    if (after > 0L) return MockResponse.Builder().code(200).body("""{"messages":[]}""").build()
                    val announce = Rendezvous.signAnnounceForTest(
                        host = host, hostId = pc.id, deviceId = repo.identity.id,
                        natType = "ipv6_direct",
                        endpoints = listOf(RendezvousEndpoint(compressed, "ipv6_direct")),
                        now = fixedNow
                    )
                    val box = SignalBox.seal(pairingKey, expectedChannel, Wire.canonical(announce))
                    val msg = """{"messages":[{"seq":1,"receivedAtUtc":"2027-01-15T08:02:01Z","expiresAtUtc":"2027-01-15T08:03:01Z","envelope":${Wire.canonical(box.toJson()).decodeToString()}}]}"""
                    return MockResponse.Builder().code(200).body(msg).build()
                }
            }

            // Custom observeRemote that times out on expanded IPv6.
            store.clear()
            val factory = viewModelFactory {
                initializer {
                    LanViewModel(
                        app = app,
                        permission = denied,
                        openRepository = { repo },
                        networks = { NetworkAvailability(lan = false, wan = true, overlay = false, handle = 2L) },
                        observeRemote = { target, _ ->
                            attempts.add(target.authority())
                            throw SocketTimeoutException("unreachable")
                        },
                        observePath = { _, _ -> error("LAN unused") }
                    ).apply {
                        signalClientFactory = { origin -> SignalMailboxClient(origin) }
                        epochClock = { fixedNow }
                    }
                }
            }
            vm = ViewModelProvider.create(store, factory)[LanViewModel::class]
            await { vm.state.computers.isNotEmpty() }
            vm.saveRemote(pc.id, expanded)
            vm.saveSignalUrl(pc.id, "http://127.0.0.1:${relay.port}")
            vm.connect(pc, "")
            await { !vm.state.busy }

            // M2: Compressed [2408::1]:44771 matches already-tried [2408:0:0:0:0:0:0:1]:44771 -> attempted ONLY once!
            assertEquals(listOf(expanded), attempts)
        }
    }
}
