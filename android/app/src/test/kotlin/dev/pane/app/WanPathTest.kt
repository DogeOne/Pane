package dev.pane.app

import android.net.ConnectivityManager
import android.net.NetworkCapabilities
import android.net.NetworkCapabilities.*
import android.net.nsd.NsdManager
import android.net.nsd.NsdServiceInfo
import android.os.Looper
import androidx.lifecycle.ViewModelProvider
import androidx.lifecycle.ViewModelStore
import androidx.lifecycle.viewmodel.initializer
import androidx.lifecycle.viewmodel.viewModelFactory
import androidx.room.Room
import dev.pane.app.api.*
import dev.pane.app.data.*
import dev.pane.app.lan.*
import dev.pane.app.lan.TransportPathMode.*
import dev.pane.app.netguard.*
import dev.pane.app.netguard.DirectPathState.*
import dev.pane.app.protocol.hex
import dev.pane.app.protocol.sha256
import dev.pane.app.security.DeviceIdentity
import dev.pane.app.transport.*
import dev.pane.app.ui.*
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
import org.robolectric.annotation.Implementation
import org.robolectric.annotation.Implements
import org.robolectric.shadow.api.Shadow
import org.robolectric.shadows.ShadowNetworkCapabilities
import java.io.Closeable
import java.io.IOException
import java.net.InetAddress
import java.net.NoRouteToHostException
import java.net.Socket
import java.net.SocketTimeoutException
import java.time.Duration
import java.util.concurrent.ConcurrentLinkedQueue
import java.util.concurrent.CountDownLatch
import java.util.concurrent.Executors
import java.util.concurrent.TimeUnit

/** Drive the platform callbacks while exercising AndroidDiscovery and the real pinned client. */
@Implements(NsdManager::class)
internal class DiscoveryShadow {
    var listener: NsdManager.DiscoveryListener? = null
    var starts = 0
    var pending: NsdManager.ResolveListener? = null
    var delayResolution = false

    @Implementation fun discoverServices(type: String, protocol: Int, callback: NsdManager.DiscoveryListener) {
        assertEquals(PANE_NSD, type)
        assertEquals(NsdManager.PROTOCOL_DNS_SD, protocol)
        assertNull(listener)
        starts++
        listener = callback
    }

    @Implementation fun stopServiceDiscovery(callback: NsdManager.DiscoveryListener) {
        assertSame(listener, callback)
        listener = null
    }

    @Implementation fun resolveService(info: NsdServiceInfo, callback: NsdManager.ResolveListener) {
        if (delayResolution) pending = callback else callback.onServiceResolved(info)
    }

    @Implementation fun stopServiceResolution(callback: NsdManager.ResolveListener) {
        assertSame(pending, callback)
        pending = null
    }
}

@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35], shadows = [ServerSocketShadow::class, DiscoveryShadow::class])
@ConscryptMode(ConscryptMode.Mode.OFF)
class WanPathTest {
    private val app = RuntimeEnvironment.getApplication()
    private val main get() = shadowOf(Looper.getMainLooper())
    private val denied = LocalNetworkPermissionController(37) { false }.apply { refresh() }
    private val prefs = app.getSharedPreferences("browser", 0)
    private val nsd get() = Shadow.extract<DiscoveryShadow>(app.getSystemService(NsdManager::class.java))
    private val fresh = "192.168.8.103:44771"

    @Test fun activeCellularAndOverlayIgnoreSignalTicksAndSynchronouslyRevokeOnPortal() {
        val manager = checkNotNull(app.getSystemService(ConnectivityManager::class.java))
        val cm = shadowOf(manager)
        val network = checkNotNull(manager.activeNetwork)
        for ((authority, expected) in listOf("[240e::1]:443" to VERIFIED_WAN_IPV6,
            "8.8.8.8:443" to VERIFIED_WAN_IPV4, "100.64.4.5:443" to VERIFIED_OVERLAY)) {
            val vpn = expected == VERIFIED_OVERLAY
            val caps = ShadowNetworkCapabilities.newInstance().also {
                shadowOf(it).addTransportType(if (vpn) TRANSPORT_VPN else TRANSPORT_CELLULAR)
                if (!vpn) {
                    shadowOf(it).addCapability(NET_CAPABILITY_INTERNET)
                    shadowOf(it).addCapability(NET_CAPABILITY_VALIDATED)
                }
            }
            cm.setNetworkCapabilities(network, caps)
            var bound = false
            AndroidPathMonitor(app, RemoteTarget.parse(authority), denied, bindSocket = { n, _ ->
                assertEquals(network, n)
                bound = true
            }).use { monitor ->
                val guard = monitor.guard
                assertEquals(expected, guard.state)
                assertTrue(guard.state.isVerified)
                val binding = guard.requirePath()
                assertEquals("not_required", binding.grant.header)
                assertEquals(if (vpn) "overlay,no-captive-portal" else "wan,no-captive-portal", binding.evidence)
                Socket().use { binding.bindNetwork?.invoke(it) }
                assertEquals(!vpn, bound)
                var cancellations = 0
                guard.onPause { cancellations++ }
                denied.revoked()
                val callbacks = cm.networkCallbacks.toList()
                assertEquals(if (vpn) 1 else 2, callbacks.size)
                val callback = callbacks.first()
                repeat(5) {
                    NetworkCapabilities::class.java.getMethod("setSignalStrength", Int::class.javaPrimitiveType)
                        .invoke(caps, -74 - it)
                    shadowOf(caps).setLinkDownstreamBandwidthKbps(9500 + it)
                    callback.onCapabilitiesChanged(network, caps)
                    main.idle()
                    assertSame(binding, guard.requirePath())
                }
                assertEquals(0, cancellations)
                shadowOf(caps).addCapability(NET_CAPABILITY_CAPTIVE_PORTAL)
                callback.onCapabilitiesChanged(network, caps)
                assertEquals(1, cancellations)
                assertEquals(PAUSED_PROXY_OR_REDIRECT_RISK, guard.state)
                assertThrows(IOException::class.java) { guard.requirePath() }
                shadowOf(caps).removeCapability(NET_CAPABILITY_CAPTIVE_PORTAL)
                callback.onCapabilitiesChanged(network, caps)
                main.idle()
                assertEquals(expected, guard.state)
                assertThrows(IOException::class.java) { guard.requirePath(binding) }
                callback.onLost(network)
                assertFalse(guard.state.isVerified)
                main.idle()
                assertEquals(OFFLINE, guard.state)
            }
        }
    }

