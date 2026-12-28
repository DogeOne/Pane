package dev.pane.app

import android.net.ConnectivityManager
import android.net.IpPrefix
import android.net.LinkAddress
import android.net.LinkProperties
import android.net.NetworkCapabilities
import android.net.NetworkCapabilities.*
import android.net.ProxyInfo
import android.net.RouteInfo
import android.net.nsd.NsdManager
import android.net.nsd.NsdServiceInfo
import dev.pane.app.lan.*
import dev.pane.app.netguard.*
import dev.pane.app.netguard.DirectPathState.*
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
import java.io.IOException
import java.net.InetAddress
import java.net.Socket

internal fun verifiedEvidence(local: String = "192.168.4.7", bits: Int = 24): Evidence {
    val prefix = Prefix(InetAddress.getByName(local), bits)
    return Evidence(lanInterface = true, local = listOf(prefix), routes = listOf(Route(prefix, true)),
        proxy = false, vpn = false, redirect = false)
}

@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35], manifest = Config.NONE)
@ConscryptMode(ConscryptMode.Mode.OFF)
class LanTest {
    private val text = "192.168.4.8:44771"
    private val peer = Endpoint.parse(text)
    private var granted = false
    private val permission = LocalNetworkPermissionController(37) { granted }
    private val legacy = LocalNetworkPermissionController(36) { false }
    private val validTxt = mapOf("v" to "1", "id" to "pc", "fp" to "0123456789abcdef",
        "pair" to "44772", "mtls" to "44771").mapValues { it.value.toByteArray() }

    @Test fun versionGrantDenialAndRuntimeRevocation() {
        assertEquals(LanPermission.NOT_REQUIRED, legacy.state)
        assertEquals(peer, legacy.manual(text))
        assertEquals(LanPermission.UNKNOWN, permission.state)
        permission.refresh()
        assertEquals(LanPermission.PROMPT_REQUIRED, permission.state)
        permission.result(false, true)
        assertEquals(LanPermission.DENIED, permission.state)
        assertThrows(IllegalStateException::class.java) { permission.manual(text) }
        permission.result(false, false)
        assertEquals(LanPermission.PERMANENTLY_DENIED, permission.state)
        granted = true
        permission.result(true, false)
        assertEquals(LanPermission.GRANTED, permission.state)
        assertEquals(peer, permission.manual(text))
        var discovering = permission.grant() != null
        permission.observe { if (permission.grant() == null) discovering = false }
        val guard = DirectPathGuard(peer, permission)
        guard.changed { verifiedEvidence() }
        assertEquals("granted", guard.requirePath().grant.header)
        var cancelled = false
        guard.onPause { cancelled = true }
        granted = false
        assertThrows(IOException::class.java) { guard.requirePath() }
        assertEquals(LanPermission.REVOKED_AT_RUNTIME, permission.state)
        assertTrue(cancelled)
        assertFalse(discovering)
        assertThrows(IllegalStateException::class.java) { permission.manual(text) }
        assertEquals(PAUSED_LAN_PERMISSION_MISSING, guard.state)
    }

    @Test fun pickerDoesNotGrantGeneralDiscoveryOrManualSockets() {
        val hint = DiscoveryHint.parse("_pane._tcp.local.", peer.address, peer.port, validTxt)
        assertFalse(hint.grantsAuthorization)
        permission.picked(hint)
        assertEquals(LanPermission.SYSTEM_PICKER_GRANTED, permission.state)
        assertNull(permission.grant())
        assertEquals(LanGrant.PICKER, permission.grant(peer))
        assertEquals(LanGrant.PICKER, permission.grant(hint.pairing))
        assertNull(permission.grant(peer.copy(port = 443)))
        assertNull(permission.grant(Endpoint.parse("192.168.4.9:44771")))
        assertThrows(IllegalStateException::class.java) { permission.manual(text) }
        permission.revoked()
        assertNull(permission.grant(peer))
        assertThrows(IllegalArgumentException::class.java) { DiscoveryHint.parse("_pane._tcp.", peer.address, 1, validTxt) }
        assertThrows(IllegalArgumentException::class.java) { DiscoveryHint.parse("_other._tcp.", peer.address, peer.port, validTxt) }
    }

