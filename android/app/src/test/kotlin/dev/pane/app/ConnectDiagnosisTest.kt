package dev.pane.app

import dev.pane.app.lan.RemoteTarget
import dev.pane.app.lan.LocalNetworkPermissionController
import dev.pane.app.netguard.DirectPathGuard
import dev.pane.app.netguard.DirectPathState
import dev.pane.app.netguard.Evidence
import dev.pane.app.netguard.NetworkAvailability
import dev.pane.app.ui.ConnectDiagnosis.*
import dev.pane.app.ui.ConnectEvidence
import org.junit.Assert.assertEquals
import org.junit.Assert.assertThrows
import org.junit.Test
import java.io.IOException

class ConnectDiagnosisTest {
    private val wifi = NetworkAvailability(lan = true, wan = true, overlay = false, handle = 12L)
    private val ipv6Only = ConnectEvidence().apply {
        remoteAttempts += RemoteTarget.parse("[2408::1]:44771")
    }

    @Test fun offlineWifiStillReportsTheExhaustedLanSweepWithASyncedIpv6Address() {
        val lanOnly = wifi.copy(wan = false)
        ipv6Only.lanSweepExhausted = true
        assertEquals(LAN_NOT_FOUND_ON_SUBNET, ipv6Only.diagnose(lanOnly, symmetric = false, unreachable = false))
    }

    @Test fun airplaneModeCannotDiagnoseMissingIpv6EvenIfTheNetworkDisappearedDuringDial() {
        val offline = wifi.copy(lan = false, wan = false, handle = null)
        assertEquals(NONE, ipv6Only.diagnose(offline, symmetric = false, unreachable = false))
        assertEquals(NONE, ipv6Only.diagnose(offline, symmetric = false, unreachable = true))
    }

    @Test fun captivePortalPausesBeforeDialAndCannotDiagnoseMissingIpv6() {
        val captive = wifi.copy(lan = false, wan = false)
        val permission = LocalNetworkPermissionController(36) { false }
        DirectPathGuard(ipv6Only.remoteAttempts.single(), permission).use { guard ->
            guard.changed { Evidence(networkHandle = captive.handle, wifi = true, internet = true, redirect = true) }
            assertEquals(DirectPathState.PAUSED_PROXY_OR_REDIRECT_RISK, guard.state)
            assertThrows(IOException::class.java) { guard.requirePath() }
            assertEquals(NONE, ipv6Only.diagnose(captive, symmetric = false, unreachable = false))
        }
    }

    @Test fun ipv4OnlyWanDiagnosesMissingIpv6OnlyAfterAReachabilityFailure() {
        val cellular = wifi.copy(lan = false)
        assertEquals(NONE, ipv6Only.diagnose(cellular, symmetric = false, unreachable = false))
        assertEquals(PHONE_NO_IPV6, ipv6Only.diagnose(cellular, symmetric = false, unreachable = true))
    }

    @Test fun lanMissRequiresAnActualSweepAndNoUsableRemoteAlternative() {
        val facts = ConnectEvidence()
        assertEquals(NONE, facts.diagnose(wifi, symmetric = false, unreachable = true))
        facts.lanSweepExhausted = true
        assertEquals(LAN_NOT_FOUND_ON_SUBNET, facts.diagnose(wifi, false, true))
        assertEquals(NONE, facts.diagnose(wifi.copy(lan = false), false, true))
        facts.remoteAttempts += RemoteTarget.parse("203.0.113.20:44771")
        assertEquals(WAN_INBOUND_BLOCKED_OR_OFFLINE, facts.diagnose(wifi, false, true))
        assertEquals(SYMMETRIC_NAT, facts.diagnose(wifi, true, true))
        assertEquals(NONE, facts.diagnose(wifi, true, false))
    }

    @Test fun aHostnameOrAnotherFamilyIsNotProofThePcOnlyHasIpv6() {
        val facts = ConnectEvidence()
        facts.remoteAttempts += RemoteTarget.parse("[2408::1]:44771")
        assertEquals(PHONE_NO_IPV6, facts.diagnose(wifi, false, true))
        assertEquals(WAN_INBOUND_BLOCKED_OR_OFFLINE, facts.diagnose(wifi.copy(hasGlobalIpv6 = true), false, true))
        facts.remoteAttempts += RemoteTarget.parse("home.example.com:44771")
        assertEquals(WAN_INBOUND_BLOCKED_OR_OFFLINE, facts.diagnose(wifi, false, true))
    }

    @Test fun anyCleanPollOutweighsAnUnreachableSiblingAndFreshAnnouncementsClearTheHint() {
        val facts = ConnectEvidence()
        facts.signalQueried = true
        assertEquals(SIGNAL_UNREACHABLE, facts.diagnose(wifi, false, false))
        facts.signalResponded = true
        assertEquals(SIGNAL_NO_ANNOUNCEMENT, facts.diagnose(wifi, false, false))
        facts.announcementReceived = true
        assertEquals(NONE, facts.diagnose(wifi, false, false))
    }
}