    @Test fun wanRequiresPhysicalInternetAndOverlayCanAlsoUseSystemRouting() {
        val facts = Evidence(networkHandle = 42L, cellular = true, internet = true,
            redirect = false, vpn = false, bindNetwork = {})
        DirectPathGuard(RemoteTarget.parse("pc.example.org:443"), denied).use { guard ->
            for (invalid in listOf(facts.copy(internet = false), facts.copy(cellular = false),
                facts.copy(vpn = true), facts.copy(redirect = null), facts.copy(bindNetwork = null))) {
                guard.changed { invalid }
                assertEquals(PAUSED_INSUFFICIENT_EVIDENCE, guard.state)
            }
            guard.changed { facts.copy(cellular = false, ethernet = true) }
            val original = guard.requirePath()
            guard.reevaluate { facts.copy(networkHandle = 43L) }
            assertThrows(IOException::class.java) { guard.requirePath(original) }
            guard.changed { facts.copy(online = false) }
            assertEquals(OFFLINE, guard.state)
        }
        DirectPathGuard(RemoteTarget.parse("[fd7a:115c:a1e0::2]:443"), denied).use { guard ->
            guard.changed { facts.copy(bindNetwork = null) }
            assertEquals(VERIFIED_OVERLAY, guard.state)
            assertThrows(IllegalArgumentException::class.java) {
                PairingClient(DeviceIdentity.generate(), guard, invite(DeviceIdentity.generate())) { _, _, _, _, _ -> }
            }
        }
    }

    @Test fun planPrefersManualThenOnlyListedLastSuccessThenIpv6Ipv4AndMesh() {
        val lan = Endpoint.parse("192.168.1.2:44771")
        val store = RemoteEndpointStore(prefs)
        val learned = RemoteAccessInfo(true, true, "custom.example.net:8443", endpoints = listOf(
            AdvertisedRemoteEndpoint("100.64.1.1", "overlay_direct", 1, "Mesh"),
            // The external port inside the authority can differ from the listener port.
            AdvertisedRemoteEndpoint("8.8.8.8:2", "ipv4_direct", 44771, "Custom"),
            AdvertisedRemoteEndpoint("240e::1", "ipv6_direct", 3, "WAN"),
            AdvertisedRemoteEndpoint("10.42.1.1", "overlay_direct", 4, "VPN"),
            AdvertisedRemoteEndpoint("127.0.0.1", "ipv4_direct", 5, "Invalid")))
        store.learn("pc", learned)
        store.setManual("pc", "remote.example.com:8080")
        store.succeeded("pc", RemoteTarget.parse("100.64.1.1:1"), OVERLAY)
        fun order(hasLan: Boolean) = buildConnectPlan(lan, hasLan, store.read("pc")).map { it.authority() }
        assertEquals(listOf(lan.authority(), "remote.example.com:8080", "100.64.1.1:1",
            "[240e::1]:3", "8.8.8.8:2", "custom.example.net:8443", "10.42.1.1:4"), order(true))
        store.learn("pc", learned.copy(endpoints = learned.endpoints.drop(1)))
        assertEquals(listOf("remote.example.com:8080", "[240e::1]:3", "8.8.8.8:2",
            "custom.example.net:8443", "10.42.1.1:4"), order(false))
        store.learn("pc", RemoteAccessInfo())
        assertEquals(listOf("remote.example.com:8080"), order(false))
        assertTrue(store.read("another").candidates.isEmpty())
        store.setManual("pc", "")
        assertTrue(order(false).isEmpty())
    }

    private fun await(advanceTime: Boolean = true, done: () -> Boolean) {
        repeat(1200) {
            if (advanceTime) main.idleFor(Duration.ofMillis(50)) else main.idle()
            if (done()) return
            Thread.sleep(8)
        }
        fail("Operation did not settle")
    }