    @Test fun onlyNumericLocalHints() {
        assertEquals(80, Endpoint.parse("[fd00::1]:80").port)
        for (bad in listOf("example.com:1", "1.2.3.4:80", "127.0.0.1:8", "10.0.0.2:65536",
            "10.0.0.2:0", "10.0.0.09:1", "0.0.0.0:80", "[::1]:4", "10.1.1.1:8/path")) {
            assertThrows(Exception::class.java) { Endpoint.parse(bad) }
        }
    }

    @Test fun acceptsAndroidResolvedAndAdvertisedPaneTypes() {
        for (type in listOf("._pane._tcp", "_pane._tcp.", "_pane._tcp.local.")) {
            assertEquals(peer, DiscoveryHint.parse(type, peer.address, peer.port, validTxt).business)
        }
        for (type in listOf("._other._tcp", "_pane._udp.", "_pane._tcp.example.")) {
            assertThrows(IllegalArgumentException::class.java) { DiscoveryHint.parse(type, peer.address, peer.port, validTxt) }
        }
    }

    private fun pickerService() = NsdServiceInfo().apply {
        serviceName = "Pane PC"
        serviceType = "._pane._tcp"
        hostAddresses = listOf(peer.address)
        port = peer.port
        network = ShadowNetwork.newInstance(42)
        validTxt.forEach { (k, v) -> setAttribute(k, v.decodeToString()) }
    }

    private class FakeSubscriptions : ServiceSubscriptions {
        private var picker: NsdManager.ServiceInfoCallback? = null
        var live: NsdManager.ServiceInfoCallback? = null
            private set
        var denyWatch = false
        var watched: NsdServiceInfo? = null
            private set

        override fun showPicker(callback: NsdManager.ServiceInfoCallback) {
            check(picker == null && live == null)
            picker = callback
        }

        override fun watch(service: NsdServiceInfo, callback: NsdManager.ServiceInfoCallback) {
            check(live == null && callback !== picker)
            if (denyWatch) throw SecurityException()
            watched = service
            live = callback
        }

        override fun unregister(callback: NsdManager.ServiceInfoCallback) {
            when (callback) {
                picker -> picker = null
                live -> live = null
                else -> return
            }
            callback.onServiceInfoCallbackUnregistered()
        }

        fun select(service: NsdServiceInfo, pickerError: Int? = null) {
            val callback = checkNotNull(picker)
            callback.onServiceUpdated(service)
            if (picker == null) return // Registration failed synchronously.
            picker = null
            if (pickerError == null) callback.onServiceInfoCallbackUnregistered()
            else callback.onServiceInfoCallbackRegistrationFailed(pickerError)
        }

        fun withdraw() {
            check(picker == null)
            checkNotNull(live).onServiceLost()
        }

        fun disconnect(code: Int?) {
            val callback = checkNotNull(live)
            live = null
            if (code == null) callback.onServiceInfoCallbackUnregistered()
            else callback.onServiceInfoCallbackRegistrationFailed(code)
        }
    }

    @Test fun liveServiceLossAfterPickerUnregisterCancelsVerifiedPathWithoutNetworkChange() {
        val service = pickerService()
        val network = checkNotNull(service.network)
        val subscriptions = FakeSubscriptions()
        val found = mutableListOf<DiscoveryHint>()
        AndroidDiscovery(RuntimeEnvironment.getApplication(), permission, { found.add(it) }, { fail() }).use { nsd ->
            nsd.pick(subscriptions)
            subscriptions.select(service)
            assertSame(service, subscriptions.watched)
            assertEquals(LanPermission.SYSTEM_PICKER_GRANTED, permission.state)
            assertEquals(LanGrant.PICKER, permission.grantForPath(found.single().pairing, network.networkHandle))
            assertEquals(LanGrant.PICKER, permission.grantForPath(peer, network.networkHandle))
            assertNull(permission.grantForPath(peer, ShadowNetwork.newInstance(43).networkHandle))
            DirectPathGuard(peer, permission).use { guard ->
                guard.changed { verifiedEvidence().copy(networkHandle = network.networkHandle) }
                assertEquals(VERIFIED_LAN, guard.state)
                var cancelled = false
                guard.onPause { cancelled = true }
                subscriptions.withdraw()
                assertEquals(LanPermission.REVOKED_AT_RUNTIME, permission.state)
                assertNull(permission.grant(peer))
                assertNull(subscriptions.live)
                assertTrue(cancelled)
                assertEquals(PAUSED_LAN_PERMISSION_MISSING, guard.state)
                assertThrows(IOException::class.java) { guard.requirePath() }
            }
        }
    }

