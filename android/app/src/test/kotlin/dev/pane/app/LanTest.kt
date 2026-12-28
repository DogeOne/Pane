package dev.pane.app

import dev.pane.app.lan.*
import dev.pane.app.netguard.*
import dev.pane.app.netguard.DirectPathState.*
import org.junit.Assert.*
import org.junit.Test
import java.io.IOException
import java.net.InetAddress

internal fun verifiedEvidence(local: String = "192.168.4.7", bits: Int = 24): Evidence {
    val prefix = Prefix(InetAddress.getByName(local), bits)
    return Evidence(lanInterface = true, local = listOf(prefix), routes = listOf(Route(prefix, true)),
        proxy = false, vpn = false, redirect = false)
}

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
}