    private inner class Fixture : Closeable {
        val pc = Computer("pc", "Office", false)
        val host = DeviceIdentity.generate()
        val server = MockWebServer()
        val db = Room.inMemoryDatabaseBuilder(app, PaneDatabase::class.java).allowMainThreadQueries().build()
        val repo = PaneRepository(db, testProtector())
        val store = ViewModelStore()
        val attempts = mutableListOf<String>()
        var remoteMonitor: ((RemoteTarget, (DirectPathState) -> Unit) -> MonitoredPath)? = null
        val lan = "192.168.8.106:44771"
        val ddns get() = "home.example.com:${server.port}"
        var network = NetworkAvailability(true, true, true, 1L)
        var lanReachable = true
        var timedOut: String? = null
        lateinit var lanGuard: DirectPathGuard
        lateinit var vm: LanViewModel
        lateinit var report: (DirectPathState) -> Unit
        @Volatile var status = 200
        @Volatile var mode = "lan"
        @Volatile var advertise: Boolean? = true

        init {
            repo.paired(pc.id, pc.name, host.pin, lan, ByteArray(32))
            server.useHttps(serverTls(host, repo.identity))
            server.requireClientAuth()
            server.start(InetAddress.getByName("127.0.0.1"), 0)
            server.serveMovie()
            val normal = server.dispatcher
            server.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    if (request.target != "/v1/diagnostics") return normal.dispatch(request)
                    if (status != 200) return MockResponse.Builder().code(status).build()
                    val remote = advertise?.let {
                        ""","remoteAccess":{"enabled":$it,"allowOverlay":true,"port":44771,"customEndpoint":"$ddns","endpoints":[{"address":"$ddns","port":44771,"mode":"ipv4_direct","label":"Custom"}]}"""
                    }.orEmpty()
                    return MockResponse.Builder().code(status).body(
                        """{"activeShares":1,"mdns":true,"netguard":{"state":"$mode","rttMs":37}$remote}""").build()
                }
            }
        }

        fun launch(permission: LocalNetworkPermissionController = LocalNetworkPermissionController(36) { false },
                   unlock: Boolean = false) {
            store.clear()
            val factory = viewModelFactory {
                initializer {
                    LanViewModel(app, permission, { repo }, { network }, { target, callback ->
                        attempts.add(target.authority())
                        report = callback
                        remoteMonitor?.invoke(target, callback) ?: run {
                            val guard = DirectPathGuard(target, permission, testLoopback = true)
                            guard.changed {
                                Evidence(networkHandle = network.handle, internet = true, cellular = true, vpn = false,
                                    redirect = false, bindNetwork = {}, resolve = {
                                        // Unreachable AAAA followed by a working IPv4 address exercises fast fallback.
                                        listOf(InetAddress.getByName("::1"), InetAddress.getByName("127.0.0.1"))
                                    })
                            }
                            monitored(guard)
                        }
                    }) { endpoint, callback ->
                        attempts.add(endpoint.authority())
                        if (endpoint.authority() == timedOut) throw SocketTimeoutException()
                        report = callback
                        lanGuard = loopbackGuard(server.port)
                        if (!lanReachable) lanGuard.changed { Evidence() }
                        monitored(lanGuard)
                    }
                }
            }
            vm = ViewModelProvider.create(store, factory)[LanViewModel::class]
            if (unlock) vm.afterUnlock()
            await { vm.state.computers.isNotEmpty() }
        }

        fun connect() {
            vm.connect(pc, "")
            await { !vm.state.busy }
        }

        fun startRediscovery() {
            val previous = nsd.starts
            vm.connect(pc, "")
            // Allow the live Room check to finish without consuming the discovery timeout.
            await(advanceTime = false) { nsd.starts > previous }
        }

        fun announce(address: String = fresh, id: String = pc.id, prefix: String = host.pin.take(16),
                     extra: String? = null): NsdServiceInfo {
            val peer = Endpoint.parse(address)
            val info = NsdServiceInfo().apply {
                serviceType = PANE_NSD
                hostAddresses = listOfNotNull(peer.address, extra?.let { Endpoint.parse(it).address })
                port = peer.port
                setAttribute("v", "1")
                setAttribute("id", id)
                setAttribute("fp", prefix)
                setAttribute("pair", "44772")
                setAttribute("mtls", port.toString())
            }
            checkNotNull(nsd.listener).onServiceFound(info)
            main.idle()
            return info
        }

        fun connectWithPicker(auto: Boolean) {
            val peer = Endpoint.parse(lan)
            val permission = LocalNetworkPermissionController(37) { false }
            val txt = mapOf("v" to "1", "id" to pc.id, "fp" to host.pin.take(16),
                "pair" to "44772", "mtls" to peer.port.toString()).mapValues { it.value.toByteArray() }
            permission.picked(DiscoveryHint.parse(PANE_NSD, peer.address, peer.port, txt), network.handle)
            launch(permission)
            vm.rememberAutoConnect(auto)
            connect()
            assertEquals(LAN, vm.state.pathMode)
            assertEquals(LanGrant.PICKER, permission.grantForPath(peer, network.handle))
        }

        fun cellular() {
            network = NetworkAvailability(false, true, true, 2L)
            mode = "ipv4_direct"
        }

        fun monitored(path: DirectPathGuard) = object : MonitoredPath {
            override val guard = path
            override fun close() = guard.close()
        }

        override fun close() {
            store.clear()
            server.close()
            db.close()
        }
    }

    @Test fun silentMdnsFallsBackToPinnedSweepBeforeWanAndPersistsDriftOnRetry() = Fixture().use {
        with(it) {
            launch(LocalNetworkPermissionController(37) { true })
            timedOut = lan
            val changed = "192.168.8.100"
            val probes = ConcurrentLinkedQueue<String>()
            val probing = CountDownLatch(1)
            val release = CountDownLatch(1)
            var reachable = false
            vm.subnetSweep = LanSubnetSweep(vm.permission, { listOf(testSweepLink("192.168.8.98", 28)) }) {
                SweepTestSocket { ip ->
                    probes.add(ip)
                    if (!reachable || ip != changed) throw SocketTimeoutException()
                    probing.countDown()
                    assertTrue(release.await(3, TimeUnit.SECONDS))
                    server.port
                }
            }
            startRediscovery()
            main.idleFor(Duration.ofMillis(499))
            assertTrue(probes.isEmpty())
            await { !vm.state.busy }
            assertTrue(probes.contains(changed))
            assertEquals(ConnectDiagnosis.LAN_NOT_FOUND_ON_SUBNET, vm.state.diagnosis)
            assertEquals(lan, vm.lanAddress(pc.id))
            assertNull(nsd.listener)

            reachable = true
            vm.saveRemote(pc.id, ddns)
            vm.connect(pc, "", useSaved = true)
            await { probing.count == 0L }
            // Matching ID and prefix alone must not let another PC win the race.
            announce(fresh)
            release.countDown()
            await { !vm.state.busy }
            assertEquals(listOf(lan, lan, "$changed:44771"), attempts)
            assertEquals(2, nsd.starts)
            assertNull(nsd.listener)
            assertTrue(vm.state.available)
            assertEquals(ConnectDiagnosis.NONE, vm.state.diagnosis)
            assertEquals(LAN, vm.state.pathMode)
            assertEquals("$changed:44771", repo.hosts().single().lanHint)
            assertEquals("$changed:44771", vm.lanAddress(pc.id))
            assertEquals(2, server.requestCount) // diagnostics and shares, no HTTP from the sweep
        }
    }

    @Test fun ipv4OnlyPhysicalWanAllowsIpv6DialButCaptivePortalStopsItBeforeBinding() = Fixture().use {
        with(it) {
            val manager = checkNotNull(app.getSystemService(ConnectivityManager::class.java))
            val active = checkNotNull(manager.activeNetwork)
            val caps = ShadowNetworkCapabilities.newInstance().also {
                shadowOf(it).addTransportType(TRANSPORT_CELLULAR)
                shadowOf(it).addCapability(NET_CAPABILITY_INTERNET)
                shadowOf(it).addCapability(NET_CAPABILITY_NOT_VPN)
            }
            shadowOf(manager).setNetworkCapabilities(active, caps)
            network = networkAvailability(app)
            assertTrue(network.wan)
            assertFalse(network.hasGlobalIpv6)
            val states = mutableListOf<DirectPathState>()
            var binds = 0
            remoteMonitor = { target, callback ->
                AndroidPathMonitor(app, target, denied, callback, bindSocket = { _, _ ->
                    binds++
                    throw NoRouteToHostException("IPv4 only")
                }).also { states += it.guard.state }
            }
            RemoteEndpointStore(prefs).learn(pc.id, RemoteAccessInfo(enabled = true, endpoints = listOf(
                AdvertisedRemoteEndpoint("2408::2", "ipv6_direct", 44771, "IPv6"))))
            launch(denied)
            connect()
            assertEquals(VERIFIED_WAN_IPV6, states.single())
            assertEquals(1, binds)
            assertEquals(ConnectDiagnosis.PHONE_NO_IPV6, vm.state.diagnosis)

            shadowOf(caps).addCapability(NET_CAPABILITY_CAPTIVE_PORTAL)
            network = networkAvailability(app)
            assertFalse(network.wan)
            connect()
            assertEquals(PAUSED_PROXY_OR_REDIRECT_RISK, states.last())
            assertEquals(1, binds)
            assertEquals(ConnectDiagnosis.NONE, vm.state.diagnosis)
        }
    }

    @Test fun ipv6OnlyWanFailureDependsOnPhysicalPhoneConnectivity() = Fixture().use {
        with(it) {
            cellular()
            launch()
            remoteMonitor = { _, _ -> throw SocketTimeoutException() }
            vm.saveRemote(pc.id, "[2408::2]:44771")
            connect()
            assertEquals(ConnectDiagnosis.PHONE_NO_IPV6, vm.state.diagnosis)
            network = network.copy(hasGlobalIpv6 = true)
            connect()
            assertEquals(ConnectDiagnosis.WAN_INBOUND_BLOCKED_OR_OFFLINE, vm.state.diagnosis)
            RemoteEndpointStore(prefs).learn(pc.id, RemoteAccessInfo(enabled = true, natType = "symmetric"))
            connect()
            assertTrue(vm.state.symmetricNatHint)
            assertEquals(ConnectDiagnosis.SYMMETRIC_NAT, vm.state.diagnosis)
        }
    }

    @Test fun staleLanRetriesOnlyFreshMatchingHintsWithPinnedMutualTlsAndRemembersTheNewAddress() = Fixture().use {
        with(it) {
            launch(LocalNetworkPermissionController(37) { true })
            timedOut = lan
            startRediscovery()
            assertEquals(R.string.locating_computer, vm.state.message?.id)
            announce(lan)
            announce(id = "other")
            announce(prefix = host.pin.take(15) + if (host.pin[15] == '0') "1" else "0")
            assertEquals(listOf(lan), attempts)
            assertTrue(vm.discovered.isEmpty())
            announce()
            // No timer advance between discovery and starting verification of the new address.
            await(advanceTime = false) { attempts.size == 2 }
            assertEquals(listOf(lan, fresh), attempts)
            assertNull(nsd.listener)
            assertEquals(lan, vm.lanAddress(pc.id))
            await { !vm.state.busy }
            assertEquals(LAN, vm.state.pathMode)
            assertTrue(vm.state.available)
            assertNull(vm.state.message)
            val handshake = checkNotNull(server.takeRequest(1, TimeUnit.SECONDS)?.handshake)
            assertEquals(TlsVersion.TLS_1_3, handshake.tlsVersion)
            assertEquals(repo.identity.pin, handshake.peerCertificates.single().publicKey.encoded.sha256().hex())
            assertEquals(fresh, repo.hosts().single().lanHint)
            assertEquals(fresh, vm.lanAddress(pc.id))
            launch()
            assertEquals(fresh, vm.lanAddress(pc.id))
        }
    }

    @Test fun staleManualDiscoveryCannotOverrideTheFreshAddressOnTheNextConnect() = Fixture().use {
        with(it) {
            launch()
            vm.discovery.discover()
            announce(lan)
            assertEquals(lan, vm.discovered.single().business.authority())
            timedOut = lan
            startRediscovery()
            announce(lan, extra = fresh)
            await { !vm.state.busy }
            assertTrue(vm.state.available)
            connect()
            assertEquals(listOf(lan, fresh, fresh), attempts)
            assertNull(nsd.listener)
        }
    }

    @Test fun lateManualResolutionCannotOverrideAnEditButOtherHostsAndNewScansStillWork() = Fixture().use {
        with(it) {
            launch()
            vm.discovery.discover()
            nsd.delayResolution = true
            val old = announce(lan)
            val late = checkNotNull(nsd.pending)
            vm.saveLanAddress(pc.id, fresh)
            await { !vm.state.busy }
            assertEquals(fresh, vm.lanAddress(pc.id))
            nsd.delayResolution = false
            late.onServiceResolved(old)
            main.idle()
            announce(id = "other")
            assertEquals("other", vm.discovered.single().id)
            timedOut = lan
            connect()
            assertEquals(listOf(fresh), attempts)
            assertTrue(vm.state.available)
            assertEquals(1, nsd.starts)
            vm.back()
            vm.discovery.discover()
            announce(lan)
            assertEquals(lan, vm.discovered.single { it.id == pc.id }.business.authority())
        }
    }

    @Test fun evenAMatchingHintMustPassTheFullPinBeforeReplacingTheSavedAddress() = Fixture().use {
        with(it) {
            launch()
            vm.saveRemote(pc.id, ddns)
            timedOut = lan
            server.useHttps(serverTls(DeviceIdentity.generate(), repo.identity))
            startRediscovery()
            announce()
            await { !vm.state.busy }
            assertEquals(listOf(lan, fresh), attempts)
            assertEquals(R.string.host_key_changed, vm.state.message?.id)
            assertEquals(ConnectDiagnosis.NONE, vm.state.diagnosis)
            assertEquals(0, server.requestCount)
            assertEquals(lan, vm.lanAddress(pc.id))
            assertEquals(lan, repo.hosts().single().lanHint)
            assertNull(nsd.listener)
        }
    }

    @Test fun silentScanTimesOutBeforeSyncedWanAndCanOnlyRetryLanOnce() = Fixture().use {
        with(it) {
            launch()
            connect() // Sync the remote address over mTLS.
            timedOut = lan
            mode = "ipv4_direct"
            startRediscovery()
            main.idleFor(Duration.ofMillis(3499))
            assertNotNull(nsd.listener)
            assertEquals(listOf(lan, lan), attempts)
            main.idleFor(Duration.ofMillis(1))
            assertNull(nsd.listener)
            await(advanceTime = false) { attempts.size == 3 }
            assertEquals(listOf(lan, lan, ddns), attempts)
            await { !vm.state.busy }
            assertEquals(WAN_IPV4, vm.state.pathMode)
            assertEquals(lan, vm.lanAddress(pc.id))
            startRediscovery()
            timedOut = fresh
            announce()
            await { !vm.state.busy }
            assertEquals(listOf(lan, fresh, ddns), attempts.takeLast(3))
            assertEquals(WAN_IPV4, vm.state.pathMode)
            assertEquals(lan, vm.lanAddress(pc.id))
            assertEquals(2, nsd.starts)
            assertNull(nsd.listener)
        }
    }

    @Test fun discoveryStopsOnBackReplacementAndTimeoutAndIgnoresLateResolutions() = Fixture().use {
        with(it) {
            launch()
            timedOut = lan
            nsd.delayResolution = true
            startRediscovery()
            val info = announce()
            val late = checkNotNull(nsd.pending)
            vm.back()
            main.idle()
            assertNull(nsd.listener)
            assertNull(nsd.pending)
            assertFalse(vm.state.busy)
            startRediscovery()
            late.onServiceResolved(info)
            main.idle()
            assertEquals(listOf(lan, lan), attempts)
            vm.connect(pc, lan) // Even the same address is an explicit override.
            await { !vm.state.busy }
            assertNull(nsd.listener)
            assertEquals(2, nsd.starts)
            assertEquals(pc.id, vm.state.failedHost)
            connect()
            assertEquals(3, nsd.starts)
            assertNull(nsd.listener)
            assertEquals(lan, vm.state.failedEndpoint)
            assertEquals(pc.id, vm.state.failedHost)
        }
    }

    @Test fun lanRefusalsMalformedDiagnosticsAndWrongPinsNeverRediscoverOrTryWan() = Fixture().use {
        with(it) {
            launch()
            for (code in listOf(403, 401, 200)) {
                vm.saveRemote(pc.id, ddns)
                server.dispatcher = object : Dispatcher() {
                    override fun dispatch(request: RecordedRequest) = MockResponse.Builder().code(code).body("{}").build()
                }
                connect()
                val expected = when (code) {
                    403 -> R.string.route_refused
                    401 -> R.string.pairing_rejected
                    else -> R.string.operation_failed
                }
                assertEquals(expected, vm.state.message?.id)
            }
            server.useHttps(serverTls(DeviceIdentity.generate(), repo.identity))
            connect()
            assertEquals(R.string.host_key_changed, vm.state.message?.id)
            assertEquals(List(4) { lan }, attempts)
            assertEquals(0, nsd.starts)
        }
    }

    private fun assertTerminalDiagnostics(response: MockResponse) = Fixture().use {
        with(it) {
            launch()
            vm.saveRemote(pc.id, ddns)
            server.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest) = response
            }
            connect()
            assertEquals(0, nsd.starts)
            assertEquals(listOf(lan), attempts)
            assertEquals(1, server.requestCount)
            assertEquals(R.string.operation_failed, vm.state.message?.id)
        }
    }

    @Test fun malformedEpochDoesNotTriggerDiscoveryOrWan() = assertTerminalDiagnostics(
        MockResponse.Builder().code(200).addHeader("Pane-Media-Cache-Epoch", "invalid").body("{}").build())

    @Test fun oversizedDiagnosticsDoesNotTriggerDiscoveryOrWan() = assertTerminalDiagnostics(
        MockResponse.Builder().code(200).body(" ".repeat((2 shl 20) + 1)).build())

    @Test fun revokingDuringDiagnosticsStopsBeforeDiscoveryAndWan() = Fixture().use {
        with(it) {
            launch()
            vm.saveRemote(pc.id, ddns)
            server.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest) =
                    MockResponse.Builder().headersDelay(4, TimeUnit.SECONDS).body("{}").build()
            }
            vm.connect(pc, "")
            await { server.requestCount == 1 }
            repo.revoke(pc.id)
            await { !vm.state.busy }
            assertEquals(0, nsd.starts)
            assertEquals(listOf(lan), attempts)
            assertEquals(1, server.requestCount)
            assertEquals(HostStatus.REVOKED, repo.hosts().single().status)
            assertEquals(Connection.REVOKED, vm.state.connection)
            assertTrue(vm.state.computers.single().revoked)
        }
    }

    @Test fun revokingDuringDiscoveryStopsBeforeWan() = Fixture().use {
        with(it) {
            launch()
            vm.saveRemote(pc.id, ddns)
            timedOut = lan
            startRediscovery()
            repo.revoke(pc.id)
            await { !vm.state.busy }
            assertNull(nsd.listener)
            assertEquals(listOf(lan), attempts)
            assertEquals(Connection.REVOKED, vm.state.connection)
            assertTrue(vm.state.computers.single().revoked)
        }
    }

    @Test fun pickerGrantCannotStartASilentScanOrExpandToAnotherAddress() = Fixture().use {
        with(it) {
            connectWithPicker(auto = false)
            timedOut = lan
            mode = "ipv4_direct"
            connect()
            assertEquals(listOf(lan, lan, ddns), attempts)
            assertEquals(0, nsd.starts)
            assertEquals(WAN_IPV4, vm.state.pathMode)
        }
    }

    @Test fun explicitLanEditValidatesAndPersistsBeforeTheConnectionWithoutRecordingSuccess() = Fixture().use {
        with(it) {
            launch()
            for (bad in listOf("", "example.org", "example.org:443", "8.8.8.8", "127.0.0.1:44771",
                "192.168.8.103:0", "192.168.8.103:65536", "::1", "[240e::1]:443", "fd7a:115c:a1e0::1")) {
                vm.saveLanAddress(pc.id, bad, connectAfterSave = true)
                assertFalse(vm.state.busy)
                assertEquals(R.string.invalid_endpoint, vm.state.message?.id)
                assertEquals(lan, vm.lanAddress(pc.id))
            }
            assertTrue(attempts.isEmpty())
            for ((input, expected) in listOf("fd00::3" to "[fd00::3]:44771", "[fd00::4]:44772" to "[fd00::4]:44772",
                " 192.168.8.103 " to fresh)) {
                vm.saveLanAddress(pc.id, input)
                await { !vm.state.busy }
                val normalized = Endpoint.parse(expected).authority()
                assertEquals(normalized, vm.lanAddress(pc.id))
                assertEquals(normalized, repo.hosts().single().lanHint)
                assertNull(repo.hosts().single().lastConnectedAtUtc)
                assertTrue(prefs.getBoolean("verified_endpoint_pc", false))
                launch()
                assertEquals(normalized, vm.lanAddress(pc.id))
            }
            timedOut = lan
            vm.saveLanAddress(pc.id, lan.substringBefore(':'), connectAfterSave = true)
            await { !vm.state.busy }
            assertEquals(listOf(lan), attempts)
            assertEquals(lan, vm.lanAddress(pc.id))
            assertEquals(lan, repo.hosts().single().lanHint)
            assertNull(repo.hosts().single().lastConnectedAtUtc)
            assertEquals(0, nsd.starts)
        }
    }

    @Test fun manualKeyboardEntryUsesTheFailedComputerBeforeTheFirstPairedComputer() = Fixture().use {
        with(it) {
            repo.paired("primary", "A", host.pin, lan, ByteArray(32))
            launch()
            assertEquals("primary", vm.state.computers.first().id)
            timedOut = lan
            vm.connect(pc, lan)
            await { !vm.state.busy }
            assertEquals(pc.id, vm.state.failedHost)
            vm.connectManual(fresh.substringBefore(':'))
            await { !vm.state.busy }
            assertTrue(vm.isConnected(pc.id))
            assertEquals(listOf(lan, fresh), attempts)
            assertEquals(fresh, vm.lanAddress(pc.id))
            assertEquals(lan, vm.lanAddress("primary"))
        }
    }

    @Test fun homeSyncThenCellularSkipsLanAndUsesNetworkDnsWithPinnedMutualTls() = Fixture().use {
        with(it) {
            launch()
            connect()
            assertEquals(LAN, vm.state.pathMode)
            assertEquals(37L, vm.state.diagnostics?.rttMs)
            assertTrue(vm.state.diagnostics?.remoteAccess?.allowOverlay == true)
            assertTrue(prefs.getString("synced_remote_endpoints_pc", null)!!.contains("home.example.com"))
            repeat(2) { assertNotNull(server.takeRequest(1, TimeUnit.SECONDS)) }
            cellular()
            launch(denied)
            connect()
            assertEquals(listOf(lan, ddns), attempts)
            assertEquals(vm.state.message?.resolve(app), WAN_IPV4, vm.state.pathMode)
            assertEquals(lan, repo.hosts().single().lanHint)
            assertEquals(ddns, prefs.getString("last_working_remote_pc", null))
            assertEquals("ipv4_direct", prefs.getString("last_working_mode_pc", null))
            val request = checkNotNull(server.takeRequest(1, TimeUnit.SECONDS))
            assertEquals(TlsVersion.TLS_1_3, request.handshake!!.tlsVersion)
            assertEquals(repo.identity.pin, request.handshake!!.peerCertificates.single().publicKey.encoded.sha256().hex())
            assertEquals("wan,no-captive-portal", request.headers["Pane-Direct-Evidence"])
            assertEquals("not_required", request.headers["Pane-LAN-Permission"])
            assertTrue(request.headers["Pane-Client-Endpoint"]!!.startsWith("127.0.0.1:"))
            assertEquals("127.0.0.1:${server.port}", request.headers["Pane-Server-Endpoint"])
            assertEquals(request.headers["Pane-Server-Endpoint"], vm.state.activeEndpoint)
        }
    }

    @Test fun externalWifiFallsBackAndRefreshKeepsLegacyButClearsDisabledSync() = Fixture().use {
        with(it) {
            launch()
            connect()
            lanReachable = false
            mode = "ipv6_direct"
            connect()
            assertEquals(listOf(lan, lan, ddns), attempts)
            assertEquals(WAN_IPV6, vm.state.pathMode)
            assertEquals(lan, repo.hosts().single().lanHint)
            advertise = null
            mode = "overlay_direct"
            vm.refresh()
            await { !vm.state.busy }
            assertEquals(OVERLAY, vm.state.pathMode)
            assertEquals(ddns, vm.remoteAddresses(pc.id).candidates.single().authority())
            advertise = false
            vm.refresh()
            await { !vm.state.busy }
            assertTrue(vm.remoteAddresses(pc.id).candidates.isEmpty())
            assertFalse(prefs.contains("synced_remote_endpoints_pc"))
            assertFalse(prefs.contains("last_working_remote_pc"))
        }
    }

    @Test fun manualOverrideSurvivesRestartWithoutSyncAndIsRemovedWithThePairing() = Fixture().use {
        with(it) {
            advertise = null
            cellular()
            launch(denied)
            vm.saveRemote(pc.id, ddns)
            launch(denied)
            connect()
            assertEquals(listOf(ddns), attempts)
            assertTrue(vm.state.available)
            assertEquals(ddns, vm.remoteAddresses(pc.id).manual)
            assertEquals(lan, vm.lanAddress(pc.id))
            vm.retire(pc.id)
            await { !vm.state.busy }
            assertTrue(vm.state.computers.single().revoked)
            assertFalse(prefs.contains("manual_remote_endpoint_pc"))
            assertFalse(prefs.contains("last_working_mode_pc"))
        }
    }

    @Test fun android17InitialPermissionPromptDoesNotCancelAutoConnectAfterUnlock() = Fixture().use {
        with(it) {
            launch()
            connect()
            vm.rememberAutoConnect(true)
            cellular()
            launch(LocalNetworkPermissionController(37) { false }, unlock = true)
            await { attempts.size == 2 && !vm.state.busy }
            assertEquals(listOf(lan, ddns), attempts)
            assertEquals(WAN_IPV4, vm.state.pathMode)
            assertEquals(LanPermission.PROMPT_REQUIRED, vm.grant)
        }
    }

    @Test fun routeRefusalPreservesPairingAndManualOverrideForRetryWithoutProbingOtherTargets() = Fixture().use {
        with(it) {
            launch()
            connect()
            val manual = "override.example.net:${server.port}"
            vm.saveRemote(pc.id, manual)
            cellular()
            status = 403
            connect()
            assertEquals(listOf(lan, manual), attempts)
            assertEquals(Connection.UNVERIFIED, vm.state.connection)
            assertEquals(R.string.route_refused, vm.state.message?.id)
            assertEquals(HostStatus.PAIRED, repo.hosts().single().status)
            assertNull(vm.state.handoffHost)
            val stored = RemoteEndpointStore(prefs).read(pc.id)
            assertEquals(manual, stored.manual)
            assertEquals(listOf(manual, ddns), stored.candidates.map { target -> target.authority() })
            status = 200
            connect()
            assertEquals(listOf(lan, manual, manual), attempts)
            assertEquals(WAN_IPV4, vm.state.pathMode)
            assertEquals(manual, vm.remoteAddresses(pc.id).last)
            advertise = false
            vm.refresh()
            await { !vm.state.busy }
            assertFalse(prefs.contains("synced_remote_endpoints_pc"))
            assertEquals(manual, vm.remoteAddresses(pc.id).manual)
            assertEquals(manual, vm.remoteAddresses(pc.id).last)
        }
    }

    @Test fun confirmedRevocationForgetsEveryRemoteAddressAndStopsThePlan() = Fixture().use {
        with(it) {
            launch()
            connect()
            val manual = "override.example.net:${server.port}"
            vm.saveRemote(pc.id, manual)
            cellular()
            connect()
            assertEquals(manual, vm.remoteAddresses(pc.id).last)
            val stale = report
            vm.rememberAutoConnect(true)
            status = 401
            connect()
            stale(OFFLINE)
            main.idleFor(Duration.ofSeconds(3))
            assertEquals(listOf(lan, manual, manual), attempts)
            assertEquals(Connection.REVOKED, vm.state.connection)
            assertNull(vm.state.handoffHost)
            assertEquals(RemoteAddresses(), vm.remoteAddresses(pc.id))
            assertEquals(RemoteAddresses(), RemoteEndpointStore(prefs).read(pc.id))
        }
    }

    @Test fun stalledLanProbeTimesOutAndFallsBackToTheCustomAddress() = Fixture().use {
        with(it) {
            launch()
            vm.saveRemote(pc.id, ddns)
            mode = "ipv4_direct"
            val normal = server.dispatcher
            server.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    if (request.headers["Pane-Direct-Evidence"]?.startsWith("interfaces,") == true)
                        return MockResponse.Builder().headersDelay(4, TimeUnit.SECONDS).code(503).build()
                    return normal.dispatch(request)
                }
            }
            connect()
            assertEquals(listOf(lan, ddns), attempts)
            assertEquals(WAN_IPV4, vm.state.pathMode)
            assertEquals(lan, repo.hosts().single().lanHint)
        }
    }

    @Test fun portalOrRepositoryRevocationCancelsInFlightWanRequests() = Fixture().use {
        with(it) {
            val pool = Executors.newSingleThreadExecutor()
            try {
                server.dispatcher = object : Dispatcher() {
                    override fun dispatch(request: RecordedRequest) = MockResponse.Builder()
                        .bodyDelay(4, TimeUnit.SECONDS).body("{}").build()
                }
                for (revoke in listOf(false, true)) {
                    DirectPathGuard(RemoteTarget.parse(ddns), denied, testLoopback = true).use { guard ->
                        val cellular = Evidence(networkHandle = 5L, cellular = true, vpn = false, internet = true,
                            redirect = false, bindNetwork = {}, resolve = { listOf(InetAddress.getByName("127.0.0.1")) })
                        guard.changed { cellular }
                        BusinessClient.connect(repo, pc.id, guard) {}.use { client ->
                            val blocked = pool.submit<Boolean> {
                                try { client.diagnostics(); false } catch (_: IOException) { true }
                            }
                            assertNotNull(server.takeRequest(3, TimeUnit.SECONDS))
                            if (revoke) repo.revoke(pc.id) else guard.reevaluate { cellular.copy(redirect = true) }
                            assertTrue(blocked.get(2, TimeUnit.SECONDS))
                            assertThrows(IOException::class.java) { client.diagnostics() }
                        }
                    }
                }
            } finally { pool.shutdownNow() }
        }
    }

    @Test fun blockedIpv6StaggersToAllowedOverlayAndRetiresTheLostMonitorBeforePublishing() = Fixture().use {
        with(it) {
            cellular()
            mode = "overlay_direct"
            advertise = null
            val overlay = "100.64.2.3"
            val addresses = RemoteEndpointStore(prefs)
            addresses.learn(pc.id, RemoteAccessInfo(true, true, endpoints = listOf(
                AdvertisedRemoteEndpoint("240e::1", "ipv6_direct", 443, ""),
                AdvertisedRemoteEndpoint("240e::2", "ipv6_direct", 443, ""),
                AdvertisedRemoteEndpoint(overlay, "overlay_direct", server.port, "Tailscale"))))
            val entered = java.util.concurrent.CountDownLatch(1)
            var stale: ((DirectPathState) -> Unit)? = null
            val closed = mutableListOf<TransportPathMode>()
            remoteMonitor = { target, callback ->
                // Keep both sockets on loopback. Block the first before connect until cancellation closes it.
                val path = if (target.mode == WAN_IPV6) {
                    stale = callback
                    DirectPathGuard(RemoteTarget.parse(ddns, WAN_IPV6), denied, testLoopback = true).apply {
                        changed {
                            Evidence(networkHandle = 2L, internet = true, cellular = true, vpn = false,
                                redirect = false, resolve = { listOf(InetAddress.getByName("127.0.0.1")) },
                                bindNetwork = { socket ->
                                    entered.countDown()
                                    val limit = System.nanoTime() + TimeUnit.SECONDS.toNanos(4)
                                    while (!socket.isClosed && System.nanoTime() < limit) Thread.sleep(2)
                                    throw SocketTimeoutException()
                                })
                        }
                    }
                } else loopbackGuard(server.port)
                object : MonitoredPath {
                    override val guard = path
                    override fun close() {
                        closed += target.mode
                        guard.close()
                    }
                }
            }
            launch()
            vm.connect(pc, "")
            await(false) { entered.count == 0L }
            main.idleFor(Duration.ofMillis(249))
            assertEquals(listOf("[240e::1]:443"), attempts)
            val start = System.nanoTime()
            main.idleFor(Duration.ofMillis(1))
            await(false) { !vm.state.busy }
            assertTrue("alternate missed the one-second budget", System.nanoTime() - start < 750_000_000L)
            assertEquals(listOf("[240e::1]:443", "$overlay:${server.port}"), attempts)
            assertEquals(listOf(WAN_IPV6), closed)
            assertEquals(OVERLAY, vm.state.pathMode)
            assertEquals("$overlay:${server.port}", addresses.read(pc.id).last)
            assertEquals(2, server.requestCount)
            checkNotNull(stale)(OFFLINE)
            main.idle()
            assertTrue(vm.state.available)
            vm.pairingScreen()
            assertEquals(listOf(WAN_IPV6, OVERLAY), closed)
        }
    }

    @Test fun verifiedWanCallDeadlineSurfacesTheSymmetricNatHintWithoutLosingThePairing() = Fixture().use {
        with(it) {
            cellular()
            RemoteEndpointStore(prefs).learn(pc.id, RemoteAccessInfo(enabled = true,
                customEndpoint = ddns, natType = "symmetric"))
            server.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest) =
                    MockResponse.Builder().headersDelay(9, TimeUnit.SECONDS).code(503).build()
            }
            launch()
            connect()
            assertTrue(vm.state.symmetricNatHint)
            assertEquals(listOf(WAN_IPV4), vm.state.tried)
            assertEquals(HostStatus.PAIRED, repo.hosts().single().status)
            assertEquals(1, server.requestCount)
        }
    }

    @Test fun onlyConfirmedCallDeadlinesCanBeClassifiedAsUnreachable() {
        val call = MediaCall()
        val deadline = java.io.InterruptedIOException("timeout")
        assertTrue(deadline.isCallDeadline(true, call))
        assertFalse(deadline.isCallDeadline(false, call))
        assertFalse(java.io.InterruptedIOException("interrupted").isCallDeadline(true, call))
        for (error in listOf(HostKeyChangedException(), javax.net.ssl.SSLException("TLS"),
            java.net.ProtocolException("protocol"), InvalidResponse("invalid"), LanFailure(401), LanFailure(403))) {
            assertFalse(java.io.InterruptedIOException("timeout").apply { initCause(error) }.isCallDeadline(true, call))
        }
        call.cancel()
        assertFalse(deadline.isCallDeadline(true, call))
    }

    @Test fun wrongRemotePinDoesNotSendAnyBusinessRequestOrFallBack() = Fixture().use {
        with(it) {
            launch()
            vm.saveRemote(pc.id, ddns)
            RemoteEndpointStore(prefs).learn(pc.id, RemoteAccessInfo(enabled = true,
                customEndpoint = "backup.example.com:${server.port}"))
            cellular()
            server.useHttps(serverTls(DeviceIdentity.generate(), repo.identity))
            connect()
            assertEquals(Connection.UNVERIFIED, vm.state.connection)
            assertEquals(R.string.host_key_changed, vm.state.message?.id)
            assertEquals(0, server.requestCount)
        }
    }

    private fun pickerHandoff(pickerFirst: Boolean, auto: Boolean) = Fixture().use {
        with(it) {
            connectWithPicker(auto)
            val oldRoute = report
            cellular()
            if (pickerFirst) vm.discovery.stop() else oldRoute(OFFLINE)
            main.idle()
            assertThrows(IOException::class.java) { lanGuard.requirePath() }
            assertEquals(pc.id, vm.state.handoffHost)
            assertTrue(vm.state.handoffRemoteOnly)
            if (pickerFirst) oldRoute(OFFLINE) else vm.discovery.stop()
            main.idle()
            assertEquals(LanPermission.REVOKED_AT_RUNTIME, vm.grant)
            assertEquals(pc.id, vm.state.handoffHost)
            assertEquals(ddns, vm.remoteAddresses(pc.id).candidates.single().authority())
            if (!auto) {
                main.idleFor(Duration.ofSeconds(3))
                assertEquals(listOf(lan), attempts)
                vm.switchToRemote()
            }
            await { attempts.size >= 2 && !vm.state.busy }
            oldRoute(PAUSED_LAN_PERMISSION_MISSING)
            main.idleFor(Duration.ofSeconds(3))
            assertEquals(listOf(lan, ddns), attempts)
            assertEquals(WAN_IPV4, vm.state.pathMode)
            assertNull(vm.state.handoffHost)
        }
    }

    @Test fun pickerLostFirstAllowsManualRemoteSwitch() = pickerHandoff(pickerFirst = true, auto = false)
    @Test fun networkLostFirstAllowsManualRemoteSwitch() = pickerHandoff(pickerFirst = false, auto = false)
    @Test fun pickerLostFirstAutoConnectsOnce() = pickerHandoff(pickerFirst = true, auto = true)
    @Test fun networkLostFirstAutoConnectsOnce() = pickerHandoff(pickerFirst = false, auto = true)

    @Test fun pickerHandoffWaitsForUsableInternetAndRetiringTheHostCancelsRecovery() = Fixture().use {
        with(it) {
            connectWithPicker(auto = true)
            vm.saveRemote(pc.id, "override.example.net:${server.port}")
            val oldRoute = report
            network = NetworkAvailability(false, false, false, null)
            vm.discovery.stop()
            main.idleFor(Duration.ofSeconds(3))
            vm.switchToRemote()
            assertEquals(pc.id, vm.state.handoffHost)
            assertEquals(listOf(lan), attempts)
            vm.retire(pc.id)
            await { !vm.state.busy }
            cellular()
            oldRoute(OFFLINE)
            main.idleFor(Duration.ofSeconds(3))
            vm.switchToRemote()
            assertEquals(Connection.REVOKED, vm.state.connection)
            assertEquals(HostStatus.REVOKED, repo.hosts().single().status)
            assertNull(vm.state.handoffHost)
            assertEquals(RemoteAddresses(), RemoteEndpointStore(prefs).read(pc.id))
            assertEquals(listOf(lan), attempts)
        }
    }

    @Test fun handoffCanBeManualOrAutomaticallyReconnectOnceInEitherDirection() = Fixture().use {
        with(it) {
            launch()
            connect()
            cellular()
            report(PAUSED_INSUFFICIENT_EVIDENCE)
            main.idleFor(Duration.ofSeconds(2))
            assertEquals(pc.id, vm.state.handoffHost)
            assertEquals(listOf(lan), attempts)
            vm.switchToRemote()
            await { !vm.state.busy }
            assertEquals(WAN_IPV4, vm.state.pathMode)
            vm.rememberAutoConnect(true)
            mode = "lan"
            network = NetworkAvailability(true, true, true, 3L)
            report(PAUSED_NETWORK_CHANGE)
            await { attempts.size == 3 && !vm.state.busy }
            assertEquals(LAN, vm.state.pathMode)
            cellular()
            report(OFFLINE)
            await { attempts.size == 4 && !vm.state.busy }
            main.idleFor(Duration.ofSeconds(15))
            assertEquals(listOf(lan, ddns, lan, ddns), attempts)
            assertEquals(WAN_IPV4, vm.state.pathMode)
        }
    }
}