    @Test fun pickerErrorDoesNotDetachLiveSubscriptionUnlessAccessDenied() {
        val subscriptions = FakeSubscriptions()
        var failures = 0
        AndroidDiscovery(RuntimeEnvironment.getApplication(), permission, {}, { failures++ }).use { nsd ->
            nsd.pick(subscriptions)
            subscriptions.select(pickerService(), NsdManager.FAILURE_INTERNAL_ERROR)
            assertEquals(LanPermission.SYSTEM_PICKER_GRANTED, permission.state)
            assertNotNull(subscriptions.live)
            nsd.stop()
            assertNull(permission.grant(peer))
            assertNull(subscriptions.live)
            nsd.pick(subscriptions)
            subscriptions.select(pickerService(), NsdManager.FAILURE_PERMISSION_DENIED)
            assertEquals(LanPermission.REVOKED_AT_RUNTIME, permission.state)
            assertNull(subscriptions.live)
            assertEquals(2, failures)
        }
    }

    @Test fun liveUpdatesMustRetainBothEndpointsAndSelectedNetwork() {
        val subscriptions = FakeSubscriptions()
        val other = InetAddress.getByName("192.168.4.9")
        AndroidDiscovery(RuntimeEnvironment.getApplication(), permission, {}, { fail() }).use { nsd ->
            for (invalid in listOf(
                pickerService().apply { hostAddresses = listOf(other) },
                pickerService().apply { network = ShadowNetwork.newInstance(43) },
                pickerService().apply { network = null },
                pickerService().apply { setAttribute("pair", "44773") },
                pickerService().apply { port = 44774; setAttribute("mtls", "44774") },
                pickerService().apply { setAttribute("id", "other") }
            )) {
                nsd.pick(subscriptions)
                subscriptions.select(pickerService())
                val live = checkNotNull(subscriptions.live)
                live.onServiceUpdated(pickerService().apply { hostAddresses = listOf(other, peer.address) })
                assertEquals(LanPermission.SYSTEM_PICKER_GRANTED, permission.state)
                assertNull(permission.grant(peer.copy(address = other)))
                live.onServiceUpdated(invalid)
                assertEquals(LanPermission.REVOKED_AT_RUNTIME, permission.state)
                assertNull(subscriptions.live)
            }
        }
    }

    @Test fun unexpectedLiveUnregistrationRegistrationFailureAndDenialRevokeSelection() {
        val subscriptions = FakeSubscriptions()
        var failures = 0
        var found = 0
        AndroidDiscovery(RuntimeEnvironment.getApplication(), permission, { found++ }, { failures++ }).use { nsd ->
            for (code in listOf(null, NsdManager.FAILURE_INTERNAL_ERROR, NsdManager.FAILURE_PERMISSION_DENIED)) {
                nsd.pick(subscriptions)
                subscriptions.select(pickerService())
                assertEquals(LanPermission.SYSTEM_PICKER_GRANTED, permission.state)
                subscriptions.disconnect(code)
                assertEquals(LanPermission.REVOKED_AT_RUNTIME, permission.state)
                assertNull(subscriptions.live)
            }
            subscriptions.denyWatch = true
            nsd.pick(subscriptions)
            subscriptions.select(pickerService())
            assertEquals(LanPermission.REVOKED_AT_RUNTIME, permission.state)
            assertNull(subscriptions.live)
            assertEquals(3, found)
            assertEquals(4, failures)
        }
    }

    @Test fun reselectionDiscoveryAndCloseDisposeLiveCallbacksAndIgnoreStaleEvents() {
        val subscriptions = FakeSubscriptions()
        var failures = 0
        AndroidDiscovery(RuntimeEnvironment.getApplication(), permission, {}, { failures++ }).use { nsd ->
            nsd.pick(subscriptions)
            subscriptions.select(pickerService())
            val stale = checkNotNull(subscriptions.live)
            nsd.pick(subscriptions)
            assertNull(subscriptions.live)
            subscriptions.select(pickerService())
            stale.onServiceLost()
            stale.onServiceInfoCallbackUnregistered()
            assertEquals(LanPermission.SYSTEM_PICKER_GRANTED, permission.state)
            nsd.discover()
            assertNull(subscriptions.live)
            assertNull(permission.grant(peer))
            assertEquals(1, failures) // General discovery still requires broad access.
            nsd.pick(subscriptions)
            subscriptions.select(pickerService())
            assertNotNull(subscriptions.live)
        }
        assertNull(subscriptions.live)
        assertNull(permission.grant(peer))
    }

    @Test fun sameSubnetCannotTransferPickerGrantToAnotherNetwork() {
        val hint = DiscoveryHint.parse("_pane._tcp.", peer.address, peer.port, validTxt)
        permission.picked(hint, 42L)
        DirectPathGuard(peer, permission).use { guard ->
            val first = verifiedEvidence().copy(networkHandle = 42L)
            guard.changed { first }
            assertEquals(LanGrant.PICKER, guard.requirePath().grant)
            guard.changed { first.copy(networkHandle = 43L) }
            assertEquals(PAUSED_LAN_PERMISSION_MISSING, guard.state)
            assertThrows(IOException::class.java) { guard.requirePath() }
            guard.changed { first.copy(networkHandle = null) }
            assertThrows(IOException::class.java) { guard.requirePath() }
            permission.networkLost(43L)
            guard.changed { first }
            assertEquals(VERIFIED_LAN, guard.state)
            permission.networkLost(42L)
            assertEquals(LanPermission.REVOKED_AT_RUNTIME, permission.state)
            assertThrows(IOException::class.java) { guard.requirePath() }
        }
    }

    @Test fun requiresIndependentPositiveEvidence() {
        val guard = DirectPathGuard(peer, legacy)
        val facts = verifiedEvidence()
        val fallback = Route(Prefix(InetAddress.getByName("0.0.0.0"), 0), false)
        val conflict = Route(Prefix(peer.address, 32), false)
        for (bad in listOf(Evidence(vpn = false), facts.copy(local = emptyList()), facts.copy(lanInterface = false),
            facts.copy(routes = listOf(fallback)), facts.copy(routes = facts.routes + conflict),
            facts.copy(proxy = null), facts.copy(redirect = null), facts.copy(vpn = null),
            verifiedEvidence("192.168.5.1"), verifiedEvidence("0.0.0.0"))) {
            guard.changed { bad }
            assertEquals(PAUSED_INSUFFICIENT_EVIDENCE, guard.state)
            assertThrows(IOException::class.java) { guard.requirePath() }
        }
        for (bad in listOf(facts.copy(proxy = true), facts.copy(vpn = true), facts.copy(redirect = true))) {
            guard.changed { bad }
            assertEquals(PAUSED_PROXY_OR_REDIRECT_RISK, guard.state)
        }
        guard.changed { Evidence(online = false) }
        assertEquals(OFFLINE, guard.state)
        val missing = DirectPathGuard(peer, permission)
        missing.changed { facts }
        assertEquals(PAUSED_LAN_PERMISSION_MISSING, missing.state)
        val loop = DirectPathGuard(Endpoint(InetAddress.getByName("127.0.0.1"), 1000), legacy)
        loop.changed { verifiedEvidence("127.0.0.1", 8) }
        assertEquals(PAUSED_INSUFFICIENT_EVIDENCE, loop.state)
    }

    @Test fun pausesBeforeRecheckAndNeverPublishesStaleResults() {
        val guard = DirectPathGuard(peer, legacy)
        guard.changed { verifiedEvidence() }
        val first = guard.requirePath()
        assertEquals("interfaces,routes,no-proxy,no-redirect", first.evidence)
        assertEquals(VERIFIED_LAN, guard.state)
        var cancelled = 0
        guard.onPause { assertEquals(PAUSED_NETWORK_CHANGE, guard.state); cancelled++ }
        guard.changed { assertEquals(1, cancelled); verifiedEvidence() }
        assertThrows(IOException::class.java) { guard.requirePath(first) }
        guard.changed {
            guard.changed { Evidence() }
            verifiedEvidence()
        }
        assertEquals(PAUSED_INSUFFICIENT_EVIDENCE, guard.state)
        guard.changed { error("secret URL or SDP") }
        assertFalse(guard.state.diagnostic.contains("secret"))
    }

    @Test fun verifiedRouteAndSourceSetsIgnoreOrderButChangesRetireOldRequests() {
        val gateway = Route(Prefix(InetAddress.getByName("0.0.0.0"), 0), false, InetAddress.getByName("192.168.4.1"))
        val wifi = verifiedEvidence().copy(networkHandle = 42L, interfaceName = "wlan0", wifi = true, bindNetwork = {})
        var facts = wifi.copy(local = wifi.local + verifiedEvidence("192.168.4.9").local, routes = wifi.routes + gateway)
        DirectPathGuard(peer, legacy).use { guard ->
            guard.reevaluate { facts }
            val original = guard.requirePath()
            val reports = mutableListOf<DirectPathState>()
            var cancelled = 0
            guard.onPause { cancelled++ }
            guard.reevaluate({ reports.add(it) }) {
                facts.copy(local = facts.local.reversed(), routes = facts.routes.reversed(), bindNetwork = {})
            }
            assertSame(original, guard.requirePath(original))
            assertTrue(reports.isEmpty())
            assertEquals(0, cancelled)

            fun change(next: Evidence) {
                val before = guard.requirePath()
                val count = cancelled
                reports.clear()
                guard.reevaluate({ reports.add(it) }) { next }
                assertEquals(count + 1, cancelled)
                assertEquals(listOf(PAUSED_NETWORK_CHANGE, VERIFIED_LAN), reports)
                assertThrows(IOException::class.java) { guard.requirePath(before) }
                facts = next
            }
            change(facts.copy(routes = wifi.routes + gateway.copy(gateway = InetAddress.getByName("192.168.4.2"))))
            change(facts.copy(local = facts.local.drop(1)))
            change(facts.copy(interfaceName = "wlan1"))
            change(facts.copy(networkHandle = 43L))
            assertEquals(InetAddress.getByName("192.168.4.9"), guard.requirePath().local)
        }
    }

    @Test fun pickerRevocationDuringRecheckPreventsPublishingStaleEvidence() {
        val hint = DiscoveryHint.parse("_pane._tcp.", peer.address, peer.port, validTxt)
        permission.picked(hint, 42L)
        DirectPathGuard(peer, permission).use { guard ->
            val wifi = verifiedEvidence().copy(networkHandle = 42L)
            guard.reevaluate { wifi }
            var cancelled = 0
            guard.onPause { cancelled++ }
            guard.reevaluate {
                permission.networkLost(42L)
                assertEquals(1, cancelled)
                assertEquals(PAUSED_LAN_PERMISSION_MISSING, guard.state)
                wifi
            }
            assertThrows(IOException::class.java) { guard.requirePath() }
            assertEquals(PAUSED_LAN_PERMISSION_MISSING, guard.state)
        }
    }

    private fun linkAddress(ip: String, prefixLen: Int): LinkAddress {
        val ctor = LinkAddress::class.java.getDeclaredConstructor(InetAddress::class.java, Int::class.javaPrimitiveType)
        ctor.isAccessible = true
        return ctor.newInstance(InetAddress.getByName(ip), prefixLen)
    }

    private fun routeInfo(dest: String, prefixLen: Int, gateway: String?, iface: String): RouteInfo {
        val ipPrefixCtor = IpPrefix::class.java.getDeclaredConstructor(InetAddress::class.java, Int::class.javaPrimitiveType)
        ipPrefixCtor.isAccessible = true
        val prefix = ipPrefixCtor.newInstance(InetAddress.getByName(dest), prefixLen)
        val ctor = RouteInfo::class.java.getDeclaredConstructor(
            IpPrefix::class.java, InetAddress::class.java, String::class.java, Int::class.javaPrimitiveType
        )
        ctor.isAccessible = true
        return ctor.newInstance(prefix, gateway?.let(InetAddress::getByName), iface, RouteInfo.RTN_UNICAST)
    }

    private fun wifiLink(localIp: String, subnet: String, iface: String = "wlan0"): LinkProperties =
        LinkProperties().apply {
            interfaceName = iface
            setLinkAddresses(listOf(linkAddress(localIp, 24)))
            val addRoute = LinkProperties::class.java.getMethod("addRoute", RouteInfo::class.java)
            addRoute.invoke(this, routeInfo(subnet, 24, null, iface))
            addRoute.invoke(this, routeInfo("0.0.0.0", 0, "192.168.4.1", iface))
            httpProxy = ProxyInfo.buildDirectProxy("127.0.0.1", 7897)
        }

    private inner class WifiFixture : java.io.Closeable {
        val app = RuntimeEnvironment.getApplication()
        val cm = shadowOf(checkNotNull(app.getSystemService(ConnectivityManager::class.java)))
        val wifi = ShadowNetwork.newInstance(202)
        val caps = ShadowNetworkCapabilities.newInstance().also {
            shadowOf(it).addTransportType(TRANSPORT_WIFI)
            shadowOf(it).addCapability(NET_CAPABILITY_NOT_VPN)
        }
        var local = "192.168.4.7"
        val reports = mutableListOf<DirectPathState>()
        var cancelled = 0

        init {
            cm.clearAllNetworks()
            cm.addNetwork(wifi, null)
            cm.setNetworkCapabilities(wifi, caps)
            cm.setLinkProperties(wifi, wifiLink(local, "192.168.4.0"))
        }

        val monitor = AndroidPathMonitor(app, peer, legacy, report = { reports.add(it) },
            adapterLookup = { AdapterInfo(true, false, false, listOf(InetAddress.getByName(local))) })
        val guard = monitor.guard
        val original = guard.requirePath()
        val callbacks = cm.networkCallbacks.toList()

        init {
            assertEquals(2, callbacks.size)
            guard.onPause { cancelled++ }
            reports.clear()
        }

        fun drain() = shadowOf(android.os.Looper.getMainLooper()).idle()
        fun dispatch(event: ConnectivityManager.NetworkCallback.() -> Unit) {
            callbacks.forEach { it.event() }
            drain()
        }

        fun assertUnchanged() {
            assertSame(original, guard.requirePath(original))
            assertEquals(VERIFIED_LAN, guard.state)
            assertEquals(emptyList<DirectPathState>(), reports)
            assertEquals(0, cancelled)
        }

        override fun close() = monitor.close()
    }

    @Test fun cellularAndVpnCallbacksLeaveBoundWifiAlone() = WifiFixture().use { fixture ->
        with(fixture) {
            for (transport in listOf(TRANSPORT_CELLULAR, TRANSPORT_VPN)) {
                val other = ShadowNetwork.newInstance(303 + transport)
                val otherCaps = ShadowNetworkCapabilities.newInstance()
                shadowOf(otherCaps).addTransportType(transport)
                if (transport == TRANSPORT_VPN) shadowOf(otherCaps).removeCapability(NET_CAPABILITY_NOT_VPN)
                val links = wifiLink(local, "192.168.4.0", if (transport == TRANSPORT_VPN) "tun0" else "rmnet0")
                cm.addNetwork(other, null)
                cm.setNetworkCapabilities(other, otherCaps)
                cm.setLinkProperties(other, links)
                dispatch { onAvailable(other) }
                dispatch { onCapabilitiesChanged(other, otherCaps) }
                dispatch { onLinkPropertiesChanged(other, links) }
                dispatch { onLosing(other, 500) }
                dispatch { onBlockedStatusChanged(other, true) }
                dispatch { onBlockedStatusChanged(other, false) }
                cm.removeNetwork(other)
                dispatch { onLost(other) }
                assertUnchanged()
            }
        }
    }

    @Test fun wifiStrengthBandwidthAndProxyUpdatesKeepTheSamePath() = WifiFixture().use { fixture ->
        with(fixture) {
            val signal = NetworkCapabilities::class.java.getMethod("setSignalStrength", Int::class.javaPrimitiveType)
            val generation = org.robolectric.util.ReflectionHelpers.getField<Long>(guard, "generation")
            dispatch { onAvailable(wifi) }
            repeat(4) {
                signal.invoke(caps, -60 - it)
                shadowOf(caps).setLinkDownstreamBandwidthKbps(50000 + it)
                cm.setNetworkCapabilities(wifi, caps)
                dispatch { onCapabilitiesChanged(wifi, caps) }
            }
            val links = wifiLink(local, "192.168.4.0").apply { httpProxy = null }
            cm.setLinkProperties(wifi, links)
            dispatch { onLinkPropertiesChanged(wifi, links) }
            app.sendBroadcast(android.content.Intent(android.net.Proxy.PROXY_CHANGE_ACTION))
            drain()
            assertUnchanged()
            assertEquals(generation, org.robolectric.util.ReflectionHelpers.getField<Long>(guard, "generation"))
        }
    }

    @Test fun transientUnsafeCapabilitiesRevokeBeforeRecoveryCanCoalesce() = WifiFixture().use { fixture ->
        with(fixture) {
            val callback = callbacks.first()
            val risks = listOf<ShadowNetworkCapabilities.() -> Unit>(
                { addCapability(NET_CAPABILITY_CAPTIVE_PORTAL) },
                { addTransportType(TRANSPORT_VPN) },
                { addTransportType(TRANSPORT_CELLULAR) },
                { removeCapability(NET_CAPABILITY_NOT_VPN) },
                { removeTransportType(TRANSPORT_WIFI) }
            )
            for (alter in risks) {
                val old = guard.requirePath()
                val before = cancelled
                val unsafe = ShadowNetworkCapabilities.newInstance()
                shadowOf(unsafe).apply {
                    addTransportType(TRANSPORT_WIFI)
                    addCapability(NET_CAPABILITY_NOT_VPN)
                    alter()
                }
                callback.onCapabilitiesChanged(wifi, unsafe)
                assertEquals(before + 1, cancelled)
                assertEquals(PAUSED_NETWORK_CHANGE, reports.last())
                assertThrows(IOException::class.java) { guard.requirePath(old) }
                callback.onCapabilitiesChanged(wifi, caps)
                assertThrows(IOException::class.java) { guard.requirePath() }
                drain()
                assertNotSame(old, guard.requirePath())
                assertThrows(IOException::class.java) { guard.requirePath(old) }
            }
        }
    }

    @Test fun transientLinkChangesRevokeBeforeRecoveryCanCoalesce() = WifiFixture().use { fixture ->
        with(fixture) {
            val callback = callbacks.first()
            val stable = wifiLink(local, "192.168.4.0")
            val changed = listOf(wifiLink(local, "192.168.4.0", "wlan1"),
                wifiLink("192.168.4.9", "192.168.4.0"), wifiLink(local, "192.168.99.0"))
            for (link in changed) {
                val old = guard.requirePath()
                val before = cancelled
                callback.onLinkPropertiesChanged(wifi, link)
                assertEquals(before + 1, cancelled)
                assertEquals(PAUSED_NETWORK_CHANGE, reports.last())
                assertThrows(IOException::class.java) { guard.requirePath(old) }
                callback.onLinkPropertiesChanged(wifi, stable)
                assertThrows(IOException::class.java) { guard.requirePath() }
                drain()
                assertNotSame(old, guard.requirePath())
                assertThrows(IOException::class.java) { guard.requirePath(old) }
            }
        }
    }

    @Test fun captivePortalAndSubnetChangeRevokeWifiOnRecheck() = WifiFixture().use { fixture ->
        with(fixture) {
            shadowOf(caps).addCapability(NET_CAPABILITY_CAPTIVE_PORTAL)
            dispatch { onCapabilitiesChanged(wifi, caps) }
            assertEquals(PAUSED_PROXY_OR_REDIRECT_RISK, guard.state)
            assertEquals(1, cancelled)
            assertThrows(IOException::class.java) { guard.requirePath() }
            shadowOf(caps).removeCapability(NET_CAPABILITY_CAPTIVE_PORTAL)
            dispatch { onCapabilitiesChanged(wifi, caps) }
            assertNotSame(original, guard.requirePath())
            local = "192.168.99.7"
            val links = wifiLink(local, "192.168.99.0")
            cm.setLinkProperties(wifi, links)
            dispatch { onLinkPropertiesChanged(wifi, links) }
            assertEquals(PAUSED_INSUFFICIENT_EVIDENCE, guard.state)
            assertEquals(2, cancelled)
            assertThrows(IOException::class.java) { guard.requirePath() }
            Unit
        }
    }

    @Test fun lossAndBlockingRevokeImmediatelyEvenWithStaleConnectivitySnapshot() = WifiFixture().use { fixture ->
        with(fixture) {
            val callback = callbacks.first()
            callback.onBlockedStatusChanged(wifi, true)
            assertEquals(PAUSED_NETWORK_CHANGE, guard.state)
            assertEquals(1, cancelled)
            assertThrows(IOException::class.java) { guard.requirePath() }
            drain()
            assertEquals(OFFLINE, guard.state)
            callback.onBlockedStatusChanged(wifi, false)
            drain()
            assertNotSame(original, guard.requirePath())
            callback.onLost(wifi)
            assertEquals(PAUSED_NETWORK_CHANGE, guard.state)
            assertEquals(2, cancelled)
            assertThrows(IOException::class.java) { guard.requirePath() }
            drain()
            assertEquals(OFFLINE, guard.state)
            assertEquals(listOf(PAUSED_NETWORK_CHANGE, OFFLINE, VERIFIED_LAN, PAUSED_NETWORK_CHANGE, OFFLINE), reports)
        }
    }

    @Test fun androidPathMonitorCoexistsWithVpnProxyAndPrivateDnsViaHardwareBinding() {
        val app = RuntimeEnvironment.getApplication()
        val cm = checkNotNull(app.getSystemService(ConnectivityManager::class.java))
        val shadowCm = shadowOf(cm)
        shadowCm.clearAllNetworks()

        val vpnNet = ShadowNetwork.newInstance(101)
        val vpnCaps = ShadowNetworkCapabilities.newInstance().also {
            shadowOf(it).addTransportType(TRANSPORT_VPN)
            shadowOf(it).removeCapability(NET_CAPABILITY_NOT_VPN)
        }
        val vpnLink = LinkProperties().apply { interfaceName = "tun0" }

        val wifiNet = ShadowNetwork.newInstance(202)
        val wifiCaps = ShadowNetworkCapabilities.newInstance().also {
            shadowOf(it).addTransportType(TRANSPORT_WIFI)
            shadowOf(it).addCapability(NET_CAPABILITY_NOT_VPN)
        }
        val wifiProps = wifiLink("192.168.4.7", "192.168.4.0")
        shadowCm.addNetwork(vpnNet, null)
        shadowCm.setNetworkCapabilities(vpnNet, vpnCaps)
        shadowCm.setLinkProperties(vpnNet, vpnLink)
        shadowCm.addNetwork(wifiNet, null)
        shadowCm.setNetworkCapabilities(wifiNet, wifiCaps)
        shadowCm.setLinkProperties(wifiNet, wifiProps)
        shadowCm.setDefaultNetworkActive(true)

        var boundNet: android.net.Network? = null
        val adapters = mapOf(
            "wlan0" to AdapterInfo(
                up = true, loopback = false, pointToPoint = false,
                addresses = listOf(InetAddress.getByName("192.168.4.7"))
            )
        )
        AndroidPathMonitor(
            app, peer, legacy,
            adapterLookup = { adapters[it] },
            bindSocket = { net, _ -> boundNet = net }
        ).use { monitor ->
            assertEquals(VERIFIED_LAN, monitor.guard.state)
            val verified = monitor.guard.requirePath()
            assertEquals(wifiNet.networkHandle, verified.networkHandle)
            assertEquals(InetAddress.getByName("192.168.4.7"), verified.local)
            checkNotNull(verified.bindNetwork).invoke(Socket())
            assertSame(wifiNet, boundNet)

            // Captive portal on Wi-Fi must still fail closed.
            shadowOf(wifiCaps).addCapability(NET_CAPABILITY_CAPTIVE_PORTAL)
            monitor.recheck()
            assertEquals(PAUSED_PROXY_OR_REDIRECT_RISK, monitor.guard.state)
            assertThrows(IOException::class.java) { monitor.guard.requirePath() }

            // Wrong subnet must still fail closed even when Wi-Fi is healthy.
            shadowOf(wifiCaps).removeCapability(NET_CAPABILITY_CAPTIVE_PORTAL)
            shadowCm.setLinkProperties(wifiNet, wifiLink("192.168.99.7", "192.168.99.0"))
            monitor.recheck()
            assertEquals(PAUSED_INSUFFICIENT_EVIDENCE, monitor.guard.state)

            // Cellular + VPN without Wi-Fi/Ethernet must still fail closed.
            shadowCm.removeNetwork(wifiNet)
            val cellNet = ShadowNetwork.newInstance(303)
            val cellCaps = ShadowNetworkCapabilities.newInstance().also {
                shadowOf(it).addTransportType(TRANSPORT_CELLULAR)
                shadowOf(it).addCapability(NET_CAPABILITY_NOT_VPN)
            }
            shadowCm.addNetwork(cellNet, null)
            shadowCm.setNetworkCapabilities(cellNet, cellCaps)
            shadowCm.setLinkProperties(cellNet, wifiLink("192.168.4.7", "192.168.4.0", "rmnet0"))
            monitor.recheck()
            assertEquals(PAUSED_INSUFFICIENT_EVIDENCE, monitor.guard.state)
        }
    }
}
